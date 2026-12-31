// Anthropic Messages & OpenAI Chat 透传网关：虚拟 key 鉴权 → 别名路由 → 上游转发 → 用量计量（pform）。
package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/platfarmai/sdk/go/pform"
	"gorm.io/gorm"
)

var upstream = &http.Client{Timeout: 180 * time.Second}

func hashKey(plain string) string {
	h := sha256.Sum256([]byte(plain))
	return hex.EncodeToString(h[:])
}

type route struct {
	Alias        string `gorm:"column:alias"`
	ProviderName string `gorm:"column:provider_name"`
	Kind         string `gorm:"column:kind"` // anthropic | openai
	BaseURL      string `gorm:"column:base_url"`
	APIKey       string `gorm:"column:api_key"`
	ProxyMode    string `gorm:"column:proxy_mode"`
	ProxyURL     string `gorm:"column:proxy_url"`
	Model        string `gorm:"column:model"` // 转发给上游的模型名
}

// resolveRoute：支持角色别名（role-fast / role-reasoning / role-audit）与 enabled 别名路由；否则透传原 model 至首个 enabled provider。
func resolveRoute(ctx context.Context, db *gorm.DB, model string) (*route, error) {
	chain, err := resolveRouteChain(ctx, db, model)
	if err != nil {
		return nil, err
	}
	if len(chain) == 0 {
		return nil, gorm.ErrRecordNotFound
	}
	return chain[0], nil
}

func clonePayloadMap(src map[string]any) map[string]any {
	dst := make(map[string]any, len(src))
	for k, v := range src {
		dst[k] = v
	}
	return dst
}

func proxyMessages(db *gorm.DB) gin.HandlerFunc {
	return proxyModel(db, "anthropic")
}

func proxyChatCompletions(db *gorm.DB) gin.HandlerFunc {
	return proxyModel(db, "openai")
}

func proxyModel(db *gorm.DB, client string) gin.HandlerFunc {
	return func(c *gin.Context) {
		ctx := c.Request.Context()

		// 1. 双轨鉴权：同时支持虚拟 key（x-api-key / Bearer pfk-*）与平台身份 JWT（service / access token）
		keyName, _, ok := resolveGatewayCaller(c, db)
		if !ok {
			return
		}

		// 2. 解析请求，取 model
		body, err := io.ReadAll(io.LimitReader(c.Request.Body, 10<<20))
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "read body: " + err.Error()})
			return
		}
		var payload map[string]any
		if err := json.Unmarshal(body, &payload); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid json body"})
			return
		}
		model, _ := payload["model"].(string)
		if model == "" {
			c.JSON(http.StatusBadRequest, gin.H{"error": "model required"})
			return
		}
		stream, _ := payload["stream"].(bool)
		delete(payload, "stream")
		if client == "images" && stream {
			c.JSON(http.StatusBadRequest, gin.H{"error": "image streaming is not supported"})
			return
		}

		// 3. 路由链（支持角色池 + 自动降级链）
		chain, err := resolveRouteChain(ctx, db, model)
		if err != nil || len(chain) == 0 {
			c.JSON(http.StatusBadGateway, gin.H{"error": "无可用 provider（请在 AI 中心配置）"})
			return
		}

		// 非流式请求若主路由返回 429 / 5xx 或传输错误且存在备选路由，自动降级重试一次。
		maxAttempts := 1
		if !stream && len(chain) > 1 {
			maxAttempts = 2
		}

		for attempt := 0; attempt < maxAttempts; attempt++ {
			rt := chain[attempt]
			attemptPayload := clonePayloadMap(payload)

			// 4. 按客户端协议和 provider 协议构造上游请求
			var upURL string
			var upBody []byte
			switch {
			case client == "images":
				upURL, upBody, err = imageRequest(attemptPayload, rt)
			case client == "anthropic" && rt.Kind == "openai":
				upURL = strings.TrimRight(rt.BaseURL, "/") + "/chat/completions"
				upBody, err = toOpenAIRequest(attemptPayload, rt.Model)
			case client == "openai" && rt.Kind == "anthropic":
				upURL = strings.TrimRight(rt.BaseURL, "/") + "/v1/messages"
				upBody, err = toAnthropicRequest(attemptPayload, rt.Model)
			case rt.Kind == "openai":
				upURL = strings.TrimRight(rt.BaseURL, "/") + "/chat/completions"
				attemptPayload["model"] = rt.Model
				upBody, err = json.Marshal(attemptPayload)
			default:
				upURL = strings.TrimRight(rt.BaseURL, "/") + "/v1/messages"
				attemptPayload["model"] = rt.Model
				upBody, err = json.Marshal(attemptPayload)
			}
			if err != nil {
				c.JSON(http.StatusBadRequest, gin.H{"error": "request build: " + err.Error()})
				return
			}

			req, reqErr := http.NewRequestWithContext(ctx, http.MethodPost, upURL, bytes.NewReader(upBody))
			if reqErr != nil {
				c.JSON(http.StatusBadGateway, gin.H{"error": reqErr.Error()})
				return
			}
			req.Header.Set("Content-Type", "application/json")
			if rt.Kind == "openai" {
				req.Header.Set("Authorization", "Bearer "+rt.APIKey)
				if stream {
					var decoded map[string]any
					if err := json.Unmarshal(upBody, &decoded); err != nil {
						c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
						return
					}
					decoded["stream"] = true
					decoded["stream_options"] = map[string]any{"include_usage": true}
					upBody, _ = json.Marshal(decoded)
					req.Body = io.NopCloser(bytes.NewReader(upBody))
					req.ContentLength = int64(len(upBody))
				}
			} else {
				req.Header.Set("x-api-key", rt.APIKey)
				ver := c.GetHeader("anthropic-version")
				if ver == "" {
					ver = "2023-06-01"
				}
				req.Header.Set("anthropic-version", ver)
				if stream && client == "anthropic" {
					var decoded map[string]any
					if err := json.Unmarshal(upBody, &decoded); err != nil {
						c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
						return
					}
					decoded["stream"] = true
					upBody, _ = json.Marshal(decoded)
					req.Body = io.NopCloser(bytes.NewReader(upBody))
					req.ContentLength = int64(len(upBody))
				}
			}

			start := time.Now()
			upClient, _ := selectProviderHTTPClient(rt.ProxyMode, rt.ProxyURL, rt.BaseURL)
			resp, doErr := upClient.Do(req)
			if doErr != nil {
				recordUsage(db, keyName, rt, 0, 0, http.StatusBadGateway, time.Since(start))
				if !stream && attempt+1 < maxAttempts {
					continue
				}
				c.JSON(http.StatusBadGateway, gin.H{"error": "upstream: " + doErr.Error()})
				return
			}
			if stream && resp.StatusCode == http.StatusOK && client != rt.Kind {
				if client == "anthropic" {
					proxyOpenAIStream(c, db, keyName, rt, model, resp.Body, start)
				} else {
					proxyAnthropicStream(c, db, keyName, rt, model, resp.Body, start)
				}
				_ = resp.Body.Close()
				return
			}
			respBody, readErr := io.ReadAll(io.LimitReader(resp.Body, (32<<20)+1))
			_ = resp.Body.Close()
			if readErr != nil || len(respBody) > 32<<20 {
				recordUsage(db, keyName, rt, 0, 0, http.StatusBadGateway, time.Since(start))
				if !stream && attempt+1 < maxAttempts {
					continue
				}
				c.JSON(http.StatusBadGateway, gin.H{"error": "upstream response unreadable or exceeds 32 MB"})
				return
			}
			if !stream && isRetryableUpstreamStatus(resp.StatusCode) && attempt+1 < maxAttempts {
				recordUsage(db, keyName, rt, 0, 0, resp.StatusCode, time.Since(start))
				continue
			}

			// 5. 响应翻译 + 计量（成功解析 usage，失败记 0 token + 状态码）
			in, out := 0, 0
			if resp.StatusCode == http.StatusOK && client != rt.Kind && client != "images" {
				if client == "anthropic" {
					converted, pin, pout, cerr := fromOpenAIResponse(respBody, model)
					if cerr != nil {
						recordUsage(db, keyName, rt, 0, 0, http.StatusBadGateway, time.Since(start))
						c.JSON(http.StatusBadGateway, gin.H{"error": cerr.Error()})
						return
					}
					respBody, in, out = converted, pin, pout
				} else {
					converted, pin, pout, cerr := fromAnthropicResponse(respBody, model)
					if cerr != nil {
						recordUsage(db, keyName, rt, 0, 0, http.StatusBadGateway, time.Since(start))
						c.JSON(http.StatusBadGateway, gin.H{"error": cerr.Error()})
						return
					}
					respBody, in, out = converted, pin, pout
				}
			} else if resp.StatusCode == http.StatusOK {
				var u struct {
					Usage struct {
						InputTokens      int `json:"input_tokens"`
						OutputTokens     int `json:"output_tokens"`
						PromptTokens     int `json:"prompt_tokens"`
						CompletionTokens int `json:"completion_tokens"`
					} `json:"usage"`
				}
				if json.Unmarshal(respBody, &u) == nil {
					in, out = u.Usage.InputTokens, u.Usage.OutputTokens
					if in == 0 && out == 0 {
						in, out = u.Usage.PromptTokens, u.Usage.CompletionTokens
					}
				}
			}
			recordUsage(db, keyName, rt, in, out, resp.StatusCode, time.Since(start))
			if attempt > 0 {
				c.Header("X-PF-AI-Fallback", rt.ProviderName)
			}

			c.Data(resp.StatusCode, "application/json", respBody)
			return
		}
	}
}

func proxyOpenAIStream(c *gin.Context, db *gorm.DB, keyName string, rt *route, model string, body io.Reader, start time.Time) {
	c.Header("Content-Type", "text/event-stream")
	c.Header("Cache-Control", "no-cache")
	c.Status(http.StatusOK)
	flusher, _ := c.Writer.(http.Flusher)
	state := anthropicStream{model: model}
	scanner := bufio.NewScanner(body)
	scanner.Buffer(make([]byte, 64*1024), 4<<20)
	var data strings.Builder
	fail := func(err error) {
		raw, _ := json.Marshal(map[string]any{"type": "error", "error": map[string]any{"type": "api_error", "message": err.Error()}})
		_, _ = c.Writer.Write([]byte("event: error\ndata: " + string(raw) + "\n\n"))
		if flusher != nil {
			flusher.Flush()
		}
	}
	for scanner.Scan() {
		line := scanner.Text()
		if line == "" {
			chunk := data.String()
			data.Reset()
			if chunk == "" || chunk == "[DONE]" {
				continue
			}
			events, err := state.Events([]byte(chunk))
			if err != nil {
				fail(err)
				recordUsage(db, keyName, rt, state.input, state.output, http.StatusBadGateway, time.Since(start))
				return
			}
			for _, event := range events {
				_, _ = io.WriteString(c.Writer, event)
			}
			if flusher != nil {
				flusher.Flush()
			}
			continue
		}
		if strings.HasPrefix(line, "data:") {
			if data.Len() > 0 {
				data.WriteByte('\n')
			}
			data.WriteString(strings.TrimSpace(strings.TrimPrefix(line, "data:")))
		}
	}
	if err := scanner.Err(); err != nil {
		fail(err)
		recordUsage(db, keyName, rt, state.input, state.output, http.StatusBadGateway, time.Since(start))
		return
	}
	events, err := state.Finish()
	if err != nil {
		fail(err)
		recordUsage(db, keyName, rt, state.input, state.output, http.StatusBadGateway, time.Since(start))
		return
	}
	for _, event := range events {
		_, _ = io.WriteString(c.Writer, event)
	}
	if flusher != nil {
		flusher.Flush()
	}
	recordUsage(db, keyName, rt, state.input, state.output, http.StatusOK, time.Since(start))
}

func proxyAnthropicStream(c *gin.Context, db *gorm.DB, keyName string, rt *route, model string, body io.Reader, start time.Time) {
	c.Header("Content-Type", "text/event-stream")
	c.Header("Cache-Control", "no-cache")
	c.Status(http.StatusOK)
	flusher, _ := c.Writer.(http.Flusher)
	state := openAIStream{model: model}
	scanner := bufio.NewScanner(body)
	scanner.Buffer(make([]byte, 64*1024), 4<<20)
	var event string
	var data strings.Builder
	fail := func(err error) {
		raw, _ := json.Marshal(map[string]any{"error": map[string]any{"message": err.Error(), "type": "api_error"}})
		_, _ = c.Writer.Write([]byte("data: " + string(raw) + "\n\n"))
		if flusher != nil {
			flusher.Flush()
		}
	}
	flush := func() bool {
		chunk := data.String()
		data.Reset()
		if chunk == "" {
			return true
		}
		frame, err := state.Events(event, []byte(chunk))
		event = ""
		if err != nil {
			fail(err)
			recordUsage(db, keyName, rt, state.input, state.output, http.StatusBadGateway, time.Since(start))
			return false
		}
		if frame != "" {
			_, _ = io.WriteString(c.Writer, frame)
			if flusher != nil {
				flusher.Flush()
			}
		}
		return true
	}
	for scanner.Scan() {
		line := scanner.Text()
		switch {
		case line == "":
			if !flush() {
				return
			}
		case strings.HasPrefix(line, "event:"):
			event = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
		case strings.HasPrefix(line, "data:"):
			if data.Len() > 0 {
				data.WriteByte('\n')
			}
			data.WriteString(strings.TrimSpace(strings.TrimPrefix(line, "data:")))
		}
	}
	if !flush() {
		return
	}
	if err := scanner.Err(); err != nil {
		fail(err)
		recordUsage(db, keyName, rt, state.input, state.output, http.StatusBadGateway, time.Since(start))
		return
	}
	frame, err := state.Finish()
	if err != nil {
		fail(err)
		recordUsage(db, keyName, rt, state.input, state.output, http.StatusBadGateway, time.Since(start))
		return
	}
	_, _ = io.WriteString(c.Writer, frame)
	if flusher != nil {
		flusher.Flush()
	}
	recordUsage(db, keyName, rt, state.input, state.output, http.StatusOK, time.Since(start))
}

func recordUsage(db *gorm.DB, keyName string, rt *route, in, out, status int, dur time.Duration) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	usageRepo := pform.NewRepo[UsageLog](db)
	_ = usageRepo.Create(ctx, &UsageLog{
		KeyName:      keyName,
		Alias:        rt.Alias,
		Provider:     rt.ProviderName,
		Model:        rt.Model,
		InputTokens:  in,
		OutputTokens: out,
		Status:       status,
		LatencyMs:    int(dur.Milliseconds()),
	})
}
