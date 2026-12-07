// svc-billing — 多租户额度钱包与原子幂等计量扣费底座服务。
package main

import (
	"context"
	"embed"
	"errors"
	"fmt"
	"io/fs"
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
	"github.com/platfarmai/sdk/go/pfinertia"
	"github.com/platfarmai/sdk/go/pform"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const (
	mount         = "/api/billing"
	consolePrefix = mount + "/console"
	pfUIHead      = `<link rel="stylesheet" href="/platform/ui/v1/pf-ui.css"><link rel="stylesheet" href="/platform/ui/v1/tw.css"><script type="module" src="/platform/ui/v1/pf-ui.js"></script>`
)

//go:embed all:web/dist
var distFS embed.FS

var (
	draining               atomic.Bool
	errInsufficientCredit  = errors.New("insufficient credits")
	errIdempotencyConflict = errors.New("idempotency key conflict")
	errInvalidRefundRef    = errors.New("invalid or non-existent original charge for refund")
	errRefundExceedsCharge = errors.New("refund amount exceeds original charge refundable balance")
)

func main() {
	mustLoadPub()
	ormDB := openDBWithRetry(pform.MustEnvDSN("BILLING_DATABASE_URL"))
	if err := runMigrations(ormDB); err != nil {
		log.Fatalf("migrate: %v", err)
	}

	gin.SetMode(gin.ReleaseMode)
	r, _ := newRouter(ormDB)

	sweeperCtx, stopSweeper := context.WithCancel(context.Background())
	defer stopSweeper()
	StartHoldSweeper(sweeperCtx, ormDB)

	srv := &http.Server{Addr: ":8080", Handler: r}
	go func() {
		log.Println("svc-billing listening on :8080")
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatal(err)
		}
	}()
	ch := make(chan os.Signal, 1)
	signal.Notify(ch, syscall.SIGINT, syscall.SIGTERM)
	<-ch
	draining.Store(true)
	stopSweeper()
	sctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	_ = srv.Shutdown(sctx)
}

type ledgerDTO struct {
	ID             int64  `json:"id"`
	TenantID       int    `json:"tenantId"`
	Kind           string `json:"kind"`
	Amount         int64  `json:"amount"`
	BalanceAfter   int64  `json:"balanceAfter"`
	Service        string `json:"service"`
	Subject        string `json:"subject"`
	IdempotencyKey string `json:"idempotencyKey"`
	Actor          string `json:"actor"`
	CreatedAt      string `json:"createdAt"`
}

func newRouter(ormDB *gorm.DB) (*gin.Engine, *pfinertia.Engine) {
	subFS, err := fs.Sub(distFS, "web/dist")
	if err != nil {
		panic(err)
	}
	inertia := pfinertia.New(pfinertia.Config{
		RootTitle: "PlatFarm 计量与额度",
		BasePath:  consolePrefix,
		DistFS:    subFS,
		EntryName: "src/main.js",
		HeadHTML:  pfUIHead,
	})

	r := gin.New()
	r.Use(gin.Recovery(), inertia.Middleware())

	r.GET("/healthz", func(c *gin.Context) { c.JSON(200, gin.H{"ok": true}) })
	r.GET("/readyz", func(c *gin.Context) {
		if draining.Load() {
			c.JSON(503, gin.H{"error": "draining"})
			return
		}
		c.JSON(200, gin.H{"ok": true})
	})

	r.GET(mount+"/me", func(c *gin.Context) {
		claims, err := identity(c)
		if err != nil {
			c.JSON(401, gin.H{"error": err.Error()})
			return
		}
		c.JSON(200, gin.H{
			"service":  "svc-billing",
			"userId":   claims.UserId,
			"username": claims.Username,
			"role":     claims.Role,
			"tenantId": claims.TenantId,
		})
	})

	mountConsole(r, inertia, ormDB)

	api := r.Group(mount, func(c *gin.Context) {
		claims, err := identity(c)
		if err != nil {
			c.AbortWithStatusJSON(401, gin.H{"error": err.Error()})
			return
		}
		c.Set("claims", claims)
	})
	api.GET("/wallet", handleGetWallet(ormDB))
	api.POST("/topup", handleMutate(ormDB, "topup"))
	api.POST("/charge", handleMutate(ormDB, "charge"))
	api.POST("/refund", handleMutate(ormDB, "refund"))
	mountHoldRoutes(api, ormDB)

	return r, inertia
}

type txResult struct {
	Duplicate bool
	Balance   int64
	EntryID   int64
}

type refundRef struct {
	RequireRef             bool
	OriginalIdempotencyKey string
	RefEntryID             int64
}

// applyLedgerMutation 在单库事务 + 行级锁（Postgres FOR UPDATE）内完成租户级幂等判重与余额扣减/充值/原单退款。
func applyLedgerMutation(ctx context.Context, ormDB *gorm.DB, tenantID int, kind string, amount int64, svcName, subject, idemKey, actor string, ref *refundRef) (txResult, error) {
	var out txResult
	err := ormDB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var existing LedgerEntry
		if err := tx.Where("tenant_id = ? AND idempotency_key = ?", tenantID, idemKey).First(&existing).Error; err == nil {
			if existing.Kind != kind || existing.Amount != amount {
				return errIdempotencyConflict
			}
			out = txResult{Duplicate: true, Balance: existing.BalanceAfter, EntryID: existing.ID}
			return nil
		}

		// 确保租户钱包行已存在，再加行级排他锁防并发超扣/超退
		if err := tx.Clauses(clause.OnConflict{
			Columns:   []clause.Column{{Name: "tenant_id"}},
			DoNothing: true,
		}).Create(&Wallet{TenantID: tenantID, Balance: 0}).Error; err != nil {
			return err
		}

		var w Wallet
		q := tx.Where("tenant_id = ?", tenantID)
		if tx.Dialector != nil && tx.Dialector.Name() == "postgres" {
			q = q.Clauses(clause.Locking{Strength: "UPDATE"})
		}
		if err := q.First(&w).Error; err != nil {
			return err
		}

		var resolvedRefID *int64
		if kind == "refund" && ref != nil && (ref.RequireRef || ref.OriginalIdempotencyKey != "" || ref.RefEntryID > 0) {
			cq := tx.Where("tenant_id = ? AND kind = ?", tenantID, "charge")
			hasFilter := false
			if ref.OriginalIdempotencyKey != "" {
				cq = cq.Where("idempotency_key = ?", ref.OriginalIdempotencyKey)
				hasFilter = true
			}
			if ref.RefEntryID > 0 {
				cq = cq.Where("id = ?", ref.RefEntryID)
				hasFilter = true
			}
			if !hasFilter {
				return errInvalidRefundRef
			}
			var origCharge LedgerEntry
			if err := cq.First(&origCharge).Error; err != nil {
				return errInvalidRefundRef
			}
			if amount > origCharge.Amount {
				return errRefundExceedsCharge
			}
			var alreadyRefunded int64
			_ = tx.Model(&LedgerEntry{}).
				Where("tenant_id = ? AND kind = ? AND ref_entry_id = ?", tenantID, "refund", origCharge.ID).
				Select("COALESCE(SUM(amount), 0)").
				Scan(&alreadyRefunded).Error
			if alreadyRefunded+amount > origCharge.Amount {
				return errRefundExceedsCharge
			}
			cid := origCharge.ID
			resolvedRefID = &cid
		}

		nextBalance := w.Balance
		switch kind {
		case "topup", "refund":
			nextBalance += amount
		case "charge":
			if w.Balance < amount {
				out.Balance = w.Balance
				return errInsufficientCredit
			}
			nextBalance -= amount
		default:
			return fmt.Errorf("unknown kind %q", kind)
		}

		now := time.Now().UTC()
		if err := tx.Model(&Wallet{}).
			Where("tenant_id = ?", tenantID).
			Updates(map[string]any{"balance": nextBalance, "updated_at": now}).Error; err != nil {
			return err
		}

		entry := &LedgerEntry{
			TenantID:       tenantID,
			Kind:           kind,
			Amount:         amount,
			BalanceAfter:   nextBalance,
			Service:        svcName,
			Subject:        subject,
			IdempotencyKey: idemKey,
			RefEntryID:     resolvedRefID,
			Actor:          actor,
			CreatedAt:      now,
		}
		if err := tx.Create(entry).Error; err != nil {
			return err
		}
		out = txResult{Duplicate: false, Balance: nextBalance, EntryID: entry.ID}
		return nil
	})
	return out, err
}

func queryWalletView(ctx context.Context, ormDB *gorm.DB, tenantID int) (int64, int64, []ledgerDTO, error) {
	var w Wallet
	_ = ormDB.WithContext(ctx).Where("tenant_id = ?", tenantID).First(&w).Error

	var rows []LedgerEntry
	if err := ormDB.WithContext(ctx).
		Where("tenant_id = ?", tenantID).
		Order("id DESC").
		Limit(200).
		Find(&rows).Error; err != nil {
		return 0, 0, nil, err
	}
	entries := make([]ledgerDTO, 0, len(rows))
	for _, r := range rows {
		ts := ""
		if !r.CreatedAt.IsZero() {
			ts = r.CreatedAt.UTC().Format(time.RFC3339)
		}
		entries = append(entries, ledgerDTO{
			ID:             r.ID,
			TenantID:       r.TenantID,
			Kind:           r.Kind,
			Amount:         r.Amount,
			BalanceAfter:   r.BalanceAfter,
			Service:        r.Service,
			Subject:        r.Subject,
			IdempotencyKey: r.IdempotencyKey,
			Actor:          r.Actor,
			CreatedAt:      ts,
		})
	}
	return w.Balance, w.HeldBalance, entries, nil
}

func resolveTargetTenant(claims *Claims, requested int) int {
	if claims == nil {
		return 0
	}
	if claims.TenantId != 0 {
		return claims.TenantId
	}
	if (claims.IsSuperAdmin() || claims.TokenType == "service") && requested >= 0 {
		return requested
	}
	return claims.TenantId
}

func canRead(claims *Claims) bool {
	if claims == nil {
		return false
	}
	if claims.TokenType == "service" {
		return claims.HasScope("svc-billing:read")
	}
	return true
}

func canCharge(claims *Claims) bool {
	if claims == nil {
		return false
	}
	if claims.Role == "admin" {
		return true
	}
	if claims.TokenType == "service" || claims.CallerSvc != "" {
		return claims.HasScope("svc-billing:charge")
	}
	return false
}

func canTopup(claims *Claims) bool {
	if claims == nil {
		return false
	}
	if claims.Role == "admin" {
		return true
	}
	if claims.TokenType == "service" || claims.CallerSvc != "" {
		return claims.HasScope("svc-billing:topup")
	}
	return false
}

func handleGetWallet(ormDB *gorm.DB) gin.HandlerFunc {
	return func(c *gin.Context) {
		claims := claimsOf(c)
		if !canRead(claims) {
			c.JSON(403, gin.H{"error": "svc-billing:read scope required"})
			return
		}
		reqTID, _ := strconv.Atoi(c.DefaultQuery("tenantId", "0"))
		tid := resolveTargetTenant(claims, reqTID)
		bal, heldBal, entries, err := queryWalletView(c.Request.Context(), ormDB, tid)
		if err != nil {
			c.JSON(500, gin.H{"error": "query failed"})
			return
		}
		c.JSON(200, gin.H{
			"tenantId":    tid,
			"balance":     bal,
			"heldBalance": heldBal,
			"entries":     entries,
		})
	}
}

func handleMutate(ormDB *gorm.DB, kind string) gin.HandlerFunc {
	return func(c *gin.Context) {
		claims := claimsOf(c)
		switch kind {
		case "topup":
			if !canTopup(claims) {
				c.JSON(403, gin.H{"error": "admin or svc-billing:topup scope required"})
				return
			}
		case "charge":
			if !canCharge(claims) {
				c.JSON(403, gin.H{"error": "admin or svc-billing:charge scope required"})
				return
			}
		case "refund":
			if !canTopup(claims) && !canCharge(claims) {
				c.JSON(403, gin.H{"error": "admin, svc-billing:topup, or svc-billing:charge scope required"})
				return
			}
		}

		var in struct {
			TenantID               int    `json:"tenantId"`
			Amount                 int64  `json:"amount"`
			Subject                string `json:"subject"`
			IdempotencyKey         string `json:"idempotencyKey"`
			OriginalIdempotencyKey string `json:"originalIdempotencyKey"`
			RefEntryID             int64  `json:"refEntryId"`
		}
		if err := c.ShouldBindJSON(&in); err != nil {
			c.JSON(400, gin.H{"error": "invalid json"})
			return
		}
		in.IdempotencyKey = strings.TrimSpace(firstNonEmpty(in.IdempotencyKey, c.GetHeader("Idempotency-Key")))
		in.OriginalIdempotencyKey = strings.TrimSpace(in.OriginalIdempotencyKey)
		if in.Amount <= 0 || in.IdempotencyKey == "" {
			c.JSON(400, gin.H{"error": "positive amount and idempotencyKey are required"})
			return
		}

		var ref *refundRef
		if kind == "refund" {
			hasTopupAuth := canTopup(claims) && (claims.IsSuperAdmin() || claims.TokenType == "service" || claims.TenantId == resolveTargetTenant(claims, in.TenantID))
			// Note: tenant-level Role=="admin" without superadmin/topup-service MUST also reference a real prior charge to refund,
			// preventing tenant admins or charge-only services from minting arbitrary credits via /refund!
			hasUnrestrictedRefund := claims.IsSuperAdmin() || ((claims.TokenType == "service" || claims.CallerSvc != "") && claims.HasScope("svc-billing:topup"))
			_ = hasTopupAuth
			if !hasUnrestrictedRefund && in.OriginalIdempotencyKey == "" && in.RefEntryID <= 0 {
				c.JSON(403, gin.H{"error": "svc-billing:topup scope or originalIdempotencyKey/refEntryId required for refund"})
				return
			}
			ref = &refundRef{
				RequireRef:             !hasUnrestrictedRefund,
				OriginalIdempotencyKey: in.OriginalIdempotencyKey,
				RefEntryID:             in.RefEntryID,
			}
		}

		tid := resolveTargetTenant(claims, in.TenantID)
		svcName := claims.EffectiveSvc()
		actor := claims.Username
		if svcName == "" {
			svcName = "portal"
		}
		if actor == "" {
			actor = claims.EffectiveSvc()
		}

		res, err := applyLedgerMutation(c.Request.Context(), ormDB, tid, kind, in.Amount, svcName, strings.TrimSpace(in.Subject), in.IdempotencyKey, actor, ref)
		if errors.Is(err, errInsufficientCredit) {
			c.JSON(http.StatusPaymentRequired, gin.H{
				"error":    "insufficient credits",
				"tenantId": tid,
				"balance":  res.Balance,
				"required": in.Amount,
			})
			return
		}
		if errors.Is(err, errIdempotencyConflict) {
			c.JSON(http.StatusConflict, gin.H{"error": err.Error()})
			return
		}
		if errors.Is(err, errInvalidRefundRef) {
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}
		if errors.Is(err, errRefundExceedsCharge) {
			c.JSON(http.StatusConflict, gin.H{"error": err.Error()})
			return
		}
		if err != nil {
			c.JSON(500, gin.H{"error": "ledger mutation failed"})
			return
		}
		c.JSON(200, gin.H{
			"ok":        true,
			"duplicate": res.Duplicate,
			"tenantId":  tid,
			"balance":   res.Balance,
			"entryId":   res.EntryID,
		})
	}
}

func mountConsole(r *gin.Engine, inertia *pfinertia.Engine, ormDB *gorm.DB) {
	inertia.MountStatic(r)

	renderConsole := func(c *gin.Context) {
		claims := consoleClaims(c)
		reqTID, _ := strconv.Atoi(c.DefaultQuery("tenantId", "0"))
		tid := resolveTargetTenant(claims, reqTID)

		authProp := gin.H{
			"authenticated": claims != nil,
			"isAdmin":       claims != nil && claims.Role == "admin",
		}
		if claims != nil {
			authProp["userId"] = claims.UserId
			authProp["username"] = claims.Username
			authProp["role"] = claims.Role
			authProp["tenantId"] = claims.TenantId
		}

		inertia.Render(c, "Console/Index", pfinertia.Props{
			"auth":     authProp,
			"tenantId": tid,
			"wallet": pfinertia.LazyOnVisit(func(c *gin.Context) (any, error) {
				if claims == nil {
					return gin.H{"balance": 0, "heldBalance": 0, "entries": []ledgerDTO{}}, nil
				}
				bal, heldBal, entries, err := queryWalletView(c.Request.Context(), ormDB, tid)
				if err != nil {
					return nil, err
				}
				return gin.H{"balance": bal, "heldBalance": heldBal, "entries": entries}, nil
			}),
		})
	}

	r.GET(consolePrefix, renderConsole)
	r.GET(consolePrefix+"/", renderConsole)

	r.POST(consolePrefix+"/topup", func(c *gin.Context) {
		claims, err := identity(c)
		if err != nil {
			c.AbortWithStatusJSON(401, gin.H{"error": err.Error()})
			return
		}
		if claims.Role != "admin" {
			c.AbortWithStatusJSON(403, gin.H{"error": "admin required"})
			return
		}
		var in struct {
			TenantID int    `json:"tenantId"`
			Amount   int64  `json:"amount"`
			Subject  string `json:"subject"`
		}
		if err := c.ShouldBindJSON(&in); err != nil || in.Amount <= 0 {
			if pfinertia.IsInertia(c) {
				inertia.SetFlash(c, "error", "充值额度须为正整数")
				inertia.Redirect(c, consoleBackURL(c))
				return
			}
			c.JSON(400, gin.H{"error": "positive amount required"})
			return
		}
		tid := resolveTargetTenant(claims, in.TenantID)
		idem := fmt.Sprintf("console-topup-%d-%d", tid, time.Now().UnixNano())
		if _, err := applyLedgerMutation(c.Request.Context(), ormDB, tid, "topup", in.Amount, "console", strings.TrimSpace(in.Subject), idem, claims.Username, nil); err != nil {
			if pfinertia.IsInertia(c) {
				inertia.SetFlash(c, "error", "充值失败")
				inertia.Redirect(c, consoleBackURL(c))
				return
			}
			c.JSON(500, gin.H{"error": "topup failed"})
			return
		}
		if pfinertia.IsInertia(c) {
			inertia.SetFlash(c, "success", fmt.Sprintf("已为租户 #%d 充值 %d 额度", tid, in.Amount))
			inertia.Redirect(c, consoleBackURL(c))
			return
		}
		c.JSON(200, gin.H{"ok": true})
	})
}

func consoleBackURL(c *gin.Context) string {
	ref := strings.TrimSpace(c.GetHeader("Referer"))
	if idx := strings.Index(ref, consolePrefix); idx >= 0 {
		return ref[idx:]
	}
	return consolePrefix
}

func claimsOf(c *gin.Context) *Claims { return c.MustGet("claims").(*Claims) }

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

func openDBWithRetry(dsn string) *gorm.DB {
	for i := 0; i < 30; i++ {
		ormDB, err := pform.Open(dsn)
		if err == nil {
			if sqlDB, dbErr := ormDB.DB(); dbErr == nil && sqlDB.Ping() == nil {
				return ormDB
			}
		}
		log.Printf("waiting for database (%d/30)", i+1)
		time.Sleep(2 * time.Second)
	}
	log.Fatal("database unreachable")
	return nil
}

func mustEnv(name string) string {
	v := os.Getenv(name)
	if v == "" {
		log.Fatalf("%s is required", name)
	}
	return v
}
