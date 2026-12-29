// jobs 投递与调度引擎（多容器 × 多频道 × 优先级抢占 × 并发池 × 长任务回调）：
//   1. 两段式抢单出队（Claim-then-Deliver + Fencing Token）：在频道级 pg_advisory_xact_lock 保护下
//      同步校验 paused、max_concurrency、rate_limit_per_min 与跨频道 concurrency_key 唯一约束，
//      写入 lease_owner + lease_token + lease_until + run_at（兼容 v0.1 蓝绿混跑）+ active_run_id 后
//      立即释放锁，在非阻塞 goroutine 并发池中执行 HTTP IO。
//   2. 优先级抢占（Preemption）：频道满载且更高优先级未阻塞任务等待时，最多仅对 1 个同频道最低优
//      preemptible=true 的 running 任务发送抢占信号（防抢占风暴），本容器立即取消上下文无损退回 pending。
//   3. 优雅停机（Graceful Drain）：停机信号只停止新抢单（pollCtx），保留在途投递上下文（execCtx）至排空截止。
//   4. 增强 Cron 调度：支持内嵌 IANA 时区、Misfire（fire_once/skip）、Overlap（allow/skip/replace 终态取消）。
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/platfarmai/sdk/go/pfnet"
	"github.com/platfarmai/sdk/go/pform"
	"github.com/robfig/cron/v3"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const (
	defaultPollInterval    = 2 * time.Second
	schedulerInterval      = 15 * time.Second
	heartbeatInterval      = 15 * time.Second
	preemptPollInterval    = 2 * time.Second
	workerLeaseTTL         = 2 * time.Minute
	maxResponseSnippetByte = 512
)

type activeJobKey struct {
	jobID      int64
	leaseToken string
}

var (
	// 共用外部安全客户端（超时由每个任务的 execCtx 精确控制，避免每次投递新建 Transport 泄漏连接）
	defaultSafeWebhookClient = pfnet.NewSafeExternalClient(maxTimeoutSec * time.Second)
	webhookClient            = defaultSafeWebhookClient

	// 内部服务回调客户端：严禁跟随 3xx 重定向，杜绝通过内部跳转绕过 SSRF 或泄漏 Authorization / LeaseToken
	internalWebhookClient = &http.Client{
		Timeout: maxTimeoutSec * time.Second,
		Transport: &http.Transport{
			Proxy:               nil,
			MaxIdleConns:        64,
			MaxIdleConnsPerHost: 16,
			IdleConnTimeout:     60 * time.Second,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	tokenMu        sync.Mutex
	tokenVal       string
	tokenExp       time.Time
	devTokenLogged bool

	workerOnce sync.Once
	workerID   string

	activeJobsMu sync.Mutex
	activeJobs   = map[activeJobKey]*activeJobHandle{}
	activeCount  atomic.Int32
	inFlightWG   sync.WaitGroup
)

type activeJobHandle struct {
	jobID        int64
	runID        int64
	channel      string
	priority     int
	preemptible  bool
	callbackMode bool
	leaseToken   string
	cancel       context.CancelFunc
	preempted    atomic.Bool
	canceled     atomic.Bool
}

func currentWorkerID() string {
	workerOnce.Do(func() {
		if env := strings.TrimSpace(os.Getenv("JOBS_WORKER_ID")); env != "" {
			workerID = env
			return
		}
		host, _ := os.Hostname()
		if host == "" {
			host = "worker"
		}
		workerID = fmt.Sprintf("%s-%d-%s", host, os.Getpid(), randomHex(3))
	})
	return workerID
}

func workerPollInterval() time.Duration {
	if raw := strings.TrimSpace(os.Getenv("JOBS_POLL_INTERVAL_MS")); raw != "" {
		if ms, err := strconv.Atoi(raw); err == nil && ms >= 200 && ms <= 30000 {
			return time.Duration(ms) * time.Millisecond
		}
	}
	return defaultPollInterval
}

func workerMaxConcurrency() int {
	if raw := strings.TrimSpace(os.Getenv("JOBS_WORKER_CONCURRENCY")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n >= 1 && n <= 128 {
			return n
		}
	}
	return 8
}

// workerSubscribedChannels 返回当前容器订阅的频道集合（nil 表示订阅全部 "*"）。
func workerSubscribedChannels() (set map[string]bool, raw string) {
	v := strings.TrimSpace(os.Getenv("JOBS_CHANNELS"))
	if v == "" || v == "*" {
		return nil, "*"
	}
	set = make(map[string]bool)
	parts := strings.Split(v, ",")
	cleaned := make([]string, 0, len(parts))
	for _, p := range parts {
		ch := strings.ToLower(strings.TrimSpace(p))
		if ch == "*" {
			return nil, "*"
		}
		if ch != "" && channelNameRe.MatchString(ch) {
			if !set[ch] {
				set[ch] = true
				cleaned = append(cleaned, ch)
			}
		}
	}
	if len(cleaned) == 0 {
		return nil, "*"
	}
	return set, strings.Join(cleaned, ",")
}

func workerHandlesChannel(ch string) bool {
	set, _ := workerSubscribedChannels()
	if set == nil {
		return true
	}
	return set[ch]
}

// ── Worker Node Heartbeat ────────────────────────────────────

func upsertWorkerHeartbeat(ctx context.Context, status string) {
	if ormDB == nil {
		return
	}
	_, chRaw := workerSubscribedChannels()
	host, _ := os.Hostname()
	now := time.Now()
	node := WorkerNode{
		WorkerID:        currentWorkerID(),
		Hostname:        host,
		Channels:        chRaw,
		MaxWorkers:      workerMaxConcurrency(),
		ActiveJobs:      int(activeCount.Load()),
		Status:          status,
		LastHeartbeatAt: now,
		StartedAt:       now,
	}
	_ = ormDB.WithContext(ctx).Clauses(clause.OnConflict{
		Columns: []clause.Column{{Name: "worker_id"}},
		DoUpdates: clause.Assignments(map[string]any{
			"hostname":          node.Hostname,
			"channels":          node.Channels,
			"max_workers":       node.MaxWorkers,
			"active_jobs":       node.ActiveJobs,
			"status":            node.Status,
			"last_heartbeat_at": node.LastHeartbeatAt,
		}),
	}).Create(&node).Error
}

func workerHeartbeatLoop(ctx context.Context) {
	upsertWorkerHeartbeat(ctx, "online")
	ticker := time.NewTicker(heartbeatInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			dctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			upsertWorkerHeartbeat(dctx, "draining")
			cancel()
			return
		case <-ticker.C:
			upsertWorkerHeartbeat(ctx, "online")
		}
	}
}

// ── Local Preemption & Cancellation Signal Monitor ───────────

func registerActiveJob(h *activeJobHandle) {
	activeJobsMu.Lock()
	activeJobs[activeJobKey{jobID: h.jobID, leaseToken: h.leaseToken}] = h
	activeJobsMu.Unlock()
}

func unregisterActiveJob(jobID int64, leaseToken string) {
	activeJobsMu.Lock()
	delete(activeJobs, activeJobKey{jobID: jobID, leaseToken: leaseToken})
	activeJobsMu.Unlock()
}

// pickLocalPreemptionVictim 从本容器真实占用 goroutine 槽位的同步任务句柄中挑选最低优先级可抢占任务；
// 显式排除 callbackMode=true 的异步回调任务（无论是否在 2xx 移交窗口内）并校验内存抢占标记，
// 从根源消除本地池满抢占与回调 2xx 移交的 TOCTOU 竞态，且不受多副本误配相同 JOBS_WORKER_ID 影响。
func pickLocalPreemptionVictim(maxPriority int) (victim *activeJobHandle, alreadyPreempting bool) {
	activeJobsMu.Lock()
	defer activeJobsMu.Unlock()
	for _, h := range activeJobs {
		if h.preempted.Load() {
			return nil, true
		}
		if !h.preemptible || h.callbackMode || h.canceled.Load() || h.priority >= maxPriority {
			continue
		}
		if victim == nil || h.priority < victim.priority || (h.priority == victim.priority && h.jobID < victim.jobID) {
			victim = h
		}
	}
	return victim, false
}

func signalLocalPreempt(jobID int64, expectedToken string) bool {
	activeJobsMu.Lock()
	var targets []*activeJobHandle
	if expectedToken != "" {
		if h := activeJobs[activeJobKey{jobID: jobID, leaseToken: expectedToken}]; h != nil {
			targets = append(targets, h)
		}
	} else {
		for k, h := range activeJobs {
			if k.jobID == jobID {
				targets = append(targets, h)
			}
		}
	}
	activeJobsMu.Unlock()
	if len(targets) == 0 {
		return false
	}
	for _, h := range targets {
		h.preempted.Store(true)
		h.cancel()
	}
	return true
}

func signalLocalCancel(jobID int64, expectedToken string) bool {
	activeJobsMu.Lock()
	var targets []*activeJobHandle
	if expectedToken != "" {
		if h := activeJobs[activeJobKey{jobID: jobID, leaseToken: expectedToken}]; h != nil {
			targets = append(targets, h)
		}
	} else {
		for k, h := range activeJobs {
			if k.jobID == jobID {
				targets = append(targets, h)
			}
		}
	}
	activeJobsMu.Unlock()
	if len(targets) == 0 {
		return false
	}
	for _, h := range targets {
		h.canceled.Store(true)
		h.cancel()
	}
	return true
}

// preemptionMonitorLoop 检测其他容器写入的抢占/取消信号，结合 lease_token 校验精准中止本容器对应协程。
func preemptionMonitorLoop(ctx context.Context) {
	ticker := time.NewTicker(preemptPollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			checkLocalPreemptionSignals(ctx)
		}
	}
}

func checkLocalPreemptionSignals(ctx context.Context) {
	activeJobsMu.Lock()
	snap := make([]activeJobKey, 0, len(activeJobs))
	idSet := make(map[int64]struct{}, len(activeJobs))
	ids := make([]int64, 0, len(activeJobs))
	for k := range activeJobs {
		snap = append(snap, k)
		if _, exists := idSet[k.jobID]; !exists {
			idSet[k.jobID] = struct{}{}
			ids = append(ids, k.jobID)
		}
	}
	activeJobsMu.Unlock()
	if len(ids) == 0 {
		return
	}
	var rows []Job
	if err := ormDB.WithContext(ctx).
		Select("id, status, preempt_requested_at, lease_token").
		Where("id IN ?", ids).
		Find(&rows).Error; err != nil {
		return
	}
	rowByID := make(map[int64]Job, len(rows))
	for _, r := range rows {
		rowByID[r.ID] = r
	}
	for _, k := range snap {
		r, ok := rowByID[k.jobID]
		if !ok {
			signalLocalCancel(k.jobID, k.leaseToken)
			continue
		}
		if r.Status == "canceled" {
			signalLocalCancel(k.jobID, k.leaseToken)
		} else if r.Status != "running" || (r.LeaseToken != "" && r.LeaseToken != k.leaseToken) {
			// 租约已过期被他节点接管或任务已离开 running，提前中止本节点旧协程节省出站 IO
			signalLocalCancel(k.jobID, k.leaseToken)
		} else if r.PreemptRequestedAt != nil && r.LeaseToken == k.leaseToken {
			signalLocalPreempt(k.jobID, k.leaseToken)
		}
	}
}

// ── Delivery Worker Pool ─────────────────────────────────────

// deliveryWorker 生产主循环：pollCtx 用于控制停止抢单，execCtx 供在途投递优雅排空。
func deliveryWorker(pollCtx, execCtx context.Context) {
	poll := workerPollInterval()
	for {
		select {
		case <-pollCtx.Done():
			return
		case <-time.After(poll):
		}
		if draining.Load() {
			return
		}
		if err := dispatchBatch(pollCtx, execCtx); err != nil && pollCtx.Err() == nil {
			log.Printf("worker: %v", err)
		}
	}
}

type claimedJob struct {
	job   Job
	runID int64
}

// dispatchBatch 非阻塞派发：回收过期租约 → 抢单（池满时仍执行只抢占检查）→ 同步预占槽位并异步投递。
func dispatchBatch(pollCtx, execCtx context.Context) error {
	reclaimExpiredRunning(pollCtx)

	freeSlots := workerMaxConcurrency() - int(activeCount.Load())
	if freeSlots < 0 {
		freeSlots = 0
	}

	claimed, err := claimNextJobs(pollCtx, freeSlots)
	// 即使后续频道出错，已抢占成功的任务必须立即派发，绝不丢弃导致空等租约超时
	for _, item := range claimed {
		item := item
		activeCount.Add(1)
		inFlightWG.Add(1)
		go func() {
			defer activeCount.Add(-1)
			defer inFlightWG.Done()
			executeClaimedJob(execCtx, item.job, item.runID)
		}()
	}
	return err
}

// deliverBatch 供单元测试同步确定性调用：抢单并等待本批全部执行结束。
func deliverBatch(ctx context.Context) error {
	reclaimExpiredRunning(ctx)

	freeSlots := workerMaxConcurrency() - int(activeCount.Load())
	if freeSlots < 0 {
		freeSlots = 0
	}

	claimed, err := claimNextJobs(ctx, freeSlots)
	var batchWG sync.WaitGroup
	for _, item := range claimed {
		item := item
		activeCount.Add(1)
		batchWG.Add(1)
		inFlightWG.Add(1)
		go func() {
			defer activeCount.Add(-1)
			defer batchWG.Done()
			defer inFlightWG.Done()
			executeClaimedJob(ctx, item.job, item.runID)
		}()
	}
	batchWG.Wait()
	return err
}

const unblockedConcurrencyKeySQL = "(concurrency_key = '' OR NOT EXISTS (SELECT 1 FROM jobs r WHERE r.status = 'running' AND r.tenant_id = jobs.tenant_id AND r.concurrency_key = jobs.concurrency_key))"

// discoverPendingChannels 发现当前有到期且未被 concurrency_key 阻塞的 pending 频道（按最高优先级降序）。
func discoverPendingChannels(ctx context.Context) ([]string, error) {
	type pendingChan struct {
		Channel     string
		MaxPriority int
	}
	var pendingChans []pendingChan
	now := time.Now()
	if err := ormDB.WithContext(ctx).Model(&Job{}).
		Select("channel, MAX(priority) AS max_priority").
		Where("status = ? AND run_at <= ? AND "+unblockedConcurrencyKeySQL, "pending", now).
		Group("channel").
		Scan(&pendingChans).Error; err != nil {
		return nil, err
	}
	sort.Slice(pendingChans, func(i, j int) bool {
		if pendingChans[i].MaxPriority != pendingChans[j].MaxPriority {
			return pendingChans[i].MaxPriority > pendingChans[j].MaxPriority
		}
		return pendingChans[i].Channel < pendingChans[j].Channel
	})
	ordered := make([]string, 0, len(pendingChans))
	for _, pc := range pendingChans {
		chName := strings.TrimSpace(pc.Channel)
		if chName == "" {
			chName = defaultChannelName
		}
		if workerHandlesChannel(chName) {
			ordered = append(ordered, chName)
		}
	}
	return ordered, nil
}

func loadChannelPolicyTx(tx *gorm.DB, chName string) (JobChannel, error) {
	var cfg JobChannel
	err := tx.Where("name = ?", chName).First(&cfg).Error
	if err == nil {
		return cfg, nil
	}
	if !errors.Is(err, gorm.ErrRecordNotFound) {
		return JobChannel{}, err
	}
	// 未显式建表的隐式频道继承默认数值配额，但不继承 default.Paused（避免暂停 default 误伤其他频道）
	var def JobChannel
	if dErr := tx.Where("name = ?", defaultChannelName).First(&def).Error; dErr == nil {
		def.Name = chName
		def.Paused = false
		return def, nil
	}
	return JobChannel{
		Name:               chName,
		MaxConcurrency:     defaultChannelMaxCon,
		DefaultTimeoutSec:  defaultTimeoutSec,
		DefaultMaxAttempts: defaultMaxAttempts,
		BackoffStrategy:    "exponential",
		BaseBackoffSec:     defaultBaseBackoff,
		Paused:             false,
	}, nil
}

func claimNextJobs(ctx context.Context, maxTotal int) ([]claimedJob, error) {
	orderedChans, err := discoverPendingChannels(ctx)
	if err != nil || len(orderedChans) == 0 {
		return nil, err
	}

	if maxTotal < 0 {
		maxTotal = 0
	}
	allClaimed := make([]claimedJob, 0, maxTotal)
	remaining := maxTotal
	preemptOnlyMode := maxTotal == 0
	localPreemptIssued := false
	owner := currentWorkerID()

	for _, chName := range orderedChans {
		if !preemptOnlyMode && remaining <= 0 {
			break
		}
		if preemptOnlyMode && localPreemptIssued {
			break
		}

		var claimedForChannel []claimedJob
		var preemptTargetID int64
		var preemptTargetTok string

		err := pform.Transaction(ctx, ormDB, func(tx *gorm.DB) error {
			now := time.Now()

			// 多容器下对同频道抢单加事务级 advisory lock，在锁内统一校验 paused / max_concurrency / rate_limit
			if ormDB.Dialector.Name() == "postgres" {
				if err := tx.Exec("SELECT pg_advisory_xact_lock(hashtext(?))", "svc_jobs_chan:"+chName).Error; err != nil {
					return err
				}
			}

			cfg, err := loadChannelPolicyTx(tx, chName)
			if err != nil {
				return err
			}
			if cfg.Paused {
				return nil
			}
			chCap := cfg.MaxConcurrency
			if chCap <= 0 {
				chCap = defaultChannelMaxCon
			}

			// 锁内精确校验频道每分钟限流（rate_limit_per_min）
			rateSlots := remaining
			if cfg.RateLimitPerMin > 0 {
				var recentRuns int64
				if err := tx.Model(&JobRun{}).
					Where("channel = ? AND started_at >= ?", chName, now.Add(-time.Minute)).
					Count(&recentRuns).Error; err != nil {
					return err
				}
				rateSlots = cfg.RateLimitPerMin - int(recentRuns)
				if rateSlots <= 0 {
					return nil
				}
			}

			var runningCount int64
			if err := tx.Model(&Job{}).
				Where("channel = ? AND status = ?", chName, "running").
				Count(&runningCount).Error; err != nil {
				return err
			}

			chFree := chCap - int(runningCount)
			// 频道满载或本容器执行池已满（remaining==0）时，触发协作式抢占检查（绝不因池满饿死高优任务）
			if chFree <= 0 || remaining <= 0 {
				var bestWaiter Job
				if err := tx.Model(&Job{}).
					Where("channel = ? AND status = ? AND run_at <= ? AND "+unblockedConcurrencyKeySQL, chName, "pending", now).
					Order("priority DESC, run_at ASC, id ASC").
					First(&bestWaiter).Error; err != nil {
					if pform.IsNotFound(err) {
						return nil
					}
					return err
				}

				if chFree <= 0 {
					// 频道级并发满载：防抢占风暴，本频道已有任务处于让出中时不再重复打标
					var alreadyPreempting int64
					if err := tx.Model(&Job{}).
						Where("channel = ? AND status = ? AND preempt_requested_at IS NOT NULL", chName, "running").
						Count(&alreadyPreempting).Error; err != nil {
						return err
					}
					if alreadyPreempting > 0 {
						return nil
					}
					var victim Job
					if err := tx.Model(&Job{}).
						Where("channel = ? AND status = ? AND preemptible = ? AND priority < ? AND preempt_requested_at IS NULL",
							chName, "running", true, bestWaiter.Priority).
						Order("priority ASC, started_at ASC, id ASC").
						First(&victim).Error; err == nil {
						res := tx.Model(&Job{}).
							Where("id = ? AND status = ? AND lease_token = ? AND preempt_requested_at IS NULL",
								victim.ID, "running", victim.LeaseToken).
							Updates(map[string]any{"preempt_requested_at": now})
						if res.Error != nil {
							return res.Error
						}
						if res.RowsAffected > 0 {
							preemptTargetID = victim.ID
							preemptTargetTok = victim.LeaseToken
						}
					}
					return nil
				}

				// 本地执行池满载（chFree > 0 && remaining == 0）：仅从本容器内存 activeJobs 真实占槽的同步任务中选受害者，
				// 双重条件（内存 !callbackMode + SQL callback_mode=false）从根源杜绝与 2xx 移交之间的 TOCTOU 竞态。
				localVictim, localBusy := pickLocalPreemptionVictim(bestWaiter.Priority)
				if localBusy || localVictim == nil {
					return nil
				}
				res := tx.Model(&Job{}).
					Where("id = ? AND status = ? AND callback_mode = ? AND lease_token = ? AND preempt_requested_at IS NULL",
						localVictim.jobID, "running", false, localVictim.leaseToken).
					Updates(map[string]any{"preempt_requested_at": now})
				if res.Error != nil {
					return res.Error
				}
				if res.RowsAffected > 0 {
					preemptTargetID = localVictim.jobID
					preemptTargetTok = localVictim.leaseToken
				}
				return nil
			}

			limit := chFree
			if limit > remaining {
				limit = remaining
			}
			if limit > rateSlots {
				limit = rateSlots
			}
			if limit > 10 {
				limit = 10
			}

			// SQL 层直接通过 NOT EXISTS 排除运行中的同租户同 concurrency_key，彻底消除同键积压导致的队头阻塞
			fetchLimit := limit * 3
			if fetchLimit > 30 {
				fetchLimit = 30
			}
			var candidates []Job
			q := tx.Model(&Job{}).
				Where("channel = ? AND status = ? AND run_at <= ? AND "+unblockedConcurrencyKeySQL, chName, "pending", now).
				Order("priority DESC, run_at ASC, id ASC").
				Limit(fetchLimit)
			if ormDB.Dialector.Name() == "postgres" {
				q = q.Clauses(clause.Locking{Strength: "UPDATE", Options: "SKIP LOCKED"})
			}
			if err := q.Find(&candidates).Error; err != nil {
				return err
			}

			busyKey := make(map[string]bool)
			for idx, j := range candidates {
				if len(claimedForChannel) >= limit {
					break
				}
				if j.ConcurrencyKey != "" {
					ck := fmt.Sprintf("%d:%s", j.TenantID, j.ConcurrencyKey)
					if busyKey[ck] {
						continue
					}
				}

				timeoutSec := j.TimeoutSec
				if timeoutSec <= 0 {
					timeoutSec = cfg.DefaultTimeoutSec
				}
				leaseTTL := workerLeaseTTL
				if minLease := time.Duration(timeoutSec)*time.Second + 30*time.Second; minLease > leaseTTL {
					leaseTTL = minLease
				}
				leaseUntil := now.Add(leaseTTL)
				leaseToken := randomHex(16)

				// 用 SavePoint 包裹单条抢占：若跨频道并发触碰 jobs_concurrency_running_uniq 唯一索引冲突，
				// 仅回滚本候选行并跳过，绝不中断整批抢单或导致 PG 25P02 事务中止。
				sp := fmt.Sprintf("sp_claim_%d", idx)
				if err := tx.SavePoint(sp).Error; err != nil {
					return err
				}

				run := &JobRun{
					JobID:     j.ID,
					TenantID:  j.TenantID,
					Channel:   chName,
					Attempt:   j.Attempts + 1,
					WorkerID:  owner,
					Status:    "running",
					StartedAt: now,
				}
				if err := tx.Create(run).Error; err != nil {
					_ = tx.RollbackTo(sp).Error
					return err
				}

				// 同时推进 lease_until 与 run_at = leaseUntil：保证蓝绿混跑期旧版 v0.1 worker
				// （以 run_at <= now 判租约超时）绝不会误回收新版正在执行的任务！
				res := tx.Model(&Job{}).
					Where("id = ? AND status = ?", j.ID, "pending").
					Updates(map[string]any{
						"status":               "running",
						"run_at":               leaseUntil,
						"lease_owner":          owner,
						"lease_token":          leaseToken,
						"lease_until":          leaseUntil,
						"started_at":           now,
						"preempt_requested_at": nil,
						"active_run_id":        run.ID,
					})
				if res.Error != nil {
					_ = tx.RollbackTo(sp).Error
					if j.ConcurrencyKey != "" && isUniqueConstraintErr(res.Error) {
						busyKey[fmt.Sprintf("%d:%s", j.TenantID, j.ConcurrencyKey)] = true
						continue
					}
					return res.Error
				}
				if res.RowsAffected == 0 {
					_ = tx.RollbackTo(sp).Error
					continue
				}
				if j.ConcurrencyKey != "" {
					busyKey[fmt.Sprintf("%d:%s", j.TenantID, j.ConcurrencyKey)] = true
				}

				j.Status = "running"
				j.Channel = chName
				j.TimeoutSec = timeoutSec
				j.LeaseOwner = owner
				j.LeaseToken = leaseToken
				j.LeaseUntil = &leaseUntil
				j.StartedAt = &now
				j.ActiveRunID = run.ID
				claimedForChannel = append(claimedForChannel, claimedJob{job: j, runID: run.ID})
			}
			return nil
		})
		if err != nil {
			return allClaimed, err
		}
		if preemptTargetID > 0 {
			signalLocalPreempt(preemptTargetID, preemptTargetTok)
			localPreemptIssued = true
		}
		allClaimed = append(allClaimed, claimedForChannel...)
		remaining -= len(claimedForChannel)
	}
	return allClaimed, nil
}

func isUniqueConstraintErr(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "unique constraint") ||
		strings.Contains(msg, "duplicate key value") ||
		strings.Contains(msg, "sqlstate 23505")
}

func executeClaimedJob(parentCtx context.Context, j Job, runID int64) {
	timeoutSec := j.TimeoutSec
	if timeoutSec <= 0 {
		timeoutSec = defaultTimeoutSec
	}
	execCtx, cancel := context.WithTimeout(parentCtx, time.Duration(timeoutSec)*time.Second)
	handle := &activeJobHandle{
		jobID:        j.ID,
		runID:        runID,
		channel:      j.effectiveChannel(),
		priority:     j.Priority,
		preemptible:  j.Preemptible,
		callbackMode: j.CallbackMode,
		leaseToken:   j.LeaseToken,
		cancel:       cancel,
	}
	registerActiveJob(handle)
	defer func() {
		cancel()
		unregisterActiveJob(j.ID, j.LeaseToken)
	}()

	start := time.Now()
	httpStatus, snippet, derr := deliver(execCtx, j)
	finishedAt := time.Now()
	durationMs := finishedAt.Sub(start).Milliseconds()

	// 1. 管理员主动取消 running 任务（终态）
	if handle.canceled.Load() {
		finishJobRun(runID, "canceled", httpStatus, durationMs, snippet, "canceled by operator", finishedAt)
		return
	}

	// 2. 投递成功优先于协作抢占（避免已成功送达 2xx 的副作用因同毫秒抢占信号被重放）
	if derr == nil {
		// 仅显式开启 callbackMode=true 时才进入长任务异步回调等待态（完全兼容 v0.1 任意 2xx/202 => done 契约）
		// 使用 CASE WHEN 仅在当前 lease_until 更短时推进，绝不缩回下游在 2xx 前已提前通过 /heartbeat 续出的长租约
		if j.CallbackMode && httpStatus >= 200 && httpStatus < 300 {
			extLease := finishedAt.Add(workerLeaseTTL)
			_ = pform.Transaction(context.Background(), ormDB, func(tx *gorm.DB) error {
				res := tx.Model(&Job{}).
					Where("id = ? AND status = ? AND lease_token = ? AND (lease_until IS NULL OR lease_until > ?)",
						j.ID, "running", j.LeaseToken, finishedAt).
					Updates(map[string]any{
						"lease_until": gorm.Expr("CASE WHEN lease_until IS NULL OR lease_until < ? THEN ? ELSE lease_until END", extLease, extLease),
						"run_at":      gorm.Expr("CASE WHEN run_at < ? THEN ? ELSE run_at END", extLease, extLease),
					})
				if res.Error != nil || res.RowsAffected == 0 {
					return res.Error
				}
				return tx.Model(&JobRun{}).
					Where("id = ? AND status = ?", runID, "running").
					Updates(map[string]any{
						"http_status":      httpStatus,
						"response_snippet": sanitizeUTF8Clip(snippet, maxResponseSnippetByte),
					}).Error
			})
			return
		}

		_ = pform.Transaction(context.Background(), ormDB, func(tx *gorm.DB) error {
			res := tx.Model(&Job{}).
				Where("id = ? AND status = ? AND lease_token = ? AND (lease_until IS NULL OR lease_until > ?)",
					j.ID, "running", j.LeaseToken, finishedAt).
				Updates(map[string]any{
					"status":               "done",
					"done_at":              finishedAt,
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
			return finishJobRunTx(tx, runID, "done", httpStatus, durationMs, snippet, "", finishedAt)
		})
		return
	}

	// 3. 协作式抢占：不消耗重试次数，无损退回 pending 且 run_at=finishedAt 立即可重排
	if handle.preempted.Load() {
		_ = pform.Transaction(context.Background(), ormDB, func(tx *gorm.DB) error {
			res := tx.Model(&Job{}).
				Where("id = ? AND status = ? AND lease_token = ?", j.ID, "running", j.LeaseToken).
				Updates(map[string]any{
					"status":               "pending",
					"run_at":               finishedAt,
					"lease_owner":          "",
					"lease_token":          "",
					"lease_until":          nil,
					"preempt_requested_at": nil,
					"active_run_id":        0,
					"last_error":           "preempted by higher-priority job",
				})
			if res.Error != nil || res.RowsAffected == 0 {
				return res.Error
			}
			return finishJobRunTx(tx, runID, "preempted", httpStatus, durationMs, snippet, "preempted by higher-priority job", finishedAt)
		})
		return
	}

	// 4. 投递失败或超时 → 按策略退避重试或进死信队列 (dead)
	runStatus := "failed"
	if errors.Is(derr, context.DeadlineExceeded) || errors.Is(execCtx.Err(), context.DeadlineExceeded) {
		runStatus = "timeout"
	}
	applyJobFailure(context.Background(), j, runID, runStatus, httpStatus, durationMs, snippet, derr.Error(), finishedAt)
}

func applyJobFailure(ctx context.Context, j Job, runID int64, runStatus string, httpStatus int, durationMs int64, snippet, errMsg string, finishedAt time.Time) bool {
	nextAttempts := j.Attempts + 1
	maxAtt := j.MaxAttempts
	if maxAtt <= 0 {
		maxAtt = defaultMaxAttempts
	}
	cleanErr := sanitizeUTF8Clip(errMsg, 1024)
	var updates map[string]any
	if nextAttempts >= maxAtt {
		updates = map[string]any{
			"status":               "dead",
			"attempts":             nextAttempts,
			"last_error":           cleanErr,
			"lease_owner":          "",
			"lease_token":          "",
			"lease_until":          nil,
			"preempt_requested_at": nil,
			"active_run_id":        0,
		}
	} else {
		backoff := computeBackoff(j.BackoffStrategy, j.BaseBackoffSec, nextAttempts)
		updates = map[string]any{
			"status":               "pending",
			"attempts":             nextAttempts,
			"last_error":           cleanErr,
			"run_at":               finishedAt.Add(backoff),
			"lease_owner":          "",
			"lease_token":          "",
			"lease_until":          nil,
			"preempt_requested_at": nil,
			"active_run_id":        0,
		}
	}
	applied := false
	txErr := pform.Transaction(ctx, ormDB, func(tx *gorm.DB) error {
		q := tx.Model(&Job{}).Where("id = ? AND status = ?", j.ID, "running")
		if j.LeaseToken != "" {
			q = q.Where("lease_token = ? AND (lease_until IS NULL OR lease_until > ?)", j.LeaseToken, finishedAt)
		}
		res := q.Updates(updates)
		if res.Error != nil || res.RowsAffected == 0 {
			return res.Error
		}
		if runID > 0 {
			if err := finishJobRunTx(tx, runID, runStatus, httpStatus, durationMs, snippet, cleanErr, finishedAt); err != nil {
				return err
			}
		}
		applied = true
		return nil
	})
	if txErr != nil {
		return false
	}
	return applied
}

func finishJobRun(runID int64, status string, httpStatus int, durationMs int64, snippet, errMsg string, finishedAt time.Time) {
	if runID <= 0 || ormDB == nil {
		return
	}
	_ = finishJobRunTx(ormDB.WithContext(context.Background()), runID, status, httpStatus, durationMs, snippet, errMsg, finishedAt)
}

func finishJobRunTx(tx *gorm.DB, runID int64, status string, httpStatus int, durationMs int64, snippet, errMsg string, finishedAt time.Time) error {
	if runID <= 0 || tx == nil {
		return nil
	}
	return tx.Model(&JobRun{}).
		Where("id = ? AND status = ?", runID, "running").
		Updates(map[string]any{
			"status":           status,
			"http_status":      httpStatus,
			"duration_ms":      durationMs,
			"response_snippet": sanitizeUTF8Clip(snippet, maxResponseSnippetByte),
			"error":            sanitizeUTF8Clip(errMsg, 1024),
			"finished_at":      finishedAt,
		}).Error
}

// reclaimExpiredRunning 回收因节点宕机/重启导致租约超时的 running 任务（兼容旧行 lease_until IS NULL）。
func reclaimExpiredRunning(ctx context.Context) {
	_ = pform.Transaction(ctx, ormDB, func(tx *gorm.DB) error {
		now := time.Now()
		q := tx.Model(&Job{}).
			Where("status = ? AND ((lease_until IS NOT NULL AND lease_until <= ?) OR (lease_until IS NULL AND run_at <= ?))", "running", now, now).
			Order("id ASC").
			Limit(20)
		if ormDB.Dialector.Name() == "postgres" {
			q = q.Clauses(clause.Locking{Strength: "UPDATE", Options: "SKIP LOCKED"})
		}
		var stale []Job
		if err := q.Find(&stale).Error; err != nil || len(stale) == 0 {
			return err
		}
		for _, j := range stale {
			nextAttempts := j.Attempts + 1
			maxAtt := j.MaxAttempts
			if maxAtt <= 0 {
				maxAtt = defaultMaxAttempts
			}
			var updates map[string]any
			if nextAttempts >= maxAtt {
				updates = map[string]any{
					"status":               "dead",
					"attempts":             nextAttempts,
					"last_error":           "worker lease expired",
					"lease_owner":          "",
					"lease_token":          "",
					"lease_until":          nil,
					"preempt_requested_at": nil,
					"active_run_id":        0,
				}
			} else {
				backoff := computeBackoff(j.BackoffStrategy, j.BaseBackoffSec, nextAttempts)
				updates = map[string]any{
					"status":               "pending",
					"attempts":             nextAttempts,
					"last_error":           "worker lease expired",
					"run_at":               now.Add(backoff),
					"lease_owner":          "",
					"lease_token":          "",
					"lease_until":          nil,
					"preempt_requested_at": nil,
					"active_run_id":        0,
				}
			}
			if err := tx.Model(&Job{}).Where("id = ? AND status = ?", j.ID, "running").Updates(updates).Error; err != nil {
				return err
			}
			rq := tx.Model(&JobRun{}).Where("status = ?", "running")
			if j.ActiveRunID > 0 {
				rq = rq.Where("id = ?", j.ActiveRunID)
			} else {
				rq = rq.Where("job_id = ?", j.ID)
			}
			if err := rq.Updates(map[string]any{
				"status":      "lease_expired",
				"error":       "worker lease expired",
				"finished_at": now,
			}).Error; err != nil {
				return err
			}
		}
		return nil
	})
}

// deliver POST job.webhook。service token 与 lease token 只附给平台内服务名（svc-* / auth），
// 外网回调不带凭据且内部客户端禁用重定向——防止任何 SSRF 或凭据泄漏（审计 H1）。
func deliver(ctx context.Context, j Job) (int, string, error) {
	if err := validateWebhook(j.Webhook); err != nil {
		return 0, "", err
	}
	body, _ := json.Marshal(map[string]any{
		"jobId":        j.ID,
		"type":         j.Type,
		"channel":      j.effectiveChannel(),
		"priority":     j.Priority,
		"attempt":      j.Attempts + 1,
		"maxAttempts":  j.MaxAttempts,
		"payload":      j.Payload,
		"callbackMode": j.CallbackMode,
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, j.Webhook, bytes.NewReader(body))
	if err != nil {
		return 0, "", err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-PF-Job-Id", strconv.FormatInt(j.ID, 10))
	req.Header.Set("X-PF-Job-Channel", j.effectiveChannel())
	req.Header.Set("X-PF-Job-Attempt", strconv.Itoa(j.Attempts+1))
	if j.LeaseToken != "" && platformWebhook(j.Webhook) {
		req.Header.Set("X-PF-Job-Lease-Token", j.LeaseToken)
	}
	if strings.TrimSpace(j.HeadersJSON) != "" && j.HeadersJSON != "{}" {
		var hdrs map[string]string
		if json.Unmarshal([]byte(j.HeadersJSON), &hdrs) == nil {
			for k, v := range hdrs {
				if isReservedHeaderName(strings.ToLower(k)) {
					continue
				}
				req.Header.Set(k, v)
			}
		}
	}

	cli := webhookClient
	if platformWebhook(j.Webhook) {
		if tok, terr := serviceToken(ctx); terr == nil && tok != "" {
			req.Header.Set("Authorization", "Bearer "+tok)
		}
		if cli == defaultSafeWebhookClient {
			cli = internalWebhookClient
		}
	}

	resp, err := cli.Do(req)
	if err != nil {
		return 0, "", err
	}
	defer resp.Body.Close()
	rawResp, _ := io.ReadAll(io.LimitReader(resp.Body, maxResponseSnippetByte))
	snippet := sanitizeUTF8Clip(strings.TrimSpace(string(rawResp)), maxResponseSnippetByte)
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return resp.StatusCode, snippet, fmt.Errorf("webhook status %d", resp.StatusCode)
	}
	return resp.StatusCode, snippet, nil
}

// serviceToken client_credentials 换取并缓存（4 分钟），响应上游 ctx 取消避免阻塞优雅停机。
func serviceToken(ctx context.Context) (string, error) {
	clientID := os.Getenv("JOBS_CLIENT_ID")
	tokenMu.Lock()
	defer tokenMu.Unlock()
	if clientID == "" {
		if !devTokenLogged {
			log.Println("JOBS_CLIENT_ID unset: delivering webhooks without Authorization (dev degradation)")
			devTokenLogged = true
		}
		return "", nil
	}
	if tokenVal != "" && time.Now().Before(tokenExp) {
		return tokenVal, nil
	}
	authURL := envOr("AUTH_URL", "http://auth:8080")
	reqPayload, _ := json.Marshal(map[string]string{
		"clientId":     clientID,
		"clientSecret": os.Getenv("JOBS_CLIENT_SECRET"),
	})
	reqCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, authURL+"/auth/service-token", bytes.NewReader(reqPayload))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := internalWebhookClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	var out struct {
		AccessToken string `json:"accessToken"`
	}
	if json.Unmarshal(raw, &out) != nil || out.AccessToken == "" {
		return "", fmt.Errorf("service-token failed: %s", string(raw))
	}
	tokenVal = out.AccessToken
	tokenExp = time.Now().Add(4 * time.Minute) // service TTL is 5min
	return tokenVal, nil
}

// ── Enhanced Distributed Cron Scheduler ──────────────────────

func schedulerWorker(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(schedulerInterval):
		}
		if draining.Load() {
			return
		}
		if err := runSchedules(ctx); err != nil && ctx.Err() == nil {
			log.Printf("scheduler: %v", err)
		}
	}
}

// applyScheduleOverlapTx 在事务内统一执行 overlap 策略（allow/skip/replace）；
// replace 策略加锁后单语句原子终态取消 pending+running，杜绝失败退回 pending 逃逸竞态。
func applyScheduleOverlapTx(ctx context.Context, tx *gorm.DB, s Schedule, now time.Time) (skip bool, canceledRunning []Job, err error) {
	overlap := strings.ToLower(strings.TrimSpace(s.OverlapPolicy))
	if overlap == "" {
		overlap = "skip"
	}
	if ormDB.Dialector.Name() == "postgres" {
		if err := tx.WithContext(ctx).Exec("SELECT pg_advisory_xact_lock(hashtext(?))", fmt.Sprintf("svc_jobs_sched:%d", s.ID)).Error; err != nil {
			return false, nil, err
		}
	}
	switch overlap {
	case "allow":
		return false, nil, nil
	case "skip":
		var activeCnt int64
		if err := tx.WithContext(ctx).Model(&Job{}).
			Where("schedule_id = ? AND status IN ?", s.ID, []string{"pending", "running"}).
			Count(&activeCnt).Error; err != nil {
			return false, nil, err
		}
		return activeCnt > 0, nil, nil
	case "replace":
		var activeJobs []Job
		aq := tx.WithContext(ctx).Model(&Job{}).
			Select("id, status, lease_token, active_run_id").
			Where("schedule_id = ? AND status IN ?", s.ID, []string{"pending", "running"})
		if ormDB.Dialector.Name() == "postgres" {
			aq = aq.Clauses(clause.Locking{Strength: "UPDATE"})
		}
		if err := aq.Find(&activeJobs).Error; err != nil {
			return false, nil, err
		}
		if len(activeJobs) == 0 {
			return false, nil, nil
		}
		allIDs := make([]int64, 0, len(activeJobs))
		runIDs := make([]int64, 0, len(activeJobs))
		for _, aj := range activeJobs {
			allIDs = append(allIDs, aj.ID)
			if aj.Status == "running" {
				canceledRunning = append(canceledRunning, aj)
				if aj.ActiveRunID > 0 {
					runIDs = append(runIDs, aj.ActiveRunID)
				}
			}
		}
		if err := tx.WithContext(ctx).Model(&Job{}).
			Where("id IN ? AND status IN ?", allIDs, []string{"pending", "running"}).
			Updates(map[string]any{
				"status":               "canceled",
				"last_error":           "replaced by newer schedule run",
				"lease_owner":          "",
				"lease_token":          "",
				"lease_until":          nil,
				"preempt_requested_at": nil,
				"active_run_id":        0,
			}).Error; err != nil {
			return false, nil, err
		}
		if len(runIDs) > 0 {
			if err := tx.WithContext(ctx).Model(&JobRun{}).
				Where("id IN ? AND status = ?", runIDs, "running").
				Updates(map[string]any{
					"status":      "canceled",
					"error":       "replaced by newer schedule run",
					"finished_at": now,
				}).Error; err != nil {
				return false, nil, err
			}
		}
		return false, canceledRunning, nil
	default:
		return false, nil, nil
	}
}

func runSchedules(ctx context.Context) error {
	scheds, err := schedRepo.All(ctx, func(q *gorm.DB) *gorm.DB {
		return q.Where("enabled = ?", true)
	})
	if err != nil {
		return err
	}

	now := time.Now()
	for _, s := range scheds {
		if s.PausedUntil != nil && now.Before(*s.PausedUntil) {
			continue
		}
		schedule, perr := cron.ParseStandard(s.Cron)
		if perr != nil {
			log.Printf("scheduler: schedule %q invalid cron %q: %v", s.Name, s.Cron, perr)
			continue
		}
		_, loc, tzErr := validateTimezone(s.Timezone)
		if tzErr != nil {
			loc = time.UTC
		}
		base := s.CreatedAt
		if s.LastRunAt != nil && !s.LastRunAt.IsZero() {
			base = *s.LastRunAt
		}
		dueAt := schedule.Next(base.In(loc))
		if dueAt.IsZero() || dueAt.After(now) {
			continue
		}
		if err := validateWebhook(s.Webhook); err != nil {
			log.Printf("scheduler: schedule %q webhook rejected: %v", s.Name, err)
			continue
		}

		var canceledRunning []Job
		// 单计划独立短事务 + 行级 SKIP LOCKED：单条计划错误仅记录日志，不阻断同轮其他计划
		txErr := pform.Transaction(ctx, ormDB, func(tx *gorm.DB) error {
			var locked Schedule
			q := tx.Model(&Schedule{}).Where("id = ? AND enabled = ?", s.ID, true)
			if ormDB.Dialector.Name() == "postgres" {
				q = q.Clauses(clause.Locking{Strength: "UPDATE", Options: "SKIP LOCKED"})
			}
			if err := q.First(&locked).Error; err != nil {
				if pform.IsNotFound(err) {
					return nil
				}
				return err
			}
			if locked.PausedUntil != nil && now.Before(*locked.PausedUntil) {
				return nil
			}
			lockedBase := locked.CreatedAt
			if locked.LastRunAt != nil && !locked.LastRunAt.IsZero() {
				lockedBase = *locked.LastRunAt
			}
			lockedDue := schedule.Next(lockedBase.In(loc))
			if lockedDue.IsZero() || lockedDue.After(now) {
				return nil
			}
			nextRun := schedule.Next(now.In(loc))
			var nextRunPtr *time.Time
			if !nextRun.IsZero() {
				nextRunPtr = &nextRun
			}

			// Misfire 策略：skip 跳过已错过超过 60s 的历史窗口，防止服务重启后调度风暴
			if locked.MisfirePolicy == "skip" && now.Sub(lockedDue) > time.Minute {
				return schedRepo.WithTx(tx).Updates(ctx, locked.ID, map[string]any{
					"last_run_at": now,
					"next_run_at": nextRunPtr,
				})
			}

			skip, canceled, ovErr := applyScheduleOverlapTx(ctx, tx, locked, now)
			if ovErr != nil {
				return ovErr
			}
			canceledRunning = canceled
			if skip {
				return schedRepo.WithTx(tx).Updates(ctx, locked.ID, map[string]any{
					"last_run_at": now,
					"next_run_at": nextRunPtr,
				})
			}

			newJob := buildJobFromSchedule(locked, now, "schedule:"+locked.Name)
			if err := jobRepo.WithTx(tx).Create(ctx, newJob); err != nil {
				return err
			}
			return schedRepo.WithTx(tx).Updates(ctx, locked.ID, map[string]any{
				"last_run_at": now,
				"next_run_at": nextRunPtr,
			})
		})
		if txErr != nil {
			log.Printf("scheduler: schedule %q tick failed: %v", s.Name, txErr)
			continue
		}
		for _, cj := range canceledRunning {
			signalLocalCancel(cj.ID, cj.LeaseToken)
		}
	}
	return nil
}

func buildJobFromSchedule(s Schedule, runAt time.Time, createdBy string) *Job {
	ch := strings.TrimSpace(s.Channel)
	if ch == "" {
		ch = defaultChannelName
	}
	maxAtt := s.MaxAttempts
	if maxAtt <= 0 {
		maxAtt = defaultMaxAttempts
	}
	timeout := s.TimeoutSec
	if timeout <= 0 {
		timeout = defaultTimeoutSec
	}
	bs := strings.TrimSpace(s.BackoffStrategy)
	if bs == "" {
		bs = "exponential"
	}
	baseB := s.BaseBackoffSec
	if baseB <= 0 {
		baseB = defaultBaseBackoff
	}
	return &Job{
		Type:            s.Type,
		Channel:         ch,
		Priority:        s.Priority,
		Payload:         s.Payload,
		Webhook:         s.Webhook,
		Status:          "pending",
		MaxAttempts:     maxAtt,
		TimeoutSec:      timeout,
		BackoffStrategy: bs,
		BaseBackoffSec:  baseB,
		RunAt:           runAt,
		CreatedBy:       createdBy,
		TenantID:        s.TenantID,
		ScheduleID:      s.ID,
		HeadersJSON:     "{}",
	}
}
