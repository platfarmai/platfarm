// svc-jobs — Platfarm 分布式异步任务队列 + 增强 Cron 调度能力服务（v0.2）。
// 支持：多频道租户隔离（并发度/限流/暂停）、优先级与协作式抢占、防重入 dedupeKey、
// 跨频道分布式互斥锁 concurrencyKey、指数/线性/固定退避重试、长任务异步回调心跳、
// 时区/Misfire/Overlap 调度策略、执行历史追踪（job_runs）及多容器节点监控。
package main

import (
	"context"
	"crypto/subtle"
	"errors"
	"io"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/platfarmai/sdk/go/pform"
	"github.com/robfig/cron/v3"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const mount = "/api/jobs"

var (
	ormDB      *gorm.DB
	jobRepo    *pform.Repo[Job]
	schedRepo  *pform.Repo[Schedule]
	chanRepo   *pform.Repo[JobChannel]
	runRepo    *pform.Repo[JobRun]
	workerRepo *pform.Repo[WorkerNode]
	draining   atomic.Bool

	errChannelForbidden = errors.New("channel is not accessible to this tenant")
	errDedupeConflict   = errors.New("an active job with the same dedupeKey already exists")
	errJobNotFound      = errors.New("job not found")
	errScheduleSkipped  = errors.New("schedule already has an active job (overlapPolicy=skip)")
)

func initStore(db *gorm.DB) {
	ormDB = db
	jobRepo = pform.NewRepo[Job](db)
	schedRepo = pform.NewRepo[Schedule](db)
	chanRepo = pform.NewRepo[JobChannel](db)
	runRepo = pform.NewRepo[JobRun](db)
	workerRepo = pform.NewRepo[WorkerNode](db)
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
		c.JSON(200, gin.H{"ok": true, "workerId": currentWorkerID()})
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
	api.GET("/stats", handleStats)
	api.GET("/workers", handleListWorkers)
	api.POST("/dlq/replay", handleReplayDLQ)

	// 多频道治理 API
	api.GET("/channels", handleListChannels)
	api.POST("/channels", handleUpsertChannel)
	api.PATCH("/channels/:name", handlePatchChannel)
	api.DELETE("/channels/:name", handleDeleteChannel)

	// 定时计划 CRUD + 手动触发
	api.POST("/schedules", handleCreateSchedule)
	api.GET("/schedules", handleListSchedules)
	api.PATCH("/schedules/:id", handleUpdateSchedule)
	api.DELETE("/schedules/:id", handleDeleteSchedule)
	api.POST("/schedules/:id/trigger", handleTriggerSchedule)

	// 单任务查询、执行历史、重试/取消与长任务异步回调
	api.GET("/item/:id", handleGetJob)
	api.GET("/:id/runs", handleListJobRuns)
	api.POST("/:id/retry", handleRetryJob)
	api.POST("/:id/cancel", handleCancelJob)
	api.POST("/:id/heartbeat", handleJobHeartbeat)
	api.POST("/:id/complete", handleJobComplete)
	api.POST("/:id/fail", handleJobFail)

	// Preserve GET /api/jobs/:id for numeric IDs without colliding with /api/jobs/console/*
	r.GET(mount+"/:id", func(c *gin.Context) {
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

	// 停机分离：pollCtx 负责立刻停止新抢单与定时派生；execCtx 保留给在途任务优雅完成至超时上限
	pollCtx, pollCancel := context.WithCancel(ctx)
	execCtx, execCancel := context.WithCancel(ctx)
	var producerWG sync.WaitGroup
	startLoop := func(fn func()) {
		producerWG.Add(1)
		go func() {
			defer producerWG.Done()
			fn()
		}()
	}
	startLoop(func() { workerHeartbeatLoop(pollCtx) })
	startLoop(func() { preemptionMonitorLoop(pollCtx) })
	startLoop(func() { deliveryWorker(pollCtx, execCtx) })
	startLoop(func() { schedulerWorker(pollCtx) })

	r := buildRouter()
	srv := &http.Server{Addr: ":8080", Handler: r}
	go func() {
		log.Printf("svc-jobs v0.2 listening on :8080 (worker=%s, concurrency=%d)", currentWorkerID(), workerMaxConcurrency())
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatal(err)
		}
	}()
	ch := make(chan os.Signal, 1)
	signal.Notify(ch, syscall.SIGINT, syscall.SIGTERM)
	<-ch

	// 1. 停止接新流量与新抢单
	draining.Store(true)
	pollCancel()
	producerWG.Wait()

	// 2. 等待在途投递优雅完成（最多 12s），超时后取消 execCtx 并带 5s 硬截止，保证总停机低于 30s
	doneCh := make(chan struct{})
	go func() {
		inFlightWG.Wait()
		close(doneCh)
	}()
	select {
	case <-doneCh:
	case <-time.After(12 * time.Second):
		log.Printf("svc-jobs graceful drain timeout waiting for in-flight jobs; canceling remaining")
		execCancel()
		select {
		case <-doneCh:
		case <-time.After(5 * time.Second):
			log.Printf("svc-jobs forced shutdown after 5s post-cancel grace window")
		}
	}
	execCancel()

	// 3. 优雅关闭 HTTP 服务（总耗时控制在 25s 内，低于容器 30s stop_grace_period）
	sctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	_ = srv.Shutdown(sctx)
}

func claimsOf(c *gin.Context) *Claims { return c.MustGet("claims").(*Claims) }

func isPlatformScope(claims *Claims) bool {
	if claims == nil {
		return false
	}
	return claims.IsSuperAdmin() || (claims.TokenType == "service" && claims.TenantId == 0)
}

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

var (
	errChannelInUse = errors.New("channel still referenced by existing jobs or schedules")
	errChannelPrefix = errors.New("tenant private channel name must start with t<tenantId>-")
)

func lockChannelMetaTx(tx *gorm.DB, chName string) error {
	if ormDB.Dialector.Name() == "postgres" {
		return tx.Exec("SELECT pg_advisory_xact_lock(hashtext(?))", "svc_jobs_chan_meta:"+chName).Error
	}
	return nil
}

// resolveAccessibleChannelTx 在与任务/计划写入相同的事务及频道元数据锁内校验频道归属：
//   - 已注册频道：无论是否 allowGlobal，均严格要求 ch.TenantID == 0 || ch.TenantID == targetTenant，
//     杜绝平台或他租户任务落入某租户私有频道（彻底消除反向抢注）；
//   - 未注册频道：仅平台级调用允许隐式创建，且在锁内原子注册为 tenant_id=0；
//   - 与 upsertChannelAtomic / deleteChannelAtomic 共享同一把 svc_jobs_chan_meta:<name> 锁，消除 TOCTOU 竞态。
func resolveAccessibleChannelTx(ctx context.Context, tx *gorm.DB, chName string, targetTenant int, allowGlobal bool) (JobChannel, error) {
	if err := lockChannelMetaTx(tx.WithContext(ctx), chName); err != nil {
		return JobChannel{}, err
	}
	var ch JobChannel
	err := tx.WithContext(ctx).Where("name = ?", chName).First(&ch).Error
	if err == nil {
		if ch.TenantID != 0 && ch.TenantID != targetTenant {
			return JobChannel{}, errChannelForbidden
		}
		return ch, nil
	}
	if !errors.Is(err, gorm.ErrRecordNotFound) {
		return JobChannel{}, err
	}
	if !allowGlobal && chName != defaultChannelName {
		return JobChannel{}, errChannelForbidden
	}
	now := time.Now()
	implicit := JobChannel{
		Name:               chName,
		Description:        "Auto-registered platform channel",
		MaxConcurrency:     defaultChannelMaxCon,
		DefaultTimeoutSec:  defaultTimeoutSec,
		DefaultMaxAttempts: defaultMaxAttempts,
		BackoffStrategy:    "exponential",
		BaseBackoffSec:     defaultBaseBackoff,
		Paused:             false,
		TenantID:           0,
		CreatedAt:          now,
		UpdatedAt:          now,
	}
	if err := tx.WithContext(ctx).Clauses(clause.OnConflict{DoNothing: true}).Create(&implicit).Error; err != nil {
		return JobChannel{}, err
	}
	if err := tx.WithContext(ctx).Where("name = ?", chName).First(&ch).Error; err == nil {
		if ch.TenantID != 0 && ch.TenantID != targetTenant {
			return JobChannel{}, errChannelForbidden
		}
		return ch, nil
	}
	return implicit, nil
}

// upsertChannelAtomic 在事务内原子校验归属与命名空间并写入频道配置：
//   - 非超管创建私有频道强制使用 t<tenantId>- 前缀，从根源阻断抢注平台通用频道名；
//   - paused 为 nil 时更新已有频道保留其原有 paused 状态，绝不意外恢复维护暂停中的频道。
func upsertChannelAtomic(ctx context.Context, ch JobChannel, paused *bool, callerTenant int, isSuper bool) (JobChannel, error) {
	var saved JobChannel
	err := pform.Transaction(ctx, ormDB, func(tx *gorm.DB) error {
		if err := lockChannelMetaTx(tx, ch.Name); err != nil {
			return err
		}
		var existing JobChannel
		q := tx.Where("name = ?", ch.Name)
		if ormDB.Dialector.Name() == "postgres" {
			q = q.Clauses(clause.Locking{Strength: "UPDATE"})
		}
		fErr := q.First(&existing).Error
		if fErr == nil {
			if !isSuper && existing.TenantID != callerTenant {
				return errChannelForbidden
			}
			ch.TenantID = existing.TenantID
			updates := map[string]any{
				"description":          ch.Description,
				"max_concurrency":      ch.MaxConcurrency,
				"rate_limit_per_min":   ch.RateLimitPerMin,
				"default_timeout_sec":  ch.DefaultTimeoutSec,
				"default_max_attempts": ch.DefaultMaxAttempts,
				"backoff_strategy":     ch.BackoffStrategy,
				"base_backoff_sec":     ch.BaseBackoffSec,
				"updated_at":           ch.UpdatedAt,
			}
			if paused != nil {
				updates["paused"] = *paused
				ch.Paused = *paused
			} else {
				ch.Paused = existing.Paused
			}
			if err := tx.Model(&JobChannel{}).Where("name = ?", ch.Name).Updates(updates).Error; err != nil {
				return err
			}
			saved = ch
			return nil
		}
		if !errors.Is(fErr, gorm.ErrRecordNotFound) {
			return fErr
		}
		if !isSuper {
			prefix := "t" + strconv.Itoa(callerTenant) + "-"
			if !strings.HasPrefix(ch.Name, prefix) {
				return errChannelPrefix
			}
			var foreignJobs int64
			if err := tx.Model(&Job{}).Where("channel = ? AND tenant_id <> ?", ch.Name, callerTenant).Count(&foreignJobs).Error; err != nil {
				return err
			}
			var foreignScheds int64
			if err := tx.Model(&Schedule{}).Where("channel = ? AND tenant_id <> ?", ch.Name, callerTenant).Count(&foreignScheds).Error; err != nil {
				return err
			}
			if foreignJobs > 0 || foreignScheds > 0 {
				return errChannelForbidden
			}
		}
		ch.TenantID = callerTenant
		ch.Paused = paused != nil && *paused
		if err := tx.Create(&ch).Error; err != nil {
			if isUniqueConstraintErr(err) {
				return errChannelForbidden
			}
			return err
		}
		saved = ch
		return nil
	})
	return saved, err
}

// deleteChannelAtomic 仅在频道无任何关联任务或定时计划时允许删除，彻底阻断“删频道后他租户抢注劫持存量任务”。
func deleteChannelAtomic(ctx context.Context, name string, callerTenant int, isSuper bool) error {
	return pform.Transaction(ctx, ormDB, func(tx *gorm.DB) error {
		if err := lockChannelMetaTx(tx, name); err != nil {
			return err
		}
		var existing JobChannel
		q := tx.Where("name = ?", name)
		if ormDB.Dialector.Name() == "postgres" {
			q = q.Clauses(clause.Locking{Strength: "UPDATE"})
		}
		if err := q.First(&existing).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return errJobNotFound
			}
			return err
		}
		if !isSuper && existing.TenantID != callerTenant {
			return errChannelForbidden
		}
		var refJobs int64
		if err := tx.Model(&Job{}).Where("channel = ?", name).Count(&refJobs).Error; err != nil {
			return err
		}
		var refScheds int64
		if err := tx.Model(&Schedule{}).Where("channel = ?", name).Count(&refScheds).Error; err != nil {
			return err
		}
		if refJobs > 0 || refScheds > 0 {
			return errChannelInUse
		}
		return tx.Where("name = ?", name).Delete(&JobChannel{}).Error
	})
}

func retrySingleJob(ctx context.Context, id int64, tenantID int, isSuper bool) error {
	var j Job
	q := ormDB.WithContext(ctx).Where("id = ?", id)
	if !isSuper {
		q = q.Where("tenant_id = ?", tenantID)
	}
	if err := q.First(&j).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return errJobNotFound
		}
		return err
	}
	if j.Status != "dead" && j.Status != "failed" && j.Status != "canceled" {
		return errJobNotFound
	}
	uq := ormDB.WithContext(ctx).Model(&Job{}).
		Where("id = ? AND status IN ?", id, []string{"dead", "failed", "canceled"})
	if !isSuper {
		uq = uq.Where("tenant_id = ?", tenantID)
	}
	res := uq.Updates(map[string]any{
		"status":               "pending",
		"attempts":             0,
		"last_error":           "",
		"run_at":               time.Now(),
		"lease_owner":          "",
		"lease_token":          "",
		"lease_until":          nil,
		"preempt_requested_at": nil,
		"active_run_id":        0,
	})
	if res.Error != nil {
		if isUniqueConstraintErr(res.Error) {
			return errDedupeConflict
		}
		return res.Error
	}
	if res.RowsAffected == 0 {
		return errJobNotFound
	}
	return nil
}

func cancelSingleJob(ctx context.Context, id int64, tenantID int, isSuper bool) error {
	var canceledToken string
	now := time.Now()
	err := pform.Transaction(ctx, ormDB, func(tx *gorm.DB) error {
		var j Job
		q := tx.Where("id = ? AND status IN ?", id, []string{"pending", "running"})
		if !isSuper {
			q = q.Where("tenant_id = ?", tenantID)
		}
		if ormDB.Dialector.Name() == "postgres" {
			q = q.Clauses(clause.Locking{Strength: "UPDATE"})
		}
		if err := q.First(&j).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return errJobNotFound
			}
			return err
		}
		canceledToken = j.LeaseToken
		res := tx.Model(&Job{}).
			Where("id = ? AND status IN ?", j.ID, []string{"pending", "running"}).
			Updates(map[string]any{
				"status":               "canceled",
				"lease_owner":          "",
				"lease_token":          "",
				"lease_until":          nil,
				"preempt_requested_at": nil,
				"active_run_id":        0,
			})
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected == 0 {
			return errJobNotFound
		}
		if j.ActiveRunID > 0 {
			var durMs int64
			if j.StartedAt != nil {
				durMs = now.Sub(*j.StartedAt).Milliseconds()
			}
			if err := finishJobRunTx(tx, j.ActiveRunID, "canceled", 0, durMs, "", "canceled by operator", now); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	signalLocalCancel(id, canceledToken)
	return nil
}

type dlqReplayResult struct {
	Replayed   int     `json:"replayed"`
	Skipped    int     `json:"skipped"`
	IDs        []int64 `json:"ids"`
	SkippedIDs []int64 `json:"skippedIds"`
}

func replayDLQBatch(ctx context.Context, tenantID int, isSuper bool, filterIDs []int64, channel, jobType string, limit int) (*dlqReplayResult, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	var deadJobs []Job
	q := ormDB.WithContext(ctx).Model(&Job{}).Where("status = ?", "dead")
	if !isSuper {
		q = q.Where("tenant_id = ?", tenantID)
	}
	if len(filterIDs) > 0 {
		q = q.Where("id IN ?", filterIDs)
	}
	if ch := strings.TrimSpace(channel); ch != "" {
		q = q.Where("channel = ?", ch)
	}
	if tp := strings.TrimSpace(jobType); tp != "" {
		q = q.Where("type = ?", tp)
	}
	if err := q.Order("id ASC").Limit(limit).Find(&deadJobs).Error; err != nil {
		return nil, err
	}
	out := &dlqReplayResult{IDs: []int64{}, SkippedIDs: []int64{}}
	now := time.Now()
	for _, dj := range deadJobs {
		res := ormDB.WithContext(ctx).Model(&Job{}).
			Where("id = ? AND status = ?", dj.ID, "dead").
			Updates(map[string]any{
				"status":               "pending",
				"attempts":             0,
				"last_error":           "",
				"run_at":               now,
				"lease_owner":          "",
				"lease_token":          "",
				"lease_until":          nil,
				"preempt_requested_at": nil,
				"active_run_id":        0,
			})
		if res.Error != nil {
			if isUniqueConstraintErr(res.Error) {
				out.Skipped++
				out.SkippedIDs = append(out.SkippedIDs, dj.ID)
				continue
			}
			return out, res.Error
		}
		if res.RowsAffected > 0 {
			out.Replayed++
			out.IDs = append(out.IDs, dj.ID)
		} else {
			out.Skipped++
			out.SkippedIDs = append(out.SkippedIDs, dj.ID)
		}
	}
	return out, nil
}

func triggerScheduleAtomic(ctx context.Context, scheduleID int64, tenantID int, isSuper bool, createdBy string) (*Job, error) {
	var created *Job
	var canceledRunning []Job
	now := time.Now()
	err := pform.Transaction(ctx, ormDB, func(tx *gorm.DB) error {
		var s Schedule
		q := tx.Where("id = ?", scheduleID)
		if !isSuper {
			q = q.Where("tenant_id = ?", tenantID)
		}
		if ormDB.Dialector.Name() == "postgres" {
			q = q.Clauses(clause.Locking{Strength: "UPDATE"})
		}
		if err := q.First(&s).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return errJobNotFound
			}
			return err
		}
		skip, canceled, ovErr := applyScheduleOverlapTx(ctx, tx, s, now)
		if ovErr != nil {
			return ovErr
		}
		if skip {
			return errScheduleSkipped
		}
		canceledRunning = canceled
		job := buildJobFromSchedule(s, now, createdBy)
		if err := jobRepo.WithTx(tx).Create(ctx, job); err != nil {
			return err
		}
		created = job
		return nil
	})
	if err != nil {
		return nil, err
	}
	for _, cj := range canceledRunning {
		signalLocalCancel(cj.ID, cj.LeaseToken)
	}
	return created, nil
}

func handleEnqueue(c *gin.Context) {
	claims := claimsOf(c)
	sender, ok := senderIdentity(claims)
	if !ok {
		c.JSON(403, gin.H{"error": "svc-jobs:enqueue scope or admin required"})
		return
	}
	var in struct {
		Type            string            `json:"type"`
		Channel         string            `json:"channel"`
		Priority        *int              `json:"priority"`
		Payload         string            `json:"payload"`
		Webhook         string            `json:"webhook"`
		RunAt           string            `json:"runAt"`
		DelaySeconds    int               `json:"delaySeconds"`
		MaxAttempts     int               `json:"maxAttempts"`
		TimeoutSec      int               `json:"timeoutSec"`
		BackoffStrategy string            `json:"backoffStrategy"`
		BaseBackoffSec  int               `json:"baseBackoffSec"`
		DedupeKey       string            `json:"dedupeKey"`
		ConcurrencyKey  string            `json:"concurrencyKey"`
		Preemptible     bool              `json:"preemptible"`
		CallbackMode    bool              `json:"callbackMode"`
		Headers         map[string]string `json:"headers"`
		TenantID        *int              `json:"tenantId"`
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
	if platformWebhook(in.Webhook) && !isPlatformScope(claims) {
		c.JSON(403, gin.H{"error": "internal service webhooks require platform superadmin or tenant-0 service token"})
		return
	}
	if in.CallbackMode && !platformWebhook(in.Webhook) {
		c.JSON(400, gin.H{"error": "callbackMode is only supported for internal platform webhooks"})
		return
	}

	targetTenant := claims.TenantId
	if in.TenantID != nil {
		if *in.TenantID < 0 {
			c.JSON(400, gin.H{"error": "invalid tenantId"})
			return
		}
		if *in.TenantID != claims.TenantId {
			if isPlatformScope(claims) {
				targetTenant = *in.TenantID
			} else {
				c.JSON(403, gin.H{"error": "cannot override tenantId"})
				return
			}
		}
	}

	chName, err := normalizeChannelName(in.Channel)
	if err != nil {
		c.JSON(400, gin.H{"error": err.Error()})
		return
	}
	priority, err := normalizePriority(in.Priority, defaultPriority)
	if err != nil {
		c.JSON(400, gin.H{"error": err.Error()})
		return
	}
	if in.MaxAttempts != 0 {
		if _, err := normalizeMaxAttempts(in.MaxAttempts, defaultMaxAttempts); err != nil {
			c.JSON(400, gin.H{"error": err.Error()})
			return
		}
	}
	if in.TimeoutSec != 0 {
		if _, err := normalizeTimeoutSec(in.TimeoutSec, defaultTimeoutSec); err != nil {
			c.JSON(400, gin.H{"error": err.Error()})
			return
		}
	}
	if strings.TrimSpace(in.BackoffStrategy) != "" {
		if _, err := normalizeBackoffStrategy(in.BackoffStrategy, "exponential"); err != nil {
			c.JSON(400, gin.H{"error": err.Error()})
			return
		}
	}
	if in.BaseBackoffSec != 0 {
		if _, err := normalizeBaseBackoffSec(in.BaseBackoffSec, defaultBaseBackoff); err != nil {
			c.JSON(400, gin.H{"error": err.Error()})
			return
		}
	}
	headersJSON, err := sanitizeCustomHeaders(in.Headers)
	if err != nil {
		c.JSON(400, gin.H{"error": err.Error()})
		return
	}
	dedupeKey := strings.TrimSpace(in.DedupeKey)
	if len(dedupeKey) > 128 {
		c.JSON(400, gin.H{"error": "dedupeKey max length is 128"})
		return
	}
	concurrencyKey := strings.TrimSpace(in.ConcurrencyKey)
	if len(concurrencyKey) > 128 {
		c.JSON(400, gin.H{"error": "concurrencyKey max length is 128"})
		return
	}

	runAt := time.Now()
	if strings.TrimSpace(in.RunAt) != "" {
		t, perr := time.Parse(time.RFC3339, strings.TrimSpace(in.RunAt))
		if perr != nil {
			c.JSON(400, gin.H{"error": "runAt must be RFC3339"})
			return
		}
		runAt = t.Local()
	} else if in.DelaySeconds > 0 {
		if in.DelaySeconds > maxDelaySeconds {
			c.JSON(400, gin.H{"error": "delaySeconds exceeds maximum (365 days)"})
			return
		}
		runAt = runAt.Add(time.Duration(in.DelaySeconds) * time.Second)
	} else if in.DelaySeconds < 0 {
		c.JSON(400, gin.H{"error": "delaySeconds must be non-negative"})
		return
	}

	// 同事务内加频道元数据锁 → 校验归属 → 幂等去重 → 插入任务，彻底消除“校验后删频道被抢注”的 TOCTOU 竞态
	var job *Job
	var dedupExisting *Job
	txErr := pform.Transaction(c.Request.Context(), ormDB, func(tx *gorm.DB) error {
		chDef, err := resolveAccessibleChannelTx(c.Request.Context(), tx, chName, targetTenant, isPlatformScope(claims))
		if err != nil {
			return err
		}
		if dedupeKey != "" {
			var existing Job
			if err := tx.WithContext(c.Request.Context()).
				Where("tenant_id = ? AND dedupe_key = ? AND status IN ?", targetTenant, dedupeKey, []string{"pending", "running"}).
				First(&existing).Error; err == nil {
				dedupExisting = &existing
				return nil
			}
		}
		maxAttempts, _ := normalizeMaxAttempts(in.MaxAttempts, chDef.DefaultMaxAttempts)
		timeoutSec, _ := normalizeTimeoutSec(in.TimeoutSec, chDef.DefaultTimeoutSec)
		backoffStrategy, _ := normalizeBackoffStrategy(in.BackoffStrategy, chDef.BackoffStrategy)
		baseBackoffSec, _ := normalizeBaseBackoffSec(in.BaseBackoffSec, chDef.BaseBackoffSec)
		job = &Job{
			Type:            in.Type,
			Channel:         chName,
			Priority:        priority,
			Payload:         in.Payload,
			Webhook:         in.Webhook,
			Status:          "pending",
			Attempts:        0,
			MaxAttempts:     maxAttempts,
			RunAt:           runAt,
			CreatedBy:       sender,
			TenantID:        targetTenant,
			DedupeKey:       dedupeKey,
			ConcurrencyKey:  concurrencyKey,
			TimeoutSec:      timeoutSec,
			BackoffStrategy: backoffStrategy,
			BaseBackoffSec:  baseBackoffSec,
			Preemptible:     in.Preemptible,
			CallbackMode:    in.CallbackMode,
			HeadersJSON:     headersJSON,
		}
		return jobRepo.WithTx(tx).Create(c.Request.Context(), job)
	})
	if txErr != nil {
		if errors.Is(txErr, errChannelForbidden) {
			c.JSON(403, gin.H{"error": txErr.Error()})
			return
		}
		if dedupeKey != "" && isUniqueConstraintErr(txErr) {
			var existing Job
			if fErr := ormDB.WithContext(c.Request.Context()).
				Where("tenant_id = ? AND dedupe_key = ? AND status IN ?", targetTenant, dedupeKey, []string{"pending", "running"}).
				First(&existing).Error; fErr == nil {
				c.JSON(200, gin.H{
					"id":           existing.ID,
					"status":       existing.Status,
					"channel":      existing.effectiveChannel(),
					"priority":     existing.Priority,
					"deduplicated": true,
				})
				return
			}
		}
		c.JSON(500, gin.H{"error": "insert failed"})
		return
	}
	if dedupExisting != nil {
		c.JSON(200, gin.H{
			"id":           dedupExisting.ID,
			"status":       dedupExisting.Status,
			"channel":      dedupExisting.effectiveChannel(),
			"priority":     dedupExisting.Priority,
			"deduplicated": true,
		})
		return
	}
	c.JSON(200, gin.H{
		"id":           job.ID,
		"status":       "pending",
		"channel":      job.Channel,
		"priority":     job.Priority,
		"deduplicated": false,
	})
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
	if !isPlatformScope(claims) && j.TenantID != claims.TenantId {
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
	status := strings.TrimSpace(c.Query("status"))
	channel := strings.TrimSpace(c.Query("channel"))
	jobType := strings.TrimSpace(c.Query("type"))
	limit := 100
	if raw := strings.TrimSpace(c.Query("limit")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 && n <= 200 {
			limit = n
		}
	}
	jobs, err := jobRepo.All(c.Request.Context(), func(q *gorm.DB) *gorm.DB {
		if !isPlatformScope(claims) {
			q = q.Where("tenant_id = ?", claims.TenantId)
		}
		if status != "" {
			q = q.Where("status = ?", status)
		}
		if channel != "" {
			q = q.Where("channel = ?", channel)
		}
		if jobType != "" {
			q = q.Where("type = ?", jobType)
		}
		return q.Order("id DESC").Limit(limit)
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

func handleListJobRuns(c *gin.Context) {
	claims := claimsOf(c)
	if claims.Role != "admin" && !(claims.TokenType == "service" && claims.HasScope("svc-jobs:enqueue")) {
		c.JSON(403, gin.H{"error": "admin or svc-jobs:enqueue scope required"})
		return
	}
	id, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil || id <= 0 {
		c.JSON(400, gin.H{"error": "bad id"})
		return
	}
	j, err := jobRepo.Find(c.Request.Context(), id)
	if pform.IsNotFound(err) || j == nil {
		c.JSON(404, gin.H{"error": "job not found"})
		return
	}
	if !isPlatformScope(claims) && j.TenantID != claims.TenantId {
		c.JSON(404, gin.H{"error": "job not found"})
		return
	}
	var runs []JobRun
	if err := ormDB.WithContext(c.Request.Context()).
		Where("job_id = ?", id).
		Order("id DESC").
		Limit(50).
		Find(&runs).Error; err != nil {
		c.JSON(500, gin.H{"error": "query runs failed"})
		return
	}
	items := make([]jobRunDTO, 0, len(runs))
	for _, r := range runs {
		items = append(items, r.toDTO())
	}
	c.JSON(200, gin.H{"jobId": id, "items": items})
}

func handleRetryJob(c *gin.Context) {
	claims := claimsOf(c)
	if claims.Role != "admin" && !(claims.TokenType == "service" && claims.HasScope("svc-jobs:enqueue")) {
		c.JSON(403, gin.H{"error": "admin or svc-jobs:enqueue scope required"})
		return
	}
	id, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil || id <= 0 {
		c.JSON(400, gin.H{"error": "bad id"})
		return
	}
	err = retrySingleJob(c.Request.Context(), id, claims.TenantId, isPlatformScope(claims))
	if err != nil {
		switch {
		case errors.Is(err, errJobNotFound):
			c.JSON(404, gin.H{"error": "retryable job not found"})
		case errors.Is(err, errDedupeConflict):
			c.JSON(409, gin.H{"error": err.Error()})
		default:
			c.JSON(500, gin.H{"error": "retry failed"})
		}
		return
	}
	c.JSON(200, gin.H{"id": id, "status": "pending"})
}

func handleCancelJob(c *gin.Context) {
	claims := claimsOf(c)
	if claims.Role != "admin" && !(claims.TokenType == "service" && claims.HasScope("svc-jobs:enqueue")) {
		c.JSON(403, gin.H{"error": "admin or svc-jobs:enqueue scope required"})
		return
	}
	id, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil || id <= 0 {
		c.JSON(400, gin.H{"error": "bad id"})
		return
	}
	err = cancelSingleJob(c.Request.Context(), id, claims.TenantId, isPlatformScope(claims))
	if err != nil {
		if errors.Is(err, errJobNotFound) {
			c.JSON(404, gin.H{"error": "active job not found"})
			return
		}
		c.JSON(500, gin.H{"error": "cancel failed"})
		return
	}
	c.JSON(200, gin.H{"id": id, "status": "canceled"})
}

func handleReplayDLQ(c *gin.Context) {
	claims := claimsOf(c)
	if claims.Role != "admin" {
		c.JSON(403, gin.H{"error": "admin required"})
		return
	}
	var in struct {
		IDs     []int64 `json:"ids"`
		Channel string  `json:"channel"`
		Type    string  `json:"type"`
		Limit   int     `json:"limit"`
	}
	if err := c.ShouldBindJSON(&in); err != nil && !errors.Is(err, io.EOF) {
		c.JSON(400, gin.H{"error": "invalid JSON body"})
		return
	}
	res, err := replayDLQBatch(c.Request.Context(), claims.TenantId, claims.IsSuperAdmin(), in.IDs, in.Channel, in.Type, in.Limit)
	if err != nil {
		c.JSON(500, gin.H{"error": "replay dlq failed"})
		return
	}
	c.JSON(200, res)
}

// ── Async Callback Mode: Heartbeat / Complete / Fail ─────────

func verifyCallbackJobLease(c *gin.Context, leaseToken string) (*Job, bool) {
	claims := claimsOf(c)
	if claims.Role != "admin" && !(claims.TokenType == "service" && claims.HasScope("svc-jobs:enqueue")) {
		c.JSON(403, gin.H{"error": "admin or svc-jobs:enqueue scope required"})
		return nil, false
	}
	id, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil || id <= 0 {
		c.JSON(400, gin.H{"error": "bad id"})
		return nil, false
	}
	if strings.TrimSpace(leaseToken) == "" {
		c.JSON(400, gin.H{"error": "leaseToken is required"})
		return nil, false
	}
	j, err := jobRepo.Find(c.Request.Context(), id)
	if pform.IsNotFound(err) || j == nil {
		c.JSON(404, gin.H{"error": "job not found"})
		return nil, false
	}
	if !isPlatformScope(claims) && j.TenantID != claims.TenantId {
		c.JSON(404, gin.H{"error": "job not found"})
		return nil, false
	}
	now := time.Now()
	if j.Status != "running" || j.LeaseToken == "" || subtle.ConstantTimeCompare([]byte(j.LeaseToken), []byte(leaseToken)) != 1 {
		c.JSON(409, gin.H{"error": "lease expired or token mismatch"})
		return nil, false
	}
	if j.LeaseUntil != nil && !j.LeaseUntil.After(now) {
		c.JSON(409, gin.H{"error": "lease expired"})
		return nil, false
	}
	return j, true
}

func handleJobHeartbeat(c *gin.Context) {
	var in struct {
		LeaseToken    string `json:"leaseToken"`
		ExtendSeconds int    `json:"extendSeconds"`
	}
	if err := c.ShouldBindJSON(&in); err != nil && !errors.Is(err, io.EOF) {
		c.JSON(400, gin.H{"error": "invalid JSON body"})
		return
	}
	if in.LeaseToken == "" {
		in.LeaseToken = strings.TrimSpace(c.GetHeader("X-PF-Job-Lease-Token"))
	}
	j, ok := verifyCallbackJobLease(c, in.LeaseToken)
	if !ok {
		return
	}
	ext := time.Duration(in.ExtendSeconds) * time.Second
	if ext < 30*time.Second || ext > 30*time.Minute {
		ext = workerLeaseTTL
	}
	now := time.Now()
	newLease := now.Add(ext)
	// 单调延长租约：并发/乱序短心跳绝不缩短已续出的更长租约
	res := ormDB.WithContext(c.Request.Context()).Model(&Job{}).
		Where("id = ? AND status = ? AND lease_token = ? AND (lease_until IS NULL OR lease_until > ?)",
			j.ID, "running", j.LeaseToken, now).
		Updates(map[string]any{
			"lease_until": gorm.Expr("CASE WHEN lease_until IS NULL OR lease_until < ? THEN ? ELSE lease_until END", newLease, newLease),
			"run_at":      gorm.Expr("CASE WHEN run_at < ? THEN ? ELSE run_at END", newLease, newLease),
		})
	if res.Error != nil || res.RowsAffected == 0 {
		c.JSON(409, gin.H{"error": "lease expired or no longer active"})
		return
	}
	effectiveLease := newLease
	if j.LeaseUntil != nil && j.LeaseUntil.After(effectiveLease) {
		effectiveLease = *j.LeaseUntil
	}
	c.JSON(200, gin.H{
		"ok":               true,
		"jobId":            j.ID,
		"leaseUntil":       formatTime(effectiveLease),
		"preemptRequested": j.PreemptRequestedAt != nil,
	})
}

func handleJobComplete(c *gin.Context) {
	var in struct {
		LeaseToken string `json:"leaseToken"`
		Result     string `json:"result"`
	}
	if err := c.ShouldBindJSON(&in); err != nil && !errors.Is(err, io.EOF) {
		c.JSON(400, gin.H{"error": "invalid JSON body"})
		return
	}
	if in.LeaseToken == "" {
		in.LeaseToken = strings.TrimSpace(c.GetHeader("X-PF-Job-Lease-Token"))
	}
	j, ok := verifyCallbackJobLease(c, in.LeaseToken)
	if !ok {
		return
	}
	now := time.Now()
	var durMs int64
	if j.StartedAt != nil {
		durMs = now.Sub(*j.StartedAt).Milliseconds()
	}
	updated := false
	err := pform.Transaction(c.Request.Context(), ormDB, func(tx *gorm.DB) error {
		res := tx.Model(&Job{}).
			Where("id = ? AND status = ? AND lease_token = ? AND (lease_until IS NULL OR lease_until > ?)",
				j.ID, "running", j.LeaseToken, now).
			Updates(map[string]any{
				"status":               "done",
				"done_at":              now,
				"last_error":           "",
				"lease_owner":          "",
				"lease_token":          "",
				"lease_until":          nil,
				"preempt_requested_at": nil,
				"active_run_id":        0,
			})
		if res.Error != nil || res.RowsAffected == 0 {
			return res.Error
		}
		updated = true
		if j.ActiveRunID > 0 {
			return finishJobRunTx(tx, j.ActiveRunID, "done", 200, durMs, in.Result, "", now)
		}
		return nil
	})
	if err != nil || !updated {
		c.JSON(409, gin.H{"error": "lease expired or no longer active"})
		return
	}
	c.JSON(200, gin.H{"ok": true, "id": j.ID, "status": "done"})
}

func handleJobFail(c *gin.Context) {
	var in struct {
		LeaseToken string `json:"leaseToken"`
		Error      string `json:"error"`
		Preempted  bool   `json:"preempted"`
	}
	if err := c.ShouldBindJSON(&in); err != nil && !errors.Is(err, io.EOF) {
		c.JSON(400, gin.H{"error": "invalid JSON body"})
		return
	}
	if in.LeaseToken == "" {
		in.LeaseToken = strings.TrimSpace(c.GetHeader("X-PF-Job-Lease-Token"))
	}
	j, ok := verifyCallbackJobLease(c, in.LeaseToken)
	if !ok {
		return
	}
	now := time.Now()
	var durMs int64
	if j.StartedAt != nil {
		durMs = now.Sub(*j.StartedAt).Milliseconds()
	}
	// 长任务收到 preemptRequested 后协作式让出：无损回 pending 不计重试次数
	if in.Preempted && j.PreemptRequestedAt != nil {
		yielded := false
		err := pform.Transaction(c.Request.Context(), ormDB, func(tx *gorm.DB) error {
			res := tx.Model(&Job{}).
				Where("id = ? AND status = ? AND lease_token = ? AND (lease_until IS NULL OR lease_until > ?)",
					j.ID, "running", j.LeaseToken, now).
				Updates(map[string]any{
					"status":               "pending",
					"run_at":               now,
					"lease_owner":          "",
					"lease_token":          "",
					"lease_until":          nil,
					"preempt_requested_at": nil,
					"active_run_id":        0,
					"last_error":           "preempted collaboratively",
				})
			if res.Error != nil || res.RowsAffected == 0 {
				return res.Error
			}
			yielded = true
			if j.ActiveRunID > 0 {
				return finishJobRunTx(tx, j.ActiveRunID, "preempted", 0, durMs, "", "preempted collaboratively", now)
			}
			return nil
		})
		if err != nil || !yielded {
			c.JSON(409, gin.H{"error": "lease expired or no longer active"})
			return
		}
		c.JSON(200, gin.H{"ok": true, "id": j.ID, "status": "pending", "preempted": true})
		return
	}

	errMsg := strings.TrimSpace(in.Error)
	if errMsg == "" {
		errMsg = "callback reported failure"
	}
	if !applyJobFailure(c.Request.Context(), *j, j.ActiveRunID, "failed", 0, durMs, "", errMsg, now) {
		c.JSON(409, gin.H{"error": "lease expired or no longer active"})
		return
	}
	updated, _ := jobRepo.Find(c.Request.Context(), j.ID)
	st := "pending"
	if updated != nil {
		st = updated.Status
	}
	c.JSON(200, gin.H{"ok": true, "id": j.ID, "status": st})
}

// ── Multi-Channel Governance CRUD ────────────────────────────

func buildChannelDTOs(ctx context.Context, tenantID int, isSuper bool) ([]channelRowDTO, error) {
	var chs []JobChannel
	q := ormDB.WithContext(ctx).Model(&JobChannel{})
	if !isSuper {
		q = q.Where("tenant_id = 0 OR tenant_id = ?", tenantID)
	}
	if err := q.Order("name ASC").Find(&chs).Error; err != nil {
		return nil, err
	}
	type countRow struct {
		Channel string
		Status  string
		Cnt     int64
	}
	var counts []countRow
	cq := ormDB.WithContext(ctx).Model(&Job{}).
		Select("channel, status, COUNT(1) AS cnt").
		Where("status IN ?", []string{"pending", "running", "dead"})
	if !isSuper {
		cq = cq.Where("tenant_id = ?", tenantID)
	}
	_ = cq.Group("channel, status").Scan(&counts).Error
	statMap := map[string]map[string]int64{}
	for _, r := range counts {
		if statMap[r.Channel] == nil {
			statMap[r.Channel] = map[string]int64{}
		}
		statMap[r.Channel][r.Status] = r.Cnt
	}

	out := make([]channelRowDTO, 0, len(chs))
	for _, ch := range chs {
		m := statMap[ch.Name]
		out = append(out, channelRowDTO{
			Name:               ch.Name,
			Description:        ch.Description,
			MaxConcurrency:     ch.MaxConcurrency,
			RateLimitPerMin:    ch.RateLimitPerMin,
			DefaultTimeoutSec:  ch.DefaultTimeoutSec,
			DefaultMaxAttempts: ch.DefaultMaxAttempts,
			BackoffStrategy:    ch.BackoffStrategy,
			BaseBackoffSec:     ch.BaseBackoffSec,
			Paused:             ch.Paused,
			TenantID:           ch.TenantID,
			PendingCount:       m["pending"],
			RunningCount:       m["running"],
			DeadCount:          m["dead"],
			UpdatedAt:          formatTime(ch.UpdatedAt),
		})
	}
	return out, nil
}

func handleListChannels(c *gin.Context) {
	claims := claimsOf(c)
	if claims.Role != "admin" && !(claims.TokenType == "service" && claims.HasScope("svc-jobs:enqueue")) {
		c.JSON(403, gin.H{"error": "admin or svc-jobs:enqueue scope required"})
		return
	}
	items, err := buildChannelDTOs(c.Request.Context(), claims.TenantId, isPlatformScope(claims))
	if err != nil {
		c.JSON(500, gin.H{"error": "query channels failed"})
		return
	}
	c.JSON(200, gin.H{"items": items})
}

func handleUpsertChannel(c *gin.Context) {
	claims := claimsOf(c)
	if claims.Role != "admin" {
		c.JSON(403, gin.H{"error": "admin required"})
		return
	}
	var in struct {
		Name               string `json:"name"`
		Description        string `json:"description"`
		MaxConcurrency     int    `json:"maxConcurrency"`
		RateLimitPerMin    int    `json:"rateLimitPerMin"`
		DefaultTimeoutSec  int    `json:"defaultTimeoutSec"`
		DefaultMaxAttempts int    `json:"defaultMaxAttempts"`
		BackoffStrategy    string `json:"backoffStrategy"`
		BaseBackoffSec     int    `json:"baseBackoffSec"`
		Paused             *bool  `json:"paused"`
	}
	if err := c.ShouldBindJSON(&in); err != nil || strings.TrimSpace(in.Name) == "" {
		c.JSON(400, gin.H{"error": "valid channel name required"})
		return
	}
	name, err := normalizeChannelName(in.Name)
	if err != nil {
		c.JSON(400, gin.H{"error": err.Error()})
		return
	}
	maxCon := in.MaxConcurrency
	if maxCon <= 0 {
		maxCon = defaultChannelMaxCon
	}
	if maxCon > maxChannelMaxCon {
		c.JSON(400, gin.H{"error": "maxConcurrency exceeds limit (256)"})
		return
	}
	if in.RateLimitPerMin < 0 || in.RateLimitPerMin > 100000 {
		c.JSON(400, gin.H{"error": "invalid rateLimitPerMin"})
		return
	}
	timeoutSec, err := normalizeTimeoutSec(in.DefaultTimeoutSec, defaultTimeoutSec)
	if err != nil {
		c.JSON(400, gin.H{"error": err.Error()})
		return
	}
	maxAtt, err := normalizeMaxAttempts(in.DefaultMaxAttempts, defaultMaxAttempts)
	if err != nil {
		c.JSON(400, gin.H{"error": err.Error()})
		return
	}
	bs, err := normalizeBackoffStrategy(in.BackoffStrategy, "exponential")
	if err != nil {
		c.JSON(400, gin.H{"error": err.Error()})
		return
	}
	baseB, err := normalizeBaseBackoffSec(in.BaseBackoffSec, defaultBaseBackoff)
	if err != nil {
		c.JSON(400, gin.H{"error": err.Error()})
		return
	}
	now := time.Now()
	ch := JobChannel{
		Name:               name,
		Description:        strings.TrimSpace(in.Description),
		MaxConcurrency:     maxCon,
		RateLimitPerMin:    in.RateLimitPerMin,
		DefaultTimeoutSec:  timeoutSec,
		DefaultMaxAttempts: maxAtt,
		BackoffStrategy:    bs,
		BaseBackoffSec:     baseB,
		TenantID:           claims.TenantId,
		CreatedAt:          now,
		UpdatedAt:          now,
	}
	saved, err := upsertChannelAtomic(c.Request.Context(), ch, in.Paused, claims.TenantId, claims.IsSuperAdmin())
	if err != nil {
		if errors.Is(err, errChannelPrefix) {
			c.JSON(403, gin.H{"error": err.Error()})
			return
		}
		if errors.Is(err, errChannelForbidden) {
			c.JSON(403, gin.H{"error": "cannot modify global or cross-tenant channel"})
			return
		}
		c.JSON(500, gin.H{"error": "save channel failed"})
		return
	}
	c.JSON(200, gin.H{"ok": true, "channel": saved})
}

func handlePatchChannel(c *gin.Context) {
	claims := claimsOf(c)
	if claims.Role != "admin" {
		c.JSON(403, gin.H{"error": "admin required"})
		return
	}
	name, err := normalizeChannelName(c.Param("name"))
	if err != nil {
		c.JSON(400, gin.H{"error": err.Error()})
		return
	}
	var in struct {
		Description        *string `json:"description"`
		MaxConcurrency     *int    `json:"maxConcurrency"`
		RateLimitPerMin    *int    `json:"rateLimitPerMin"`
		DefaultTimeoutSec  *int    `json:"defaultTimeoutSec"`
		DefaultMaxAttempts *int    `json:"defaultMaxAttempts"`
		BackoffStrategy    *string `json:"backoffStrategy"`
		BaseBackoffSec     *int    `json:"baseBackoffSec"`
		Paused             *bool   `json:"paused"`
	}
	if err := c.ShouldBindJSON(&in); err != nil {
		c.JSON(400, gin.H{"error": "invalid JSON body"})
		return
	}
	updates := map[string]any{"updated_at": time.Now()}
	if in.Description != nil {
		updates["description"] = strings.TrimSpace(*in.Description)
	}
	if in.MaxConcurrency != nil {
		if *in.MaxConcurrency < 1 || *in.MaxConcurrency > maxChannelMaxCon {
			c.JSON(400, gin.H{"error": "maxConcurrency must be 1..256"})
			return
		}
		updates["max_concurrency"] = *in.MaxConcurrency
	}
	if in.RateLimitPerMin != nil {
		if *in.RateLimitPerMin < 0 || *in.RateLimitPerMin > 100000 {
			c.JSON(400, gin.H{"error": "invalid rateLimitPerMin"})
			return
		}
		updates["rate_limit_per_min"] = *in.RateLimitPerMin
	}
	if in.DefaultTimeoutSec != nil {
		v, err := normalizeTimeoutSec(*in.DefaultTimeoutSec, defaultTimeoutSec)
		if err != nil {
			c.JSON(400, gin.H{"error": err.Error()})
			return
		}
		updates["default_timeout_sec"] = v
	}
	if in.DefaultMaxAttempts != nil {
		v, err := normalizeMaxAttempts(*in.DefaultMaxAttempts, defaultMaxAttempts)
		if err != nil {
			c.JSON(400, gin.H{"error": err.Error()})
			return
		}
		updates["default_max_attempts"] = v
	}
	if in.BackoffStrategy != nil {
		v, err := normalizeBackoffStrategy(*in.BackoffStrategy, "exponential")
		if err != nil {
			c.JSON(400, gin.H{"error": err.Error()})
			return
		}
		updates["backoff_strategy"] = v
	}
	if in.BaseBackoffSec != nil {
		v, err := normalizeBaseBackoffSec(*in.BaseBackoffSec, defaultBaseBackoff)
		if err != nil {
			c.JSON(400, gin.H{"error": err.Error()})
			return
		}
		updates["base_backoff_sec"] = v
	}
	if in.Paused != nil {
		updates["paused"] = *in.Paused
	}

	// 原子条件更新：租户管理员只能在 WHERE 中锁定 tenant_id = claims.TenantId
	uq := ormDB.WithContext(c.Request.Context()).Model(&JobChannel{}).Where("name = ?", name)
	if !claims.IsSuperAdmin() {
		uq = uq.Where("tenant_id = ?", claims.TenantId)
	}
	res := uq.Updates(updates)
	if res.Error != nil {
		c.JSON(500, gin.H{"error": "update channel failed"})
		return
	}
	if res.RowsAffected == 0 {
		// 区分“不存在(404)”与“全局/跨租户无权(403)”
		var exists int64
		_ = ormDB.WithContext(c.Request.Context()).Model(&JobChannel{}).Where("name = ?", name).Count(&exists).Error
		if exists > 0 {
			c.JSON(403, gin.H{"error": "cannot modify global or cross-tenant channel"})
			return
		}
		c.JSON(404, gin.H{"error": "channel not found"})
		return
	}
	c.JSON(200, gin.H{"ok": true, "name": name})
}

func handleDeleteChannel(c *gin.Context) {
	claims := claimsOf(c)
	if claims.Role != "admin" {
		c.JSON(403, gin.H{"error": "admin required"})
		return
	}
	name, err := normalizeChannelName(c.Param("name"))
	if err != nil || name == defaultChannelName {
		c.JSON(400, gin.H{"error": "cannot delete default channel"})
		return
	}
	if err := deleteChannelAtomic(c.Request.Context(), name, claims.TenantId, claims.IsSuperAdmin()); err != nil {
		switch {
		case errors.Is(err, errJobNotFound):
			c.JSON(404, gin.H{"error": "channel not found"})
		case errors.Is(err, errChannelForbidden):
			c.JSON(403, gin.H{"error": "cannot delete global or cross-tenant channel"})
		case errors.Is(err, errChannelInUse):
			c.JSON(409, gin.H{"error": "channel is still referenced by existing jobs or schedules"})
		default:
			c.JSON(500, gin.H{"error": "delete channel failed"})
		}
		return
	}
	c.JSON(200, gin.H{"ok": true})
}

// ── Workers & Cluster Stats ──────────────────────────────────

func handleListWorkers(c *gin.Context) {
	claims := claimsOf(c)
	// 多容器节点拓扑（主机名/PID/全局频道）严格仅平台超管可见（不含普通 service token）
	if !claims.IsSuperAdmin() {
		c.JSON(403, gin.H{"error": "platform superadmin required"})
		return
	}
	var rows []WorkerNode
	if err := ormDB.WithContext(c.Request.Context()).Order("last_heartbeat_at DESC").Limit(100).Find(&rows).Error; err != nil {
		c.JSON(500, gin.H{"error": "query workers failed"})
		return
	}
	now := time.Now()
	items := make([]workerNodeDTO, 0, len(rows))
	for _, w := range rows {
		items = append(items, w.toDTO(now))
	}
	c.JSON(200, gin.H{"items": items})
}

func handleStats(c *gin.Context) {
	claims := claimsOf(c)
	if claims.Role != "admin" && !(claims.TokenType == "service" && claims.HasScope("svc-jobs:enqueue")) {
		c.JSON(403, gin.H{"error": "admin or svc-jobs:enqueue scope required"})
		return
	}
	ctx := c.Request.Context()
	isSuper := isPlatformScope(claims)
	countStatus := func(st string) int64 {
		cnt, _ := jobRepo.Count(ctx, func(q *gorm.DB) *gorm.DB {
			if !isSuper {
				q = q.Where("tenant_id = ?", claims.TenantId)
			}
			if st != "" {
				q = q.Where("status = ?", st)
			}
			return q
		})
		return cnt
	}
	var runStats struct {
		Total24h  int64
		Done24h   int64
		Failed24h int64
		AvgDurMs  float64
	}
	rq := ormDB.WithContext(ctx).Model(&JobRun{}).Where("started_at >= ?", time.Now().Add(-24*time.Hour))
	if !isSuper {
		rq = rq.Where("tenant_id = ?", claims.TenantId)
	}
	_ = rq.Select("COUNT(1) AS total24h, COALESCE(SUM(CASE WHEN status='done' THEN 1 ELSE 0 END), 0) AS done24h, COALESCE(SUM(CASE WHEN status IN ('failed','timeout','lease_expired') THEN 1 ELSE 0 END), 0) AS failed24h, COALESCE(AVG(duration_ms), 0) AS avg_dur_ms").
		Scan(&runStats).Error

	channels, _ := buildChannelDTOs(ctx, claims.TenantId, isSuper)
	resp := gin.H{
		"total":    countStatus(""),
		"pending":  countStatus("pending"),
		"running":  countStatus("running"),
		"done":     countStatus("done"),
		"dead":     countStatus("dead"),
		"canceled": countStatus("canceled"),
		"runs24h": gin.H{
			"total":         runStats.Total24h,
			"done":          runStats.Done24h,
			"failed":        runStats.Failed24h,
			"avgDurationMs": int64(runStats.AvgDurMs),
		},
		"channels": channels,
	}
	if claims.IsSuperAdmin() {
		var onlineWorkers int64
		_ = ormDB.WithContext(ctx).Model(&WorkerNode{}).
			Where("status = ? AND last_heartbeat_at >= ?", "online", time.Now().Add(-45*time.Second)).
			Count(&onlineWorkers).Error
		resp["onlineWorkers"] = onlineWorkers
	}
	c.JSON(200, resp)
}

// ── Schedules CRUD & Manual Trigger ──────────────────────────

func handleCreateSchedule(c *gin.Context) {
	claims := claimsOf(c)
	if claims.Role != "admin" {
		c.JSON(403, gin.H{"error": "admin required"})
		return
	}
	var in struct {
		Name            string `json:"name"`
		Cron            string `json:"cron"`
		Type            string `json:"type"`
		Channel         string `json:"channel"`
		Priority        *int   `json:"priority"`
		Timezone        string `json:"timezone"`
		MisfirePolicy   string `json:"misfirePolicy"`
		OverlapPolicy   string `json:"overlapPolicy"`
		MaxAttempts     int    `json:"maxAttempts"`
		TimeoutSec      int    `json:"timeoutSec"`
		BackoffStrategy string `json:"backoffStrategy"`
		BaseBackoffSec  int    `json:"baseBackoffSec"`
		Payload         string `json:"payload"`
		Webhook         string `json:"webhook"`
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
	if _, perr := cron.ParseStandard(strings.TrimSpace(in.Cron)); perr != nil {
		c.JSON(400, gin.H{"error": "invalid cron expression"})
		return
	}
	chName, err := normalizeChannelName(in.Channel)
	if err != nil {
		c.JSON(400, gin.H{"error": err.Error()})
		return
	}
	priority, err := normalizePriority(in.Priority, defaultPriority)
	if err != nil {
		c.JSON(400, gin.H{"error": err.Error()})
		return
	}
	tz, _, err := validateTimezone(in.Timezone)
	if err != nil {
		c.JSON(400, gin.H{"error": err.Error()})
		return
	}
	mf, err := normalizeMisfirePolicy(in.MisfirePolicy)
	if err != nil {
		c.JSON(400, gin.H{"error": err.Error()})
		return
	}
	ov, err := normalizeOverlapPolicy(in.OverlapPolicy)
	if err != nil {
		c.JSON(400, gin.H{"error": err.Error()})
		return
	}
	if in.MaxAttempts != 0 {
		if _, err := normalizeMaxAttempts(in.MaxAttempts, defaultMaxAttempts); err != nil {
			c.JSON(400, gin.H{"error": err.Error()})
			return
		}
	}
	if in.TimeoutSec != 0 {
		if _, err := normalizeTimeoutSec(in.TimeoutSec, defaultTimeoutSec); err != nil {
			c.JSON(400, gin.H{"error": err.Error()})
			return
		}
	}
	if strings.TrimSpace(in.BackoffStrategy) != "" {
		if _, err := normalizeBackoffStrategy(in.BackoffStrategy, "exponential"); err != nil {
			c.JSON(400, gin.H{"error": err.Error()})
			return
		}
	}
	if in.BaseBackoffSec != 0 {
		if _, err := normalizeBaseBackoffSec(in.BaseBackoffSec, defaultBaseBackoff); err != nil {
			c.JSON(400, gin.H{"error": err.Error()})
			return
		}
	}
	now := time.Now()
	nextRun, nrErr := computeScheduleNextRun(strings.TrimSpace(in.Cron), tz, now, nil)
	if nrErr != nil {
		c.JSON(400, gin.H{"error": nrErr.Error()})
		return
	}
	var s *Schedule
	txErr := pform.Transaction(c.Request.Context(), ormDB, func(tx *gorm.DB) error {
		chDef, err := resolveAccessibleChannelTx(c.Request.Context(), tx, chName, claims.TenantId, claims.IsSuperAdmin())
		if err != nil {
			return err
		}
		maxAtt, _ := normalizeMaxAttempts(in.MaxAttempts, chDef.DefaultMaxAttempts)
		timeoutSec, _ := normalizeTimeoutSec(in.TimeoutSec, chDef.DefaultTimeoutSec)
		bs, _ := normalizeBackoffStrategy(in.BackoffStrategy, chDef.BackoffStrategy)
		baseB, _ := normalizeBaseBackoffSec(in.BaseBackoffSec, chDef.BaseBackoffSec)
		s = &Schedule{
			Name:            strings.TrimSpace(in.Name),
			Cron:            strings.TrimSpace(in.Cron),
			Type:            strings.TrimSpace(in.Type),
			Channel:         chName,
			Priority:        priority,
			Timezone:        tz,
			MisfirePolicy:   mf,
			OverlapPolicy:   ov,
			MaxAttempts:     maxAtt,
			TimeoutSec:      timeoutSec,
			BackoffStrategy: bs,
			BaseBackoffSec:  baseB,
			Payload:         in.Payload,
			Webhook:         in.Webhook,
			Enabled:         true,
			NextRunAt:       &nextRun,
			TenantID:        claims.TenantId,
		}
		return schedRepo.WithTx(tx).Create(c.Request.Context(), s)
	})
	if txErr != nil {
		if errors.Is(txErr, errChannelForbidden) {
			c.JSON(403, gin.H{"error": txErr.Error()})
			return
		}
		c.JSON(500, gin.H{"error": "insert failed (name must be unique)"})
		return
	}
	c.JSON(200, gin.H{"id": s.ID, "enabled": true, "nextRunAt": formatTime(nextRun)})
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
	var existing Schedule
	q := ormDB.WithContext(c.Request.Context()).Where("id = ?", id)
	if !claims.IsSuperAdmin() {
		q = q.Where("tenant_id = ?", claims.TenantId)
	}
	if err := q.First(&existing).Error; err != nil {
		c.JSON(404, gin.H{"error": "schedule not found"})
		return
	}

	var in struct {
		Enabled         *bool   `json:"enabled"`
		Cron            *string `json:"cron"`
		Channel         *string `json:"channel"`
		Priority        *int    `json:"priority"`
		Timezone        *string `json:"timezone"`
		MisfirePolicy   *string `json:"misfirePolicy"`
		OverlapPolicy   *string `json:"overlapPolicy"`
		MaxAttempts     *int    `json:"maxAttempts"`
		TimeoutSec      *int    `json:"timeoutSec"`
		BackoffStrategy *string `json:"backoffStrategy"`
		BaseBackoffSec  *int    `json:"baseBackoffSec"`
		PausedUntil     *string `json:"pausedUntil"`
	}
	if c.ShouldBindJSON(&in) != nil {
		c.JSON(400, gin.H{"error": "invalid JSON body"})
		return
	}
	updates := map[string]any{}
	cronExpr := existing.Cron
	tz := existing.Timezone
	if in.Enabled != nil {
		updates["enabled"] = *in.Enabled
	}
	if in.Cron != nil {
		ce := strings.TrimSpace(*in.Cron)
		if _, err := cron.ParseStandard(ce); err != nil {
			c.JSON(400, gin.H{"error": "invalid cron expression"})
			return
		}
		cronExpr = ce
		updates["cron"] = ce
	}
	var newChannel string
	if in.Channel != nil {
		ch, err := normalizeChannelName(*in.Channel)
		if err != nil {
			c.JSON(400, gin.H{"error": err.Error()})
			return
		}
		newChannel = ch
		updates["channel"] = ch
	}
	if in.Priority != nil {
		p, err := normalizePriority(in.Priority, existing.Priority)
		if err != nil {
			c.JSON(400, gin.H{"error": err.Error()})
			return
		}
		updates["priority"] = p
	}
	if in.Timezone != nil {
		ntz, _, err := validateTimezone(*in.Timezone)
		if err != nil {
			c.JSON(400, gin.H{"error": err.Error()})
			return
		}
		tz = ntz
		updates["timezone"] = ntz
	}
	if in.MisfirePolicy != nil {
		v, err := normalizeMisfirePolicy(*in.MisfirePolicy)
		if err != nil {
			c.JSON(400, gin.H{"error": err.Error()})
			return
		}
		updates["misfire_policy"] = v
	}
	if in.OverlapPolicy != nil {
		v, err := normalizeOverlapPolicy(*in.OverlapPolicy)
		if err != nil {
			c.JSON(400, gin.H{"error": err.Error()})
			return
		}
		updates["overlap_policy"] = v
	}
	if in.MaxAttempts != nil {
		v, err := normalizeMaxAttempts(*in.MaxAttempts, existing.MaxAttempts)
		if err != nil {
			c.JSON(400, gin.H{"error": err.Error()})
			return
		}
		updates["max_attempts"] = v
	}
	if in.TimeoutSec != nil {
		v, err := normalizeTimeoutSec(*in.TimeoutSec, existing.TimeoutSec)
		if err != nil {
			c.JSON(400, gin.H{"error": err.Error()})
			return
		}
		updates["timeout_sec"] = v
	}
	if in.BackoffStrategy != nil {
		v, err := normalizeBackoffStrategy(*in.BackoffStrategy, existing.BackoffStrategy)
		if err != nil {
			c.JSON(400, gin.H{"error": err.Error()})
			return
		}
		updates["backoff_strategy"] = v
	}
	if in.BaseBackoffSec != nil {
		v, err := normalizeBaseBackoffSec(*in.BaseBackoffSec, existing.BaseBackoffSec)
		if err != nil {
			c.JSON(400, gin.H{"error": err.Error()})
			return
		}
		updates["base_backoff_sec"] = v
	}
	if in.PausedUntil != nil {
		raw := strings.TrimSpace(*in.PausedUntil)
		if raw == "" {
			updates["paused_until"] = nil
		} else {
			t, err := time.Parse(time.RFC3339, raw)
			if err != nil {
				c.JSON(400, gin.H{"error": "pausedUntil must be RFC3339"})
				return
			}
			updates["paused_until"] = t.Local()
		}
	}
	if len(updates) == 0 {
		c.JSON(400, gin.H{"error": "at least one field required"})
		return
	}
	// 变更 cron/时区或从停用重新启用时，重置基线 last_run_at = now，避免立刻补发历史旧窗口
	if in.Cron != nil || in.Timezone != nil || (in.Enabled != nil && *in.Enabled && !existing.Enabled) {
		now := time.Now()
		nr, nrErr := computeScheduleNextRun(cronExpr, tz, now, nil)
		if nrErr != nil {
			c.JSON(400, gin.H{"error": nrErr.Error()})
			return
		}
		updates["last_run_at"] = now
		updates["next_run_at"] = nr
	}
	var rowsAffected int64
	txErr := pform.Transaction(c.Request.Context(), ormDB, func(tx *gorm.DB) error {
		if newChannel != "" {
			if _, err := resolveAccessibleChannelTx(c.Request.Context(), tx, newChannel, existing.TenantID, claims.IsSuperAdmin()); err != nil {
				return err
			}
		}
		uq := tx.WithContext(c.Request.Context()).Model(&Schedule{}).Where("id = ?", id)
		if !claims.IsSuperAdmin() {
			uq = uq.Where("tenant_id = ?", claims.TenantId)
		}
		res := uq.Updates(updates)
		rowsAffected = res.RowsAffected
		return res.Error
	})
	if txErr != nil {
		if errors.Is(txErr, errChannelForbidden) {
			c.JSON(403, gin.H{"error": txErr.Error()})
			return
		}
		c.JSON(500, gin.H{"error": "update schedule failed"})
		return
	}
	if rowsAffected == 0 {
		c.JSON(404, gin.H{"error": "schedule not found"})
		return
	}
	enabled := existing.Enabled
	if in.Enabled != nil {
		enabled = *in.Enabled
	}
	c.JSON(200, gin.H{"id": id, "enabled": enabled})
}

func handleTriggerSchedule(c *gin.Context) {
	claims := claimsOf(c)
	if claims.Role != "admin" {
		c.JSON(403, gin.H{"error": "admin required"})
		return
	}
	id, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil || id <= 0 {
		c.JSON(400, gin.H{"error": "bad id"})
		return
	}
	job, err := triggerScheduleAtomic(c.Request.Context(), id, claims.TenantId, claims.IsSuperAdmin(), "manual:"+claims.Username)
	if err != nil {
		switch {
		case errors.Is(err, errJobNotFound):
			c.JSON(404, gin.H{"error": "schedule not found"})
		case errors.Is(err, errScheduleSkipped):
			c.JSON(409, gin.H{"error": err.Error()})
		default:
			c.JSON(500, gin.H{"error": "trigger failed"})
		}
		return
	}
	c.JSON(200, gin.H{"id": job.ID, "scheduleId": id, "status": "pending", "channel": job.Channel})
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
