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
	"net/url"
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

func setupTestAdminJWT(t *testing.T) string {
	t.Helper()
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	pubDER, err := x509.MarshalPKIXPublicKey(&priv.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	pubPath := filepath.Join(t.TempDir(), "jwt.pub")
	if err := os.WriteFile(pubPath, pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: pubDER}), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("JWT_PUBLIC_KEY_FILE", pubPath)
	pfauth.Load()

	tok := jwt.NewWithClaims(jwt.SigningMethodRS256, jwt.MapClaims{
		"iss":       "pf-auth",
		"aud":       "platfarm",
		"tokenType": "access",
		"userId":    1,
		"username":  "admin",
		"role":      "admin",
		"exp":       time.Now().Add(time.Hour).Unix(),
	})
	signed, err := tok.SignedString(priv)
	if err != nil {
		t.Fatal(err)
	}
	return signed
}

func TestDiscordGoogleAndZeroCodeCustomOIDCFlow(t *testing.T) {
	gin.SetMode(gin.TestMode)
	adminJWT := setupTestAdminJWT(t)

	// Mock upstream OAuth/OIDC server + internal auth server
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/auth/service-token":
			_ = json.NewEncoder(w).Encode(map[string]any{"accessToken": "svc-tok-1"})
		case "/internal/auth/external-login":
			var req map[string]string
			_ = json.NewDecoder(r.Body).Decode(&req)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"accessToken": "pf-jwt-for-" + req["Provider"] + "-" + req["ExternalId"],
				"displayName": req["DisplayName"],
			})
		case "/discord/token":
			_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "dc-access-1"})
		case "/discord/me":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":          "987654321",
				"global_name": "DiscordGamer",
				"email":       "gamer@discord.test",
			})
		case "/linuxdo/.well-known/openid-configuration":
			base := "http://" + r.Host + "/linuxdo"
			_ = json.NewEncoder(w).Encode(map[string]any{
				"authorization_endpoint": base + "/authorize",
				"token_endpoint":         base + "/token",
				"userinfo_endpoint":      base + "/userinfo",
			})
		case "/linuxdo/token":
			user, pass, ok := r.BasicAuth()
			if !ok || user != "ld-cid" || pass != "ld-sec" {
				w.WriteHeader(401)
				_ = json.NewEncoder(w).Encode(map[string]any{"error": "invalid_client"})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "ld-tok-99"})
		case "/linuxdo/userinfo":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{
					"id":       42,
					"username": "geek42",
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()

	t.Setenv("AUTH_URL", upstream.URL)
	t.Setenv("PF_CLIENT_ID", "svc-oauth")
	t.Setenv("PF_CLIENT_SECRET", "sec")
	t.Setenv("SELF_URL", "https://app.example.com")

	origAuthHTTP := authHTTP
	authHTTP = upstream.Client()
	origOverride := outboundHTTPOverride
	outboundHTTPOverride = upstream.Client()
	defer func() {
		authHTTP = origAuthHTTP
		outboundHTTPOverride = origOverride
	}()

	db, err := pform.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	if err := initOAuthDB(db); err != nil {
		t.Fatal(err)
	}
	st = newStore(db)
	r := newRouter(db)

	// 1. Configure Discord via Admin API (using Cookie pf_access to verify Console SSO cookie auth!)
	discordCfg, _ := json.Marshal(map[string]any{
		"driver":       "discord",
		"displayName":  "Discord",
		"enabled":      true,
		"clientId":     "dc-client-id",
		"clientSecret": "dc-super-secret",
		"authUrl":      upstream.URL + "/discord/authorize",
		"tokenUrl":     upstream.URL + "/discord/token",
		"userInfoUrl":  upstream.URL + "/discord/me",
	})
	putReq := httptest.NewRequest(http.MethodPut, "/api/oauth/admin/providers/discord", bytes.NewReader(discordCfg))
	putReq.Header.Set("Content-Type", "application/json")
	putReq.AddCookie(&http.Cookie{Name: "pf_access", Value: adminJWT})
	putW := httptest.NewRecorder()
	r.ServeHTTP(putW, putReq)
	if putW.Code != 200 {
		t.Fatalf("PUT discord failed: %d %s", putW.Code, putW.Body.String())
	}

	// 2. Dynamically register a brand-new custom OIDC provider ("linuxdo") with Basic Auth & nested JSON field mapping
	customCfg, _ := json.Marshal(map[string]any{
		"driver":       "oidc",
		"displayName":  "LinuxDo",
		"enabled":      true,
		"clientId":     "ld-cid",
		"clientSecret": "ld-sec",
		"issuerUrl":    upstream.URL + "/linuxdo",
		"idField":      "data.id",
		"nameField":    "data.username",
		"authStyle":    "basic",
	})
	putCustom := httptest.NewRequest(http.MethodPut, "/api/oauth/admin/providers/linuxdo", bytes.NewReader(customCfg))
	putCustom.Header.Set("Content-Type", "application/json")
	putCustom.Header.Set("Authorization", "Bearer "+adminJWT)
	putCW := httptest.NewRecorder()
	r.ServeHTTP(putCW, putCustom)
	if putCW.Code != 200 {
		t.Fatalf("PUT linuxdo failed: %d %s", putCW.Code, putCW.Body.String())
	}

	// 3. Public /api/oauth/providers returns both Discord & LinuxDo without leaking secrets
	pubW := httptest.NewRecorder()
	r.ServeHTTP(pubW, httptest.NewRequest(http.MethodGet, "/api/oauth/providers", nil))
	if pubW.Code != 200 || !strings.Contains(pubW.Body.String(), `"discord"`) || !strings.Contains(pubW.Body.String(), `"linuxdo"`) {
		t.Fatalf("unexpected public providers list: %d %s", pubW.Code, pubW.Body.String())
	}
	if strings.Contains(pubW.Body.String(), "dc-super-secret") || strings.Contains(pubW.Body.String(), "ld-sec") {
		t.Fatalf("secret leaked in public providers list!")
	}

	// 4. Full Discord authorize (?return_to=/welcome) -> callback 302 redirect -> one-time exchange
	authReq := httptest.NewRequest(http.MethodGet, "/api/oauth/discord/authorize?return_to=/welcome", nil)
	authW := httptest.NewRecorder()
	r.ServeHTTP(authW, authReq)
	if authW.Code != http.StatusFound {
		t.Fatalf("expected 302 from discord authorize, got %d %s", authW.Code, authW.Body.String())
	}
	locURL, err := url.Parse(authW.Header().Get("Location"))
	if err != nil {
		t.Fatal(err)
	}
	state := locURL.Query().Get("state")
	if state == "" {
		t.Fatalf("missing state in redirect %s", locURL)
	}

	cbReq := httptest.NewRequest(http.MethodGet, "/api/oauth/discord/callback?code=dc-code&state="+url.QueryEscape(state), nil)
	cbW := httptest.NewRecorder()
	r.ServeHTTP(cbW, cbReq)
	if cbW.Code != http.StatusFound {
		t.Fatalf("expected 302 return_to redirect from callback, got %d %s", cbW.Code, cbW.Body.String())
	}
	retLoc, _ := url.Parse(cbW.Header().Get("Location"))
	if retLoc.Path != "/welcome" || retLoc.Query().Get("oauth_code") == "" {
		t.Fatalf("unexpected return_to redirect: %s", cbW.Header().Get("Location"))
	}

	exBody, _ := json.Marshal(map[string]string{"code": retLoc.Query().Get("oauth_code")})
	exReq := httptest.NewRequest(http.MethodPost, "/api/oauth/exchange", bytes.NewReader(exBody))
	exReq.Header.Set("Content-Type", "application/json")
	exW := httptest.NewRecorder()
	r.ServeHTTP(exW, exReq)
	if exW.Code != 200 || !strings.Contains(exW.Body.String(), "pf-jwt-for-discord-987654321") {
		t.Fatalf("unexpected discord exchange response: %d %s", exW.Code, exW.Body.String())
	}

	// 5. Full custom OIDC ("linuxdo") authorize -> callback JSON -> exchange
	ldAuthW := httptest.NewRecorder()
	r.ServeHTTP(ldAuthW, httptest.NewRequest(http.MethodGet, "/api/oauth/linuxdo/authorize", nil))
	if ldAuthW.Code != http.StatusFound {
		t.Fatalf("expected 302 from linuxdo OIDC authorize, got %d %s", ldAuthW.Code, ldAuthW.Body.String())
	}
	ldLoc, _ := url.Parse(ldAuthW.Header().Get("Location"))
	ldState := ldLoc.Query().Get("state")

	ldCbW := httptest.NewRecorder()
	r.ServeHTTP(ldCbW, httptest.NewRequest(http.MethodGet, "/api/oauth/linuxdo/callback?code=ld-code&state="+url.QueryEscape(ldState), nil))
	if ldCbW.Code != 200 {
		t.Fatalf("expected 200 JSON from linuxdo callback, got %d %s", ldCbW.Code, ldCbW.Body.String())
	}
	var cbOut map[string]any
	_ = json.Unmarshal(ldCbW.Body.Bytes(), &cbOut)
	ldExBody, _ := json.Marshal(map[string]any{"code": cbOut["exchangeCode"]})
	ldExReq := httptest.NewRequest(http.MethodPost, "/api/oauth/exchange", bytes.NewReader(ldExBody))
	ldExW := httptest.NewRecorder()
	r.ServeHTTP(ldExW, ldExReq)
	if ldExW.Code != 200 || !strings.Contains(ldExW.Body.String(), "pf-jwt-for-linuxdo-42") {
		t.Fatalf("unexpected linuxdo exchange response: %d %s", ldExW.Code, ldExW.Body.String())
	}
}
