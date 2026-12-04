package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

type RunnerSpec struct {
	ID          string   `json:"id"`
	Title       string   `json:"title"`
	Vendor      string   `json:"vendor"`
	Binary      string   `json:"binary"`
	NPMPackage  string   `json:"npmPackage,omitempty"`
	InstallHint string   `json:"installHint"`
	LoginPreset []string `json:"loginPreset"`
	ProfileRel  string   `json:"profileRel"`
	EnvKeyHint  string   `json:"envKeyHint,omitempty"`
}

var runnerSpecs = []RunnerSpec{
	{
		ID:          "claude",
		Title:       "Claude Code",
		Vendor:      "Anthropic",
		Binary:      "claude",
		NPMPackage:  "@anthropic-ai/claude-code",
		InstallHint: "npm install -g @anthropic-ai/claude-code",
		LoginPreset: []string{"claude", "auth", "login"},
		ProfileRel:  ".claude",
		EnvKeyHint:  "ANTHROPIC_API_KEY",
	},
	{
		ID:          "codex",
		Title:       "Codex CLI",
		Vendor:      "OpenAI",
		Binary:      "codex",
		NPMPackage:  "@openai/codex",
		InstallHint: "npm install -g @openai/codex",
		LoginPreset: []string{"codex", "login", "--device-auth"},
		ProfileRel:  ".codex",
		EnvKeyHint:  "OPENAI_API_KEY",
	},
	{
		ID:          "agy",
		Title:       "Antigravity CLI",
		Vendor:      "Google",
		Binary:      "agy",
		InstallHint: "curl -fsSL https://antigravity.google/cli/install.sh | bash",
		LoginPreset: []string{"agy"},
		ProfileRel:  ".gemini",
		EnvKeyHint:  "GEMINI_API_KEY",
	},
	{
		ID:          "grok",
		Title:       "Grok CLI",
		Vendor:      "xAI",
		Binary:      "grok",
		NPMPackage:  "@xai-official/grok",
		InstallHint: "npm install -g @xai-official/grok",
		LoginPreset: []string{"grok", "login", "--device-auth"},
		ProfileRel:  ".grok",
		EnvKeyHint:  "XAI_API_KEY",
	},
}

func findRunnerSpec(id string) (RunnerSpec, bool) {
	for _, s := range runnerSpecs {
		if s.ID == id {
			return s, true
		}
	}
	return RunnerSpec{}, false
}

type installState struct {
	mu        sync.Mutex
	running   bool
	action    string
	logBuf    bytes.Buffer
	lastErr   string
	updatedAt time.Time
}

func (s *installState) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.logBuf.Len() > 256*1024 {
		s.logBuf.Reset()
	}
	s.updatedAt = time.Now()
	return s.logBuf.Write(p)
}

type RunnerStatus struct {
	ID            string   `json:"id"`
	Title         string   `json:"title"`
	Vendor        string   `json:"vendor"`
	Binary        string   `json:"binary"`
	NPMPackage    string   `json:"npmPackage,omitempty"`
	InstallHint   string   `json:"installHint"`
	LoginCommand  string   `json:"loginCommand"`
	Installed     bool     `json:"installed"`
	Version       string   `json:"version,omitempty"`
	LoggedIn      bool     `json:"loggedIn"`
	Ready         bool     `json:"ready"`
	Installing    bool     `json:"installing"`
	LastInstallOp string   `json:"lastInstallOp,omitempty"`
	LastError     string   `json:"lastError,omitempty"`
	ActiveTasks   int      `json:"activeTasks"`
	LoginPreset   []string `json:"loginPreset"`
}

type ProxyStatus struct {
	Configured bool   `json:"configured"`
	Target     string `json:"target,omitempty"`
	Reachable  bool   `json:"reachable"`
	LatencyMs  int64  `json:"latencyMs,omitempty"`
	Reason     string `json:"reason,omitempty"`
}

type WorkerManager struct {
	storeDir     string
	workRoot     string
	concurrency  int
	installers   map[string]*installState
	semaphores   map[string]chan struct{}
	activeCounts map[string]int
	mu           sync.Mutex
	binOverrides map[string]string // 仅供单元测试替换模拟二进制
}

func newWorkerManager(storeDir, workRoot string, concurrency int) *WorkerManager {
	if concurrency <= 0 {
		concurrency = 1
	}
	m := &WorkerManager{
		storeDir:     storeDir,
		workRoot:     workRoot,
		concurrency:  concurrency,
		installers:   map[string]*installState{},
		semaphores:   map[string]chan struct{}{},
		activeCounts: map[string]int{},
		binOverrides: map[string]string{},
	}
	for _, s := range runnerSpecs {
		m.installers[s.ID] = &installState{}
		m.semaphores[s.ID] = make(chan struct{}, concurrency)
	}
	return m
}

// ensureStoreAndABI 初始化持久化卷目录结构，并在基础镜像跨 Node 大版本升级时自动静默 npm rebuild，零丢失已装包与登录态。
func (m *WorkerManager) ensureStoreAndABI() error {
	dirs := []string{
		filepath.Join(m.storeDir, "npm-global", "bin"),
		filepath.Join(m.storeDir, "local", "bin"),
		filepath.Join(m.storeDir, "profiles", ".local", "bin"),
		filepath.Join(m.storeDir, "profiles", ".claude"),
		filepath.Join(m.storeDir, "profiles", ".codex"),
		filepath.Join(m.storeDir, "profiles", ".gemini", "antigravity-cli"),
		filepath.Join(m.storeDir, "profiles", ".grok"),
		filepath.Join(m.storeDir, "workspace"),
		m.workRoot,
	}
	for _, d := range dirs {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return err
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "node", "-p", "process.versions.modules").Output()
	if err != nil {
		return nil // 测试环境无 node 时跳过 ABI 检查
	}
	curABI := strings.TrimSpace(string(out))
	if curABI == "" {
		return nil
	}
	abiFile := filepath.Join(m.storeDir, ".node-abi")
	prevBytes, _ := os.ReadFile(abiFile)
	prevABI := strings.TrimSpace(string(prevBytes))
	if prevABI != "" && prevABI != curABI {
		if _, statErr := os.Stat(filepath.Join(m.storeDir, "npm-global", "lib", "node_modules")); statErr == nil {
			go func() {
				rctx, rcancel := context.WithTimeout(context.Background(), 3*time.Minute)
				defer rcancel()
				cmd := exec.CommandContext(rctx, "npm", "rebuild", "-g", "--prefix", filepath.Join(m.storeDir, "npm-global"))
				cmd.Env = m.buildChildEnv("")
				_ = cmd.Run()
			}()
		}
	}
	_ = os.WriteFile(abiFile, []byte(curABI+"\n"), 0o644)
	return nil
}

func (m *WorkerManager) storePaths() (npmBin, localBin, profileHome string) {
	profileHome = filepath.Join(m.storeDir, "profiles")
	npmBin = filepath.Join(m.storeDir, "npm-global", "bin")
	localBin = filepath.Join(m.storeDir, "local", "bin")
	return
}

// buildChildEnv 构造严格隔离的子进程环境变量：仅传递安全系统路径、持久化目录与代理，绝不泄露 AI_CLI_WORKER_TOKEN！
func (m *WorkerManager) buildChildEnv(runnerID string) []string {
	npmBin, localBin, profileHome := m.storePaths()
	profileLocalBin := filepath.Join(profileHome, ".local", "bin")
	sysPath := os.Getenv("PATH")
	if sysPath == "" {
		sysPath = os.Getenv("Path")
	}
	sep := string(os.PathListSeparator)
	mergedPath := strings.Join([]string{npmBin, localBin, profileLocalBin, sysPath}, sep)

	kv := map[string]string{
		"PATH":               mergedPath,
		"HOME":               profileHome,
		"NPM_CONFIG_PREFIX":  filepath.Join(m.storeDir, "npm-global"),
		"CLAUDE_CONFIG_DIR":  filepath.Join(profileHome, ".claude"),
		"CODEX_HOME":         filepath.Join(profileHome, ".codex"),
		"LANG":               envOrDefault("LANG", "C.UTF-8"),
		"LC_ALL":             envOrDefault("LC_ALL", "C.UTF-8"),
		"TERM":               "xterm-256color",
		"NODE_USE_ENV_PROXY": "1",
	}
	for _, passthrough := range []string{
		"USER", "TMPDIR", "SystemRoot", "USERPROFILE", "APPDATA", "LOCALAPPDATA", "TEMP", "TMP",
		"HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "NO_PROXY",
		"http_proxy", "https_proxy", "all_proxy", "no_proxy",
	} {
		if v := os.Getenv(passthrough); v != "" {
			kv[passthrough] = v
		}
	}
	// 若显式配置了 PF_OUTBOUND_PROXY，以平台统一代理为准覆盖标准代理变量
	if p := strings.TrimSpace(os.Getenv("PF_OUTBOUND_PROXY")); p != "" {
		kv["HTTP_PROXY"] = p
		kv["HTTPS_PROXY"] = p
		kv["ALL_PROXY"] = p
		kv["http_proxy"] = p
		kv["https_proxy"] = p
		kv["all_proxy"] = p
	}

	switch runnerID {
	case "claude":
		copyIfSet(kv, "ANTHROPIC_API_KEY", "ANTHROPIC_BASE_URL")
	case "codex":
		copyIfSet(kv, "OPENAI_API_KEY", "OPENAI_BASE_URL")
	case "agy":
		copyIfSet(kv, "GEMINI_API_KEY")
	case "grok":
		copyIfSet(kv, "XAI_API_KEY", "GROK_API_KEY", "GROK_BASE_URL")
	}

	out := make([]string, 0, len(kv))
	for k, v := range kv {
		out = append(out, k+"="+v)
	}
	return out
}

func copyIfSet(dst map[string]string, keys ...string) {
	for _, k := range keys {
		if v := os.Getenv(k); v != "" {
			dst[k] = v
		}
	}
}

func (m *WorkerManager) resolveBinary(spec RunnerSpec) string {
	m.mu.Lock()
	override := m.binOverrides[spec.ID]
	m.mu.Unlock()
	if override != "" {
		return override
	}
	npmBin, localBin, profileHome := m.storePaths()
	candidates := []string{
		filepath.Join(npmBin, spec.Binary),
		filepath.Join(localBin, spec.Binary),
		filepath.Join(profileHome, ".local", "bin", spec.Binary),
	}
	for _, c := range candidates {
		if st, err := os.Stat(c); err == nil && !st.IsDir() {
			return c
		}
		if st, err := os.Stat(c + ".cmd"); err == nil && !st.IsDir() {
			return c + ".cmd"
		}
	}
	if lp, err := exec.LookPath(spec.Binary); err == nil {
		return lp
	}
	return ""
}

func (m *WorkerManager) detectLoggedIn(spec RunnerSpec) bool {
	if spec.EnvKeyHint != "" && strings.TrimSpace(os.Getenv(spec.EnvKeyHint)) != "" {
		return true
	}
	_, _, profileHome := m.storePaths()
	dir := filepath.Join(profileHome, spec.ProfileRel)
	hasAuthFile := false
	_ = filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		name := strings.ToLower(d.Name())
		if strings.Contains(name, "auth") || strings.Contains(name, "cred") ||
			strings.Contains(name, "token") || strings.Contains(name, "oauth") ||
			strings.Contains(name, "account") || name == ".claude.json" || name == "config.json" {
			if info, ierr := d.Info(); ierr == nil && info.Size() > 8 {
				hasAuthFile = true
				return filepath.SkipAll
			}
		}
		return nil
	})
	if hasAuthFile {
		return true
	}
	// Claude Code 有时将 .claude.json 写在 HOME 根目录
	if spec.ID == "claude" {
		if st, err := os.Stat(filepath.Join(profileHome, ".claude.json")); err == nil && st.Size() > 16 {
			return true
		}
	}
	return false
}

func (m *WorkerManager) inspectRunner(ctx context.Context, spec RunnerSpec) RunnerStatus {
	st := RunnerStatus{
		ID:           spec.ID,
		Title:        spec.Title,
		Vendor:       spec.Vendor,
		Binary:       spec.Binary,
		NPMPackage:   spec.NPMPackage,
		InstallHint:  spec.InstallHint,
		LoginCommand: strings.Join(spec.LoginPreset, " "),
		LoginPreset:  spec.LoginPreset,
	}

	inst := m.installers[spec.ID]
	inst.mu.Lock()
	st.Installing = inst.running
	st.LastInstallOp = inst.action
	st.LastError = inst.lastErr
	inst.mu.Unlock()

	m.mu.Lock()
	st.ActiveTasks = m.activeCounts[spec.ID]
	m.mu.Unlock()

	bin := m.resolveBinary(spec)
	if bin != "" {
		vctx, cancel := context.WithTimeout(ctx, 2500*time.Millisecond)
		defer cancel()
		cmd := exec.CommandContext(vctx, bin, "--version")
		cmd.Env = m.buildChildEnv(spec.ID)
		if out, err := cmd.CombinedOutput(); err == nil {
			st.Installed = true
			lines := strings.Split(strings.TrimSpace(stripANSI(string(out))), "\n")
			if len(lines) > 0 {
				st.Version = strings.TrimSpace(lines[0])
			}
		}
	}
	st.LoggedIn = m.detectLoggedIn(spec)
	st.Ready = st.Installed && st.LoggedIn && !st.Installing
	return st
}

func (m *WorkerManager) inspectAll(ctx context.Context) ([]RunnerStatus, ProxyStatus) {
	var wg sync.WaitGroup
	out := make([]RunnerStatus, len(runnerSpecs))
	for i, spec := range runnerSpecs {
		wg.Add(1)
		go func(idx int, s RunnerSpec) {
			defer wg.Done()
			out[idx] = m.inspectRunner(ctx, s)
		}(i, spec)
	}
	proxy := checkOutboundProxy(1500 * time.Millisecond)
	wg.Wait()
	return out, proxy
}

func (m *WorkerManager) triggerInstall(runnerID, action string) error {
	spec, ok := findRunnerSpec(runnerID)
	if !ok {
		return fmt.Errorf("unsupported runner %q", runnerID)
	}
	if action == "" {
		action = "install"
	}
	if action != "install" && action != "upgrade" && action != "uninstall" {
		return fmt.Errorf("invalid action %q (want install|upgrade|uninstall)", action)
	}

	inst := m.installers[runnerID]
	inst.mu.Lock()
	if inst.running {
		inst.mu.Unlock()
		return fmt.Errorf("%s 正在执行 %s，请稍候", spec.Title, inst.action)
	}
	inst.running = true
	inst.action = action
	inst.lastErr = ""
	inst.logBuf.Reset()
	_, _ = fmt.Fprintf(&inst.logBuf, "[%s] 开始执行 %s (%s)...\n", time.Now().Format("15:04:05"), action, spec.Title)
	inst.mu.Unlock()

	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
		defer cancel()

		npmPrefix := filepath.Join(m.storeDir, "npm-global")
		var cmd *exec.Cmd
		switch {
		case spec.NPMPackage != "" && (action == "install" || action == "upgrade"):
			pkg := spec.NPMPackage + "@latest"
			args := []string{"install", "-g", "--no-audit", "--no-fund", "--prefix", npmPrefix, pkg}
			cmd = exec.CommandContext(ctx, "npm", args...)
		case spec.NPMPackage != "" && action == "uninstall":
			cmd = exec.CommandContext(ctx, "npm", "uninstall", "-g", "--prefix", npmPrefix, spec.NPMPackage)
		case spec.ID == "agy" && (action == "install" || action == "upgrade"):
			cmd = exec.CommandContext(ctx, "bash", "-lc", "curl -fsSL https://antigravity.google/cli/install.sh | bash")
		case spec.ID == "agy" && action == "uninstall":
			_, localBin, profileHome := m.storePaths()
			_ = os.Remove(filepath.Join(localBin, "agy"))
			_ = os.Remove(filepath.Join(profileHome, ".local", "bin", "agy"))
			inst.mu.Lock()
			_, _ = fmt.Fprintf(&inst.logBuf, "✅ 已移除 agy 可执行文件（保留登录卷）。\n")
			inst.running = false
			inst.mu.Unlock()
			m.recordInstalledState(spec.ID, false)
			return
		}

		cmd.Env = m.buildChildEnv(spec.ID)
		cmd.Stdout = inst
		cmd.Stderr = inst
		err := cmd.Run()

		inst.mu.Lock()
		if err != nil {
			inst.lastErr = err.Error()
			_, _ = fmt.Fprintf(&inst.logBuf, "\n❌ 执行失败: %v\n", err)
		} else {
			_, _ = fmt.Fprintf(&inst.logBuf, "\n✅ %s %s 完成！已持久化至独立数据卷 /data/cli。\n", spec.Title, action)
		}
		inst.running = false
		inst.mu.Unlock()

		if err == nil {
			m.recordInstalledState(spec.ID, action != "uninstall")
		}
	}()
	return nil
}

func (m *WorkerManager) recordInstalledState(runnerID string, installed bool) {
	stateFile := filepath.Join(m.storeDir, "installed.json")
	m.mu.Lock()
	defer m.mu.Unlock()
	state := map[string]string{}
	if raw, err := os.ReadFile(stateFile); err == nil {
		_ = json.Unmarshal(raw, &state)
	}
	if installed {
		state[runnerID] = time.Now().UTC().Format(time.RFC3339)
	} else {
		delete(state, runnerID)
	}
	raw, _ := json.MarshalIndent(state, "", "  ")
	_ = os.WriteFile(stateFile, append(raw, '\n'), 0o644)
}

func (m *WorkerManager) installLogs(runnerID string) (running bool, action, logs, lastErr string, ok bool) {
	inst, exists := m.installers[runnerID]
	if !exists {
		return false, "", "", "", false
	}
	inst.mu.Lock()
	defer inst.mu.Unlock()
	return inst.running, inst.action, inst.logBuf.String(), inst.lastErr, true
}

func checkOutboundProxy(timeout time.Duration) ProxyStatus {
	raw := firstNonEmpty(
		strings.TrimSpace(os.Getenv("PF_OUTBOUND_PROXY")),
		strings.TrimSpace(os.Getenv("HTTPS_PROXY")),
		strings.TrimSpace(os.Getenv("HTTP_PROXY")),
		strings.TrimSpace(os.Getenv("ALL_PROXY")),
	)
	if raw == "" {
		return ProxyStatus{Configured: false, Reachable: false, Reason: "未配置 PF_OUTBOUND_PROXY（当前为直连模式）"}
	}
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" {
		return ProxyStatus{Configured: true, Reachable: false, Reason: "代理地址格式非法"}
	}
	safe := *u
	safe.User = nil
	port := u.Port()
	if port == "" {
		if u.Scheme == "https" {
			port = "443"
		} else {
			port = "7897"
		}
	}
	start := time.Now()
	conn, err := net.DialTimeout("tcp", net.JoinHostPort(u.Hostname(), port), timeout)
	if err != nil {
		return ProxyStatus{
			Configured: true,
			Target:     safe.String(),
			Reachable:  false,
			Reason:     err.Error(),
		}
	}
	_ = conn.Close()
	return ProxyStatus{
		Configured: true,
		Target:     safe.String(),
		Reachable:  true,
		LatencyMs:  time.Since(start).Milliseconds(),
	}
}
