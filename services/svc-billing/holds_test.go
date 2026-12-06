package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/platfarmai/sdk/go/pfauth"
	"github.com/platfarmai/sdk/go/pform"
	"gorm.io/gorm"
)

type holdRespBody struct {
	OK          bool    `json:"ok"`
	Duplicate   bool    `json:"duplicate"`
	Balance     int64   `json:"balance"`
	HeldBalance int64   `json:"heldBalance"`
	Hold        holdDTO `json:"hold"`
	Error       string  `json:"error"`
}

type walletRespBody struct {
	TenantID    int         `json:"tenantId"`
	Balance     int64       `json:"balance"`
	HeldBalance int64       `json:"heldBalance"`
	Entries     []ledgerDTO `json:"entries"`
}

func setupHoldsTestEnv(t *testing.T) (*gin.Engine, *gorm.DB, string, string, string) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	priv := setupTestAuth(t)

	adminTok := signTestToken(t, priv, pfauth.Claims{
		TokenType: "access",
		UserId:    1,
		Username:  "admin",
		Role:      "admin",
		TenantId:  0,
	})
	holdSvcTok := signTestToken(t, priv, pfauth.Claims{
		TokenType: "service",
		Svc:       "svc-escrow",
		TenantId:  0,
		Scopes:    []string{"svc-billing:hold"},
	})
	chargeOnlyTok := signTestToken(t, priv, pfauth.Claims{
		TokenType: "service",
		Svc:       "svc-meter",
		TenantId:  0,
		Scopes:    []string{"svc-billing:charge"},
	})

	ormDB, err := pform.Open(":memory:")
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	if err := runMigrations(ormDB); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	r, _ := newRouter(ormDB)
	return r, ormDB, adminTok, holdSvcTok, chargeOnlyTok
}

func doJSONReq(t *testing.T, r *gin.Engine, method, path, tok string, payload any) *httptest.ResponseRecorder {
	t.Helper()
	var bodyReader *bytes.Reader
	if payload != nil {
		raw, err := json.Marshal(payload)
		if err != nil {
			t.Fatalf("marshal payload: %v", err)
		}
		bodyReader = bytes.NewReader(raw)
	} else {
		bodyReader = bytes.NewReader(nil)
	}
	req := httptest.NewRequest(method, path, bodyReader)
	req.Header.Set("Authorization", "Bearer "+tok)
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

func topupTenant(t *testing.T, r *gin.Engine, adminTok string, tenantID int, amount int64, key string) {
	t.Helper()
	w := doJSONReq(t, r, http.MethodPost, "/api/billing/topup", adminTok, map[string]any{
		"tenantId":       tenantID,
		"amount":         amount,
		"subject":        "seed balance",
		"idempotencyKey": key,
	})
	if w.Code != http.StatusOK {
		t.Fatalf("topup tenant %d failed: %d %s", tenantID, w.Code, w.Body.String())
	}
}

func getWallet(t *testing.T, r *gin.Engine, tok string, tenantID int) walletRespBody {
	t.Helper()
	w := doJSONReq(t, r, http.MethodGet, fmt.Sprintf("/api/billing/wallet?tenantId=%d", tenantID), tok, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("get wallet %d failed: %d %s", tenantID, w.Code, w.Body.String())
	}
	var out walletRespBody
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode wallet: %v", err)
	}
	return out
}

func TestHoldFullCaptureAndIdempotency(t *testing.T) {
	r, _, adminTok, holdSvcTok, chargeOnlyTok := setupHoldsTestEnv(t)
	topupTenant(t, r, adminTok, 1, 500, "topup-full-1")

	// Scope check: charge-only service token must get 403 on holds
	forbidW := doJSONReq(t, r, http.MethodPost, "/api/billing/holds", chargeOnlyTok, map[string]any{
		"tenantId":       1,
		"amount":         100,
		"idempotencyKey": "hold-forbid",
	})
	if forbidW.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for missing hold scope, got %d: %s", forbidW.Code, forbidW.Body.String())
	}

	// Create hold for 200
	createPayload := map[string]any{
		"tenantId":       1,
		"amount":         200,
		"idempotencyKey": "hold-full-1",
		"reason":         "order #1001",
		"metadata":       map[string]any{"orderId": "1001"},
	}
	w1 := doJSONReq(t, r, http.MethodPost, "/api/billing/holds", holdSvcTok, createPayload)
	if w1.Code != http.StatusOK {
		t.Fatalf("create hold failed: %d %s", w1.Code, w1.Body.String())
	}
	var created holdRespBody
	_ = json.Unmarshal(w1.Body.Bytes(), &created)
	if !created.OK || created.Duplicate || created.Balance != 300 || created.HeldBalance != 200 {
		t.Fatalf("unexpected create result: %+v", created)
	}
	if created.Hold.Status != "held" || created.Hold.RemainingAmount != 200 || !strings.HasPrefix(created.Hold.HoldNo, "hld_") {
		t.Fatalf("unexpected hold dto: %+v", created.Hold)
	}

	// Replay with same idempotencyKey -> 200 idempotent, no double freeze!
	w2 := doJSONReq(t, r, http.MethodPost, "/api/billing/holds", holdSvcTok, createPayload)
	if w2.Code != http.StatusOK {
		t.Fatalf("replay hold failed: %d %s", w2.Code, w2.Body.String())
	}
	var replayed holdRespBody
	_ = json.Unmarshal(w2.Body.Bytes(), &replayed)
	if !replayed.Duplicate || replayed.Hold.ID != created.Hold.ID || replayed.Balance != 300 || replayed.HeldBalance != 200 {
		t.Fatalf("unexpected replay result: %+v", replayed)
	}

	// GET wallet exposes both balance and heldBalance
	wv := getWallet(t, r, adminTok, 1)
	if wv.Balance != 300 || wv.HeldBalance != 200 {
		t.Fatalf("wallet mismatch after hold: balance=%d held=%d", wv.Balance, wv.HeldBalance)
	}

	// GET hold by holdNo & list holds
	getW := doJSONReq(t, r, http.MethodGet, "/api/billing/holds/"+created.Hold.HoldNo, holdSvcTok, nil)
	if getW.Code != http.StatusOK || !strings.Contains(getW.Body.String(), created.Hold.HoldNo) {
		t.Fatalf("get hold failed: %d %s", getW.Code, getW.Body.String())
	}
	listW := doJSONReq(t, r, http.MethodGet, "/api/billing/holds?tenantId=1&status=held", holdSvcTok, nil)
	if listW.Code != http.StatusOK || !strings.Contains(listW.Body.String(), created.Hold.HoldNo) {
		t.Fatalf("list holds failed: %d %s", listW.Code, listW.Body.String())
	}

	// Full capture (empty body defaults to full remaining)
	capW := doJSONReq(t, r, http.MethodPost, fmt.Sprintf("/api/billing/holds/%d/capture", created.Hold.ID), holdSvcTok, nil)
	if capW.Code != http.StatusOK {
		t.Fatalf("capture hold failed: %d %s", capW.Code, capW.Body.String())
	}
	var capRes holdRespBody
	_ = json.Unmarshal(capW.Body.Bytes(), &capRes)
	if capRes.Duplicate || capRes.Balance != 300 || capRes.HeldBalance != 0 || capRes.Hold.Status != "captured" || capRes.Hold.CapturedAmount != 200 || capRes.Hold.RemainingAmount != 0 {
		t.Fatalf("unexpected capture result: %+v", capRes)
	}

	// Capture replay -> idempotent 200 duplicate:true
	capReplayW := doJSONReq(t, r, http.MethodPost, "/api/billing/holds/"+created.Hold.HoldNo+"/capture", holdSvcTok, map[string]any{})
	if capReplayW.Code != http.StatusOK {
		t.Fatalf("capture replay failed: %d %s", capReplayW.Code, capReplayW.Body.String())
	}
	var capReplay holdRespBody
	_ = json.Unmarshal(capReplayW.Body.Bytes(), &capReplay)
	if !capReplay.Duplicate || capReplay.Hold.Status != "captured" || capReplay.Balance != 300 || capReplay.HeldBalance != 0 {
		t.Fatalf("unexpected capture replay: %+v", capReplay)
	}
}

func TestHoldPartialCaptureAndAutoReleaseRemainder(t *testing.T) {
	r, _, adminTok, holdSvcTok, _ := setupHoldsTestEnv(t)
	topupTenant(t, r, adminTok, 1, 100, "topup-ai-1")

	// AI token metering: hold 100, capture 37, auto-release 63
	createW := doJSONReq(t, r, http.MethodPost, "/api/billing/holds", holdSvcTok, map[string]any{
		"tenantId":       1,
		"amount":         100,
		"idempotencyKey": "ai-run-1",
		"reason":         "llm pre-auth",
	})
	if createW.Code != http.StatusOK {
		t.Fatalf("create hold failed: %d %s", createW.Code, createW.Body.String())
	}
	var created holdRespBody
	_ = json.Unmarshal(createW.Body.Bytes(), &created)
	if created.Balance != 0 || created.HeldBalance != 100 {
		t.Fatalf("expected balance=0 held=100, got %+v", created)
	}

	capW := doJSONReq(t, r, http.MethodPost, "/api/billing/holds/"+created.Hold.HoldNo+"/capture", holdSvcTok, map[string]any{
		"amount": 37,
		"reason": "actual token usage",
	})
	if capW.Code != http.StatusOK {
		t.Fatalf("partial capture failed: %d %s", capW.Code, capW.Body.String())
	}
	var capRes holdRespBody
	_ = json.Unmarshal(capW.Body.Bytes(), &capRes)
	if capRes.Balance != 63 || capRes.HeldBalance != 0 || capRes.Hold.Status != "captured" ||
		capRes.Hold.CapturedAmount != 37 || capRes.Hold.ReleasedAmount != 63 || capRes.Hold.RemainingAmount != 0 {
		t.Fatalf("unexpected partial capture result: %+v", capRes)
	}

	// Verify allowPartialCapture=false rejects partial capture with 400
	allowFalse := false
	strictW := doJSONReq(t, r, http.MethodPost, "/api/billing/holds", holdSvcTok, map[string]any{
		"tenantId":            1,
		"amount":              50,
		"idempotencyKey":      "strict-hold-1",
		"allowPartialCapture": allowFalse,
	})
	if strictW.Code != http.StatusOK {
		t.Fatalf("create strict hold failed: %d %s", strictW.Code, strictW.Body.String())
	}
	var strictCreated holdRespBody
	_ = json.Unmarshal(strictW.Body.Bytes(), &strictCreated)

	badCapW := doJSONReq(t, r, http.MethodPost, "/api/billing/holds/"+strictCreated.Hold.HoldNo+"/capture", holdSvcTok, map[string]any{
		"amount": 20,
	})
	if badCapW.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for disallowed partial capture, got %d: %s", badCapW.Code, badCapW.Body.String())
	}
}

func TestHoldP2PEscrowCapture(t *testing.T) {
	r, _, adminTok, holdSvcTok, _ := setupHoldsTestEnv(t)
	topupTenant(t, r, adminTok, 1, 1000, "topup-buyer-1")

	// Buyer (tenant 1) freezes 450 in escrow targeting Seller (tenant 2)
	createW := doJSONReq(t, r, http.MethodPost, "/api/billing/holds", holdSvcTok, map[string]any{
		"tenantId":       1,
		"amount":         450,
		"idempotencyKey": "escrow-order-77",
		"targetTenantId": 2,
		"onExpire":       "manual",
		"reason":         "escrow for item #77",
	})
	if createW.Code != http.StatusOK {
		t.Fatalf("create escrow hold failed: %d %s", createW.Code, createW.Body.String())
	}
	var created holdRespBody
	_ = json.Unmarshal(createW.Body.Bytes(), &created)
	if created.Balance != 550 || created.HeldBalance != 450 || created.Hold.TargetTenantID != 2 {
		t.Fatalf("unexpected escrow hold: %+v", created)
	}

	// Capture settles atomically to tenant 2
	capW := doJSONReq(t, r, http.MethodPost, "/api/billing/holds/"+created.Hold.HoldNo+"/capture", holdSvcTok, map[string]any{
		"reason": "buyer confirmed delivery",
	})
	if capW.Code != http.StatusOK {
		t.Fatalf("capture escrow hold failed: %d %s", capW.Code, capW.Body.String())
	}
	var capRes holdRespBody
	_ = json.Unmarshal(capW.Body.Bytes(), &capRes)
	if capRes.Balance != 550 || capRes.HeldBalance != 0 || capRes.Hold.Status != "captured" {
		t.Fatalf("unexpected escrow capture: %+v", capRes)
	}

	// Check seller wallet (tenant 2) was credited 450 with counterparty ledger row
	seller := getWallet(t, r, adminTok, 2)
	if seller.Balance != 450 || seller.HeldBalance != 0 {
		t.Fatalf("expected seller balance=450 held=0, got balance=%d held=%d", seller.Balance, seller.HeldBalance)
	}
	foundCredit := false
	for _, e := range seller.Entries {
		if e.Kind == "hold_credit" && e.Amount == 450 && e.BalanceAfter == 450 {
			foundCredit = true
			break
		}
	}
	if !foundCredit {
		t.Fatalf("expected hold_credit ledger entry for seller, got: %+v", seller.Entries)
	}
}

func TestHoldReleaseFullAndIdempotent(t *testing.T) {
	r, _, adminTok, holdSvcTok, _ := setupHoldsTestEnv(t)
	topupTenant(t, r, adminTok, 1, 300, "topup-rel-1")

	createW := doJSONReq(t, r, http.MethodPost, "/api/billing/holds", holdSvcTok, map[string]any{
		"tenantId":       1,
		"amount":         120,
		"idempotencyKey": "hold-rel-1",
		"reason":         "temp reservation",
	})
	if createW.Code != http.StatusOK {
		t.Fatalf("create hold failed: %d %s", createW.Code, createW.Body.String())
	}
	var created holdRespBody
	_ = json.Unmarshal(createW.Body.Bytes(), &created)

	relW := doJSONReq(t, r, http.MethodPost, "/api/billing/holds/"+created.Hold.HoldNo+"/release", holdSvcTok, map[string]any{
		"reason": "order cancelled",
	})
	if relW.Code != http.StatusOK {
		t.Fatalf("release hold failed: %d %s", relW.Code, relW.Body.String())
	}
	var relRes holdRespBody
	_ = json.Unmarshal(relW.Body.Bytes(), &relRes)
	if relRes.Duplicate || relRes.Balance != 300 || relRes.HeldBalance != 0 || relRes.Hold.Status != "released" || relRes.Hold.ReleasedAmount != 120 {
		t.Fatalf("unexpected release result: %+v", relRes)
	}

	// Second release is idempotent
	relW2 := doJSONReq(t, r, http.MethodPost, "/api/billing/holds/"+created.Hold.HoldNo+"/release", holdSvcTok, nil)
	if relW2.Code != http.StatusOK {
		t.Fatalf("second release failed: %d %s", relW2.Code, relW2.Body.String())
	}
	var relRes2 holdRespBody
	_ = json.Unmarshal(relW2.Body.Bytes(), &relRes2)
	if !relRes2.Duplicate || relRes2.Balance != 300 || relRes2.HeldBalance != 0 {
		t.Fatalf("unexpected second release: %+v", relRes2)
	}
}

func TestHoldTTLExpirySweepPolicy(t *testing.T) {
	r, ormDB, adminTok, holdSvcTok, _ := setupHoldsTestEnv(t)
	topupTenant(t, r, adminTok, 1, 500, "topup-exp-1")

	// Hold A: onExpire="release", ttlSeconds=10
	wA := doJSONReq(t, r, http.MethodPost, "/api/billing/holds", holdSvcTok, map[string]any{
		"tenantId":       1,
		"amount":         200,
		"idempotencyKey": "hold-exp-auto",
		"ttlSeconds":     10,
		"onExpire":       "release",
	})
	if wA.Code != http.StatusOK {
		t.Fatalf("create auto-release hold failed: %d %s", wA.Code, wA.Body.String())
	}
	var holdA holdRespBody
	_ = json.Unmarshal(wA.Body.Bytes(), &holdA)

	// Hold B: onExpire="manual", ttlSeconds=10 (must NEVER auto-release!)
	wB := doJSONReq(t, r, http.MethodPost, "/api/billing/holds", holdSvcTok, map[string]any{
		"tenantId":       1,
		"amount":         150,
		"idempotencyKey": "hold-exp-manual",
		"ttlSeconds":     10,
		"onExpire":       "manual",
	})
	if wB.Code != http.StatusOK {
		t.Fatalf("create manual hold failed: %d %s", wB.Code, wB.Body.String())
	}
	var holdB holdRespBody
	_ = json.Unmarshal(wB.Body.Bytes(), &holdB)

	// Balance should now be 150 available, 350 held
	wv := getWallet(t, r, adminTok, 1)
	if wv.Balance != 150 || wv.HeldBalance != 350 {
		t.Fatalf("expected balance=150 held=350, got %+v", wv)
	}

	// Simulate time advancing past TTL (+1 minute) and run sweeper
	futureNow := time.Now().UTC().Add(1 * time.Minute)
	swept, err := SweepExpiredHolds(context.Background(), ormDB, futureNow)
	if err != nil {
		t.Fatalf("SweepExpiredHolds failed: %v", err)
	}
	if swept != 1 {
		t.Fatalf("expected exactly 1 swept hold (auto-release only), got %d", swept)
	}

	// Verify Hold A is expired and its 200 returned; Hold B remains held with 150 frozen!
	wvAfter := getWallet(t, r, adminTok, 1)
	if wvAfter.Balance != 350 || wvAfter.HeldBalance != 150 {
		t.Fatalf("expected balance=350 held=150 after sweep, got balance=%d held=%d", wvAfter.Balance, wvAfter.HeldBalance)
	}

	var dbA, dbB WalletHold
	_ = ormDB.Where("id = ?", holdA.Hold.ID).First(&dbA).Error
	_ = ormDB.Where("id = ?", holdB.Hold.ID).First(&dbB).Error
	if dbA.Status != "expired" || dbA.ReleasedAmount != 200 {
		t.Fatalf("expected hold A expired & released=200, got %+v", dbA)
	}
	if dbB.Status != "held" || dbB.ReleasedAmount != 0 {
		t.Fatalf("expected manual hold B to remain held, got %+v", dbB)
	}

	// Also verify lazy expiry during POST /api/billing/holds unblocks balance when an auto-release hold is already overdue
	past := time.Now().UTC().Add(-5 * time.Minute)
	wC := doJSONReq(t, r, http.MethodPost, "/api/billing/holds", holdSvcTok, map[string]any{
		"tenantId":       1,
		"amount":         300,
		"idempotencyKey": "hold-lazy-stale",
		"ttlSeconds":     60,
		"onExpire":       "release",
	})
	if wC.Code != http.StatusOK {
		t.Fatalf("create hold C failed: %d %s", wC.Code, wC.Body.String())
	}
	var holdC holdRespBody
	_ = json.Unmarshal(wC.Body.Bytes(), &holdC)
	// Force hold C expires_at into the past directly in DB
	if err := ormDB.Model(&WalletHold{}).Where("id = ?", holdC.Hold.ID).Update("expires_at", past).Error; err != nil {
		t.Fatalf("backdate hold C: %v", err)
	}
	// Available balance is currently 50, but creating a new hold of 250 should succeed via lazy expiry of hold C (300)!
	wD := doJSONReq(t, r, http.MethodPost, "/api/billing/holds", holdSvcTok, map[string]any{
		"tenantId":       1,
		"amount":         250,
		"idempotencyKey": "hold-lazy-new",
	})
	if wD.Code != http.StatusOK {
		t.Fatalf("expected lazy expiry to unblock new hold, got %d: %s", wD.Code, wD.Body.String())
	}
	var holdD holdRespBody
	_ = json.Unmarshal(wD.Body.Bytes(), &holdD)
	if holdD.Balance != 100 || holdD.HeldBalance != 400 {
		t.Fatalf("expected balance=100 held=400 (150 manual + 250 new), got %+v", holdD)
	}
}

func TestHoldFeatureFlagDisabled(t *testing.T) {
	t.Setenv("BILLING_HOLDS_ENABLED", "false")
	r, _, adminTok, holdSvcTok, chargeOnlyTok := setupHoldsTestEnv(t)

	// Existing /topup and /charge still work 100%
	topupTenant(t, r, adminTok, 1, 200, "topup-flag-1")

	chW := doJSONReq(t, r, http.MethodPost, "/api/billing/charge", chargeOnlyTok, map[string]any{
		"tenantId":       1,
		"amount":         50,
		"subject":        "normal charge",
		"idempotencyKey": "charge-flag-1",
	})
	if chW.Code != http.StatusOK || !strings.Contains(chW.Body.String(), `"balance":150`) {
		t.Fatalf("charge should still work when holds disabled: %d %s", chW.Code, chW.Body.String())
	}

	// All hold endpoints return 501 Not Implemented
	for _, tc := range []struct {
		method string
		path   string
		body   any
	}{
		{http.MethodPost, "/api/billing/holds", map[string]any{"tenantId": 1, "amount": 10, "idempotencyKey": "k1"}},
		{http.MethodGet, "/api/billing/holds", nil},
		{http.MethodGet, "/api/billing/holds/1", nil},
		{http.MethodPost, "/api/billing/holds/1/capture", map[string]any{}},
		{http.MethodPost, "/api/billing/holds/1/release", map[string]any{}},
	} {
		w := doJSONReq(t, r, tc.method, tc.path, holdSvcTok, tc.body)
		if w.Code != http.StatusNotImplemented || !strings.Contains(w.Body.String(), "wallet holds are disabled") {
			t.Fatalf("%s %s expected 501 disabled, got %d: %s", tc.method, tc.path, w.Code, w.Body.String())
		}
	}
}
