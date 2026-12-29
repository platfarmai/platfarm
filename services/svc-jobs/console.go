package main

import (
	"embed"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/platfarmai/sdk/go/pfinertia"
	"github.com/platfarmai/sdk/go/pform"
	"github.com/robfig/cron/v3"
	"gorm.io/gorm"
)

//go:embed all:web/dist
var jobsWebDistFS embed.FS

const jobsConsoleBase = "/api/jobs/console"

var jobsInertia *pfinertia.Engine

func initJobsInertia() *pfinertia.Engine {
	sub, err := fs.Sub(jobsWebDistFS, "web/dist")
	if err != nil {
		sub = jobsWebDistFS
	}
	eng := pfinertia.New(pfinertia.Config{
		RootTitle:  "PlatFarm 任务调度",
		BasePath:   jobsConsoleBase,
		DistFS:     sub,
		EntryName:  "src/main.js",
		CookieName: "pf_jobs_inertia_flash",
		HeadHTML:   pfinertia.DefaultPFUIHead,
	})
	eng.Share("system", map[string]any{
		"service": "svc-jobs",
		"title":   "任务调度",
	})
	eng.ShareFunc(func(c *gin.Context) map[string]any {
		if claims, ok := optionalConsoleClaims(c); ok && claims != nil {
			username := claims.Username
			if username == "" {
				username = claims.Svc
			}
			return map[string]any{
				"auth": map[string]any{
					"authenticated": true,
					"username":      username,
					"role":          claims.Role,
					"tenantId":      claims.TenantId,
				},
			}
		}
		return map[string]any{"auth": map[string]any{"authenticated": false}}
	})
	return eng
}

func optionalConsoleClaims(c *gin.Context) (*Claims, bool) {
	authz := strings.TrimSpace(c.GetHeader("Authorization"))
	if authz == "" {
		if ck, err := c.Cookie("pf_access"); err == nil && strings.TrimSpace(ck) != "" {
			authz = "Bearer " + strings.TrimSpace(ck)
		}
	}
	userTok := strings.TrimSpace(c.GetHeader("X-PF-User-Token"))
	if authz == "" && userTok == "" {
		return nil, false
	}
	claims, err := identityWithHeaders(authz, userTok)
	if err != nil {
		return nil, false
	}
	return claims, true
}

func identityWithHeaders(authz, userTok string) (*Claims, error) {
	return pfauthIdentity(authz, userTok)
}

func guardConsoleClaims(c *gin.Context) (*Claims, bool) {
	authz := strings.TrimSpace(c.GetHeader("Authorization"))
	if authz == "" {
		if ck, err := c.Cookie("pf_access"); err == nil && strings.TrimSpace(ck) != "" {
			authz = "Bearer " + strings.TrimSpace(ck)
		}
	}
	userTok := strings.TrimSpace(c.GetHeader("X-PF-User-Token"))
	claims, err := identityWithHeaders(authz, userTok)
	if err != nil || claims == nil {
		c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "authentication required"})
		return nil, false
	}
	if claims.Role != "admin" {
		c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "admin required"})
		return nil, false
	}
	return claims, true
}

func mountJobsConsole(r *gin.Engine) {
	jobsInertia = initJobsInertia()
	grp := r.Group(jobsConsoleBase, jobsInertia.Middleware())
	jobsInertia.MountStatic(grp)
	grp.GET("", handleConsoleIndex)
	grp.GET("/", handleConsoleIndex)
	grp.GET("/runs/:id", handleConsoleJobRuns)
	grp.POST("/retry", handleConsoleRetry)
	grp.POST("/cancel", handleConsoleCancel)
	grp.POST("/dlq-replay", handleConsoleDLQReplay)
	grp.POST("/schedules/create", handleConsoleCreateSchedule)
	grp.POST("/schedules/toggle", handleConsoleToggleSchedule)
	grp.POST("/schedules/trigger", handleConsoleTriggerSchedule)
	grp.POST("/schedules/delete", handleConsoleDeleteSchedule)
	grp.POST("/channels/save", handleConsoleSaveChannel)
	grp.POST("/channels/toggle", handleConsoleToggleChannel)
	grp.POST("/channels/delete", handleConsoleDeleteChannel)
}

func consoleRedirectTarget(status, channel, tab string) string {
	v := url.Values{}
	if strings.TrimSpace(status) != "" {
		v.Set("status", strings.TrimSpace(status))
	}
	if strings.TrimSpace(channel) != "" {
		v.Set("channel", strings.TrimSpace(channel))
	}
	if strings.TrimSpace(tab) != "" && tab != "jobs" {
		v.Set("tab", strings.TrimSpace(tab))
	}
	if enc := v.Encode(); enc != "" {
		return jobsConsoleBase + "?" + enc
	}
	return jobsConsoleBase
}

func handleConsoleIndex(c *gin.Context) {
	claims, ok := guardConsoleClaims(c)
	if !ok {
		return
	}
	if jobsInertia == nil {
		jobsInertia = initJobsInertia()
	}
	tenantID := claims.TenantId
	isSuper := claims.IsSuperAdmin()

	statusFilter := strings.TrimSpace(c.Query("status"))
	channelFilter := strings.TrimSpace(c.Query("channel"))
	tabFilter := strings.TrimSpace(c.Query("tab"))
	ctx := c.Request.Context()

	jobs, err := jobRepo.All(ctx, func(q *gorm.DB) *gorm.DB {
		if !isSuper {
			q = q.Where("tenant_id = ?", tenantID)
		}
		if statusFilter != "" {
			q = q.Where("status = ?", statusFilter)
		}
		if channelFilter != "" {
			q = q.Where("channel = ?", channelFilter)
		}
		return q.Order("id DESC").Limit(100)
	})
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "query jobs failed"})
		return
	}
	jobItems := make([]jobListRowDTO, 0, len(jobs))
	for _, j := range jobs {
		jobItems = append(jobItems, j.toListRowDTO())
	}

	scheds, _ := schedRepo.All(ctx, func(q *gorm.DB) *gorm.DB {
		if !isSuper {
			q = q.Where("tenant_id = ?", tenantID)
		}
		return q.Order("id DESC").Limit(50)
	})
	schedItems := make([]scheduleRowDTO, 0, len(scheds))
	for _, s := range scheds {
		schedItems = append(schedItems, s.toRowDTO())
	}

	channelItems, _ := buildChannelDTOs(ctx, tenantID, isSuper)

	// 多容器节点拓扑仅平台超管可见（避免向租户管理员暴露跨租户集群节点/频道名）
	workerItems := make([]workerNodeDTO, 0)
	onlineWorkers := 0
	if isSuper {
		var workerRows []WorkerNode
		_ = ormDB.WithContext(ctx).Order("last_heartbeat_at DESC").Limit(50).Find(&workerRows).Error
		now := time.Now()
		for _, w := range workerRows {
			dto := w.toDTO(now)
			if dto.Online {
				onlineWorkers++
			}
			workerItems = append(workerItems, dto)
		}
	}

	countByStatus := func(st string) int64 {
		cnt, _ := jobRepo.Count(ctx, func(q *gorm.DB) *gorm.DB {
			if !isSuper {
				q = q.Where("tenant_id = ?", tenantID)
			}
			if st != "" {
				q = q.Where("status = ?", st)
			}
			return q
		})
		return cnt
	}

	jobsInertia.Render(c, "Console/Index", pfinertia.Props{
		"jobs":      jobItems,
		"schedules": schedItems,
		"channels":  channelItems,
		"workers":   workerItems,
		"filters": map[string]any{
			"status":  statusFilter,
			"channel": channelFilter,
			"tab":     tabFilter,
		},
		"stats": map[string]any{
			"total":         countByStatus(""),
			"pending":       countByStatus("pending"),
			"running":       countByStatus("running"),
			"done":          countByStatus("done"),
			"dead":          countByStatus("dead"),
			"canceled":      countByStatus("canceled"),
			"schedules":     len(schedItems),
			"channels":      len(channelItems),
			"onlineWorkers": onlineWorkers,
		},
	})
}

func handleConsoleJobRuns(c *gin.Context) {
	claims, ok := guardConsoleClaims(c)
	if !ok {
		return
	}
	id, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil || id <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "bad id"})
		return
	}
	j, err := jobRepo.Find(c.Request.Context(), id)
	if err != nil || j == nil || (!claims.IsSuperAdmin() && j.TenantID != claims.TenantId) {
		c.JSON(http.StatusNotFound, gin.H{"error": "job not found"})
		return
	}
	var runs []JobRun
	_ = ormDB.WithContext(c.Request.Context()).Where("job_id = ?", id).Order("id DESC").Limit(50).Find(&runs).Error
	items := make([]jobRunDTO, 0, len(runs))
	for _, r := range runs {
		items = append(items, r.toDTO())
	}
	c.JSON(http.StatusOK, gin.H{"job": j.toDetailDTO(), "items": items})
}

func handleConsoleRetry(c *gin.Context) {
	claims, ok := guardConsoleClaims(c)
	if !ok {
		return
	}
	var in struct {
		ID      int64  `json:"id"`
		Status  string `json:"status"`
		Channel string `json:"channel"`
	}
	if err := c.ShouldBindJSON(&in); err != nil || in.ID <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "valid job id required"})
		return
	}
	err := retrySingleJob(c.Request.Context(), in.ID, claims.TenantId, claims.IsSuperAdmin())
	if err != nil {
		if errors.Is(err, errDedupeConflict) {
			jobsInertia.SetFlash(c, "error", fmt.Sprintf("任务 #%d 存在同 dedupeKey 的运行中/待执行任务，跳过重试", in.ID))
			jobsInertia.Redirect(c, consoleRedirectTarget(in.Status, in.Channel, "jobs"))
			return
		}
		if errors.Is(err, errJobNotFound) {
			c.JSON(http.StatusNotFound, gin.H{"error": "retryable job not found"})
			return
		}
		c.JSON(http.StatusInternalServerError, gin.H{"error": "retry failed"})
		return
	}
	jobsInertia.SetFlash(c, "success", fmt.Sprintf("任务 #%d 已重新入队待执行", in.ID))
	jobsInertia.Redirect(c, consoleRedirectTarget(in.Status, in.Channel, "jobs"))
}

func handleConsoleCancel(c *gin.Context) {
	claims, ok := guardConsoleClaims(c)
	if !ok {
		return
	}
	var in struct {
		ID      int64  `json:"id"`
		Status  string `json:"status"`
		Channel string `json:"channel"`
	}
	if err := c.ShouldBindJSON(&in); err != nil || in.ID <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "valid job id required"})
		return
	}
	err := cancelSingleJob(c.Request.Context(), in.ID, claims.TenantId, claims.IsSuperAdmin())
	if err != nil {
		if errors.Is(err, errJobNotFound) {
			c.JSON(http.StatusNotFound, gin.H{"error": "active job not found"})
			return
		}
		c.JSON(http.StatusInternalServerError, gin.H{"error": "cancel failed"})
		return
	}
	jobsInertia.SetFlash(c, "success", fmt.Sprintf("任务 #%d 已取消", in.ID))
	jobsInertia.Redirect(c, consoleRedirectTarget(in.Status, in.Channel, "jobs"))
}

func handleConsoleDLQReplay(c *gin.Context) {
	claims, ok := guardConsoleClaims(c)
	if !ok {
		return
	}
	var in struct {
		Channel string `json:"channel"`
		Status  string `json:"status"`
	}
	if err := c.ShouldBindJSON(&in); err != nil && !errors.Is(err, io.EOF) {
		jobsInertia.SetFlash(c, "error", "请求格式无效")
		jobsInertia.Redirect(c, consoleRedirectTarget("", "", "jobs"))
		return
	}
	res, err := replayDLQBatch(c.Request.Context(), claims.TenantId, claims.IsSuperAdmin(), nil, in.Channel, "", 100)
	if err != nil {
		jobsInertia.SetFlash(c, "error", "批量重放死信失败")
	} else if res.Skipped > 0 {
		jobsInertia.SetFlash(c, "success", fmt.Sprintf("已重放 %d 条死信任务（跳过 %d 条 dedupeKey 冲突）", res.Replayed, res.Skipped))
	} else {
		jobsInertia.SetFlash(c, "success", fmt.Sprintf("已重放 %d 条死信任务", res.Replayed))
	}
	jobsInertia.Redirect(c, consoleRedirectTarget(in.Status, in.Channel, "jobs"))
}

func handleConsoleCreateSchedule(c *gin.Context) {
	claims, ok := guardConsoleClaims(c)
	if !ok {
		return
	}
	var in struct {
		Name            string `json:"name"`
		Cron            string `json:"cron"`
		Type            string `json:"type"`
		Channel         string `json:"channel"`
		Priority        *int   `json:"priority"`
		Timezone        string `json:"timezone"`
		MisfirePolicy   string `json:"misfirePolicy"`
		OverlapPolicy   string `json:"overlapPolicy"`
		MaxAttempts     int    `json:"maxAttempts"`
		TimeoutSec      int    `json:"timeoutSec"`
		BackoffStrategy string `json:"backoffStrategy"`
		Payload         string `json:"payload"`
		Webhook         string `json:"webhook"`
	}
	if err := c.ShouldBindJSON(&in); err != nil || strings.TrimSpace(in.Name) == "" || strings.TrimSpace(in.Cron) == "" || strings.TrimSpace(in.Type) == "" || strings.TrimSpace(in.Webhook) == "" {
		jobsInertia.SetFlash(c, "error", "请填写完整的名称、Cron、类型和 Webhook")
		jobsInertia.Redirect(c, consoleRedirectTarget("", "", "schedules"))
		return
	}
	in.Webhook = strings.TrimSpace(in.Webhook)
	if err := validateWebhook(in.Webhook); err != nil {
		jobsInertia.SetFlash(c, "error", err.Error())
		jobsInertia.Redirect(c, consoleRedirectTarget("", "", "schedules"))
		return
	}
	if platformWebhook(in.Webhook) && !claims.IsSuperAdmin() {
		jobsInertia.SetFlash(c, "error", "内部服务 Webhook 仅平台超管可配置")
		jobsInertia.Redirect(c, consoleRedirectTarget("", "", "schedules"))
		return
	}
	if _, err := cron.ParseStandard(strings.TrimSpace(in.Cron)); err != nil {
		jobsInertia.SetFlash(c, "error", "Cron 表达式无效（需标准 5 段格式）")
		jobsInertia.Redirect(c, consoleRedirectTarget("", "", "schedules"))
		return
	}
	chName, err := normalizeChannelName(in.Channel)
	if err != nil {
		jobsInertia.SetFlash(c, "error", err.Error())
		jobsInertia.Redirect(c, consoleRedirectTarget("", "", "schedules"))
		return
	}
	tz, _, err := validateTimezone(in.Timezone)
	if err != nil {
		jobsInertia.SetFlash(c, "error", err.Error())
		jobsInertia.Redirect(c, consoleRedirectTarget("", "", "schedules"))
		return
	}
	prio, err := normalizePriority(in.Priority, defaultPriority)
	if err != nil {
		jobsInertia.SetFlash(c, "error", err.Error())
		jobsInertia.Redirect(c, consoleRedirectTarget("", "", "schedules"))
		return
	}
	mf, err := normalizeMisfirePolicy(in.MisfirePolicy)
	if err != nil {
		jobsInertia.SetFlash(c, "error", err.Error())
		jobsInertia.Redirect(c, consoleRedirectTarget("", "", "schedules"))
		return
	}
	ov, err := normalizeOverlapPolicy(in.OverlapPolicy)
	if err != nil {
		jobsInertia.SetFlash(c, "error", err.Error())
		jobsInertia.Redirect(c, consoleRedirectTarget("", "", "schedules"))
		return
	}
	if in.MaxAttempts != 0 {
		if _, err := normalizeMaxAttempts(in.MaxAttempts, defaultMaxAttempts); err != nil {
			jobsInertia.SetFlash(c, "error", err.Error())
			jobsInertia.Redirect(c, consoleRedirectTarget("", "", "schedules"))
			return
		}
	}
	if in.TimeoutSec != 0 {
		if _, err := normalizeTimeoutSec(in.TimeoutSec, defaultTimeoutSec); err != nil {
			jobsInertia.SetFlash(c, "error", err.Error())
			jobsInertia.Redirect(c, consoleRedirectTarget("", "", "schedules"))
			return
		}
	}
	if strings.TrimSpace(in.BackoffStrategy) != "" {
		if _, err := normalizeBackoffStrategy(in.BackoffStrategy, "exponential"); err != nil {
			jobsInertia.SetFlash(c, "error", err.Error())
			jobsInertia.Redirect(c, consoleRedirectTarget("", "", "schedules"))
			return
		}
	}
	now := time.Now()
	nextRun, nrErr := computeScheduleNextRun(strings.TrimSpace(in.Cron), tz, now, nil)
	if nrErr != nil {
		jobsInertia.SetFlash(c, "error", nrErr.Error())
		jobsInertia.Redirect(c, consoleRedirectTarget("", "", "schedules"))
		return
	}

	var s *Schedule
	txErr := pform.Transaction(c.Request.Context(), ormDB, func(tx *gorm.DB) error {
		chDef, err := resolveAccessibleChannelTx(c.Request.Context(), tx, chName, claims.TenantId, claims.IsSuperAdmin())
		if err != nil {
			return err
		}
		maxAtt, _ := normalizeMaxAttempts(in.MaxAttempts, chDef.DefaultMaxAttempts)
		timeout, _ := normalizeTimeoutSec(in.TimeoutSec, chDef.DefaultTimeoutSec)
		bs, _ := normalizeBackoffStrategy(in.BackoffStrategy, chDef.BackoffStrategy)
		s = &Schedule{
			Name:            strings.TrimSpace(in.Name),
			Cron:            strings.TrimSpace(in.Cron),
			Type:            strings.TrimSpace(in.Type),
			Channel:         chName,
			Priority:        prio,
			Timezone:        tz,
			MisfirePolicy:   mf,
			OverlapPolicy:   ov,
			MaxAttempts:     maxAtt,
			TimeoutSec:      timeout,
			BackoffStrategy: bs,
			BaseBackoffSec:  chDef.BaseBackoffSec,
			Payload:         in.Payload,
			Webhook:         in.Webhook,
			Enabled:         true,
			NextRunAt:       &nextRun,
			TenantID:        claims.TenantId,
		}
		return schedRepo.WithTx(tx).Create(c.Request.Context(), s)
	})
	if txErr != nil {
		if errors.Is(txErr, errChannelForbidden) {
			jobsInertia.SetFlash(c, "error", "所选频道不存在或无权访问")
		} else {
			jobsInertia.SetFlash(c, "error", "创建计划失败（名称需唯一）")
		}
	} else {
		jobsInertia.SetFlash(c, "success", fmt.Sprintf("定时计划 %q 已创建", s.Name))
	}
	jobsInertia.Redirect(c, consoleRedirectTarget("", "", "schedules"))
}

func handleConsoleToggleSchedule(c *gin.Context) {
	claims, ok := guardConsoleClaims(c)
	if !ok {
		return
	}
	var in struct {
		ID      int64 `json:"id"`
		Enabled bool  `json:"enabled"`
	}
	if err := c.ShouldBindJSON(&in); err != nil || in.ID <= 0 {
		jobsInertia.SetFlash(c, "error", "参数无效")
		jobsInertia.Redirect(c, consoleRedirectTarget("", "", "schedules"))
		return
	}
	var existing Schedule
	q := ormDB.WithContext(c.Request.Context()).Where("id = ?", in.ID)
	if !claims.IsSuperAdmin() {
		q = q.Where("tenant_id = ?", claims.TenantId)
	}
	if err := q.First(&existing).Error; err != nil {
		jobsInertia.SetFlash(c, "error", "未找到定时计划")
		jobsInertia.Redirect(c, consoleRedirectTarget("", "", "schedules"))
		return
	}
	updates := map[string]any{"enabled": in.Enabled}
	if in.Enabled && !existing.Enabled {
		now := time.Now()
		updates["last_run_at"] = now
		if nr, err := computeScheduleNextRun(existing.Cron, existing.Timezone, now, nil); err == nil {
			updates["next_run_at"] = nr
		}
	}
	uq := ormDB.WithContext(c.Request.Context()).Model(&Schedule{}).Where("id = ?", in.ID)
	if !claims.IsSuperAdmin() {
		uq = uq.Where("tenant_id = ?", claims.TenantId)
	}
	res := uq.Updates(updates)
	if res.Error != nil || res.RowsAffected == 0 {
		jobsInertia.SetFlash(c, "error", "更新定时计划失败")
	} else if in.Enabled {
		jobsInertia.SetFlash(c, "success", fmt.Sprintf("计划 #%d 已启用", in.ID))
	} else {
		jobsInertia.SetFlash(c, "success", fmt.Sprintf("计划 #%d 已停用", in.ID))
	}
	jobsInertia.Redirect(c, consoleRedirectTarget("", "", "schedules"))
}

func handleConsoleTriggerSchedule(c *gin.Context) {
	claims, ok := guardConsoleClaims(c)
	if !ok {
		return
	}
	var in struct {
		ID int64 `json:"id"`
	}
	if err := c.ShouldBindJSON(&in); err != nil || in.ID <= 0 {
		jobsInertia.SetFlash(c, "error", "参数无效")
		jobsInertia.Redirect(c, consoleRedirectTarget("", "", "schedules"))
		return
	}
	job, err := triggerScheduleAtomic(c.Request.Context(), in.ID, claims.TenantId, claims.IsSuperAdmin(), "manual:"+claims.Username)
	if err != nil {
		if errors.Is(err, errScheduleSkipped) {
			jobsInertia.SetFlash(c, "error", "该计划已有运行中/待执行任务（overlapPolicy=skip），本次已跳过")
		} else {
			jobsInertia.SetFlash(c, "error", "手动触发失败")
		}
	} else {
		jobsInertia.SetFlash(c, "success", fmt.Sprintf("计划 #%d 已手动触发，生成任务 #%d", in.ID, job.ID))
	}
	jobsInertia.Redirect(c, consoleRedirectTarget("", "", "schedules"))
}

func handleConsoleDeleteSchedule(c *gin.Context) {
	claims, ok := guardConsoleClaims(c)
	if !ok {
		return
	}
	var in struct {
		ID int64 `json:"id"`
	}
	if err := c.ShouldBindJSON(&in); err != nil || in.ID <= 0 {
		jobsInertia.SetFlash(c, "error", "参数无效")
		jobsInertia.Redirect(c, consoleRedirectTarget("", "", "schedules"))
		return
	}
	q := ormDB.WithContext(c.Request.Context()).Where("id = ?", in.ID)
	if !claims.IsSuperAdmin() {
		q = q.Where("tenant_id = ?", claims.TenantId)
	}
	res := q.Delete(&Schedule{})
	if res.Error != nil || res.RowsAffected == 0 {
		jobsInertia.SetFlash(c, "error", "删除失败")
	} else {
		jobsInertia.SetFlash(c, "success", fmt.Sprintf("定时计划 #%d 已删除", in.ID))
	}
	jobsInertia.Redirect(c, consoleRedirectTarget("", "", "schedules"))
}

func handleConsoleSaveChannel(c *gin.Context) {
	claims, ok := guardConsoleClaims(c)
	if !ok {
		return
	}
	var in struct {
		Name               string `json:"name"`
		Description        string `json:"description"`
		MaxConcurrency     int    `json:"maxConcurrency"`
		RateLimitPerMin    int    `json:"rateLimitPerMin"`
		DefaultTimeoutSec  int    `json:"defaultTimeoutSec"`
		DefaultMaxAttempts int    `json:"defaultMaxAttempts"`
		BackoffStrategy    string `json:"backoffStrategy"`
		BaseBackoffSec     int    `json:"baseBackoffSec"`
	}
	if err := c.ShouldBindJSON(&in); err != nil || strings.TrimSpace(in.Name) == "" {
		jobsInertia.SetFlash(c, "error", "请填写合法频道名称（小写字母/数字/-/_）")
		jobsInertia.Redirect(c, consoleRedirectTarget("", "", "channels"))
		return
	}
	name, err := normalizeChannelName(in.Name)
	if err != nil {
		jobsInertia.SetFlash(c, "error", err.Error())
		jobsInertia.Redirect(c, consoleRedirectTarget("", "", "channels"))
		return
	}
	if in.MaxConcurrency < 1 || in.MaxConcurrency > maxChannelMaxCon {
		jobsInertia.SetFlash(c, "error", "全局最大并发需在 1..256 之间")
		jobsInertia.Redirect(c, consoleRedirectTarget("", "", "channels"))
		return
	}
	if in.RateLimitPerMin < 0 || in.RateLimitPerMin > 100000 {
		jobsInertia.SetFlash(c, "error", "每分钟限流需在 0..100000 之间")
		jobsInertia.Redirect(c, consoleRedirectTarget("", "", "channels"))
		return
	}
	timeout, err := normalizeTimeoutSec(in.DefaultTimeoutSec, defaultTimeoutSec)
	if err != nil {
		jobsInertia.SetFlash(c, "error", err.Error())
		jobsInertia.Redirect(c, consoleRedirectTarget("", "", "channels"))
		return
	}
	maxAtt, err := normalizeMaxAttempts(in.DefaultMaxAttempts, defaultMaxAttempts)
	if err != nil {
		jobsInertia.SetFlash(c, "error", err.Error())
		jobsInertia.Redirect(c, consoleRedirectTarget("", "", "channels"))
		return
	}
	bs, err := normalizeBackoffStrategy(in.BackoffStrategy, "exponential")
	if err != nil {
		jobsInertia.SetFlash(c, "error", err.Error())
		jobsInertia.Redirect(c, consoleRedirectTarget("", "", "channels"))
		return
	}
	baseB, err := normalizeBaseBackoffSec(in.BaseBackoffSec, defaultBaseBackoff)
	if err != nil {
		jobsInertia.SetFlash(c, "error", err.Error())
		jobsInertia.Redirect(c, consoleRedirectTarget("", "", "channels"))
		return
	}
	now := time.Now()
	ch := JobChannel{
		Name:               name,
		Description:        strings.TrimSpace(in.Description),
		MaxConcurrency:     in.MaxConcurrency,
		RateLimitPerMin:    in.RateLimitPerMin,
		DefaultTimeoutSec:  timeout,
		DefaultMaxAttempts: maxAtt,
		BackoffStrategy:    bs,
		BaseBackoffSec:     baseB,
		TenantID:           claims.TenantId,
		CreatedAt:          now,
		UpdatedAt:          now,
	}
	if _, err := upsertChannelAtomic(c.Request.Context(), ch, nil, claims.TenantId, claims.IsSuperAdmin()); err != nil {
		if errors.Is(err, errChannelPrefix) {
			jobsInertia.SetFlash(c, "error", fmt.Sprintf("租户私有频道名称必须以 t%d- 开头", claims.TenantId))
		} else if errors.Is(err, errChannelForbidden) {
			jobsInertia.SetFlash(c, "error", "无权修改全局或跨租户频道")
		} else {
			jobsInertia.SetFlash(c, "error", "保存频道失败")
		}
	} else {
		jobsInertia.SetFlash(c, "success", fmt.Sprintf("频道 %q 配置已保存", name))
	}
	jobsInertia.Redirect(c, consoleRedirectTarget("", "", "channels"))
}

func handleConsoleToggleChannel(c *gin.Context) {
	claims, ok := guardConsoleClaims(c)
	if !ok {
		return
	}
	var in struct {
		Name   string `json:"name"`
		Paused bool   `json:"paused"`
	}
	if err := c.ShouldBindJSON(&in); err != nil || strings.TrimSpace(in.Name) == "" {
		jobsInertia.SetFlash(c, "error", "参数无效")
		jobsInertia.Redirect(c, consoleRedirectTarget("", "", "channels"))
		return
	}
	name, err := normalizeChannelName(in.Name)
	if err != nil {
		jobsInertia.SetFlash(c, "error", err.Error())
		jobsInertia.Redirect(c, consoleRedirectTarget("", "", "channels"))
		return
	}
	uq := ormDB.WithContext(c.Request.Context()).Model(&JobChannel{}).Where("name = ?", name)
	if !claims.IsSuperAdmin() {
		uq = uq.Where("tenant_id = ?", claims.TenantId)
	}
	res := uq.Updates(map[string]any{"paused": in.Paused, "updated_at": time.Now()})
	if res.Error != nil || res.RowsAffected == 0 {
		jobsInertia.SetFlash(c, "error", "无权操作该频道或频道不存在")
		jobsInertia.Redirect(c, consoleRedirectTarget("", "", "channels"))
		return
	}
	if in.Paused {
		jobsInertia.SetFlash(c, "success", fmt.Sprintf("频道 %q 已暂停消费", name))
	} else {
		jobsInertia.SetFlash(c, "success", fmt.Sprintf("频道 %q 已恢复消费", name))
	}
	jobsInertia.Redirect(c, consoleRedirectTarget("", "", "channels"))
}

func handleConsoleDeleteChannel(c *gin.Context) {
	claims, ok := guardConsoleClaims(c)
	if !ok {
		return
	}
	var in struct {
		Name string `json:"name"`
	}
	if err := c.ShouldBindJSON(&in); err != nil || strings.TrimSpace(in.Name) == "" {
		jobsInertia.SetFlash(c, "error", "参数无效")
		jobsInertia.Redirect(c, consoleRedirectTarget("", "", "channels"))
		return
	}
	name, err := normalizeChannelName(in.Name)
	if err != nil || name == defaultChannelName {
		jobsInertia.SetFlash(c, "error", "默认频道不可删除")
		jobsInertia.Redirect(c, consoleRedirectTarget("", "", "channels"))
		return
	}
	if err := deleteChannelAtomic(c.Request.Context(), name, claims.TenantId, claims.IsSuperAdmin()); err != nil {
		switch {
		case errors.Is(err, errChannelForbidden):
			jobsInertia.SetFlash(c, "error", "无权删除全局或跨租户频道")
		case errors.Is(err, errChannelInUse):
			jobsInertia.SetFlash(c, "error", fmt.Sprintf("频道 %q 仍有历史任务或定时计划引用，无法删除", name))
		default:
			jobsInertia.SetFlash(c, "error", "删除失败")
		}
	} else {
		jobsInertia.SetFlash(c, "success", fmt.Sprintf("频道 %q 已删除", name))
	}
	jobsInertia.Redirect(c, consoleRedirectTarget("", "", "channels"))
}
