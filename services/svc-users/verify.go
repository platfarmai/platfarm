// 邮箱验证流（specs/021）：登录用户为自己账号上的邮箱做归属验证。
// 码在本服务生成校验（reset_codes 表 purpose=verify，pform + ResetCode），邮件经 svc-notify，
// 结论经 auth 内网 set-email-verified 记录（附录 G 模式）。
package main

import (
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/platfarmai/sdk/go/pfauth"
	"github.com/platfarmai/sdk/go/pform"
	"gorm.io/gorm"
)

// requireUser 任意登录用户（access token）→ claims；失败已写响应。
func requireUser(c *gin.Context) *Claims {
	raw := extractUserToken(c)
	if raw == "" {
		c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "missing bearer token"})
		return nil
	}
	claims, err := pfauth.Verify(raw)
	if err != nil {
		c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": err.Error()})
		return nil
	}
	return claims
}

func initVerify(r *gin.Engine, ac *authClient, resetRepo *pform.Repo[ResetCode]) {
	if resetRepo == nil { // 与找回密码共用库；未配置则同样降级
		unavailable := func(c *gin.Context) { c.JSON(503, gin.H{"error": "email verification not configured"}) }
		r.POST("/api/users/verify-email/send", unavailable)
		r.POST("/api/users/verify-email/confirm", unavailable)
		return
	}
	r.POST("/api/users/verify-email/send", handleVerifySend(ac, resetRepo))
	r.POST("/api/users/verify-email/confirm", handleVerifyConfirm(ac, resetRepo))
}

func handleVerifySend(ac *authClient, resetRepo *pform.Repo[ResetCode]) gin.HandlerFunc {
	return func(c *gin.Context) {
		claims := requireUser(c)
		if claims == nil {
			return
		}
		// 从 auth 取本人邮箱（email 不进 claims）
		status, body, err := ac.callService(http.MethodGet,
			"/internal/auth/users/lookup?username="+url.QueryEscape(claims.Username), nil)
		if err != nil || status != 200 {
			c.JSON(502, gin.H{"error": "lookup failed"})
			return
		}
		var u struct {
			ID            int    `json:"id"`
			Email         string `json:"email"`
			EmailVerified bool   `json:"emailVerified"`
		}
		if json.Unmarshal(body, &u) != nil || u.ID == 0 {
			c.JSON(502, gin.H{"error": "lookup failed"})
			return
		}
		if u.Email == "" {
			c.JSON(400, gin.H{"error": "no email on this account"})
			return
		}
		if u.EmailVerified {
			c.JSON(200, gin.H{"ok": true, "note": "already verified"})
			return
		}

		ctx := c.Request.Context()
		cutoff := time.Now().Add(-1 * time.Hour)
		recent, _ := resetRepo.Count(ctx, func(q *gorm.DB) *gorm.DB {
			return q.Where("user_id = ? AND purpose = ? AND created_at > ?", u.ID, "verify", cutoff)
		})
		if recent >= maxCodesPerHour {
			c.JSON(429, gin.H{"error": "too many codes, try later"})
			return
		}

		code := randomCode()
		now := time.Now()
		if err := resetRepo.Create(ctx, &ResetCode{
			UserID:    u.ID,
			Email:     u.Email,
			CodeHash:  hashCode(code),
			Purpose:   "verify",
			ExpiresAt: now.Add(resetTTL),
			CreatedAt: now,
		}); err != nil {
			c.JSON(500, gin.H{"error": "store failed"})
			return
		}
		payload, _ := json.Marshal(map[string]string{
			"channel": "email",
			"to":      u.Email,
			"subject": "Platfarm 邮箱验证码",
			"body":    "您的邮箱验证码是 " + code + "，15 分钟内有效。",
		})
		if status, _, err := ac.callNotify(payload); err != nil || status != 200 {
			log.Printf("verify mail send failed: status=%d err=%v", status, err)
		}
		c.JSON(200, gin.H{"ok": true, "note": "code sent to " + maskEmail(u.Email)})
	}
}

func handleVerifyConfirm(ac *authClient, resetRepo *pform.Repo[ResetCode]) gin.HandlerFunc {
	return func(c *gin.Context) {
		claims := requireUser(c)
		if claims == nil {
			return
		}
		var in struct{ Code string }
		if c.ShouldBindJSON(&in) != nil || in.Code == "" {
			c.JSON(400, gin.H{"error": "code required"})
			return
		}
		ctx := c.Request.Context()
		var rc ResetCode
		err := resetRepo.Query(ctx).
			Where("user_id = ? AND purpose = ? AND used = ? AND expires_at > ?", claims.UserId, "verify", false, time.Now()).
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
		status, body, err := ac.callService(http.MethodPost,
			fmt.Sprintf("/internal/auth/users/%d/set-email-verified", rc.UserID), nil)
		if err != nil || status != 200 {
			_ = resetRepo.Updates(ctx, rc.ID, map[string]any{"used": false})
			log.Printf("set-email-verified failed: status=%d err=%v body=%s", status, err, body)
			c.JSON(502, gin.H{"error": "verification update failed"})
			return
		}
		c.JSON(200, gin.H{"ok": true, "note": "email verified"})
	}
}

func maskEmail(e string) string {
	at := strings.IndexByte(e, '@')
	if at <= 1 {
		return "***" + e[at:]
	}
	return e[:1] + "***" + e[at:]
}
