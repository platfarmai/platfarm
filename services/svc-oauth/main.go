package main

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"embed"
	"encoding/base64"
	"errors"
	"io/fs"
	"log"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/platfarmai/sdk/go/pfinertia"
	"github.com/platfarmai/sdk/go/pfnet"
	"github.com/platfarmai/sdk/go/pform"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const (
	mount         = "/api/oauth"
	consolePrefix = mount + "/console"
)

//go:embed migrations/*.sql
var migrationsFS embed.FS

//go:embed all:web/dist
var distFS embed.FS

var (
	st          *store
	draining    atomic.Bool
	slugRegex   = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{1,47}$`)
	validDriver = map[string]bool{
		"google": true, "discord": true, "x": true, "instagram": true,
		"facebook": true, "twitch": true, "github": true,
		"wechat": true, "feishu": true, "oidc": true, "oauth2": true,
	}
	reservedRouteIDs = map[string]bool{
		"mock": true, "admin": true, "console": true,
		"providers": true, "exchange": true, "external": true, "web3": true,
	}
)

func main() {
	tryLoadPub()

	dsn := pform.EnvDSN("OAUTH_DATABASE_URL")
	if dsn == "" {
		dsn = ":memory:"
	}
	db, err := openDBWithRetry(dsn)
	if err != nil {
		log.Fatalf("open oauth db: %v", err)
	}
	if err := initOAuthDB(db); err != nil {
		log.Fatalf("init oauth db: %v", err)
	}

	if isDevMockEnabled() {
		registerProvider(newMockProvider())
	}
	st = newStore(db)

	gin.SetMode(gin.ReleaseMode)
	r := newRouter(db)

	srv := &http.Server{Addr: ":8080", Handler: r}
	go func() {
		log.Println("svc-oauth listening on :8080")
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

func openDBWithRetry(dsn string) (*gorm.DB, error) {
	var lastErr error
	for i := 0; i < 20; i++ {
		db, err := pform.Open(dsn)
		if err == nil {
			return db, nil
		}
		lastErr = err
		time.Sleep(1500 * time.Millisecond)
	}
	return nil, lastErr
}

func initOAuthDB(db *gorm.DB) error {
	if err := pform.MigrateSQL(db, migrationsFS, "migrations"); err != nil {
		return err
	}
	return seedBuiltinProviders(db)
}

func listDecoratedProviders(db *gorm.DB) ([]OAuthProviderRow, error) {
	var rows []OAuthProviderRow
	if err := db.Order("sort_order ASC, id ASC").Find(&rows).Error; err != nil {
		return nil, err
	}
	for i := range rows {
		decorateProviderRow(&rows[i])
	}
	return rows, nil
}

func listDecoratedClients(db *gorm.DB) ([]OAuthClientRow, error) {
	var rows []OAuthClientRow
	if err := db.Order("client_id ASC").Find(&rows).Error; err != nil {
		return nil, err
	}
	for i := range rows {
		rows[i].HasSecret = strings.TrimSpace(rows[i].SigningSecretEnc) != ""
	}
	return rows, nil
}

func sanitizeReturnTo(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	// 系统内模式严格仅允许站内相对路径（单斜杠开头且非 //），外部完整 URL 必须通过白名单 client_id 走 HMAC/AES 通道。
	if strings.HasPrefix(s, "/") && !strings.HasPrefix(s, "//") && !strings.ContainsAny(s, "\\\r\n") {
		return s
	}
	return ""
}

func firstForwardedHost(r *http.Request) string {
	if r == nil {
		return ""
	}
	for _, cand := range []string{r.Header.Get("X-Forwarded-Host"), r.Host} {
		h := strings.TrimSpace(cand)
		if idx := strings.IndexByte(h, ','); idx >= 0 {
			h = strings.TrimSpace(h[:idx])
		}
		if h != "" {
			return h
		}
	}
	return ""
}

// sanitizeReturnOrigin 允许在受信任的多子域站点间回跳（如 https://fc.mmom.com），
// 仅当 host[:port] 匹配 SELF_URL 或显式配置的 OAUTH_ALLOWED_RETURN_HOSTS（精确主机名、*.domain 通配或显式 host:port）时放行。
func sanitizeReturnOrigin(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" || strings.ContainsAny(s, "\\\r\n\t ") {
		return ""
	}
	u, err := url.Parse(s)
	if err != nil || u.Host == "" || u.User != nil {
		return ""
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return ""
	}
	if (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" {
		return ""
	}
	if strings.HasSuffix(u.Host, ":") {
		return ""
	}
	host := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
	if host == "" {
		return ""
	}
	port := u.Port()

	su, serr := url.Parse(selfURL())
	if serr == nil && strings.EqualFold(su.Scheme, "https") && scheme == "http" {
		if host != "localhost" && host != "127.0.0.1" {
			return ""
		}
	}

	allowed := false
	if serr == nil {
		selfHost := strings.ToLower(strings.TrimSuffix(su.Hostname(), "."))
		if selfHost != "" && host == selfHost && port == su.Port() {
			allowed = true
		}
	}
	if !allowed {
		for _, rule := range strings.Split(os.Getenv("OAUTH_ALLOWED_RETURN_HOSTS"), ",") {
			r := strings.ToLower(strings.TrimSpace(rule))
			if r == "" {
				continue
			}
			ruleHost := r
			rulePort := ""
			if strings.Contains(r, "://") {
				ru, rerr := url.Parse(r)
				if rerr != nil || ru.Host == "" || !strings.EqualFold(ru.Scheme, scheme) {
					continue
				}
				ruleHost = ru.Hostname()
				rulePort = ru.Port()
			} else if strings.Contains(r, ":") {
				h, p, perr := net.SplitHostPort(r)
				if perr != nil || p == "" {
					continue
				}
				ruleHost = h
				rulePort = p
			}
			ruleHost = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(ruleHost)), ".")
			if ruleHost == "" || port != rulePort {
				continue
			}
			if strings.HasPrefix(ruleHost, "*.") {
				suf := ruleHost[1:]
				if len(host) > len(suf) && strings.HasSuffix(host, suf) {
					allowed = true
					break
				}
			} else if host == ruleHost {
				allowed = true
				break
			}
		}
	}
	if !allowed {
		return ""
	}
	outHost := host
	if strings.Contains(outHost, ":") {
		outHost = "[" + outHost + "]"
	}
	if port != "" {
		return scheme + "://" + outHost + ":" + port
	}
	return scheme + "://" + outHost
}

func newRouter(db *gorm.DB) *gin.Engine {
	if st == nil {
		st = newStore(db)
	}

	subFS, err := fs.Sub(distFS, "web/dist")
	if err != nil {
		panic(err)
	}
	inertia := pfinertia.New(pfinertia.Config{
		RootTitle: "第三方登录与统一跳板中心 · svc-oauth",
		BasePath:  consolePrefix,
		DistFS:    subFS,
		EntryName: "src/main.js",
		HeadHTML:  pfinertia.DefaultPFUIHead,
	})
	inertia.ShareFunc(func(c *gin.Context) map[string]any {
		claims, authErr := identity(c)
		if authErr != nil || claims == nil {
			return map[string]any{"auth": map[string]any{}}
		}
		return map[string]any{
			"auth": map[string]any{
				"userId":   claims.UserId,
				"username": claims.Username,
				"role":     claims.Role,
			},
		}
	})

	r := gin.New()
	r.Use(gin.Recovery())

	r.GET("/healthz", func(c *gin.Context) { c.JSON(200, gin.H{"ok": true}) })
	r.GET("/readyz", func(c *gin.Context) {
		if draining.Load() {
			c.JSON(503, gin.H{"error": "draining"})
			return
		}
		c.JSON(200, gin.H{"ok": true})
	})

	// 1. 公开接口：前端登录页动态拉取已启用的登录渠道（若传 ?client_id=xxx 自动按该外部应用允许的渠道过滤）
	r.GET("/api/oauth/providers", func(c *gin.Context) {
		clientFilter := strings.TrimSpace(c.Query("client_id"))
		var allowedCSV string
		if clientFilter != "" {
			var cl OAuthClientRow
			if err := db.Where("client_id = ? AND enabled = ?", clientFilter, true).First(&cl).Error; err != nil {
				c.JSON(404, gin.H{"error": "oauth client not found or disabled"})
				return
			}
			allowedCSV = cl.AllowedProviders
		}

		rows, lerr := listDecoratedProviders(db)
		if lerr != nil {
			c.JSON(500, gin.H{"error": lerr.Error()})
			return
		}
		type publicItem struct {
			ID           string `json:"id"`
			Driver       string `json:"driver"`
			DisplayName  string `json:"displayName"`
			Icon         string `json:"icon"`
			AuthorizeURL string `json:"authorizeUrl"`
		}
		items := make([]publicItem, 0)
		for _, row := range rows {
			if !row.Enabled || strings.TrimSpace(row.ClientID) == "" || !row.HasSecret {
				continue
			}
			if clientFilter != "" && !providerAllowedForClient(row.ID, allowedCSV) {
				continue
			}
			items = append(items, publicItem{
				ID:           row.ID,
				Driver:       row.Driver,
				DisplayName:  row.DisplayName,
				Icon:         row.Icon,
				AuthorizeURL: "/api/oauth/" + row.ID + "/authorize",
			})
		}
		c.JSON(200, gin.H{"providers": items})
	})

	// 2. 系统内一次性兑换码换平台 JWT 对
	r.POST("/api/oauth/exchange", handleExchange)

	// 2b. Web3 非托管钱包登录与绑定（EVM EIP-4361 SIWE & Solana Ed25519 SIWS + 第三方 DApp 加密跳板）
	mountWeb3Routes(r, db)

	// 3. 第三方外部应用服务端 Ticket 一次性核验接口（HMAC-SHA256 验签 + 防重放）
	r.POST("/api/oauth/external/verify", func(c *gin.Context) {
		var in struct {
			ClientID string `json:"clientId"`
			Ticket   string `json:"ticket"`
			TS       string `json:"ts"`
			Nonce    string `json:"nonce"`
			Sig      string `json:"sig"`
		}
		if err := c.ShouldBindJSON(&in); err != nil {
			c.JSON(400, gin.H{"error": err.Error()})
			return
		}
		cid := strings.ToLower(strings.TrimSpace(in.ClientID))
		ticket := strings.TrimSpace(in.Ticket)
		if cid == "" || ticket == "" || in.TS == "" || in.Nonce == "" || in.Sig == "" {
			c.JSON(400, gin.H{"error": "clientId, ticket, ts, nonce, and sig are required"})
			return
		}
		tsInt, perr := strconv.ParseInt(strings.TrimSpace(in.TS), 10, 64)
		if perr != nil || math.Abs(float64(time.Now().Unix()-tsInt)) > 300 {
			c.JSON(401, gin.H{"error": "timestamp expired or invalid"})
			return
		}
		var cl OAuthClientRow
		if err := db.Where("client_id = ? AND enabled = ?", cid, true).First(&cl).Error; err != nil {
			c.JSON(403, gin.H{"error": "unknown or disabled client"})
			return
		}
		secret, derr := decryptSecret(db, cl.SigningSecretEnc)
		if derr != nil || secret == "" {
			c.JSON(500, gin.H{"error": "client secret unavailable"})
			return
		}
		expected := computeTicketVerifyHMAC(secret, cid, ticket, strings.TrimSpace(in.TS), strings.TrimSpace(in.Nonce))
		if !hmac.Equal([]byte(strings.ToLower(strings.TrimSpace(in.Sig))), []byte(expected)) {
			c.JSON(401, gin.H{"error": "invalid hmac signature"})
			return
		}
		stored := st.takeCode("ext:" + ticket)
		if stored == nil {
			c.JSON(401, gin.H{"error": "invalid or already consumed ticket"})
			return
		}
		c.JSON(200, gin.H{"assertion": stored})
	})

	// 4. 管理后台 UI（Inertia + Vue 3 + pf-ui）
	inertia.MountConsole(r, func(c *gin.Context) {
		claims, authErr := identity(c)
		isAdmin := authErr == nil && claims != nil && claims.IsSuperAdmin()
		inertia.Render(c, "Console/Index", pfinertia.Props{
			"selfUrl": selfURL(),
			"hasProxy": strings.TrimSpace(os.Getenv("PF_OUTBOUND_PROXY")) != "" ||
				strings.TrimSpace(os.Getenv("HTTPS_PROXY")) != "",
			"providers": pfinertia.LazyOnVisit(func(_ *gin.Context) (any, error) {
				if !isAdmin {
					return []OAuthProviderRow{}, nil
				}
				return listDecoratedProviders(db)
			}),
			"clients": pfinertia.LazyOnVisit(func(_ *gin.Context) (any, error) {
				if !isAdmin {
					return []OAuthClientRow{}, nil
				}
				return listDecoratedClients(db)
			}),
		})
	})

	// 5. 管理员配置 CRUD 接口（登录渠道 + 外部回调客户端）
	adminGroup := r.Group("/api/oauth/admin")
	{
		adminGroup.GET("/providers", func(c *gin.Context) {
			if _, ok := requireAdmin(c); !ok {
				return
			}
			rows, lerr := listDecoratedProviders(db)
			if lerr != nil {
				c.JSON(500, gin.H{"error": lerr.Error()})
				return
			}
			c.JSON(200, gin.H{"providers": rows, "selfUrl": selfURL()})
		})

		adminGroup.PUT("/providers/:id", func(c *gin.Context) {
			if _, ok := requireAdmin(c); !ok {
				return
			}
			id := strings.ToLower(strings.TrimSpace(c.Param("id")))
			if (!slugRegex.MatchString(id) && !isBuiltinPresetID(id)) || reservedRouteIDs[id] {
				c.JSON(400, gin.H{"error": "invalid or reserved provider id (use 2-48 chars a-z0-9_-)"})
				return
			}
			var in struct {
				Driver       string `json:"driver"`
				DisplayName  string `json:"displayName"`
				Icon         string `json:"icon"`
				Enabled      bool   `json:"enabled"`
				ClientID     string `json:"clientId"`
				ClientSecret string `json:"clientSecret"`
				Scopes       string `json:"scopes"`
				AuthURL      string `json:"authUrl"`
				TokenURL     string `json:"tokenUrl"`
				UserInfoURL  string `json:"userInfoUrl"`
				IssuerURL    string `json:"issuerUrl"`
				IDField      string `json:"idField"`
				NameField    string `json:"nameField"`
				EmailField   string `json:"emailField"`
				UseProxy     string `json:"useProxy"`
				AuthStyle    string `json:"authStyle"`
				SortOrder    *int   `json:"sortOrder"`
			}
			if err := c.ShouldBindJSON(&in); err != nil {
				c.JSON(400, gin.H{"error": err.Error()})
				return
			}

			var existing OAuthProviderRow
			exists := db.Where("id = ?", id).First(&existing).Error == nil

			driver := strings.ToLower(strings.TrimSpace(in.Driver))
			if driver == "" && exists {
				driver = existing.Driver
			}
			if !validDriver[driver] {
				c.JSON(400, gin.H{"error": "unsupported driver (allowed: google, discord, x, instagram, facebook, twitch, github, wechat, feishu, oidc, oauth2)"})
				return
			}

			for fieldName, rawURL := range map[string]string{
				"issuerUrl":   strings.TrimSpace(in.IssuerURL),
				"authUrl":     strings.TrimSpace(in.AuthURL),
				"tokenUrl":    strings.TrimSpace(in.TokenURL),
				"userInfoUrl": strings.TrimSpace(in.UserInfoURL),
			} {
				if rawURL != "" {
					if uerr := pfnet.ValidateExternalURL(rawURL); uerr != nil {
						c.JSON(400, gin.H{"error": "invalid " + fieldName + ": " + uerr.Error()})
						return
					}
				}
			}

			encSecret := existing.ClientSecretEnc
			if sec := strings.TrimSpace(in.ClientSecret); sec != "" && !strings.HasPrefix(sec, "••") {
				var eerr error
				encSecret, eerr = encryptSecret(db, sec)
				if eerr != nil {
					c.JSON(500, gin.H{"error": "encrypt secret: " + eerr.Error()})
					return
				}
			}

			displayName := strings.TrimSpace(in.DisplayName)
			if displayName == "" {
				displayName = firstNonEmpty(existing.DisplayName, strings.ToUpper(id[:1])+id[1:])
			}
			sortOrder := existing.SortOrder
			if !exists && sortOrder == 0 {
				sortOrder = 100
			}
			if in.SortOrder != nil {
				sortOrder = *in.SortOrder
			}
			useProxy := strings.ToLower(strings.TrimSpace(in.UseProxy))
			if useProxy != "auto" && useProxy != "proxy" && useProxy != "direct" {
				useProxy = firstNonEmpty(existing.UseProxy, "auto")
			}
			authStyle := strings.ToLower(strings.TrimSpace(in.AuthStyle))
			if authStyle != "post" && authStyle != "basic" && authStyle != "json" {
				defaultStyle := "post"
				if driver == "x" {
					defaultStyle = "basic"
				}
				if driver == "x" && (existing.AuthStyle == "" || (id == "x" && existing.AuthURL == "")) {
					authStyle = "basic"
				} else {
					authStyle = firstNonEmpty(existing.AuthStyle, defaultStyle)
				}
			}

			row := OAuthProviderRow{
				ID:              id,
				Driver:          driver,
				DisplayName:     displayName,
				Icon:            firstNonEmpty(in.Icon, existing.Icon, driver),
				Enabled:         in.Enabled,
				ClientID:        strings.TrimSpace(in.ClientID),
				ClientSecretEnc: encSecret,
				Scopes:          strings.TrimSpace(in.Scopes),
				AuthURL:         strings.TrimSpace(in.AuthURL),
				TokenURL:        strings.TrimSpace(in.TokenURL),
				UserInfoURL:     strings.TrimSpace(in.UserInfoURL),
				IssuerURL:       strings.TrimSpace(in.IssuerURL),
				IDField:         strings.TrimSpace(in.IDField),
				NameField:       strings.TrimSpace(in.NameField),
				EmailField:      strings.TrimSpace(in.EmailField),
				UseProxy:        useProxy,
				AuthStyle:       authStyle,
				SortOrder:       sortOrder,
				UpdatedAt:       time.Now(),
			}
			if err := db.Clauses(clause.OnConflict{UpdateAll: true}).Create(&row).Error; err != nil {
				c.JSON(500, gin.H{"error": err.Error()})
				return
			}
			decorateProviderRow(&row)
			c.JSON(200, gin.H{"provider": row})
		})

		adminGroup.DELETE("/providers/:id", func(c *gin.Context) {
			if _, ok := requireAdmin(c); !ok {
				return
			}
			id := strings.ToLower(strings.TrimSpace(c.Param("id")))
			if isBuiltinPresetID(id) {
				c.JSON(400, gin.H{"error": "内置预设渠道不可删除，请直接关闭启用开关"})
				return
			}
			if err := db.Where("id = ?", id).Delete(&OAuthProviderRow{}).Error; err != nil {
				c.JSON(500, gin.H{"error": err.Error()})
				return
			}
			c.JSON(200, gin.H{"ok": true})
		})

		// ── 外部第三方重定向客户端管理（oauth_clients） ──
		adminGroup.GET("/clients", func(c *gin.Context) {
			if _, ok := requireAdmin(c); !ok {
				return
			}
			rows, lerr := listDecoratedClients(db)
			if lerr != nil {
				c.JSON(500, gin.H{"error": lerr.Error()})
				return
			}
			c.JSON(200, gin.H{"clients": rows})
		})

		adminGroup.PUT("/clients/:id", func(c *gin.Context) {
			if _, ok := requireAdmin(c); !ok {
				return
			}
			cid := strings.ToLower(strings.TrimSpace(c.Param("id")))
			if !slugRegex.MatchString(cid) {
				c.JSON(400, gin.H{"error": "invalid clientId (use 2-48 chars a-z0-9_-)"})
				return
			}
			var in struct {
				Name              string `json:"name"`
				Enabled           *bool  `json:"enabled"`
				SigningSecret     string `json:"signingSecret"`
				AllowedRedirects  string `json:"allowedRedirects"`
				AllowedProviders  string `json:"allowedProviders"`
				EncryptPayload    *bool  `json:"encryptPayload"`
				DeliveryMode      string `json:"deliveryMode"`
				IssuePlatformUser *bool  `json:"issuePlatformUser"`
			}
			if err := c.ShouldBindJSON(&in); err != nil {
				c.JSON(400, gin.H{"error": err.Error()})
				return
			}
			if strings.TrimSpace(in.AllowedRedirects) == "" {
				c.JSON(400, gin.H{"error": "allowedRedirects 白名单不能为空"})
				return
			}

			var existing OAuthClientRow
			exists := db.Where("client_id = ?", cid).First(&existing).Error == nil

			plainGenerated := ""
			encSecret := existing.SigningSecretEnc
			if customSec := strings.TrimSpace(in.SigningSecret); customSec != "" && !strings.HasPrefix(customSec, "••") {
				var eerr error
				encSecret, eerr = encryptSecret(db, customSec)
				if eerr != nil {
					c.JSON(500, gin.H{"error": eerr.Error()})
					return
				}
			} else if encSecret == "" {
				var gerr error
				plainGenerated, gerr = generateSigningSecretHex()
				if gerr != nil {
					c.JSON(500, gin.H{"error": gerr.Error()})
					return
				}
				encSecret, gerr = encryptSecret(db, plainGenerated)
				if gerr != nil {
					c.JSON(500, gin.H{"error": gerr.Error()})
					return
				}
			}

			enabled := true
			if exists {
				enabled = existing.Enabled
			}
			if in.Enabled != nil {
				enabled = *in.Enabled
			}
			encryptPayload := true
			if exists {
				encryptPayload = existing.EncryptPayload
			}
			if in.EncryptPayload != nil {
				encryptPayload = *in.EncryptPayload
			}
			issueUser := false
			if exists {
				issueUser = existing.IssuePlatformUser
			}
			if in.IssuePlatformUser != nil {
				issueUser = *in.IssuePlatformUser
			}
			delivery := strings.ToLower(strings.TrimSpace(in.DeliveryMode))
			if delivery != "payload" && delivery != "ticket" {
				delivery = firstNonEmpty(existing.DeliveryMode, "payload")
			}

			row := OAuthClientRow{
				ClientID:          cid,
				Name:              firstNonEmpty(in.Name, existing.Name, cid),
				Enabled:           enabled,
				SigningSecretEnc:  encSecret,
				AllowedRedirects:  strings.TrimSpace(in.AllowedRedirects),
				AllowedProviders:  strings.TrimSpace(in.AllowedProviders),
				EncryptPayload:    encryptPayload,
				DeliveryMode:      delivery,
				IssuePlatformUser: issueUser,
				UpdatedAt:         time.Now(),
			}
			if err := db.Clauses(clause.OnConflict{UpdateAll: true}).Create(&row).Error; err != nil {
				c.JSON(500, gin.H{"error": err.Error()})
				return
			}
			row.HasSecret = true
			resp := gin.H{"client": row}
			if plainGenerated != "" {
				resp["generatedSecret"] = plainGenerated
			}
			c.JSON(200, resp)
		})

		adminGroup.POST("/clients/:id/rotate-secret", func(c *gin.Context) {
			if _, ok := requireAdmin(c); !ok {
				return
			}
			cid := strings.ToLower(strings.TrimSpace(c.Param("id")))
			var existing OAuthClientRow
			if err := db.Where("client_id = ?", cid).First(&existing).Error; err != nil {
				c.JSON(404, gin.H{"error": "client not found"})
				return
			}
			newSec, err := generateSigningSecretHex()
			if err != nil {
				c.JSON(500, gin.H{"error": err.Error()})
				return
			}
			encSec, err := encryptSecret(db, newSec)
			if err != nil {
				c.JSON(500, gin.H{"error": err.Error()})
				return
			}
			if err := db.Model(&OAuthClientRow{}).Where("client_id = ?", cid).
				Updates(map[string]any{"signing_secret_enc": encSec, "updated_at": time.Now()}).Error; err != nil {
				c.JSON(500, gin.H{"error": err.Error()})
				return
			}
			c.JSON(200, gin.H{"clientId": cid, "generatedSecret": newSec})
		})

		adminGroup.DELETE("/clients/:id", func(c *gin.Context) {
			if _, ok := requireAdmin(c); !ok {
				return
			}
			cid := strings.ToLower(strings.TrimSpace(c.Param("id")))
			if err := db.Where("client_id = ?", cid).Delete(&OAuthClientRow{}).Error; err != nil {
				c.JSON(500, gin.H{"error": err.Error()})
				return
			}
			c.JSON(200, gin.H{"ok": true})
		})
	}

	// 6. 公开 OAuth 授权跳转与回调端点（同时支撑「系统内应用默认跳转」与「第三方白名单加密签名跳转」）
	r.GET("/api/oauth/:provider/authorize", func(c *gin.Context) {
		provID := strings.ToLower(strings.TrimSpace(c.Param("provider")))
		p, found, rerr := resolveProvider(db, provID)
		if !found {
			c.JSON(404, gin.H{"error": "unknown provider"})
			return
		}
		if rerr != nil {
			if errors.Is(rerr, ErrNotConfigured) {
				c.JSON(501, gin.H{"error": rerr.Error()})
				return
			}
			log.Printf("svc-oauth: authorize resolve %s failed: %v", provID, sanitizeOutboundErr(rerr))
			c.JSON(500, gin.H{"error": "oauth provider unavailable"})
			return
		}

		meta := stateMeta{Provider: provID}
		clientID := strings.ToLower(strings.TrimSpace(c.Query("client_id")))
		if clientID != "" {
			// 分支 A：第三方外部回调模式（强校验 client_id 启用状态、渠道许可与 redirect_uri 白名单）
			var cl OAuthClientRow
			if err := db.Where("client_id = ? AND enabled = ?", clientID, true).First(&cl).Error; err != nil {
				c.JSON(403, gin.H{"error": "unknown or disabled oauth client"})
				return
			}
			if !providerAllowedForClient(provID, cl.AllowedProviders) {
				c.JSON(403, gin.H{"error": "provider is not enabled for this client"})
				return
			}
			redirectURI := strings.TrimSpace(c.Query("redirect_uri"))
			if !matchRedirectAllowlist(redirectURI, cl.AllowedRedirects) {
				c.JSON(403, gin.H{"error": "redirect_uri does not match client allowlist"})
				return
			}
			delivery := strings.ToLower(strings.TrimSpace(c.Query("delivery")))
			if delivery != "payload" && delivery != "ticket" {
				delivery = cl.DeliveryMode
			}
			meta.ClientID = clientID
			meta.RedirectURI = redirectURI
			meta.ExtState = strings.TrimSpace(c.Query("ext_state"))
			if meta.ExtState == "" {
				meta.ExtState = strings.TrimSpace(c.Query("client_state"))
			}
			meta.Delivery = delivery
		} else {
			// 分支 B：默认系统内应用模式（仅允许单斜杠站内相对路径 return_to；跨子站域名须命中 OAUTH_ALLOWED_RETURN_HOSTS）
			meta.ReturnTo = sanitizeReturnTo(c.Query("return_to"))
			if rawOrigin := strings.TrimSpace(c.Query("return_origin")); rawOrigin != "" {
				meta.ReturnOrigin = sanitizeReturnOrigin(rawOrigin)
			} else if xfh := firstForwardedHost(c.Request); xfh != "" {
				scheme := "https"
				if p := strings.ToLower(strings.TrimSpace(c.GetHeader("X-Forwarded-Proto"))); p == "http" || p == "https" {
					scheme = p
				}
				meta.ReturnOrigin = sanitizeReturnOrigin(scheme + "://" + xfh)
			}
		}

		state := newState()
		var loc string
		var err error
		if pp, ok := p.(pkceProvider); ok && pp.NeedsPKCE() {
			verifier := newPKCEVerifier()
			sum := sha256.Sum256([]byte(verifier))
			challenge := base64.RawURLEncoding.EncodeToString(sum[:])
			meta.CodeVerifier = verifier
			st.putStateMeta(state, meta)
			loc, err = pp.StartWithPKCE(state, challenge)
		} else {
			st.putStateMeta(state, meta)
			loc, err = p.Start(state)
		}
		if err != nil {
			if errors.Is(err, ErrNotConfigured) {
				c.JSON(501, gin.H{"error": err.Error()})
				return
			}
			log.Printf("svc-oauth: authorize start %s failed: %v", provID, sanitizeOutboundErr(err))
			c.JSON(500, gin.H{"error": "failed to initiate oauth authorization"})
			return
		}
		c.Redirect(http.StatusFound, loc)
	})

	r.GET("/api/oauth/:provider/callback", func(c *gin.Context) {
		provID := strings.ToLower(strings.TrimSpace(c.Param("provider")))
		p, found, rerr := resolveProvider(db, provID)
		if !found {
			c.JSON(404, gin.H{"error": "unknown provider"})
			return
		}
		if rerr != nil {
			if errors.Is(rerr, ErrNotConfigured) {
				c.JSON(501, gin.H{"error": rerr.Error()})
				return
			}
			log.Printf("svc-oauth: callback resolve %s failed: %v", provID, sanitizeOutboundErr(rerr))
			c.JSON(500, gin.H{"error": "oauth provider unavailable"})
			return
		}
		state := c.Query("state")
		code := c.Query("code")
		meta, ok := st.takeStateMeta(state)
		if !ok || (meta.Provider != "" && !strings.EqualFold(meta.Provider, provID)) {
			c.JSON(401, gin.H{"error": "invalid or expired state"})
			return
		}
		if upstreamErr := strings.TrimSpace(c.Query("error")); upstreamErr != "" {
			errDesc := strings.TrimSpace(c.Query("error_description"))
			if meta.ClientID != "" {
				var cl OAuthClientRow
				if err := db.Where("client_id = ? AND enabled = ?", meta.ClientID, true).First(&cl).Error; err == nil && matchRedirectAllowlist(meta.RedirectURI, cl.AllowedRedirects) {
					if u, perr := url.Parse(meta.RedirectURI); perr == nil {
						q := u.Query()
						q.Set("error", upstreamErr)
						if errDesc != "" {
							q.Set("error_description", errDesc)
						}
						q.Set("provider", provID)
						if meta.ExtState != "" {
							q.Set("state", meta.ExtState)
						}
						u.RawQuery = q.Encode()
						c.Redirect(http.StatusFound, u.String())
						return
					}
				}
			} else if rt := sanitizeReturnTo(meta.ReturnTo); rt != "" {
				if u, perr := url.Parse(rt); perr == nil {
					q := u.Query()
					q.Set("oauth_error", upstreamErr)
					if errDesc != "" {
						q.Set("error_description", errDesc)
					}
					q.Set("provider", provID)
					u.RawQuery = q.Encode()
					dest := u.String()
					if origin := sanitizeReturnOrigin(meta.ReturnOrigin); origin != "" {
						dest = origin + dest
					}
					c.Redirect(http.StatusFound, dest)
					return
				}
			}
			c.JSON(400, gin.H{"error": upstreamErr, "errorDescription": errDesc, "provider": provID})
			return
		}
		var profile *ExternalProfile
		var err error
		if pp, ok := p.(pkceProvider); ok && pp.NeedsPKCE() {
			profile, err = pp.CallbackWithPKCE(code, meta.CodeVerifier)
		} else {
			profile, err = p.Callback(code)
		}
		if err != nil {
			if errors.Is(err, ErrNotConfigured) {
				c.JSON(501, gin.H{"error": err.Error()})
				return
			}
			log.Printf("svc-oauth: callback %s failed: %v", provID, sanitizeOutboundErr(err))
			c.JSON(500, gin.H{"error": "oauth callback exchange failed"})
			return
		}

		// 分支 A：外部第三方 URL 加密签名重定向模式
		if meta.ClientID != "" {
			var cl OAuthClientRow
			if err := db.Where("client_id = ? AND enabled = ?", meta.ClientID, true).First(&cl).Error; err != nil {
				c.JSON(403, gin.H{"error": "oauth client disabled"})
				return
			}
			if !matchRedirectAllowlist(meta.RedirectURI, cl.AllowedRedirects) {
				c.JSON(403, gin.H{"error": "redirect_uri no longer allowed"})
				return
			}
			signingSecret, derr := decryptSecret(db, cl.SigningSecretEnc)
			if derr != nil || signingSecret == "" {
				c.JSON(500, gin.H{"error": "client signing secret unavailable"})
				return
			}

			exchangeCode := ""
			if cl.IssuePlatformUser {
				tokens, exErr := exchangeExternal(profile)
				if exErr != nil {
					log.Printf("svc-oauth: callback %s external-login failed: %v", provID, sanitizeOutboundErr(exErr))
					c.JSON(500, gin.H{"error": "failed to provision platform session"})
					return
				}
				exchangeCode = newState()
				st.putCode(exchangeCode, tokens)
			}

			now := time.Now().Unix()
			assertion := ExternalAssertion{
				ClientID:      cl.ClientID,
				Provider:      profile.Provider,
				Subject:       profile.Subject,
				DisplayName:   profile.DisplayName,
				Username:      profile.Username,
				Email:         profile.Email,
				EmailVerified: profile.EmailVerified,
				Avatar:        profile.Avatar,
				Extra:         profile.Extra,
				State:         meta.ExtState,
				ExchangeCode:  exchangeCode,
				IssuedAt:      now,
				ExpiresAt:     now + 300,
			}

			delivery := firstNonEmpty(meta.Delivery, cl.DeliveryMode, "payload")
			if delivery == "ticket" {
				ticket := newState()
				ticketData := map[string]any{
					"clientId":      assertion.ClientID,
					"provider":      assertion.Provider,
					"subject":       assertion.Subject,
					"displayName":   assertion.DisplayName,
					"email":         assertion.Email,
					"emailVerified": assertion.EmailVerified,
					"state":         assertion.State,
					"exchangeCode":  assertion.ExchangeCode,
					"iat":           assertion.IssuedAt,
					"exp":           assertion.ExpiresAt,
				}
				if assertion.Username != "" {
					ticketData["username"] = assertion.Username
				}
				if assertion.Avatar != "" {
					ticketData["avatar"] = assertion.Avatar
				}
				if len(assertion.Extra) > 0 {
					ticketData["extra"] = assertion.Extra
				}
				st.putCode("ext:"+ticket, ticketData)
				loc, berr := buildSignedTicketRedirectURL(meta.RedirectURI, cl.ClientID, signingSecret, ticket, meta.ExtState)
				if berr != nil {
					log.Printf("svc-oauth: callback %s build ticket redirect failed: %v", provID, sanitizeOutboundErr(berr))
					c.JSON(500, gin.H{"error": "failed to build client redirect"})
					return
				}
				c.Redirect(http.StatusFound, loc)
				return
			}

			loc, berr := buildSignedPayloadRedirectURL(meta.RedirectURI, cl, signingSecret, assertion)
			if berr != nil {
				log.Printf("svc-oauth: callback %s build payload redirect failed: %v", provID, sanitizeOutboundErr(berr))
				c.JSON(500, gin.H{"error": "failed to build client redirect"})
				return
			}
			c.Redirect(http.StatusFound, loc)
			return
		}

		// 分支 B：默认系统内应用登录模式
		tokens, err := exchangeExternal(profile)
		if err != nil {
			log.Printf("svc-oauth: callback %s external-login failed: %v", provID, sanitizeOutboundErr(err))
			c.JSON(500, gin.H{"error": "failed to exchange oauth identity"})
			return
		}
		tokens["profile"] = map[string]any{
			"provider":    profile.Provider,
			"subject":     profile.Subject,
			"displayName": profile.DisplayName,
			"username":    profile.Username,
			"email":       profile.Email,
			"avatar":      profile.Avatar,
		}
		once := newState()
		st.putCode(once, tokens)

		if rt := sanitizeReturnTo(meta.ReturnTo); rt != "" {
			if u, perr := url.Parse(rt); perr == nil {
				q := u.Query()
				q.Set("oauth_code", once)
				q.Set("provider", provID)
				u.RawQuery = q.Encode()
				dest := u.String()
				if origin := sanitizeReturnOrigin(meta.ReturnOrigin); origin != "" {
					dest = origin + dest
				}
				c.Redirect(http.StatusFound, dest)
				return
			}
		}
		c.JSON(200, gin.H{"exchangeCode": once, "expiresIn": int(codeTTL.Seconds())})
	})

	return r
}

func handleExchange(c *gin.Context) {
	var in struct {
		Code string `json:"code"`
	}
	if err := c.ShouldBindJSON(&in); err != nil {
		c.JSON(400, gin.H{"error": "invalid request json"})
		return
	}
	code := strings.TrimSpace(in.Code)
	if code == "" || strings.Contains(code, ":") {
		c.JSON(400, gin.H{"error": "invalid exchange code"})
		return
	}
	tokens := st.takeCode(code)
	if tokens == nil {
		c.JSON(401, gin.H{"error": "invalid or expired exchange code"})
		return
	}
	c.JSON(200, tokens)
}

func isDevMockEnabled() bool {
	v := strings.ToLower(strings.TrimSpace(os.Getenv("OAUTH_DEV_MOCK")))
	return v == "true" || v == "1"
}

func newState() string {
	b := make([]byte, 18)
	_, _ = rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

// newPKCEVerifier generates a 43-character URL-safe base64 string (32 random bytes),
// strictly compliant with RFC 7636 §4.1 (43..128 characters).
func newPKCEVerifier() string {
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}
