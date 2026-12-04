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
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/platfarmai/sdk/go/pfauth"
	"github.com/platfarmai/sdk/go/pfinertia"
	"github.com/platfarmai/sdk/go/pform"
)

func setupNotifyTestEnv(t *testing.T) (*rsa.PrivateKey, http.Handler) {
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
	if err := runMigrations(ctx, db); err != nil {
		t.Fatalf("second runMigrations (idempotency) failed: %v", err)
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
	t.Setenv("PF_ACCEPT_SERVICE_TOKENS", "svc-users,svc-jobs")
	t.Setenv("SMTP_HOST", "") // dev email mode
	pfauth.Load()

	return key, buildRouter()
}

func signNotifyToken(t *testing.T, key *rsa.PrivateKey, userID int, username, role string, tenantID int) string {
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

func TestNotifySQLiteMigrationEnqueueInboxAndWorker(t *testing.T) {
	ctx := context.Background()
	key, router := setupNotifyTestEnv(t)
	adminTok := signNotifyToken(t, key, 1, "admin", "admin", 0)
	userTok := signNotifyToken(t, key, 42, "simone", "user", 0)

	var migCount int64
	if err := ormDB.Raw("SELECT COUNT(1) FROM schema_migrations").Scan(&migCount).Error; err != nil {
		t.Fatalf("query schema_migrations: %v", err)
	}
	if migCount != 2 {
		t.Fatalf("expected 2 applied migrations, got %d", migCount)
	}

	// 1. Enqueue email notification via POST /api/notify/send
	emailPayload, _ := json.Marshal(map[string]any{
		"channel": "email",
		"to":      "simone@example.com",
		"subject": "验证码通知",
		"body":    "您的验证码为 888888",
	})
	reqEmail := httptest.NewRequest(http.MethodPost, "/api/notify/send", bytes.NewReader(emailPayload))
	reqEmail.Header.Set("Authorization", "Bearer "+adminTok)
	reqEmail.Header.Set("Content-Type", "application/json")
	wEmail := httptest.NewRecorder()
	router.ServeHTTP(wEmail, reqEmail)
	if wEmail.Code != http.StatusOK {
		t.Fatalf("POST /api/notify/send (email) want 200, got %d: %s", wEmail.Code, wEmail.Body.String())
	}
	var emailOut struct {
		ID     int64  `json:"id"`
		Status string `json:"status"`
	}
	if err := json.Unmarshal(wEmail.Body.Bytes(), &emailOut); err != nil || emailOut.ID <= 0 || emailOut.Status != "pending" {
		t.Fatalf("unexpected send email response: %+v err=%v", emailOut, err)
	}

	// 2. Enqueue inbox notification for user 42 & mark read
	inboxPayload, _ := json.Marshal(map[string]any{
		"channel": "inbox",
		"to":      "42",
		"subject": "月报已生成",
		"body":    "请前往首页查阅",
	})
	reqInbox := httptest.NewRequest(http.MethodPost, "/api/notify/send", bytes.NewReader(inboxPayload))
	reqInbox.Header.Set("Authorization", "Bearer "+adminTok)
	reqInbox.Header.Set("Content-Type", "application/json")
	wInbox := httptest.NewRecorder()
	router.ServeHTTP(wInbox, reqInbox)
	if wInbox.Code != http.StatusOK {
		t.Fatalf("POST /api/notify/send (inbox) want 200, got %d: %s", wInbox.Code, wInbox.Body.String())
	}
	var inboxOut struct {
		ID     int64  `json:"id"`
		Status string `json:"status"`
	}
	_ = json.Unmarshal(wInbox.Body.Bytes(), &inboxOut)

	reqRead := httptest.NewRequest(http.MethodPost, "/api/notify/"+strconv.FormatInt(inboxOut.ID, 10)+"/read", nil)
	reqRead.Header.Set("Authorization", "Bearer "+userTok)
	wRead := httptest.NewRecorder()
	router.ServeHTTP(wRead, reqRead)
	if wRead.Code != http.StatusOK {
		t.Fatalf("POST /api/notify/:id/read want 200, got %d: %s", wRead.Code, wRead.Body.String())
	}

	// 3. Run deliverBatch on SQLite fallback transaction -> email moves pending -> sent
	if err := deliverBatch(ctx); err != nil {
		t.Fatalf("deliverBatch on sqlite failed: %v", err)
	}
	delivered, err := notifRepo.Find(ctx, emailOut.ID)
	if err != nil || delivered.Status != "sent" || delivered.SentAt == nil {
		t.Fatalf("expected email status=sent after deliverBatch, err=%v notif=%+v", err, delivered)
	}
}

func TestNotifyConsoleInertiaHTMLAndJSON(t *testing.T) {
	ctx := context.Background()
	key, router := setupNotifyTestEnv(t)
	adminTok := signNotifyToken(t, key, 1, "admin", "admin", 0)

	// Seed one pending email and one failed webhook notification
	nPending := &Notification{
		Channel:       "email",
		Recipient:     "ops@example.com",
		Subject:       "系统日报",
		Body:          "OK",
		Status:        "pending",
		NextAttemptAt: time.Now(),
		CreatedBy:     "admin",
	}
	nFailed := &Notification{
		Channel:       "webhook",
		Recipient:     "https://hooks.example.com/notify",
		Subject:       "告警推送",
		Body:          "Timeout",
		Status:        "failed",
		Attempts:      5,
		LastError:     "webhook status 503",
		NextAttemptAt: time.Now(),
		CreatedBy:     "svc-jobs",
	}
	if err := notifRepo.Create(ctx, nPending); err != nil {
		t.Fatalf("seed pending notif: %v", err)
	}
	if err := notifRepo.Create(ctx, nFailed); err != nil {
		t.Fatalf("seed failed notif: %v", err)
	}

	// 1. Initial browser visit (no X-Inertia) -> HTML shell + embedded Vite JS bundle
	reqHTML := httptest.NewRequest(http.MethodGet, "/api/notify/console", nil)
	reqHTML.Header.Set("Authorization", "Bearer "+adminTok)
	wHTML := httptest.NewRecorder()
	router.ServeHTTP(wHTML, reqHTML)
	if wHTML.Code != http.StatusOK {
		t.Fatalf("GET /api/notify/console HTML want 200, got %d: %s", wHTML.Code, wHTML.Body.String())
	}
	if ct := wHTML.Header().Get("Content-Type"); !strings.Contains(ct, "text/html") {
		t.Fatalf("expected text/html Content-Type, got %q", ct)
	}
	htmlBody := wHTML.Body.String()
	if !strings.Contains(htmlBody, "data-page='") || !strings.Contains(htmlBody, "&quot;component&quot;:&quot;Console/Index&quot;") {
		t.Fatalf("HTML missing Inertia data-page or Console/Index component:\n%s", htmlBody)
	}
	scriptRe := regexp.MustCompile(`src="(/api/notify/console/assets/[^"]+\.js)"`)
	m := scriptRe.FindStringSubmatch(htmlBody)
	if len(m) != 2 {
		t.Fatalf("expected embedded Vite JS asset tag in HTML:\n%s", htmlBody)
	}

	reqAsset := httptest.NewRequest(http.MethodGet, m[1], nil)
	wAsset := httptest.NewRecorder()
	router.ServeHTTP(wAsset, reqAsset)
	if wAsset.Code != http.StatusOK || !strings.Contains(wAsset.Header().Get("Content-Type"), "javascript") {
		t.Fatalf("GET %s want 200 javascript, got %d ct=%q", m[1], wAsset.Code, wAsset.Header().Get("Content-Type"))
	}

	// 2. X-Inertia: true JSON visit with status=failed filter
	reqJSON := httptest.NewRequest(http.MethodGet, "/api/notify/console?status=failed", nil)
	reqJSON.Header.Set("Authorization", "Bearer "+adminTok)
	reqJSON.Header.Set(pfinertia.HeaderInertia, "true")
	wJSON := httptest.NewRecorder()
	router.ServeHTTP(wJSON, reqJSON)
	if wJSON.Code != http.StatusOK {
		t.Fatalf("X-Inertia GET /api/notify/console?status=failed want 200, got %d", wJSON.Code)
	}
	if wJSON.Header().Get(pfinertia.HeaderInertia) != "true" {
		t.Fatalf("expected X-Inertia: true response header")
	}
	var page pfinertia.Page
	if err := json.Unmarshal(wJSON.Body.Bytes(), &page); err != nil {
		t.Fatalf("decode Inertia JSON: %v", err)
	}
	if page.Component != "Console/Index" {
		t.Fatalf("expected component Console/Index, got %q", page.Component)
	}
	outboxArr, _ := page.Props["outbox"].([]any)
	if len(outboxArr) != 1 {
		t.Fatalf("expected 1 failed outbox item, got %d", len(outboxArr))
	}

	// 3. Retry failed notification via Inertia POST /api/notify/console/retry
	retryBody, _ := json.Marshal(map[string]any{"id": nFailed.ID})
	reqRetry := httptest.NewRequest(http.MethodPost, "/api/notify/console/retry", bytes.NewReader(retryBody))
	reqRetry.Header.Set("Authorization", "Bearer "+adminTok)
	reqRetry.Header.Set("Content-Type", "application/json")
	reqRetry.Header.Set(pfinertia.HeaderInertia, "true")
	wRetry := httptest.NewRecorder()
	router.ServeHTTP(wRetry, reqRetry)
	if wRetry.Code != http.StatusSeeOther {
		t.Fatalf("POST /api/notify/console/retry want 303, got %d: %s", wRetry.Code, wRetry.Body.String())
	}
	requeued, _ := notifRepo.Find(ctx, nFailed.ID)
	if requeued == nil || requeued.Status != "pending" || requeued.Attempts != 0 {
		t.Fatalf("expected retried notification status=pending attempts=0, got %+v", requeued)
	}
}
