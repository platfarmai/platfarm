// cli.go — AI 中心 CLI 模式控制面：
//  1. 聚合查询 ai-cli-worker 4 大官方 CLI 安装/订阅登录就绪状态；
//  2. 管理端一键触发按需安装/升级/卸载并同步写入 svc-audit 合规审计；
//  3. 签发 60 秒单次有效 WebSocket 终端票据（Ticket）并反向代理 xterm.js <-> ai-cli-worker 真 PTY；
//  4. 统一接收并持久化异步 CLI 任务（/api/ai/v1/cli/tasks），同时兼容 pfk-* 虚拟 Key 与平台服务 Token。
package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/platfarmai/sdk/go/pfauth"
	"github.com/platfarmai/sdk/go/pfnet"
	"github.com/platfarmai/sdk/go/pform"
	"gorm.io/gorm"
)

type terminalTicket struct {
	Preset    string
	Username  string
	ExpiresAt time.Time
}

var (
	terminalTickets sync.Map // ticket -> terminalTicket
	wsClientUpgrader = websocket.Upgrader{
		CheckOrigin: func(*http.Request) bool { return true }, // 一次性 60s Ticket 强校验防跨站劫持
	}
	workerControlClient = &http.Client{
		Timeout:   10 * time.Second,
		Transport: &http.Transport{Proxy: nil}, // 内网调度永不走外部代理
	}
	workerExecClient = &http.Client{
		Timeout:   26 * time.Minute,
		Transport: &http.Transport{Proxy: nil},
	}
)

func cliWorkerBaseURL() string {
	v := strings.TrimRight(strings.TrimSpace(os.Getenv("AI_CLI_WORKER_URL")), "/")
	if v == "" {
		return "http://ai-cli-worker:8080"
	}
	return v
}

func cliWorkerToken() string {
	v := strings.TrimSpace(os.Getenv("AI_CLI_WORKER_TOKEN"))
	if v == "" {
		return "pf-cli-worker-local-token"
	}
	return v
}

type cliCallerIdentity struct {
	Caller     string
	RawKeyName string
	TenantID   int
	Claims     *pfauth.Claims
}

func (id cliCallerIdentity) IsSuperAdmin() bool {
	return id.Claims != nil && id.Claims.IsSuperAdmin()
}

var safeCliToolCanonical = map[string]string{
	"read":      "Read",
	"glob":      "Glob",
	"grep":      "Grep",
	"ls":        "LS",
	"websearch": "WebSearch",
	"webfetch":  "WebFetch",
}

func sanitizeNonAdminAllowedTools(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "Read,Glob,Grep,LS", nil
	}
	var out []string
	seen := map[string]bool{}
	for _, part := range strings.Split(trimmed, ",") {
		p := strings.TrimSpace(part)
		if p == "" {
			continue
		}
		canon, ok := safeCliToolCanonical[strings.ToLower(p)]
		if !ok {
			return "", fmt.Errorf("tool %q is not in safe CLI allowlist (Read,Glob,Grep,LS,WebSearch,WebFetch)", p)
		}
		if !seen[canon] {
			seen[canon] = true
			out = append(out, canon)
		}
	}
	if len(out) == 0 {
		return "Read,Glob,Grep,LS", nil
	}
	return strings.Join(out, ","), nil
}

// resolveGatewayCaller 同时兼容 pfk-* 虚拟 Key 与平台 JWT（access / service token）。
func resolveGatewayCaller(c *gin.Context, db *gorm.DB) (callerName string, tenantID int, ok bool) {
	id, ok := resolveCliCaller(c, db)
	if id.RawKeyName != "" {
		return id.RawKeyName, id.TenantID, ok
	}
	return id.Caller, id.TenantID, ok
}

func resolveCliCaller(c *gin.Context, db *gorm.DB) (cliCallerIdentity, bool) {
	ctx := c.Request.Context()
	plainKey := strings.TrimSpace(c.GetHeader("x-api-key"))
	authHdr := strings.TrimSpace(c.GetHeader("Authorization"))
	if plainKey == "" && strings.HasPrefix(authHdr, "Bearer pfk-") {
		plainKey = strings.TrimSpace(strings.TrimPrefix(authHdr, "Bearer "))
	}
	if plainKey != "" && strings.HasPrefix(plainKey, "pfk-") {
		keyRepo := pform.NewRepo[VirtualKey](db)
		vk, err := keyRepo.FirstWhere(ctx, "key_hash = ? AND enabled = ?", hashKey(plainKey), true)
		if err != nil {
			c.JSON(http.StatusUnauthorized, gin.H{"error": "invalid api key"})
			return cliCallerIdentity{}, false
		}
		now := time.Now()
		_ = keyRepo.Updates(ctx, vk.ID, map[string]any{"last_used_at": now})
		return cliCallerIdentity{Caller: "key:" + vk.Name, RawKeyName: vk.Name, TenantID: 0}, true
	}

	claims, err := resolveIdentity(c)
	if err != nil {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "missing valid pfk-* key or platform token"})
		return cliCallerIdentity{}, false
	}
	if claims.TokenType == "service" {
		return cliCallerIdentity{Caller: "svc:" + claims.Svc, TenantID: claims.TenantId, Claims: claims}, true
	}
	return cliCallerIdentity{Caller: "user:" + claims.Username, TenantID: claims.TenantId, Claims: claims}, true
}

func emitAuditAsync(actor, action, target, detail string) {
	go func() {
		auditURL := strings.TrimSpace(os.Getenv("AUDIT_INTERNAL_URL"))
		if auditURL == "" {
			auditURL = "http://svc-audit:8080/internal/audit/events"
		}
		raw, _ := json.Marshal(map[string]any{
			"service": "svc-ai",
			"actor":   actor,
			"action":  action,
			"target":  target,
			"detail":  detail,
		})
		cli := &http.Client{Timeout: 1500 * time.Millisecond, Transport: &http.Transport{Proxy: nil}}
		if resp, err := cli.Post(auditURL, "application/json", bytes.NewReader(raw)); err == nil {
			_ = resp.Body.Close()
		}
	}()
}

type cliOverviewDTO struct {
	WorkerOnline bool            `json:"workerOnline"`
	WorkerURL    string          `json:"workerUrl"`
	WorkerError  string          `json:"workerError,omitempty"`
	Runners      []any           `json:"runners"`
	WorkerProxy  any             `json:"workerProxy,omitempty"`
	Tasks        []cliTaskRowDTO `json:"tasks"`
}

type cliTaskRowDTO struct {
	ID          string `json:"id"`
	Caller      string `json:"caller"`
	Runner      string `json:"runner"`
	Model       string `json:"model"`
	Prompt      string `json:"prompt"`
	Status      string `json:"status"`
	OutputText  string `json:"outputText"`
	ErrorMsg    string `json:"errorMsg"`
	DurationMs  int64  `json:"durationMs"`
	CreatedAt   string `json:"createdAt"`
	CompletedAt string `json:"completedAt,omitempty"`
}

func fetchCliOverview(ctx context.Context, db *gorm.DB) cliOverviewDTO {
	out := cliOverviewDTO{
		WorkerURL: cliWorkerBaseURL(),
		Runners:   []any{},
		Tasks:     fetchRecentCliTasks(ctx, db, 40),
	}

	wctx, cancel := context.WithTimeout(ctx, 2500*time.Millisecond)
	defer cancel()
	req, err := http.NewRequestWithContext(wctx, http.MethodGet, cliWorkerBaseURL()+"/v1/runners", nil)
	if err != nil {
		out.WorkerError = err.Error()
		return out
	}
	req.Header.Set("Authorization", "Bearer "+cliWorkerToken())
	resp, err := workerControlClient.Do(req)
	if err != nil {
		out.WorkerError = "ai-cli-worker 未启动或不可达（执行 docker compose --profile ai-cli up -d 启用）"
		return out
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		out.WorkerError = fmt.Sprintf("ai-cli-worker HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
		return out
	}
	var payload struct {
		Runners []any `json:"runners"`
		Proxy   any   `json:"proxy"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		out.WorkerError = err.Error()
		return out
	}
	out.WorkerOnline = true
	if payload.Runners != nil {
		out.Runners = payload.Runners
	}
	out.WorkerProxy = payload.Proxy
	return out
}

func fetchRecentCliTasks(ctx context.Context, db *gorm.DB, limit int) []cliTaskRowDTO {
	if limit <= 0 || limit > 100 {
		limit = 40
	}
	var rows []CliTask
	if err := db.WithContext(ctx).Order("created_at DESC").Limit(limit).Find(&rows).Error; err != nil {
		return []cliTaskRowDTO{}
	}
	out := make([]cliTaskRowDTO, 0, len(rows))
	for _, r := range rows {
		comp := ""
		if r.CompletedAt != nil && !r.CompletedAt.IsZero() {
			comp = r.CompletedAt.UTC().Format(time.RFC3339)
		}
		out = append(out, cliTaskRowDTO{
			ID:          r.ID,
			Caller:      r.Caller,
			Runner:      r.Runner,
			Model:       r.Model,
			Prompt:      r.Prompt,
			Status:      r.Status,
			OutputText:  r.OutputText,
			ErrorMsg:    r.ErrorMsg,
			DurationMs:  r.DurationMs,
			CreatedAt:   r.CreatedAt.UTC().Format(time.RFC3339),
			CompletedAt: comp,
		})
	}
	return out
}

func handleAdminCliOverview(db *gorm.DB) gin.HandlerFunc {
	return func(c *gin.Context) {
		c.JSON(http.StatusOK, fetchCliOverview(c.Request.Context(), db))
	}
}

func handleAdminCliInstall() gin.HandlerFunc {
	return func(c *gin.Context) {
		id := strings.TrimSpace(c.Param("id"))
		var in struct {
			Action string `json:"action"`
		}
		_ = c.ShouldBindJSON(&in)
		if in.Action == "" {
			in.Action = "install"
		}
		raw, _ := json.Marshal(in)
		req, err := http.NewRequestWithContext(c.Request.Context(), http.MethodPost, cliWorkerBaseURL()+"/v1/runners/"+url.PathEscape(id)+"/install", bytes.NewReader(raw))
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}
		req.Header.Set("Authorization", "Bearer "+cliWorkerToken())
		req.Header.Set("Content-Type", "application/json")
		resp, err := workerControlClient.Do(req)
		if err != nil {
			c.JSON(http.StatusBadGateway, gin.H{"error": "ai-cli-worker 不可达: " + err.Error()})
			return
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
		emitAuditAsync(c.GetString("username"), "ai.cli."+in.Action, id, "")
		c.Data(resp.StatusCode, "application/json; charset=utf-8", body)
	}
}

func handleAdminCliLogs() gin.HandlerFunc {
	return func(c *gin.Context) {
		id := strings.TrimSpace(c.Param("id"))
		req, err := http.NewRequestWithContext(c.Request.Context(), http.MethodGet, cliWorkerBaseURL()+"/v1/runners/"+url.PathEscape(id)+"/logs", nil)
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}
		req.Header.Set("Authorization", "Bearer "+cliWorkerToken())
		resp, err := workerControlClient.Do(req)
		if err != nil {
			c.JSON(http.StatusBadGateway, gin.H{"error": err.Error()})
			return
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512*1024))
		c.Data(resp.StatusCode, "application/json; charset=utf-8", body)
	}
}

// handleAdminTerminalTicket 签发 60 秒单次有效 WebSocket 票据，避免将 JWT 放在 URL 查询串中。
func handleAdminTerminalTicket() gin.HandlerFunc {
	return func(c *gin.Context) {
		var in struct {
			Preset string `json:"preset"`
		}
		_ = c.ShouldBindJSON(&in)
		preset := strings.TrimSpace(in.Preset)
		if preset == "" {
			preset = "shell"
		}
		buf := make([]byte, 24)
		if _, err := rand.Read(buf); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "rand failed"})
			return
		}
		tok := hex.EncodeToString(buf)
		username := c.GetString("username")
		terminalTickets.Store(tok, terminalTicket{
			Preset:    preset,
			Username:  username,
			ExpiresAt: time.Now().Add(60 * time.Second),
		})
		emitAuditAsync(username, "ai.cli.terminal.open", preset, "issued 60s one-time pty ticket")
		c.JSON(http.StatusOK, gin.H{"ticket": tok, "preset": preset, "expiresIn": 60})
	}
}

// handleAdminTerminalWS 校验并销毁一次性 Ticket，将浏览器 xterm.js WebSocket 桥接至隔离网络中的 ai-cli-worker PTY。
func handleAdminTerminalWS() gin.HandlerFunc {
	return func(c *gin.Context) {
		tok := strings.TrimSpace(c.Query("ticket"))
		val, ok := terminalTickets.LoadAndDelete(tok)
		if !ok {
			c.JSON(http.StatusUnauthorized, gin.H{"error": "invalid or consumed terminal ticket"})
			return
		}
		tkt := val.(terminalTicket)
		if time.Now().After(tkt.ExpiresAt) {
			c.JSON(http.StatusUnauthorized, gin.H{"error": "terminal ticket expired"})
			return
		}

		cols := c.DefaultQuery("cols", "100")
		rows := c.DefaultQuery("rows", "28")
		wsBase := "ws" + strings.TrimPrefix(cliWorkerBaseURL(), "http")
		upstreamURL := fmt.Sprintf("%s/v1/pty/ws?preset=%s&cols=%s&rows=%s",
			wsBase, url.QueryEscape(tkt.Preset), url.QueryEscape(cols), url.QueryEscape(rows))

		dialer := websocket.Dialer{
			Proxy:            nil,
			HandshakeTimeout: 5 * time.Second,
		}
		hdr := http.Header{"Authorization": []string{"Bearer " + cliWorkerToken()}}
		upConn, _, err := dialer.Dial(upstreamURL, hdr)
		if err != nil {
			c.JSON(http.StatusBadGateway, gin.H{"error": "无法连接 ai-cli-worker 终端: " + err.Error()})
			return
		}
		defer upConn.Close()

		clientConn, err := wsClientUpgrader.Upgrade(c.Writer, c.Request, nil)
		if err != nil {
			return
		}
		defer clientConn.Close()

		errc := make(chan error, 2)
		pipeWS := func(dst, src *websocket.Conn) {
			for {
				mt, msg, rerr := src.ReadMessage()
				if rerr != nil {
					errc <- rerr
					return
				}
				if werr := dst.WriteMessage(mt, msg); werr != nil {
					errc <- werr
					return
				}
			}
		}
		go pipeWS(upConn, clientConn)
		go pipeWS(clientConn, upConn)
		<-errc
	}
}

// ── 面向业务服务与插件的通用 CLI 异步任务接口 (/api/ai/v1/cli/*) ─────

func handleListCliRunners(db *gorm.DB) gin.HandlerFunc {
	return func(c *gin.Context) {
		if _, _, ok := resolveGatewayCaller(c, db); !ok {
			return
		}
		ov := fetchCliOverview(c.Request.Context(), db)
		c.JSON(http.StatusOK, gin.H{
			"workerOnline": ov.WorkerOnline,
			"runners":      ov.Runners,
			"proxy":        ov.WorkerProxy,
			"error":        ov.WorkerError,
		})
	}
}

func handleSubmitCliTask(db *gorm.DB) gin.HandlerFunc {
	return func(c *gin.Context) {
		who, ok := resolveCliCaller(c, db)
		if !ok {
			return
		}
		canExecCli := who.IsSuperAdmin() || (who.Claims != nil && who.Claims.TokenType == "service" && who.Claims.HasScope("svc-ai:cli"))
		if !canExecCli {
			c.JSON(http.StatusForbidden, gin.H{"error": "platform superadmin or svc-ai:cli service scope required"})
			return
		}
		caller, tenantID := who.Caller, who.TenantID
		var in struct {
			Runner         string         `json:"runner"`
			Model          string         `json:"model"`
			Prompt         string         `json:"prompt"`
			InputJSON      map[string]any `json:"inputJson"`
			AllowedTools   string         `json:"allowedTools"`
			TimeoutSec     int            `json:"timeoutSec"`
			WebhookURL     string         `json:"webhookUrl"`
			IdempotencyKey string         `json:"idempotencyKey"`
		}
		if err := c.ShouldBindJSON(&in); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid json body"})
			return
		}
		in.Runner = strings.ToLower(strings.TrimSpace(in.Runner))
		in.Prompt = strings.TrimSpace(in.Prompt)
		if in.Runner == "" || in.Prompt == "" {
			c.JSON(http.StatusBadRequest, gin.H{"error": "runner and prompt are required"})
			return
		}
		switch in.Runner {
		case "claude", "codex", "agy", "grok":
		default:
			c.JSON(http.StatusUnprocessableEntity, gin.H{"error": "unsupported runner (supported: claude, codex, agy, grok)"})
			return
		}
		if !who.IsSuperAdmin() {
			cleanTools, terr := sanitizeNonAdminAllowedTools(in.AllowedTools)
			if terr != nil {
				c.JSON(http.StatusForbidden, gin.H{"error": terr.Error()})
				return
			}
			in.AllowedTools = cleanTools
		} else {
			in.AllowedTools = strings.TrimSpace(in.AllowedTools)
		}
		in.WebhookURL = strings.TrimSpace(in.WebhookURL)
		if in.WebhookURL != "" {
			if werr := pfnet.ValidateExternalURL(in.WebhookURL); werr != nil {
				c.JSON(http.StatusBadRequest, gin.H{"error": "invalid webhookUrl: " + werr.Error()})
				return
			}
		}

		idem := strings.TrimSpace(in.IdempotencyKey)
		if idem == "" {
			idem = strings.TrimSpace(c.GetHeader("Idempotency-Key"))
		}
		if idem != "" {
			var existing CliTask
			if err := db.WithContext(c.Request.Context()).Where("idempotency_key = ?", idem).First(&existing).Error; err == nil {
				if !who.IsSuperAdmin() && (existing.TenantID != tenantID || existing.Caller != caller) {
					c.JSON(http.StatusConflict, gin.H{"error": "idempotencyKey conflict"})
					return
				}
				c.JSON(http.StatusOK, gin.H{
					"id":           existing.ID,
					"status":       existing.Status,
					"runner":       existing.Runner,
					"deduplicated": true,
				})
				return
			}
		}

		buf := make([]byte, 8)
		_, _ = rand.Read(buf)
		taskID := "clitask_" + hex.EncodeToString(buf)
		inputBytes, _ := json.Marshal(in.InputJSON)
		if len(inputBytes) == 0 || string(inputBytes) == "null" {
			inputBytes = []byte("{}")
		}
		var idemPtr *string
		if idem != "" {
			idemPtr = &idem
		}

		task := &CliTask{
			ID:             taskID,
			TenantID:       tenantID,
			Caller:         caller,
			Runner:         in.Runner,
			Model:          strings.TrimSpace(in.Model),
			Prompt:         in.Prompt,
			InputJSON:      string(inputBytes),
			Status:         "queued",
			WebhookURL:     strings.TrimSpace(in.WebhookURL),
			IdempotencyKey: idemPtr,
		}
		if err := db.WithContext(c.Request.Context()).Create(task).Error; err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "persist task failed"})
			return
		}

		go dispatchCliTask(db, task.ID, in.InputJSON, in.AllowedTools, in.TimeoutSec)

		c.JSON(http.StatusAccepted, gin.H{
			"id":           task.ID,
			"status":       task.Status,
			"runner":       task.Runner,
			"deduplicated": false,
		})
	}
}

func dispatchCliTask(db *gorm.DB, taskID string, inputMap map[string]any, allowedTools string, timeoutSec int) {
	ctx, cancel := context.WithTimeout(context.Background(), 26*time.Minute)
	defer cancel()

	var task CliTask
	if err := db.WithContext(ctx).Where("id = ?", taskID).First(&task).Error; err != nil {
		return
	}
	now := time.Now().UTC()
	_ = db.WithContext(ctx).Model(&CliTask{}).Where("id = ?", taskID).
		Updates(map[string]any{"status": "running", "started_at": now})

	reqBody, _ := json.Marshal(map[string]any{
		"taskId":       task.ID,
		"runner":       task.Runner,
		"model":        task.Model,
		"prompt":       task.Prompt,
		"inputJson":    inputMap,
		"allowedTools": allowedTools,
		"timeoutSec":   timeoutSec,
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, cliWorkerBaseURL()+"/v1/execute", bytes.NewReader(reqBody))
	if err != nil {
		finishCliTaskError(ctx, db, &task, err.Error(), 0)
		return
	}
	req.Header.Set("Authorization", "Bearer "+cliWorkerToken())
	req.Header.Set("Content-Type", "application/json")

	start := time.Now()
	resp, err := workerExecClient.Do(req)
	if err != nil {
		finishCliTaskError(ctx, db, &task, "ai-cli-worker 不可达: "+err.Error(), time.Since(start))
		return
	}
	defer resp.Body.Close()
	rawResp, _ := io.ReadAll(io.LimitReader(resp.Body, 4*1024*1024))

	if resp.StatusCode != http.StatusOK {
		var errObj struct {
			Error string `json:"error"`
		}
		_ = json.Unmarshal(rawResp, &errObj)
		msg := errObj.Error
		if msg == "" {
			msg = fmt.Sprintf("worker HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(rawResp)))
		}
		finishCliTaskError(ctx, db, &task, msg, time.Since(start))
		return
	}

	var out struct {
		OutputText string `json:"outputText"`
		OutputJSON any    `json:"outputJson"`
		DurationMs int64  `json:"durationMs"`
	}
	if err := json.Unmarshal(rawResp, &out); err != nil {
		finishCliTaskError(ctx, db, &task, "decode worker output: "+err.Error(), time.Since(start))
		return
	}
	outJSONStr := ""
	if out.OutputJSON != nil {
		if jb, jerr := json.Marshal(out.OutputJSON); jerr == nil {
			outJSONStr = string(jb)
		}
	}
	doneAt := time.Now().UTC()
	_ = db.WithContext(ctx).Model(&CliTask{}).Where("id = ?", taskID).Updates(map[string]any{
		"status":       "done",
		"output_text":  out.OutputText,
		"output_json":  outJSONStr,
		"duration_ms":  out.DurationMs,
		"completed_at": doneAt,
	})

	recordUsage(db, task.Caller, &route{
		Alias:        "cli:" + task.Runner,
		ProviderName: "cli-" + task.Runner,
		Model:        firstNonEmptyStr(task.Model, task.Runner),
	}, 0, 0, http.StatusOK, time.Duration(out.DurationMs)*time.Millisecond)

	if task.WebhookURL != "" && pfnet.ValidateExternalURL(task.WebhookURL) == nil {
		cbPayload, _ := json.Marshal(map[string]any{
			"id":         task.ID,
			"status":     "done",
			"runner":     task.Runner,
			"outputText": out.OutputText,
			"outputJson": out.OutputJSON,
			"durationMs": out.DurationMs,
		})
		cbCli := pfnet.NewSafeExternalClient(10 * time.Second)
		if cbResp, cerr := cbCli.Post(task.WebhookURL, "application/json", bytes.NewReader(cbPayload)); cerr == nil {
			_ = cbResp.Body.Close()
		}
	}
}

func finishCliTaskError(ctx context.Context, db *gorm.DB, task *CliTask, msg string, dur time.Duration) {
	doneAt := time.Now().UTC()
	_ = db.WithContext(ctx).Model(&CliTask{}).Where("id = ?", task.ID).Updates(map[string]any{
		"status":       "failed",
		"error_msg":    msg,
		"duration_ms":  dur.Milliseconds(),
		"completed_at": doneAt,
	})
	recordUsage(db, task.Caller, &route{
		Alias:        "cli:" + task.Runner,
		ProviderName: "cli-" + task.Runner,
		Model:        firstNonEmptyStr(task.Model, task.Runner),
	}, 0, 0, http.StatusBadGateway, dur)
}

func handleListCliTasks(db *gorm.DB) gin.HandlerFunc {
	return func(c *gin.Context) {
		who, ok := resolveCliCaller(c, db)
		if !ok {
			return
		}
		limit, _ := strconv.Atoi(c.DefaultQuery("limit", "30"))
		if limit <= 0 || limit > 100 {
			limit = 30
		}
		var rows []CliTask
		q := db.WithContext(c.Request.Context()).Order("created_at DESC").Limit(limit)
		if !who.IsSuperAdmin() {
			q = q.Where("tenant_id = ? AND caller = ?", who.TenantID, who.Caller)
		}
		_ = q.Find(&rows).Error
		c.JSON(http.StatusOK, gin.H{"items": rows})
	}
}

func handleGetCliTask(db *gorm.DB) gin.HandlerFunc {
	return func(c *gin.Context) {
		who, ok := resolveCliCaller(c, db)
		if !ok {
			return
		}
		id := strings.TrimSpace(c.Param("id"))
		var task CliTask
		q := db.WithContext(c.Request.Context()).Where("id = ?", id)
		if !who.IsSuperAdmin() {
			q = q.Where("tenant_id = ? AND caller = ?", who.TenantID, who.Caller)
		}
		if err := q.First(&task).Error; err != nil {
			c.JSON(http.StatusNotFound, gin.H{"error": "task not found"})
			return
		}
		var parsed any
		if task.OutputJSON != "" {
			_ = json.Unmarshal([]byte(task.OutputJSON), &parsed)
		}
		c.JSON(http.StatusOK, gin.H{
			"id":          task.ID,
			"caller":      task.Caller,
			"runner":      task.Runner,
			"model":       task.Model,
			"status":      task.Status,
			"outputText":  task.OutputText,
			"outputJson":  parsed,
			"errorMsg":    task.ErrorMsg,
			"durationMs":  task.DurationMs,
			"createdAt":   task.CreatedAt,
			"completedAt": task.CompletedAt,
		})
	}
}

func firstNonEmptyStr(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}
