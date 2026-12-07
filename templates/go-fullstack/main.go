// __SVC_ID__ — PlatFarm 全栈参考服务（pfauth + pform + pfinertia + Vue 3 + pf-ui）。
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
	mount         = "__MOUNT__"
	consolePrefix = mount + "/console"
)

//go:embed migrations/*.sql
var migrationsFS embed.FS

//go:embed all:web/dist
var distFS embed.FS

var draining atomic.Bool

type Item struct {
	ID        int64     `gorm:"primaryKey;autoIncrement" json:"id"`
	Title     string    `gorm:"column:title;not null" json:"title"`
	CreatedBy string    `gorm:"column:created_by;not null;default:''" json:"createdBy"`
	CreatedAt time.Time `gorm:"column:created_at;autoCreateTime" json:"createdAt"`
}

func (Item) TableName() string {
	return pform.TableName("items")
}

func identity(c *gin.Context) (*pfauth.Claims, error) {
	authz := strings.TrimSpace(c.GetHeader("Authorization"))
	if authz == "" {
		if ck, err := c.Cookie("pf_access"); err == nil && strings.TrimSpace(ck) != "" {
			authz = "Bearer " + strings.TrimSpace(ck)
		}
	}
	return pfauth.Identity(authz, c.GetHeader("X-PF-User-Token"))
}

func requireConsoleAdmin(c *gin.Context) (*pfauth.Claims, bool) {
	claims, authErr := identity(c)
	if authErr != nil || claims == nil {
		c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "authentication required"})
		return nil, false
	}
	if claims.Role != "admin" {
		c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "admin role required"})
		return nil, false
	}
	return claims, true
}

func newRouter(db *gorm.DB) *gin.Engine {
	repo := pform.NewRepo[Item](db)

	subFS, err := fs.Sub(distFS, "web/dist")
	if err != nil {
		panic(err)
	}
	inertia := pfinertia.New(pfinertia.Config{
		RootTitle: "__SVC_ID__ 管理台",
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
				"tenantId": claims.TenantId,
			},
		}
	})

	r := gin.New()
	r.Use(gin.Recovery())

	r.GET("/healthz", func(c *gin.Context) { c.JSON(http.StatusOK, gin.H{"ok": true}) })
	r.GET("/readyz", func(c *gin.Context) {
		if draining.Load() {
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "draining"})
			return
		}
		c.JSON(http.StatusOK, gin.H{"ok": true})
	})

	r.GET(mount+"/public/ping", func(c *gin.Context) {
		c.JSON(http.StatusOK, gin.H{"pong": true, "service": "__SVC_ID__"})
	})

	r.GET(mount+"/me", func(c *gin.Context) {
		claims, authErr := identity(c)
		if authErr != nil {
			c.JSON(http.StatusUnauthorized, gin.H{"error": authErr.Error()})
			return
		}
		c.JSON(http.StatusOK, gin.H{
			"service": "__SVC_ID__", "userId": claims.UserId, "username": claims.Username,
			"role": claims.Role, "tenantId": claims.TenantId, "svc": claims.Svc,
		})
	})

	// Inertia + Vue 3 + pf-ui 管理后台路由（强制鉴权 + 管理员角色校验）
	inertia.MountConsole(r, func(c *gin.Context) {
		if _, ok := requireConsoleAdmin(c); !ok {
			return
		}
		inertia.Render(c, "Console/Index", pfinertia.Props{
			"items": pfinertia.LazyOnVisit(func(ctx *gin.Context) (any, error) {
				return repo.All(ctx.Request.Context(), func(q *gorm.DB) *gorm.DB {
					return q.Order("id DESC").Limit(100)
				})
			}),
		})
	})

	r.POST(consolePrefix+"/items", inertia.Middleware(), func(c *gin.Context) {
		claims, ok := requireConsoleAdmin(c)
		if !ok {
			return
		}
		var in struct {
			Title string `json:"title"`
		}
		if bindErr := c.ShouldBindJSON(&in); bindErr != nil || strings.TrimSpace(in.Title) == "" {
			inertia.SetValidationErrors(c, map[string]string{"title": "名称不能为空"})
			inertia.Redirect(c, consolePrefix)
			return
		}
		if createErr := repo.Create(c.Request.Context(), &Item{
			Title:     strings.TrimSpace(in.Title),
			CreatedBy: claims.Username,
		}); createErr != nil {
			inertia.SetFlash(c, "error", createErr.Error())
			inertia.Redirect(c, consolePrefix)
			return
		}
		inertia.SetFlash(c, "success", "已新增条目")
		inertia.Redirect(c, consolePrefix)
	})

	return r
}

func main() {
	pfauth.Load()

	dsn := pform.EnvDSN("__ENV_PREFIX___DATABASE_URL")
	if dsn == "" {
		log.Fatal("__ENV_PREFIX___DATABASE_URL or DATABASE_URL is required")
	}
	db, err := pform.Open(dsn)
	if err != nil {
		log.Fatalf("open database: %v", err)
	}
	if err := pform.MigrateSQL(db, migrationsFS, "migrations"); err != nil {
		log.Fatalf("migrate database: %v", err)
	}

	gin.SetMode(gin.ReleaseMode)
	srv := &http.Server{Addr: ":8080", Handler: newRouter(db)}
	go func() {
		log.Println("__SVC_ID__ listening on :8080")
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatal(err)
		}
	}()

	ch := make(chan os.Signal, 1)
	signal.Notify(ch, syscall.SIGINT, syscall.SIGTERM)
	<-ch
	draining.Store(true)
	n := 25
	if v := os.Getenv("PF_DRAIN_SECONDS"); v != "" {
		if p, convErr := strconv.Atoi(v); convErr == nil && p > 0 {
			n = p
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(n)*time.Second)
	defer cancel()
	_ = srv.Shutdown(ctx)
}
