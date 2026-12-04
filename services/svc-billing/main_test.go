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
