package main

import (
	"bytes"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"net"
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
	t.Setenv("PFNET_ALLOW_LOCAL_TEST", "1")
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
				"verified":    true,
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

func TestExternalRedirectAllowlistHMACAndAESGCMAndTicketMode(t *testing.T) {
	gin.SetMode(gin.TestMode)
	t.Setenv("PFNET_ALLOW_LOCAL_TEST", "1")
	adminJWT := setupTestAdminJWT(t)

	var externalLoginCalls int
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/auth/service-token":
			_ = json.NewEncoder(w).Encode(map[string]any{"accessToken": "svc-tok"})
		case "/internal/auth/external-login":
			externalLoginCalls++
			_ = json.NewEncoder(w).Encode(map[string]any{"accessToken": "pf-user-jwt"})
		case "/discord/token":
			_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "dc-tok"})
		case "/discord/me":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":          "777888999",
				"global_name": "ExternalSiteUser",
				"email":       "secret-user@shop.test",
				"verified":    true,
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()

	t.Setenv("AUTH_URL", upstream.URL)
	t.Setenv("PF_CLIENT_ID", "svc-oauth")
	t.Setenv("PF_CLIENT_SECRET", "sec")
	t.Setenv("SELF_URL", "https://sso.platfarm.test")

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

	// Enable Discord provider
	dcCfg, _ := json.Marshal(map[string]any{
		"driver": "discord", "displayName": "Discord", "enabled": true,
		"clientId": "dc-id", "clientSecret": "dc-sec",
		"authUrl": upstream.URL + "/discord/authorize", "tokenUrl": upstream.URL + "/discord/token", "userInfoUrl": upstream.URL + "/discord/me",
	})
	reqDC := httptest.NewRequest(http.MethodPut, "/api/oauth/admin/providers/discord", bytes.NewReader(dcCfg))
	reqDC.Header.Set("Authorization", "Bearer "+adminJWT)
	r.ServeHTTP(httptest.NewRecorder(), reqDC)

	// 1. Create External Redirect Client (Pure Broker Mode: issuePlatformUser=false, encryptPayload=true)
	clCfg, _ := json.Marshal(map[string]any{
		"name":              "Overseas Shop Cluster",
		"allowedRedirects":  "https://*.shop.example.com/sso/callback\nhttps://partner.io/login/cb",
		"allowedProviders":  "discord,google",
		"encryptPayload":    true,
		"deliveryMode":      "payload",
		"issuePlatformUser": false,
	})
	putCl := httptest.NewRequest(http.MethodPut, "/api/oauth/admin/clients/shop-cluster", bytes.NewReader(clCfg))
	putCl.Header.Set("Authorization", "Bearer "+adminJWT)
	putClW := httptest.NewRecorder()
	r.ServeHTTP(putClW, putCl)
	if putClW.Code != 200 {
		t.Fatalf("PUT client failed: %d %s", putClW.Code, putClW.Body.String())
	}
	var createResp struct {
		GeneratedSecret string `json:"generatedSecret"`
	}
	_ = json.Unmarshal(putClW.Body.Bytes(), &createResp)
	if len(createResp.GeneratedSecret) != 64 {
		t.Fatalf("expected 64-char hex secret, got %q", createResp.GeneratedSecret)
	}

	// 2. Reject evil open-redirect attempts (domain suffix spoofing & unlisted host)
	for _, badURI := range []string{
		"https://evil.com/sso/callback",
		"https://uk.shop.example.com.evil.com/sso/callback",
		"javascript:alert(1)",
	} {
		wBad := httptest.NewRecorder()
		r.ServeHTTP(wBad, httptest.NewRequest(http.MethodGet, "/api/oauth/discord/authorize?client_id=shop-cluster&redirect_uri="+url.QueryEscape(badURI), nil))
		if wBad.Code != http.StatusForbidden {
			t.Fatalf("expected 403 for disallowed redirect_uri %q, got %d", badURI, wBad.Code)
		}
	}

	// 3. Allow wildcard subdomain redirect -> AES-256-GCM + HMAC-SHA256 payload delivery
	goodTarget := "https://uk.shop.example.com/sso/callback?from=cart"
	wAuth := httptest.NewRecorder()
	r.ServeHTTP(wAuth, httptest.NewRequest(http.MethodGet, "/api/oauth/discord/authorize?client_id=shop-cluster&ext_state=order-99&redirect_uri="+url.QueryEscape(goodTarget), nil))
	if wAuth.Code != http.StatusFound {
		t.Fatalf("expected 302 authorize redirect, got %d %s", wAuth.Code, wAuth.Body.String())
	}
	upLoc, _ := url.Parse(wAuth.Header().Get("Location"))
	state := upLoc.Query().Get("state")

	wCb := httptest.NewRecorder()
	r.ServeHTTP(wCb, httptest.NewRequest(http.MethodGet, "/api/oauth/discord/callback?code=dc-1&state="+url.QueryEscape(state), nil))
	if wCb.Code != http.StatusFound {
		t.Fatalf("expected 302 third-party redirect, got %d %s", wCb.Code, wCb.Body.String())
	}
	finalLoc := wCb.Header().Get("Location")
	// Email MUST NOT appear in plaintext in redirect URL when AES-256-GCM is active
	if strings.Contains(finalLoc, "secret-user@shop.test") || strings.Contains(finalLoc, "777888999") {
		t.Fatalf("plaintext PII leaked into encrypted redirect URL: %s", finalLoc)
	}
	// Pure broker mode MUST NOT create a user in pf_auth
	if externalLoginCalls != 0 {
		t.Fatalf("expected 0 internal external-login calls in pure broker mode, got %d", externalLoginCalls)
	}

	parsedFinal, _ := url.Parse(finalLoc)
	fq := parsedFinal.Query()
	if fq.Get("from") != "cart" || fq.Get("state") != "order-99" || fq.Get("pf_enc") != "aes-256-gcm" {
		t.Fatalf("unexpected query params on redirect: %s", finalLoc)
	}

	assertion, err := verifyAndDecodeAssertion(
		createResp.GeneratedSecret,
		fq.Get("pf_client"), fq.Get("pf_ts"), fq.Get("pf_nonce"),
		fq.Get("pf_enc"), fq.Get("pf_payload"), fq.Get("pf_sig"),
		300,
	)
	if err != nil {
		t.Fatalf("verifyAndDecodeAssertion failed: %v", err)
	}
	if assertion.Subject != "777888999" || assertion.Email != "secret-user@shop.test" || assertion.State != "order-99" {
		t.Fatalf("unexpected decrypted assertion: %+v", assertion)
	}

	// Tampering signature must fail verification
	if _, err := verifyAndDecodeAssertion(
		createResp.GeneratedSecret,
		fq.Get("pf_client"), fq.Get("pf_ts"), fq.Get("pf_nonce"),
		fq.Get("pf_enc"), fq.Get("pf_payload"), "00"+fq.Get("pf_sig")[2:],
		300,
	); err == nil {
		t.Fatalf("expected tampered signature to fail")
	}

	// 4. Test Server-to-Server Ticket Mode (`delivery=ticket` + POST /api/oauth/external/verify)
	wAuthTicket := httptest.NewRecorder()
	r.ServeHTTP(wAuthTicket, httptest.NewRequest(http.MethodGet, "/api/oauth/discord/authorize?client_id=shop-cluster&delivery=ticket&ext_state=tk-1&redirect_uri="+url.QueryEscape("https://partner.io/login/cb"), nil))
	tLoc, _ := url.Parse(wAuthTicket.Header().Get("Location"))
	wCbTicket := httptest.NewRecorder()
	r.ServeHTTP(wCbTicket, httptest.NewRequest(http.MethodGet, "/api/oauth/discord/callback?code=dc-2&state="+url.QueryEscape(tLoc.Query().Get("state")), nil))
	if wCbTicket.Code != http.StatusFound {
		t.Fatalf("expected 302 for ticket delivery, got %d", wCbTicket.Code)
	}
	cbTicketURL, _ := url.Parse(wCbTicket.Header().Get("Location"))
	ticket := cbTicketURL.Query().Get("pf_ticket")
	if ticket == "" {
		t.Fatalf("missing pf_ticket in %s", cbTicketURL)
	}

	tsNow := "1796400000" // use live time below
	tsNow = fq.Get("pf_ts")
	verifyNonce := "nonce12345"
	verifySig := computeTicketVerifyHMAC(createResp.GeneratedSecret, "shop-cluster", ticket, tsNow, verifyNonce)
	vBody, _ := json.Marshal(map[string]string{
		"clientId": "shop-cluster",
		"ticket":   ticket,
		"ts":       tsNow,
		"nonce":    verifyNonce,
		"sig":      verifySig,
	})
	vReq := httptest.NewRequest(http.MethodPost, "/api/oauth/external/verify", bytes.NewReader(vBody))
	vReq.Header.Set("Content-Type", "application/json")
	vW := httptest.NewRecorder()
	r.ServeHTTP(vW, vReq)
	if vW.Code != 200 || !strings.Contains(vW.Body.String(), "secret-user@shop.test") {
		t.Fatalf("ticket verify failed: %d %s", vW.Code, vW.Body.String())
	}

	// Replay of same ticket must return 401
	vReplayW := httptest.NewRecorder()
	r.ServeHTTP(vReplayW, httptest.NewRequest(http.MethodPost, "/api/oauth/external/verify", bytes.NewReader(vBody)))
	if vReplayW.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 on ticket replay, got %d", vReplayW.Code)
	}
}

func TestProfileAvatarExtraErrorRedirectAndJSONTokenStyle(t *testing.T) {
	gin.SetMode(gin.TestMode)
	t.Setenv("PFNET_ALLOW_LOCAL_TEST", "1")
	t.Setenv("OAUTH_SECRET_KEY", "test-secret-key-for-avatar-and-json-token")
	t.Setenv("SELF_URL", "http://platfarm.test")
	adminJWT := setupTestAdminJWT(t)

	mockUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/discord/token":
			_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "dc-tok"})
		case "/discord/me":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":            "99887766",
				"username":      "gamer01",
				"global_name":   "Gamer Zero",
				"discriminator": "0001",
				"avatar":        "a_hash123",
				"email":         "gamer01@test.gg",
				"verified":      true,
			})
		case "/wallet/token":
			if !strings.Contains(r.Header.Get("Content-Type"), "application/json") {
				w.WriteHeader(http.StatusUnsupportedMediaType)
				return
			}
			// Non-standard nested token envelope
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{"access_token": "w-tok-1"},
			})
		case "/wallet/userinfo":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"sub":            "wallet-sub-42",
					"username":       "sol_user",
					"avatar":         "https://cdn.example.com/u/42.png",
					"wallet_address": "0xAbCd1234",
					"wallet_type":    "evm",
				},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer mockUpstream.Close()

	origOverride := outboundHTTPOverride
	outboundHTTPOverride = mockUpstream.Client()
	defer func() { outboundHTTPOverride = origOverride }()

	db, err := pform.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	if err := initOAuthDB(db); err != nil {
		t.Fatal(err)
	}
	st = newStore(db)
	r := newRouter(db)

	// 1. Configure Discord & custom JSON-token OAuth2 provider + broker client
	putJSON := func(path string, body map[string]any) *httptest.ResponseRecorder {
		raw, _ := json.Marshal(body)
		req := httptest.NewRequest(http.MethodPut, path, bytes.NewReader(raw))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+adminJWT)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("PUT %s failed: %d %s", path, w.Code, w.Body.String())
		}
		return w
	}
	putJSON("/api/oauth/admin/providers/discord", map[string]any{
		"driver": "discord", "displayName": "Discord", "enabled": true,
		"clientId": "dc-id", "clientSecret": "dc-sec",
		"authUrl": mockUpstream.URL + "/discord/auth", "tokenUrl": mockUpstream.URL + "/discord/token",
		"userInfoUrl": mockUpstream.URL + "/discord/me",
	})
	putJSON("/api/oauth/admin/providers/walletgw", map[string]any{
		"driver": "oauth2", "displayName": "WalletGW", "enabled": true,
		"clientId": "wg-id", "clientSecret": "wg-sec", "authStyle": "json",
		"authUrl": mockUpstream.URL + "/wallet/auth", "tokenUrl": mockUpstream.URL + "/wallet/token",
		"userInfoUrl": mockUpstream.URL + "/wallet/userinfo",
	})
	clW := putJSON("/api/oauth/admin/clients/gametrade", map[string]any{
		"name": "GameTrade", "enabled": true,
		"allowedRedirects":  "https://www.clearfell.gg/auth/callback",
		"allowedProviders":  "discord,walletgw",
		"encryptPayload":    true,
		"deliveryMode":      "payload",
		"issuePlatformUser": false,
	})
	var clResp struct {
		GeneratedSecret string `json:"generatedSecret"`
	}
	_ = json.Unmarshal(clW.Body.Bytes(), &clResp)

	// 2. Discord callback includes CDN avatar URL, username, avatarHash, and discriminator
	wA := httptest.NewRecorder()
	r.ServeHTTP(wA, httptest.NewRequest(http.MethodGet,
		"/api/oauth/discord/authorize?client_id=gametrade&ext_state=bind:1&redirect_uri="+url.QueryEscape("https://www.clearfell.gg/auth/callback"), nil))
	uA, _ := url.Parse(wA.Header().Get("Location"))
	wCb := httptest.NewRecorder()
	r.ServeHTTP(wCb, httptest.NewRequest(http.MethodGet, "/api/oauth/discord/callback?code=c1&state="+url.QueryEscape(uA.Query().Get("state")), nil))
	if wCb.Code != http.StatusFound {
		t.Fatalf("discord cb got %d %s", wCb.Code, wCb.Body.String())
	}
	fURL, _ := url.Parse(wCb.Header().Get("Location"))
	fq := fURL.Query()
	assertion, err := verifyAndDecodeAssertion(clResp.GeneratedSecret, fq.Get("pf_client"), fq.Get("pf_ts"), fq.Get("pf_nonce"), fq.Get("pf_enc"), fq.Get("pf_payload"), fq.Get("pf_sig"), 300)
	if err != nil {
		t.Fatalf("verify discord assertion: %v", err)
	}
	if assertion.Username != "gamer01" || assertion.Avatar != "https://cdn.discordapp.com/avatars/99887766/a_hash123.png" {
		t.Fatalf("missing username/avatar: %+v", assertion)
	}
	if assertion.Extra["discriminator"] != "0001" || assertion.Extra["avatarHash"] != "a_hash123" {
		t.Fatalf("missing discord extra fields: %+v", assertion.Extra)
	}

	// 3. Upstream cancellation (?error=access_denied) redirects cleanly back to allowlisted redirect_uri
	wCancelA := httptest.NewRecorder()
	r.ServeHTTP(wCancelA, httptest.NewRequest(http.MethodGet,
		"/api/oauth/discord/authorize?client_id=gametrade&ext_state=st-cancel&redirect_uri="+url.QueryEscape("https://www.clearfell.gg/auth/callback"), nil))
	uCancelA, _ := url.Parse(wCancelA.Header().Get("Location"))
	wCancelCb := httptest.NewRecorder()
	r.ServeHTTP(wCancelCb, httptest.NewRequest(http.MethodGet,
		"/api/oauth/discord/callback?error=access_denied&error_description=user+cancelled&state="+url.QueryEscape(uCancelA.Query().Get("state")), nil))
	if wCancelCb.Code != http.StatusFound {
		t.Fatalf("cancel callback want 302, got %d %s", wCancelCb.Code, wCancelCb.Body.String())
	}
	cURL, _ := url.Parse(wCancelCb.Header().Get("Location"))
	if cURL.Host != "www.clearfell.gg" || cURL.Query().Get("error") != "access_denied" || cURL.Query().Get("state") != "st-cancel" {
		t.Fatalf("unexpected cancel redirect: %s", cURL.String())
	}

	// 4. Custom JSON-token provider with nested data.access_token and wallet extra claims
	wWA := httptest.NewRecorder()
	r.ServeHTTP(wWA, httptest.NewRequest(http.MethodGet,
		"/api/oauth/walletgw/authorize?client_id=gametrade&redirect_uri="+url.QueryEscape("https://www.clearfell.gg/auth/callback"), nil))
	uWA, _ := url.Parse(wWA.Header().Get("Location"))
	wWCb := httptest.NewRecorder()
	r.ServeHTTP(wWCb, httptest.NewRequest(http.MethodGet, "/api/oauth/walletgw/callback?code=w1&state="+url.QueryEscape(uWA.Query().Get("state")), nil))
	if wWCb.Code != http.StatusFound {
		t.Fatalf("walletgw cb got %d %s", wWCb.Code, wWCb.Body.String())
	}
	wfURL, _ := url.Parse(wWCb.Header().Get("Location"))
	wq := wfURL.Query()
	wAssert, err := verifyAndDecodeAssertion(clResp.GeneratedSecret, wq.Get("pf_client"), wq.Get("pf_ts"), wq.Get("pf_nonce"), wq.Get("pf_enc"), wq.Get("pf_payload"), wq.Get("pf_sig"), 300)
	if err != nil {
		t.Fatalf("verify walletgw assertion: %v", err)
	}
	if wAssert.Subject != "wallet-sub-42" || wAssert.Avatar != "https://cdn.example.com/u/42.png" || wAssert.Extra["wallet_address"] != "0xAbCd1234" {
		t.Fatalf("unexpected walletgw assertion: %+v", wAssert)
	}
}

func TestOAuthSecurityHardening(t *testing.T) {
	gin.SetMode(gin.TestMode)
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	pubDER, _ := x509.MarshalPKIXPublicKey(&priv.PublicKey)
	pubPath := filepath.Join(t.TempDir(), "jwt.pub")
	_ = os.WriteFile(pubPath, pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: pubDER}), 0o644)
	t.Setenv("JWT_PUBLIC_KEY_FILE", pubPath)
	pfauth.Load()

	signTok := func(tenantID int) string {
		tok := jwt.NewWithClaims(jwt.SigningMethodRS256, jwt.MapClaims{
			"iss":       "pf-auth",
			"tokenType": "access",
			"userId":    1,
			"username":  "admin",
			"role":      "admin",
			"tenantId":  tenantID,
			"exp":       time.Now().Add(time.Hour).Unix(),
		})
		s, _ := tok.SignedString(priv)
		return s
	}
	superJWT := signTok(0)
	tenantAdminJWT := signTok(5)

	db, err := pform.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	_ = initOAuthDB(db)
	st = newStore(db)
	r := newRouter(db)

	// 1. Mock provider is gated behind OAUTH_DEV_MOCK
	wMockOff := httptest.NewRecorder()
	r.ServeHTTP(wMockOff, httptest.NewRequest(http.MethodGet, "/api/oauth/mock/authorize", nil))
	if wMockOff.Code != http.StatusNotFound {
		t.Fatalf("expected 404 when OAUTH_DEV_MOCK is unset, got %d", wMockOff.Code)
	}
	t.Setenv("OAUTH_DEV_MOCK", "true")
	wMockOn := httptest.NewRecorder()
	r.ServeHTTP(wMockOn, httptest.NewRequest(http.MethodGet, "/api/oauth/mock/authorize", nil))
	if wMockOn.Code != http.StatusFound {
		t.Fatalf("expected 302 when OAUTH_DEV_MOCK=true, got %d", wMockOn.Code)
	}

	// 2. Prefix isolation on /api/oauth/exchange blocks ext: and w3n: keys without burning them
	st.putCode("ext:tk123", map[string]any{"secret": "ticket"})
	exBody, _ := json.Marshal(map[string]string{"code": "ext:tk123"})
	wEx := httptest.NewRecorder()
	r.ServeHTTP(wEx, httptest.NewRequest(http.MethodPost, "/api/oauth/exchange", bytes.NewReader(exBody)))
	if wEx.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for colon-prefixed code on /exchange, got %d", wEx.Code)
	}
	if st.takeCode("ext:tk123") == nil {
		t.Fatalf("ext:tk123 should NOT have been consumed by rejected /exchange attempt")
	}

	// 3. Tenant admin (tenantId > 0) rejected on global OAuth admin routes
	wTA := httptest.NewRecorder()
	reqTA := httptest.NewRequest(http.MethodGet, "/api/oauth/admin/providers", nil)
	reqTA.Header.Set("Authorization", "Bearer "+tenantAdminJWT)
	r.ServeHTTP(wTA, reqTA)
	if wTA.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for non-superadmin tenant admin, got %d", wTA.Code)
	}

	// 4. SSRF blocked on custom OIDC/OAuth2 URLs when PFNET_ALLOW_LOCAL_TEST is unset
	t.Setenv("PFNET_ALLOW_LOCAL_TEST", "")
	badCfg, _ := json.Marshal(map[string]any{
		"driver": "oidc", "displayName": "Bad", "enabled": true,
		"clientId": "c", "clientSecret": "s",
		"issuerUrl": "http://169.254.169.254/latest/meta-data",
	})
	wSSRF := httptest.NewRecorder()
	reqSSRF := httptest.NewRequest(http.MethodPut, "/api/oauth/admin/providers/eviloidc", bytes.NewReader(badCfg))
	reqSSRF.Header.Set("Authorization", "Bearer "+superJWT)
	reqSSRF.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(wSSRF, reqSSRF)
	if wSSRF.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 on SSRF issuerUrl, got %d %s", wSSRF.Code, wSSRF.Body.String())
	}
}

func TestBatch1OAuthProtocolPrecisionEmailVerificationAndHardening(t *testing.T) {
	gin.SetMode(gin.TestMode)
	t.Setenv("PFNET_ALLOW_LOCAL_TEST", "1")
	t.Setenv("OAUTH_SECRET_KEY", "batch1-test-master-secret-key-32b")
	t.Setenv("SELF_URL", "https://sso.platfarm.test")
	t.Setenv("OAUTH_ALLOWED_RETURN_HOSTS", "*.platfarm.test,localhost:5173,*.dev.local:8443")
	adminJWT := setupTestAdminJWT(t)

	var (
		gotXChallenge string
		gotXVerifier  string
		gotXBasicUser string
		gotXBasicPass string
		gotIGCode     string
		discordVerif  any = false
		twitchVerif   any = false
	)

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/auth/service-token":
			_ = json.NewEncoder(w).Encode(map[string]any{"accessToken": "svc-tok-b1"})
		case "/internal/auth/external-login":
			var req map[string]string
			_ = json.NewDecoder(r.Body).Decode(&req)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"accessToken": "jwt-" + req["Provider"] + "-" + req["ExternalId"],
			})
		case "/x/token":
			_ = r.ParseForm()
			gotXVerifier = r.FormValue("code_verifier")
			u, p, ok := r.BasicAuth()
			if !ok || r.FormValue("client_secret") != "" {
				w.WriteHeader(http.StatusUnauthorized)
				_ = json.NewEncoder(w).Encode(map[string]any{"error": "invalid_client", "error_description": "expected HTTP Basic auth without form client_secret"})
				return
			}
			gotXBasicUser, gotXBasicPass = u, p
			_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "x-tok-1"})
		case "/x/me":
			// 19-digit Snowflake integer ID + confirmed_email
			_, _ = w.Write([]byte(`{"data":{"id":1892345678901234567,"name":"XBuilder","username":"xbuilder","confirmed_email":"x@verified.test"}}`))
		case "/ig/token":
			_ = r.ParseForm()
			gotIGCode = r.FormValue("code")
			if gotIGCode == "bad-meta-err" {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":{"message":"Invalid verification code format.","type":"OAuthException","code":100}}`))
				return
			}
			// Instagram Business Login array token response + 17-digit user_id (> 2^53)
			_, _ = w.Write([]byte(`{"data":[{"access_token":"ig-array-tok-99","user_id":17841400000000001,"permissions":"instagram_business_basic"}]}`))
		case "/ig/me":
			// 17-digit unquoted integer user_id (> 2^53, would round to 17841400000000000 in float64!)
			_, _ = w.Write([]byte(`{"user_id":17841400000000001,"username":"insta_creator","name":"Insta Creator"}`))
		case "/discord/token":
			_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "dc-tok-b1"})
		case "/discord/me":
			payload := map[string]any{
				"id":       "123456789012345678",
				"username": "dc_unverified",
				"email":    "spoofed@victim.com",
			}
			if discordVerif != nil {
				payload["verified"] = discordVerif
			}
			_ = json.NewEncoder(w).Encode(payload)
		case "/twitch/token":
			_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "tw-tok-b1"})
		case "/twitch/userinfo":
			payload := map[string]any{
				"sub":                "998877",
				"preferred_username": "twitch_streamer",
				"email":              "unverified@twitch.test",
			}
			if twitchVerif != nil {
				payload["email_verified"] = twitchVerif
			}
			_ = json.NewEncoder(w).Encode(payload)
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()

	t.Setenv("AUTH_URL", upstream.URL)
	t.Setenv("PF_CLIENT_ID", "svc-oauth")
	t.Setenv("PF_CLIENT_SECRET", "sec")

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

	// Verify seeded X preset defaults to auth_style = "basic"
	var seededX OAuthProviderRow
	if err := db.Where("id = ?", "x").First(&seededX).Error; err != nil {
		t.Fatalf("load seeded x: %v", err)
	}
	if seededX.AuthStyle != "basic" {
		t.Fatalf("expected seeded x auth_style='basic', got %q", seededX.AuthStyle)
	}

	st = newStore(db)
	r := newRouter(db)

	putProv := func(id string, cfg map[string]any) OAuthProviderRow {
		t.Helper()
		raw, _ := json.Marshal(cfg)
		req := httptest.NewRequest(http.MethodPut, "/api/oauth/admin/providers/"+id, bytes.NewReader(raw))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+adminJWT)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != 200 {
			t.Fatalf("PUT provider %s failed: %d %s", id, w.Code, w.Body.String())
		}
		var out struct {
			Provider OAuthProviderRow `json:"provider"`
		}
		_ = json.Unmarshal(w.Body.Bytes(), &out)
		return out.Provider
	}

	// ── 1. [C-03] & [M-02]: X OAuth 2.0 43-char PKCE verifier + Basic Auth default + data.confirmed_email + 19-digit Snowflake ID ──
	// Even if an old DB row had auth_style="post" and empty auth_url, PUT with empty authStyle heals it to "basic"
	_ = db.Model(&OAuthProviderRow{}).Where("id = ?", "x").Updates(map[string]any{"auth_style": "post", "auth_url": ""}).Error
	xRow := putProv("x", map[string]any{
		"driver": "x", "displayName": "X", "enabled": true,
		"clientId": "x-cid", "clientSecret": "x-csec",
		"authUrl": upstream.URL + "/x/authorize", "tokenUrl": upstream.URL + "/x/token", "userInfoUrl": upstream.URL + "/x/me",
	})
	if xRow.AuthStyle != "basic" {
		t.Fatalf("expected PUT /providers/x with empty authStyle to default to 'basic', got %q", xRow.AuthStyle)
	}

	wXAuth := httptest.NewRecorder()
	r.ServeHTTP(wXAuth, httptest.NewRequest(http.MethodGet, "/api/oauth/x/authorize", nil))
	if wXAuth.Code != http.StatusFound {
		t.Fatalf("x authorize got %d %s", wXAuth.Code, wXAuth.Body.String())
	}
	uXAuth, _ := url.Parse(wXAuth.Header().Get("Location"))
	gotXChallenge = uXAuth.Query().Get("code_challenge")
	if uXAuth.Query().Get("code_challenge_method") != "S256" || gotXChallenge == "" {
		t.Fatalf("missing PKCE S256 challenge on X authorize URL: %s", uXAuth)
	}

	wXCb := httptest.NewRecorder()
	r.ServeHTTP(wXCb, httptest.NewRequest(http.MethodGet, "/api/oauth/x/callback?code=xcode1&state="+url.QueryEscape(uXAuth.Query().Get("state")), nil))
	if wXCb.Code != 200 {
		t.Fatalf("x callback failed: %d %s", wXCb.Code, wXCb.Body.String())
	}
	if len(gotXVerifier) != 43 {
		t.Fatalf("expected RFC 7636 43-char PKCE code_verifier, got len=%d (%q)", len(gotXVerifier), gotXVerifier)
	}
	sum := sha256.Sum256([]byte(gotXVerifier))
	if base64.RawURLEncoding.EncodeToString(sum[:]) != gotXChallenge {
		t.Fatalf("PKCE S256 challenge mismatch for verifier %q", gotXVerifier)
	}
	if gotXBasicUser != "x-cid" || gotXBasicPass != "x-csec" {
		t.Fatalf("expected X Basic auth credentials, got %q / %q", gotXBasicUser, gotXBasicPass)
	}
	var xCb map[string]any
	_ = json.Unmarshal(wXCb.Body.Bytes(), &xCb)
	xExBody, _ := json.Marshal(map[string]any{"code": xCb["exchangeCode"]})
	wXEx := httptest.NewRecorder()
	r.ServeHTTP(wXEx, httptest.NewRequest(http.MethodPost, "/api/oauth/exchange", bytes.NewReader(xExBody)))
	if wXEx.Code != 200 || !strings.Contains(wXEx.Body.String(), `"1892345678901234567"`) || !strings.Contains(wXEx.Body.String(), `"x@verified.test"`) {
		t.Fatalf("expected exact 19-digit X ID and confirmed_email, got %d %s", wXEx.Code, wXEx.Body.String())
	}

	// ── 2. [C-02] & [H-02]: Instagram 17-digit integer user_id (17841400000000001), data[0].access_token, & #_ code strip ──
	putProv("instagram", map[string]any{
		"driver": "instagram", "displayName": "Instagram", "enabled": true,
		"clientId": "ig-cid", "clientSecret": "ig-sec",
		"authUrl": upstream.URL + "/ig/authorize", "tokenUrl": upstream.URL + "/ig/token", "userInfoUrl": upstream.URL + "/ig/me",
	})
	wIGAuth := httptest.NewRecorder()
	r.ServeHTTP(wIGAuth, httptest.NewRequest(http.MethodGet, "/api/oauth/instagram/authorize", nil))
	uIGAuth, _ := url.Parse(wIGAuth.Header().Get("Location"))
	wIGCb := httptest.NewRecorder()
	// Pass code with trailing #_ (URL-encoded %23_)
	r.ServeHTTP(wIGCb, httptest.NewRequest(http.MethodGet, "/api/oauth/instagram/callback?code=ig_raw_code%23_&state="+url.QueryEscape(uIGAuth.Query().Get("state")), nil))
	if wIGCb.Code != 200 {
		t.Fatalf("instagram callback failed: %d %s", wIGCb.Code, wIGCb.Body.String())
	}
	if gotIGCode != "ig_raw_code" {
		t.Fatalf("expected trailing #_ stripped from Instagram code, got %q", gotIGCode)
	}
	var igCb map[string]any
	_ = json.Unmarshal(wIGCb.Body.Bytes(), &igCb)
	igExBody, _ := json.Marshal(map[string]any{"code": igCb["exchangeCode"]})
	wIGEx := httptest.NewRecorder()
	r.ServeHTTP(wIGEx, httptest.NewRequest(http.MethodPost, "/api/oauth/exchange", bytes.NewReader(igExBody)))
	if wIGEx.Code != 200 || !strings.Contains(wIGEx.Body.String(), `"17841400000000001"`) {
		t.Fatalf("expected exact 17-digit Instagram user_id 17841400000000001 without float64 rounding, got %d %s", wIGEx.Code, wIGEx.Body.String())
	}

	// Verify Meta Graph object error format in parseOAuthTokenResponse
	igDrv, err := buildDriverFromRow(OAuthProviderRow{
		ID: "instagram", Driver: "instagram", ClientID: "ig-cid",
		AuthURL: upstream.URL + "/ig/authorize", TokenURL: upstream.URL + "/ig/token", UserInfoURL: upstream.URL + "/ig/me",
	}, "ig-sec")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := igDrv.Callback("bad-meta-err#_"); err == nil || !strings.Contains(err.Error(), "OAuthException: Invalid verification code format.") {
		t.Fatalf("expected formatted Meta Graph OAuthException error, got %v", err)
	}

	// ── 3. [H-10] & [M-02]: Discord & Twitch unverified email scrubbing + Twitch OIDC claims param ──
	putProv("discord", map[string]any{
		"driver": "discord", "displayName": "Discord", "enabled": true,
		"clientId": "dc-cid", "clientSecret": "dc-sec",
		"authUrl": upstream.URL + "/discord/authorize", "tokenUrl": upstream.URL + "/discord/token", "userInfoUrl": upstream.URL + "/discord/me",
	})
	putProv("twitch", map[string]any{
		"driver": "twitch", "displayName": "Twitch", "enabled": true,
		"clientId": "tw-cid", "clientSecret": "tw-sec",
		"authUrl": upstream.URL + "/twitch/authorize", "tokenUrl": upstream.URL + "/twitch/token", "userInfoUrl": upstream.URL + "/twitch/userinfo",
	})

	runProfileExchange := func(prov string) map[string]any {
		t.Helper()
		wA := httptest.NewRecorder()
		r.ServeHTTP(wA, httptest.NewRequest(http.MethodGet, "/api/oauth/"+prov+"/authorize", nil))
		if wA.Code != http.StatusFound {
			t.Fatalf("%s authorize failed: %d", prov, wA.Code)
		}
		uA, _ := url.Parse(wA.Header().Get("Location"))
		if prov == "twitch" && !strings.Contains(uA.Query().Get("claims"), `"email_verified":null`) {
			t.Fatalf("expected Twitch OIDC claims parameter in authorize URL, got %q", uA.String())
		}
		wC := httptest.NewRecorder()
		r.ServeHTTP(wC, httptest.NewRequest(http.MethodGet, "/api/oauth/"+prov+"/callback?code=c&state="+url.QueryEscape(uA.Query().Get("state")), nil))
		if wC.Code != 200 {
			t.Fatalf("%s callback failed: %d %s", prov, wC.Code, wC.Body.String())
		}
		var cb map[string]any
		_ = json.Unmarshal(wC.Body.Bytes(), &cb)
		exB, _ := json.Marshal(map[string]any{"code": cb["exchangeCode"]})
		wE := httptest.NewRecorder()
		r.ServeHTTP(wE, httptest.NewRequest(http.MethodPost, "/api/oauth/exchange", bytes.NewReader(exB)))
		var tokOut map[string]any
		_ = json.Unmarshal(wE.Body.Bytes(), &tokOut)
		prof, _ := tokOut["profile"].(map[string]any)
		return prof
	}

	discordVerif = false
	if prof := runProfileExchange("discord"); prof["email"] != "" {
		t.Fatalf("expected unverified Discord email to be scrubbed, got %v", prof["email"])
	}
	discordVerif = nil // missing verified field
	if prof := runProfileExchange("discord"); prof["email"] != "" {
		t.Fatalf("expected Discord email without verified=true to be scrubbed, got %v", prof["email"])
	}
	twitchVerif = false
	if prof := runProfileExchange("twitch"); prof["email"] != "" {
		t.Fatalf("expected unverified Twitch email to be scrubbed, got %v", prof["email"])
	}
	twitchVerif = "true"
	if prof := runProfileExchange("twitch"); prof["email"] != "unverified@twitch.test" {
		t.Fatalf("expected verified Twitch email to be retained, got %v", prof["email"])
	}

	// ── 4. [H-03]: sanitizeReturnOrigin downgrade/port-injection hardening + upstreamErr preserving ReturnOrigin ──
	if got := sanitizeReturnOrigin("http://shop.platfarm.test"); got != "" {
		t.Fatalf("expected http:// downgrade to be blocked when SELF_URL is https://, got %q", got)
	}
	if got := sanitizeReturnOrigin("https://shop.platfarm.test:9999"); got != "" {
		t.Fatalf("expected :9999 port injection on *.platfarm.test to be blocked, got %q", got)
	}
	if got := sanitizeReturnOrigin("https://user:pass@shop.platfarm.test"); got != "" {
		t.Fatalf("expected userinfo origin to be rejected, got %q", got)
	}
	if got := sanitizeReturnOrigin("https://shop.platfarm.test/evil"); got != "" {
		t.Fatalf("expected non-root path in origin to be rejected, got %q", got)
	}
	if got := sanitizeReturnOrigin("https://Shop.Platfarm.Test."); got != "https://shop.platfarm.test" {
		t.Fatalf("expected normalized origin without trailing dot, got %q", got)
	}
	if got := sanitizeReturnOrigin("http://localhost:5173"); got != "http://localhost:5173" {
		t.Fatalf("expected explicit localhost:5173 dev origin to be allowed, got %q", got)
	}
	if got := sanitizeReturnOrigin("http://localhost:9999"); got != "" {
		t.Fatalf("expected unlisted localhost:9999 port to be rejected, got %q", got)
	}
	if got := sanitizeReturnOrigin("https://app.dev.local:8443"); got != "https://app.dev.local:8443" {
		t.Fatalf("expected wildcard host:port *.dev.local:8443 to match, got %q", got)
	}

	// Verify upstreamErr (?error=access_denied) preserves ReturnOrigin + ReturnTo
	wErrAuth := httptest.NewRecorder()
	r.ServeHTTP(wErrAuth, httptest.NewRequest(http.MethodGet,
		"/api/oauth/discord/authorize?return_origin="+url.QueryEscape("https://portal.platfarm.test.")+"&return_to="+url.QueryEscape("/login"), nil))
	uErrAuth, _ := url.Parse(wErrAuth.Header().Get("Location"))
	wErrCb := httptest.NewRecorder()
	r.ServeHTTP(wErrCb, httptest.NewRequest(http.MethodGet,
		"/api/oauth/discord/callback?error=access_denied&error_description=cancelled&state="+url.QueryEscape(uErrAuth.Query().Get("state")), nil))
	if wErrCb.Code != http.StatusFound {
		t.Fatalf("expected 302 on upstream error with return_to, got %d", wErrCb.Code)
	}
	errRedir := wErrCb.Header().Get("Location")
	if !strings.HasPrefix(errRedir, "https://portal.platfarm.test/login?") || !strings.Contains(errRedir, "oauth_error=access_denied") {
		t.Fatalf("expected upstream error redirect to preserve ReturnOrigin, got %q", errRedir)
	}

	// ── 5. [H-01]: WeChat transport error & callback response never leak secret or raw internal URLs ──
	t.Setenv("WECHAT_APPID", "wx-app-123")
	t.Setenv("WECHAT_SECRET", "SUPER_SECRET_WECHAT_KEY_999")
	wxP := newWeChatProvider()
	origWXGet := wechatGet
	wechatGet = func(rawURL string) (*http.Response, error) {
		return nil, &url.Error{
			Op:  "Get",
			URL: rawURL,
			Err: errors.New("dial tcp 198.51.100.9:443: i/o timeout"),
		}
	}
	defer func() { wechatGet = origWXGet }()

	_, wxErr := wxP.Callback("wx-code")
	if wxErr == nil {
		t.Fatal("expected WeChat transport error")
	}
	if strings.Contains(wxErr.Error(), "SUPER_SECRET_WECHAT_KEY_999") || strings.Contains(wxErr.Error(), "secret=") || strings.Contains(wxErr.Error(), "api.weixin.qq.com") {
		t.Fatalf("WeChat transport error leaked secret or URL: %v", wxErr)
	}

	// Also verify HTTP /callback returns sanitized error body without internal URLs
	putProv("wechat", map[string]any{
		"driver": "wechat", "displayName": "WeChat", "enabled": true,
		"clientId": "wx-app-123", "clientSecret": "SUPER_SECRET_WECHAT_KEY_999",
	})
	wWXAuth := httptest.NewRecorder()
	r.ServeHTTP(wWXAuth, httptest.NewRequest(http.MethodGet, "/api/oauth/wechat/authorize", nil))
	uWXAuth, _ := url.Parse(wWXAuth.Header().Get("Location"))
	uWXClean, _ := url.Parse(strings.TrimSuffix(uWXAuth.String(), "#wechat_redirect"))
	wWXCb := httptest.NewRecorder()
	r.ServeHTTP(wWXCb, httptest.NewRequest(http.MethodGet, "/api/oauth/wechat/callback?code=wx-c&state="+url.QueryEscape(uWXClean.Query().Get("state")), nil))
	if wWXCb.Code != 500 || strings.Contains(wWXCb.Body.String(), "SUPER_SECRET_WECHAT_KEY_999") || strings.Contains(wWXCb.Body.String(), "weixin.qq.com") {
		t.Fatalf("unexpected callback error body: %d %s", wWXCb.Code, wWXCb.Body.String())
	}

	// ── 6. [M-04]: Store keeps s.rdb when startup Ping fails and falls back to DB on Redis transport errors ──
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	closedAddr := ln.Addr().String()
	_ = ln.Close()

	t.Setenv("PF_REDIS_URL", "redis://"+closedAddr+"/0?dial_timeout=30ms&read_timeout=30ms&write_timeout=30ms&max_retries=0")
	fallbackStore := newStore(db)
	if fallbackStore.rdb == nil {
		t.Fatal("expected s.rdb to remain initialized when redis.ParseURL succeeds despite startup Ping failure")
	}
	fallbackStore.putStateMeta("st-fallback-1", stateMeta{Provider: "discord", ReturnTo: "/dashboard"})
	gotMeta, ok := fallbackStore.takeStateMeta("st-fallback-1")
	if !ok || gotMeta.Provider != "discord" || gotMeta.ReturnTo != "/dashboard" {
		t.Fatalf("expected DB fallback to preserve stateMeta when Redis is unreachable, got ok=%v meta=%+v", ok, gotMeta)
	}
	fallbackStore.putCode("code-fallback-1", map[string]any{"accessToken": "tok-db-fallback"})
	gotTok := fallbackStore.takeCode("code-fallback-1")
	if gotTok == nil || gotTok["accessToken"] != "tok-db-fallback" {
		t.Fatalf("expected DB fallback to preserve exchange code when Redis is unreachable, got %v", gotTok)
	}
}

func TestMigration003HealsExistingBuiltinXAuthStyle(t *testing.T) {
	db, err := pform.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	// Simulate an existing v1/v2 database prior to 003_x_auth_style.sql where builtin X was seeded as 'post'
	for _, stmt := range []string{
		`CREATE TABLE schema_migrations (version INTEGER PRIMARY KEY, name TEXT NOT NULL, applied_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP)`,
		`INSERT INTO schema_migrations (version, name) VALUES (1, '001_oauth.sql'), (2, '002_redirect_clients.sql')`,
	} {
		if err := db.Exec(stmt).Error; err != nil {
			t.Fatal(err)
		}
	}
	raw001, _ := migrationsFS.ReadFile("migrations/001_oauth.sql")
	raw002, _ := migrationsFS.ReadFile("migrations/002_redirect_clients.sql")
	adapt := func(b []byte) string {
		s := strings.ReplaceAll(string(b), "TIMESTAMPTZ", "TIMESTAMP")
		return strings.ReplaceAll(s, "NOW()", "CURRENT_TIMESTAMP")
	}
	if err := db.Exec(adapt(raw001)).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Exec(adapt(raw002)).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&OAuthProviderRow{ID: "x", Driver: "x", DisplayName: "X (Twitter)", AuthStyle: "post"}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&OAuthProviderRow{ID: "x-custom", Driver: "x", DisplayName: "Custom X", AuthURL: "https://custom.x.test/auth", AuthStyle: "post"}).Error; err != nil {
		t.Fatal(err)
	}

	if err := initOAuthDB(db); err != nil {
		t.Fatalf("initOAuthDB upgrade failed: %v", err)
	}
	var healed, custom OAuthProviderRow
	_ = db.Where("id = ?", "x").First(&healed).Error
	_ = db.Where("id = ?", "x-custom").First(&custom).Error
	if healed.AuthStyle != "basic" {
		t.Fatalf("expected 003_x_auth_style.sql to heal builtin x to 'basic', got %q", healed.AuthStyle)
	}
	if custom.AuthStyle != "post" {
		t.Fatalf("expected custom x provider with explicit auth_url to keep 'post', got %q", custom.AuthStyle)
	}
}

func TestExternalAssertionEmailVerifiedPreserved(t *testing.T) {
	secret := "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	cl := OAuthClientRow{
		ClientID:       "clearfell",
		EncryptPayload: true,
	}
	now := time.Now().Unix()
	want := ExternalAssertion{
		ClientID:      "clearfell",
		Provider:      "google",
		Subject:       "sub-email-verified",
		DisplayName:   "Exile",
		Email:         "exile@clearfell.gg",
		EmailVerified: true,
		State:         "st-123",
		IssuedAt:      now,
		ExpiresAt:     now + 300,
	}
	rawURL, err := buildSignedPayloadRedirectURL("https://www.clearfell.gg/api/auth/platfarm/callback", cl, secret, want)
	if err != nil {
		t.Fatalf("buildSignedPayloadRedirectURL failed: %v", err)
	}
	u, _ := url.Parse(rawURL)
	q := u.Query()
	got, err := verifyAndDecodeAssertion(secret, q.Get("pf_client"), q.Get("pf_ts"), q.Get("pf_nonce"), q.Get("pf_enc"), q.Get("pf_payload"), q.Get("pf_sig"), 300)
	if err != nil {
		t.Fatalf("verifyAndDecodeAssertion failed: %v", err)
	}
	if !got.EmailVerified || got.Email != want.Email || got.State != want.State {
		t.Fatalf("unexpected decoded assertion: %+v", got)
	}
}
