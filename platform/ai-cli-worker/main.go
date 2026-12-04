package main

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/gorilla/websocket"
)

type ptyHandle interface {
	io.ReadWriteCloser
	Resize(cols, rows uint16) error
	Wait() error
}

type wsMsg struct {
	Type string `json:"type"`           // input | resize | output | exit | error
	Data string `json:"data,omitempty"` // 终端字节流文本
	Cols uint16 `json:"cols,omitempty"`
	Rows uint16 `json:"rows,omitempty"`
	Code int    `json:"code,omitempty"`
}

var (
	draining atomic.Bool
	upgrader = websocket.Upgrader{
		CheckOrigin: func(*http.Request) bool { return true }, // 仅在内网受 AI_CLI_WORKER_TOKEN 保护，外部入口由 svc-ai 验签+一次性票据把关
	}
)

func main() {
	storeDir := envOrDefault("CLI_STORE_DIR", "/data/cli")
	workRoot := envOrDefault("WORK_ROOT", "/tmp/ai-cli-runs")
	concurrency, _ := strconv.Atoi(envOrDefault("RUNNER_CONCURRENCY", "1"))
	token := strings.TrimSpace(os.Getenv("AI_CLI_WORKER_TOKEN"))

	mgr := newWorkerManager(storeDir, workRoot, concurrency)
	if err := mgr.ensureStoreAndABI(); err != nil {
		log.Fatalf("init cli store: %v", err)
	}

	mux := newWorkerMux(mgr, token)
	port := envOrDefault("PORT", "8080")
	srv := &http.Server{Addr: ":" + port, Handler: mux}

	go func() {
		log.Printf("ai-cli-worker listening on :%s (store=%s, concurrency=%d)", port, storeDir, concurrency)
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatal(err)
		}
	}()

	ch := make(chan os.Signal, 1)
	signal.Notify(ch, syscall.SIGINT, syscall.SIGTERM)
	<-ch
	draining.Store(true)
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	_ = srv.Shutdown(ctx)
}

func newWorkerMux(mgr *WorkerManager, workerToken string) http.Handler {
	mux := http.NewServeMux()

	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	})
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, _ *http.Request) {
		if draining.Load() {
			writeJSON(w, http.StatusServiceUnavailable, map[string]any{"ok": false, "reason": "draining"})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	})

	auth := func(next http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if workerToken == "" {
				writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "AI_CLI_WORKER_TOKEN not configured"})
				return
			}
			got := strings.TrimSpace(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
			if subtle.ConstantTimeCompare([]byte(got), []byte(workerToken)) != 1 {
				writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "unauthorized worker token"})
				return
			}
			next(w, r)
		}
	}

	mux.HandleFunc("GET /v1/runners", auth(func(w http.ResponseWriter, r *http.Request) {
		runners, proxy := mgr.inspectAll(r.Context())
		writeJSON(w, http.StatusOK, map[string]any{
			"runners":     runners,
			"proxy":       proxy,
			"storeDir":    mgr.storeDir,
			"concurrency": mgr.concurrency,
		})
	}))

	mux.HandleFunc("POST /v1/runners/{id}/install", auth(func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		var in struct {
			Action string `json:"action"`
		}
		_ = json.NewDecoder(r.Body).Decode(&in)
		if err := mgr.triggerInstall(id, strings.TrimSpace(in.Action)); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusAccepted, map[string]any{"ok": true, "runner": id, "action": in.Action})
	}))

	mux.HandleFunc("GET /v1/runners/{id}/logs", auth(func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		running, action, logs, lastErr, ok := mgr.installLogs(id)
		if !ok {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": "unknown runner"})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"runner":  id,
			"running": running,
			"action":  action,
			"logs":    logs,
			"error":   lastErr,
		})
	}))

	mux.HandleFunc("POST /v1/execute", auth(func(w http.ResponseWriter, r *http.Request) {
		var in ExecuteRequest
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid json"})
			return
		}
		res, err := mgr.executeTask(r.Context(), in)
		if err != nil {
			writeJSON(w, http.StatusUnprocessableEntity, map[string]any{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, res)
	}))

	// WebSocket 真 PTY 交互式终端（支持一键登录预设指令与受限维护 Shell）
	mux.HandleFunc("GET /v1/pty/ws", auth(func(w http.ResponseWriter, r *http.Request) {
		preset := strings.TrimSpace(r.URL.Query().Get("preset"))
		if preset == "" {
			preset = "shell"
		}
		cols, _ := strconv.Atoi(r.URL.Query().Get("cols"))
		rows, _ := strconv.Atoi(r.URL.Query().Get("rows"))

		cmd, banner, err := mgr.buildPresetCommand(preset)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}

		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()

		var wsWriteMu sync.Mutex
		sendFrame := func(m wsMsg) error {
			wsWriteMu.Lock()
			defer wsWriteMu.Unlock()
			_ = conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
			return conn.WriteJSON(m)
		}

		_ = sendFrame(wsMsg{Type: "output", Data: banner})

		ptmx, err := startPTYProcess(cmd, uint16(cols), uint16(rows))
		if err != nil {
			_ = sendFrame(wsMsg{Type: "error", Data: "启动终端失败: " + err.Error() + "\r\n"})
			return
		}
		defer ptmx.Close()

		var lastActive atomic.Int64
		lastActive.Store(time.Now().UnixNano())
		done := make(chan struct{})

		// 空闲 10 分钟自动回收终端会话
		go func() {
			ticker := time.NewTicker(15 * time.Second)
			defer ticker.Stop()
			for {
				select {
				case <-done:
					return
				case <-ticker.C:
					if time.Since(time.Unix(0, lastActive.Load())) > 10*time.Minute {
						_ = sendFrame(wsMsg{Type: "output", Data: "\r\n[会话空闲满 10 分钟，自动断开]\r\n"})
						_ = ptmx.Close()
						_ = conn.Close()
						return
					}
				}
			}
		}()

		// PTY -> WebSocket
		go func() {
			defer close(done)
			buf := make([]byte, 4096)
			for {
				n, rerr := ptmx.Read(buf)
				if n > 0 {
					lastActive.Store(time.Now().UnixNano())
					if sendFrame(wsMsg{Type: "output", Data: string(buf[:n])}) != nil {
						return
					}
				}
				if rerr != nil {
					_ = ptmx.Wait()
					_ = sendFrame(wsMsg{Type: "exit", Code: 0})
					_ = conn.Close()
					return
				}
			}
		}()

		// WebSocket -> PTY
		for {
			var in wsMsg
			if err := conn.ReadJSON(&in); err != nil {
				break
			}
			lastActive.Store(time.Now().UnixNano())
			switch in.Type {
			case "input":
				if in.Data != "" {
					_, _ = ptmx.Write([]byte(in.Data))
				}
			case "resize":
				_ = ptmx.Resize(in.Cols, in.Rows)
			}
		}
	}))

	return mux
}

func (m *WorkerManager) buildPresetCommand(preset string) (*exec.Cmd, string, error) {
	workspace := filepath.Join(m.storeDir, "workspace")
	_ = os.MkdirAll(workspace, 0o755)

	if preset == "shell" {
		shellBin := "bash"
		args := []string{"-l"}
		if runtime.GOOS == "windows" {
			shellBin = "cmd.exe"
			args = []string{"/Q"}
		}
		cmd := exec.Command(shellBin, args...)
		cmd.Dir = workspace
		cmd.Env = m.buildChildEnv("")
		return cmd, "\x1b[36m● PlatFarm AI CLI 隔离维护终端（持久化卷 /data/cli，不含核心库权限）\x1b[0m\r\n", nil
	}

	spec, ok := findRunnerSpec(preset)
	if !ok {
		return nil, "", fmt.Errorf("unknown terminal preset %q", preset)
	}
	bin := m.resolveBinary(spec)
	if bin == "" {
		return nil, "", fmt.Errorf("%s 尚未安装，请先点击卡片上的「一键安装」", spec.Title)
	}
	args := spec.LoginPreset[1:]
	cmd := exec.Command(bin, args...)
	cmd.Dir = workspace
	cmd.Env = m.buildChildEnv(spec.ID)
	banner := fmt.Sprintf("\x1b[32m● 正在启动 %s 官方交互授权: %s\x1b[0m\r\n\x1b[90m提示：若终端输出授权链接或设备码，可直接点击上方智能辅助栏一键打开或粘贴回调码。\x1b[0m\r\n\r\n",
		spec.Title, strings.Join(spec.LoginPreset, " "))
	return cmd, banner, nil
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func envOrDefault(key, def string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return def
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}
