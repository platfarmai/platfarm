package main

import (
	"embed"
	"fmt"
	"io/fs"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/platfarmai/sdk/go/pfinertia"
	"gorm.io/gorm"
)

//go:embed all:web/dist
var jobsWebDistFS embed.FS

const jobsConsoleBase = "/api/jobs/console"

var jobsInertia *pfinertia.Engine

func initJobsInertia() *pfinertia.Engine {
	sub, err := fs.Sub(jobsWebDistFS, "web/dist")
	if err != nil {
		sub = jobsWebDistFS
	}
	eng := pfinertia.New(pfinertia.Config{
		RootTitle:  "PlatFarm 任务调度",
		BasePath:   jobsConsoleBase,
		DistFS:     sub,
		EntryName:  "src/main.js",
		CookieName: "pf_jobs_inertia_flash",
		HeadHTML: `<link rel="stylesheet" href="/platform/ui/v1/pf-ui.css">` +
			`<link rel="stylesheet" href="/platform/ui/v1/tw.css">` +
			`<script src="/platform/ui/v1/pf-ui.js" defer></script>`,
	})
	eng.Share("system", map[string]any{
		"service": "svc-jobs",
		"title":   "任务调度",
	})
	eng.ShareFunc(func(c *gin.Context) map[string]any {
		username := "admin"
		role := "admin"
		tenantID := 0
		if claims, ok := optionalConsoleClaims(c); ok && claims != nil {
			if claims.Username != "" {
				username = claims.Username
			} else if claims.Svc != "" {
				username = claims.Svc
			}
			if claims.Role != "" {
				role = claims.Role
			}
			tenantID = claims.TenantId
		}
		return map[string]any{
			"auth": map[string]any{
				"username": username,
				"role":     role,
				"tenantId": tenantID,
			},
		}
	})
	return eng
}

func optionalConsoleClaims(c *gin.Context) (*Claims, bool) {
	authz := strings.TrimSpace(c.GetHeader("Authorization"))
	if authz == "" {
		if ck, err := c.Cookie("pf_access"); err == nil && strings.TrimSpace(ck) != "" {
			authz = "Bearer " + strings.TrimSpace(ck)
		}
	}
	userTok := strings.TrimSpace(c.GetHeader("X-PF-User-Token"))
	if authz == "" && userTok == "" {
		return nil, false
	}
	claims, err := identityWithHeaders(authz, userTok)
	if err != nil {
		return nil, false
	}
	return claims, true
}

func identityWithHeaders(authz, userTok string) (*Claims, error) {
	return pfauthIdentity(authz, userTok)
}

func guardConsoleAccess(c *gin.Context) (tenantID int, ok bool) {
	authz := strings.TrimSpace(c.GetHeader("Authorization"))
	if authz == "" {
		if ck, err := c.Cookie("pf_access"); err == nil && strings.TrimSpace(ck) != "" {
			authz = "Bearer " + strings.TrimSpace(ck)
		}
	}
	userTok := strings.TrimSpace(c.GetHeader("X-PF-User-Token"))
	if authz == "" && userTok == "" {
		return 0, true
	}
	claims, err := identityWithHeaders(authz, userTok)
	if err != nil {
		c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": err.Error()})
		return 0, false
	}
	if claims.Role != "admin" && claims.TokenType != "service" {
		c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "admin required"})
		return 0, false
	}
	return claims.TenantId, true
}

func mountJobsConsole(r *gin.Engine) {
	jobsInertia = initJobsInertia()
	grp := r.Group(jobsConsoleBase, jobsInertia.Middleware())
	jobsInertia.MountStatic(grp)
	grp.GET("", handleConsoleIndex)
	grp.GET("/", handleConsoleIndex)
	grp.POST("/retry", handleConsoleRetry)
	grp.POST("/cancel", handleConsoleCancel)
}

func handleConsoleIndex(c *gin.Context) {
	tenantID, ok := guardConsoleAccess(c)
	if !ok {
		return
	}
	if jobsInertia == nil {
		jobsInertia = initJobsInertia()
	}

	statusFilter := strings.TrimSpace(c.Query("status"))
	ctx := c.Request.Context()

	jobs, err := jobRepo.All(ctx, func(q *gorm.DB) *gorm.DB {
		if tenantID != 0 {
			q = q.Where("tenant_id = ?", tenantID)
		}
		if statusFilter != "" {
			q = q.Where("status = ?", statusFilter)
		}
		return q.Order("id DESC").Limit(100)
	})
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "query jobs failed"})
		return
	}

	jobItems := make([]jobListRowDTO, 0, len(jobs))
	for _, j := range jobs {
		jobItems = append(jobItems, j.toListRowDTO())
	}

	scheds, _ := schedRepo.All(ctx, func(q *gorm.DB) *gorm.DB {
		if tenantID != 0 {
			q = q.Where("tenant_id = ?", tenantID)
		}
		return q.Order("id DESC").Limit(50)
	})
	schedItems := make([]scheduleRowDTO, 0, len(scheds))
	for _, s := range scheds {
		schedItems = append(schedItems, s.toRowDTO())
	}

	countByStatus := func(st string) int64 {
		cnt, _ := jobRepo.Count(ctx, func(q *gorm.DB) *gorm.DB {
			if tenantID != 0 {
				q = q.Where("tenant_id = ?", tenantID)
			}
			if st != "" {
				q = q.Where("status = ?", st)
			}
			return q
		})
		return cnt
	}

	jobsInertia.Render(c, "Console/Index", pfinertia.Props{
		"jobs":      jobItems,
		"schedules": schedItems,
		"filters": map[string]any{
			"status": statusFilter,
		},
		"stats": map[string]any{
			"total":     countByStatus(""),
			"pending":   countByStatus("pending"),
			"done":      countByStatus("done"),
			"dead":      countByStatus("dead"),
			"canceled":  countByStatus("canceled"),
			"schedules": len(schedItems),
		},
	})
}

func handleConsoleRetry(c *gin.Context) {
	tenantID, ok := guardConsoleAccess(c)
	if !ok {
		return
	}
	var in struct {
		ID     int64  `json:"id"`
		Status string `json:"status"`
	}
	if err := c.ShouldBindJSON(&in); err != nil || in.ID <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "valid job id required"})
		return
	}

	q := ormDB.WithContext(c.Request.Context()).Model(&Job{}).Where("id = ?", in.ID)
	if tenantID != 0 {
		q = q.Where("tenant_id = ?", tenantID)
	}
	res := q.Updates(map[string]any{
		"status":     "pending",
		"attempts":   0,
		"last_error": "",
		"run_at":     time.Now(),
	})
	if res.Error != nil || res.RowsAffected == 0 {
		c.JSON(http.StatusNotFound, gin.H{"error": "job not found"})
		return
	}

	jobsInertia.SetFlash(c, "success", fmt.Sprintf("任务 #%d 已重新入队待执行", in.ID))
	target := jobsConsoleBase
	if in.Status != "" {
		target += "?status=" + in.Status
	}
	jobsInertia.Redirect(c, target)
}

func handleConsoleCancel(c *gin.Context) {
	tenantID, ok := guardConsoleAccess(c)
	if !ok {
		return
	}
	var in struct {
		ID     int64  `json:"id"`
		Status string `json:"status"`
	}
	if err := c.ShouldBindJSON(&in); err != nil || in.ID <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "valid job id required"})
		return
	}

	q := ormDB.WithContext(c.Request.Context()).Model(&Job{}).Where("id = ? AND status = ?", in.ID, "pending")
	if tenantID != 0 {
		q = q.Where("tenant_id = ?", tenantID)
	}
	res := q.Updates(map[string]any{
		"status": "canceled",
	})
	if res.Error != nil || res.RowsAffected == 0 {
		c.JSON(http.StatusNotFound, gin.H{"error": "pending job not found"})
		return
	}

	jobsInertia.SetFlash(c, "success", fmt.Sprintf("任务 #%d 已取消", in.ID))
	target := jobsConsoleBase
	if in.Status != "" {
		target += "?status=" + in.Status
	}
	jobsInertia.Redirect(c, target)
}
