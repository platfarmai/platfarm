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

func TestAuditAppendOnlyTenantIsolationAndConsole(t *testing.T) {
	gin.SetMode(gin.TestMode)
	priv := setupTestAuth(t)

	adminT1 := signTestToken(t, priv, pfauth.Claims{TokenType: "access", UserId: 1, Username: "admin1", Role: "admin", TenantId: 1})
	adminT2 := signTestToken(t, priv, pfauth.Claims{TokenType: "access", UserId: 2, Username: "admin2", Role: "admin", TenantId: 2})
	svcTok := signTestToken(t, priv, pfauth.Claims{TokenType: "service", Svc: "svc-cms", TenantId: 1, Scopes: []string{"svc-audit:write"}})

	ormDB, err := pform.Open(":memory:")
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	if err := runMigrations(ormDB); err != nil {
		t.Fatalf("migrate: %v", err)
	}

	r, _ := newRouter(ormDB)

	// 1. Internal console ingest
	intBody, _ := json.Marshal(map[string]any{
		"tenantId": 1,
		"service":  "console",
		"actor":    "admin1",
		"action":   "plugin.enable",
		"target":   "svc-cms",
	})
	intReq := httptest.NewRequest(http.MethodPost, "/internal/audit/events", bytes.NewReader(intBody))
	intReq.Header.Set("Content-Type", "application/json")
	intW := httptest.NewRecorder()
	r.ServeHTTP(intW, intReq)
	if intW.Code != http.StatusCreated {
		t.Fatalf("internal ingest failed: %d %s", intW.Code, intW.Body.String())
	}

	// 2. Service token ingest (attempts to spoof service="other" -> forced to "svc-cms")
	svcBody, _ := json.Marshal(map[string]any{
		"service": "spoofed-svc",
		"actor":   "editor_bob",
		"action":  "article.publish",
		"target":  "post/99",
	})
	svcReq := httptest.NewRequest(http.MethodPost, "/api/audit/events", bytes.NewReader(svcBody))
	svcReq.Header.Set("Authorization", "Bearer "+svcTok)
	svcReq.Header.Set("Content-Type", "application/json")
	svcW := httptest.NewRecorder()
	r.ServeHTTP(svcW, svcReq)
	if svcW.Code != http.StatusCreated {
		t.Fatalf("service ingest failed: %d %s", svcW.Code, svcW.Body.String())
	}

	// 3. Tenant 1 admin sees both events (and spoofed service was forced to svc-cms)
	q1 := httptest.NewRequest(http.MethodGet, "/api/audit/events", nil)
	q1.Header.Set("Authorization", "Bearer "+adminT1)
	w1 := httptest.NewRecorder()
	r.ServeHTTP(w1, q1)
	if w1.Code != http.StatusOK || !strings.Contains(w1.Body.String(), `"svc-cms"`) || strings.Contains(w1.Body.String(), `"spoofed-svc"`) {
		t.Fatalf("unexpected tenant 1 audit list: %d %s", w1.Code, w1.Body.String())
	}

	// 4. Tenant 2 admin sees 0 events (strict multi-tenant isolation)
	q2 := httptest.NewRequest(http.MethodGet, "/api/audit/events", nil)
	q2.Header.Set("Authorization", "Bearer "+adminT2)
	w2 := httptest.NewRecorder()
	r.ServeHTTP(w2, q2)
	if w2.Code != http.StatusOK || !strings.Contains(w2.Body.String(), `"items":[]`) {
		t.Fatalf("expected empty list for tenant 2, got: %s", w2.Body.String())
	}

	// 5. Console HTML renders cleanly
	cReq := httptest.NewRequest(http.MethodGet, "/api/audit/console", nil)
	cReq.Header.Set("Authorization", "Bearer "+adminT1)
	cW := httptest.NewRecorder()
	r.ServeHTTP(cW, cReq)
	if cW.Code != http.StatusOK || !strings.Contains(cW.Body.String(), `/api/audit/console/assets/`) {
		t.Fatalf("audit console HTML failed: %d", cW.Code)
	}
}
