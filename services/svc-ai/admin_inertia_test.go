package main

import (
	"bytes"
	"context"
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
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/golang-jwt/jwt/v5"
	"github.com/platfarmai/sdk/go/pfauth"
	"github.com/platfarmai/sdk/go/pfinertia"
	"github.com/platfarmai/sdk/go/pform"
)

func setupAITestAuth(t *testing.T) *rsa.PrivateKey {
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
	pfauth.Load()
	return priv
}

func signAITestJWT(t *testing.T, priv *rsa.PrivateKey, claims pfauth.Claims) string {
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

func TestAIMigrationCRUDProxyAndInertiaConsole(t *testing.T) {
	gin.SetMode(gin.TestMode)
	priv := setupAITestAuth(t)
	adminTok := signAITestJWT(t, priv, pfauth.Claims{
		TokenType: "access",
		UserId:    1,
		Username:  "admin",
		Role:      "admin",
	})

	mockUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"msg_1","type":"message","role":"assistant","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":12,"output_tokens":8}}`))
	}))
	defer mockUpstream.Close()

	ormDB, err := pform.Open(":memory:")
	if err != nil {
		t.Fatalf("pform.Open(:memory:): %v", err)
	}
	if err := runMigrations(ormDB); err != nil {
		t.Fatalf("first runMigrations: %v", err)
	}
	if err := runMigrations(ormDB); err != nil {
		t.Fatalf("second runMigrations: %v", err)
	}

	t.Setenv("AI_SEED_ANTHROPIC_KEY", "sk-ant-seed-12345678")
	t.Setenv("AI_SEED_ANTHROPIC_BASE_URL", mockUpstream.URL)
	seedProvider(context.Background(), ormDB)

	r, eng := newRouter(ormDB)

	// 1. Create another provider via REST POST /api/ai/admin/providers
	provBody := bytes.NewBufferString(`{"name":"openai-gw","kind":"openai","baseUrl":"` + mockUpstream.URL + `","apiKey":"sk-openai-1234567890"}`)
	provReq := httptest.NewRequest(http.MethodPost, "/api/ai/admin/providers", provBody)
	provReq.Header.Set("Authorization", "Bearer "+adminTok)
	provReq.Header.Set("Content-Type", "application/json")
	provW := httptest.NewRecorder()
	r.ServeHTTP(provW, provReq)
	if provW.Code != http.StatusOK {
		t.Fatalf("POST /providers failed: %d %s", provW.Code, provW.Body.String())
	}
	var provCreated struct {
		ID int64 `json:"id"`
	}
	_ = json.Unmarshal(provW.Body.Bytes(), &provCreated)
	if provCreated.ID <= 0 {
		t.Fatalf("expected positive provider ID, got %+v", provCreated)
	}

	// Update provider (toggle enabled false then true)
	patchProvReq := httptest.NewRequest(http.MethodPatch, "/api/ai/admin/providers/"+strconv.FormatInt(provCreated.ID, 10), bytes.NewBufferString(`{"enabled":false}`))
	patchProvReq.Header.Set("Authorization", "Bearer "+adminTok)
	patchProvReq.Header.Set("Content-Type", "application/json")
	patchProvW := httptest.NewRecorder()
	r.ServeHTTP(patchProvW, patchProvReq)
	if patchProvW.Code != http.StatusOK {
		t.Fatalf("PATCH /providers/:id failed: %d %s", patchProvW.Code, patchProvW.Body.String())
	}

	// 2. Create model alias pointing to seeded provider #1
	aliasReq := httptest.NewRequest(http.MethodPost, "/api/ai/admin/aliases", bytes.NewBufferString(`{"alias":"claude-fast","providerId":1,"model":"claude-3-5-haiku"}`))
	aliasReq.Header.Set("Authorization", "Bearer "+adminTok)
	aliasReq.Header.Set("Content-Type", "application/json")
	aliasW := httptest.NewRecorder()
	r.ServeHTTP(aliasW, aliasReq)
	if aliasW.Code != http.StatusOK {
		t.Fatalf("POST /aliases failed: %d %s", aliasW.Code, aliasW.Body.String())
	}
	var aliasCreated struct {
		ID int64 `json:"id"`
	}
	_ = json.Unmarshal(aliasW.Body.Bytes(), &aliasCreated)

	// 3. Create virtual key via REST POST /api/ai/admin/keys
	keyReq := httptest.NewRequest(http.MethodPost, "/api/ai/admin/keys", bytes.NewBufferString(`{"name":"svc-wealth"}`))
	keyReq.Header.Set("Authorization", "Bearer "+adminTok)
	keyReq.Header.Set("Content-Type", "application/json")
	keyW := httptest.NewRecorder()
	r.ServeHTTP(keyW, keyReq)
	if keyW.Code != http.StatusOK {
		t.Fatalf("POST /keys failed: %d %s", keyW.Code, keyW.Body.String())
	}
	var keyCreated struct {
		ID  int64  `json:"id"`
		Key string `json:"key"`
	}
	_ = json.Unmarshal(keyW.Body.Bytes(), &keyCreated)
	if !strings.HasPrefix(keyCreated.Key, "pfk-") {
		t.Fatalf("expected pfk- prefix, got %q", keyCreated.Key)
	}

	// 4. Proxy call through /api/ai/v1/messages -> records UsageLog
	msgReq := httptest.NewRequest(http.MethodPost, "/api/ai/v1/messages", bytes.NewBufferString(`{"model":"claude-fast","messages":[{"role":"user","content":"hi"}]}`))
	msgReq.Header.Set("x-api-key", keyCreated.Key)
	msgReq.Header.Set("Content-Type", "application/json")
	msgW := httptest.NewRecorder()
	r.ServeHTTP(msgW, msgReq)
	if msgW.Code != http.StatusOK {
		t.Fatalf("POST /v1/messages failed: %d %s", msgW.Code, msgW.Body.String())
	}

	// Verify /api/ai/admin/usage summary works on SQLite
	usageReq := httptest.NewRequest(http.MethodGet, "/api/ai/admin/usage?days=7", nil)
	usageReq.Header.Set("Authorization", "Bearer "+adminTok)
	usageW := httptest.NewRecorder()
	r.ServeHTTP(usageW, usageReq)
	if usageW.Code != http.StatusOK || !strings.Contains(usageW.Body.String(), `"svc-wealth"`) {
		t.Fatalf("GET /usage failed: %d %s", usageW.Code, usageW.Body.String())
	}

	// 5. Initial HTML visit to /api/ai/console (supports pf_access Cookie as in Kong public_routes!)
	htmlReq := httptest.NewRequest(http.MethodGet, "/api/ai/console", nil)
	htmlReq.AddCookie(&http.Cookie{Name: "pf_access", Value: adminTok})
	htmlW := httptest.NewRecorder()
	r.ServeHTTP(htmlW, htmlReq)
	if htmlW.Code != http.StatusOK {
		t.Fatalf("GET /api/ai/console HTML failed: %d", htmlW.Code)
	}
	htmlBody := htmlW.Body.String()
	if !strings.Contains(htmlBody, "/platform/ui/v1/pf-ui.css") || !strings.Contains(htmlBody, `/api/ai/console/assets/`) {
		t.Fatalf("console HTML missing pf-ui or Vite assets:\n%s", htmlBody)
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

	// 6. X-Inertia: true JSON & Partial Reload (only: providers)
	partReq := httptest.NewRequest(http.MethodGet, "/api/ai/console", nil)
	partReq.Header.Set("Authorization", "Bearer "+adminTok)
	partReq.Header.Set(pfinertia.HeaderInertia, "true")
	partReq.Header.Set(pfinertia.HeaderVersion, eng.Version())
	partReq.Header.Set(pfinertia.HeaderPartialComponent, "Console/Index")
	partReq.Header.Set(pfinertia.HeaderPartialData, "providers")
	partW := httptest.NewRecorder()
	r.ServeHTTP(partW, partReq)
	if partW.Code != http.StatusOK || partW.Header().Get(pfinertia.HeaderInertia) != "true" {
		t.Fatalf("partial X-Inertia GET failed: %d %s", partW.Code, partW.Body.String())
	}
	var partPage pfinertia.Page
	if err := json.Unmarshal(partW.Body.Bytes(), &partPage); err != nil {
		t.Fatalf("decode partial inertia JSON: %v", err)
	}
	if _, hasUsage := partPage.Props["usage"]; hasUsage {
		t.Fatalf("expected usage omitted on partial reload for providers: %+v", partPage.Props)
	}
	provs, ok := partPage.Props["providers"].([]any)
	if !ok || len(provs) != 2 {
		t.Fatalf("expected 2 providers in partial reload, got %+v", partPage.Props["providers"])
	}

	// 7. Inertia POST /api/ai/admin/keys -> 303 See Other + flash cookie
	inertiaKeyReq := httptest.NewRequest(http.MethodPost, "/api/ai/admin/keys", bytes.NewBufferString(`{"name":"svc-console-test"}`))
	inertiaKeyReq.Header.Set("Authorization", "Bearer "+adminTok)
	inertiaKeyReq.Header.Set("Content-Type", "application/json")
	inertiaKeyReq.Header.Set(pfinertia.HeaderInertia, "true")
	inertiaKeyW := httptest.NewRecorder()
	r.ServeHTTP(inertiaKeyW, inertiaKeyReq)
	if inertiaKeyW.Code != http.StatusSeeOther {
		t.Fatalf("expected 303 See Other on Inertia key create, got %d", inertiaKeyW.Code)
	}

	// 8. Delete alias, key, and second provider
	for _, target := range []string{
		"/api/ai/admin/aliases/" + strconv.FormatInt(aliasCreated.ID, 10),
		"/api/ai/admin/keys/" + strconv.FormatInt(keyCreated.ID, 10),
		"/api/ai/admin/providers/" + strconv.FormatInt(provCreated.ID, 10),
	} {
		delReq := httptest.NewRequest(http.MethodDelete, target, nil)
		delReq.Header.Set("Authorization", "Bearer "+adminTok)
		delW := httptest.NewRecorder()
		r.ServeHTTP(delW, delReq)
		if delW.Code != http.StatusOK {
			t.Fatalf("DELETE %s failed: %d %s", target, delW.Code, delW.Body.String())
		}
	}
}
