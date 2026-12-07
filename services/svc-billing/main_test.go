package main

import (
	"bytes"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/golang-jwt/jwt/v5"
	"github.com/platfarmai/sdk/go/pfauth"
	"github.com/platfarmai/sdk/go/pform"
)

func setupTestAuth(t *testing.T) *rsa.PrivateKey {
	t.Helper()
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("rsa keygen: %v", err)
	}
	pubDER, err := x509.MarshalPKIXPublicKey(&priv.PublicKey)
	if err != nil {
		t.Fatalf("marshal pub: %v", err)
	}
	pubPEM := pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: pubDER})
	pubFile := filepath.Join(t.TempDir(), "jwt.pub")
	if err := os.WriteFile(pubFile, pubPEM, 0o600); err != nil {
		t.Fatalf("write pub: %v", err)
	}
	t.Setenv("JWT_PUBLIC_KEY_FILE", pubFile)
	t.Setenv("PF_ACCEPT_SERVICE_TOKENS", "*")
	pfauth.Load()
	return priv
}

func signTestToken(t *testing.T, priv *rsa.PrivateKey, claims pfauth.Claims) string {
	t.Helper()
	claims.Issuer = "pf-auth"
	claims.ExpiresAt = jwt.NewNumericDate(time.Now().Add(time.Hour))
	tok := jwt.NewWithClaims(jwt.SigningMethodRS256, claims)
	raw, err := tok.SignedString(priv)
	if err != nil {
		t.Fatalf("sign jwt: %v", err)
	}
	return raw
}

func TestBillingTopupIdempotentChargeAndInsufficientCredits(t *testing.T) {
	gin.SetMode(gin.TestMode)
	priv := setupTestAuth(t)

	adminTok := signTestToken(t, priv, pfauth.Claims{TokenType: "access", UserId: 1, Username: "admin", Role: "admin", TenantId: 3})
	pluginTok := signTestToken(t, priv, pfauth.Claims{TokenType: "service", Svc: "svc-plugin-ai", TenantId: 3, Scopes: []string{"svc-billing:charge"}})

	ormDB, err := pform.Open(":memory:")
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	if err := runMigrations(ormDB); err != nil {
		t.Fatalf("migrate: %v", err)
	}

	r, _ := newRouter(ormDB)

	// 1. Charge before topup -> 402 Payment Required
	c402Body, _ := json.Marshal(map[string]any{"amount": 50, "subject": "ocr", "idempotencyKey": "req-001"})
	c402Req := httptest.NewRequest(http.MethodPost, "/api/billing/charge", bytes.NewReader(c402Body))
	c402Req.Header.Set("Authorization", "Bearer "+pluginTok)
	c402Req.Header.Set("Content-Type", "application/json")
	c402W := httptest.NewRecorder()
	r.ServeHTTP(c402W, c402Req)
	if c402W.Code != http.StatusPaymentRequired {
		t.Fatalf("expected 402 PaymentRequired, got %d: %s", c402W.Code, c402W.Body.String())
	}

	// 2. Admin topup 100 credits
	topBody, _ := json.Marshal(map[string]any{"amount": 100, "subject": "monthly grant", "idempotencyKey": "topup-001"})
	topReq := httptest.NewRequest(http.MethodPost, "/api/billing/topup", bytes.NewReader(topBody))
	topReq.Header.Set("Authorization", "Bearer "+adminTok)
	topReq.Header.Set("Content-Type", "application/json")
	topW := httptest.NewRecorder()
	r.ServeHTTP(topW, topReq)
	if topW.Code != http.StatusOK || !strings.Contains(topW.Body.String(), `"balance":100`) {
		t.Fatalf("topup failed: %d %s", topW.Code, topW.Body.String())
	}

	// 3. Plugin charges 40 credits TWICE with same idempotencyKey -> deducted ONLY ONCE (balance = 60)!
	for i := 0; i < 2; i++ {
		chBody, _ := json.Marshal(map[string]any{"amount": 40, "subject": "llm tokens", "idempotencyKey": "charge-idem-99"})
		chReq := httptest.NewRequest(http.MethodPost, "/api/billing/charge", bytes.NewReader(chBody))
		chReq.Header.Set("Authorization", "Bearer "+pluginTok)
		chReq.Header.Set("Content-Type", "application/json")
		chW := httptest.NewRecorder()
		r.ServeHTTP(chW, chReq)
		if chW.Code != http.StatusOK || !strings.Contains(chW.Body.String(), `"balance":60`) {
			t.Fatalf("charge #%d failed or double-charged: %d %s", i+1, chW.Code, chW.Body.String())
		}
		if i == 1 && !strings.Contains(chW.Body.String(), `"duplicate":true`) {
			t.Fatalf("expected duplicate:true on retry, got: %s", chW.Body.String())
		}
	}

	// 4. Console HTML check
	htmlReq := httptest.NewRequest(http.MethodGet, "/api/billing/console", nil)
	htmlReq.Header.Set("Authorization", "Bearer "+adminTok)
	htmlW := httptest.NewRecorder()
	r.ServeHTTP(htmlW, htmlReq)
	if htmlW.Code != http.StatusOK || !strings.Contains(htmlW.Body.String(), `/api/billing/console/assets/`) {
		t.Fatalf("billing console HTML failed: %d", htmlW.Code)
	}
}

func TestBillingRefundGuardCrossTenantIdempotencyAndOBOScopes(t *testing.T) {
	gin.SetMode(gin.TestMode)
	priv := setupTestAuth(t)

	superAdminTok := signTestToken(t, priv, pfauth.Claims{TokenType: "access", UserId: 1, Username: "root", Role: "admin", TenantId: 0})
	chargeSvcTok := signTestToken(t, priv, pfauth.Claims{TokenType: "service", Svc: "svc-meter", TenantId: 0, Scopes: []string{"svc-billing:charge"}})
	readSvcTok := signTestToken(t, priv, pfauth.Claims{TokenType: "service", Svc: "svc-dash", TenantId: 0, Scopes: []string{"svc-billing:read"}})
	userT1Tok := signTestToken(t, priv, pfauth.Claims{TokenType: "access", UserId: 11, Username: "u1", Role: "user", TenantId: 1})

	ormDB, err := pform.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	if err := runMigrations(ormDB); err != nil {
		t.Fatal(err)
	}
	r, _ := newRouter(ormDB)

	post := func(path, bearer, userTok string, payload map[string]any) *httptest.ResponseRecorder {
		b, _ := json.Marshal(payload)
		req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(b))
		req.Header.Set("Authorization", "Bearer "+bearer)
		if userTok != "" {
			req.Header.Set("X-PF-User-Token", userTok)
		}
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		return w
	}

	// 1. Cross-tenant idempotency isolation: tenant 1 and tenant 2 CAN both use idempotencyKey="shared-key-1"
	if w := post("/api/billing/topup", superAdminTok, "", map[string]any{"tenantId": 1, "amount": 200, "idempotencyKey": "shared-key-1"}); w.Code != http.StatusOK || strings.Contains(w.Body.String(), `"duplicate":true`) {
		t.Fatalf("tenant 1 topup failed: %d %s", w.Code, w.Body.String())
	}
	if w := post("/api/billing/topup", superAdminTok, "", map[string]any{"tenantId": 2, "amount": 300, "idempotencyKey": "shared-key-1"}); w.Code != http.StatusOK || strings.Contains(w.Body.String(), `"duplicate":true`) {
		t.Fatalf("tenant 2 topup with same idempotencyKey collided across tenants: %d %s", w.Code, w.Body.String())
	}

	// Same tenant + same idempotencyKey + DIFFERENT amount or kind -> 409 Conflict
	if w := post("/api/billing/topup", superAdminTok, "", map[string]any{"tenantId": 1, "amount": 999, "idempotencyKey": "shared-key-1"}); w.Code != http.StatusConflict {
		t.Fatalf("expected 409 on mismatched amount for same idempotencyKey, got %d %s", w.Code, w.Body.String())
	}

	// 2. OBO charge (service token with svc-billing:charge + X-PF-User-Token) succeeds
	if w := post("/api/billing/charge", chargeSvcTok, userT1Tok, map[string]any{"amount": 80, "subject": "obo-job", "idempotencyKey": "obo-chg-1"}); w.Code != http.StatusOK {
		t.Fatalf("expected OBO charge 200, got %d %s", w.Code, w.Body.String())
	}

	// 3. Privilege escalation check: charge-only caller CANNOT mint arbitrary free credits via /refund without referencing a prior charge
	if w := post("/api/billing/refund", chargeSvcTok, "", map[string]any{"tenantId": 1, "amount": 5000, "idempotencyKey": "evil-mint-1"}); w.Code != http.StatusForbidden {
		t.Fatalf("expected 403 on unreferenced refund by charge-only caller, got %d %s", w.Code, w.Body.String())
	}
	// Referencing real prior charge (80) with <=80 succeeds, but exceeding remaining refundable balance fails with 409
	if w := post("/api/billing/refund", chargeSvcTok, "", map[string]any{"tenantId": 1, "amount": 50, "originalIdempotencyKey": "obo-chg-1", "idempotencyKey": "ref-part-1"}); w.Code != http.StatusOK {
		t.Fatalf("expected valid partial refund 200, got %d %s", w.Code, w.Body.String())
	}
	if w := post("/api/billing/refund", chargeSvcTok, "", map[string]any{"tenantId": 1, "amount": 40, "originalIdempotencyKey": "obo-chg-1", "idempotencyKey": "ref-over-2"}); w.Code != http.StatusConflict {
		t.Fatalf("expected 409 when cumulative refunds (50+40) exceed original charge (80), got %d %s", w.Code, w.Body.String())
	}

	// 4. GET /wallet enforces svc-billing:read on service tokens
	wForbid := httptest.NewRecorder()
	reqF := httptest.NewRequest(http.MethodGet, "/api/billing/wallet?tenantId=1", nil)
	reqF.Header.Set("Authorization", "Bearer "+chargeSvcTok)
	r.ServeHTTP(wForbid, reqF)
	if wForbid.Code != http.StatusForbidden {
		t.Fatalf("expected 403 on GET /wallet without svc-billing:read, got %d", wForbid.Code)
	}
	wOK := httptest.NewRecorder()
	reqOK := httptest.NewRequest(http.MethodGet, "/api/billing/wallet?tenantId=1", nil)
	reqOK.Header.Set("Authorization", "Bearer "+readSvcTok)
	r.ServeHTTP(wOK, reqOK)
	if wOK.Code != http.StatusOK {
		t.Fatalf("expected 200 on GET /wallet with svc-billing:read, got %d", wOK.Code)
	}
}
