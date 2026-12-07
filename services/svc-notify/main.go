// svc-notify — Platfarm 通知能力服务（specs/017）。
// 发送方：service token（白名单）或 admin 用户；站内信任意登录用户可读自己的。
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
	"github.com/platfarmai/sdk/go/pform"
	"gorm.io/gorm"
)

const mount = "/api/notify"

var (
	ormDB     *gorm.DB
	notifRepo *pform.Repo[Notification]
	draining  atomic.Bool
)

// Notification 对应 notifications 通知统一表（pform GORM 模型）。
type Notification struct {
	ID            int64      `gorm:"column:id;primaryKey;autoIncrement" json:"id"`
	Channel       string     `gorm:"column:channel;not null" json:"channel"`
	Recipient     string     `gorm:"column:recipient;not null" json:"recipient"`
	Subject       string     `gorm:"column:subject;not null;default:''" json:"subject"`
	Body          string     `gorm:"column:body;not null;default:''" json:"body"`
	Status        string     `gorm:"column:status;not null;default:'pending'" json:"status"`
	Attempts      int        `gorm:"column:attempts;not null;default:0" json:"attempts"`
	LastError     string     `gorm:"column:last_error;not null;default:''" json:"lastError"`
	NextAttemptAt time.Time  `gorm:"column:next_attempt_at;not null" json:"-"`
	CreatedBy     string     `gorm:"column:created_by;not null;default:''" json:"createdBy"`
	TenantID      int        `gorm:"column:tenant_id;not null;default:0" json:"-"`
	CreatedAt     time.Time  `gorm:"column:created_at;autoCreateTime" json:"-"`
	SentAt        *time.Time `gorm:"column:sent_at" json:"-"`
}

func (Notification) TableName() string {
	return pform.TableName("notifications")
}

type inboxRowDTO struct {
	ID        int64  `json:"id"`
	Subject   string `json:"subject"`
	Body      string `json:"body"`
	Status    string `json:"status"`
	CreatedAt string `json:"createdAt"`
}

type outboxRowDTO struct {
	ID        int64  `json:"id"`
	Channel   string `json:"channel"`
	Recipient string `json:"recipient"`
	Subject   string `json:"subject"`
	Status    string `json:"status"`
	Attempts  int    `json:"attempts"`
	LastError string `json:"lastError"`
	CreatedBy string `json:"createdBy"`
	CreatedAt string `json:"createdAt"`
}

func formatTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

func (n Notification) toInboxDTO() inboxRowDTO {
	return inboxRowDTO{
		ID:        n.ID,
		Subject:   n.Subject,
		Body:      n.Body,
		Status:    n.Status,
		CreatedAt: formatTime(n.CreatedAt),
	}
}

func (n Notification) toOutboxDTO() outboxRowDTO {
	return outboxRowDTO{
		ID:        n.ID,
		Channel:   n.Channel,
		Recipient: n.Recipient,
		Subject:   n.Subject,
		Status:    n.Status,
		Attempts:  n.Attempts,
		LastError: n.LastError,
		CreatedBy: n.CreatedBy,
		CreatedAt: formatTime(n.CreatedAt),
	}
}

func initStore(db *gorm.DB) {
	ormDB = db
	notifRepo = pform.NewRepo[Notification](db)
}

func buildRouter() *gin.Engine {
	gin.SetMode(gin.ReleaseMode)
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

	mountNotifyConsole(r)

	r.GET(mount+"/me", func(c *gin.Context) {
		claims, err := identity(c)
		if err != nil {
			c.JSON(401, gin.H{"error": err.Error()})
			return
		}
		c.JSON(200, gin.H{"service": "svc-notify", "userId": claims.UserId,
			"username": claims.Username, "role": claims.Role, "tenantId": claims.TenantId})
	})

	api := r.Group(mount, func(c *gin.Context) {
		claims, err := identity(c)
		if err != nil {
			c.AbortWithStatusJSON(401, gin.H{"error": err.Error()})
			return
		}
		c.Set("claims", claims)
	})
	api.POST("/send", handleSend)
	api.GET("/mine", handleMine)
	api.GET("/outbox", handleOutbox)
	// Dispatch POST /api/notify/:id/:action so /api/notify/console/retry and /api/notify/:id/read coexist cleanly in Gin
	r.POST(mount+"/:id/:action", func(c *gin.Context) {
		if c.Param("id") == "console" && c.Param("action") == "retry" {
			handleConsoleRetry(c)
			return
		}
		if c.Param("action") == "read" {
			claims, err := identity(c)
			if err != nil {
				c.AbortWithStatusJSON(401, gin.H{"error": err.Error()})
				return
			}
			c.Set("claims", claims)
			handleMarkRead(c)
			return
		}
		c.JSON(http.StatusNotFound, gin.H{"error": "not found"})
	})
	return r
}

func main() {
	mustLoadPub()
	ctx := context.Background()

	db := openDBWithRetry(ctx, pform.MustEnvDSN("NOTIFY_DATABASE_URL"))
	initStore(db)
	if err := runMigrations(ctx, ormDB); err != nil {
		log.Fatalf("migrate: %v", err)
	}

	wctx, wcancel := context.WithCancel(ctx)
	go deliveryWorker(wctx)

	r := buildRouter()
	srv := &http.Server{Addr: ":8080", Handler: r}
	go func() {
		log.Println("svc-notify listening on :8080")
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatal(err)
		}
	}()
	ch := make(chan os.Signal, 1)
	signal.Notify(ch, syscall.SIGINT, syscall.SIGTERM)
	<-ch
	draining.Store(true)
	wcancel()
	sctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	_ = srv.Shutdown(sctx)
}

func claimsOf(c *gin.Context) *Claims { return c.MustGet("claims").(*Claims) }

// senderIdentity 发送权限：携带 svc-notify:send scope 的 service/OBO 调用方或 admin 用户。
func senderIdentity(claims *Claims) (string, bool) {
	if claims == nil {
		return "", false
	}
	if claims.TokenType == "service" {
		if !claims.HasScope("svc-notify:send") {
			return "", false
		}
		return "svc:" + claims.Svc, true
	}
	if claims.CallerSvc != "" && claims.HasScope("svc-notify:send") {
		if claims.Username != "" {
			return "user:" + claims.Username, true
		}
		return "svc:" + claims.CallerSvc, true
	}
	if claims.Role == "admin" {
		return "user:" + claims.Username, true
	}
	return "", false
}

func handleSend(c *gin.Context) {
	claims := claimsOf(c)
	sender, ok := senderIdentity(claims)
	if !ok {
		c.JSON(403, gin.H{"error": "svc-notify:send scope or admin required"})
		return
	}
	var in struct {
		Channel   string `json:"channel"`
		To        string `json:"to"`
		Recipient string `json:"recipient"`
		Subject   string `json:"subject"`
		Body      string `json:"body"`
		TenantID  *int   `json:"tenantId"`
	}
	if c.ShouldBindJSON(&in) != nil {
		c.JSON(400, gin.H{"error": "invalid json"})
		return
	}
	to := strings.TrimSpace(in.To)
	if to == "" {
		to = strings.TrimSpace(in.Recipient)
	}
	in.Channel = strings.TrimSpace(in.Channel)
	if to == "" || in.Channel == "" {
		c.JSON(400, gin.H{"error": "channel and to (or recipient) required"})
		return
	}
	if strings.ContainsAny(to, "\r\n\x00") {
		c.JSON(400, gin.H{"error": "recipient must not contain control characters"})
		return
	}
	cleanSubject := strings.NewReplacer("\r", " ", "\n", " ", "\x00", "").Replace(in.Subject)

	targetTenant := claims.TenantId
	if in.TenantID != nil {
		if *in.TenantID < 0 {
			c.JSON(400, gin.H{"error": "invalid tenantId"})
			return
		}
		if *in.TenantID != claims.TenantId {
			if claims.IsSuperAdmin() || (claims.TokenType == "service" && claims.TenantId == 0) {
				targetTenant = *in.TenantID
			} else {
				c.JSON(403, gin.H{"error": "cannot override tenantId"})
				return
			}
		}
	}

	status := "pending"
	switch in.Channel {
	case "email":
	case "webhook":
		if err := validateWebhook(to); err != nil {
			c.JSON(400, gin.H{"error": err.Error()})
			return
		}
	case "inbox":
		status = "unread"
		if _, err := strconv.Atoi(to); err != nil {
			c.JSON(400, gin.H{"error": "inbox recipient must be a userId"})
			return
		}
	default:
		c.JSON(400, gin.H{"error": "channel must be email|webhook|inbox"})
		return
	}
	n := &Notification{
		Channel:       in.Channel,
		Recipient:     to,
		Subject:       cleanSubject,
		Body:          in.Body,
		Status:        status,
		Attempts:      0,
		NextAttemptAt: time.Now(),
		CreatedBy:     sender,
		TenantID:      targetTenant,
	}
	if err := notifRepo.Create(c.Request.Context(), n); err != nil {
		c.JSON(500, gin.H{"error": "insert failed"})
		return
	}
	c.JSON(200, gin.H{"id": n.ID, "status": status})
}

func handleMine(c *gin.Context) {
	claims := claimsOf(c)
	rows, err := notifRepo.All(c.Request.Context(), func(q *gorm.DB) *gorm.DB {
		q = q.Where("channel = ? AND recipient = ?", "inbox", strconv.Itoa(claims.UserId))
		if claims.TenantId != 0 {
			q = q.Where("(tenant_id = ? OR tenant_id = 0)", claims.TenantId)
		}
		return q.Order("id DESC").Limit(100)
	})
	if err != nil {
		c.JSON(500, gin.H{"error": "query failed"})
		return
	}
	items := make([]inboxRowDTO, 0, len(rows))
	for _, m := range rows {
		items = append(items, m.toInboxDTO())
	}
	c.JSON(200, gin.H{"items": items})
}

func handleMarkRead(c *gin.Context) {
	claims := claimsOf(c)
	id, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil {
		c.JSON(400, gin.H{"error": "bad id"})
		return
	}
	q := ormDB.WithContext(c.Request.Context()).Model(&Notification{}).
		Where("id = ? AND channel = ? AND recipient = ?", id, "inbox", strconv.Itoa(claims.UserId))
	if claims.TenantId != 0 {
		q = q.Where("(tenant_id = ? OR tenant_id = 0)", claims.TenantId)
	}
	res := q.Updates(map[string]any{"status": "read"})
	if res.Error != nil || res.RowsAffected == 0 {
		c.JSON(404, gin.H{"error": "message not found"})
		return
	}
	c.JSON(200, gin.H{"ok": true})
}

// handleOutbox admin 运维视图：最近投递记录与状态。
func handleOutbox(c *gin.Context) {
	claims := claimsOf(c)
	if claims.Role != "admin" && !(claims.TokenType == "service" && claims.HasScope("svc-notify:send")) {
		c.JSON(403, gin.H{"error": "admin required"})
		return
	}
	rows, err := notifRepo.All(c.Request.Context(), func(q *gorm.DB) *gorm.DB {
		q = q.Where("channel IN ?", []string{"email", "webhook"})
		if !claims.IsSuperAdmin() && !(claims.TokenType == "service" && claims.TenantId == 0) {
			q = q.Where("tenant_id = ?", claims.TenantId)
		}
		return q.Order("id DESC").Limit(100)
	})
	if err != nil {
		c.JSON(500, gin.H{"error": "query failed"})
		return
	}
	items := make([]outboxRowDTO, 0, len(rows))
	for _, m := range rows {
		items = append(items, m.toOutboxDTO())
	}
	c.JSON(200, gin.H{"items": items})
}

// ── infra helpers ────────────────────────────────────────────

func openDBWithRetry(ctx context.Context, dsn string) *gorm.DB {
	var lastErr error
	for i := 0; i < 30; i++ {
		db, err := pform.Open(dsn)
		if err == nil {
			if sqlDB, sErr := db.DB(); sErr == nil && sqlDB.PingContext(ctx) == nil {
				return db
			} else if sErr != nil {
				err = sErr
			}
		}
		lastErr = err
		log.Printf("waiting for database (%d/30): %v", i+1, err)
		time.Sleep(2 * time.Second)
	}
	log.Fatalf("database unreachable: %v", lastErr)
	return nil
}

func mustEnv(name string) string {
	v := os.Getenv(name)
	if v == "" {
		log.Fatalf("%s is required", name)
	}
	return v
}
