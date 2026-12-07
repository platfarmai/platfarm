// outbox 投递 worker（多机多副本安全）：
// 采用两段式抢单出队（Claim-then-Deliver）：短事务通过 FOR UPDATE SKIP LOCKED 抢占待发通知并将 next_attempt_at 推迟 2 分钟租约后立即提交，
// 绝不在持数据库事务/连接期间执行 SMTP 或 HTTP Webhook 网络调用；若节点中途崩溃，2 分钟可见性租约到期后由其他副本自动接管重试。
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"mime"
	"net/http"
	"net/smtp"
	"os"
	"strings"
	"time"

	"github.com/platfarmai/sdk/go/pfnet"
	"github.com/platfarmai/sdk/go/pform"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const (
	maxAttempts    = 5
	pollInterval   = 5 * time.Second
	notifyLeaseTTL = 2 * time.Minute
)

var webhookClient = pfnet.NewSafeExternalClient(10 * time.Second)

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
	var claimed []Notification
	var leaseUntil time.Time

	err := pform.Transaction(ctx, ormDB, func(tx *gorm.DB) error {
		now := time.Now()
		q := tx.Model(&Notification{}).
			Where("status = ? AND next_attempt_at <= ?", "pending", now).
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
		leaseUntil = now.Add(notifyLeaseTTL)
		return tx.Model(&Notification{}).
			Where("id IN ?", ids).
			Update("next_attempt_at", leaseUntil).Error
	})
	if err != nil || len(claimed) == 0 {
		return err
	}

	// 事务外执行 SMTP / Webhook 网络 IO，释放数据库连接池
	for _, j := range claimed {
		var derr error
		switch j.Channel {
		case "email":
			derr = sendEmail(j.Recipient, j.Subject, j.Body)
		case "webhook":
			derr = sendWebhook(ctx, j.Recipient, j.Subject, j.Body)
		default:
			derr = fmt.Errorf("unknown channel %q", j.Channel)
		}

		finishedAt := time.Now()
		if derr == nil {
			_ = ormDB.WithContext(ctx).Model(&Notification{}).
				Where("id = ? AND status = ?", j.ID, "pending").
				Updates(map[string]any{
					"status":     "sent",
					"sent_at":    finishedAt,
					"last_error": "",
				}).Error
		} else if j.Attempts+1 >= maxAttempts {
			_ = ormDB.WithContext(ctx).Model(&Notification{}).
				Where("id = ? AND status = ?", j.ID, "pending").
				Updates(map[string]any{
					"status":     "failed",
					"attempts":   j.Attempts + 1,
					"last_error": derr.Error(),
				}).Error
		} else {
			backoff := time.Duration(1<<uint(j.Attempts)) * time.Minute
			_ = ormDB.WithContext(ctx).Model(&Notification{}).
				Where("id = ? AND status = ?", j.ID, "pending").
				Updates(map[string]any{
					"attempts":        j.Attempts + 1,
					"last_error":      derr.Error(),
					"next_attempt_at": finishedAt.Add(backoff),
				}).Error
		}
	}
	return nil
}

// sendEmail 标准库 net/smtp 直投（STARTTLS 自动协商）；SMTP_HOST 空 = dev 模式只记日志。
func sendEmail(to, subject, body string) error {
	if strings.ContainsAny(to, "\r\n\x00") {
		return fmt.Errorf("invalid email recipient")
	}
	cleanTo := strings.TrimSpace(to)
	cleanSubject := strings.NewReplacer("\r", " ", "\n", " ", "\x00", "").Replace(subject)
	host := os.Getenv("SMTP_HOST")
	if host == "" {
		log.Printf("[dev-email] to=%s subject=%q len=%d", cleanTo, cleanSubject, len(body))
		return nil
	}
	port := notifyEnvOr("SMTP_PORT", "587")
	from := strings.NewReplacer("\r", "", "\n", "", "\x00", "").Replace(notifyEnvOr("SMTP_FROM", "noreply@platfarm.local"))
	user := os.Getenv("SMTP_USER")
	pass := os.Getenv("SMTP_PASS")

	var auth smtp.Auth
	if user != "" {
		auth = smtp.PlainAuth("", user, pass, host)
	}
	hdrSubject := mime.QEncoding.Encode("utf-8", cleanSubject)
	msg := strings.Join([]string{
		"From: " + from,
		"To: " + cleanTo,
		"Subject: " + hdrSubject,
		"MIME-Version: 1.0",
		"Content-Type: text/plain; charset=utf-8",
		"",
		body,
	}, "\r\n")
	return smtp.SendMail(host+":"+port, auth, from, []string{cleanTo}, []byte(msg))
}

func sendWebhook(ctx context.Context, target, subject, body string) error {
	if err := validateWebhook(target); err != nil {
		return err
	}
	payload, _ := json.Marshal(map[string]string{"subject": subject, "body": body})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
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

func notifyEnvOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}
