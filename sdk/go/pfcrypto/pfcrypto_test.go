package pfcrypto

import (
	"bytes"
	"crypto"
	"crypto/ecdh"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
)

func marshalPKIX(priv *rsa.PrivateKey) ([]byte, error) {
	der, err := x509.MarshalPKIXPublicKey(&priv.PublicKey)
	if err != nil {
		return nil, err
	}
	return pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}), nil
}

func writeFileOrFatal(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestECDHDeriveAndMiddlewareRoundTripWithReplayGuard(t *testing.T) {
	gin.SetMode(gin.TestMode)

	// 1. Verify P-256 ECDH + HKDF symmetry
	srvPriv, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	cliPriv, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	salt := []byte("0123456789ab")
	cReq, cRes, err := DeriveECDHKeys(cliPriv, srvPriv.PublicKey().Bytes(), salt, "k1")
	if err != nil {
		t.Fatal(err)
	}
	sReq, sRes, err := DeriveECDHKeys(srvPriv, cliPriv.PublicKey().Bytes(), salt, "k1")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(cReq, sReq) || !bytes.Equal(cRes, sRes) || bytes.Equal(cReq, cRes) {
		t.Fatalf("ECDH HKDF key mismatch")
	}

	// 2. Verify Gin Middleware bi-directional encryption + anti-replay
	secret := "my-channel-secret"
	keyHash := sha256.Sum256([]byte(secret))
	r := gin.New()
	r.Use(Middleware(Config{Secret: secret, KID: "ch-1"}))
	r.POST("/api/demo/echo", func(c *gin.Context) {
		var in map[string]any
		if bErr := c.ShouldBindJSON(&in); bErr != nil {
			c.JSON(400, gin.H{"error": bErr.Error()})
			return
		}
		c.JSON(200, gin.H{"received": in["msg"], "secret": "ok"})
	})

	env, err := EncryptAESGCM(keyHash[:], "ch-1", []byte(`{"msg":"hello encrypted world"}`))
	if err != nil {
		t.Fatal(err)
	}
	env.TS = time.Now().Unix()
	env.Nonce = "nonce-unique-1"
	wireReq, _ := json.Marshal(env)

	req := httptest.NewRequest(http.MethodPost, "/api/demo/echo", bytes.NewReader(wireReq))
	req.Header.Set(HeaderEncrypted, "1")
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != 200 || w.Header().Get(HeaderEncrypted) != "1" {
		t.Fatalf("expected 200 encrypted response, got %d hdr=%q body=%s", w.Code, w.Header().Get(HeaderEncrypted), w.Body.String())
	}

	var respEnv Envelope
	if err := json.Unmarshal(w.Body.Bytes(), &respEnv); err != nil {
		t.Fatal(err)
	}
	plainResp, err := DecryptAESGCM(keyHash[:], respEnv)
	if err != nil {
		t.Fatalf("decrypt response failed: %v", err)
	}
	if !bytes.Contains(plainResp, []byte("hello encrypted world")) {
		t.Fatalf("unexpected decrypted response: %s", string(plainResp))
	}

	// Replay same envelope MUST be rejected with 409 Conflict
	wReplay := httptest.NewRecorder()
	reqReplay := httptest.NewRequest(http.MethodPost, "/api/demo/echo", bytes.NewReader(wireReq))
	reqReplay.Header.Set(HeaderEncrypted, "1")
	r.ServeHTTP(wReplay, reqReplay)
	if wReplay.Code != http.StatusConflict {
		t.Fatalf("expected 409 Conflict on replay, got %d", wReplay.Code)
	}

	// Forged/unauthenticated envelope MUST fail with 401 BEFORE poisoning the nonce table!
	freshNonce := "nonce-never-poisoned"
	forgedEnv := *env
	forgedEnv.Nonce = freshNonce
	forgedEnv.CT = base64.StdEncoding.EncodeToString([]byte("0123456789abcdef0123456789abcdef"))
	forgedWire, _ := json.Marshal(forgedEnv)
	wBad := httptest.NewRecorder()
	reqBad := httptest.NewRequest(http.MethodPost, "/api/demo/echo", bytes.NewReader(forgedWire))
	reqBad.Header.Set(HeaderEncrypted, "1")
	r.ServeHTTP(wBad, reqBad)
	if wBad.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 on forged ciphertext, got %d", wBad.Code)
	}

	// Now a valid envelope using that exact freshNonce MUST still succeed (was NOT recorded by the forged attempt)
	validAfterForge, _ := EncryptAESGCM(keyHash[:], "ch-1", []byte(`{"msg":"authentic"}`))
	validAfterForge.TS = time.Now().Unix()
	validAfterForge.Nonce = freshNonce
	validWire, _ := json.Marshal(validAfterForge)
	wGood := httptest.NewRecorder()
	reqGood := httptest.NewRequest(http.MethodPost, "/api/demo/echo", bytes.NewReader(validWire))
	reqGood.Header.Set(HeaderEncrypted, "1")
	r.ServeHTTP(wGood, reqGood)
	if wGood.Code != http.StatusOK {
		t.Fatalf("forged envelope poisoned nonce! expected 200 for authentic envelope, got %d body=%s", wGood.Code, wGood.Body.String())
	}

	// Oversized nonce (> 128 bytes) MUST be rejected with 400
	hugeNonceEnv, _ := EncryptAESGCM(keyHash[:], "ch-1", []byte(`{"msg":"huge"}`))
	hugeNonceEnv.TS = time.Now().Unix()
	hugeNonceEnv.Nonce = string(bytes.Repeat([]byte("n"), 129))
	hugeWire, _ := json.Marshal(hugeNonceEnv)
	wHuge := httptest.NewRecorder()
	reqHuge := httptest.NewRequest(http.MethodPost, "/api/demo/echo", bytes.NewReader(hugeWire))
	reqHuge.Header.Set(HeaderEncrypted, "1")
	r.ServeHTTP(wHuge, reqHuge)
	if wHuge.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 on >128B nonce, got %d", wHuge.Code)
	}
}

func mintTestRS256JWT(t *testing.T, priv *rsa.PrivateKey, claims map[string]any) string {
	t.Helper()
	hdrB, _ := json.Marshal(map[string]string{"alg": "RS256", "typ": "JWT"})
	payB, _ := json.Marshal(claims)
	signingInput := base64.RawURLEncoding.EncodeToString(hdrB) + "." + base64.RawURLEncoding.EncodeToString(payB)
	sum := sha256.Sum256([]byte(signingInput))
	sig, err := rsa.SignPKCS1v15(rand.Reader, priv, crypto.SHA256, sum[:])
	if err != nil {
		t.Fatal(err)
	}
	return signingInput + "." + base64.RawURLEncoding.EncodeToString(sig)
}

func TestInternalEastWestTrafficBypassesForcedEncryption(t *testing.T) {
	gin.SetMode(gin.TestMode)

	authRSA, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	attackerRSA, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}

	secret := "north-south-channel-secret"
	keyHash := sha256.Sum256([]byte(secret))

	r := gin.New()
	r.Use(Middleware(Config{
		Secret:                    secret,
		KID:                       "ns-v1",
		RequireExternalEncryption: true,
		AlwaysEncryptResponse:     true,
		ServiceTokenPublicKey:     &authRSA.PublicKey,
	}))
	r.POST("/api/orders/quote", func(c *gin.Context) {
		var in map[string]any
		if bErr := c.ShouldBindJSON(&in); bErr != nil {
			c.JSON(400, gin.H{"error": bErr.Error()})
			return
		}
		_, bypassed := c.Get("pf_crypto_internal_bypass")
		c.JSON(200, gin.H{"sku": in["sku"], "internalFastPath": bypassed})
	})

	// 1. External North-South call (via Kong X-Forwarded-For) in plaintext MUST be rejected (400).
	extPlain := httptest.NewRequest(http.MethodPost, "/api/orders/quote", bytes.NewReader([]byte(`{"sku":"PRO-1"}`)))
	extPlain.RemoteAddr = "172.18.0.2:50000"
	extPlain.Header.Set("X-Forwarded-For", "203.0.113.42")
	extPlain.Header.Set("Content-Type", "application/json")
	wExtPlain := httptest.NewRecorder()
	r.ServeHTTP(wExtPlain, extPlain)
	if wExtPlain.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for external plaintext request, got %d body=%s", wExtPlain.Code, wExtPlain.Body.String())
	}

	// 2. External attacker forging an untrusted RS256 service token MUST still be rejected (400).
	forgedSvcTok := mintTestRS256JWT(t, attackerRSA, map[string]any{
		"iss": "pf-auth", "tokenType": "service", "svc": "svc-billing", "exp": time.Now().Add(time.Hour).Unix(),
	})
	extForged := httptest.NewRequest(http.MethodPost, "/api/orders/quote", bytes.NewReader([]byte(`{"sku":"PRO-1"}`)))
	extForged.RemoteAddr = "172.18.0.2:50001"
	extForged.Header.Set("X-Forwarded-For", "203.0.113.42")
	extForged.Header.Set("Authorization", "Bearer "+forgedSvcTok)
	extForged.Header.Set("Content-Type", "application/json")
	wForged := httptest.NewRecorder()
	r.ServeHTTP(wForged, extForged)
	if wForged.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for forged service token, got %d", wForged.Code)
	}

	// 3. External client sending valid encrypted envelope succeeds and gets encrypted response.
	env, _ := EncryptAESGCM(keyHash[:], "ns-v1", []byte(`{"sku":"PRO-ENC"}`))
	env.TS = time.Now().Unix()
	env.Nonce = "ext-nonce-1001"
	wireBytes, _ := json.Marshal(env)
	extEnc := httptest.NewRequest(http.MethodPost, "/api/orders/quote", bytes.NewReader(wireBytes))
	extEnc.RemoteAddr = "172.18.0.2:50002"
	extEnc.Header.Set("X-Forwarded-For", "203.0.113.42")
	extEnc.Header.Set(HeaderEncrypted, "1")
	wExtEnc := httptest.NewRecorder()
	r.ServeHTTP(wExtEnc, extEnc)
	if wExtEnc.Code != 200 || wExtEnc.Header().Get(HeaderEncrypted) != "1" {
		t.Fatalf("expected 200 encrypted response for external encrypted call, got %d", wExtEnc.Code)
	}

	// 4. Internal East-West direct container call (core-net private peer, no X-Forwarded-*) bypasses crypto!
	intDirect := httptest.NewRequest(http.MethodPost, "/api/orders/quote", bytes.NewReader([]byte(`{"sku":"INTERNAL-DIRECT"}`)))
	intDirect.RemoteAddr = "172.18.0.9:39120"
	intDirect.Header.Set("Content-Type", "application/json")
	wIntDirect := httptest.NewRecorder()
	r.ServeHTTP(wIntDirect, intDirect)
	if wIntDirect.Code != 200 || wIntDirect.Header().Get(HeaderEncrypted) != "" {
		t.Fatalf("expected 200 plaintext response for internal core-net call, got %d enc=%q body=%s",
			wIntDirect.Code, wIntDirect.Header().Get(HeaderEncrypted), wIntDirect.Body.String())
	}
	if !bytes.Contains(wIntDirect.Body.Bytes(), []byte(`"internalFastPath":true`)) {
		t.Fatalf("expected internalFastPath=true, got %s", wIntDirect.Body.String())
	}

	// 5. Internal East-West call routed through gateway (has X-Forwarded-For) with verified RS256 service token bypasses crypto!
	validSvcTok := mintTestRS256JWT(t, authRSA, map[string]any{
		"iss": "pf-auth", "tokenType": "service", "svc": "svc-jobs", "exp": time.Now().Add(time.Hour).Unix(),
	})
	intSvcTok := httptest.NewRequest(http.MethodPost, "/api/orders/quote", bytes.NewReader([]byte(`{"sku":"INTERNAL-SVC-JWT"}`)))
	intSvcTok.RemoteAddr = "172.18.0.2:50003"
	intSvcTok.Header.Set("X-Forwarded-For", "172.18.0.15")
	intSvcTok.Header.Set("Authorization", "Bearer "+validSvcTok)
	intSvcTok.Header.Set("Content-Type", "application/json")
	wIntSvc := httptest.NewRecorder()
	r.ServeHTTP(wIntSvc, intSvcTok)
	if wIntSvc.Code != 200 || wIntSvc.Header().Get(HeaderEncrypted) != "" {
		t.Fatalf("expected 200 plaintext response for verified service token, got %d enc=%q",
			wIntSvc.Code, wIntSvc.Header().Get(HeaderEncrypted))
	}
}

func TestExtraPubDirRotationAndStreamingBypass(t *testing.T) {
	gin.SetMode(gin.TestMode)

	curRSA, _ := rsa.GenerateKey(rand.Reader, 2048)
	oldRSA, _ := rsa.GenerateKey(rand.Reader, 2048)

	extraDir := t.TempDir()
	oldDER, err := marshalPKIX(oldRSA)
	if err != nil {
		t.Fatal(err)
	}
	writeFileOrFatal(t, extraDir+"/old-kid-1.pub", oldDER)
	t.Setenv("JWT_EXTRA_PUB_DIR", extraDir)

	r := gin.New()
	r.Use(Middleware(Config{
		Secret:                    "stream-secret",
		AlwaysEncryptResponse:     true,
		RequireExternalEncryption: true,
		ServiceTokenPublicKey:     &curRSA.PublicKey,
	}))
	r.GET("/api/events", func(c *gin.Context) {
		if u, ok := c.Writer.(interface{ Unwrap() http.ResponseWriter }); ok && u.Unwrap() == nil {
			t.Errorf("Unwrap returned nil")
		}
		c.Header("Content-Type", "text/event-stream")
		c.Status(http.StatusOK)
		_, _ = c.Writer.WriteString("data: hello\n\n")
		c.Writer.Flush()
	})
	r.POST("/api/internal-check", func(c *gin.Context) {
		c.JSON(http.StatusOK, gin.H{"ok": true})
	})

	// 1. SSE response Content-Type: text/event-stream MUST stay plaintext & unbuffered
	reqSSE := httptest.NewRequest(http.MethodGet, "/api/events", nil)
	reqSSE.Header.Set("X-Forwarded-For", "198.51.100.20")
	wSSE := httptest.NewRecorder()
	r.ServeHTTP(wSSE, reqSSE)
	if wSSE.Code != http.StatusOK || wSSE.Header().Get(HeaderEncrypted) != "" || wSSE.Body.String() != "data: hello\n\n" {
		t.Fatalf("expected unencrypted SSE stream, got code=%d enc=%q body=%q", wSSE.Code, wSSE.Header().Get(HeaderEncrypted), wSSE.Body.String())
	}

	// 2. Service token signed with rotated key in JWT_EXTRA_PUB_DIR (kid=old-kid-1) bypasses forced external encryption
	hdrB, _ := json.Marshal(map[string]string{"alg": "RS256", "typ": "JWT", "kid": "old-kid-1"})
	payB, _ := json.Marshal(map[string]any{
		"iss": "pf-auth", "tokenType": "service", "svc": "svc-jobs", "exp": time.Now().Add(time.Hour).Unix(),
	})
	sigIn := base64.RawURLEncoding.EncodeToString(hdrB) + "." + base64.RawURLEncoding.EncodeToString(payB)
	sum := sha256.Sum256([]byte(sigIn))
	sig, _ := rsa.SignPKCS1v15(rand.Reader, oldRSA, crypto.SHA256, sum[:])
	rotatedTok := sigIn + "." + base64.RawURLEncoding.EncodeToString(sig)

	reqRot := httptest.NewRequest(http.MethodPost, "/api/internal-check", bytes.NewReader([]byte(`{}`)))
	reqRot.Header.Set("X-Forwarded-For", "172.18.0.5")
	reqRot.Header.Set("Authorization", "Bearer "+rotatedTok)
	wRot := httptest.NewRecorder()
	r.ServeHTTP(wRot, reqRot)
	if wRot.Code != http.StatusOK || wRot.Header().Get(HeaderEncrypted) != "" {
		t.Fatalf("expected rotated kid service token to verify as internal, got code=%d body=%s", wRot.Code, wRot.Body.String())
	}
}
