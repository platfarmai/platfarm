package pfauth

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

func writeTestPubKey(t *testing.T, path string, pub *rsa.PublicKey) {
	t.Helper()
	der, err := x509.MarshalPKIXPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	raw := pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der})
	if err := os.WriteFile(path, raw, 0o644); err != nil {
		t.Fatal(err)
	}
}

func signTestToken(t *testing.T, priv *rsa.PrivateKey, kid string, claims jwt.Claims) string {
	t.Helper()
	tok := jwt.NewWithClaims(jwt.SigningMethodRS256, claims)
	if kid != "" {
		tok.Header["kid"] = kid
	}
	s, err := tok.SignedString(priv)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestClaimsHelpersOBOAppTokenAndKeyRotation(t *testing.T) {
	curKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	oldKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}

	dir := t.TempDir()
	curPath := filepath.Join(dir, "jwt.pub")
	extraDir := filepath.Join(dir, "extra")
	if err := os.MkdirAll(extraDir, 0o755); err != nil {
		t.Fatal(err)
	}
	writeTestPubKey(t, curPath, &curKey.PublicKey)
	writeTestPubKey(t, filepath.Join(extraDir, "rotated-2025.pub"), &oldKey.PublicKey)

	t.Setenv("JWT_PUBLIC_KEY_FILE", curPath)
	t.Setenv("JWT_EXTRA_PUB_DIR", extraDir)
	t.Setenv("PF_ACCEPT_SERVICE_TOKENS", "svc-mesh,svc-desk")
	t.Setenv("PF_ACCEPT_APP_TOKENS", "")
	Load()

	now := time.Now()
	baseReg := jwt.RegisteredClaims{
		Issuer:    issuer,
		ExpiresAt: jwt.NewNumericDate(now.Add(time.Hour)),
		IssuedAt:  jwt.NewNumericDate(now),
	}

	// 1. Superadmin vs TenantAdmin + platform/auth claim fields + old kid verification
	superTok := signTestToken(t, oldKey, "rotated-2025", &Claims{
		TokenId:          "tok-super-1",
		TokenType:        "access",
		ClientType:       "web",
		UserId:           1,
		Username:         "root",
		Role:             "admin",
		TenantId:         0,
		IsImpersonation:  true,
		ActingUserId:     99,
		RegisteredClaims: baseReg,
	})
	sc, err := Identity("Bearer "+superTok, "")
	if err != nil {
		t.Fatalf("Identity superadmin failed: %v", err)
	}
	if !sc.IsSuperAdmin() || sc.IsTenantAdmin() {
		t.Fatalf("expected IsSuperAdmin=true IsTenantAdmin=false, got tenant=%d role=%s", sc.TenantId, sc.Role)
	}
	if sc.TokenId != "tok-super-1" || !sc.IsImpersonation || sc.ActingUserId != 99 || sc.ClientType != "web" {
		t.Fatalf("unexpected decoded claims: %+v", sc)
	}

	// Standard jti fallback populates TokenId as well
	jtiReg := baseReg
	jtiReg.ID = "jti-fallback-42"
	tenantAdminTok := signTestToken(t, curKey, "cur-kid", &Claims{
		TokenType:        "access",
		UserId:           12,
		Username:         "tadmin",
		Role:             "admin",
		TenantId:         7,
		RegisteredClaims: jtiReg,
	})
	tac, err := Identity("Bearer "+tenantAdminTok, "")
	if err != nil {
		t.Fatalf("Identity tenant admin failed: %v", err)
	}
	if tac.IsSuperAdmin() || !tac.IsTenantAdmin() || tac.TokenId != "jti-fallback-42" {
		t.Fatalf("unexpected tenant admin claims: %+v", tac)
	}

	// 2. OBO service call preserves CallerSvc + CallerScopes and strips optional "Bearer " on userToken
	svcTok := signTestToken(t, curKey, "cur-kid", &Claims{
		TokenId:          "svc-tok-1",
		TokenType:        "service",
		Svc:              "svc-mesh",
		Scopes:           []string{"svc-billing", "svc-config:write", "pay.order.write"},
		RegisteredClaims: baseReg,
	})
	oboClaims, err := Identity("Bearer "+svcTok, "Bearer "+tenantAdminTok)
	if err != nil {
		t.Fatalf("OBO Identity failed: %v", err)
	}
	if oboClaims.UserId != 12 || oboClaims.TenantId != 7 {
		t.Fatalf("expected user claims from OBO, got %+v", oboClaims)
	}
	if oboClaims.CallerSvc != "svc-mesh" || oboClaims.EffectiveSvc() != "svc-mesh" {
		t.Fatalf("expected CallerSvc=svc-mesh, got CallerSvc=%q EffectiveSvc=%q", oboClaims.CallerSvc, oboClaims.EffectiveSvc())
	}
	if !oboClaims.HasScope("svc-billing:charge") || !oboClaims.HasScope("svc-config:write") || !oboClaims.HasScope("pay.order.write") {
		t.Fatalf("expected HasScope true on full-service, exact, and short scopes; scopes=%v", oboClaims.CallerScopes)
	}
	if oboClaims.HasScope("svc-config:delete") || oboClaims.HasScope("svc-audit:write") {
		t.Fatalf("unexpected HasScope match for ungranted scope")
	}

	// 3. App token gating
	appTok := signTestToken(t, curKey, "cur-kid", &Claims{
		TokenId:          "app-tok-1",
		TokenType:        "app",
		AppKey:           "ak_live_123",
		TenantId:         3,
		Scopes:           []string{"svc-pay:read"},
		RegisteredClaims: baseReg,
	})
	if _, err := Identity("Bearer "+appTok, ""); err == nil {
		t.Fatalf("expected Identity to reject app token when PF_ACCEPT_APP_TOKENS is unset")
	}
	appClaims, err := IdentityWithApp("Bearer "+appTok, "")
	if err != nil || appClaims.AppKey != "ak_live_123" || !appClaims.HasScope("svc-pay:read") {
		t.Fatalf("IdentityWithApp failed: claims=%+v err=%v", appClaims, err)
	}
	t.Setenv("PF_ACCEPT_APP_TOKENS", "1")
	if c2, err := Identity("Bearer "+appTok, ""); err != nil || c2.AppKey != "ak_live_123" {
		t.Fatalf("expected Identity to accept app token when PF_ACCEPT_APP_TOKENS=1: %v", err)
	}

	// 4. Concurrent Load + Identity race safety
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				if idx == 0 && j%5 == 0 {
					Load()
				}
				if _, vErr := Identity("Bearer "+svcTok, "Bearer "+tenantAdminTok); vErr != nil {
					t.Errorf("concurrent Identity error: %v", vErr)
				}
			}
		}(i)
	}
	wg.Wait()
}
