package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/platfarmai/sdk/go/pfnet"
	"gorm.io/gorm"
)

// ExternalProfile 已由 provider 验证的外部身份，交给 auth external-login 或外部跳板断言兑换。
type ExternalProfile struct {
	Provider      string
	Subject       string // externalId：sub / discord id / github id / unionid 等
	DisplayName   string
	Username      string
	Email         string
	EmailVerified bool
	Avatar        string
	Extra         map[string]any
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

	directClient         = newDirectSafeClient(15 * time.Second)
	safeDefaultClient    = pfnet.NewSafeExternalClient(15 * time.Second)
	proxyClients         sync.Map // proxyURL -> *http.Client
	outboundHTTPOverride *http.Client
)

func newDirectSafeClient(timeout time.Duration) *http.Client {
	dialer := &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}
	tr := &http.Transport{
		Proxy: nil,
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			if os.Getenv("PFNET_ALLOW_LOCAL_TEST") == "1" || os.Getenv("PF_ALLOW_LOCAL_WEBHOOKS") == "1" {
				return dialer.DialContext(ctx, network, addr)
			}
			host, port, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, err
			}
			cleanHost := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(host)), ".")
			if ip, perr := netip.ParseAddr(cleanHost); perr == nil {
				if pfnet.IsBlockedIP(ip) {
					return nil, fmt.Errorf("oauth: blocked non-public IP %s", ip.String())
				}
				return dialer.DialContext(ctx, network, net.JoinHostPort(ip.Unmap().String(), port))
			}
			if err := pfnet.ValidateExternalURL("https://" + cleanHost); err != nil {
				return nil, err
			}
			ips, err := net.DefaultResolver.LookupNetIP(ctx, "ip", cleanHost)
			if err != nil || len(ips) == 0 {
				return nil, fmt.Errorf("oauth: resolve %q failed: %v", cleanHost, err)
			}
			for _, ip := range ips {
				if pfnet.IsBlockedIP(ip) {
					return nil, fmt.Errorf("oauth: blocked non-public IP %s for %q", ip.String(), cleanHost)
				}
			}
			var lastErr error
			for _, ip := range ips {
				conn, dErr := dialer.DialContext(ctx, network, net.JoinHostPort(ip.Unmap().String(), port))
				if dErr == nil {
					return conn, nil
				}
				lastErr = dErr
			}
			return nil, lastErr
		},
		TLSHandshakeTimeout: 10 * time.Second,
		IdleConnTimeout:     90 * time.Second,
	}
	return &http.Client{
		Timeout:   timeout,
		Transport: tr,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 5 {
				return errors.New("oauth: stopped after 5 redirects")
			}
			return pfnet.ValidateExternalURL(req.URL.String())
		},
	}
}

func registerProvider(p Provider) {
	providersMu.Lock()
	defer providersMu.Unlock()
	providers[p.ID()] = p
}

// resolveProvider 优先判断开发态 mock 开关，再查静态注册表与数据库动态渠道。
func resolveProvider(db *gorm.DB, id string) (Provider, bool, error) {
	cleanID := strings.ToLower(strings.TrimSpace(id))
	if cleanID == "mock" {
		if isDevMockEnabled() {
			return newMockProvider(), true, nil
		}
		return nil, false, nil
	}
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

// oauthHTTPClient 智能出网分流（全路径受 pfnet SSRF 与 DNS Rebinding 防护保护）：
//   - direct 模式或国内微信/飞书/*.cn 强制直连（不走海外出网代理）；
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
		if host == "" || strings.HasSuffix(host, ".cn") ||
			strings.Contains(host, "weixin.qq.com") || strings.Contains(host, "feishu.cn") {
			return directClient
		}
	}
	if strings.TrimSpace(os.Getenv("PF_OUTBOUND_PROXY")) != "" {
		return safeDefaultClient
	}
	for _, k := range []string{"HTTPS_PROXY", "HTTP_PROXY"} {
		if raw := strings.TrimSpace(os.Getenv(k)); raw != "" {
			if pu, perr := url.Parse(raw); perr == nil && pu.Hostname() != "" {
				if cached, ok := proxyClients.Load(pu.String()); ok {
					return cached.(*http.Client)
				}
				hc := &http.Client{
					Timeout: 15 * time.Second,
					Transport: &http.Transport{
						Proxy: func(req *http.Request) (*url.URL, error) {
							if err := pfnet.ValidateExternalURL(req.URL.String()); err != nil {
								return nil, err
							}
							return pu, nil
						},
					},
					CheckRedirect: func(req *http.Request, via []*http.Request) error {
						if len(via) >= 5 {
							return errors.New("oauth: stopped after 5 redirects")
						}
						return pfnet.ValidateExternalURL(req.URL.String())
					},
				}
				actual, _ := proxyClients.LoadOrStore(pu.String(), hc)
				return actual.(*http.Client)
			}
		}
	}
	return safeDefaultClient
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

var sensitiveQueryParamRE = regexp.MustCompile(`(?i)\b(client_secret|secret|access_token)=[^&\s"']+`)

// sanitizeOutboundErr strips raw URLs (and query parameters such as secret= or access_token=)
// from *url.Error transport failures so upstream credentials and internal URLs never leak.
func sanitizeOutboundErr(err error) error {
	if err == nil {
		return nil
	}
	var uerr *url.Error
	if errors.As(err, &uerr) {
		inner := sanitizeOutboundErr(uerr.Err)
		op := strings.TrimSpace(uerr.Op)
		if op != "" && inner != nil {
			return fmt.Errorf("%s: %w", op, inner)
		}
		if inner != nil {
			return inner
		}
		if op != "" {
			return errors.New(op + ": transport error")
		}
		return errors.New("outbound request failed")
	}
	msg := err.Error()
	if sensitiveQueryParamRE.MatchString(msg) {
		return errors.New(sensitiveQueryParamRE.ReplaceAllString(msg, "$1=[REDACTED]"))
	}
	return err
}
