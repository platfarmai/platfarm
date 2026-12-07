package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"io"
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
	"gorm.io/gorm"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func setupJobsTestEnv(t *testing.T) (*rsa.PrivateKey, http.Handler) {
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
	t.Setenv("PF_ACCEPT_SERVICE_TOKENS", "svc-users,svc-notify")
	pfauth.Load()

	return key, buildRouter()
}

func signJobsToken(t *testing.T, key *rsa.PrivateKey, role string, tenantID int) string {
	t.Helper()
	now := time.Now()
	claims := pfauth.Claims{
		TokenType: "access",
		UserId:    1,
		Username:  role + "-user",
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

func TestJobsSQLiteMigrationCRUDAndWorker(t *testing.T) {
	ctx := context.Background()
	key, router := setupJobsTestEnv(t)
	adminTok := signJobsToken(t, key, "admin", 0)

	var migCount int64
	if err := ormDB.Raw("SELECT COUNT(1) FROM schema_migrations").Scan(&migCount).Error; err != nil {
		t.Fatalf("query schema_migrations: %v", err)
	}
	if migCount != 2 {
		t.Fatalf("expected 2 applied migrations, got %d", migCount)
	}

	// 1. Enqueue a job via HTTP POST /api/jobs/enqueue
	enqPayload, _ := json.Marshal(map[string]any{
		"type":        "report.generate",
		"payload":     `{"userId":42}`,
		"webhook":     "https://hooks.example.com/jobs",
		"maxAttempts": 3,
	})
	reqEnq := httptest.NewRequest(http.MethodPost, "/api/jobs/enqueue", bytes.NewReader(enqPayload))
	reqEnq.Header.Set("Authorization", "Bearer "+adminTok)
	reqEnq.Header.Set("Content-Type", "application/json")
	wEnq := httptest.NewRecorder()
	router.ServeHTTP(wEnq, reqEnq)
	if wEnq.Code != http.StatusOK {
		t.Fatalf("POST /api/jobs/enqueue want 200, got %d: %s", wEnq.Code, wEnq.Body.String())
	}
	var enqOut struct {
		ID     int64  `json:"id"`
		Status string `json:"status"`
	}
	if err := json.Unmarshal(wEnq.Body.Bytes(), &enqOut); err != nil || enqOut.ID <= 0 || enqOut.Status != "pending" {
		t.Fatalf("unexpected enqueue response: %+v err=%v", enqOut, err)
	}

	// 2. GET /api/jobs/:id
	reqGet := httptest.NewRequest(http.MethodGet, "/api/jobs/"+strconv.FormatInt(enqOut.ID, 10), nil)
	reqGet.Header.Set("Authorization", "Bearer "+adminTok)
	wGet := httptest.NewRecorder()
	router.ServeHTTP(wGet, reqGet)
	if wGet.Code != http.StatusOK {
		t.Fatalf("GET /api/jobs/:id want 200, got %d: %s", wGet.Code, wGet.Body.String())
	}

	// 3. Deliver batch on SQLite fallback transaction
	origClient := webhookClient
	defer func() { webhookClient = origClient }()
	called := 0
	webhookClient = &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			called++
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(strings.NewReader(`{"ok":true}`)),
				Header:     make(http.Header),
			}, nil
		}),
	}

	if err := deliverBatch(ctx); err != nil {
		t.Fatalf("deliverBatch on sqlite failed: %v", err)
	}
	if called != 1 {
		t.Fatalf("expected 1 webhook delivery call, got %d", called)
	}

	updated, err := jobRepo.Find(ctx, enqOut.ID)
	if err != nil || updated.Status != "done" || updated.DoneAt == nil {
		t.Fatalf("expected job status=done after deliverBatch, err=%v job=%+v", err, updated)
	}
}

func TestJobsConsoleInertiaHTMLAndJSON(t *testing.T) {
	ctx := context.Background()
	key, router := setupJobsTestEnv(t)
	adminTok := signJobsToken(t, key, "admin", 0)

	// Seed one pending job and one dead job
	jPending := &Job{
		Type:        "digest.weekly",
		Payload:     `{}`,
		Webhook:     "https://hooks.example.com/weekly",
		Status:      "pending",
		MaxAttempts: 5,
		RunAt:       time.Now(),
		CreatedBy:   "admin",
	}
	jDead := &Job{
		Type:        "sync.external",
		Payload:     `{}`,
		Webhook:     "https://hooks.example.com/sync",
		Status:      "dead",
		Attempts:    5,
		MaxAttempts: 5,
		LastError:   "webhook status 502",
		RunAt:       time.Now(),
		CreatedBy:   "admin",
	}
	if err := jobRepo.Create(ctx, jPending); err != nil {
		t.Fatalf("seed pending job: %v", err)
	}
	if err := jobRepo.Create(ctx, jDead); err != nil {
		t.Fatalf("seed dead job: %v", err)
	}

	// 1. Initial browser visit (no X-Inertia header) -> HTML shell + embedded Vite script tag
	reqHTML := httptest.NewRequest(http.MethodGet, "/api/jobs/console", nil)
	reqHTML.Header.Set("Authorization", "Bearer "+adminTok)
	wHTML := httptest.NewRecorder()
	router.ServeHTTP(wHTML, reqHTML)
	if wHTML.Code != http.StatusOK {
		t.Fatalf("GET /api/jobs/console HTML want 200, got %d: %s", wHTML.Code, wHTML.Body.String())
	}
	if ct := wHTML.Header().Get("Content-Type"); !strings.Contains(ct, "text/html") {
		t.Fatalf("expected text/html Content-Type, got %q", ct)
	}
	htmlBody := wHTML.Body.String()
	if !strings.Contains(htmlBody, "data-page='") || !strings.Contains(htmlBody, "&quot;component&quot;:&quot;Console/Index&quot;") {
		t.Fatalf("HTML missing Inertia data-page or Console/Index component:\n%s", htmlBody)
	}
	scriptRe := regexp.MustCompile(`src="(/api/jobs/console/assets/[^"]+\.js)"`)
	m := scriptRe.FindStringSubmatch(htmlBody)
	if len(m) != 2 {
		t.Fatalf("expected embedded Vite JS asset tag in HTML:\n%s", htmlBody)
	}

	// Verify embedded static JS asset serves 200
	reqAsset := httptest.NewRequest(http.MethodGet, m[1], nil)
	wAsset := httptest.NewRecorder()
	router.ServeHTTP(wAsset, reqAsset)
	if wAsset.Code != http.StatusOK || !strings.Contains(wAsset.Header().Get("Content-Type"), "javascript") {
		t.Fatalf("GET %s want 200 javascript, got %d ct=%q", m[1], wAsset.Code, wAsset.Header().Get("Content-Type"))
	}

	// 2. X-Inertia: true JSON visit with status filter
	reqJSON := httptest.NewRequest(http.MethodGet, "/api/jobs/console?status=dead", nil)
	reqJSON.Header.Set("Authorization", "Bearer "+adminTok)
	reqJSON.Header.Set(pfinertia.HeaderInertia, "true")
	wJSON := httptest.NewRecorder()
	router.ServeHTTP(wJSON, reqJSON)
	if wJSON.Code != http.StatusOK {
		t.Fatalf("X-Inertia GET /api/jobs/console?status=dead want 200, got %d", wJSON.Code)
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
	jobsArr, _ := page.Props["jobs"].([]any)
	if len(jobsArr) != 1 {
		t.Fatalf("expected 1 filtered dead job, got %d", len(jobsArr))
	}

	// 3. Retry dead job & Cancel pending job via Inertia POST actions
	retryBody, _ := json.Marshal(map[string]any{"id": jDead.ID})
	reqRetry := httptest.NewRequest(http.MethodPost, "/api/jobs/console/retry", bytes.NewReader(retryBody))
	reqRetry.Header.Set("Authorization", "Bearer "+adminTok)
	reqRetry.Header.Set("Content-Type", "application/json")
	reqRetry.Header.Set(pfinertia.HeaderInertia, "true")
	wRetry := httptest.NewRecorder()
	router.ServeHTTP(wRetry, reqRetry)
	if wRetry.Code != http.StatusSeeOther {
		t.Fatalf("POST /api/jobs/console/retry want 303, got %d: %s", wRetry.Code, wRetry.Body.String())
	}
	requeued, _ := jobRepo.Find(ctx, jDead.ID)
	if requeued == nil || requeued.Status != "pending" || requeued.Attempts != 0 {
		t.Fatalf("expected retried job status=pending attempts=0, got %+v", requeued)
	}

	cancelBody, _ := json.Marshal(map[string]any{"id": jPending.ID})
	reqCancel := httptest.NewRequest(http.MethodPost, "/api/jobs/console/cancel", bytes.NewReader(cancelBody))
	reqCancel.Header.Set("Authorization", "Bearer "+adminTok)
	reqCancel.Header.Set("Content-Type", "application/json")
	reqCancel.Header.Set(pfinertia.HeaderInertia, "true")
	wCancel := httptest.NewRecorder()
	router.ServeHTTP(wCancel, reqCancel)
	if wCancel.Code != http.StatusSeeOther {
		t.Fatalf("POST /api/jobs/console/cancel want 303, got %d: %s", wCancel.Code, wCancel.Body.String())
	}
	canceled, _ := jobRepo.Find(ctx, jPending.ID)
	if canceled == nil || canceled.Status != "canceled" {
		t.Fatalf("expected canceled job status=canceled, got %+v", canceled)
	}
}

func TestJobsStaleRunningRecoveryAndScheduleIdempotency(t *testing.T) {
	ctx := context.Background()
	_, _ = setupJobsTestEnv(t)

	origClient := webhookClient
	defer func() { webhookClient = origClient }()
	delivered := 0
	webhookClient = &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			delivered++
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(strings.NewReader(`{"ok":true}`)),
				Header:     make(http.Header),
			}, nil
		}),
	}

	// 1. Simulate a crashed replica leaving a job in status="running" past its lease
	stale := &Job{
		Type:        "billing.close",
		Payload:     `{}`,
		Webhook:     "https://hooks.example.com/billing",
		Status:      "running",
		Attempts:    0,
		MaxAttempts: 3,
		RunAt:       time.Now().Add(-5 * time.Minute),
		CreatedBy:   "admin",
	}
	if err := jobRepo.Create(ctx, stale); err != nil {
		t.Fatalf("create stale running job: %v", err)
	}

	if err := deliverBatch(ctx); err != nil {
		t.Fatalf("deliverBatch failed: %v", err)
	}
	reclaimed, err := jobRepo.Find(ctx, stale.ID)
	if err != nil || reclaimed.Status != "pending" || reclaimed.Attempts != 1 {
		t.Fatalf("expected stale running job reclaimed to pending attempts=1, got %+v err=%v", reclaimed, err)
	}

	// 2. Schedule re-check idempotency: running runSchedules twice in the same minute spawns only 1 job
	past := time.Now().Add(-2 * time.Hour)
	sched := &Schedule{
		Name:      "hourly-sync",
		Cron:      "0 * * * *",
		Type:      "sync.hourly",
		Payload:   `{}`,
		Webhook:   "https://hooks.example.com/hourly",
		Enabled:   true,
		CreatedAt: past,
	}
	if err := schedRepo.Create(ctx, sched); err != nil {
		t.Fatalf("create schedule: %v", err)
	}
	if err := runSchedules(ctx); err != nil {
		t.Fatalf("first runSchedules: %v", err)
	}
	if err := runSchedules(ctx); err != nil {
		t.Fatalf("second runSchedules: %v", err)
	}
	spawned, err := jobRepo.Count(ctx, func(q *gorm.DB) *gorm.DB {
		return q.Where("created_by = ?", "schedule:hourly-sync")
	})
	if err != nil || spawned != 1 {
		t.Fatalf("expected exactly 1 spawned job across duplicate scheduler ticks, got %d err=%v", spawned, err)
	}
}

func TestJobsSecurityHardeningAndDelayContract(t *testing.T) {
	key, router := setupJobsTestEnv(t)
	t.Setenv("PF_ACCEPT_SERVICE_TOKENS", "*")
	pfauth.Load()

	// 1. platformWebhook MUST reject external domains starting with "svc-" (preventing service token leak)
	if platformWebhook("https://svc-hook.example.com/cb") {
		t.Fatal("platformWebhook leaked true for external https://svc-hook.example.com!")
	}
	if !platformWebhook("http://svc-notify:8080/api/notify/send") {
		t.Fatal("platformWebhook should accept internal http://svc-notify:8080/api/notify/send")
	}

	// 2. Empty-auth console request MUST return 401 (no empty-auth superadmin!)
	wAnon := httptest.NewRecorder()
	router.ServeHTTP(wAnon, httptest.NewRequest(http.MethodGet, "/api/jobs/console", nil))
	if wAnon.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 on unauthenticated /api/jobs/console, got %d", wAnon.Code)
	}

	// 3. Service token with svc-jobs:enqueue can POST /api/jobs with delaySeconds
	now := time.Now()
	svcTok, _ := jwt.NewWithClaims(jwt.SigningMethodRS256, pfauth.Claims{
		TokenType: "service", Svc: "svc-plugin-x", Scopes: []string{"svc-jobs:enqueue"},
		RegisteredClaims: jwt.RegisteredClaims{Issuer: "pf-auth", ExpiresAt: jwt.NewNumericDate(now.Add(time.Hour))},
	}).SignedString(key)
	body, _ := json.Marshal(map[string]any{
		"type":         "delayed.ping",
		"webhook":      "https://hooks.example.com/ping",
		"delaySeconds": 120,
		"tenantId":     4,
	})
	req := httptest.NewRequest(http.MethodPost, "/api/jobs", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+svcTok)
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("POST /api/jobs with delaySeconds failed: %d %s", w.Code, w.Body.String())
	}

	// 4. Tenant admin isolation on schedules (tenant 1 admin cannot delete tenant 2 schedule)
	t1Admin := signJobsToken(t, key, "admin", 1)
	t2Admin := signJobsToken(t, key, "admin", 2)
	sBody, _ := json.Marshal(map[string]any{"name": "t2-cron", "cron": "0 * * * *", "type": "x", "webhook": "https://hooks.example.com/t2"})
	reqS := httptest.NewRequest(http.MethodPost, "/api/jobs/schedules", bytes.NewReader(sBody))
	reqS.Header.Set("Authorization", "Bearer "+t2Admin)
	reqS.Header.Set("Content-Type", "application/json")
	wS := httptest.NewRecorder()
	router.ServeHTTP(wS, reqS)
	if wS.Code != http.StatusOK {
		t.Fatalf("create schedule failed: %d %s", wS.Code, wS.Body.String())
	}
	var sOut struct {
		ID int64 `json:"id"`
	}
	_ = json.Unmarshal(wS.Body.Bytes(), &sOut)

	delReq := httptest.NewRequest(http.MethodDelete, "/api/jobs/schedules/"+strconv.FormatInt(sOut.ID, 10), nil)
	delReq.Header.Set("Authorization", "Bearer "+t1Admin)
	wDel := httptest.NewRecorder()
	router.ServeHTTP(wDel, delReq)
	if wDel.Code != http.StatusNotFound {
		t.Fatalf("expected 404 when tenant 1 admin deletes tenant 2 schedule, got %d", wDel.Code)
	}
}
