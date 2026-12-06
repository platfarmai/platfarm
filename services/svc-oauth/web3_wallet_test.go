package main

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/platfarmai/sdk/go/pform"
)

// signEVMPersonalForTest generates a genuine recoverable 65-byte secp256k1 EIP-191 personal_sign signature.
func signEVMPersonalForTest(t *testing.T, privKey *big.Int, message []byte) (addrChecksum string, sigHex string) {
	t.Helper()
	pub := secpScalarMult(secpPoint{x: secpGx, y: secpGy}, privKey)
	if pub.x == nil {
		t.Fatal("invalid secp256k1 test private key")
	}
	pub64 := make([]byte, 64)
	px, py := pub.x.Bytes(), pub.y.Bytes()
	copy(pub64[32-len(px):32], px)
	copy(pub64[64-len(py):64], py)
	rawAddr := "0x" + hex.EncodeToString(keccak256(pub64)[12:])
	csAddr, err := eip55Checksum(rawAddr)
	if err != nil {
		t.Fatal(err)
	}

	e := new(big.Int).SetBytes(eip191PersonalHash(message))
	e.Mod(e, secpN)

	for {
		kBytes := make([]byte, 32)
		_, _ = rand.Read(kBytes)
		k := new(big.Int).SetBytes(kBytes)
		k.Mod(k, secpN)
		if k.Sign() <= 0 {
			continue
		}
		R := secpScalarMult(secpPoint{x: secpGx, y: secpGy}, k)
		if R.x == nil {
			continue
		}
		r := new(big.Int).Mod(R.x, secpN)
		if r.Sign() == 0 {
			continue
		}
		recID := int(R.y.Bit(0))
		if R.x.Cmp(secpN) >= 0 {
			recID |= 2
		}
		kInv := new(big.Int).ModInverse(k, secpN)
		if kInv == nil {
			continue
		}
		// s = k^-1 * (e + r * privKey) mod N
		s := new(big.Int).Mul(r, privKey)
		s.Add(s, e)
		s.Mul(s, kInv)
		s.Mod(s, secpN)
		if s.Sign() == 0 {
			continue
		}
		// Enforce EIP-2 low-s canonical signature
		if s.Cmp(secpHalfN) > 0 {
			s.Sub(secpN, s)
			recID ^= 1
		}

		sig := make([]byte, 65)
		rb, sb := r.Bytes(), s.Bytes()
		copy(sig[32-len(rb):32], rb)
		copy(sig[64-len(sb):64], sb)
		sig[64] = byte(recID + 27)
		return csAddr, "0x" + hex.EncodeToString(sig)
	}
}

func TestWeb3WalletEVMSIWEAndSolanaSIWSAndExternalBroker(t *testing.T) {
	gin.SetMode(gin.TestMode)

	// Mock internal auth service (/auth/service-token, /internal/auth/external-login, /internal/auth/bind-external)
	var lastProvider, lastExtID string
	authSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/auth/service-token":
			_ = json.NewEncoder(w).Encode(map[string]any{"accessToken": "svc-tok-oauth"})
		case "/internal/auth/external-login":
			var in map[string]string
			_ = json.NewDecoder(r.Body).Decode(&in)
			lastProvider = in["Provider"]
			lastExtID = in["ExternalId"]
			_ = json.NewEncoder(w).Encode(map[string]any{
				"accessToken":  "jwt-for-" + lastProvider,
				"refreshToken": "ref-for-" + lastProvider,
			})
		case "/internal/auth/bind-external":
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
		default:
			w.WriteHeader(404)
		}
	}))
	defer authSrv.Close()

	t.Setenv("AUTH_URL", authSrv.URL)
	t.Setenv("PF_CLIENT_ID", "svc-oauth")
	t.Setenv("PF_CLIENT_SECRET", "test-secret")
	t.Setenv("OAUTH_SECRET_KEY", "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef")

	db, err := pform.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	if err := initOAuthDB(db); err != nil {
		t.Fatal(err)
	}
	st = newStore(db)
	r := newRouter(db)

	// ── 1. EVM EIP-4361 SIWE Wallet Login + Replay Protection ──
	privHex, _ := new(big.Int).SetString("4c0883a69102937d6231471b5dbb6204fe5129617082792ae468d01a3f362318", 16)
	dummyAddr, _ := signEVMPersonalForTest(t, privHex, []byte("probe"))

	chBody, _ := json.Marshal(map[string]any{
		"chainType": "evm",
		"address":   dummyAddr,
		"chainId":   1,
	})
	wCh := httptest.NewRecorder()
	r.ServeHTTP(wCh, httptest.NewRequest(http.MethodPost, "/api/oauth/web3/challenge", bytes.NewReader(chBody)))
	if wCh.Code != 200 {
		t.Fatalf("expected 200 on EVM challenge, got %d: %s", wCh.Code, wCh.Body.String())
	}
	var chOut struct {
		Nonce   string `json:"nonce"`
		Address string `json:"address"`
		Message string `json:"message"`
	}
	_ = json.Unmarshal(wCh.Body.Bytes(), &chOut)

	_, evmSig := signEVMPersonalForTest(t, privHex, []byte(chOut.Message))
	verBody, _ := json.Marshal(map[string]string{
		"nonce":     chOut.Nonce,
		"message":   chOut.Message,
		"signature": evmSig,
	})
	wVer := httptest.NewRecorder()
	r.ServeHTTP(wVer, httptest.NewRequest(http.MethodPost, "/api/oauth/web3/verify", bytes.NewReader(verBody)))
	if wVer.Code != 200 {
		t.Fatalf("expected 200 on EVM verify, got %d: %s", wVer.Code, wVer.Body.String())
	}
	if lastProvider != "evm" || lastExtID == "" {
		t.Fatalf("expected external-login provider=evm, got provider=%q id=%q", lastProvider, lastExtID)
	}

	// Replaying the same challenge nonce MUST fail with 401
	wReplay := httptest.NewRecorder()
	r.ServeHTTP(wReplay, httptest.NewRequest(http.MethodPost, "/api/oauth/web3/verify", bytes.NewReader(verBody)))
	if wReplay.Code != 401 {
		t.Fatalf("expected 401 on replayed SIWE nonce, got %d", wReplay.Code)
	}

	// ── 2. Solana Ed25519 SIWS Wallet Login ──
	solPub, solPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	solAddr := encodeBase58(solPub)

	solChBody, _ := json.Marshal(map[string]any{
		"chainType": "solana",
		"address":   solAddr,
	})
	wSolCh := httptest.NewRecorder()
	r.ServeHTTP(wSolCh, httptest.NewRequest(http.MethodPost, "/api/oauth/web3/challenge", bytes.NewReader(solChBody)))
	if wSolCh.Code != 200 {
		t.Fatalf("expected 200 on Solana challenge, got %d: %s", wSolCh.Code, wSolCh.Body.String())
	}
	var solCh struct {
		Nonce   string `json:"nonce"`
		Message string `json:"message"`
	}
	_ = json.Unmarshal(wSolCh.Body.Bytes(), &solCh)

	solSig := ed25519.Sign(solPriv, []byte(solCh.Message))
	solVerBody, _ := json.Marshal(map[string]string{
		"nonce":     solCh.Nonce,
		"message":   solCh.Message,
		"signature": encodeBase58(solSig),
	})
	wSolVer := httptest.NewRecorder()
	r.ServeHTTP(wSolVer, httptest.NewRequest(http.MethodPost, "/api/oauth/web3/verify", bytes.NewReader(solVerBody)))
	if wSolVer.Code != 200 || lastProvider != "solana" || lastExtID != solAddr {
		t.Fatalf("expected Solana verify 200, got %d provider=%q ext=%q body=%s",
			wSolVer.Code, lastProvider, lastExtID, wSolVer.Body.String())
	}

	// ── 3. Third-Party External DApp Redirect Broker via EVM Wallet ──
	dappSecret := "dapp-shared-hmac-aes-secret-32b!"
	encSec, _ := encryptSecret(db, dappSecret)
	_ = db.Create(&OAuthClientRow{
		ClientID:         "nft-dapp",
		Name:             "NFT DApp Portal",
		Enabled:          true,
		SigningSecretEnc: encSec,
		AllowedRedirects: "https://dapp.example.io/sso/callback",
		AllowedProviders: "evm,solana,discord",
		EncryptPayload:   true,
		DeliveryMode:     "payload",
	}).Error

	extChReq, _ := json.Marshal(map[string]any{
		"chainType":   "evm",
		"address":     dummyAddr,
		"chainId":     8453, // Base mainnet
		"clientId":    "nft-dapp",
		"redirectUri": "https://dapp.example.io/sso/callback",
		"state":       "dapp-csrf-777",
	})
	wExtCh := httptest.NewRecorder()
	r.ServeHTTP(wExtCh, httptest.NewRequest(http.MethodPost, "/api/oauth/web3/challenge", bytes.NewReader(extChReq)))
	if wExtCh.Code != 200 {
		t.Fatalf("expected 200 on external DApp challenge, got %d: %s", wExtCh.Code, wExtCh.Body.String())
	}
	var extCh struct {
		Nonce   string `json:"nonce"`
		Message string `json:"message"`
	}
	_ = json.Unmarshal(wExtCh.Body.Bytes(), &extCh)
	_, extSig := signEVMPersonalForTest(t, privHex, []byte(extCh.Message))

	extVerReq, _ := json.Marshal(map[string]string{
		"nonce":     extCh.Nonce,
		"message":   extCh.Message,
		"signature": extSig,
	})
	wExtVer := httptest.NewRecorder()
	r.ServeHTTP(wExtVer, httptest.NewRequest(http.MethodPost, "/api/oauth/web3/verify", bytes.NewReader(extVerReq)))
	if wExtVer.Code != 200 {
		t.Fatalf("expected 200 on external DApp verify, got %d: %s", wExtVer.Code, wExtVer.Body.String())
	}
	var extOut struct {
		Mode        string `json:"mode"`
		RedirectURL string `json:"redirectUrl"`
	}
	_ = json.Unmarshal(wExtVer.Body.Bytes(), &extOut)
	if extOut.Mode != "external_redirect" {
		t.Fatalf("expected mode=external_redirect, got %+v", extOut)
	}
	parsedRedir, _ := url.Parse(extOut.RedirectURL)
	q := parsedRedir.Query()
	decodedAssertion, err := verifyAndDecodeAssertion(
		dappSecret, q.Get("pf_client"), q.Get("pf_ts"), q.Get("pf_nonce"), q.Get("pf_enc"), q.Get("pf_payload"), q.Get("pf_sig"), 300,
	)
	if err != nil || decodedAssertion.Provider != "evm" || decodedAssertion.State != "dapp-csrf-777" {
		t.Fatalf("failed to verify/decrypt external DApp assertion: assertion=%+v err=%v", decodedAssertion, err)
	}
}
