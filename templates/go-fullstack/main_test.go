package main

import (
	"context"
	"crypto"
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
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/platfarmai/sdk/go/pfauth"
	"github.com/platfarmai/sdk/go/pform"
)

func mintTestJWT(t *testing.T, priv *rsa.PrivateKey, role string) string {
	t.Helper()
	hdr, _ := json.Marshal(map[string]string{"alg": "RS256", "typ": "JWT"})
	pay, _ := json.Marshal(map[string]any{
		"iss":       "pf-auth",
		"tokenType": "access",
		"userId":    1,
		"username":  role + "_user",
		"role":      role,
		"tenantId":  0,
		"exp":       time.Now().Add(time.Hour).Unix(),
	})
	input := base64.RawURLEncoding.EncodeToString(hdr) + "." + base64.RawURLEncoding.EncodeToString(pay)
	sum := sha256.Sum256([]byte(input))
	sig, err := rsa.SignPKCS1v15(rand.Reader, priv, crypto.SHA256, sum[:])
	if err != nil {
		t.Fatal(err)
	}
	return input + "." + base64.RawURLEncoding.EncodeToString(sig)
}

func TestFullStackMigrationsRepoAndInertiaConsole(t *testing.T) {
	gin.SetMode(gin.TestMode)

	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKIXPublicKey(&priv.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	pubPath := filepath.Join(t.TempDir(), "jwt.pub")
	if err := os.WriteFile(pubPath, pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("JWT_PUBLIC_KEY_FILE", pubPath)
	pfauth.Load()

	// Pure-Go SQLite (:memory:), zero CGO and zero external Postgres needed for unit tests.
	db, err := pform.Open(":memory:")
	if err != nil {
		t.Fatalf("pform.Open(:memory:): %v", err)
	}
	if err := pform.MigrateSQL(db, migrationsFS, "migrations"); err != nil {
		t.Fatalf("pform.MigrateSQL: %v", err)
	}

	repo := pform.NewRepo[Item](db)
	if err := repo.Create(context.Background(), &Item{Title: "First Item", CreatedBy: "admin"}); err != nil {
		t.Fatalf("repo.Create: %v", err)
	}

	r := newRouter(db)

	// 0. Unauthenticated & non-admin requests to /console are rejected
	wUnauth := httptest.NewRecorder()
	r.ServeHTTP(wUnauth, httptest.NewRequest(http.MethodGet, consolePrefix, nil))
	if wUnauth.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for unauthenticated /console, got %d", wUnauth.Code)
	}

	userTok := mintTestJWT(t, priv, "user")
	reqUser := httptest.NewRequest(http.MethodGet, consolePrefix, nil)
	reqUser.Header.Set("Authorization", "Bearer "+userTok)
	wUser := httptest.NewRecorder()
	r.ServeHTTP(wUser, reqUser)
	if wUser.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for non-admin /console, got %d", wUser.Code)
	}

	adminTok := mintTestJWT(t, priv, "admin")

	// 1. Initial admin browser visit renders HTML shell with pf-ui + escaped data-page
	reqHTML := httptest.NewRequest(http.MethodGet, consolePrefix, nil)
	reqHTML.AddCookie(&http.Cookie{Name: "pf_access", Value: adminTok})
	wHTML := httptest.NewRecorder()
	r.ServeHTTP(wHTML, reqHTML)
	if wHTML.Code != http.StatusOK || !strings.Contains(wHTML.Body.String(), "First Item") {
		t.Fatalf("expected 200 HTML containing seeded item, got status=%d body=%s", wHTML.Code, wHTML.Body.String())
	}

	// 2. X-Inertia reload returns JSON props directly
	reqJSON := httptest.NewRequest(http.MethodGet, consolePrefix, nil)
	reqJSON.Header.Set("Authorization", "Bearer "+adminTok)
	reqJSON.Header.Set("X-Inertia", "true")
	wJSON := httptest.NewRecorder()
	r.ServeHTTP(wJSON, reqJSON)
	if wJSON.Code != http.StatusOK || !strings.Contains(wJSON.Body.String(), `"component":"Console/Index"`) {
		t.Fatalf("expected 200 Inertia JSON, got status=%d body=%s", wJSON.Code, wJSON.Body.String())
	}
}
