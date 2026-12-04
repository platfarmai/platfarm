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
var notifyWebDistFS embed.FS

const notifyConsoleBase = "/api/notify/console"

var notifyInertia *pfinertia.Engine

func initNotifyInertia() *pfinertia.Engine {
	sub, err := fs.Sub(notifyWebDistFS, "web/dist")
	if err != nil {
		sub = notifyWebDistFS
	}
	eng := pfinertia.New(pfinertia.Config{
		RootTitle:  "PlatFarm 消息通知",
		BasePath:   notifyConsoleBase,
		DistFS:     sub,
		EntryName:  "src/main.js",
		CookieName: "pf_notify_inertia_flash",
		HeadHTML: `<link rel="stylesheet" href="/platform/ui/v1/pf-ui.css">` +
			`<link rel="stylesheet" href="/platform/ui/v1/tw.css">` +
			`<script src="/platform/ui/v1/pf-ui.js" defer></script>`,
	})
	eng.Share("system", map[string]any{
		"service": "svc-notify",
		"title":   "消息通知",
	})
	eng.ShareFunc(func(c *gin.Context) map[string]any {
		username := "admin"
		role := "admin"
		tenantID := 0
		if claims, ok := optionalNotifyConsoleClaims(c); ok && claims != nil {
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

func optionalNotifyConsoleClaims(c *gin.Context) (*Claims, bool) {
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
	claims, err := pfauthIdentity(authz, userTok)
	if err != nil {
		return nil, false
	}
	return claims, true
}

func guardNotifyConsoleAccess(c *gin.Context) (tenantID int, ok bool) {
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
	claims, err := pfauthIdentity(authz, userTok)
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

func mountNotifyConsole(r *gin.Engine) {
	notifyInertia = initNotifyInertia()
	grp := r.Group(notifyConsoleBase, notifyInertia.Middleware())
	notifyInertia.MountStatic(grp)
	grp.GET("", handleConsoleIndex)
	grp.GET("/", handleConsoleIndex)
}

func handleConsoleIndex(c *gin.Context) {
	tenantID, ok := guardNotifyConsoleAccess(c)
	if !ok {
		return
	}
	if notifyInertia == nil {
		notifyInertia = initNotifyInertia()
	}

	statusFilter := strings.TrimSpace(c.Query("status"))
	ctx := c.Request.Context()

	rows, err := notifRepo.All(ctx, func(q *gorm.DB) *gorm.DB {
		q = q.Where("channel IN ?", []string{"email", "webhook"})
		if tenantID != 0 {
			q = q.Where("tenant_id = ?", tenantID)
		}
		if statusFilter != "" {
			q = q.Where("status = ?", statusFilter)
		}
		return q.Order("id DESC").Limit(100)
	})
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "query outbox failed"})
		return
	}

	items := make([]outboxRowDTO, 0, len(rows))
	for _, m := range rows {
		items = append(items, m.toOutboxDTO())
	}

	countOutbox := func(st string) int64 {
		cnt, _ := notifRepo.Count(ctx, func(q *gorm.DB) *gorm.DB {
			q = q.Where("channel IN ?", []string{"email", "webhook"})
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

	notifyInertia.Render(c, "Console/Index", pfinertia.Props{
		"outbox": items,
		"filters": map[string]any{
			"status": statusFilter,
		},
		"stats": map[string]any{
			"total":   countOutbox(""),
			"pending": countOutbox("pending"),
			"sent":    countOutbox("sent"),
			"failed":  countOutbox("failed"),
		},
	})
}

func handleConsoleRetry(c *gin.Context) {
	if notifyInertia == nil {
		notifyInertia = initNotifyInertia()
	}
	c.Header("Vary", pfinertia.HeaderInertia)
	tenantID, ok := guardNotifyConsoleAccess(c)
	if !ok {
		return
	}
	var in struct {
		ID     int64  `json:"id"`
		Status string `json:"status"`
	}
	if err := c.ShouldBindJSON(&in); err != nil || in.ID <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "valid notification id required"})
		return
	}

	q := ormDB.WithContext(c.Request.Context()).Model(&Notification{}).
		Where("id = ? AND channel IN ?", in.ID, []string{"email", "webhook"})
	if tenantID != 0 {
		q = q.Where("tenant_id = ?", tenantID)
	}
	res := q.Updates(map[string]any{
		"status":          "pending",
		"attempts":        0,
		"last_error":      "",
		"next_attempt_at": time.Now(),
	})
	if res.Error != nil || res.RowsAffected == 0 {
		c.JSON(http.StatusNotFound, gin.H{"error": "outbox notification not found"})
		return
	}

	notifyInertia.SetFlash(c, "success", fmt.Sprintf("通知 #%d 已加入重发队列", in.ID))
	target := notifyConsoleBase
	if in.Status != "" {
		target += "?status=" + in.Status
	}
	notifyInertia.Redirect(c, target)
}
