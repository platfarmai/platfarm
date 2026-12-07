package main

import (
	"bytes"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"html"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/golang-jwt/jwt/v5"
	"github.com/platfarmai/sdk/go/pfauth"
	"github.com/platfarmai/sdk/go/pfinertia"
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
	t.Setenv("PF_ACCEPT_SERVICE_TOKENS", "svc-file")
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

func TestGrantsMigrationCRUDAndInertiaConsole(t *testing.T) {
	gin.SetMode(gin.TestMode)
	priv := setupTestAuth(t)

	adminTok := signTestToken(t, priv, pfauth.Claims{
		TokenType: "access",
		UserId:    1,
		Username:  "admin",
		Role:      "admin",
		TenantId:  0,
	})
	userTok := signTestToken(t, priv, pfauth.Claims{
		TokenType: "access",
		UserId:    42,
		Username:  "alice",
		Role:      "user",
		TenantId:  0,
	})
	svcTok := signTestToken(t, priv, pfauth.Claims{
		TokenType: "service",
		Svc:       "svc-file",
	})

	ormDB, err := pform.Open(":memory:")
	if err != nil {
		t.Fatalf("pform.Open(:memory:): %v", err)
	}
	if err := runMigrations(ormDB); err != nil {
		t.Fatalf("first runMigrations: %v", err)
	}
	// Verify idempotent re-run
	if err := runMigrations(ormDB); err != nil {
		t.Fatalf("second runMigrations: %v", err)
	}

	var migCount int64
	if err := ormDB.Raw("SELECT COUNT(1) FROM schema_migrations").Scan(&migCount).Error; err != nil || migCount != 3 {
		t.Fatalf("expected 3 applied migrations, got %d (err=%v)", migCount, err)
	}

	r, eng := newRouter(ormDB)

	// 1. Grant role (idempotent PUT)
	for i := 0; i < 2; i++ {
		req := httptest.NewRequest(http.MethodPut, "/api/grants/svc-file/editor/42", nil)
		req.Header.Set("Authorization", "Bearer "+adminTok)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("PUT grant #%d failed: %d %s", i+1, w.Code, w.Body.String())
		}
	}

	// 2. Service token queries its own members
	svcReq := httptest.NewRequest(http.MethodGet, "/api/grants/users?service=svc-file&role=editor", nil)
	svcReq.Header.Set("Authorization", "Bearer "+svcTok)
	svcW := httptest.NewRecorder()
	r.ServeHTTP(svcW, svcReq)
	if svcW.Code != http.StatusOK || !strings.Contains(svcW.Body.String(), `"userId":42`) {
		t.Fatalf("GET /users failed: %d %s", svcW.Code, svcW.Body.String())
	}

	// 3. Regular user queries /mine
	mineReq := httptest.NewRequest(http.MethodGet, "/api/grants/mine", nil)
	mineReq.Header.Set("Authorization", "Bearer "+userTok)
	mineW := httptest.NewRecorder()
	r.ServeHTTP(mineW, mineReq)
	if mineW.Code != http.StatusOK || !strings.Contains(mineW.Body.String(), `"serviceId":"svc-file"`) {
		t.Fatalf("GET /mine failed: %d %s", mineW.Code, mineW.Body.String())
	}

	// 4. Initial HTML visit to /api/grants/console (verifies pf-ui HeadHTML + Vite manifest asset + data-page)
	htmlReq := httptest.NewRequest(http.MethodGet, "/api/grants/console", nil)
	htmlReq.Header.Set("Authorization", "Bearer "+adminTok)
	htmlW := httptest.NewRecorder()
	r.ServeHTTP(htmlW, htmlReq)
	if htmlW.Code != http.StatusOK {
		t.Fatalf("GET /api/grants/console HTML failed: %d", htmlW.Code)
	}
	htmlBody := htmlW.Body.String()
	if !strings.Contains(htmlBody, "/platform/ui/v1/pf-ui.css") || !strings.Contains(htmlBody, `/api/grants/console/assets/`) {
		t.Fatalf("console HTML missing pf-ui or Vite asset tags:\n%s", htmlBody)
	}
	re := regexp.MustCompile(`<div id="app" data-page='([^']*)'></div>`)
	m := re.FindStringSubmatch(htmlBody)
	if len(m) != 2 {
		t.Fatalf("missing data-page in HTML:\n%s", htmlBody)
	}
	var initPage pfinertia.Page
	if err := json.Unmarshal([]byte(html.UnescapeString(m[1])), &initPage); err != nil {
		t.Fatalf("unmarshal data-page: %v", err)
	}
	if initPage.Component != "Console/Index" {
		t.Fatalf("unexpected component: %q", initPage.Component)
	}

	// 5. X-Inertia: true JSON visit to /api/grants/console
	jsonReq := httptest.NewRequest(http.MethodGet, "/api/grants/console?service=svc-file", nil)
	jsonReq.Header.Set("Authorization", "Bearer "+adminTok)
	jsonReq.Header.Set(pfinertia.HeaderInertia, "true")
	jsonReq.Header.Set(pfinertia.HeaderVersion, eng.Version())
	jsonW := httptest.NewRecorder()
	r.ServeHTTP(jsonW, jsonReq)
	if jsonW.Code != http.StatusOK || jsonW.Header().Get(pfinertia.HeaderInertia) != "true" {
		t.Fatalf("X-Inertia GET failed: %d %s", jsonW.Code, jsonW.Body.String())
	}
	var inertiaPage pfinertia.Page
	if err := json.Unmarshal(jsonW.Body.Bytes(), &inertiaPage); err != nil {
		t.Fatalf("decode inertia JSON: %v", err)
	}
	grantsSlice, ok := inertiaPage.Props["grants"].([]any)
	if !ok || len(grantsSlice) != 1 {
		t.Fatalf("expected 1 grant in Inertia props, got %+v", inertiaPage.Props["grants"])
	}

	// 6. Inertia POST /api/grants/console/grant -> 303 See Other + flash cookie
	postBody, _ := json.Marshal(map[string]any{"service": "svc-notify", "role": "sender", "userId": 42})
	postReq := httptest.NewRequest(http.MethodPost, "/api/grants/console/grant", bytes.NewReader(postBody))
	postReq.Header.Set("Authorization", "Bearer "+adminTok)
	postReq.Header.Set("Content-Type", "application/json")
	postReq.Header.Set(pfinertia.HeaderInertia, "true")
	postW := httptest.NewRecorder()
	r.ServeHTTP(postW, postReq)
	if postW.Code != http.StatusSeeOther {
		t.Fatalf("expected 303 See Other on Inertia grant, got %d: %s", postW.Code, postW.Body.String())
	}

	// 7. Revoke via REST DELETE -> 200 then 404
	delReq := httptest.NewRequest(http.MethodDelete, "/api/grants/svc-file/editor/42", nil)
	delReq.Header.Set("Authorization", "Bearer "+adminTok)
	delW := httptest.NewRecorder()
	r.ServeHTTP(delW, delReq)
	if delW.Code != http.StatusOK {
		t.Fatalf("DELETE grant failed: %d %s", delW.Code, delW.Body.String())
	}

	delAgainW := httptest.NewRecorder()
	r.ServeHTTP(delAgainW, httptest.NewRequest(http.MethodDelete, "/api/grants/svc-file/editor/42", nil))
	if delAgainW.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 without token, got %d", delAgainW.Code)
	}

	del404Req := httptest.NewRequest(http.MethodDelete, "/api/grants/svc-file/editor/42", nil)
	del404Req.Header.Set("Authorization", "Bearer "+adminTok)
	del404W := httptest.NewRecorder()
	r.ServeHTTP(del404W, del404Req)
	if del404W.Code != http.StatusNotFound {
		t.Fatalf("expected 404 on second DELETE, got %d", del404W.Code)
	}

	// 8. Multi-tenant unique index & ?tenantId= filter: user 42 can hold editor in BOTH tenant 1 and tenant 2
	for _, tid := range []string{"1", "2"} {
		reqT := httptest.NewRequest(http.MethodPut, "/api/grants/svc-file/editor/42?tenantId="+tid, nil)
		reqT.Header.Set("Authorization", "Bearer "+adminTok)
		wT := httptest.NewRecorder()
		r.ServeHTTP(wT, reqT)
		if wT.Code != http.StatusOK {
			t.Fatalf("PUT tenant %s grant failed: %d %s", tid, wT.Code, wT.Body.String())
		}
	}
	t2ListReq := httptest.NewRequest(http.MethodGet, "/api/grants/users?service=svc-file&tenantId=2", nil)
	t2ListReq.Header.Set("Authorization", "Bearer "+svcTok)
	t2ListW := httptest.NewRecorder()
	r.ServeHTTP(t2ListW, t2ListReq)
	if t2ListW.Code != http.StatusOK || !strings.Contains(t2ListW.Body.String(), `"tenantId":2`) {
		t.Fatalf("expected tenantId:2 in GET /users?tenantId=2, got %d %s", t2ListW.Code, t2ListW.Body.String())
	}
}
