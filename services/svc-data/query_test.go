package main

import (
	"bytes"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/golang-jwt/jwt/v5"
	"github.com/platfarmai/sdk/go/pfauth"
	"github.com/platfarmai/sdk/go/pform"
)

func TestAppCanReadDataset(t *testing.T) {
	app := func(scopes ...string) *Claims { return &Claims{TokenType: "app", Scopes: scopes} }
	cases := []struct {
		name, dataset string
		claims        *Claims
		want          bool
	}{
		{"存量 app 无数据集 scope 放行", "d4", app("data.records.read"), true},
		{"显式授权命中", "d4", app("dataset:d4:read"), true},
		{"显式授权不命中", "wow", app("dataset:d4:read"), false},
		{"通配授权", "wow", app("dataset:*:read"), true},
		{"用户 token 不受限", "wow", &Claims{TokenType: "access"}, true},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			if got := appCanReadDataset(tt.claims, tt.dataset); got != tt.want {
				t.Errorf("got %v, want %v", got, tt.want)
			}
		})
	}
}

func TestProjectFields(t *testing.T) {
	payload := []byte(`{"sku":"1","aspect":{"key":"K","name":"N"},"other":1}`)
	out := string(projectFields(payload, []string{"sku", "aspect.key"}))
	for _, want := range []string{`"sku":"1"`, `"key":"K"`} {
		if !strings.Contains(out, want) {
			t.Errorf("projected %s missing %s", out, want)
		}
	}
	if strings.Contains(out, "other") || strings.Contains(out, `"name"`) {
		t.Errorf("projected %s contains unwanted fields", out)
	}
	// 非法 JSON 原样返回
	if got := string(projectFields([]byte("not json"), []string{"a"})); got != "not json" {
		t.Errorf("bad json should pass through, got %s", got)
	}
}

func TestSealOpenRoundTrip(t *testing.T) {
	secretKey = make([]byte, 32)
	for i := range secretKey {
		secretKey[i] = byte(i)
	}
	sealed, err := seal("whs_test_secret")
	if err != nil {
		t.Fatalf("seal: %v", err)
	}
	if sealed == "whs_test_secret" {
		t.Fatal("sealed must not equal plain")
	}
	got, err := open(sealed)
	if err != nil || got != "whs_test_secret" {
		t.Fatalf("open = %q, %v", got, err)
	}
	// 存量明文兼容
	if got, err := open("legacy-plain"); err != nil || got != "legacy-plain" {
		t.Fatalf("legacy plain = %q, %v", got, err)
	}
	// 空串
	if s, err := seal(""); err != nil || s != "" {
		t.Fatalf("empty seal = %q, %v", s, err)
	}
}

func TestPformSQLiteAndTablePrefix(t *testing.T) {
	t.Setenv("PF_TABLE_PREFIX", "od_")
	if got := tableName("dataset"); got != "od_dataset" {
		t.Fatalf("tableName = %q, want od_dataset", got)
	}
	_ = os.Unsetenv("PF_TABLE_PREFIX")

	gdb, err := pform.Open(":memory:")
	if err != nil {
		t.Fatalf("pform.Open: %v", err)
	}
	sqlFS := fstest.MapFS{
		"001_init.sql": &fstest.MapFile{
			Data: []byte(`CREATE TABLE IF NOT EXISTS dataset (id TEXT PRIMARY KEY, name TEXT NOT NULL DEFAULT '');`),
		},
	}
	if err := pform.MigrateSQL(gdb, sqlFS, "."); err != nil {
		t.Fatalf("pform.MigrateSQL: %v", err)
	}
}

func TestConsoleMountSuperAdminAndNotifySSRFGuard(t *testing.T) {
	gin.SetMode(gin.TestMode)
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	pubDER, err := x509.MarshalPKIXPublicKey(&priv.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	pubPEM := pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: pubDER})
	pubFile := filepath.Join(t.TempDir(), "jwt.pub")
	if err := os.WriteFile(pubFile, pubPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("JWT_PUBLIC_KEY_FILE", pubFile)
	pfauth.Load()

	sign := func(role string, tenantID int) string {
		tok := jwt.NewWithClaims(jwt.SigningMethodRS256, pfauth.Claims{
			TokenType:        "access",
			UserId:           1,
			Username:         "admin",
			Role:             role,
			TenantId:         tenantID,
			RegisteredClaims: jwt.RegisteredClaims{Issuer: "pf-auth", ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Hour))},
		})
		raw, sErr := tok.SignedString(priv)
		if sErr != nil {
			t.Fatal(sErr)
		}
		return raw
	}

	superTok := sign("admin", 0)
	tenantAdminTok := sign("admin", 2)
	r := buildRouter()

	// 1. /api/data/console serves embedded console HTML (no longer 404s)
	cReq := httptest.NewRequest(http.MethodGet, "/api/data/console", nil)
	cRec := httptest.NewRecorder()
	r.ServeHTTP(cRec, cReq)
	if cRec.Code != http.StatusOK || !strings.Contains(cRec.Body.String(), "数据集管理") {
		t.Fatalf("GET /api/data/console = %d", cRec.Code)
	}

	// 2. Tenant admin (tenantId=2) rejected on /api/data/admin/datasets with 403
	taReq := httptest.NewRequest(http.MethodGet, "/api/data/admin/datasets", nil)
	taReq.Header.Set("Authorization", "Bearer "+tenantAdminTok)
	taRec := httptest.NewRecorder()
	r.ServeHTTP(taRec, taReq)
	if taRec.Code != http.StatusForbidden {
		t.Fatalf("tenant admin GET /api/data/admin/datasets = %d, want 403", taRec.Code)
	}

	// 3. Superadmin attempting SSRF notifyUrl rejected with 400 before DB call
	for _, badURL := range []string{"http://127.0.0.1:8080/internal", "http://auth:8080/auth/service-token", "http://169.254.169.254/latest/meta-data"} {
		body := []byte(`{"name":"D4","notifyUrl":"` + badURL + `"}`)
		sReq := httptest.NewRequest(http.MethodPost, "/api/data/admin/datasets/d4", bytes.NewReader(body))
		sReq.Header.Set("Authorization", "Bearer "+superTok)
		sReq.Header.Set("Content-Type", "application/json")
		sRec := httptest.NewRecorder()
		r.ServeHTTP(sRec, sReq)
		if sRec.Code != http.StatusBadRequest {
			t.Fatalf("expected 400 for SSRF notifyUrl %s, got %d %s", badURL, sRec.Code, sRec.Body.String())
		}
	}
}
