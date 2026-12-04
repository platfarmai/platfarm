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
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/golang-jwt/jwt/v5"
	"github.com/platfarmai/sdk/go/pfauth"
	"github.com/platfarmai/sdk/go/pfinertia"
	"github.com/platfarmai/sdk/go/pform"
)

func setupUsersTestAuth(t *testing.T) *rsa.PrivateKey {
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

func signUsersTestJWT(t *testing.T, priv *rsa.PrivateKey, claims pfauth.Claims) string {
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

func TestResetCodeFlowAndInertiaConsole(t *testing.T) {
	gin.SetMode(gin.TestMode)
	priv := setupUsersTestAuth(t)

	adminTok := signUsersTestJWT(t, priv, pfauth.Claims{
		TokenType: "access",
		UserId:    1,
		Username:  "admin",
		Role:      "admin",
	})
	userTok := signUsersTestJWT(t, priv, pfauth.Claims{
		TokenType: "access",
		UserId:    7,
		Username:  "bob",
		Role:      "user",
	})

	var mu sync.Mutex
	var lastSentBody string
	var passwordUpdated bool
	var emailVerified bool

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/auth/service-token":
			_, _ = w.Write([]byte(`{"accessToken":"svc-tok-test"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/internal/auth/users/lookup":
			if r.URL.Query().Get("email") == "bob@example.com" || r.URL.Query().Get("username") == "bob" {
				_, _ = w.Write([]byte(`{"id":7,"email":"bob@example.com","emailVerified":false}`))
				return
			}
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":"not found"}`))
		case r.Method == http.MethodPost && r.URL.Path == "/api/notify/send":
			var payload map[string]string
			_ = json.NewDecoder(r.Body).Decode(&payload)
			mu.Lock()
			lastSentBody = payload["body"]
			mu.Unlock()
			_, _ = w.Write([]byte(`{"ok":true}`))
		case r.Method == http.MethodPost && r.URL.Path == "/internal/auth/users/7/set-password":
			mu.Lock()
			passwordUpdated = true
			mu.Unlock()
			_, _ = w.Write([]byte(`{"ok":true}`))
		case r.Method == http.MethodPost && r.URL.Path == "/internal/auth/users/7/set-email-verified":
			mu.Lock()
			emailVerified = true
			mu.Unlock()
			_, _ = w.Write([]byte(`{"ok":true}`))
		case r.Method == http.MethodGet && r.URL.Path == "/internal/auth/users":
			_, _ = w.Write([]byte(`{"items":[{"id":1,"username":"admin","role":"admin","status":1},{"id":7,"username":"bob","role":"user","status":1}],"total":2}`))
		case r.Method == http.MethodPost && r.URL.Path == "/internal/auth/users":
			_, _ = w.Write([]byte(`{"id":8,"username":"carol","password":"init-pass-123"}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer upstream.Close()

	t.Setenv("AUTH_URL", upstream.URL)
	t.Setenv("NOTIFY_URL", upstream.URL)
	t.Setenv("USERS_CLIENT_ID", "svc-users")
	t.Setenv("USERS_CLIENT_SECRET", "secret")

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

	ac := newAuthClient()
	r, eng := newRouter(ac, ormDB)

	// 1. POST /api/users/forgot -> stores ResetCode in SQLite and triggers notify
	forgotReq := httptest.NewRequest(http.MethodPost, "/api/users/forgot", bytes.NewBufferString(`{"email":"bob@example.com"}`))
	forgotReq.Header.Set("Content-Type", "application/json")
	forgotW := httptest.NewRecorder()
	r.ServeHTTP(forgotW, forgotReq)
	if forgotW.Code != http.StatusOK {
		t.Fatalf("forgot failed: %d %s", forgotW.Code, forgotW.Body.String())
	}

	codeRe := regexp.MustCompile(`\b(\d{6})\b`)
	mu.Lock()
	codeMatch := codeRe.FindStringSubmatch(lastSentBody)
	mu.Unlock()
	if len(codeMatch) != 2 {
		t.Fatalf("expected 6-digit reset code in email body %q", lastSentBody)
	}
	resetCode := codeMatch[1]

	// 2. Wrong reset code -> 401 and increments attempts
	badResetReq := httptest.NewRequest(http.MethodPost, "/api/users/reset",
		bytes.NewBufferString(`{"email":"bob@example.com","code":"000000","newPassword":"newpassword123"}`))
	badResetReq.Header.Set("Content-Type", "application/json")
	badResetW := httptest.NewRecorder()
	r.ServeHTTP(badResetW, badResetReq)
	if badResetW.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 on wrong code, got %d", badResetW.Code)
	}

	// 3. Valid reset code -> 200, updates password, marks code used (replay fails)
	goodResetReq := httptest.NewRequest(http.MethodPost, "/api/users/reset",
		bytes.NewBufferString(`{"email":"bob@example.com","code":"`+resetCode+`","newPassword":"newpassword123"}`))
	goodResetReq.Header.Set("Content-Type", "application/json")
	goodResetW := httptest.NewRecorder()
	r.ServeHTTP(goodResetW, goodResetReq)
	if goodResetW.Code != http.StatusOK || !passwordUpdated {
		t.Fatalf("reset failed: %d %s (updated=%v)", goodResetW.Code, goodResetW.Body.String(), passwordUpdated)
	}

	replayW := httptest.NewRecorder()
	replayReq := httptest.NewRequest(http.MethodPost, "/api/users/reset",
		bytes.NewBufferString(`{"email":"bob@example.com","code":"`+resetCode+`","newPassword":"newpassword123"}`))
	replayReq.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(replayW, replayReq)
	if replayW.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 on replayed code, got %d", replayW.Code)
	}

	// 4. Email verification flow (purpose = 'verify')
	vSendReq := httptest.NewRequest(http.MethodPost, "/api/users/verify-email/send", nil)
	vSendReq.Header.Set("Authorization", "Bearer "+userTok)
	vSendW := httptest.NewRecorder()
	r.ServeHTTP(vSendW, vSendReq)
	if vSendW.Code != http.StatusOK {
		t.Fatalf("verify-email/send failed: %d %s", vSendW.Code, vSendW.Body.String())
	}
	mu.Lock()
	verifyMatch := codeRe.FindStringSubmatch(lastSentBody)
	mu.Unlock()
	if len(verifyMatch) != 2 {
		t.Fatalf("missing verify code in %q", lastSentBody)
	}
	vConfirmReq := httptest.NewRequest(http.MethodPost, "/api/users/verify-email/confirm",
		bytes.NewBufferString(`{"code":"`+verifyMatch[1]+`"}`))
	vConfirmReq.Header.Set("Authorization", "Bearer "+userTok)
	vConfirmReq.Header.Set("Content-Type", "application/json")
	vConfirmW := httptest.NewRecorder()
	r.ServeHTTP(vConfirmW, vConfirmReq)
	if vConfirmW.Code != http.StatusOK || !emailVerified {
		t.Fatalf("verify-email/confirm failed: %d %s", vConfirmW.Code, vConfirmW.Body.String())
	}

	// 5. pfinertia /api/users/console HTML & X-Inertia JSON rendering + Inertia user creation
	htmlReq := httptest.NewRequest(http.MethodGet, "/api/users/console", nil)
	htmlReq.Header.Set("Authorization", "Bearer "+adminTok)
	htmlW := httptest.NewRecorder()
	r.ServeHTTP(htmlW, htmlReq)
	if htmlW.Code != http.StatusOK {
		t.Fatalf("GET /api/users/console HTML failed: %d", htmlW.Code)
	}
	htmlBody := htmlW.Body.String()
	if !strings.Contains(htmlBody, "/platform/ui/v1/pf-ui.css") || !strings.Contains(htmlBody, `/api/users/console/assets/`) {
		t.Fatalf("HTML missing pf-ui or Vite assets:\n%s", htmlBody)
	}
	dataPageRe := regexp.MustCompile(`<div id="app" data-page='([^']*)'></div>`)
	m := dataPageRe.FindStringSubmatch(htmlBody)
	if len(m) != 2 {
		t.Fatalf("missing data-page attribute in HTML:\n%s", htmlBody)
	}
	var page pfinertia.Page
	if err := json.Unmarshal([]byte(html.UnescapeString(m[1])), &page); err != nil {
		t.Fatalf("unmarshal data-page: %v", err)
	}
	if page.Component != "Console/Index" {
		t.Fatalf("unexpected component: %q", page.Component)
	}

	inertiaReq := httptest.NewRequest(http.MethodGet, "/api/users/console?limit=20&offset=0", nil)
	inertiaReq.Header.Set("Authorization", "Bearer "+adminTok)
	inertiaReq.Header.Set(pfinertia.HeaderInertia, "true")
	inertiaReq.Header.Set(pfinertia.HeaderVersion, eng.Version())
	inertiaW := httptest.NewRecorder()
	r.ServeHTTP(inertiaW, inertiaReq)
	if inertiaW.Code != http.StatusOK || inertiaW.Header().Get(pfinertia.HeaderInertia) != "true" {
		t.Fatalf("X-Inertia GET failed: %d %s", inertiaW.Code, inertiaW.Body.String())
	}
	var jsonPage pfinertia.Page
	if err := json.Unmarshal(inertiaW.Body.Bytes(), &jsonPage); err != nil {
		t.Fatalf("decode inertia JSON: %v", err)
	}
	usersSlice, ok := jsonPage.Props["users"].([]any)
	if !ok || len(usersSlice) != 2 {
		t.Fatalf("expected 2 users in Inertia props, got %+v", jsonPage.Props["users"])
	}

	// Inertia POST /api/users -> 303 See Other + flash cookie containing newCred
	createReq := httptest.NewRequest(http.MethodPost, "/api/users", bytes.NewBufferString(`{"username":"carol","role":"user"}`))
	createReq.Header.Set("Authorization", "Bearer "+adminTok)
	createReq.Header.Set("Content-Type", "application/json")
	createReq.Header.Set(pfinertia.HeaderInertia, "true")
	createW := httptest.NewRecorder()
	r.ServeHTTP(createW, createReq)
	if createW.Code != http.StatusSeeOther {
		t.Fatalf("expected 303 See Other on Inertia user create, got %d", createW.Code)
	}
}
