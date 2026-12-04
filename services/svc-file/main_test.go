package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
	"github.com/platfarmai/sdk/go/pfauth"
	"github.com/platfarmai/sdk/go/pform"
)

func setupFileTestEnv(t *testing.T) (*rsa.PrivateKey, http.Handler) {
	t.Helper()
	ctx := context.Background()

	db, err := pform.Open(":memory:")
	if err != nil {
		t.Fatalf("pform.Open(:memory:) failed: %v", err)
	}
	initStore(db)

	if err := runMigrations(ctx, db); err != nil {
		t.Fatalf("first runMigrations failed: %v", err)
	}
	// Verify idempotent re-run
	if err := runMigrations(ctx, db); err != nil {
		t.Fatalf("second runMigrations failed: %v", err)
	}

	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate rsa key: %v", err)
	}
	pubDER, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	if err != nil {
		t.Fatalf("marshal public key: %v", err)
	}
	pubPath := filepath.Join(t.TempDir(), "jwt.pub")
	if err := os.WriteFile(pubPath, pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: pubDER}), 0o600); err != nil {
		t.Fatalf("write pub key: %v", err)
	}
	t.Setenv("JWT_PUBLIC_KEY_FILE", pubPath)
	pfauth.Load()

	// Offline presigning MinIO client (fixed Region requires zero network calls)
	bucket = "pf-files-test"
	s3 = nil
	s3Sign, err = minio.New("127.0.0.1:9000", &minio.Options{
		Creds:  credentials.NewStaticV4("minioadmin", "minioadmin", ""),
		Secure: false,
		Region: "us-east-1",
	})
	if err != nil {
		t.Fatalf("init offline s3Sign: %v", err)
	}

	return key, buildRouter()
}

func signUserToken(t *testing.T, key *rsa.PrivateKey, userID int, username, role string, tenantID int) string {
	t.Helper()
	now := time.Now()
	claims := pfauth.Claims{
		TokenType: "access",
		UserId:    userID,
		Username:  username,
		Role:      role,
		TenantId:  tenantID,
		RegisteredClaims: jwt.RegisteredClaims{
			Issuer:    "pf-auth",
			IssuedAt:  jwt.NewNumericDate(now),
			ExpiresAt: jwt.NewNumericDate(now.Add(15 * time.Minute)),
		},
	}
	tok, err := jwt.NewWithClaims(jwt.SigningMethodRS256, claims).SignedString(key)
	if err != nil {
		t.Fatalf("sign token: %v", err)
	}
	return tok
}

func TestPformMigrationsAndFileObjectRepo(t *testing.T) {
	ctx := context.Background()
	_, _ = setupFileTestEnv(t)

	// Verify schema_migrations recorded both 001 and 002
	var migCount int64
	if err := ormDB.Raw("SELECT COUNT(1) FROM schema_migrations").Scan(&migCount).Error; err != nil {
		t.Fatalf("query schema_migrations: %v", err)
	}
	if migCount != 2 {
		t.Fatalf("expected 2 applied migrations, got %d", migCount)
	}

	// Create private & public FileObject rows
	priv := &FileObject{
		OwnerID:    101,
		TenantID:   1,
		Visibility: "private",
		Filename:   "statement.pdf",
		Mime:       "application/pdf",
		Size:       4096,
		StorageKey: "u101/aaa_statement.pdf",
	}
	if err := fileRepo.Create(ctx, priv); err != nil {
		t.Fatalf("Create private FileObject: %v", err)
	}
	if priv.ID <= 0 {
		t.Fatalf("expected auto-increment ID > 0, got %d", priv.ID)
	}

	pub := &FileObject{
		OwnerID:     101,
		TenantID:    1,
		Visibility:  "public",
		Filename:    "policy.pdf",
		Mime:        "application/pdf",
		Size:        8192,
		StorageKey:  "u101/bbb_policy.pdf",
		PublicToken: "tok_pub_xyz123",
	}
	if err := fileRepo.Create(ctx, pub); err != nil {
		t.Fatalf("Create public FileObject: %v", err)
	}

	// Find by ID & FirstWhere by public_token
	foundPriv, err := fileRepo.Find(ctx, priv.ID)
	if err != nil || foundPriv.Filename != "statement.pdf" {
		t.Fatalf("Find failed: err=%v obj=%+v", err, foundPriv)
	}
	foundPub, err := fileRepo.FirstWhere(ctx, "public_token = ? AND public_token <> ''", "tok_pub_xyz123")
	if err != nil || foundPub.ID != pub.ID {
		t.Fatalf("FirstWhere public_token failed: err=%v obj=%+v", err, foundPub)
	}

	// Verify orphan sweeper removes aged rows and preserves fresh rows
	stale := &FileObject{
		OwnerID:    101,
		TenantID:   1,
		Visibility: "private",
		Filename:   "orphan.tmp",
		StorageKey: "u101/orphan.tmp",
		CreatedAt:  time.Now().Add(-2 * time.Hour),
	}
	if err := fileRepo.Create(ctx, stale); err != nil {
		t.Fatalf("Create stale orphan: %v", err)
	}
	removed, err := sweepOrphans(ctx)
	if err != nil {
		t.Fatalf("sweepOrphans failed: %v", err)
	}
	if removed != 1 {
		t.Fatalf("expected 1 orphan swept, got %d", removed)
	}
	if _, err := fileRepo.Find(ctx, stale.ID); !pform.IsNotFound(err) {
		t.Fatalf("expected stale row deleted, got err=%v", err)
	}
}

func TestHTTPUploadDownloadMineAndDelete(t *testing.T) {
	key, router := setupFileTestEnv(t)
	aliceTok := signUserToken(t, key, 10, "alice", "user", 1)
	bobTok := signUserToken(t, key, 20, "bob", "user", 1)

	// 1. Upload public file as Alice
	upBody, _ := json.Marshal(map[string]any{
		"filename":   "report.pdf",
		"mime":       "application/pdf",
		"size":       2048,
		"visibility": "public",
	})
	reqUp := httptest.NewRequest(http.MethodPost, "/api/file/upload-url", bytes.NewReader(upBody))
	reqUp.Header.Set("Authorization", "Bearer "+aliceTok)
	reqUp.Header.Set("Content-Type", "application/json")
	wUp := httptest.NewRecorder()
	router.ServeHTTP(wUp, reqUp)
	if wUp.Code != http.StatusOK {
		t.Fatalf("POST /api/file/upload-url want 200, got %d: %s", wUp.Code, wUp.Body.String())
	}
	var upResp struct {
		FileID      int64  `json:"fileId"`
		UploadURL   string `json:"uploadUrl"`
		PublicToken string `json:"publicToken"`
	}
	if err := json.Unmarshal(wUp.Body.Bytes(), &upResp); err != nil {
		t.Fatalf("decode upload response: %v", err)
	}
	if upResp.FileID <= 0 || upResp.UploadURL == "" || upResp.PublicToken == "" {
		t.Fatalf("unexpected upload response: %+v", upResp)
	}

	// 2. Bob (same tenant) can download public file via publicToken, but CANNOT delete it
	reqDl := httptest.NewRequest(http.MethodGet, "/api/file/"+upResp.PublicToken+"/download-url", nil)
	reqDl.Header.Set("Authorization", "Bearer "+bobTok)
	wDl := httptest.NewRecorder()
	router.ServeHTTP(wDl, reqDl)
	if wDl.Code != http.StatusOK {
		t.Fatalf("GET download-url by publicToken want 200, got %d: %s", wDl.Code, wDl.Body.String())
	}

	reqDelBob := httptest.NewRequest(http.MethodDelete, "/api/file/"+strconv.FormatInt(upResp.FileID, 10), nil)
	reqDelBob.Header.Set("Authorization", "Bearer "+bobTok)
	wDelBob := httptest.NewRecorder()
	router.ServeHTTP(wDelBob, reqDelBob)
	if wDelBob.Code != http.StatusForbidden {
		t.Fatalf("Bob DELETE Alice's file want 403, got %d", wDelBob.Code)
	}

	// 3. Alice lists /mine and deletes her file
	reqMine := httptest.NewRequest(http.MethodGet, "/api/file/mine", nil)
	reqMine.Header.Set("Authorization", "Bearer "+aliceTok)
	wMine := httptest.NewRecorder()
	router.ServeHTTP(wMine, reqMine)
	if wMine.Code != http.StatusOK {
		t.Fatalf("GET /api/file/mine want 200, got %d", wMine.Code)
	}
	var mineResp struct {
		Items []fileRow `json:"items"`
	}
	_ = json.Unmarshal(wMine.Body.Bytes(), &mineResp)
	if len(mineResp.Items) != 1 || mineResp.Items[0].ID != upResp.FileID {
		t.Fatalf("unexpected /mine items: %+v", mineResp.Items)
	}

	reqDelAlice := httptest.NewRequest(http.MethodDelete, "/api/file/"+strconv.FormatInt(upResp.FileID, 10), nil)
	reqDelAlice.Header.Set("Authorization", "Bearer "+aliceTok)
	wDelAlice := httptest.NewRecorder()
	router.ServeHTTP(wDelAlice, reqDelAlice)
	if wDelAlice.Code != http.StatusOK {
		t.Fatalf("Alice DELETE want 200, got %d: %s", wDelAlice.Code, wDelAlice.Body.String())
	}
}
