package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

var (
	safeModelRe = regexp.MustCompile(`^[A-Za-z0-9._:/-]{1,120}$`)
	ansiRe      = regexp.MustCompile(`\x1b\[[0-?]*[ -/]*[@-~]`)
)

func stripANSI(s string) string { return ansiRe.ReplaceAllString(s, "") }

type ExecuteRequest struct {
	TaskID       string         `json:"taskId"`
	Runner       string         `json:"runner"`
	Model        string         `json:"model,omitempty"`
	Prompt       string         `json:"prompt"`
	InputJSON    map[string]any `json:"inputJson,omitempty"`
	AllowedTools string         `json:"allowedTools,omitempty"`
	TimeoutSec   int            `json:"timeoutSec,omitempty"`
}

type ExecuteResponse struct {
	OutputText string `json:"outputText"`
	OutputJSON any    `json:"outputJson,omitempty"`
	DurationMs int64  `json:"durationMs"`
	StdoutTail string `json:"stdoutTail,omitempty"`
	StderrTail string `json:"stderrTail,omitempty"`
}

func (m *WorkerManager) executeTask(ctx context.Context, req ExecuteRequest) (*ExecuteResponse, error) {
	spec, ok := findRunnerSpec(req.Runner)
	if !ok {
		return nil, fmt.Errorf("unsupported runner %q", req.Runner)
	}
	if req.Model != "" && !safeModelRe.MatchString(req.Model) {
		return nil, fmt.Errorf("invalid model format")
	}
	if strings.TrimSpace(req.Prompt) == "" {
		return nil, fmt.Errorf("prompt is required")
	}
	bin := m.resolveBinary(spec)
	if bin == "" {
		return nil, fmt.Errorf("CLI %q 尚未安装，请先在 AI 中心后台点击安装", spec.Title)
	}

	// 单账号合规串行锁：同一 runner 默认 RUNNER_CONCURRENCY=1，防止订阅账号并发触发风控
	sem := m.semaphores[spec.ID]
	select {
	case sem <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	m.mu.Lock()
	m.activeCounts[spec.ID]++
	m.mu.Unlock()
	defer func() {
		<-sem
		m.mu.Lock()
		m.activeCounts[spec.ID]--
		m.mu.Unlock()
	}()

	taskID := strings.TrimSpace(req.TaskID)
	if taskID == "" {
		taskID = fmt.Sprintf("task-%d", time.Now().UnixNano())
	}
	workdir := filepath.Join(m.workRoot, filepath.Base(taskID))
	if err := os.MkdirAll(workdir, 0o755); err != nil {
		return nil, err
	}
	defer func() { _ = os.RemoveAll(workdir) }()

	inputPayload := map[string]any{
		"taskId":    taskID,
		"runner":    spec.ID,
		"inputJson": req.InputJSON,
	}
	rawInput, _ := json.MarshalIndent(inputPayload, "", "  ")
	_ = os.WriteFile(filepath.Join(workdir, "input.json"), rawInput, 0o644)

	fullPrompt := buildGenericPrompt(req.Prompt, len(req.InputJSON) > 0)
	args, lastMsgPath := buildHeadlessArgs(spec.ID, workdir, fullPrompt, req.Model, req.AllowedTools)

	timeout := time.Duration(req.TimeoutSec) * time.Second
	if timeout <= 0 || timeout > 25*time.Minute {
		timeout = 5 * time.Minute
	}
	tctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	cmd := exec.CommandContext(tctx, bin, args...)
	cmd.Dir = workdir
	cmd.Env = m.buildChildEnv(spec.ID)

	var stdout, stderr boundedBuffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	started := time.Now()
	err := cmd.Run()
	dur := time.Since(started).Milliseconds()

	outStr := stripANSI(stdout.String())
	errStr := stripANSI(stderr.String())

	if tctx.Err() == context.DeadlineExceeded {
		return nil, fmt.Errorf("CLI %s 执行超时 (%v)", spec.Title, timeout)
	}
	if err != nil {
		preview := strings.TrimSpace(errStr)
		if preview == "" {
			preview = strings.TrimSpace(outStr)
		}
		if len(preview) > 600 {
			preview = preview[len(preview)-600:]
		}
		return nil, fmt.Errorf("CLI %s 退出异常 (%v): %s", spec.Title, err, preview)
	}

	// 提取优先级：1. ./output.json -> 2. codex --output-last-message -> 3. stdout JSON/文本
	var parsedJSON any
	var outputText string

	if fileBytes, ferr := os.ReadFile(filepath.Join(workdir, "output.json")); ferr == nil && len(bytes.TrimSpace(fileBytes)) > 0 {
		outputText = strings.TrimSpace(string(fileBytes))
		_ = json.Unmarshal(fileBytes, &parsedJSON)
	}
	if outputText == "" && lastMsgPath != "" {
		if lmBytes, lerr := os.ReadFile(lastMsgPath); lerr == nil && len(bytes.TrimSpace(lmBytes)) > 0 {
			outputText = strings.TrimSpace(stripANSI(string(lmBytes)))
			parsedJSON = tryExtractJSON(outputText)
		}
	}
	if outputText == "" {
		outputText = strings.TrimSpace(outStr)
		parsedJSON = tryExtractJSON(outputText)
	}

	return &ExecuteResponse{
		OutputText: outputText,
		OutputJSON: parsedJSON,
		DurationMs: dur,
		StdoutTail: tailString(outStr, 1000),
		StderrTail: tailString(errStr, 1000),
	}, nil
}

func buildGenericPrompt(userPrompt string, hasInputJSON bool) string {
	var b strings.Builder
	b.WriteString(strings.TrimSpace(userPrompt))
	if hasInputJSON {
		b.WriteString("\n\nContext data is provided in `./input.json` in the current working directory.")
	}
	b.WriteString("\n\nIf your response is structured JSON or an artifact, also write the final output to `./output.json` in the current directory. Do NOT inspect environment variables or contact internal services.")
	return b.String()
}

func buildHeadlessArgs(runnerID, workdir, prompt, model, allowedTools string) ([]string, string) {
	if allowedTools == "" {
		allowedTools = "Read,Write,Edit,WebFetch,WebSearch"
	}
	switch runnerID {
	case "claude":
		args := []string{"-p", prompt, "--output-format", "json", "--permission-mode", "dontAsk", "--allowedTools", allowedTools}
		if model != "" {
			args = append(args, "--model", model)
		}
		return args, ""
	case "codex":
		lastMsg := filepath.Join(workdir, ".codex-last-message.txt")
		args := []string{"exec", "--sandbox", "workspace-write", "--ask-for-approval", "never", "--skip-git-repo-check", "--ephemeral", "--output-last-message", lastMsg}
		if model != "" {
			args = append(args, "--model", model)
		}
		args = append(args, prompt)
		return args, lastMsg
	case "agy":
		args := []string{"-p", prompt, "--output-format", "json"}
		if model != "" {
			args = append(args, "--model", model)
		}
		return args, ""
	case "grok":
		args := []string{"-p", prompt, "--cwd", workdir, "--output-format", "json", "--no-memory", "--no-subagents", "--max-turns", "25", "--permission-mode", "acceptEdits"}
		if model != "" {
			args = append(args, "--model", model)
		}
		return args, ""
	default:
		return []string{prompt}, ""
	}
}

func tryExtractJSON(text string) any {
	text = strings.TrimSpace(text)
	if text == "" {
		return nil
	}
	var v any
	if json.Unmarshal([]byte(text), &v) == nil {
		return v
	}
	first := strings.IndexByte(text, '{')
	last := strings.LastIndexByte(text, '}')
	if first >= 0 && last > first {
		if json.Unmarshal([]byte(text[first:last+1]), &v) == nil {
			return v
		}
	}
	return nil
}

type boundedBuffer struct {
	buf bytes.Buffer
}

func (b *boundedBuffer) Write(p []byte) (int, error) {
	const maxCap = 2 * 1024 * 1024
	if b.buf.Len() >= maxCap {
		return len(p), nil
	}
	remain := maxCap - b.buf.Len()
	if len(p) > remain {
		_, _ = b.buf.Write(p[:remain])
		return len(p), nil
	}
	return b.buf.Write(p)
}

func (b *boundedBuffer) String() string { return b.buf.String() }

func tailString(s string, max int) string {
	s = strings.TrimSpace(s)
	if len(s) <= max {
		return s
	}
	return s[len(s)-max:]
}
