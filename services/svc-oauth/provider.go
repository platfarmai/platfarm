package main

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"gorm.io/gorm"
)

// ExternalProfile 已由 provider 验证的外部身份，交给 auth external-login 或外部跳板断言兑换。
type ExternalProfile struct {
	Provider    string
	Subject     string // externalId：sub / discord id / github id / unionid 等
	DisplayName string
	Username    string
	Email       string
	Avatar      string
	Extra       map[string]any
}

// Provider 第三方登录提供方接口：Start 发起授权，Callback 用 code 换身份。
type Provider interface {
	ID() string
	Start(state string) (redirectURL string, err error)
	Callback(code string) (*ExternalProfile, error)
}

// ErrNotConfigured 凭据缺失或未启用：Start 返回此错误 → HTTP 501。
var ErrNotConfigured = errors.New("provider not configured")

var (
	providersMu sync.RWMutex
	providers   = map[string]Provider{}

	directClient = &http.Client{
		Timeout:   15 * time.Second,
		Transport: &http.Transport{Proxy: nil},
	}
	proxyClients         sync.Map // proxyURL -> *http.Client
	outboundHTTPOverride *http.Client
)

func registerProvider(p Provider) {
	providersMu.Lock()
	defer providersMu.Unlock()
	providers[p.ID()] = p
}

// resolveProvider 优先从静态注册表（如 mock）查找，再从数据库动态加载已启用渠道。
func resolveProvider(db *gorm.DB, id string) (Provider, bool, error) {
	cleanID := strings.ToLower(strings.TrimSpace(id))
	providersMu.RLock()
	staticP, ok := providers[cleanID]
	providersMu.RUnlock()
	if ok {
		return staticP, true, nil
	}
	if db == nil {
		return nil, false, nil
	}
	var row OAuthProviderRow
	if err := db.Where("id = ?", cleanID).First(&row).Error; err != nil {
		return nil, false, nil
	}
	if !row.Enabled {
		return nil, true, misconfig(cleanID)
	}
	secret, err := decryptSecret(db, row.ClientSecretEnc)
	if err != nil {
		return nil, true, fmt.Errorf("decrypt provider secret: %w", err)
	}
	drv, err := buildDriverFromRow(row, secret)
	if err != nil {
		return nil, true, err
	}
	return drv, true, nil
}

// oauthHTTPClient 智能出网分流：
//   - direct 模式或国内微信/飞书/*.cn 及内网测试地址强制直连；
//   - proxy/auto 模式下海外 Google / Discord / GitHub 自动复用 PF_OUTBOUND_PROXY / HTTPS_PROXY。
func oauthHTTPClient(targetURL, mode string) *http.Client {
	if outboundHTTPOverride != nil {
		return outboundHTTPOverride
	}
	if strings.EqualFold(mode, "direct") {
		return directClient
	}
	u, err := url.Parse(strings.TrimSpace(targetURL))
	if err != nil {
		return directClient
	}
	host := strings.ToLower(u.Hostname())
	if !strings.EqualFold(mode, "proxy") {
		if host == "" || host == "localhost" || strings.HasSuffix(host, ".cn") ||
			strings.Contains(host, "weixin.qq.com") || strings.Contains(host, "feishu.cn") {
			return directClient
		}
		if ip := net.ParseIP(host); ip != nil && (ip.IsLoopback() || ip.IsPrivate()) {
			return directClient
		}
	}
	for _, k := range []string{"PF_OUTBOUND_PROXY", "HTTPS_PROXY", "HTTP_PROXY"} {
		if raw := strings.TrimSpace(os.Getenv(k)); raw != "" {
			if pu, perr := url.Parse(raw); perr == nil && pu.Hostname() != "" {
				if cached, ok := proxyClients.Load(pu.String()); ok {
					return cached.(*http.Client)
				}
				hc := &http.Client{
					Timeout:   15 * time.Second,
					Transport: &http.Transport{Proxy: http.ProxyURL(pu)},
				}
				actual, _ := proxyClients.LoadOrStore(pu.String(), hc)
				return actual.(*http.Client)
			}
		}
	}
	return directClient
}

func selfURL() string {
	if v := strings.TrimSpace(os.Getenv("SELF_URL")); v != "" {
		return strings.TrimRight(v, "/")
	}
	return "http://localhost:18000"
}

func callbackURLFor(providerID string) string {
	return selfURL() + "/api/oauth/" + providerID + "/callback"
}

func envOrEmpty(name string) string { return os.Getenv(name) }

func misconfig(id string) error {
	return fmt.Errorf("%s: %w", id, ErrNotConfigured)
}
