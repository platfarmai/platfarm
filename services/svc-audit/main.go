// svc-audit — 多租户合规审计中心（只追加 append-only，严禁提供删除/修改接口）。
package main

import (
	"context"
	"crypto/subtle"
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
	"github.com/platfarmai/sdk/go/pfinertia"
	"github.com/platfarmai/sdk/go/pform"
	"gorm.io/gorm"
)

const (
	mount         = "/api/audit"
	consolePrefix = mount + "/console"
	pfUIHead      = `<link rel="stylesheet" href="/platform/ui/v1/pf-ui.css"><link rel="stylesheet" href="/platform/ui/v1/tw.css"><script type="module" src="/platform/ui/v1/pf-ui.js"></script>`
)

//go:embed all:web/dist
var distFS embed.FS

var draining atomic.Bool

func main() {
	mustLoadPub()
	ormDB := openDBWithRetry(pform.MustEnvDSN("AUDIT_DATABASE_URL"))
	if err := runMigrations(ormDB); err != nil {
		log.Fatalf("migrate: %v", err)
	}

	gin.SetMode(gin.ReleaseMode)
	r, _ := newRouter(ormDB)

	srv := &http.Server{Addr: ":8080", Handler: r}
	go func() {
		log.Println("svc-audit listening on :8080")
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatal(err)
		}
	}()
	ch := make(chan os.Signal, 1)
	signal.Notify(ch, syscall.SIGINT, syscall.SIGTERM)
	<-ch
	draining.Store(true)
	sctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	_ = srv.Shutdown(sctx)
}

type auditEventDTO struct {
	ID        int64  `json:"id"`
	TenantID  int    `json:"tenantId"`
	Service   string `json:"service"`
	Actor     string `json:"actor"`
	Action    string `json:"action"`
	Target    string `json:"target"`
	Detail    string `json:"detail"`
	IP        string `json:"ip"`
	RequestID string `json:"requestId"`
	CreatedAt string `json:"createdAt"`
}

func newRouter(ormDB *gorm.DB) (*gin.Engine, *pfinertia.Engine) {
	repo := pform.NewRepo[AuditEvent](ormDB)

	subFS, err := fs.Sub(distFS, "web/dist")
	if err != nil {
		panic(err)
	}
	inertia := pfinertia.New(pfinertia.Config{
		RootTitle: "PlatFarm 合规审计",
		BasePath:  consolePrefix,
		DistFS:    subFS,
		EntryName: "src/main.js",
		HeadHTML:  pfUIHead,
	})

	r := gin.New()
	r.Use(gin.Recovery(), inertia.Middleware())

	r.GET("/healthz", func(c *gin.Context) { c.JSON(200, gin.H{"ok": true}) })
	r.GET("/readyz", func(c *gin.Context) {
		if draining.Load() {
			c.JSON(503, gin.H{"error": "draining"})
			return
		}
		c.JSON(200, gin.H{"ok": true})
	})

	// 内网 core-net 专用采集口（供 console 与底座组件免用户态投递；Kong 不暴露 /internal）
	r.POST("/internal/audit/events", handleInternalIngest(repo))

	r.GET(mount+"/me", func(c *gin.Context) {
		claims, err := identity(c)
		if err != nil {
			c.JSON(401, gin.H{"error": err.Error()})
			return
		}
		c.JSON(200, gin.H{
			"service":  "svc-audit",
			"userId":   claims.UserId,
			"username": claims.Username,
			"role":     claims.Role,
			"tenantId": claims.TenantId,
		})
	})

	mountConsole(r, inertia, repo)

	api := r.Group(mount, func(c *gin.Context) {
		claims, err := identity(c)
		if err != nil {
			c.AbortWithStatusJSON(401, gin.H{"error": err.Error()})
			return
		}
		c.Set("claims", claims)
	})
	api.POST("/events", handleCreateEvent(repo))
	api.GET("/events", handleListEvents(repo))

	return r, inertia
}

type eventInput struct {
	TenantID  int    `json:"tenantId"`
	Service   string `json:"service"`
	Actor     string `json:"actor"`
	Action    string `json:"action"`
	Target    string `json:"target"`
	Detail    string `json:"detail"`
	IP        string `json:"ip"`
	RequestID string `json:"requestId"`
}

func handleInternalIngest(repo *pform.Repo[AuditEvent]) gin.HandlerFunc {
	return func(c *gin.Context) {
		expected := strings.TrimSpace(os.Getenv("AUDIT_INTERNAL_TOKEN"))
		got := strings.TrimSpace(c.GetHeader("X-PF-Internal-Token"))
		if expected == "" || subtle.ConstantTimeCompare([]byte(got), []byte(expected)) != 1 {
			c.JSON(403, gin.H{"error": "invalid internal token"})
			return
		}
		var in eventInput
		if err := c.ShouldBindJSON(&in); err != nil || strings.TrimSpace(in.Action) == "" {
			c.JSON(400, gin.H{"error": "action required"})
			return
		}
		ev := &AuditEvent{
			TenantID:  in.TenantID,
			Service:   strings.TrimSpace(in.Service),
			Actor:     strings.TrimSpace(in.Actor),
			Action:    strings.TrimSpace(in.Action),
			Target:    strings.TrimSpace(in.Target),
			Detail:    strings.TrimSpace(in.Detail),
			IP:        firstNonEmpty(strings.TrimSpace(in.IP), clientIP(c)),
			RequestID: firstNonEmpty(strings.TrimSpace(in.RequestID), c.GetHeader("X-Request-Id")),
		}
		if ev.Service == "" {
			ev.Service = "platform"
		}
		if err := repo.Create(c.Request.Context(), ev); err != nil {
			c.JSON(500, gin.H{"error": "insert failed"})
			return
		}
		c.JSON(201, gin.H{"ok": true, "id": ev.ID})
	}
}

func handleCreateEvent(repo *pform.Repo[AuditEvent]) gin.HandlerFunc {
	return func(c *gin.Context) {
		claims := claimsOf(c)
		isScopedService := claims.TokenType == "service" && claims.HasScope("svc-audit:write")
		isOBOWriter := claims.CallerSvc != "" && claims.HasScope("svc-audit:write")
		if !isScopedService && !isOBOWriter && claims.Role != "admin" {
			c.JSON(403, gin.H{"error": "audit write permission required"})
			return
		}

		var in eventInput
		if err := c.ShouldBindJSON(&in); err != nil || strings.TrimSpace(in.Action) == "" {
			c.JSON(400, gin.H{"error": "action required"})
			return
		}
		svcName := strings.TrimSpace(in.Service)
		actor := strings.TrimSpace(in.Actor)
		tid := claims.TenantId
		switch {
		case claims.TokenType == "service":
			svcName = claims.Svc // 防止插件伪造其他服务的审计日志来源
			if actor == "" {
				actor = claims.Svc
			}
			if tid == 0 && in.TenantID > 0 {
				tid = in.TenantID
			}
		case isOBOWriter && claims.Role != "admin":
			svcName = claims.CallerSvc
			if actor == "" {
				actor = claims.Username
			}
		default:
			if actor == "" {
				actor = claims.Username
			}
			if svcName == "" {
				svcName = "portal"
			}
			if claims.IsSuperAdmin() && in.TenantID > 0 {
				tid = in.TenantID
			}
		}

		ev := &AuditEvent{
			TenantID:  tid,
			Service:   svcName,
			Actor:     actor,
			Action:    strings.TrimSpace(in.Action),
			Target:    strings.TrimSpace(in.Target),
			Detail:    strings.TrimSpace(in.Detail),
			IP:        firstNonEmpty(strings.TrimSpace(in.IP), clientIP(c)),
			RequestID: firstNonEmpty(strings.TrimSpace(in.RequestID), c.GetHeader("X-Request-Id")),
		}
		if err := repo.Create(c.Request.Context(), ev); err != nil {
			c.JSON(500, gin.H{"error": "insert failed"})
			return
		}
		c.JSON(201, gin.H{"ok": true, "id": ev.ID})
	}
}

func queryAuditEvents(ctx context.Context, repo *pform.Repo[AuditEvent], claims *Claims, svc, action, actor, keyword string, limit int, beforeID int64) ([]auditEventDTO, error) {
	if limit <= 0 || limit > 500 {
		limit = 200
	}
	rows, err := repo.All(ctx, func(q *gorm.DB) *gorm.DB {
		if !claims.IsSuperAdmin() && !(claims.TokenType == "service" && claims.TenantId == 0) {
			q = q.Where("tenant_id = ?", claims.TenantId)
		}
		switch {
		case claims.TokenType == "service":
			q = q.Where("service = ?", claims.Svc)
		case claims.Role != "admin":
			q = q.Where("actor = ?", claims.Username)
		default:
			if svc != "" {
				q = q.Where("service = ?", svc)
			}
			if actor != "" {
				q = q.Where("actor = ?", actor)
			}
		}
		if action != "" {
			q = q.Where("action = ?", action)
		}
		if keyword != "" {
			like := "%" + keyword + "%"
			q = q.Where("(target LIKE ? OR detail LIKE ? OR action LIKE ?)", like, like, like)
		}
		if beforeID > 0 {
			q = q.Where("id < ?", beforeID)
		}
		return q.Order("id DESC").Limit(limit)
	})
	if err != nil {
		return nil, err
	}
	out := make([]auditEventDTO, 0, len(rows))
	for _, r := range rows {
		ts := ""
		if !r.CreatedAt.IsZero() {
			ts = r.CreatedAt.UTC().Format(time.RFC3339)
		}
		out = append(out, auditEventDTO{
			ID:        r.ID,
			TenantID:  r.TenantID,
			Service:   r.Service,
			Actor:     r.Actor,
			Action:    r.Action,
			Target:    r.Target,
			Detail:    r.Detail,
			IP:        r.IP,
			RequestID: r.RequestID,
			CreatedAt: ts,
		})
	}
	return out, nil
}

func handleListEvents(repo *pform.Repo[AuditEvent]) gin.HandlerFunc {
	return func(c *gin.Context) {
		claims := claimsOf(c)
		if claims.TokenType == "service" && !claims.HasScope("svc-audit:read") && !claims.HasScope("svc-audit:write") {
			c.JSON(403, gin.H{"error": "missing scope svc-audit:read"})
			return
		}
		limit, _ := strconv.Atoi(c.DefaultQuery("limit", "100"))
		beforeID, _ := strconv.ParseInt(c.DefaultQuery("beforeId", "0"), 10, 64)
		items, err := queryAuditEvents(
			c.Request.Context(),
			repo,
			claims,
			strings.TrimSpace(c.Query("service")),
			strings.TrimSpace(c.Query("action")),
			strings.TrimSpace(c.Query("actor")),
			strings.TrimSpace(c.Query("q")),
			limit,
			beforeID,
		)
		if err != nil {
			c.JSON(500, gin.H{"error": "query failed"})
			return
		}
		c.JSON(200, gin.H{"items": items})
	}
}

func mountConsole(r *gin.Engine, inertia *pfinertia.Engine, repo *pform.Repo[AuditEvent]) {
	inertia.MountStatic(r)

	renderConsole := func(c *gin.Context) {
		claims := consoleClaims(c)
		fSvc := strings.TrimSpace(c.Query("service"))
		fAction := strings.TrimSpace(c.Query("action"))
		fActor := strings.TrimSpace(c.Query("actor"))
		fQ := strings.TrimSpace(c.Query("q"))

		authProp := gin.H{
			"authenticated": claims != nil,
			"isAdmin":       claims != nil && claims.Role == "admin",
		}
		if claims != nil {
			authProp["userId"] = claims.UserId
			authProp["username"] = claims.Username
			authProp["role"] = claims.Role
			authProp["tenantId"] = claims.TenantId
		}

		inertia.Render(c, "Console/Index", pfinertia.Props{
			"auth": authProp,
			"filters": gin.H{
				"service": fSvc,
				"action":  fAction,
				"actor":   fActor,
				"q":       fQ,
			},
			"events": pfinertia.LazyOnVisit(func(c *gin.Context) (any, error) {
				if claims == nil {
					return []auditEventDTO{}, nil
				}
				return queryAuditEvents(c.Request.Context(), repo, claims, fSvc, fAction, fActor, fQ, 200, 0)
			}),
		})
	}

	r.GET(consolePrefix, renderConsole)
	r.GET(consolePrefix+"/", renderConsole)
}

func clientIP(c *gin.Context) string {
	if xff := strings.TrimSpace(c.GetHeader("X-Forwarded-For")); xff != "" {
		return strings.TrimSpace(strings.Split(xff, ",")[0])
	}
	if xrip := strings.TrimSpace(c.GetHeader("X-Real-IP")); xrip != "" {
		return xrip
	}
	return c.ClientIP()
}

func claimsOf(c *gin.Context) *Claims { return c.MustGet("claims").(*Claims) }

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

func openDBWithRetry(dsn string) *gorm.DB {
	for i := 0; i < 30; i++ {
		ormDB, err := pform.Open(dsn)
		if err == nil {
			if sqlDB, dbErr := ormDB.DB(); dbErr == nil && sqlDB.Ping() == nil {
				return ormDB
			}
		}
		log.Printf("waiting for database (%d/30)", i+1)
		time.Sleep(2 * time.Second)
	}
	log.Fatal("database unreachable")
	return nil
}

func mustEnv(name string) string {
	v := os.Getenv(name)
	if v == "" {
		log.Fatalf("%s is required", name)
	}
	return v
}
