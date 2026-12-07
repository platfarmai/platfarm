// svc-jobs — Platfarm 异步任务队列 + cron 调度能力服务。
// 提交方：service token（白名单）或 admin 用户；调度定义仅 admin 可管理。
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
	"github.com/robfig/cron/v3"
	"gorm.io/gorm"
)

const mount = "/api/jobs"

var (
	ormDB     *gorm.DB
	jobRepo   *pform.Repo[Job]
	schedRepo *pform.Repo[Schedule]
	draining  atomic.Bool
)

// Job 对应 jobs 异步任务队列表（pform GORM 模型）。
type Job struct {
	ID          int64      `gorm:"column:id;primaryKey;autoIncrement" json:"id"`
	Type        string     `gorm:"column:type;not null" json:"type"`
	Payload     string     `gorm:"column:payload;not null;default:''" json:"payload"`
	Webhook     string     `gorm:"column:webhook;not null" json:"webhook"`
	Status      string     `gorm:"column:status;not null;default:'pending'" json:"status"`
	Attempts    int        `gorm:"column:attempts;not null;default:0" json:"attempts"`
	MaxAttempts int        `gorm:"column:max_attempts;not null;default:5" json:"maxAttempts"`
	RunAt       time.Time  `gorm:"column:run_at;not null" json:"-"`
	LastError   string     `gorm:"column:last_error;not null;default:''" json:"lastError"`
	CreatedBy   string     `gorm:"column:created_by;not null;default:''" json:"createdBy"`
	TenantID    int        `gorm:"column:tenant_id;not null;default:0" json:"-"`
	CreatedAt   time.Time  `gorm:"column:created_at;autoCreateTime" json:"-"`
	DoneAt      *time.Time `gorm:"column:done_at" json:"-"`
}

func (Job) TableName() string {
	return pform.TableName("jobs")
}

// Schedule 对应 schedules 定时调度计划表（pform GORM 模型）。
type Schedule struct {
	ID        int64      `gorm:"column:id;primaryKey;autoIncrement" json:"id"`
	Name      string     `gorm:"column:name;not null;uniqueIndex" json:"name"`
	Cron      string     `gorm:"column:cron;not null" json:"cron"`
	Type      string     `gorm:"column:type;not null" json:"type"`
	Payload   string     `gorm:"column:payload;not null;default:''" json:"payload"`
	Webhook   string     `gorm:"column:webhook;not null" json:"webhook"`
	Enabled   bool       `gorm:"column:enabled;not null;default:true" json:"enabled"`
	LastRunAt *time.Time `gorm:"column:last_run_at" json:"-"`
	TenantID  int        `gorm:"column:tenant_id;not null;default:0" json:"-"`
	CreatedAt time.Time  `gorm:"column:created_at;autoCreateTime" json:"-"`
}

func (Schedule) TableName() string {
	return pform.TableName("schedules")
}

type jobDetailDTO struct {
	ID          int64  `json:"id"`
	Type        string `json:"type"`
	Payload     string `json:"payload"`
	Webhook     string `json:"webhook"`
	Status      string `json:"status"`
	Attempts    int    `json:"attempts"`
	MaxAttempts int    `json:"maxAttempts"`
	RunAt       string `json:"runAt"`
	LastError   string `json:"lastError"`
	CreatedBy   string `json:"createdBy"`
	CreatedAt   string `json:"createdAt"`
}

type jobListRowDTO struct {
	ID          int64  `json:"id"`
	Type        string `json:"type"`
	Webhook     string `json:"webhook"`
	Status      string `json:"status"`
	Attempts    int    `json:"attempts"`
	MaxAttempts int    `json:"maxAttempts"`
	LastError   string `json:"lastError"`
	CreatedBy   string `json:"createdBy"`
	CreatedAt   string `json:"createdAt"`
}

type scheduleRowDTO struct {
	ID        int64  `json:"id"`
	Name      string `json:"name"`
	Cron      string `json:"cron"`
	Type      string `json:"type"`
	Payload   string `json:"payload"`
	Webhook   string `json:"webhook"`
	Enabled   bool   `json:"enabled"`
	LastRunAt string `json:"lastRunAt"`
	CreatedAt string `json:"createdAt"`
}

func formatTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

func (j Job) toDetailDTO() jobDetailDTO {
	return jobDetailDTO{
		ID:          j.ID,
		Type:        j.Type,
		Payload:     j.Payload,
		Webhook:     j.Webhook,
		Status:      j.Status,
		Attempts:    j.Attempts,
		MaxAttempts: j.MaxAttempts,
		RunAt:       formatTime(j.RunAt),
		LastError:   j.LastError,
		CreatedBy:   j.CreatedBy,
		CreatedAt:   formatTime(j.CreatedAt),
	}
}

func (j Job) toListRowDTO() jobListRowDTO {
	return jobListRowDTO{
		ID:          j.ID,
		Type:        j.Type,
		Webhook:     j.Webhook,
		Status:      j.Status,
		Attempts:    j.Attempts,
		MaxAttempts: j.MaxAttempts,
		LastError:   j.LastError,
		CreatedBy:   j.CreatedBy,
		CreatedAt:   formatTime(j.CreatedAt),
	}
}

func (s Schedule) toRowDTO() scheduleRowDTO {
	lastRun := ""
	if s.LastRunAt != nil && !s.LastRunAt.IsZero() {
		lastRun = formatTime(*s.LastRunAt)
	}
	return scheduleRowDTO{
		ID:        s.ID,
		Name:      s.Name,
		Cron:      s.Cron,
		Type:      s.Type,
		Payload:   s.Payload,
		Webhook:   s.Webhook,
		Enabled:   s.Enabled,
		LastRunAt: lastRun,
		CreatedAt: formatTime(s.CreatedAt),
	}
}

func initStore(db *gorm.DB) {
	ormDB = db
	jobRepo = pform.NewRepo[Job](db)
	schedRepo = pform.NewRepo[Schedule](db)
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

	mountJobsConsole(r)

	r.GET(mount+"/me", func(c *gin.Context) {
		claims, err := identity(c)
		if err != nil {
			c.JSON(401, gin.H{"error": err.Error()})
			return
		}
		c.JSON(200, gin.H{"service": "svc-jobs", "userId": claims.UserId,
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
	api.POST("", handleEnqueue)
	api.POST("/enqueue", handleEnqueue)
	api.GET("/list", handleList)
	api.POST("/schedules", handleCreateSchedule)
	api.GET("/schedules", handleListSchedules)
	api.PATCH("/schedules/:id", handleUpdateSchedule)
	api.DELETE("/schedules/:id", handleDeleteSchedule)
	api.GET("/item/:id", handleGetJob)
	// Preserve GET /api/jobs/:id for numeric IDs without colliding with /api/jobs/console/*
	r.GET(mount+"/:id", func(c *gin.Context) {
		if c.Param("id") == "console" {
			handleConsoleIndex(c)
			return
		}
		claims, err := identity(c)
		if err != nil {
			c.AbortWithStatusJSON(401, gin.H{"error": err.Error()})
			return
		}
		c.Set("claims", claims)
		handleGetJob(c)
	})
	return r
}

func main() {
	mustLoadPub()
	ctx := context.Background()

	db := openDBWithRetry(ctx, pform.MustEnvDSN("JOBS_DATABASE_URL"))
	initStore(db)
	if err := runMigrations(ctx, ormDB); err != nil {
		log.Fatalf("migrate: %v", err)
	}

	wctx, wcancel := context.WithCancel(ctx)
	go deliveryWorker(wctx)
	go schedulerWorker(wctx)

	r := buildRouter()
	srv := &http.Server{Addr: ":8080", Handler: r}
	go func() {
		log.Println("svc-jobs listening on :8080")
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

// senderIdentity 提交权限：携带 svc-jobs:enqueue scope 的 service/OBO 调用方或 admin 用户。
func senderIdentity(claims *Claims) (string, bool) {
	if claims == nil {
		return "", false
	}
	if claims.TokenType == "service" {
		if !claims.HasScope("svc-jobs:enqueue") {
			return "", false
		}
		return "svc:" + claims.Svc, true
	}
	if claims.CallerSvc != "" && claims.HasScope("svc-jobs:enqueue") {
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

func handleEnqueue(c *gin.Context) {
	claims := claimsOf(c)
	sender, ok := senderIdentity(claims)
	if !ok {
		c.JSON(403, gin.H{"error": "svc-jobs:enqueue scope or admin required"})
		return
	}
	var in struct {
		Type         string `json:"type"`
		Payload      string `json:"payload"`
		Webhook      string `json:"webhook"`
		RunAt        string `json:"runAt"`
		DelaySeconds int    `json:"delaySeconds"`
		MaxAttempts  int    `json:"maxAttempts"`
		TenantID     *int   `json:"tenantId"`
	}
	if c.ShouldBindJSON(&in) != nil || strings.TrimSpace(in.Type) == "" || strings.TrimSpace(in.Webhook) == "" {
		c.JSON(400, gin.H{"error": "type and webhook required"})
		return
	}
	in.Type = strings.TrimSpace(in.Type)
	in.Webhook = strings.TrimSpace(in.Webhook)
	if err := validateWebhook(in.Webhook); err != nil {
		c.JSON(400, gin.H{"error": err.Error()})
		return
	}
	if platformWebhook(in.Webhook) && !claims.IsSuperAdmin() && claims.TokenType != "service" {
		c.JSON(403, gin.H{"error": "internal service webhooks require superadmin or service token"})
		return
	}
	runAt := time.Now()
	if strings.TrimSpace(in.RunAt) != "" {
		t, perr := time.Parse(time.RFC3339, strings.TrimSpace(in.RunAt))
		if perr != nil {
			c.JSON(400, gin.H{"error": "runAt must be RFC3339"})
			return
		}
		runAt = t
	} else if in.DelaySeconds > 0 {
		runAt = time.Now().Add(time.Duration(in.DelaySeconds) * time.Second)
	} else if in.DelaySeconds < 0 {
		c.JSON(400, gin.H{"error": "delaySeconds must be non-negative"})
		return
	}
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
	maxAttempts := in.MaxAttempts
	if maxAttempts <= 0 {
		maxAttempts = 5
	}
	job := &Job{
		Type:        in.Type,
		Payload:     in.Payload,
		Webhook:     in.Webhook,
		Status:      "pending",
		Attempts:    0,
		MaxAttempts: maxAttempts,
		RunAt:       runAt,
		CreatedBy:   sender,
		TenantID:    targetTenant,
	}
	if err := jobRepo.Create(c.Request.Context(), job); err != nil {
		c.JSON(500, gin.H{"error": "insert failed"})
		return
	}
	c.JSON(200, gin.H{"id": job.ID, "status": "pending"})
}

func handleGetJob(c *gin.Context) {
	claims := claimsOf(c)
	if claims.TokenType == "service" && !claims.HasScope("svc-jobs:enqueue") {
		c.JSON(403, gin.H{"error": "svc-jobs:enqueue scope required"})
		return
	}
	id, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil {
		c.JSON(400, gin.H{"error": "bad id"})
		return
	}
	j, err := jobRepo.Find(c.Request.Context(), id)
	if pform.IsNotFound(err) || j == nil {
		c.JSON(404, gin.H{"error": "job not found"})
		return
	}
	if err != nil {
		c.JSON(500, gin.H{"error": "query failed"})
		return
	}
	if !claims.IsSuperAdmin() && !(claims.TokenType == "service" && claims.TenantId == 0) && j.TenantID != claims.TenantId {
		c.JSON(404, gin.H{"error": "job not found"})
		return
	}
	if !canView(claims, j.CreatedBy) {
		c.JSON(403, gin.H{"error": "forbidden"})
		return
	}
	c.JSON(200, j.toDetailDTO())
}

// canView 同租户内的 admin / 授权 service token 可看；普通用户仅创建者本人（带 user: 前缀防碰撞）。
func canView(claims *Claims, createdBy string) bool {
	if claims.Role == "admin" || claims.TokenType == "service" {
		return true
	}
	return claims.Username != "" && createdBy == "user:"+claims.Username
}

func handleList(c *gin.Context) {
	claims := claimsOf(c)
	if claims.Role != "admin" && !(claims.TokenType == "service" && claims.HasScope("svc-jobs:enqueue")) {
		c.JSON(403, gin.H{"error": "admin or svc-jobs:enqueue scope required"})
		return
	}
	status := c.Query("status")
	jobs, err := jobRepo.All(c.Request.Context(), func(q *gorm.DB) *gorm.DB {
		if !claims.IsSuperAdmin() && !(claims.TokenType == "service" && claims.TenantId == 0) {
			q = q.Where("tenant_id = ?", claims.TenantId)
		}
		if status != "" {
			q = q.Where("status = ?", status)
		}
		return q.Order("id DESC").Limit(100)
	})
	if err != nil {
		c.JSON(500, gin.H{"error": "query failed"})
		return
	}
	items := make([]jobListRowDTO, 0, len(jobs))
	for _, j := range jobs {
		items = append(items, j.toListRowDTO())
	}
	c.JSON(200, gin.H{"items": items})
}

func handleCreateSchedule(c *gin.Context) {
	claims := claimsOf(c)
	if claims.Role != "admin" {
		c.JSON(403, gin.H{"error": "admin required"})
		return
	}
	var in struct {
		Name    string `json:"name"`
		Cron    string `json:"cron"`
		Type    string `json:"type"`
		Payload string `json:"payload"`
		Webhook string `json:"webhook"`
	}
	if c.ShouldBindJSON(&in) != nil || strings.TrimSpace(in.Name) == "" || strings.TrimSpace(in.Cron) == "" || strings.TrimSpace(in.Type) == "" || strings.TrimSpace(in.Webhook) == "" {
		c.JSON(400, gin.H{"error": "name, cron, type and webhook required"})
		return
	}
	in.Webhook = strings.TrimSpace(in.Webhook)
	if err := validateWebhook(in.Webhook); err != nil {
		c.JSON(400, gin.H{"error": err.Error()})
		return
	}
	if platformWebhook(in.Webhook) && !claims.IsSuperAdmin() {
		c.JSON(403, gin.H{"error": "internal service webhooks require platform superadmin"})
		return
	}
	if _, perr := cron.ParseStandard(in.Cron); perr != nil {
		c.JSON(400, gin.H{"error": "invalid cron expression"})
		return
	}
	s := &Schedule{
		Name:     strings.TrimSpace(in.Name),
		Cron:     strings.TrimSpace(in.Cron),
		Type:     strings.TrimSpace(in.Type),
		Payload:  in.Payload,
		Webhook:  in.Webhook,
		Enabled:  true,
		TenantID: claims.TenantId,
	}
	if err := schedRepo.Create(c.Request.Context(), s); err != nil {
		c.JSON(500, gin.H{"error": "insert failed (name must be unique)"})
		return
	}
	c.JSON(200, gin.H{"id": s.ID, "enabled": true})
}

func handleListSchedules(c *gin.Context) {
	claims := claimsOf(c)
	if claims.Role != "admin" {
		c.JSON(403, gin.H{"error": "admin required"})
		return
	}
	scheds, err := schedRepo.All(c.Request.Context(), func(q *gorm.DB) *gorm.DB {
		if !claims.IsSuperAdmin() {
			q = q.Where("tenant_id = ?", claims.TenantId)
		}
		return q.Order("id DESC").Limit(100)
	})
	if err != nil {
		c.JSON(500, gin.H{"error": "query failed"})
		return
	}
	items := make([]scheduleRowDTO, 0, len(scheds))
	for _, s := range scheds {
		items = append(items, s.toRowDTO())
	}
	c.JSON(200, gin.H{"items": items})
}

func handleUpdateSchedule(c *gin.Context) {
	claims := claimsOf(c)
	if claims.Role != "admin" {
		c.JSON(403, gin.H{"error": "admin required"})
		return
	}
	id, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil {
		c.JSON(400, gin.H{"error": "bad id"})
		return
	}
	var in struct {
		Enabled bool `json:"enabled"`
	}
	if c.ShouldBindJSON(&in) != nil {
		c.JSON(400, gin.H{"error": "enabled required"})
		return
	}
	q := ormDB.WithContext(c.Request.Context()).Model(&Schedule{}).Where("id = ?", id)
	if !claims.IsSuperAdmin() {
		q = q.Where("tenant_id = ?", claims.TenantId)
	}
	res := q.Updates(map[string]any{"enabled": in.Enabled})
	if res.Error != nil || res.RowsAffected == 0 {
		c.JSON(404, gin.H{"error": "schedule not found"})
		return
	}
	c.JSON(200, gin.H{"id": id, "enabled": in.Enabled})
}

func handleDeleteSchedule(c *gin.Context) {
	claims := claimsOf(c)
	if claims.Role != "admin" {
		c.JSON(403, gin.H{"error": "admin required"})
		return
	}
	id, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil {
		c.JSON(400, gin.H{"error": "bad id"})
		return
	}
	q := ormDB.WithContext(c.Request.Context()).Where("id = ?", id)
	if !claims.IsSuperAdmin() {
		q = q.Where("tenant_id = ?", claims.TenantId)
	}
	res := q.Delete(&Schedule{})
	if res.Error != nil || res.RowsAffected == 0 {
		c.JSON(404, gin.H{"error": "schedule not found"})
		return
	}
	c.JSON(200, gin.H{"ok": true})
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

func envOr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}
