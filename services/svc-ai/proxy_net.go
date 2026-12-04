// proxy_net.go — 按 Provider 粒度的智能出网代理分流与基础设施代理健康探测。
// 核心优势：即使容器配置了全局 HTTP_PROXY，选为 direct（或 auto 识别为国内/内网模型）的 Provider
// 也会强制走 Proxy: nil 直连，避免 DeepSeek / 通义千问 / 内网 Ollama 绕行海外代理变慢！
package main

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
)

var (
	directHTTPClient = &http.Client{
		Timeout:   180 * time.Second,
		Transport: &http.Transport{Proxy: nil},
	}
	proxyClientCache sync.Map // proxyURL -> *http.Client
)

func platformOutboundProxyURL() string {
	for _, k := range []string{"PF_OUTBOUND_PROXY", "HTTPS_PROXY", "HTTP_PROXY", "ALL_PROXY"} {
		if v := strings.TrimSpace(os.Getenv(k)); v != "" {
			return v
		}
	}
	return ""
}

func getProxyHTTPClient(rawProxyURL string) (*http.Client, error) {
	u, err := url.Parse(strings.TrimSpace(rawProxyURL))
	if err != nil || u.Hostname() == "" {
		return directHTTPClient, err
	}
	key := u.String()
	if cached, ok := proxyClientCache.Load(key); ok {
		return cached.(*http.Client), nil
	}
	cli := &http.Client{
		Timeout: 180 * time.Second,
		Transport: &http.Transport{
			Proxy: http.ProxyURL(u),
		},
	}
	actual, _ := proxyClientCache.LoadOrStore(key, cli)
	return actual.(*http.Client), nil
}

// isDirectPreferredHost 判断目标地址是否为内网自建模型或中国大陆大模型 API（auto 模式下优先直连）。
func isDirectPreferredHost(rawBaseURL string) bool {
	u, err := url.Parse(strings.TrimSpace(rawBaseURL))
	if err != nil {
		return false
	}
	host := strings.ToLower(u.Hostname())
	if host == "" || host == "localhost" || strings.HasSuffix(host, ".local") || strings.HasSuffix(host, ".internal") || strings.HasSuffix(host, ".cn") {
		return true
	}
	if ip := net.ParseIP(host); ip != nil {
		if ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() {
			return true
		}
	}
	domesticSuffixes := []string{
		"deepseek.com",
		"aliyuncs.com",
		"dashscope.aliyuncs.com",
		"volces.com",
		"moonshot.ai",
		"bigmodel.cn",
		"baidubce.com",
		"siliconflow.cn",
		"minimax.chat",
	}
	for _, suf := range domesticSuffixes {
		if host == suf || strings.HasSuffix(host, "."+suf) {
			return true
		}
	}
	return false
}

// selectProviderHTTPClient 根据 Provider 的 proxy_mode (auto | direct | proxy | custom) 返回对应 HTTP 客户端与实际生效描述。
func selectProviderHTTPClient(proxyMode, customProxyURL, targetBaseURL string) (*http.Client, string) {
	mode := strings.ToLower(strings.TrimSpace(proxyMode))
	if mode == "" {
		mode = "auto"
	}
	switch mode {
	case "direct":
		return directHTTPClient, "direct"
	case "custom":
		if strings.TrimSpace(customProxyURL) != "" {
			if cli, err := getProxyHTTPClient(customProxyURL); err == nil {
				return cli, "custom:" + maskProxyURL(customProxyURL)
			}
		}
		return directHTTPClient, "direct"
	case "proxy":
		target := strings.TrimSpace(customProxyURL)
		if target == "" {
			target = platformOutboundProxyURL()
		}
		if target != "" {
			if cli, err := getProxyHTTPClient(target); err == nil {
				return cli, "proxy:" + maskProxyURL(target)
			}
		}
		return directHTTPClient, "direct(unconfigured)"
	default: // auto
		if isDirectPreferredHost(targetBaseURL) {
			return directHTTPClient, "auto->direct"
		}
		if platProxy := platformOutboundProxyURL(); platProxy != "" {
			if cli, err := getProxyHTTPClient(platProxy); err == nil {
				return cli, "auto->proxy"
			}
		}
		return directHTTPClient, "auto->direct"
	}
}

func maskProxyURL(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return raw
	}
	u.User = nil
	return u.String()
}

type proxyOverviewDTO struct {
	Configured    bool           `json:"configured"`
	ProxyURL      string         `json:"proxyUrl"`
	Reachable     bool           `json:"reachable"`
	TCPLatencyMs  int64          `json:"tcpLatencyMs"`
	Reason        string         `json:"reason,omitempty"`
	ControllerURL string         `json:"controllerUrl,omitempty"`
	MihomoGroup   map[string]any `json:"mihomoGroup,omitempty"`
}

func fetchProxyOverview(ctx context.Context) proxyOverviewDTO {
	raw := platformOutboundProxyURL()
	if raw == "" {
		return proxyOverviewDTO{
			Configured: false,
			Reachable:  false,
			Reason:     "未配置 PF_OUTBOUND_PROXY（当前为全直连模式；如需代理请在 .env 配置或开启 --profile proxy）",
		}
	}
	out := proxyOverviewDTO{
		Configured: true,
		ProxyURL:   maskProxyURL(raw),
	}
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" {
		out.Reason = "PF_OUTBOUND_PROXY 格式非法"
		return out
	}
	port := u.Port()
	if port == "" {
		port = "7897"
	}
	start := time.Now()
	conn, dialErr := net.DialTimeout("tcp", net.JoinHostPort(u.Hostname(), port), 1500*time.Millisecond)
	if dialErr != nil {
		out.Reachable = false
		out.Reason = dialErr.Error()
		return out
	}
	_ = conn.Close()
	out.Reachable = true
	out.TCPLatencyMs = time.Since(start).Milliseconds()

	// 可选查询 Mihomo / Clash Controller 当前激活节点组
	ctrlURL := strings.TrimRight(strings.TrimSpace(os.Getenv("PF_PROXY_CONTROLLER_URL")), "/")
	if ctrlURL == "" && u.Hostname() == "outbound-proxy" {
		ctrlURL = "http://outbound-proxy:9090"
	}
	if ctrlURL != "" {
		out.ControllerURL = ctrlURL
		cctx, cancel := context.WithTimeout(ctx, 1200*time.Millisecond)
		defer cancel()
		req, rerr := http.NewRequestWithContext(cctx, http.MethodGet, ctrlURL+"/proxies/PROXY", nil)
		if rerr == nil {
			if sec := strings.TrimSpace(os.Getenv("PF_PROXY_SECRET")); sec != "" {
				req.Header.Set("Authorization", "Bearer "+sec)
			}
			if resp, derr := directHTTPClient.Do(req); derr == nil {
				defer resp.Body.Close()
				if resp.StatusCode == http.StatusOK {
					var grp map[string]any
					if json.NewDecoder(resp.Body).Decode(&grp) == nil {
						out.MihomoGroup = map[string]any{
							"name": grp["name"],
							"type": grp["type"],
							"now":  grp["now"],
						}
					}
				}
			}
		}
	}
	return out
}

func handleProxyStatus() gin.HandlerFunc {
	return func(c *gin.Context) {
		c.JSON(http.StatusOK, fetchProxyOverview(c.Request.Context()))
	}
}

func handleProxyProbe() gin.HandlerFunc {
	type probeResult struct {
		Target    string `json:"target"`
		Via       string `json:"via"`
		Reachable bool   `json:"reachable"`
		Status    int    `json:"status,omitempty"`
		LatencyMs int64  `json:"latencyMs"`
		Error     string `json:"error,omitempty"`
	}
	defaultTargets := []struct {
		URL  string
		Mode string
	}{
		{URL: "https://api.openai.com/v1/models", Mode: "auto"},
		{URL: "https://api.anthropic.com", Mode: "auto"},
		{URL: "https://api.deepseek.com", Mode: "auto"},
	}

	return func(c *gin.Context) {
		var in struct {
			Targets []string `json:"targets"`
		}
		_ = c.ShouldBindJSON(&in)

		targets := defaultTargets
		if len(in.Targets) > 0 {
			targets = nil
			for _, t := range in.Targets {
				t = strings.TrimSpace(t)
				if strings.HasPrefix(t, "http://") || strings.HasPrefix(t, "https://") {
					targets = append(targets, struct{ URL, Mode string }{URL: t, Mode: "auto"})
				}
			}
		}

		results := make([]probeResult, len(targets))
		var wg sync.WaitGroup
		for i, item := range targets {
			wg.Add(1)
			go func(idx int, targetURL, mode string) {
				defer wg.Done()
				cli, via := selectProviderHTTPClient(mode, "", targetURL)
				pctx, cancel := context.WithTimeout(c.Request.Context(), 5*time.Second)
				defer cancel()
				req, err := http.NewRequestWithContext(pctx, http.MethodHead, targetURL, nil)
				if err != nil {
					results[idx] = probeResult{Target: targetURL, Via: via, Error: err.Error()}
					return
				}
				start := time.Now()
				resp, err := cli.Do(req)
				lat := time.Since(start).Milliseconds()
				if err != nil {
					results[idx] = probeResult{Target: targetURL, Via: via, LatencyMs: lat, Error: err.Error()}
					return
				}
				_ = resp.Body.Close()
				results[idx] = probeResult{
					Target:    targetURL,
					Via:       via,
					Reachable: true,
					Status:    resp.StatusCode,
					LatencyMs: lat,
				}
			}(i, item.URL, item.Mode)
		}
		wg.Wait()
		c.JSON(http.StatusOK, gin.H{"results": results})
	}
}
