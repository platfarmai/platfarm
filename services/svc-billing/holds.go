package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const (
	holdStatusHeld     = "held"
	holdStatusCaptured = "captured"
	holdStatusReleased = "released"
	holdStatusExpired  = "expired"

	holdOnExpireRelease = "release"
	holdOnExpireManual  = "manual"
)

type holdAPIError struct {
	Status  int
	Message string
}

func (e *holdAPIError) Error() string { return e.Message }

var errHoldOverdue = errors.New("hold overdue for auto-release")

func holdsEnabled() bool {
	v := strings.TrimSpace(strings.ToLower(os.Getenv("BILLING_HOLDS_ENABLED")))
	return v != "false" && v != "0" && v != "no" && v != "off"
}

func requireHoldsEnabled() gin.HandlerFunc {
	return func(c *gin.Context) {
		if !holdsEnabled() {
			c.AbortWithStatusJSON(http.StatusNotImplemented, gin.H{"error": "wallet holds are disabled"})
			return
		}
		c.Next()
	}
}

func canHold(claims *Claims) bool {
	if claims == nil {
		return false
	}
	if claims.Role == "admin" {
		return true
	}
	if claims.TokenType == "service" || claims.CallerSvc != "" {
		return claims.HasScope("svc-billing:hold")
	}
	return false
}

func canReadHolds(claims *Claims) bool {
	if claims == nil {
		return false
	}
	if claims.TokenType == "service" {
		return claims.HasScope("svc-billing:read") || claims.HasScope("svc-billing:hold")
	}
	return true
}

func canAccessHoldTenant(claims *Claims, holdTenantID int) bool {
	if claims == nil {
		return false
	}
	if claims.TenantId != 0 {
		return claims.TenantId == holdTenantID
	}
	return claims.IsSuperAdmin() || claims.TokenType == "service"
}

type holdDTO struct {
	ID                  int64           `json:"id"`
	HoldNo              string          `json:"holdNo"`
	TenantID            int             `json:"tenantId"`
	IdempotencyKey      string          `json:"idempotencyKey"`
	Amount              int64           `json:"amount"`
	CapturedAmount      int64           `json:"capturedAmount"`
	ReleasedAmount      int64           `json:"releasedAmount"`
	RemainingAmount     int64           `json:"remainingAmount"`
	Status              string          `json:"status"`
	OnExpire            string          `json:"onExpire"`
	AllowPartialCapture bool            `json:"allowPartialCapture"`
	TargetTenantID      int             `json:"targetTenantId"`
	ExpiresAt           string          `json:"expiresAt,omitempty"`
	Reason              string          `json:"reason,omitempty"`
	Metadata            json.RawMessage `json:"metadata,omitempty"`
	CreatedAt           string          `json:"createdAt"`
	UpdatedAt           string          `json:"updatedAt"`
}

func toHoldDTO(h WalletHold) holdDTO {
	rem := h.Amount - h.CapturedAmount - h.ReleasedAmount
	if rem < 0 {
		rem = 0
	}
	var exp string
	if h.ExpiresAt != nil && !h.ExpiresAt.IsZero() {
		exp = h.ExpiresAt.UTC().Format(time.RFC3339)
	}
	var createdAt, updatedAt string
	if !h.CreatedAt.IsZero() {
		createdAt = h.CreatedAt.UTC().Format(time.RFC3339)
	}
	if !h.UpdatedAt.IsZero() {
		updatedAt = h.UpdatedAt.UTC().Format(time.RFC3339)
	}
	meta := json.RawMessage("{}")
	trimmedMeta := strings.TrimSpace(h.Metadata)
	if trimmedMeta != "" && json.Valid([]byte(trimmedMeta)) {
		meta = json.RawMessage(trimmedMeta)
	}
	return holdDTO{
		ID:                  h.ID,
		HoldNo:              h.HoldNo,
		TenantID:            h.TenantID,
		IdempotencyKey:      h.IdempotencyKey,
		Amount:              h.Amount,
		CapturedAmount:      h.CapturedAmount,
		ReleasedAmount:      h.ReleasedAmount,
		RemainingAmount:     rem,
		Status:              h.Status,
		OnExpire:            h.OnExpire,
		AllowPartialCapture: h.AllowPartialCapture,
		TargetTenantID:      h.TargetTenantID,
		ExpiresAt:           exp,
		Reason:              h.Reason,
		Metadata:            meta,
		CreatedAt:           createdAt,
		UpdatedAt:           updatedAt,
	}
}

func newHoldNo() string {
	var b [12]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("hld_%d", time.Now().UnixNano())
	}
	return "hld_" + hex.EncodeToString(b[:])
}

func normalizeMetadataJSON(raw json.RawMessage) (string, error) {
	s := strings.TrimSpace(string(raw))
	if s == "" || s == "null" {
		return "{}", nil
	}
	if !json.Valid([]byte(s)) {
		return "", errors.New("metadata must be valid json")
	}
	return s, nil
}

func lockQuery(tx *gorm.DB) *gorm.DB {
	if tx.Dialector != nil && tx.Dialector.Name() == "postgres" {
		return tx.Clauses(clause.Locking{Strength: "UPDATE"})
	}
	return tx
}

func ensureAndLockWallet(tx *gorm.DB, tenantID int) (Wallet, error) {
	if err := tx.Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "tenant_id"}},
		DoNothing: true,
	}).Create(&Wallet{TenantID: tenantID, Balance: 0, HeldBalance: 0}).Error; err != nil {
		return Wallet{}, err
	}
	var w Wallet
	if err := lockQuery(tx.Where("tenant_id = ?", tenantID)).First(&w).Error; err != nil {
		return Wallet{}, err
	}
	return w, nil
}

// ensureAndLockTwoWallets locks two distinct tenant wallets in deterministic ascending tenant_id order.
func ensureAndLockTwoWallets(tx *gorm.DB, tenantA, tenantB int) (Wallet, Wallet, error) {
	if tenantA == tenantB {
		w, err := ensureAndLockWallet(tx, tenantA)
		return w, w, err
	}
	firstID, secondID := tenantA, tenantB
	if firstID > secondID {
		firstID, secondID = secondID, firstID
	}
	w1, err := ensureAndLockWallet(tx, firstID)
	if err != nil {
		return Wallet{}, Wallet{}, err
	}
	w2, err := ensureAndLockWallet(tx, secondID)
	if err != nil {
		return Wallet{}, Wallet{}, err
	}
	if tenantA == firstID {
		return w1, w2, nil
	}
	return w2, w1, nil
}

func findHoldByIDOrNo(tx *gorm.DB, idOrNo string, forUpdate bool) (WalletHold, error) {
	key := strings.TrimSpace(idOrNo)
	if key == "" {
		return WalletHold{}, &holdAPIError{Status: http.StatusNotFound, Message: "hold not found"}
	}
	q := tx
	if numID, err := strconv.ParseInt(key, 10, 64); err == nil && numID > 0 {
		q = q.Where("id = ?", numID)
	} else {
		q = q.Where("hold_no = ?", key)
	}
	if forUpdate {
		q = lockQuery(q)
	}
	var h WalletHold
	if err := q.First(&h).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return WalletHold{}, &holdAPIError{Status: http.StatusNotFound, Message: "hold not found"}
		}
		return WalletHold{}, err
	}
	return h, nil
}

// expireTenantOverdueHoldsTx lazily expires any overdue on_expire='release' holds for a locked wallet.
func expireTenantOverdueHoldsTx(tx *gorm.DB, w *Wallet, now time.Time) (int, error) {
	var overdue []WalletHold
	q := lockQuery(tx.Where(
		"tenant_id = ? AND status = ? AND on_expire = ? AND expires_at IS NOT NULL AND expires_at <= ?",
		w.TenantID, holdStatusHeld, holdOnExpireRelease, now,
	)).Order("id ASC")
	if err := q.Find(&overdue).Error; err != nil {
		return 0, err
	}
	if len(overdue) == 0 {
		return 0, nil
	}
	expiredCount := 0
	for _, h := range overdue {
		rem := h.Amount - h.CapturedAmount - h.ReleasedAmount
		if rem < 0 {
			rem = 0
		}
		if rem > 0 {
			w.Balance += rem
			w.HeldBalance -= rem
			if w.HeldBalance < 0 {
				w.HeldBalance = 0
			}
			entry := &LedgerEntry{
				TenantID:       w.TenantID,
				Kind:           "hold_expire",
				Amount:         rem,
				BalanceAfter:   w.Balance,
				Service:        "svc-billing",
				Subject:        fmt.Sprintf("hold expired (%s)", h.HoldNo),
				IdempotencyKey: fmt.Sprintf("hold:%s:expire", h.HoldNo),
				Actor:          "sweeper",
				CreatedAt:      now,
			}
			if err := tx.Create(entry).Error; err != nil {
				return expiredCount, err
			}
		}
		if err := tx.Model(&WalletHold{}).
			Where("id = ?", h.ID).
			Updates(map[string]any{
				"released_amount": h.ReleasedAmount + rem,
				"status":          holdStatusExpired,
				"updated_at":      now,
			}).Error; err != nil {
			return expiredCount, err
		}
		expiredCount++
	}
	if err := tx.Model(&Wallet{}).
		Where("tenant_id = ?", w.TenantID).
		Updates(map[string]any{
			"balance":      w.Balance,
			"held_balance": w.HeldBalance,
			"updated_at":   now,
		}).Error; err != nil {
		return expiredCount, err
	}
	return expiredCount, nil
}

type createHoldParams struct {
	TenantID            int
	Amount              int64
	IdempotencyKey      string
	TTLSeconds          int64
	OnExpire            string
	AllowPartialCapture bool
	TargetTenantID      int
	Reason              string
	Metadata            string
	Service             string
	Actor               string
}

type holdTxResult struct {
	Duplicate   bool
	Hold        WalletHold
	Balance     int64
	HeldBalance int64
}

func createHold(ctx context.Context, ormDB *gorm.DB, p createHoldParams, now time.Time) (holdTxResult, error) {
	var out holdTxResult
	err := ormDB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var existing WalletHold
		if err := tx.Where("tenant_id = ? AND idempotency_key = ?", p.TenantID, p.IdempotencyKey).First(&existing).Error; err == nil {
			if existing.Amount != p.Amount {
				return &holdAPIError{Status: http.StatusConflict, Message: "idempotencyKey already used with different amount"}
			}
			var w Wallet
			_ = tx.Where("tenant_id = ?", p.TenantID).First(&w).Error
			out = holdTxResult{
				Duplicate:   true,
				Hold:        existing,
				Balance:     w.Balance,
				HeldBalance: w.HeldBalance,
			}
			return nil
		}

		w, err := ensureAndLockWallet(tx, p.TenantID)
		if err != nil {
			return err
		}

		// Lazily expire overdue auto-release holds so stale freezes don't block valid balance.
		if _, err := expireTenantOverdueHoldsTx(tx, &w, now); err != nil {
			return err
		}

		if w.Balance < p.Amount {
			out.Balance = w.Balance
			out.HeldBalance = w.HeldBalance
			return errInsufficientCredit
		}

		w.Balance -= p.Amount
		w.HeldBalance += p.Amount
		if err := tx.Model(&Wallet{}).
			Where("tenant_id = ?", p.TenantID).
			Updates(map[string]any{
				"balance":      w.Balance,
				"held_balance": w.HeldBalance,
				"updated_at":   now,
			}).Error; err != nil {
			return err
		}

		var expiresAt *time.Time
		if p.TTLSeconds > 0 {
			exp := now.Add(time.Duration(p.TTLSeconds) * time.Second).UTC()
			expiresAt = &exp
		}
		holdNo := newHoldNo()
		hold := WalletHold{
			HoldNo:              holdNo,
			TenantID:            p.TenantID,
			IdempotencyKey:      p.IdempotencyKey,
			Amount:              p.Amount,
			CapturedAmount:      0,
			ReleasedAmount:      0,
			Status:              holdStatusHeld,
			OnExpire:            p.OnExpire,
			AllowPartialCapture: p.AllowPartialCapture,
			TargetTenantID:      p.TargetTenantID,
			ExpiresAt:           expiresAt,
			Reason:              p.Reason,
			Metadata:            p.Metadata,
			CreatedAt:           now,
			UpdatedAt:           now,
		}
		if err := tx.Create(&hold).Error; err != nil {
			return err
		}

		subject := p.Reason
		if subject == "" {
			subject = "hold " + holdNo
		}
		entry := &LedgerEntry{
			TenantID:       p.TenantID,
			Kind:           "hold_create",
			Amount:         p.Amount,
			BalanceAfter:   w.Balance,
			Service:        p.Service,
			Subject:        subject,
			IdempotencyKey: fmt.Sprintf("hold:%s:create", holdNo),
			Actor:          p.Actor,
			CreatedAt:      now,
		}
		if err := tx.Create(entry).Error; err != nil {
			return err
		}

		out = holdTxResult{
			Duplicate:   false,
			Hold:        hold,
			Balance:     w.Balance,
			HeldBalance: w.HeldBalance,
		}
		return nil
	})
	return out, err
}

type captureHoldParams struct {
	IDOrNo           string
	Amount           *int64
	ReleaseRemainder *bool
	TargetTenantID   int
	Reason           string
	Service          string
	Actor            string
	Claims           *Claims
}

func captureHold(ctx context.Context, ormDB *gorm.DB, p captureHoldParams, now time.Time) (holdTxResult, error) {
	var out holdTxResult
	var overdueHoldID int64

	err := ormDB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		hold, err := findHoldByIDOrNo(tx, p.IDOrNo, true)
		if err != nil {
			return err
		}
		if !canAccessHoldTenant(p.Claims, hold.TenantID) {
			return &holdAPIError{Status: http.StatusForbidden, Message: "cannot access hold for another tenant"}
		}

		if hold.Status == holdStatusCaptured {
			var w Wallet
			_ = tx.Where("tenant_id = ?", hold.TenantID).First(&w).Error
			out = holdTxResult{
				Duplicate:   true,
				Hold:        hold,
				Balance:     w.Balance,
				HeldBalance: w.HeldBalance,
			}
			return nil
		}
		if hold.Status != holdStatusHeld {
			return &holdAPIError{Status: http.StatusConflict, Message: fmt.Sprintf("hold is already %s", hold.Status)}
		}
		if hold.OnExpire == holdOnExpireRelease && hold.ExpiresAt != nil && !hold.ExpiresAt.After(now) {
			overdueHoldID = hold.ID
			return errHoldOverdue
		}

		remaining := hold.Amount - hold.CapturedAmount - hold.ReleasedAmount
		if remaining <= 0 {
			return &holdAPIError{Status: http.StatusConflict, Message: "hold has no remaining balance"}
		}

		captureAmt := remaining
		if p.Amount != nil {
			captureAmt = *p.Amount
		}
		if captureAmt <= 0 {
			return &holdAPIError{Status: http.StatusBadRequest, Message: "capture amount must be positive"}
		}
		if captureAmt > remaining {
			return &holdAPIError{Status: http.StatusBadRequest, Message: "capture amount exceeds remaining held balance"}
		}
		if !hold.AllowPartialCapture && captureAmt != remaining {
			return &holdAPIError{Status: http.StatusBadRequest, Message: "partial capture is not allowed for this hold"}
		}

		releaseRemainder := hold.AllowPartialCapture
		if p.ReleaseRemainder != nil {
			releaseRemainder = *p.ReleaseRemainder
		}
		remainder := remaining - captureAmt
		toRelease := int64(0)
		if releaseRemainder && remainder > 0 {
			toRelease = remainder
		}

		if p.TargetTenantID < 0 {
			return &holdAPIError{Status: http.StatusBadRequest, Message: "targetTenantId must be non-negative"}
		}
		effectiveTarget := hold.TargetTenantID
		if effectiveTarget == 0 && p.TargetTenantID > 0 {
			effectiveTarget = p.TargetTenantID
		} else if effectiveTarget > 0 && p.TargetTenantID > 0 && p.TargetTenantID != effectiveTarget {
			return &holdAPIError{Status: http.StatusBadRequest, Message: "targetTenantId cannot override hold preset targetTenantId"}
		}

		var srcW, dstW Wallet
		if effectiveTarget > 0 && effectiveTarget != hold.TenantID {
			srcW, dstW, err = ensureAndLockTwoWallets(tx, hold.TenantID, effectiveTarget)
		} else {
			srcW, err = ensureAndLockWallet(tx, hold.TenantID)
		}
		if err != nil {
			return err
		}

		balanceBeforeRelease := srcW.Balance
		srcW.HeldBalance -= (captureAmt + toRelease)
		if srcW.HeldBalance < 0 {
			srcW.HeldBalance = 0
		}
		if toRelease > 0 {
			srcW.Balance += toRelease
		}
		if effectiveTarget == hold.TenantID {
			srcW.Balance += captureAmt
		}

		if err := tx.Model(&Wallet{}).
			Where("tenant_id = ?", hold.TenantID).
			Updates(map[string]any{
				"balance":      srcW.Balance,
				"held_balance": srcW.HeldBalance,
				"updated_at":   now,
			}).Error; err != nil {
			return err
		}

		hold.CapturedAmount += captureAmt
		hold.ReleasedAmount += toRelease
		hold.TargetTenantID = effectiveTarget
		if hold.Amount-hold.CapturedAmount-hold.ReleasedAmount <= 0 {
			hold.Status = holdStatusCaptured
		}
		hold.UpdatedAt = now

		if err := tx.Model(&WalletHold{}).
			Where("id = ?", hold.ID).
			Updates(map[string]any{
				"captured_amount":  hold.CapturedAmount,
				"released_amount":  hold.ReleasedAmount,
				"target_tenant_id": hold.TargetTenantID,
				"status":           hold.Status,
				"updated_at":       now,
			}).Error; err != nil {
			return err
		}

		captureSubject := p.Reason
		if captureSubject == "" {
			captureSubject = firstNonEmpty(hold.Reason, "capture "+hold.HoldNo)
		}
		captureEntry := &LedgerEntry{
			TenantID:       hold.TenantID,
			Kind:           "hold_capture",
			Amount:         captureAmt,
			BalanceAfter:   balanceBeforeRelease,
			Service:        p.Service,
			Subject:        captureSubject,
			IdempotencyKey: fmt.Sprintf("hold:%s:capture:%d", hold.HoldNo, hold.CapturedAmount),
			Actor:          p.Actor,
			CreatedAt:      now,
		}
		if err := tx.Create(captureEntry).Error; err != nil {
			return err
		}

		if toRelease > 0 {
			relEntry := &LedgerEntry{
				TenantID:       hold.TenantID,
				Kind:           "hold_release",
				Amount:         toRelease,
				BalanceAfter:   balanceBeforeRelease + toRelease,
				Service:        p.Service,
				Subject:        fmt.Sprintf("release remainder (%s)", hold.HoldNo),
				IdempotencyKey: fmt.Sprintf("hold:%s:capture-release:%d", hold.HoldNo, hold.ReleasedAmount),
				Actor:          p.Actor,
				CreatedAt:      now,
			}
			if err := tx.Create(relEntry).Error; err != nil {
				return err
			}
		}

		if effectiveTarget > 0 {
			creditSubject := p.Reason
			if creditSubject == "" {
				creditSubject = fmt.Sprintf("escrow settlement from tenant #%d (%s)", hold.TenantID, hold.HoldNo)
			}
			var targetBalAfter int64
			if effectiveTarget != hold.TenantID {
				dstW.Balance += captureAmt
				targetBalAfter = dstW.Balance
				if err := tx.Model(&Wallet{}).
					Where("tenant_id = ?", effectiveTarget).
					Updates(map[string]any{
						"balance":    dstW.Balance,
						"updated_at": now,
					}).Error; err != nil {
					return err
				}
			} else {
				targetBalAfter = srcW.Balance
			}
			creditEntry := &LedgerEntry{
				TenantID:       effectiveTarget,
				Kind:           "hold_credit",
				Amount:         captureAmt,
				BalanceAfter:   targetBalAfter,
				Service:        p.Service,
				Subject:        creditSubject,
				IdempotencyKey: fmt.Sprintf("hold:%s:credit:%d:%d", hold.HoldNo, effectiveTarget, hold.CapturedAmount),
				Actor:          p.Actor,
				CreatedAt:      now,
			}
			if err := tx.Create(creditEntry).Error; err != nil {
				return err
			}
		}

		out = holdTxResult{
			Duplicate:   false,
			Hold:        hold,
			Balance:     srcW.Balance,
			HeldBalance: srcW.HeldBalance,
		}
		return nil
	})

	if errors.Is(err, errHoldOverdue) && overdueHoldID > 0 {
		_, _ = expireSingleHold(ctx, ormDB, overdueHoldID, now)
		return holdTxResult{}, &holdAPIError{Status: http.StatusConflict, Message: "hold is already expired"}
	}
	return out, err
}

type releaseHoldParams struct {
	IDOrNo  string
	Amount  *int64
	Reason  string
	Service string
	Actor   string
	Claims  *Claims
}

func releaseHold(ctx context.Context, ormDB *gorm.DB, p releaseHoldParams, now time.Time) (holdTxResult, error) {
	var out holdTxResult
	err := ormDB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		hold, err := findHoldByIDOrNo(tx, p.IDOrNo, true)
		if err != nil {
			return err
		}
		if !canAccessHoldTenant(p.Claims, hold.TenantID) {
			return &holdAPIError{Status: http.StatusForbidden, Message: "cannot access hold for another tenant"}
		}

		if hold.Status == holdStatusReleased || hold.Status == holdStatusExpired {
			var w Wallet
			_ = tx.Where("tenant_id = ?", hold.TenantID).First(&w).Error
			out = holdTxResult{
				Duplicate:   true,
				Hold:        hold,
				Balance:     w.Balance,
				HeldBalance: w.HeldBalance,
			}
			return nil
		}
		if hold.Status != holdStatusHeld {
			return &holdAPIError{Status: http.StatusConflict, Message: fmt.Sprintf("hold is already %s", hold.Status)}
		}

		remaining := hold.Amount - hold.CapturedAmount - hold.ReleasedAmount
		if remaining <= 0 {
			return &holdAPIError{Status: http.StatusConflict, Message: "hold has no remaining balance"}
		}

		releaseAmt := remaining
		if p.Amount != nil {
			releaseAmt = *p.Amount
		}
		if releaseAmt <= 0 {
			return &holdAPIError{Status: http.StatusBadRequest, Message: "release amount must be positive"}
		}
		if releaseAmt > remaining {
			return &holdAPIError{Status: http.StatusBadRequest, Message: "release amount exceeds remaining held balance"}
		}

		w, err := ensureAndLockWallet(tx, hold.TenantID)
		if err != nil {
			return err
		}
		w.HeldBalance -= releaseAmt
		if w.HeldBalance < 0 {
			w.HeldBalance = 0
		}
		w.Balance += releaseAmt
		if err := tx.Model(&Wallet{}).
			Where("tenant_id = ?", hold.TenantID).
			Updates(map[string]any{
				"balance":      w.Balance,
				"held_balance": w.HeldBalance,
				"updated_at":   now,
			}).Error; err != nil {
			return err
		}

		hold.ReleasedAmount += releaseAmt
		if hold.Amount-hold.CapturedAmount-hold.ReleasedAmount <= 0 {
			hold.Status = holdStatusReleased
		}
		hold.UpdatedAt = now
		if err := tx.Model(&WalletHold{}).
			Where("id = ?", hold.ID).
			Updates(map[string]any{
				"released_amount": hold.ReleasedAmount,
				"status":          hold.Status,
				"updated_at":      now,
			}).Error; err != nil {
			return err
		}

		subject := p.Reason
		if subject == "" {
			subject = firstNonEmpty(hold.Reason, "release "+hold.HoldNo)
		}
		entry := &LedgerEntry{
			TenantID:       hold.TenantID,
			Kind:           "hold_release",
			Amount:         releaseAmt,
			BalanceAfter:   w.Balance,
			Service:        p.Service,
			Subject:        subject,
			IdempotencyKey: fmt.Sprintf("hold:%s:release:%d", hold.HoldNo, hold.ReleasedAmount),
			Actor:          p.Actor,
			CreatedAt:      now,
		}
		if err := tx.Create(entry).Error; err != nil {
			return err
		}

		out = holdTxResult{
			Duplicate:   false,
			Hold:        hold,
			Balance:     w.Balance,
			HeldBalance: w.HeldBalance,
		}
		return nil
	})
	return out, err
}

func expireSingleHold(ctx context.Context, ormDB *gorm.DB, holdID int64, now time.Time) (bool, error) {
	expired := false
	err := ormDB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var h WalletHold
		if err := lockQuery(tx.Where("id = ?", holdID)).First(&h).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return nil
			}
			return err
		}
		if h.Status != holdStatusHeld || h.OnExpire != holdOnExpireRelease || h.ExpiresAt == nil || h.ExpiresAt.After(now) {
			return nil
		}

		w, err := ensureAndLockWallet(tx, h.TenantID)
		if err != nil {
			return err
		}
		rem := h.Amount - h.CapturedAmount - h.ReleasedAmount
		if rem < 0 {
			rem = 0
		}
		if rem > 0 {
			w.Balance += rem
			w.HeldBalance -= rem
			if w.HeldBalance < 0 {
				w.HeldBalance = 0
			}
			if err := tx.Model(&Wallet{}).
				Where("tenant_id = ?", h.TenantID).
				Updates(map[string]any{
					"balance":      w.Balance,
					"held_balance": w.HeldBalance,
					"updated_at":   now,
				}).Error; err != nil {
				return err
			}
			entry := &LedgerEntry{
				TenantID:       h.TenantID,
				Kind:           "hold_expire",
				Amount:         rem,
				BalanceAfter:   w.Balance,
				Service:        "svc-billing",
				Subject:        fmt.Sprintf("hold expired (%s)", h.HoldNo),
				IdempotencyKey: fmt.Sprintf("hold:%s:expire", h.HoldNo),
				Actor:          "sweeper",
				CreatedAt:      now,
			}
			if err := tx.Create(entry).Error; err != nil {
				return err
			}
		}

		if err := tx.Model(&WalletHold{}).
			Where("id = ?", h.ID).
			Updates(map[string]any{
				"released_amount": h.ReleasedAmount + rem,
				"status":          holdStatusExpired,
				"updated_at":      now,
			}).Error; err != nil {
			return err
		}
		expired = true
		return nil
	})
	return expired, err
}

// SweepExpiredHolds scans and atomically expires overdue holds configured with on_expire='release'.
// Holds with on_expire='manual' are never auto-released.
func SweepExpiredHolds(ctx context.Context, ormDB *gorm.DB, now time.Time) (int, error) {
	if !holdsEnabled() {
		return 0, nil
	}
	var ids []int64
	if err := ormDB.WithContext(ctx).
		Model(&WalletHold{}).
		Where("status = ? AND on_expire = ? AND expires_at IS NOT NULL AND expires_at <= ?",
			holdStatusHeld, holdOnExpireRelease, now.UTC()).
		Order("id ASC").
		Limit(200).
		Pluck("id", &ids).Error; err != nil {
		return 0, err
	}
	swept := 0
	for _, id := range ids {
		ok, err := expireSingleHold(ctx, ormDB, id, now.UTC())
		if err != nil {
			return swept, err
		}
		if ok {
			swept++
		}
	}
	return swept, nil
}

// StartHoldSweeper runs a background goroutine every 30s to release expired auto-release holds.
func StartHoldSweeper(ctx context.Context, ormDB *gorm.DB) {
	go func() {
		ticker := time.NewTicker(30 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if swept, err := SweepExpiredHolds(ctx, ormDB, time.Now().UTC()); err != nil {
					log.Printf("hold sweeper error: %v", err)
				} else if swept > 0 {
					log.Printf("hold sweeper expired %d holds", swept)
				}
			}
		}
	}()
}

func mountHoldRoutes(api *gin.RouterGroup, ormDB *gorm.DB) {
	holds := api.Group("/holds", requireHoldsEnabled())
	holds.POST("", handleCreateHold(ormDB))
	holds.GET("", handleListHolds(ormDB))
	holds.GET("/:id", handleGetHold(ormDB))
	holds.POST("/:id/capture", handleCaptureHold(ormDB))
	holds.POST("/:id/release", handleReleaseHold(ormDB))
}

func bindOptionalJSON(c *gin.Context, dst any) error {
	if c.Request.Body == nil {
		return nil
	}
	err := c.ShouldBindJSON(dst)
	if errors.Is(err, io.EOF) {
		return nil
	}
	return err
}

func handleCreateHold(ormDB *gorm.DB) gin.HandlerFunc {
	return func(c *gin.Context) {
		claims := claimsOf(c)
		if !canHold(claims) {
			c.JSON(http.StatusForbidden, gin.H{"error": "admin or svc-billing:hold scope required"})
			return
		}

		var in struct {
			TenantID            int             `json:"tenantId"`
			Amount              int64           `json:"amount"`
			IdempotencyKey      string          `json:"idempotencyKey"`
			TTLSeconds          int64           `json:"ttlSeconds"`
			OnExpire            string          `json:"onExpire"`
			AllowPartialCapture *bool           `json:"allowPartialCapture"`
			TargetTenantID      int             `json:"targetTenantId"`
			Reason              string          `json:"reason"`
			Metadata            json.RawMessage `json:"metadata"`
		}
		if err := c.ShouldBindJSON(&in); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid json"})
			return
		}
		in.IdempotencyKey = strings.TrimSpace(firstNonEmpty(in.IdempotencyKey, c.GetHeader("Idempotency-Key")))
		if in.Amount <= 0 || in.IdempotencyKey == "" {
			c.JSON(http.StatusBadRequest, gin.H{"error": "positive amount and idempotencyKey are required"})
			return
		}
		if in.TTLSeconds < 0 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "ttlSeconds must be non-negative"})
			return
		}
		if in.TargetTenantID < 0 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "targetTenantId must be non-negative"})
			return
		}

		onExpire := strings.TrimSpace(strings.ToLower(in.OnExpire))
		if onExpire == "" {
			onExpire = holdOnExpireRelease
		}
		if onExpire != holdOnExpireRelease && onExpire != holdOnExpireManual {
			c.JSON(http.StatusBadRequest, gin.H{"error": "onExpire must be 'release' or 'manual'"})
			return
		}

		allowPartial := true
		if in.AllowPartialCapture != nil {
			allowPartial = *in.AllowPartialCapture
		}
		metaJSON, err := normalizeMetadataJSON(in.Metadata)
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}

		tid := resolveTargetTenant(claims, in.TenantID)
		svcName := firstNonEmpty(claims.EffectiveSvc(), "portal")
		actor := firstNonEmpty(claims.Username, claims.EffectiveSvc())

		res, err := createHold(c.Request.Context(), ormDB, createHoldParams{
			TenantID:            tid,
			Amount:              in.Amount,
			IdempotencyKey:      in.IdempotencyKey,
			TTLSeconds:          in.TTLSeconds,
			OnExpire:            onExpire,
			AllowPartialCapture: allowPartial,
			TargetTenantID:      in.TargetTenantID,
			Reason:              strings.TrimSpace(in.Reason),
			Metadata:            metaJSON,
			Service:             svcName,
			Actor:               actor,
		}, time.Now().UTC())
		if errors.Is(err, errInsufficientCredit) {
			c.JSON(http.StatusPaymentRequired, gin.H{
				"error":       "insufficient credits",
				"tenantId":    tid,
				"balance":     res.Balance,
				"heldBalance": res.HeldBalance,
				"required":    in.Amount,
			})
			return
		}
		if err != nil {
			var apiErr *holdAPIError
			if errors.As(err, &apiErr) {
				c.JSON(apiErr.Status, gin.H{"error": apiErr.Message})
				return
			}
			c.JSON(http.StatusInternalServerError, gin.H{"error": "create hold failed"})
			return
		}

		c.JSON(http.StatusOK, gin.H{
			"ok":          true,
			"duplicate":   res.Duplicate,
			"balance":     res.Balance,
			"heldBalance": res.HeldBalance,
			"hold":        toHoldDTO(res.Hold),
		})
	}
}

func handleCaptureHold(ormDB *gorm.DB) gin.HandlerFunc {
	return func(c *gin.Context) {
		claims := claimsOf(c)
		if !canHold(claims) {
			c.JSON(http.StatusForbidden, gin.H{"error": "admin or svc-billing:hold scope required"})
			return
		}

		var in struct {
			Amount           *int64 `json:"amount"`
			ReleaseRemainder *bool  `json:"releaseRemainder"`
			TargetTenantID   int    `json:"targetTenantId"`
			Reason           string `json:"reason"`
		}
		if err := bindOptionalJSON(c, &in); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid json"})
			return
		}

		svcName := firstNonEmpty(claims.EffectiveSvc(), "portal")
		actor := firstNonEmpty(claims.Username, claims.EffectiveSvc())

		res, err := captureHold(c.Request.Context(), ormDB, captureHoldParams{
			IDOrNo:           c.Param("id"),
			Amount:           in.Amount,
			ReleaseRemainder: in.ReleaseRemainder,
			TargetTenantID:   in.TargetTenantID,
			Reason:           strings.TrimSpace(in.Reason),
			Service:          svcName,
			Actor:            actor,
			Claims:           claims,
		}, time.Now().UTC())
		if err != nil {
			var apiErr *holdAPIError
			if errors.As(err, &apiErr) {
				c.JSON(apiErr.Status, gin.H{"error": apiErr.Message})
				return
			}
			c.JSON(http.StatusInternalServerError, gin.H{"error": "capture hold failed"})
			return
		}

		c.JSON(http.StatusOK, gin.H{
			"ok":          true,
			"duplicate":   res.Duplicate,
			"balance":     res.Balance,
			"heldBalance": res.HeldBalance,
			"hold":        toHoldDTO(res.Hold),
		})
	}
}

func handleReleaseHold(ormDB *gorm.DB) gin.HandlerFunc {
	return func(c *gin.Context) {
		claims := claimsOf(c)
		if !canHold(claims) {
			c.JSON(http.StatusForbidden, gin.H{"error": "admin or svc-billing:hold scope required"})
			return
		}

		var in struct {
			Amount *int64 `json:"amount"`
			Reason string `json:"reason"`
		}
		if err := bindOptionalJSON(c, &in); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid json"})
			return
		}

		svcName := firstNonEmpty(claims.EffectiveSvc(), "portal")
		actor := firstNonEmpty(claims.Username, claims.EffectiveSvc())

		res, err := releaseHold(c.Request.Context(), ormDB, releaseHoldParams{
			IDOrNo:  c.Param("id"),
			Amount:  in.Amount,
			Reason:  strings.TrimSpace(in.Reason),
			Service: svcName,
			Actor:   actor,
			Claims:  claims,
		}, time.Now().UTC())
		if err != nil {
			var apiErr *holdAPIError
			if errors.As(err, &apiErr) {
				c.JSON(apiErr.Status, gin.H{"error": apiErr.Message})
				return
			}
			c.JSON(http.StatusInternalServerError, gin.H{"error": "release hold failed"})
			return
		}

		c.JSON(http.StatusOK, gin.H{
			"ok":          true,
			"duplicate":   res.Duplicate,
			"balance":     res.Balance,
			"heldBalance": res.HeldBalance,
			"hold":        toHoldDTO(res.Hold),
		})
	}
}

func handleListHolds(ormDB *gorm.DB) gin.HandlerFunc {
	return func(c *gin.Context) {
		claims := claimsOf(c)
		if !canReadHolds(claims) {
			c.JSON(http.StatusForbidden, gin.H{"error": "svc-billing:read or svc-billing:hold scope required"})
			return
		}
		q := ormDB.WithContext(c.Request.Context()).Model(&WalletHold{})

		if claims.TenantId != 0 {
			q = q.Where("tenant_id = ?", claims.TenantId)
		} else if rawTID := strings.TrimSpace(c.Query("tenantId")); rawTID != "" && (claims.IsSuperAdmin() || claims.TokenType == "service") {
			tid, err := strconv.Atoi(rawTID)
			if err != nil || tid < 0 {
				c.JSON(http.StatusBadRequest, gin.H{"error": "invalid tenantId"})
				return
			}
			q = q.Where("tenant_id = ?", tid)
		} else if !claims.IsSuperAdmin() && claims.TokenType != "service" {
			q = q.Where("tenant_id = ?", claims.TenantId)
		}

		if status := strings.TrimSpace(strings.ToLower(c.Query("status"))); status != "" {
			q = q.Where("status = ?", status)
		}

		limit := 100
		if rawLim := strings.TrimSpace(c.Query("limit")); rawLim != "" {
			if n, err := strconv.Atoi(rawLim); err == nil && n > 0 && n <= 500 {
				limit = n
			}
		}

		var rows []WalletHold
		if err := q.Order("id DESC").Limit(limit).Find(&rows).Error; err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "query holds failed"})
			return
		}

		holds := make([]holdDTO, 0, len(rows))
		for _, h := range rows {
			holds = append(holds, toHoldDTO(h))
		}
		c.JSON(http.StatusOK, gin.H{"holds": holds})
	}
}

func handleGetHold(ormDB *gorm.DB) gin.HandlerFunc {
	return func(c *gin.Context) {
		claims := claimsOf(c)
		if !canReadHolds(claims) {
			c.JSON(http.StatusForbidden, gin.H{"error": "svc-billing:read or svc-billing:hold scope required"})
			return
		}
		h, err := findHoldByIDOrNo(ormDB.WithContext(c.Request.Context()), c.Param("id"), false)
		if err != nil {
			var apiErr *holdAPIError
			if errors.As(err, &apiErr) {
				c.JSON(apiErr.Status, gin.H{"error": apiErr.Message})
				return
			}
			c.JSON(http.StatusInternalServerError, gin.H{"error": "query hold failed"})
			return
		}
		if !canAccessHoldTenant(claims, h.TenantID) {
			c.JSON(http.StatusForbidden, gin.H{"error": "cannot access hold for another tenant"})
			return
		}
		c.JSON(http.StatusOK, gin.H{"hold": toHoldDTO(h)})
	}
}
