// 找回密码流（specs/018）：公开 forgot/reset 两端点。
// 验证码本地生成与校验（pf_svc_users 库，pform + ResetCode）；邮件经 svc-notify；改密经 auth 内网 set-password。
// auth 只做兑换（附录 G 模式）——验证是本服务的责任。
package main

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"net/mail"
	"net/url"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/platfarmai/sdk/go/pform"
	"gorm.io/gorm"
)

const (
	resetTTL         = 15 * time.Minute
	maxResetAttempts = 5
	maxCodesPerHour  = 3
)

func openUsersDB() *gorm.DB {
	dbURL := pform.EnvDSN("USERS_DATABASE_URL")
	if dbURL == "" {
		log.Println("USERS_DATABASE_URL / DATABASE_URL unset — password reset & email verify disabled")
		return nil
	}
	var ormDB *gorm.DB
	var err error
	for i := 0; i < 30; i++ {
		ormDB, err = pform.Open(dbURL)
		if err == nil {
			if sqlDB, dbErr := ormDB.DB(); dbErr == nil {
				if err = sqlDB.Ping(); err == nil {
					break
				}
			}
		}
		log.Printf("waiting for database (%d/30)", i+1)
		time.Sleep(2 * time.Second)
	}
	if err != nil || ormDB == nil {
		log.Fatalf("reset db unreachable: %v", err)
	}
	if err := runMigrations(ormDB); err != nil {
		log.Fatalf("reset migrate: %v", err)
	}
	return ormDB
}

// initReset 挂载 forgot/reset 公开路由；ormDB 为 nil 时优雅降级为 503。
func initReset(r *gin.Engine, ac *authClient, resetRepo *pform.Repo[ResetCode]) {
	if resetRepo == nil {
		unavailable := func(c *gin.Context) { c.JSON(503, gin.H{"error": "password reset not configured"}) }
		r.POST("/api/users/forgot", unavailable)
		r.POST("/api/users/reset", unavailable)
		return
	}
	r.POST("/api/users/forgot", handleForgot(ac, resetRepo))
	r.POST("/api/users/reset", handleReset(ac, resetRepo))
}

func hashCode(code string) string {
	sum := sha256.Sum256([]byte(code))
	return hex.EncodeToString(sum[:])
}

func randomCode() string {
	b := make([]byte, 4)
	_, _ = rand.Read(b)
	n := (uint32(b[0])<<24 | uint32(b[1])<<16 | uint32(b[2])<<8 | uint32(b[3])) % 1_000_000
	return fmt.Sprintf("%06d", n)
}

// handleForgot POST /api/users/forgot {email} —— 恒定应答，不暴露账号是否存在。
func handleForgot(ac *authClient, resetRepo *pform.Repo[ResetCode]) gin.HandlerFunc {
	return func(c *gin.Context) {
		var in struct{ Email string }
		if c.ShouldBindJSON(&in) != nil {
			c.JSON(400, gin.H{"error": "email required"})
			return
		}
		email := strings.ToLower(strings.TrimSpace(in.Email))
		if _, err := mail.ParseAddress(email); err != nil {
			c.JSON(400, gin.H{"error": "invalid email"})
			return
		}
		ok := gin.H{"ok": true, "note": "if the address is registered, a code has been sent"}
		ctx := c.Request.Context()

		// 频控：同邮箱一小时最多 3 个码
		cutoff := time.Now().Add(-1 * time.Hour)
		recent, _ := resetRepo.Count(ctx, func(q *gorm.DB) *gorm.DB {
			return q.Where("email = ? AND purpose = ? AND created_at > ?", email, "reset", cutoff)
		})
		if recent >= maxCodesPerHour {
			c.JSON(200, ok)
			return
		}

		// auth 内网查号（仅白名单 service token 可调）
		status, body, err := ac.callService(http.MethodGet, "/internal/auth/users/lookup?email="+url.QueryEscape(email), nil)
		if err != nil || status != 200 {
			c.JSON(200, ok) // 不存在同样恒定应答
			return
		}
		var u struct {
			ID    int    `json:"id"`
			Email string `json:"email"`
		}
		if json.Unmarshal(body, &u) != nil || u.ID == 0 {
			c.JSON(200, ok)
			return
		}

		code := randomCode()
		now := time.Now()
		if err := resetRepo.Create(ctx, &ResetCode{
			UserID:    u.ID,
			Email:     email,
			CodeHash:  hashCode(code),
			Purpose:   "reset",
			ExpiresAt: now.Add(resetTTL),
			CreatedAt: now,
		}); err != nil {
			c.JSON(500, gin.H{"error": "store failed"})
			return
		}
		payload, _ := json.Marshal(map[string]string{
			"channel": "email",
			"to":      email,
			"subject": "Platfarm 密码重置验证码",
			"body":    "您的验证码是 " + code + "，15 分钟内有效。若非本人操作请忽略。",
		})
		if status, _, err := ac.callNotify(payload); err != nil || status != 200 {
			log.Printf("notify send failed: status=%d err=%v", status, err)
		}
		c.JSON(200, ok)
	}
}

// handleReset POST /api/users/reset {email, code, newPassword}。
func handleReset(ac *authClient, resetRepo *pform.Repo[ResetCode]) gin.HandlerFunc {
	return func(c *gin.Context) {
		var in struct{ Email, Code, NewPassword string }
		if c.ShouldBindJSON(&in) != nil || in.Code == "" || len(in.NewPassword) < 8 {
			c.JSON(400, gin.H{"error": "email, code and newPassword (≥8) required"})
			return
		}
		email := strings.ToLower(strings.TrimSpace(in.Email))
		ctx := c.Request.Context()

		var rc ResetCode
		err := resetRepo.Query(ctx).
			Where("email = ? AND purpose = ? AND used = ? AND expires_at > ?", email, "reset", false, time.Now()).
			Order("id DESC").
			First(&rc).Error
		if err != nil || rc.Attempts >= maxResetAttempts {
			c.JSON(401, gin.H{"error": "invalid or expired code"})
			return
		}
		if subtle.ConstantTimeCompare([]byte(rc.CodeHash), []byte(hashCode(in.Code))) != 1 {
			_ = resetRepo.Query(ctx).
				Where("id = ? AND used = ? AND attempts < ?", rc.ID, false, maxResetAttempts).
				UpdateColumn("attempts", gorm.Expr("attempts + 1")).Error
			c.JSON(401, gin.H{"error": "invalid or expired code"})
			return
		}

		claimRes := resetRepo.Query(ctx).
			Where("id = ? AND used = ? AND attempts < ?", rc.ID, false, maxResetAttempts).
			Updates(map[string]any{"used": true})
		if claimRes.Error != nil || claimRes.RowsAffected == 0 {
			c.JSON(401, gin.H{"error": "invalid or expired code"})
			return
		}

		payload, _ := json.Marshal(map[string]string{"newPassword": in.NewPassword})
		status, body, err := ac.callService(http.MethodPost,
			fmt.Sprintf("/internal/auth/users/%d/set-password", rc.UserID), payload)
		if err != nil || status != 200 {
			_ = resetRepo.Updates(ctx, rc.ID, map[string]any{"used": false})
			log.Printf("set-password failed: status=%d err=%v body=%s", status, err, body)
			c.JSON(502, gin.H{"error": "password update failed"})
			return
		}
		c.JSON(200, gin.H{"ok": true, "note": "password updated, please login"})
	}
}
