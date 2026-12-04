package main

import (
	"context"
	"crypto/rand"
	"embed"
	"encoding/base64"
	"errors"
	"io/fs"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"regexp"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/platfarmai/sdk/go/pfinertia"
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
		"google": true, "discord": true, "github": true,
		"wechat": true, "feishu": true, "oidc": true, "oauth2": true,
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

	registerProvider(newMockProvider())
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

func sanitizeReturnTo(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	// 严格仅允许站内相对路径（以单斜杠开头且非 // 协议相对跳转），彻底阻断开放重定向漏洞。
	if strings.HasPrefix(s, "/") && !strings.HasPrefix(s, "//") && !strings.ContainsAny(s, "\\\r\n") {
		return s
	}
	return ""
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
		RootTitle: "第三方登录中心 · svc-oauth",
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

	// 1. 公开接口：前端登录页动态拉取当前已启用的第三方登录按钮列表（绝不返回密钥）
	r.GET("/api/oauth/providers", func(c *gin.Context) {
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

	// 2. 公开接口：一次性兑换码换取平台 JWT Token 对
	r.POST("/api/oauth/exchange", handleExchange)

	// 3. 管理后台 UI（Inertia + Vue 3 + pf-ui）
	inertia.MountConsole(r, func(c *gin.Context) {
		claims, authErr := identity(c)
		isAdmin := authErr == nil && claims != nil && claims.Role == "admin"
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
		})
	})

	// 4. 管理员配置 CRUD 接口（强制校验 admin 角色）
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
			if !slugRegex.MatchString(id) || id == "mock" || id == "admin" || id == "console" || id == "providers" || id == "exchange" {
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
				c.JSON(400, gin.H{"error": "unsupported driver (allowed: google, discord, github, wechat, feishu, oidc, oauth2)"})
				return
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
			if authStyle != "post" && authStyle != "basic" {
				authStyle = firstNonEmpty(existing.AuthStyle, "post")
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
	}

	// 5. 公开 OAuth 授权跳转与回调端点（完全兼容存量路径与契约测试）
	r.GET("/api/oauth/:provider/authorize", func(c *gin.Context) {
		provID := c.Param("provider")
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
			c.JSON(500, gin.H{"error": rerr.Error()})
			return
		}
		state := newState()
		returnTo := sanitizeReturnTo(c.Query("return_to"))
		st.putStateMeta(state, stateMeta{Provider: provID, ReturnTo: returnTo})
		loc, err := p.Start(state)
		if err != nil {
			if errors.Is(err, ErrNotConfigured) {
				c.JSON(501, gin.H{"error": err.Error()})
				return
			}
			c.JSON(500, gin.H{"error": err.Error()})
			return
		}
		c.Redirect(http.StatusFound, loc)
	})

	r.GET("/api/oauth/:provider/callback", func(c *gin.Context) {
		provID := c.Param("provider")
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
			c.JSON(500, gin.H{"error": rerr.Error()})
			return
		}
		state := c.Query("state")
		code := c.Query("code")
		meta, ok := st.takeStateMeta(state)
		if !ok || (meta.Provider != "" && !strings.EqualFold(meta.Provider, provID)) {
			c.JSON(401, gin.H{"error": "invalid or expired state"})
			return
		}
		profile, err := p.Callback(code)
		if err != nil {
			if errors.Is(err, ErrNotConfigured) {
				c.JSON(501, gin.H{"error": err.Error()})
				return
			}
			c.JSON(500, gin.H{"error": err.Error()})
			return
		}
		tokens, err := exchangeExternal(profile)
		if err != nil {
			c.JSON(500, gin.H{"error": err.Error()})
			return
		}
		once := newState()
		st.putCode(once, tokens)

		// 若前端授权时传入了合法站内 return_to（如 /login/callback），自动 302 带回一次性兑换码；
		// 未传 return_to 时保持默认 JSON 响应，100% 兼容存量契约测试与 API 调用方。
		if rt := sanitizeReturnTo(meta.ReturnTo); rt != "" {
			u, perr := url.Parse(rt)
			if perr == nil {
				q := u.Query()
				q.Set("oauth_code", once)
				q.Set("provider", provID)
				u.RawQuery = q.Encode()
				c.Redirect(http.StatusFound, u.String())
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
	_ = c.ShouldBindJSON(&in)
	tokens := st.takeCode(in.Code)
	if tokens == nil {
		c.JSON(401, gin.H{"error": "invalid or expired exchange code"})
		return
	}
	c.JSON(200, tokens)
}

func newState() string {
	b := make([]byte, 18)
	_, _ = rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}
