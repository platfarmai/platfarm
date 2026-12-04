// outbox 投递 worker：Postgres 下 FOR UPDATE SKIP LOCKED 取件（多副本安全），SQLite 下单机事务回退；
// 指数退避，5 次后置 failed。SMTP_HOST 未配置 = dev 模式：email 只记日志即算送达（本地开发不外发）。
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

	"github.com/platfarmai/sdk/go/pform"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const (
	maxAttempts  = 5
	pollInterval = 5 * time.Second
)

var webhookClient = &http.Client{Timeout: 10 * time.Second}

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
		q := tx.Model(&Notification{}).
			Where("status = ? AND next_attempt_at <= ?", "pending", now).
			Order("id ASC").
			Limit(10)
		if ormDB.Dialector.Name() == "postgres" {
			q = q.Clauses(clause.Locking{Strength: "UPDATE", Options: "SKIP LOCKED"})
		}

		var jobs []Notification
		if err := q.Find(&jobs).Error; err != nil {
			return err
		}

		txNotifs := notifRepo.WithTx(tx)
		for _, j := range jobs {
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
				if err := txNotifs.Updates(ctx, j.ID, map[string]any{
					"status":     "sent",
					"sent_at":    finishedAt,
					"last_error": "",
				}); err != nil {
					return err
				}
			} else if j.Attempts+1 >= maxAttempts {
				if err := txNotifs.Updates(ctx, j.ID, map[string]any{
					"status":     "failed",
					"attempts":   j.Attempts + 1,
					"last_error": derr.Error(),
				}); err != nil {
					return err
				}
			} else {
				backoff := time.Duration(1<<uint(j.Attempts)) * time.Minute
				if err := txNotifs.Updates(ctx, j.ID, map[string]any{
					"attempts":        j.Attempts + 1,
					"last_error":      derr.Error(),
					"next_attempt_at": finishedAt.Add(backoff),
				}); err != nil {
					return err
				}
			}
		}
		return nil
	})
}

func sendEmail(to, subject, body string) error {
	host := os.Getenv("SMTP_HOST")
	if host == "" { // dev 模式：不外发，日志即送达
		log.Printf("[dev-mail] to=%s subject=%q body=%q", to, subject, body)
		return nil
	}
	port := os.Getenv("SMTP_PORT")
	if port == "" {
		port = "587"
	}
	from := os.Getenv("SMTP_FROM")
	if from == "" {
		from = os.Getenv("SMTP_USER")
	}
	var auth smtp.Auth
	if u := os.Getenv("SMTP_USER"); u != "" {
		auth = smtp.PlainAuth("", u, os.Getenv("SMTP_PASS"), host)
	}
	msg := strings.Join([]string{
		"From: " + from,
		"To: " + to,
		"Subject: " + mime.QEncoding.Encode("utf-8", subject),
		"MIME-Version: 1.0",
		"Content-Type: text/plain; charset=utf-8",
		"",
		body,
	}, "\r\n")
	return smtp.SendMail(host+":"+port, auth, from, []string{to}, []byte(msg))
}

func sendWebhook(ctx context.Context, url, subject, body string) error {
	payload, _ := json.Marshal(map[string]string{"subject": subject, "body": body})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(payload))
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
