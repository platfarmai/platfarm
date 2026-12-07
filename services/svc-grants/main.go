// svc-grants — Platfarm 集中式业务角色分配能力服务（ADR #18）。
// 角色"分配"集中于本服务；角色"语义"仍留在各服务代码（L3）。
// 管理员管理分配；用户查看自己的分配；服务用自身 service token 查询自己的成员。
package main

import (
	"context"
	"embed"
	"io/fs"
	"log"
	"net/http"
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
	"github.com/platfarmai/sdk/go/pform"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const (
	mount         = "/api/grants"
	consolePrefix = mount + "/console"
	pfUIHead      = `<link rel="stylesheet" href="/platform/ui/v1/pf-ui.css"><link rel="stylesheet" href="/platform/ui/v1/tw.css"><script type="module" src="/platform/ui/v1/pf-ui.js"></script>`
)

//go:embed all:web/dist
var distFS embed.FS

var (
	draining  atomic.Bool
	serviceRe = regexp.MustCompile(`^[a-z0-9-]+$`)
	roleRe    = regexp.MustCompile(`^[a-z0-9_.-]+$`)
)

func main() {
	mustLoadPub()
	ormDB := openDBWithRetry(pform.MustEnvDSN("GRANTS_DATABASE_URL"))
	if err := runMigrations(ormDB); err != nil {
		log.Fatalf("migrate: %v", err)
	}

	gin.SetMode(gin.ReleaseMode)
	r, _ := newRouter(ormDB)

	srv := &http.Server{Addr: ":8080", Handler: r}
	go func() {
		log.Println("svc-grants listening on :8080")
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

func newRouter(ormDB *gorm.DB) (*gin.Engine, *pfinertia.Engine) {
	grantRepo := pform.NewRepo[Grant](ormDB)

	subFS, err := fs.Sub(distFS, "web/dist")
	if err != nil {
		panic(err)
	}
	inertia := pfinertia.New(pfinertia.Config{
		RootTitle: "PlatFarm 权限分配",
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

	r.GET(mount+"/me", func(c *gin.Context) {
		claims, err := identity(c)
		if err != nil {
			c.JSON(401, gin.H{"error": err.Error()})
			return
		}
		c.JSON(200, gin.H{
			"service":  "svc-grants",
			"userId":   claims.UserId,
			"username": claims.Username,
			"role":     claims.Role,
			"tenantId": claims.TenantId,
		})
	})

	mountConsole(r, inertia, grantRepo)

	api := r.Group(mount, func(c *gin.Context) {
		claims, err := identity(c)
		if err != nil {
			c.AbortWithStatusJSON(401, gin.H{"error": err.Error()})
			return
		}
		c.Set("claims", claims)
	})
	api.GET("/mine", handleMine(grantRepo))
	api.GET("/users", handleUsers(grantRepo))
	api.PUT("/:service/:role/:userId", handleGrant(grantRepo, inertia))
	api.DELETE("/:service/:role/:userId", handleRevoke(ormDB, inertia))

	return r, inertia
}

func mountConsole(r *gin.Engine, inertia *pfinertia.Engine, grantRepo *pform.Repo[Grant]) {
	inertia.MountStatic(r)

	renderConsole := func(c *gin.Context) {
		claims := consoleClaims(c)
		filterSvc := strings.TrimSpace(c.Query("service"))
		filterRole := strings.TrimSpace(c.Query("role"))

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
				"service": filterSvc,
				"role":    filterRole,
			},
			"grants": pfinertia.LazyOnVisit(func(c *gin.Context) (any, error) {
				type consoleGrant struct {
					ID        int64  `json:"id"`
					ServiceID string `json:"serviceId"`
					Role      string `json:"role"`
					UserID    int    `json:"userId"`
					GrantedBy string `json:"grantedBy"`
					TenantID  int    `json:"tenantId"`
					CreatedAt string `json:"createdAt"`
				}
				if claims == nil {
					return []consoleGrant{}, nil
				}
				rows, err := grantRepo.All(c.Request.Context(), func(q *gorm.DB) *gorm.DB {
					if claims.Role == "admin" {
						if claims.TenantId != 0 {
							q = q.Where("tenant_id = ?", claims.TenantId)
						}
						if filterSvc != "" {
							q = q.Where("service_id = ?", filterSvc)
						}
						if filterRole != "" {
							q = q.Where("role = ?", filterRole)
						}
					} else {
						q = q.Where("user_id = ?", claims.UserId)
						if claims.TenantId != 0 {
							q = q.Where("(tenant_id = ? OR tenant_id = 0)", claims.TenantId)
						}
					}
					return q.Order("id DESC").Limit(500)
				})
				if err != nil {
					return nil, err
				}
				out := make([]consoleGrant, 0, len(rows))
				for _, g := range rows {
					out = append(out, consoleGrant{
						ID:        g.ID,
						ServiceID: g.ServiceID,
						Role:      g.Role,
						UserID:    g.UserID,
						GrantedBy: g.GrantedBy,
						TenantID:  g.TenantID,
						CreatedAt: formatGrantTime(g.CreatedAt),
					})
				}
				return out, nil
			}),
		})
	}

	r.GET(consolePrefix, renderConsole)
	r.GET(consolePrefix+"/", renderConsole)

	r.POST(consolePrefix+"/grant", func(c *gin.Context) {
		claims, err := identity(c)
		if err != nil {
			c.AbortWithStatusJSON(401, gin.H{"error": err.Error()})
			return
		}
		if claims.Role != "admin" {
			c.AbortWithStatusJSON(403, gin.H{"error": "admin required"})
			return
		}
		var in struct {
			Service  string `json:"service"`
			Role     string `json:"role"`
			UserID   int    `json:"userId"`
			TenantID *int   `json:"tenantId"`
		}
		if err := c.ShouldBindJSON(&in); err != nil {
			if pfinertia.IsInertia(c) {
				inertia.SetFlash(c, "error", "请求参数格式错误")
				inertia.Redirect(c, consoleBackURL(c))
				return
			}
			c.JSON(400, gin.H{"error": "invalid request body"})
			return
		}
		in.Service = strings.TrimSpace(in.Service)
		in.Role = strings.TrimSpace(in.Role)
		errs := map[string]string{}
		if !serviceRe.MatchString(in.Service) {
			errs["service"] = "服务 ID 仅允许小写字母、数字和连字符"
		}
		if !roleRe.MatchString(in.Role) {
			errs["role"] = "角色名仅允许小写字母、数字、下划线、点或连字符"
		}
		if in.UserID <= 0 {
			errs["userId"] = "用户 ID 须为正整数"
		}
		if len(errs) > 0 {
			if pfinertia.IsInertia(c) {
				inertia.SetValidationErrors(c, errs)
				inertia.Redirect(c, consoleBackURL(c))
				return
			}
			c.JSON(400, gin.H{"error": "validation failed", "errors": errs})
			return
		}
		targetTenant := claims.TenantId
		if in.TenantID != nil && *in.TenantID >= 0 && claims.IsSuperAdmin() {
			targetTenant = *in.TenantID
		}
		if err := upsertGrant(c.Request.Context(), grantRepo, in.Service, in.Role, in.UserID, claims.Username, targetTenant); err != nil {
			if pfinertia.IsInertia(c) {
				inertia.SetFlash(c, "error", "授予角色失败")
				inertia.Redirect(c, consoleBackURL(c))
				return
			}
			c.JSON(500, gin.H{"error": "insert failed"})
			return
		}
		if pfinertia.IsInertia(c) {
			inertia.SetFlash(c, "success", "角色已授予")
			inertia.Redirect(c, consoleBackURL(c))
			return
		}
		c.JSON(200, gin.H{"ok": true})
	})
}

func consoleBackURL(c *gin.Context) string {
	ref := strings.TrimSpace(c.GetHeader("Referer"))
	if idx := strings.Index(ref, consolePrefix); idx >= 0 {
		return ref[idx:]
	}
	return consolePrefix
}

func claimsOf(c *gin.Context) *Claims { return c.MustGet("claims").(*Claims) }

func formatGrantTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

func upsertGrant(ctx context.Context, grantRepo *pform.Repo[Grant], service, role string, userID int, grantedBy string, tenantID int) error {
	return grantRepo.Query(ctx).
		Clauses(clause.OnConflict{
			Columns:   []clause.Column{{Name: "tenant_id"}, {Name: "service_id"}, {Name: "role"}, {Name: "user_id"}},
			DoNothing: true,
		}).
		Create(&Grant{
			ServiceID: service,
			Role:      role,
			UserID:    userID,
			GrantedBy: grantedBy,
			TenantID:  tenantID,
		}).Error
}

// handleMine 任意登录用户查看自己的角色分配。
func handleMine(grantRepo *pform.Repo[Grant]) gin.HandlerFunc {
	return func(c *gin.Context) {
		claims := claimsOf(c)
		rows, err := grantRepo.All(c.Request.Context(), func(q *gorm.DB) *gorm.DB {
			q = q.Where("user_id = ?", claims.UserId)
			if claims.TenantId != 0 {
				q = q.Where("(tenant_id = ? OR tenant_id = 0)", claims.TenantId)
			}
			return q.Order("id DESC").Limit(500)
		})
		if err != nil {
			c.JSON(500, gin.H{"error": "query failed"})
			return
		}
		type grant struct {
			ServiceId string `json:"serviceId"`
			Role      string `json:"role"`
			CreatedAt string `json:"createdAt"`
		}
		items := make([]grant, 0, len(rows))
		for _, r := range rows {
			items = append(items, grant{
				ServiceId: r.ServiceID,
				Role:      r.Role,
				CreatedAt: formatGrantTime(r.CreatedAt),
			})
		}
		c.JSON(200, gin.H{"items": items})
	}
}

// handleUsers 查询某服务某角色的成员：admin 用户可查任意服务；
// service token 只能查询自身（claims.Svc == service）。支持可选 ?tenantId= 过滤并在返回项携带 tenantId。
func handleUsers(grantRepo *pform.Repo[Grant]) gin.HandlerFunc {
	return func(c *gin.Context) {
		claims := claimsOf(c)
		service := strings.TrimSpace(c.Query("service"))
		if service == "" {
			c.JSON(400, gin.H{"error": "service query param required"})
			return
		}
		role := strings.TrimSpace(c.Query("role"))
		allowed := claims.Role == "admin" ||
			(claims.TokenType == "service" && claims.Svc == service)
		if !allowed {
			c.JSON(403, gin.H{"error": "admin user or matching service token required"})
			return
		}
		var filterTenant *int
		rawTID := strings.TrimSpace(c.Query("tenantId"))
		canCrossTenant := claims.IsSuperAdmin() || (claims.TokenType == "service" && claims.TenantId == 0)
		if !canCrossTenant {
			tid := claims.TenantId
			filterTenant = &tid
			if rawTID != "" {
				parsed, perr := strconv.Atoi(rawTID)
				if perr != nil || parsed < 0 {
					c.JSON(400, gin.H{"error": "invalid tenantId"})
					return
				}
				if parsed != claims.TenantId {
					c.JSON(403, gin.H{"error": "cannot query another tenant"})
					return
				}
			}
		} else if rawTID != "" {
			parsed, perr := strconv.Atoi(rawTID)
			if perr != nil || parsed < 0 {
				c.JSON(400, gin.H{"error": "invalid tenantId"})
				return
			}
			filterTenant = &parsed
		}
		rows, err := grantRepo.All(c.Request.Context(), func(q *gorm.DB) *gorm.DB {
			q = q.Where("service_id = ?", service)
			if filterTenant != nil {
				q = q.Where("tenant_id = ?", *filterTenant)
			}
			if role != "" {
				q = q.Where("role = ?", role)
			}
			return q.Order("id DESC").Limit(500)
		})
		if err != nil {
			c.JSON(500, gin.H{"error": "query failed"})
			return
		}
		type member struct {
			UserId    int    `json:"userId"`
			Role      string `json:"role"`
			TenantId  int    `json:"tenantId"`
			GrantedBy string `json:"grantedBy"`
			CreatedAt string `json:"createdAt"`
		}
		items := make([]member, 0, len(rows))
		for _, r := range rows {
			items = append(items, member{
				UserId:    r.UserID,
				Role:      r.Role,
				TenantId:  r.TenantID,
				GrantedBy: r.GrantedBy,
				CreatedAt: formatGrantTime(r.CreatedAt),
			})
		}
		c.JSON(200, gin.H{"items": items})
	}
}

// handleGrant admin 分配角色（幂等 upsert）。
func handleGrant(grantRepo *pform.Repo[Grant], inertia *pfinertia.Engine) gin.HandlerFunc {
	return func(c *gin.Context) {
		claims := claimsOf(c)
		if claims.Role != "admin" {
			c.JSON(403, gin.H{"error": "admin required"})
			return
		}
		service, role, userId, ok := parseTarget(c)
		if !ok {
			return
		}
		targetTenant := claims.TenantId
		if rawTID := strings.TrimSpace(c.Query("tenantId")); rawTID != "" {
			parsed, perr := strconv.Atoi(rawTID)
			if perr != nil || parsed < 0 {
				c.JSON(400, gin.H{"error": "invalid tenantId"})
				return
			}
			if parsed != claims.TenantId {
				if !claims.IsSuperAdmin() {
					c.JSON(403, gin.H{"error": "cannot grant for another tenant"})
					return
				}
				targetTenant = parsed
			}
		}
		if err := upsertGrant(c.Request.Context(), grantRepo, service, role, userId, claims.Username, targetTenant); err != nil {
			if pfinertia.IsInertia(c) {
				inertia.SetFlash(c, "error", "授予角色失败")
				inertia.Redirect(c, consoleBackURL(c))
				return
			}
			c.JSON(500, gin.H{"error": "insert failed"})
			return
		}
		if pfinertia.IsInertia(c) {
			inertia.SetFlash(c, "success", "角色已授予")
			inertia.Redirect(c, consoleBackURL(c))
			return
		}
		c.JSON(200, gin.H{"ok": true})
	}
}

// handleRevoke admin 撤销角色；不存在则 404。
func handleRevoke(ormDB *gorm.DB, inertia *pfinertia.Engine) gin.HandlerFunc {
	return func(c *gin.Context) {
		claims := claimsOf(c)
		if claims.Role != "admin" {
			c.JSON(403, gin.H{"error": "admin required"})
			return
		}
		service, role, userId, ok := parseTarget(c)
		if !ok {
			return
		}
		q := ormDB.WithContext(c.Request.Context()).
			Where("service_id = ? AND role = ? AND user_id = ?", service, role, userId)
		if !claims.IsSuperAdmin() {
			q = q.Where("tenant_id = ?", claims.TenantId)
		} else if rawTID := strings.TrimSpace(c.Query("tenantId")); rawTID != "" {
			parsed, perr := strconv.Atoi(rawTID)
			if perr != nil || parsed < 0 {
				c.JSON(400, gin.H{"error": "invalid tenantId"})
				return
			}
			q = q.Where("tenant_id = ?", parsed)
		}
		res := q.Delete(&Grant{})
		if res.Error != nil {
			if pfinertia.IsInertia(c) {
				inertia.SetFlash(c, "error", "撤销角色失败")
				inertia.Redirect(c, consoleBackURL(c))
				return
			}
			c.JSON(500, gin.H{"error": "delete failed"})
			return
		}
		if res.RowsAffected == 0 {
			if pfinertia.IsInertia(c) {
				inertia.SetFlash(c, "error", "未找到该角色记录")
				inertia.Redirect(c, consoleBackURL(c))
				return
			}
			c.JSON(404, gin.H{"error": "grant not found"})
			return
		}
		if pfinertia.IsInertia(c) {
			inertia.SetFlash(c, "success", "已撤销角色")
			inertia.Redirect(c, consoleBackURL(c))
			return
		}
		c.JSON(200, gin.H{"ok": true})
	}
}

// parseTarget 校验路径参数：service ^[a-z0-9-]+$、role ^[a-z0-9_.-]+$、userId 整数。
func parseTarget(c *gin.Context) (service, role string, userId int, ok bool) {
	service = c.Param("service")
	role = c.Param("role")
	if !serviceRe.MatchString(service) {
		c.JSON(400, gin.H{"error": "invalid service"})
		return "", "", 0, false
	}
	if !roleRe.MatchString(role) {
		c.JSON(400, gin.H{"error": "invalid role"})
		return "", "", 0, false
	}
	uid, err := strconv.Atoi(c.Param("userId"))
	if err != nil {
		c.JSON(400, gin.H{"error": "userId must be an integer"})
		return "", "", 0, false
	}
	return service, role, uid, true
}

// ── infra helpers ────────────────────────────────────────────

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
