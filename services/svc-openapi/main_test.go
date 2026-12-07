package main

import (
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
	"github.com/platfarmai/sdk/go/pfinertia"
)

func setupTestAuth(t *testing.T) *rsa.PrivateKey {
	t.Helper()
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	pubDER, err := x509.MarshalPKIXPublicKey(&priv.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	pubPEM := pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: pubDER})
	pubFile := filepath.Join(t.TempDir(), "jwt.pub")
	if err := os.WriteFile(pubFile, pubPEM, 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("JWT_PUBLIC_KEY_FILE", pubFile)
	mustLoadPub()
	return priv
}

func signTokenWithTenant(t *testing.T, priv *rsa.PrivateKey, role string, tenantID int) string {
	t.Helper()
	tok := jwt.NewWithClaims(jwt.SigningMethodRS256, jwt.MapClaims{
		"iss":       "pf-auth",
		"tokenType": "access",
		"userId":    1,
		"username":  "admin",
		"role":      role,
		"tenantId":  tenantID,
		"exp":       time.Now().Add(time.Hour).Unix(),
	})
	s, err := tok.SignedString(priv)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func signToken(t *testing.T, priv *rsa.PrivateKey, role string) string {
	return signTokenWithTenant(t, priv, role, 0)
}

func TestOpenAPIConsoleInertiaAndREST(t *testing.T) {
	gin.SetMode(gin.TestMode)
	priv := setupTestAuth(t)
	adminToken := signToken(t, priv, "admin")

	mockAuth := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/auth/service-token":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"accessToken":"svc-tok"}`))
		case "/internal/auth/apps":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`[{"appKey":"partner-a","name":"Partner A","scopes":["data.orders.read"],"ratePerMin":120,"status":1}]`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer mockAuth.Close()

	t.Setenv("AUTH_URL", mockAuth.URL)
	t.Setenv("OPENAPI_CLIENT_ID", "svc-openapi")
	t.Setenv("OPENAPI_CLIENT_SECRET", "secret")

	r := buildRouter(newAuthClient())

	// 1. Initial HTML shell on /api/openapi/console
	req := httptest.NewRequest(http.MethodGet, "/api/openapi/console", nil)
	req.Header.Set("Authorization", "Bearer "+adminToken)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/openapi/console status = %d", rec.Code)
	}
	body := rec.Body.String()
	if !strings.Contains(body, `data-page=`) || !strings.Contains(body, `partner-a`) {
		t.Fatalf("expected Inertia HTML with hydrated partner-a app prop, got:\n%s", body)
	}
	if !strings.Contains(body, `/api/openapi/console/assets/`) {
		t.Fatalf("expected Vite manifest asset script tag in HTML, got:\n%s", body)
	}

	// 2. X-Inertia JSON visit + partial reload
	ireq := httptest.NewRequest(http.MethodGet, "/api/openapi/console?window=1h", nil)
	ireq.Header.Set("Authorization", "Bearer "+adminToken)
	ireq.Header.Set(pfinertia.HeaderInertia, "true")
	ireq.Header.Set(pfinertia.HeaderPartialComponent, "Console")
	ireq.Header.Set(pfinertia.HeaderPartialData, "apps,quota")
	irec := httptest.NewRecorder()
	r.ServeHTTP(irec, ireq)
	if irec.Code != http.StatusOK {
		t.Fatalf("X-Inertia GET status = %d", irec.Code)
	}
	var page pfinertia.Page
	if err := json.Unmarshal(irec.Body.Bytes(), &page); err != nil {
		t.Fatalf("decode Inertia page: %v", err)
	}
	if page.Component != "Console" {
		t.Fatalf("component = %q, want Console", page.Component)
	}
	if _, hasScopes := page.Props["scopes"]; hasScopes {
		t.Fatalf("partial reload should exclude unrequested scopes prop: %+v", page.Props)
	}
	apps, ok := page.Props["apps"].([]any)
	if !ok || len(apps) != 1 {
		t.Fatalf("expected 1 app in partial reload, got %#v", page.Props["apps"])
	}

	// 3. Existing REST endpoint /api/openapi/apps still works
	areq := httptest.NewRequest(http.MethodGet, "/api/openapi/apps", nil)
	areq.Header.Set("Authorization", "Bearer "+adminToken)
	arec := httptest.NewRecorder()
	r.ServeHTTP(arec, areq)
	if arec.Code != http.StatusOK || !strings.Contains(arec.Body.String(), "partner-a") {
		t.Fatalf("REST GET /api/openapi/apps = %d %s", arec.Code, arec.Body.String())
	}

	// 4. Tenant admin (tenantId > 0) rejected with 403 Forbidden
	tenantAdminTok := signTokenWithTenant(t, priv, "admin", 2)
	treq := httptest.NewRequest(http.MethodGet, "/api/openapi/apps", nil)
	treq.Header.Set("Authorization", "Bearer "+tenantAdminTok)
	trec := httptest.NewRecorder()
	r.ServeHTTP(trec, treq)
	if trec.Code != http.StatusForbidden {
		t.Fatalf("tenant admin GET /api/openapi/apps = %d, want 403", trec.Code)
	}

	// 5. Unauthenticated /api/openapi/console must NOT query Loki for usage
	lokiHits := 0
	mockLoki := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lokiHits++
		w.WriteHeader(http.StatusOK)
	}))
	defer mockLoki.Close()
	t.Setenv("LOKI_URL", mockLoki.URL)

	ucreq := httptest.NewRequest(http.MethodGet, "/api/openapi/console", nil)
	ucrec := httptest.NewRecorder()
	r.ServeHTTP(ucrec, ucreq)
	if lokiHits != 0 {
		t.Fatalf("unauthenticated console leaked Loki usage query (%d hits)", lokiHits)
	}

	// 6. PF_SCOPE_CATALOG env var parsed dynamically in GET /api/openapi/scopes
	t.Setenv("PF_SCOPE_CATALOG", `[{"service":"svc-data","name":"data.records.read","desc":"读取数据记录","routes":["GET /api/data/records"]}]`)
	sreq := httptest.NewRequest(http.MethodGet, "/api/openapi/scopes", nil)
	sreq.Header.Set("Authorization", "Bearer "+adminToken)
	srec := httptest.NewRecorder()
	r.ServeHTTP(srec, sreq)
	if srec.Code != http.StatusOK || !strings.Contains(srec.Body.String(), `"data.records.read"`) || strings.Contains(srec.Body.String(), `"data.orders.read"`) {
		t.Fatalf("GET /api/openapi/scopes with PF_SCOPE_CATALOG = %d %s", srec.Code, srec.Body.String())
	}
}
