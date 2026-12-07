// jobs 投递 worker（多机多副本安全）：
//   1. 两段式抢单出队（Claim-then-Deliver）：短事务通过 FOR UPDATE SKIP LOCKED 抢占任务并置为 running + 2min 租约后立即提交，
//      绝不在持数据库锁/连接期间执行 10s 外部 HTTP Webhook；若某台副本中途宕机，租约到期后由其他副本自动回收重试。
//   2. cron 调度 worker：每 30s 扫描 enabled 计划，在单行锁（FOR UPDATE SKIP LOCKED）保护下二次校验 last_run_at，
//      确保多机多副本同时运行时同一时间窗口绝不重复派生任务。
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"sync"
	"time"

	"github.com/platfarmai/sdk/go/pfnet"
	"github.com/platfarmai/sdk/go/pform"
	"github.com/robfig/cron/v3"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const (
	pollInterval      = 5 * time.Second
	schedulerInterval = 30 * time.Second
	workerLeaseTTL    = 2 * time.Minute
)

var (
	defaultSafeWebhookClient = pfnet.NewSafeExternalClient(10 * time.Second)
	webhookClient            = defaultSafeWebhookClient
	internalWebhookClient    = &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{Proxy: nil}}

	tokenMu        sync.Mutex
	tokenVal       string
	tokenExp       time.Time
	devTokenLogged bool
)

func deliveryWorker(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(pollInterval):
		}
		if err := deliverBatch(ctx); err != nil && ctx.Err() == nil {
			log.Printf("worker: %v", err)
		}
	}
}

func deliverBatch(ctx context.Context) error {
	reclaimExpiredRunning(ctx)

	var claimed []Job
	err := pform.Transaction(ctx, ormDB, func(tx *gorm.DB) error {
		now := time.Now()
		q := tx.Model(&Job{}).
			Where("status = ? AND run_at <= ?", "pending", now).
			Order("id ASC").
			Limit(10)
		if ormDB.Dialector.Name() == "postgres" {
			q = q.Clauses(clause.Locking{Strength: "UPDATE", Options: "SKIP LOCKED"})
		}
		if err := q.Find(&claimed).Error; err != nil {
			return err
		}
		if len(claimed) == 0 {
			return nil
		}
		ids := make([]int64, len(claimed))
		for i, j := range claimed {
			ids[i] = j.ID
		}
		leaseUntil := now.Add(workerLeaseTTL)
		return tx.Model(&Job{}).Where("id IN ?", ids).Updates(map[string]any{
			"status": "running",
			"run_at": leaseUntil,
		}).Error
	})
	if err != nil || len(claimed) == 0 {
		return err
	}

	// 事务外执行网络 IO，不占用数据库连接池与行锁
	for _, j := range claimed {
		derr := deliver(ctx, j.ID, j.Type, j.Payload, j.Webhook)
		finishedAt := time.Now()
		if derr == nil {
			_ = ormDB.WithContext(ctx).Model(&Job{}).
				Where("id = ? AND status = ?", j.ID, "running").
				Updates(map[string]any{
					"status":     "done",
					"done_at":    finishedAt,
					"last_error": "",
				}).Error
		} else if j.Attempts+1 >= j.MaxAttempts {
			_ = ormDB.WithContext(ctx).Model(&Job{}).
				Where("id = ? AND status = ?", j.ID, "running").
				Updates(map[string]any{
					"status":     "dead",
					"attempts":   j.Attempts + 1,
					"last_error": derr.Error(),
				}).Error
		} else {
			backoff := time.Duration(1<<uint(j.Attempts+1)) * time.Minute
			_ = ormDB.WithContext(ctx).Model(&Job{}).
				Where("id = ? AND status = ?", j.ID, "running").
				Updates(map[string]any{
					"status":     "pending",
					"attempts":   j.Attempts + 1,
					"last_error": derr.Error(),
					"run_at":     finishedAt.Add(backoff),
				}).Error
		}
	}
	return nil
}

// reclaimExpiredRunning 回收因节点宕机/重启导致租约超时的 running 任务。
func reclaimExpiredRunning(ctx context.Context) {
	_ = pform.Transaction(ctx, ormDB, func(tx *gorm.DB) error {
		now := time.Now()
		q := tx.Model(&Job{}).
			Where("status = ? AND run_at <= ?", "running", now).
			Order("id ASC").
			Limit(10)
		if ormDB.Dialector.Name() == "postgres" {
			q = q.Clauses(clause.Locking{Strength: "UPDATE", Options: "SKIP LOCKED"})
		}
		var stale []Job
		if err := q.Find(&stale).Error; err != nil || len(stale) == 0 {
			return err
		}
		txJobs := jobRepo.WithTx(tx)
		for _, j := range stale {
			if j.Attempts+1 >= j.MaxAttempts {
				if err := txJobs.Updates(ctx, j.ID, map[string]any{
					"status":     "dead",
					"attempts":   j.Attempts + 1,
					"last_error": "worker lease expired",
				}); err != nil {
					return err
				}
			} else {
				backoff := time.Duration(1<<uint(j.Attempts+1)) * time.Minute
				if err := txJobs.Updates(ctx, j.ID, map[string]any{
					"status":     "pending",
					"attempts":   j.Attempts + 1,
					"last_error": "worker lease expired",
					"run_at":     now.Add(backoff),
				}); err != nil {
					return err
				}
			}
		}
		return nil
	})
}

// deliver POST job.webhook。service token 只附给平台内服务名（svc-* / auth），
// 外网回调不带凭据——否则任意 webhook 会把平台身份带出 core-net（审计 H1）。
func deliver(ctx context.Context, id int64, jobType, payload, webhook string) error {
	if err := validateWebhook(webhook); err != nil {
		return err
	}
	body, _ := json.Marshal(map[string]any{"jobId": id, "type": jobType, "payload": payload})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, webhook, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	cli := webhookClient
	if platformWebhook(webhook) {
		if tok, terr := serviceToken(); terr == nil && tok != "" {
			req.Header.Set("Authorization", "Bearer "+tok)
		}
		if cli == defaultSafeWebhookClient {
			cli = internalWebhookClient
		}
	}
	resp, err := cli.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("webhook status %d", resp.StatusCode)
	}
	return nil
}

// serviceToken client_credentials 换取并缓存（4 分钟）。JOBS_CLIENT_ID 未配置 = dev 降级：返回空、不带鉴权。
func serviceToken() (string, error) {
	clientID := os.Getenv("JOBS_CLIENT_ID")
	if clientID == "" {
		if !devTokenLogged {
			log.Println("JOBS_CLIENT_ID unset: delivering webhooks without Authorization (dev degradation)")
			devTokenLogged = true
		}
		return "", nil
	}
	tokenMu.Lock()
	defer tokenMu.Unlock()
	if tokenVal != "" && time.Now().Before(tokenExp) {
		return tokenVal, nil
	}
	authURL := envOr("AUTH_URL", "http://auth:8080")
	body := `{"clientId":"` + clientID + `","clientSecret":"` + os.Getenv("JOBS_CLIENT_SECRET") + `"}`
	client := &http.Client{Timeout: 8 * time.Second}
	resp, err := client.Post(authURL+"/auth/service-token", "application/json", bytes.NewBufferString(body))
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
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

// schedulerWorker 每 30s 扫描 enabled 计划；在行级互斥锁保护下派生 job 并更新 last_run_at。
func schedulerWorker(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(schedulerInterval):
		}
		if err := runSchedules(ctx); err != nil && ctx.Err() == nil {
			log.Printf("scheduler: %v", err)
		}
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
		schedule, perr := cron.ParseStandard(s.Cron)
		if perr != nil {
			log.Printf("scheduler: schedule %q invalid cron %q: %v", s.Name, s.Cron, perr)
			continue
		}
		base := s.CreatedAt
		if s.LastRunAt != nil && !s.LastRunAt.IsZero() {
			base = *s.LastRunAt
		}
		if schedule.Next(base).After(now) {
			continue
		}
		if err := validateWebhook(s.Webhook); err != nil {
			log.Printf("scheduler: schedule %q webhook rejected: %v", s.Name, err)
			continue
		}

		// 单计划独立短事务 + 行级 SKIP LOCKED：多机多副本并发扫描时仅首个抢锁成功的节点派生 Job
		err := pform.Transaction(ctx, ormDB, func(tx *gorm.DB) error {
			var locked Schedule
			q := tx.Model(&Schedule{}).Where("id = ? AND enabled = ?", s.ID, true)
			if ormDB.Dialector.Name() == "postgres" {
				q = q.Clauses(clause.Locking{Strength: "UPDATE", Options: "SKIP LOCKED"})
			}
			if err := q.First(&locked).Error; err != nil {
				if pform.IsNotFound(err) {
					return nil // 已被其他副本锁住或已禁用
				}
				return err
			}

			lockedBase := locked.CreatedAt
			if locked.LastRunAt != nil && !locked.LastRunAt.IsZero() {
				lockedBase = *locked.LastRunAt
			}
			if schedule.Next(lockedBase).After(now) {
				return nil // 已被其他副本推进了 last_run_at，幂等跳过
			}

			newJob := &Job{
				Type:        locked.Type,
				Payload:     locked.Payload,
				Webhook:     locked.Webhook,
				Status:      "pending",
				MaxAttempts: 5,
				RunAt:       now,
				CreatedBy:   "schedule:" + locked.Name,
				TenantID:    locked.TenantID,
			}
			if err := jobRepo.WithTx(tx).Create(ctx, newJob); err != nil {
				return err
			}
			return schedRepo.WithTx(tx).Updates(ctx, locked.ID, map[string]any{
				"last_run_at": now,
			})
		})
		if err != nil {
			return err
		}
	}
	return nil
}
