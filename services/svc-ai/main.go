// svc-ai — 平台 AI 管理中心（specs/029）：Anthropic/OpenAI 透传网关 + provider/别名/虚拟 key/用量管理（pform + pfinertia）。
package main

import (
	"context"
	"embed"
	"io/fs"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/platfarmai/sdk/go/pfauth"
	"github.com/platfarmai/sdk/go/pfinertia"
	"github.com/platfarmai/sdk/go/pform"
	"gorm.io/gorm"
)

const (
	mount         = "/api/ai"
	consolePrefix = mount + "/console"
	pfUIHead      = `<link rel="stylesheet" href="/platform/ui/v1/pf-ui.css"><link rel="stylesheet" href="/platform/ui/v1/tw.css"><script type="module" src="/platform/ui/v1/pf-ui.js"></script>`
)

//go:embed all:web/dist
var distFS embed.FS

var draining atomic.Bool

func resolveIdentity(c *gin.Context) (*pfauth.Claims, error) {
	authHeader := c.GetHeader("Authorization")
	if authHeader == "" {
		if ck, err := c.Cookie("pf_access"); err == nil && strings.TrimSpace(ck) != "" {
			authHeader = "Bearer " + strings.TrimSpace(ck)
		}
	}
	return pfauth.Identity(authHeader, c.GetHeader("X-PF-User-Token"))
}

func requireUser(c *gin.Context) {
	claims, err := resolveIdentity(c)
	if err != nil {
		c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": err.Error()})
		return
	}
	c.Set("claims", claims)
	c.Set("role", claims.Role)
	c.Set("username", claims.Username)
	c.Next()
}

func requireAdmin(c *gin.Context) {
	raw, _ := c.Get("claims")
	claims, _ := raw.(*pfauth.Claims)
	if claims == nil || !claims.IsSuperAdmin() {
		c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "需要平台超级管理员权限"})
	}
}

// seedProvider：providers 表为空且配置了种子 key 时自动建默认 provider（dev 降级路径）。
func seedProvider(ctx context.Context, ormDB *gorm.DB) {
	key := os.Getenv("AI_SEED_ANTHROPIC_KEY")
	if key == "" {
		return
	}
	provRepo := pform.NewRepo[Provider](ormDB)
	n, err := provRepo.Count(ctx)
	if err != nil || n > 0 {
		return
	}
	base := os.Getenv("AI_SEED_ANTHROPIC_BASE_URL")
	if base == "" {
		base = "https://api.anthropic.com"
	}
	if err := provRepo.Create(ctx, &Provider{
		Name:    "anthropic-default",
		Kind:    "anthropic",
		BaseURL: base,
		APIKey:  key,
		Enabled: true,
	}); err == nil {
		log.Println("seeded default anthropic provider from env")
	}
}

func main() {
	pfauth.Load()

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	dbURL := pform.MustEnvDSN("AI_DATABASE_URL")
	ormDB, err := pform.Open(dbURL)
	if err != nil {
		log.Fatalf("db connect: %v", err)
	}
	if sqlDB, dbErr := ormDB.DB(); dbErr == nil {
		defer sqlDB.Close()
	}
	if err := runMigrations(ormDB); err != nil {
		log.Fatalf("migrations: %v", err)
	}
	seedProvider(ctx, ormDB)

	gin.SetMode(gin.ReleaseMode)
	r, _ := newRouter(ormDB)

	srv := &http.Server{Addr: ":8080", Handler: r}
	go func() {
		log.Println("svc-ai listening on :8080")
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatal(err)
		}
	}()
	<-ctx.Done()
	draining.Store(true)
	n := 25
	if v := os.Getenv("PF_DRAIN_SECONDS"); v != "" {
		if p, err := strconv.Atoi(v); err == nil && p > 0 {
			n = p
		}
	}
	sctx, cancel := context.WithTimeout(context.Background(), time.Duration(n)*time.Second)
	defer cancel()
	_ = srv.Shutdown(sctx)
}

func newRouter(ormDB *gorm.DB) (*gin.Engine, *pfinertia.Engine) {
	subFS, err := fs.Sub(distFS, "web/dist")
	if err != nil {
		panic(err)
	}
	inertia := pfinertia.New(pfinertia.Config{
		RootTitle: "PlatFarm AI 中心",
		BasePath:  consolePrefix,
		DistFS:    subFS,
		EntryName: "src/main.js",
		HeadHTML:  pfUIHead,
	})

	r := gin.New()
	r.Use(gin.Recovery(), inertia.Middleware())

	r.GET("/healthz", func(c *gin.Context) { c.JSON(http.StatusOK, gin.H{"ok": true}) })
	r.GET("/readyz", func(c *gin.Context) {
		if draining.Load() {
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "draining"})
			return
		}
		c.JSON(http.StatusOK, gin.H{"ok": true})
	})
	r.GET(mount+"/me", func(c *gin.Context) {
		claims, err := resolveIdentity(c)
		if err != nil {
			c.JSON(http.StatusUnauthorized, gin.H{"error": err.Error()})
			return
		}
		c.JSON(http.StatusOK, gin.H{
			"service":  "svc-ai",
			"userId":   claims.UserId,
			"username": claims.Username,
			"role":     claims.Role,
		})
	})

	// 网关路径：同时支持虚拟 key 与平台身份 JWT（service / access token）
	r.POST(mount+"/v1/messages", proxyMessages(ormDB))
	r.POST(mount+"/v1/chat/completions", proxyChatCompletions(ormDB))
	r.POST(mount+"/v1/images/generations", proxyModel(ormDB, "images"))

	// CLI 异步任务路径：供业务服务或插件提交 / 轮询 CLI 执行任务
	r.GET(mount+"/v1/cli/runners", handleListCliRunners(ormDB))
	r.POST(mount+"/v1/cli/tasks", handleSubmitCliTask(ormDB))
	r.GET(mount+"/v1/cli/tasks", handleListCliTasks(ormDB))
	r.GET(mount+"/v1/cli/tasks/:id", handleGetCliTask(ormDB))

	// Web Console 终端 WebSocket 入口（使用 60s 一次性 Ticket 校验，避免 URL 泄露 JWT）
	r.GET(mount+"/admin/cli/terminal/ws", handleAdminTerminalWS())

	admin := r.Group(mount+"/admin", requireUser, requireAdmin)
	admin.GET("/providers", listProviders(ormDB))
	admin.POST("/providers", createProvider(ormDB, inertia))
	admin.PATCH("/providers/:id", updateProvider(ormDB, inertia))
	admin.DELETE("/providers/:id", deleteProvider(ormDB, inertia))
	admin.GET("/aliases", listAliases(ormDB))
	admin.POST("/aliases", createAlias(ormDB, inertia))
	admin.DELETE("/aliases/:id", deleteAlias(ormDB, inertia))
	admin.GET("/keys", listKeys(ormDB))
	admin.POST("/keys", createKey(ormDB, inertia))
	admin.PATCH("/keys/:id", updateKey(ormDB, inertia))
	admin.DELETE("/keys/:id", deleteKey(ormDB, inertia))
	admin.GET("/usage", usageSummary(ormDB))
	admin.GET("/cli/overview", handleAdminCliOverview(ormDB))
	admin.POST("/cli/runners/:id/install", handleAdminCliInstall())
	admin.GET("/cli/runners/:id/logs", handleAdminCliLogs())
	admin.POST("/cli/terminal-ticket", handleAdminTerminalTicket())
	admin.GET("/proxy/status", handleProxyStatus())
	admin.POST("/proxy/probe", handleProxyProbe())

	mountConsole(r, inertia, ormDB)

	return r, inertia
}

// ── Inertia 管理台 SPA ────────────────────────────────

func mountConsole(r *gin.Engine, inertia *pfinertia.Engine, ormDB *gorm.DB) {
	inertia.MountStatic(r)

	renderConsole := func(c *gin.Context) {
		claims, err := resolveIdentity(c)
		authenticated := err == nil && claims != nil
		isAdmin := authenticated && claims.IsSuperAdmin()

		tab := strings.TrimSpace(c.DefaultQuery("tab", "providers"))
		switch tab {
		case "providers", "aliases", "keys", "cli", "proxy", "usage":
		default:
			tab = "providers"
		}
		days, _ := strconv.Atoi(c.DefaultQuery("days", "7"))
		if days <= 0 || days > 90 {
			days = 7
		}

		authProp := gin.H{
			"authenticated": authenticated,
			"isAdmin":       isAdmin,
		}
		if authenticated {
			authProp["userId"] = claims.UserId
			authProp["username"] = claims.Username
			authProp["role"] = claims.Role
		}

		inertia.Render(c, "Console/Index", pfinertia.Props{
			"auth": authProp,
			"tab":  tab,
			"days": days,
			"providers": pfinertia.LazyOnVisit(func(c *gin.Context) (any, error) {
				if !isAdmin {
					return []providerDTO{}, nil
				}
				return fetchProviders(c.Request.Context(), ormDB)
			}),
			"aliases": pfinertia.LazyOnVisit(func(c *gin.Context) (any, error) {
				if !isAdmin {
					return []aliasDTO{}, nil
				}
				return fetchAliases(c.Request.Context(), ormDB)
			}),
			"keys": pfinertia.LazyOnVisit(func(c *gin.Context) (any, error) {
				if !isAdmin {
					return []keyDTO{}, nil
				}
				return fetchKeys(c.Request.Context(), ormDB)
			}),
			"usage": pfinertia.LazyOnVisit(func(c *gin.Context) (any, error) {
				if !isAdmin {
					return gin.H{"byKey": []usageKeyAgg{}, "byModel": []usageModelAgg{}, "recent": []usageRecentRow{}}, nil
				}
				return fetchUsageSummary(c.Request.Context(), ormDB, days)
			}),
			"cliOverview": pfinertia.LazyOnVisit(func(c *gin.Context) (any, error) {
				if !isAdmin {
					return cliOverviewDTO{}, nil
				}
				return fetchCliOverview(c.Request.Context(), ormDB), nil
			}),
			"proxyOverview": pfinertia.LazyOnVisit(func(c *gin.Context) (any, error) {
				if !isAdmin {
					return proxyOverviewDTO{}, nil
				}
				return fetchProxyOverview(c.Request.Context()), nil
			}),
		})
	}

	r.GET(consolePrefix, renderConsole)
	r.GET(consolePrefix+"/", renderConsole)
}
