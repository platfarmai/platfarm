// svc-data — Platfarm 业务服务（接入约定见 docs/architecture-v2.md §2.2 + 附录 H.5）。
package main

import (
	"context"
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
	"github.com/platfarmai/sdk/go/pform"
)

const mount = "/api/data"

// Claims 契约唯一实现见 sdk/go/pfauth（docs/architecture-v2.md §2.1）。
type Claims = pfauth.Claims

var draining atomic.Bool

// tableName 给业务表名加上可选前缀（specs/007），委托 sdk/go/pform。
func tableName(name string) string { return pform.TableName(name) }

func mustLoadPub() {
	pfauth.Load()
}

func decode(token string) (*Claims, error) {
	return pfauth.Verify(token)
}

// identity 六步约定 + OBO：唯一实现委托 sdk/go/pfauth（兼容同源 pf_access Cookie）。
func identity(c *gin.Context) (*Claims, error) {
	authHeader := c.GetHeader("Authorization")
	if authHeader == "" {
		if ck, err := c.Cookie("pf_access"); err == nil && strings.TrimSpace(ck) != "" {
			authHeader = "Bearer " + strings.TrimSpace(ck)
		}
	}
	return pfauth.Identity(authHeader, c.GetHeader("X-PF-User-Token"))
}

func buildRouter() *gin.Engine {
	r := gin.New()
	r.Use(gin.Recovery())

	// 下游承接：通用 webhook（per-dataset HMAC，见 ingest.go）
	r.POST(mount+"/ingest/:dataset", handleIngest)
	// 上游分发：通用筛选查询（app token + data.records.read，见 query.go）
	r.GET(mount+"/records", handleRecords)
	r.GET(mount+"/stats", handleStats)
	// 管理面：数据集/规则运行时编辑（superadmin，见 admin.go）+ 内嵌控制台
	registerAdminRoutes(r)
	r.GET(mount+"/console", handleConsole)
	r.GET(mount+"/console/", handleConsole)
	r.GET("/data/console", handleConsole)

	r.GET(mount+"/public/ping", func(c *gin.Context) {
		c.JSON(http.StatusOK, gin.H{"pong": true, "service": "svc-data", "auth": "not required"})
	})

	r.GET(mount+"/me", func(c *gin.Context) {
		claims, err := identity(c)
		if err != nil {
			c.JSON(http.StatusUnauthorized, gin.H{"error": err.Error()})
			return
		}
		c.JSON(http.StatusOK, gin.H{
			"service": "svc-data", "userId": claims.UserId, "username": claims.Username,
			"role": claims.Role, "tenantId": claims.TenantId, "svc": claims.Svc,
		})
	})

	r.GET("/healthz", func(c *gin.Context) { c.JSON(http.StatusOK, gin.H{"ok": true}) })
	r.GET("/readyz", func(c *gin.Context) {
		if draining.Load() {
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "draining"})
			return
		}
		c.JSON(http.StatusOK, gin.H{"ok": true})
	})
	return r
}

func main() {
	mustLoadPub()
	mustInitDB()
	defer closeDB()
	mustInitSecret()

	gin.SetMode(gin.ReleaseMode)
	r := buildRouter()

	srv := &http.Server{Addr: ":8080", Handler: r}
	go func() {
		log.Println("svc-data listening on :8080")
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
		if p, err := strconv.Atoi(v); err == nil && p > 0 {
			n = p
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(n)*time.Second)
	defer cancel()
	_ = srv.Shutdown(ctx)
}
