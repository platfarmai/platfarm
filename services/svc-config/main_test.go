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
	"net/url"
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

func TestConfigSecretHotWatchAndDownstreamCompat(t *testing.T) {
	gin.SetMode(gin.TestMode)
	priv := setupTestAuth(t)

	adminTok := signTestToken(t, priv, pfauth.Claims{
		TokenType: "access",
		UserId:    1,
		Username:  "admin",
		Role:      "admin",
		TenantId:  7,
	})
	pluginTok := signTestToken(t, priv, pfauth.Claims{
		TokenType: "service",
		Svc:       "svc-plugin-cms",
		TenantId:  7,
		Scopes:    []string{"svc-config:read"},
	})

	ormDB, err := pform.Open(":memory:")
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	if err := runMigrations(ormDB); err != nil {
		t.Fatalf("migrate: %v", err)
	}

	r, _ := newRouter(ormDB, &postgresUpstream{})

	// 1. Admin writes encrypted secret config
	putBody, _ := json.Marshal(map[string]any{
		"value":     "sk-live-super-secret",
		"valType":   "secret",
		"encrypted": true,
	})
	putReq := httptest.NewRequest(http.MethodPut, "/api/config/items/llm/openai_key", bytes.NewReader(putBody))
	putReq.Header.Set("Authorization", "Bearer "+adminTok)
	putReq.Header.Set("Content-Type", "application/json")
	putW := httptest.NewRecorder()
	r.ServeHTTP(putW, putReq)
	if putW.Code != http.StatusOK {
		t.Fatalf("PUT secret failed: %d %s", putW.Code, putW.Body.String())
	}

	// Verify DB ciphertext is NOT plaintext
	var rawRow ConfigItem
	if err := ormDB.Where("namespace = ? AND cfg_key = ?", "llm", "openai_key").First(&rawRow).Error; err != nil {
		t.Fatalf("load raw row: %v", err)
	}
	if rawRow.CfgValue == "sk-live-super-secret" {
		t.Fatalf("expected encrypted value at rest, got plaintext")
	}

	// 2. Admin list without reveal=1 masks secret; plugin service token via /watch receives decrypted value + version
	listReq := httptest.NewRequest(http.MethodGet, "/api/config/items?namespace=llm", nil)
	listReq.Header.Set("Authorization", "Bearer "+adminTok)
	listW := httptest.NewRecorder()
	r.ServeHTTP(listW, listReq)
	if listW.Code != http.StatusOK || !strings.Contains(listW.Body.String(), `"********"`) {
		t.Fatalf("expected masked value in admin list, got: %s", listW.Body.String())
	}

	watchReq := httptest.NewRequest(http.MethodGet, "/api/config/watch?namespace=llm&sinceVersion=0", nil)
	watchReq.Header.Set("Authorization", "Bearer "+pluginTok)
	watchW := httptest.NewRecorder()
	r.ServeHTTP(watchW, watchReq)
	if watchW.Code != http.StatusOK || !strings.Contains(watchW.Body.String(), `"sk-live-super-secret"`) {
		t.Fatalf("expected decrypted secret for authorized service watch, got: %d %s", watchW.Code, watchW.Body.String())
	}

	// 3. Downstream Nacos client compatibility (POST + GET /compat/nacos/v1/cs/configs)
	nacosForm := url.Values{
		"dataId":  {"rate.limit"},
		"group":   {"gateway"},
		"content": {"250"},
	}
	nPost := httptest.NewRequest(http.MethodPost, "/api/config/compat/nacos/v1/cs/configs", strings.NewReader(nacosForm.Encode()))
	nPost.Header.Set("Authorization", "Bearer "+adminTok)
	nPost.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	nPostW := httptest.NewRecorder()
	r.ServeHTTP(nPostW, nPost)
	if nPostW.Code != http.StatusOK || nPostW.Body.String() != "true" {
		t.Fatalf("Nacos compat POST failed: %d %s", nPostW.Code, nPostW.Body.String())
	}

	nGet := httptest.NewRequest(http.MethodGet, "/api/config/compat/nacos/v1/cs/configs?dataId=rate.limit&group=gateway", nil)
	nGet.Header.Set("Authorization", "Bearer "+pluginTok)
	nGetW := httptest.NewRecorder()
	r.ServeHTTP(nGetW, nGet)
	if nGetW.Code != http.StatusOK || nGetW.Body.String() != "250" {
		t.Fatalf("Nacos compat GET failed: %d %s", nGetW.Code, nGetW.Body.String())
	}

	// 4. Downstream Apollo client compatibility (GET /compat/apollo/configs/:appId/:cluster/:namespace + 304 releaseKey)
	aGet := httptest.NewRequest(http.MethodGet, "/api/config/compat/apollo/configs/cms/default/gateway", nil)
	aGet.Header.Set("Authorization", "Bearer "+pluginTok)
	aGetW := httptest.NewRecorder()
	r.ServeHTTP(aGetW, aGet)
	if aGetW.Code != http.StatusOK || !strings.Contains(aGetW.Body.String(), `"rate.limit":"250"`) {
		t.Fatalf("Apollo compat GET failed: %d %s", aGetW.Code, aGetW.Body.String())
	}
	var apolloResp struct {
		ReleaseKey string `json:"releaseKey"`
	}
	_ = json.Unmarshal(aGetW.Body.Bytes(), &apolloResp)

	a304 := httptest.NewRequest(http.MethodGet, "/api/config/compat/apollo/configs/cms/default/gateway?releaseKey="+url.QueryEscape(apolloResp.ReleaseKey), nil)
	a304.Header.Set("Authorization", "Bearer "+pluginTok)
	a304W := httptest.NewRecorder()
	r.ServeHTTP(a304W, a304)
	if a304W.Code != http.StatusNotModified {
		t.Fatalf("expected Apollo 304 NotModified, got %d", a304W.Code)
	}

	// 5. Console Inertia HTML check
	htmlReq := httptest.NewRequest(http.MethodGet, "/api/config/console", nil)
	htmlReq.Header.Set("Authorization", "Bearer "+adminTok)
	htmlW := httptest.NewRecorder()
	r.ServeHTTP(htmlW, htmlReq)
	if htmlW.Code != http.StatusOK || !strings.Contains(htmlW.Body.String(), `/api/config/console/assets/`) {
		t.Fatalf("console HTML missing Vite assets: %d", htmlW.Code)
	}
	re := regexp.MustCompile(`<div id="app" data-page='([^']*)'></div>`)
	m := re.FindStringSubmatch(htmlW.Body.String())
	if len(m) != 2 {
		t.Fatalf("missing data-page in console HTML")
	}
	var page pfinertia.Page
	if err := json.Unmarshal([]byte(html.UnescapeString(m[1])), &page); err != nil || page.Component != "Console/Index" {
		t.Fatalf("unexpected Inertia page: %+v err=%v", page, err)
	}
}

func TestConfigUpstreamNacosAndApolloBridges(t *testing.T) {
	gin.SetMode(gin.TestMode)
	priv := setupTestAuth(t)
	adminTok := signTestToken(t, priv, pfauth.Claims{TokenType: "access", UserId: 1, Username: "admin", Role: "admin"})

	// Mock Nacos & Apollo server
	publishedToNacos := false
	mockSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/nacos/v1/cs/configs":
			publishedToNacos = true
			_, _ = w.Write([]byte("true"))
		case r.Method == http.MethodGet && r.URL.Path == "/nacos/v1/cs/configs":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"pageItems": []map[string]string{{"dataId": "from.nacos", "content": "ok-nacos"}},
			})
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/configs/platfarm/default/app"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"configurations": map[string]string{"from.apollo": "ok-apollo"},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer mockSrv.Close()

	ormDB, err := pform.Open(":memory:")
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	_ = runMigrations(ormDB)

	// Test Nacos upstream driver
	t.Setenv("CONFIG_BACKEND", "nacos")
	t.Setenv("NACOS_ADDR", mockSrv.URL)
	rNacos, _ := newRouter(ormDB, newUpstreamDriverFromEnv())

	pubBody, _ := json.Marshal(map[string]any{"value": "hello", "valType": "text"})
	pubReq := httptest.NewRequest(http.MethodPut, "/api/config/items/app/k1", bytes.NewReader(pubBody))
	pubReq.Header.Set("Authorization", "Bearer "+adminTok)
	pubReq.Header.Set("Content-Type", "application/json")
	pubW := httptest.NewRecorder()
	rNacos.ServeHTTP(pubW, pubReq)
	if pubW.Code != http.StatusOK || !publishedToNacos {
		t.Fatalf("expected Nacos upstream publish, got %d (published=%v)", pubW.Code, publishedToNacos)
	}

	listReq := httptest.NewRequest(http.MethodGet, "/api/config/items?namespace=app", nil)
	listReq.Header.Set("Authorization", "Bearer "+adminTok)
	listW := httptest.NewRecorder()
	rNacos.ServeHTTP(listW, listReq)
	if !strings.Contains(listW.Body.String(), `"from.nacos"`) {
		t.Fatalf("expected item synced from Nacos upstream, got: %s", listW.Body.String())
	}

	// Test Apollo upstream driver
	t.Setenv("CONFIG_BACKEND", "apollo")
	t.Setenv("APOLLO_CONFIG_URL", mockSrv.URL)
	rApollo, _ := newRouter(ormDB, newUpstreamDriverFromEnv())

	aListReq := httptest.NewRequest(http.MethodGet, "/api/config/items?namespace=app", nil)
	aListReq.Header.Set("Authorization", "Bearer "+adminTok)
	aListW := httptest.NewRecorder()
	rApollo.ServeHTTP(aListW, aListReq)
	if !strings.Contains(aListW.Body.String(), `"from.apollo"`) {
		t.Fatalf("expected item synced from Apollo upstream, got: %s", aListW.Body.String())
	}
}
