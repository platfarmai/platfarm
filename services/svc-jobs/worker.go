// jobs 投递 worker：Postgres 下 FOR UPDATE SKIP LOCKED 取件（多副本安全），SQLite 下单机事务回退；
// 指数退避，max_attempts 后置 dead。
// cron 调度 worker：每 30s 扫描 enabled 计划，Next<=now 则派生一条 job。
// service token 用 client_credentials 换取并缓存（4 分钟，TTL 5 分钟）；未配置 JOBS_CLIENT_ID = dev 降级。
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

	"github.com/platfarmai/sdk/go/pform"
	"github.com/robfig/cron/v3"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const (
	pollInterval      = 5 * time.Second
	schedulerInterval = 30 * time.Second
)

var (
	webhookClient = &http.Client{Timeout: 10 * time.Second}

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
	return pform.Transaction(ctx, ormDB, func(tx *gorm.DB) error {
		now := time.Now()
		q := tx.Model(&Job{}).
			Where("status = ? AND run_at <= ?", "pending", now).
			Order("id ASC").
			Limit(10)
		if ormDB.Dialector.Name() == "postgres" {
			q = q.Clauses(clause.Locking{Strength: "UPDATE", Options: "SKIP LOCKED"})
		}

		var jobs []Job
		if err := q.Find(&jobs).Error; err != nil {
			return err
		}

		txJobs := jobRepo.WithTx(tx)
		for _, j := range jobs {
			derr := deliver(ctx, j.ID, j.Type, j.Payload, j.Webhook)
			finishedAt := time.Now()
			if derr == nil {
				if err := txJobs.Updates(ctx, j.ID, map[string]any{
					"status":     "done",
					"done_at":    finishedAt,
					"last_error": "",
				}); err != nil {
					return err
				}
			} else if j.Attempts+1 >= j.MaxAttempts {
				if err := txJobs.Updates(ctx, j.ID, map[string]any{
					"status":     "dead",
					"attempts":   j.Attempts + 1,
					"last_error": derr.Error(),
				}); err != nil {
					return err
				}
			} else {
				backoff := time.Duration(1<<uint(j.Attempts+1)) * time.Minute
				if err := txJobs.Updates(ctx, j.ID, map[string]any{
					"attempts":   j.Attempts + 1,
					"last_error": derr.Error(),
					"run_at":     finishedAt.Add(backoff),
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
	body, _ := json.Marshal(map[string]any{"jobId": id, "type": jobType, "payload": payload})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, webhook, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if platformWebhook(webhook) {
		if tok, terr := serviceToken(); terr == nil && tok != "" {
			req.Header.Set("Authorization", "Bearer "+tok)
		}
	}
	resp, err := webhookClient.Do(req)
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

// schedulerWorker 每 30s 扫描 enabled 计划；Next(last_run_at 或 created_at) <= now 则派生 job 并更新 last_run_at。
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
		if !schedule.Next(base).After(now) {
			if err := validateWebhook(s.Webhook); err != nil {
				log.Printf("scheduler: schedule %q webhook rejected: %v", s.Name, err)
				continue
			}
			err := pform.Transaction(ctx, ormDB, func(tx *gorm.DB) error {
				newJob := &Job{
					Type:        s.Type,
					Payload:     s.Payload,
					Webhook:     s.Webhook,
					Status:      "pending",
					MaxAttempts: 5,
					RunAt:       now,
					CreatedBy:   "schedule:" + s.Name,
					TenantID:    s.TenantID,
				}
				if err := jobRepo.WithTx(tx).Create(ctx, newJob); err != nil {
					return err
				}
				return schedRepo.WithTx(tx).Updates(ctx, s.ID, map[string]any{
					"last_run_at": now,
				})
			})
			if err != nil {
				return err
			}
		}
	}
	return nil
}
