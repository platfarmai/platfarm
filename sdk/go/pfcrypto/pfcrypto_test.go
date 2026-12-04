package pfcrypto

import (
	"bytes"
	"crypto/ecdh"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
)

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
}
