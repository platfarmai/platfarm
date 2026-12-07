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
	userT1 := signTestToken(t, priv, pfauth.Claims{TokenType: "access", UserId: 3, Username: "alice", Role: "user", TenantId: 1})
	svcTok := signTestToken(t, priv, pfauth.Claims{TokenType: "service", Svc: "svc-cms", TenantId: 1, Scopes: []string{"svc-audit:write"}})
	unscopedSvcTok := signTestToken(t, priv, pfauth.Claims{TokenType: "service", Svc: "svc-other", TenantId: 1})

	ormDB, err := pform.Open(":memory:")
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	if err := runMigrations(ormDB); err != nil {
		t.Fatalf("migrate: %v", err)
	}

	r, _ := newRouter(ormDB)

	// 1a. Internal console ingest rejected (403) when AUDIT_INTERNAL_TOKEN is unset
	intBody, _ := json.Marshal(map[string]any{
		"tenantId": 1,
		"service":  "console",
		"actor":    "admin1",
		"action":   "plugin.enable",
		"target":   "svc-cms",
	})
	unsetReq := httptest.NewRequest(http.MethodPost, "/internal/audit/events", bytes.NewReader(intBody))
	unsetReq.Header.Set("Content-Type", "application/json")
	unsetW := httptest.NewRecorder()
	r.ServeHTTP(unsetW, unsetReq)
	if unsetW.Code != http.StatusForbidden {
		t.Fatalf("internal ingest with unset AUDIT_INTERNAL_TOKEN must return 403, got %d", unsetW.Code)
	}

	// 1b. Internal console ingest succeeds with configured AUDIT_INTERNAL_TOKEN
	t.Setenv("AUDIT_INTERNAL_TOKEN", "audit-secret-token")
	intReq := httptest.NewRequest(http.MethodPost, "/internal/audit/events", bytes.NewReader(intBody))
	intReq.Header.Set("Content-Type", "application/json")
	intReq.Header.Set("X-PF-Internal-Token", "audit-secret-token")
	intW := httptest.NewRecorder()
	r.ServeHTTP(intW, intReq)
	if intW.Code != http.StatusCreated {
		t.Fatalf("internal ingest failed: %d %s", intW.Code, intW.Body.String())
	}

	// 1c. Unprivileged role=="user" and unscoped service token blocked from log poisoning (403)
	for _, badTok := range []string{userT1, unscopedSvcTok} {
		uReq := httptest.NewRequest(http.MethodPost, "/api/audit/events", bytes.NewReader([]byte(`{"action":"fake.event"}`)))
		uReq.Header.Set("Authorization", "Bearer "+badTok)
		uReq.Header.Set("Content-Type", "application/json")
		uW := httptest.NewRecorder()
		r.ServeHTTP(uW, uReq)
		if uW.Code != http.StatusForbidden {
			t.Fatalf("expected 403 for unauthorized audit writer, got %d %s", uW.Code, uW.Body.String())
		}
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
