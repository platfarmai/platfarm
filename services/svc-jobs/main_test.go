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
	if migCount != 3 {
		t.Fatalf("expected 3 applied migrations, got %d", migCount)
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

func TestJobsV02ChannelsPriorityPreemptionDedupeAndLocks(t *testing.T) {
	ctx := context.Background()
	key, router := setupJobsTestEnv(t)
	superTok := signJobsToken(t, key, "admin", 0)
	t1Admin := signJobsToken(t, key, "admin", 1)

	// 1. Multi-channel governance: superadmin creates dedicated channel; tenant admin cannot touch global default channel.
	chBody, _ := json.Marshal(map[string]any{
		"name":               "critical",
		"description":        "High-priority isolated channel",
		"maxConcurrency":     1,
		"rateLimitPerMin":    60,
		"defaultTimeoutSec":  20,
		"defaultMaxAttempts": 3,
		"backoffStrategy":    "linear",
		"baseBackoffSec":     30,
	})
	reqCh := httptest.NewRequest(http.MethodPost, "/api/jobs/channels", bytes.NewReader(chBody))
	reqCh.Header.Set("Authorization", "Bearer "+superTok)
	reqCh.Header.Set("Content-Type", "application/json")
	wCh := httptest.NewRecorder()
	router.ServeHTTP(wCh, reqCh)
	if wCh.Code != http.StatusOK {
		t.Fatalf("create critical channel failed: %d %s", wCh.Code, wCh.Body.String())
	}

	// Tenant admin MUST be blocked from pausing global "default" channel
	pauseDefault := httptest.NewRequest(http.MethodPatch, "/api/jobs/channels/default", strings.NewReader(`{"paused":true}`))
	pauseDefault.Header.Set("Authorization", "Bearer "+t1Admin)
	pauseDefault.Header.Set("Content-Type", "application/json")
	wPD := httptest.NewRecorder()
	router.ServeHTTP(wPD, pauseDefault)
	if wPD.Code != http.StatusForbidden {
		t.Fatalf("tenant admin must get 403 modifying global default channel, got %d", wPD.Code)
	}

	// 2. Custom header sanitization blocks Authorization & X-PF-* smuggling
	badHdrBody, _ := json.Marshal(map[string]any{
		"type":    "bad.hdr",
		"webhook": "https://hooks.example.com/h",
		"headers": map[string]string{"X-PF-User-Token": "spoof"},
	})
	reqBadHdr := httptest.NewRequest(http.MethodPost, "/api/jobs", bytes.NewReader(badHdrBody))
	reqBadHdr.Header.Set("Authorization", "Bearer "+superTok)
	reqBadHdr.Header.Set("Content-Type", "application/json")
	wBadHdr := httptest.NewRecorder()
	router.ServeHTTP(wBadHdr, reqBadHdr)
	if wBadHdr.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for reserved X-PF- header, got %d", wBadHdr.Code)
	}

	// 3. DedupeKey idempotency: second enqueue with same dedupeKey returns same job ID + deduplicated=true
	enq := func(payload map[string]any) (int64, bool) {
		b, _ := json.Marshal(payload)
		req := httptest.NewRequest(http.MethodPost, "/api/jobs", bytes.NewReader(b))
		req.Header.Set("Authorization", "Bearer "+superTok)
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("enqueue failed: %d %s", w.Code, w.Body.String())
		}
		var out struct {
			ID           int64 `json:"id"`
			Deduplicated bool  `json:"deduplicated"`
		}
		_ = json.Unmarshal(w.Body.Bytes(), &out)
		return out.ID, out.Deduplicated
	}
	id1, dup1 := enq(map[string]any{"type": "sync.order", "channel": "default", "dedupeKey": "order-99", "webhook": "https://hooks.example.com/d"})
	id2, dup2 := enq(map[string]any{"type": "sync.order", "channel": "default", "dedupeKey": "order-99", "webhook": "https://hooks.example.com/d"})
	if dup1 || !dup2 || id1 != id2 {
		t.Fatalf("dedupeKey failed: id1=%d dup1=%v id2=%d dup2=%v", id1, dup1, id2, dup2)
	}

	// 4. ConcurrencyKey single-flight: two jobs with same concurrencyKey cannot be claimed simultaneously
	c1, _ := enq(map[string]any{"type": "sync.sku", "channel": "default", "concurrencyKey": "sku:fc27", "priority": 80, "webhook": "https://hooks.example.com/c1"})
	c2, _ := enq(map[string]any{"type": "sync.sku", "channel": "default", "concurrencyKey": "sku:fc27", "priority": 70, "webhook": "https://hooks.example.com/c2"})
	claimed, err := claimNextJobs(ctx, 10)
	if err != nil {
		t.Fatalf("claimNextJobs failed: %v", err)
	}
	claimedIDs := map[int64]bool{}
	for _, cj := range claimed {
		claimedIDs[cj.job.ID] = true
	}
	if !claimedIDs[c1] || claimedIDs[c2] {
		t.Fatalf("concurrencyKey mutual exclusion violated: claimed=%v (want c1=%d without c2=%d)", claimedIDs, c1, c2)
	}

	// 5. Cooperative Preemption on full channel (critical maxConcurrency=1):
	//    Low-priority preemptible job running locally gets preempted when high-priority job waits.
	lowID, _ := enq(map[string]any{
		"type": "batch.export", "channel": "critical", "priority": 10, "preemptible": true,
		"webhook": "https://hooks.example.com/low",
	})
	origClient := webhookClient
	defer func() { webhookClient = origClient }()

	startedLow := make(chan struct{})
	preemptDone := make(chan struct{})
	webhookClient = &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if strings.HasSuffix(req.URL.Path, "/low") {
				close(startedLow)
				<-req.Context().Done()
				return nil, req.Context().Err()
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(strings.NewReader(`{"ok":true}`)),
				Header:     make(http.Header),
			}, nil
		}),
	}
	// Claim & start low-priority job asynchronously
	t.Setenv("JOBS_CHANNELS", "critical")
	critClaimed, err := claimNextJobs(ctx, 1)
	if err != nil || len(critClaimed) != 1 || critClaimed[0].job.ID != lowID {
		t.Fatalf("expected lowID=%d claimed on critical, got %+v err=%v", lowID, critClaimed, err)
	}
	go func() {
		executeClaimedJob(ctx, critClaimed[0].job, critClaimed[0].runID)
		close(preemptDone)
	}()
	<-startedLow

	// Enqueue high-priority P95 job on same full channel (maxConcurrency=1)
	highID, _ := enq(map[string]any{
		"type": "payment.notify", "channel": "critical", "priority": 95,
		"webhook": "https://hooks.example.com/high",
	})
	// Next claim cycle detects full channel + higher priority waiting -> signals local preemption!
	if _, err := claimNextJobs(ctx, 2); err != nil {
		t.Fatalf("preemption claimNextJobs: %v", err)
	}
	select {
	case <-preemptDone:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for preempted low-priority job to yield")
	}

	lowAfter, _ := jobRepo.Find(ctx, lowID)
	if lowAfter == nil || lowAfter.Status != "pending" || lowAfter.Attempts != 0 {
		t.Fatalf("preempted job must return to pending with attempts=0, got %+v", lowAfter)
	}

	// Next delivery batch runs highID first (P95 > P10)
	if err := deliverBatch(ctx); err != nil {
		t.Fatalf("deliverBatch after preemption: %v", err)
	}
	highAfter, _ := jobRepo.Find(ctx, highID)
	if highAfter == nil || highAfter.Status != "done" {
		t.Fatalf("expected high-priority job done, got %+v", highAfter)
	}

	// Check job_runs recorded preempted attempt for lowID and done attempt for highID
	var lowRuns []JobRun
	_ = ormDB.Where("job_id = ?", lowID).Find(&lowRuns).Error
	if len(lowRuns) == 0 || lowRuns[0].Status != "preempted" {
		t.Fatalf("expected preempted job_run for lowID, got %+v", lowRuns)
	}
}

func TestJobsV02AsyncCallbackDLQAndEnhancedCron(t *testing.T) {
	ctx := context.Background()
	key, router := setupJobsTestEnv(t)
	superTok := signJobsToken(t, key, "admin", 0)

	// 1. Long-running Callback Mode: requires internal platform webhook + callbackMode=true -> /heartbeat -> /complete
	origClient := webhookClient
	defer func() { webhookClient = origClient }()
	var gotLeaseHeader string
	webhookClient = &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			gotLeaseHeader = req.Header.Get("X-PF-Job-Lease-Token")
			return &http.Response{
				StatusCode: http.StatusAccepted,
				Body:       io.NopCloser(strings.NewReader(`{"accepted":true}`)),
				Header:     make(http.Header),
			}, nil
		}),
	}

	// External webhook MUST reject callbackMode=true (400)
	badCBBody, _ := json.Marshal(map[string]any{
		"type":         "video.transcode",
		"webhook":      "https://hooks.example.com/async",
		"callbackMode": true,
	})
	reqBadCB := httptest.NewRequest(http.MethodPost, "/api/jobs", bytes.NewReader(badCBBody))
	reqBadCB.Header.Set("Authorization", "Bearer "+superTok)
	reqBadCB.Header.Set("Content-Type", "application/json")
	wBadCB := httptest.NewRecorder()
	router.ServeHTTP(wBadCB, reqBadCB)
	if wBadCB.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for external callbackMode=true, got %d: %s", wBadCB.Code, wBadCB.Body.String())
	}

	// External webhook returning 202 with callbackMode=false MUST complete as done (v0.1 compat)
	compatBody, _ := json.Marshal(map[string]any{
		"type":    "v01.compat202",
		"webhook": "https://hooks.example.com/accept202",
	})
	reqCompat := httptest.NewRequest(http.MethodPost, "/api/jobs", bytes.NewReader(compatBody))
	reqCompat.Header.Set("Authorization", "Bearer "+superTok)
	reqCompat.Header.Set("Content-Type", "application/json")
	wCompat := httptest.NewRecorder()
	router.ServeHTTP(wCompat, reqCompat)
	var compatOut struct{ ID int64 `json:"id"` }
	_ = json.Unmarshal(wCompat.Body.Bytes(), &compatOut)
	if err := deliverBatch(ctx); err != nil {
		t.Fatalf("deliverBatch compat 202: %v", err)
	}
	compatJob, _ := jobRepo.Find(ctx, compatOut.ID)
	if compatJob == nil || compatJob.Status != "done" || gotLeaseHeader != "" {
		t.Fatalf("expected external 202 without callbackMode to be done without lease header, got job=%+v hdr=%q", compatJob, gotLeaseHeader)
	}

	// Internal platform webhook with callbackMode=true stays running & receives X-PF-Job-Lease-Token
	enqBody, _ := json.Marshal(map[string]any{
		"type":         "video.transcode",
		"webhook":      "http://svc-demo:8080/api/demo/async",
		"callbackMode": true,
	})
	reqEnq := httptest.NewRequest(http.MethodPost, "/api/jobs", bytes.NewReader(enqBody))
	reqEnq.Header.Set("Authorization", "Bearer "+superTok)
	reqEnq.Header.Set("Content-Type", "application/json")
	wEnq := httptest.NewRecorder()
	router.ServeHTTP(wEnq, reqEnq)
	if wEnq.Code != http.StatusOK {
		t.Fatalf("internal callbackMode enqueue failed: %d %s", wEnq.Code, wEnq.Body.String())
	}
	var enqOut struct{ ID int64 `json:"id"` }
	_ = json.Unmarshal(wEnq.Body.Bytes(), &enqOut)

	if err := deliverBatch(ctx); err != nil {
		t.Fatalf("deliverBatch callback mode: %v", err)
	}
	runningJob, _ := jobRepo.Find(ctx, enqOut.ID)
	if runningJob == nil || runningJob.Status != "running" || runningJob.LeaseToken == "" || gotLeaseHeader != runningJob.LeaseToken {
		t.Fatalf("expected 202 callback job to remain running with matching leaseToken, got %+v hdr=%q", runningJob, gotLeaseHeader)
	}

	// Wrong leaseToken must be rejected with 409
	wBadTok := httptest.NewRecorder()
	reqBadTok := httptest.NewRequest(http.MethodPost, "/api/jobs/"+strconv.FormatInt(enqOut.ID, 10)+"/complete", strings.NewReader(`{"leaseToken":"wrong"}`))
	reqBadTok.Header.Set("Authorization", "Bearer "+superTok)
	reqBadTok.Header.Set("Content-Type", "application/json")
	router.ServeHTTP(wBadTok, reqBadTok)
	if wBadTok.Code != http.StatusConflict {
		t.Fatalf("expected 409 for stale leaseToken, got %d", wBadTok.Code)
	}

	// Valid heartbeat extends lease
	hbBody, _ := json.Marshal(map[string]any{"leaseToken": runningJob.LeaseToken, "extendSeconds": 180})
	wHB := httptest.NewRecorder()
	reqHB := httptest.NewRequest(http.MethodPost, "/api/jobs/"+strconv.FormatInt(enqOut.ID, 10)+"/heartbeat", bytes.NewReader(hbBody))
	reqHB.Header.Set("Authorization", "Bearer "+superTok)
	reqHB.Header.Set("Content-Type", "application/json")
	router.ServeHTTP(wHB, reqHB)
	if wHB.Code != http.StatusOK || !strings.Contains(wHB.Body.String(), `"ok":true`) {
		t.Fatalf("heartbeat failed: %d %s", wHB.Code, wHB.Body.String())
	}

	// Valid complete marks job done
	cmpBody, _ := json.Marshal(map[string]any{"leaseToken": runningJob.LeaseToken, "result": "encoded.mp4"})
	wCmp := httptest.NewRecorder()
	reqCmp := httptest.NewRequest(http.MethodPost, "/api/jobs/"+strconv.FormatInt(enqOut.ID, 10)+"/complete", bytes.NewReader(cmpBody))
	reqCmp.Header.Set("Authorization", "Bearer "+superTok)
	reqCmp.Header.Set("Content-Type", "application/json")
	router.ServeHTTP(wCmp, reqCmp)
	if wCmp.Code != http.StatusOK {
		t.Fatalf("complete failed: %d %s", wCmp.Code, wCmp.Body.String())
	}
	doneJob, _ := jobRepo.Find(ctx, enqOut.ID)
	if doneJob == nil || doneJob.Status != "done" {
		t.Fatalf("expected completed job status=done, got %+v", doneJob)
	}

	// 2. DLQ batch replay API
	deadJob := &Job{
		Type: "dead.task", Channel: "default", Priority: 50, Webhook: "https://hooks.example.com/dead",
		Status: "dead", Attempts: 5, MaxAttempts: 5, RunAt: time.Now(), LastError: "500",
	}
	_ = jobRepo.Create(ctx, deadJob)
	wDLQ := httptest.NewRecorder()
	reqDLQ := httptest.NewRequest(http.MethodPost, "/api/jobs/dlq/replay", strings.NewReader(`{"channel":"default"}`))
	reqDLQ.Header.Set("Authorization", "Bearer "+superTok)
	reqDLQ.Header.Set("Content-Type", "application/json")
	router.ServeHTTP(wDLQ, reqDLQ)
	if wDLQ.Code != http.StatusOK || !strings.Contains(wDLQ.Body.String(), `"replayed":1`) {
		t.Fatalf("DLQ replay failed: %d %s", wDLQ.Code, wDLQ.Body.String())
	}

	// 3. Enhanced Cron: timezone + misfire=skip + overlap=skip + manual trigger
	past := time.Now().Add(-2 * time.Hour)
	scSkip := &Schedule{
		Name: "misfire-skip-cron", Cron: "0 * * * *", Type: "cron.skip", Channel: "default",
		Timezone: "Asia/Shanghai", MisfirePolicy: "skip", OverlapPolicy: "skip",
		Webhook: "https://hooks.example.com/cron", Enabled: true, CreatedAt: past,
	}
	_ = schedRepo.Create(ctx, scSkip)
	if err := runSchedules(ctx); err != nil {
		t.Fatalf("runSchedules misfire=skip failed: %v", err)
	}
	cntSkip, _ := jobRepo.Count(ctx, func(q *gorm.DB) *gorm.DB { return q.Where("schedule_id = ?", scSkip.ID) })
	if cntSkip != 0 {
		t.Fatalf("misfire=skip should skip stale missed run, spawned %d jobs", cntSkip)
	}

	// Manual trigger spawns 1 job immediately
	wTrig := httptest.NewRecorder()
	reqTrig := httptest.NewRequest(http.MethodPost, "/api/jobs/schedules/"+strconv.FormatInt(scSkip.ID, 10)+"/trigger", nil)
	reqTrig.Header.Set("Authorization", "Bearer "+superTok)
	router.ServeHTTP(wTrig, reqTrig)
	if wTrig.Code != http.StatusOK {
		t.Fatalf("manual schedule trigger failed: %d %s", wTrig.Code, wTrig.Body.String())
	}

	// Worker heartbeat & stats endpoint
	upsertWorkerHeartbeat(ctx, "online")
	wW := httptest.NewRecorder()
	reqW := httptest.NewRequest(http.MethodGet, "/api/jobs/workers", nil)
	reqW.Header.Set("Authorization", "Bearer "+superTok)
	router.ServeHTTP(wW, reqW)
	if wW.Code != http.StatusOK || !strings.Contains(wW.Body.String(), currentWorkerID()) {
		t.Fatalf("GET /api/jobs/workers missing current worker: %d %s", wW.Code, wW.Body.String())
	}

	wSt := httptest.NewRecorder()
	reqSt := httptest.NewRequest(http.MethodGet, "/api/jobs/stats", nil)
	reqSt.Header.Set("Authorization", "Bearer "+superTok)
	router.ServeHTTP(wSt, reqSt)
	if wSt.Code != http.StatusOK || !strings.Contains(wSt.Body.String(), `"onlineWorkers":1`) {
		t.Fatalf("GET /api/jobs/stats unexpected: %d %s", wSt.Code, wSt.Body.String())
	}
}

func TestJobsV02SecurityEdgeCasesAndR2Fixes(t *testing.T) {
	ctx := context.Background()
	key, router := setupJobsTestEnv(t)
	superTok := signJobsToken(t, key, "admin", 0)
	t1Admin := signJobsToken(t, key, "admin", 1)
	t2Admin := signJobsToken(t, key, "admin", 2)

	// 1. Tenant channel isolation: tenant 1 creates "t1-fast"; tenant 2 cannot enqueue into it or overwrite it
	chBody, _ := json.Marshal(map[string]any{"name": "t1-fast", "maxConcurrency": 4})
	reqCh1 := httptest.NewRequest(http.MethodPost, "/api/jobs/channels", bytes.NewReader(chBody))
	reqCh1.Header.Set("Authorization", "Bearer "+t1Admin)
	reqCh1.Header.Set("Content-Type", "application/json")
	wCh1 := httptest.NewRecorder()
	router.ServeHTTP(wCh1, reqCh1)
	if wCh1.Code != http.StatusOK {
		t.Fatalf("tenant 1 create channel failed: %d %s", wCh1.Code, wCh1.Body.String())
	}

	reqCh2 := httptest.NewRequest(http.MethodPost, "/api/jobs/channels", bytes.NewReader(chBody))
	reqCh2.Header.Set("Authorization", "Bearer "+t2Admin)
	reqCh2.Header.Set("Content-Type", "application/json")
	wCh2 := httptest.NewRecorder()
	router.ServeHTTP(wCh2, reqCh2)
	if wCh2.Code != http.StatusForbidden {
		t.Fatalf("tenant 2 overwriting tenant 1 channel MUST be 403, got %d: %s", wCh2.Code, wCh2.Body.String())
	}

	enqCross, _ := json.Marshal(map[string]any{"type": "x", "channel": "t1-fast", "webhook": "https://hooks.example.com/x"})
	reqCross := httptest.NewRequest(http.MethodPost, "/api/jobs", bytes.NewReader(enqCross))
	reqCross.Header.Set("Authorization", "Bearer "+t2Admin)
	reqCross.Header.Set("Content-Type", "application/json")
	wCross := httptest.NewRecorder()
	router.ServeHTTP(wCross, reqCross)
	if wCross.Code != http.StatusForbidden {
		t.Fatalf("tenant 2 enqueue into tenant 1 channel MUST be 403, got %d: %s", wCross.Code, wCross.Body.String())
	}

	// 2. Tenant admin MUST NOT access global worker node topology
	reqW := httptest.NewRequest(http.MethodGet, "/api/jobs/workers", nil)
	reqW.Header.Set("Authorization", "Bearer "+t1Admin)
	wW := httptest.NewRecorder()
	router.ServeHTTP(wW, reqW)
	if wW.Code != http.StatusForbidden {
		t.Fatalf("tenant admin GET /api/jobs/workers MUST be 403, got %d", wW.Code)
	}

	// 3. Explicit priority=0 must be preserved (not coerced to 50)
	p0Body, _ := json.Marshal(map[string]any{"type": "low.p0", "priority": 0, "webhook": "https://hooks.example.com/p0"})
	reqP0 := httptest.NewRequest(http.MethodPost, "/api/jobs", bytes.NewReader(p0Body))
	reqP0.Header.Set("Authorization", "Bearer "+superTok)
	reqP0.Header.Set("Content-Type", "application/json")
	wP0 := httptest.NewRecorder()
	router.ServeHTTP(wP0, reqP0)
	if wP0.Code != http.StatusOK {
		t.Fatalf("enqueue priority=0 failed: %d %s", wP0.Code, wP0.Body.String())
	}
	var p0Out struct{ ID int64 `json:"id"` }
	_ = json.Unmarshal(wP0.Body.Bytes(), &p0Out)
	p0Job, _ := jobRepo.Find(ctx, p0Out.ID)
	if p0Job == nil || p0Job.Priority != 0 {
		t.Fatalf("expected priority=0 preserved, got %+v", p0Job)
	}

	// 4. Console retry MUST refuse done/running jobs (not re-execute already finished jobs)
	doneJob := &Job{Type: "already.done", Channel: "default", Status: "done", Webhook: "https://hooks.example.com/done", RunAt: time.Now()}
	_ = jobRepo.Create(ctx, doneJob)
	retryDone, _ := json.Marshal(map[string]any{"id": doneJob.ID})
	reqRD := httptest.NewRequest(http.MethodPost, "/api/jobs/console/retry", bytes.NewReader(retryDone))
	reqRD.Header.Set("Authorization", "Bearer "+superTok)
	reqRD.Header.Set("Content-Type", "application/json")
	reqRD.Header.Set(pfinertia.HeaderInertia, "true")
	wRD := httptest.NewRecorder()
	router.ServeHTTP(wRD, reqRD)
	afterDone, _ := jobRepo.Find(ctx, doneJob.ID)
	if afterDone == nil || afterDone.Status != "done" {
		t.Fatalf("console retry must NOT mutate done job, got %+v", afterDone)
	}

	// 5. DLQ replay row-by-row skips dedupeKey conflict without aborting other dead jobs
	_ = jobRepo.Create(ctx, &Job{Type: "dlq.live", Channel: "default", Status: "pending", DedupeKey: "dup-1", Webhook: "https://hooks.example.com/a", RunAt: time.Now()})
	deadDup := &Job{Type: "dlq.dup", Channel: "default", Status: "dead", DedupeKey: "dup-1", Webhook: "https://hooks.example.com/b", RunAt: time.Now()}
	deadOK := &Job{Type: "dlq.ok", Channel: "default", Status: "dead", DedupeKey: "dup-2", Webhook: "https://hooks.example.com/c", RunAt: time.Now()}
	_ = jobRepo.Create(ctx, deadDup)
	_ = jobRepo.Create(ctx, deadOK)

	wDLQ := httptest.NewRecorder()
	reqDLQ := httptest.NewRequest(http.MethodPost, "/api/jobs/dlq/replay", strings.NewReader(`{"channel":"default"}`))
	reqDLQ.Header.Set("Authorization", "Bearer "+superTok)
	reqDLQ.Header.Set("Content-Type", "application/json")
	router.ServeHTTP(wDLQ, reqDLQ)
	if wDLQ.Code != http.StatusOK || !strings.Contains(wDLQ.Body.String(), `"replayed":1`) || !strings.Contains(wDLQ.Body.String(), `"skipped":1`) {
		t.Fatalf("DLQ conflict-safe replay unexpected: %d %s", wDLQ.Code, wDLQ.Body.String())
	}
	okAfter, _ := jobRepo.Find(ctx, deadOK.ID)
	dupAfter, _ := jobRepo.Find(ctx, deadDup.ID)
	if okAfter.Status != "pending" || dupAfter.Status != "dead" {
		t.Fatalf("expected deadOK=pending and deadDup=dead, got ok=%s dup=%s", okAfter.Status, dupAfter.Status)
	}

	// 6. Expired lease MUST return 409 on /heartbeat and /complete
	expiredAt := time.Now().Add(-1 * time.Minute)
	expJob := &Job{
		Type: "expired.cb", Channel: "default", Status: "running",
		Webhook: "http://svc-demo:8080/api/demo/cb", CallbackMode: true,
		LeaseToken: "tok-exp", LeaseUntil: &expiredAt, RunAt: expiredAt,
	}
	_ = jobRepo.Create(ctx, expJob)
	wExpHB := httptest.NewRecorder()
	reqExpHB := httptest.NewRequest(http.MethodPost, "/api/jobs/"+strconv.FormatInt(expJob.ID, 10)+"/heartbeat", strings.NewReader(`{"leaseToken":"tok-exp"}`))
	reqExpHB.Header.Set("Authorization", "Bearer "+superTok)
	reqExpHB.Header.Set("Content-Type", "application/json")
	router.ServeHTTP(wExpHB, reqExpHB)
	if wExpHB.Code != http.StatusConflict {
		t.Fatalf("expired lease heartbeat MUST return 409, got %d: %s", wExpHB.Code, wExpHB.Body.String())
	}

	// 7. overlap=replace terminally cancels running job + impossible cron rejected
	badCron, _ := json.Marshal(map[string]any{"name": "feb30", "cron": "0 0 30 2 *", "type": "x", "webhook": "https://hooks.example.com/x"})
	reqBadCron := httptest.NewRequest(http.MethodPost, "/api/jobs/schedules", bytes.NewReader(badCron))
	reqBadCron.Header.Set("Authorization", "Bearer "+superTok)
	reqBadCron.Header.Set("Content-Type", "application/json")
	wBadCron := httptest.NewRecorder()
	router.ServeHTTP(wBadCron, reqBadCron)
	if wBadCron.Code != http.StatusBadRequest {
		t.Fatalf("impossible cron 0 0 30 2 * MUST return 400, got %d", wBadCron.Code)
	}

	repSched := &Schedule{
		Name: "rep-sched", Cron: "0 * * * *", Type: "rep.job", Channel: "default",
		Timezone: "Asia/Shanghai", OverlapPolicy: "replace", Webhook: "https://hooks.example.com/rep", Enabled: true,
	}
	_ = schedRepo.Create(ctx, repSched)
	oldRun := &Job{
		Type: "rep.job", Channel: "default", Status: "running", ScheduleID: repSched.ID,
		Webhook: "https://hooks.example.com/rep", LeaseToken: "tok-rep", RunAt: time.Now().Add(time.Minute),
	}
	_ = jobRepo.Create(ctx, oldRun)
	wTrig := httptest.NewRecorder()
	reqTrig := httptest.NewRequest(http.MethodPost, "/api/jobs/schedules/"+strconv.FormatInt(repSched.ID, 10)+"/trigger", nil)
	reqTrig.Header.Set("Authorization", "Bearer "+superTok)
	router.ServeHTTP(wTrig, reqTrig)
	if wTrig.Code != http.StatusOK {
		t.Fatalf("overlap=replace manual trigger failed: %d %s", wTrig.Code, wTrig.Body.String())
	}
	oldAfter, _ := jobRepo.Find(ctx, oldRun.ID)
	if oldAfter == nil || oldAfter.Status != "canceled" {
		t.Fatalf("overlap=replace must terminally cancel old running job, got %+v", oldAfter)
	}
}

func TestJobsV02R3HardeningPreemptionPoolFullAntiSquatAndNoHOL(t *testing.T) {
	ctx := context.Background()
	key, router := setupJobsTestEnv(t)
	superTok := signJobsToken(t, key, "admin", 0)
	t1Admin := signJobsToken(t, key, "admin", 1)

	// 1. Implicit platform channel auto-registers as tenant_id=0 -> tenant 1 cannot squat or pause it
	enqEmail, _ := json.Marshal(map[string]any{"type": "mail.send", "channel": "email", "webhook": "https://hooks.example.com/mail"})
	reqEmail := httptest.NewRequest(http.MethodPost, "/api/jobs", bytes.NewReader(enqEmail))
	reqEmail.Header.Set("Authorization", "Bearer "+superTok)
	reqEmail.Header.Set("Content-Type", "application/json")
	wEmail := httptest.NewRecorder()
	router.ServeHTTP(wEmail, reqEmail)
	if wEmail.Code != http.StatusOK {
		t.Fatalf("superadmin enqueue implicit channel failed: %d %s", wEmail.Code, wEmail.Body.String())
	}
	squatBody, _ := json.Marshal(map[string]any{"name": "email", "maxConcurrency": 1, "paused": true})
	reqSquat := httptest.NewRequest(http.MethodPost, "/api/jobs/channels", bytes.NewReader(squatBody))
	reqSquat.Header.Set("Authorization", "Bearer "+t1Admin)
	reqSquat.Header.Set("Content-Type", "application/json")
	wSquat := httptest.NewRecorder()
	router.ServeHTTP(wSquat, reqSquat)
	if wSquat.Code != http.StatusForbidden {
		t.Fatalf("tenant 1 squatting platform implicit channel MUST be 403, got %d: %s", wSquat.Code, wSquat.Body.String())
	}

	// 2. Deleting a channel still referenced by jobs MUST return 409 Conflict
	reqDelUsed := httptest.NewRequest(http.MethodDelete, "/api/jobs/channels/email", nil)
	reqDelUsed.Header.Set("Authorization", "Bearer "+superTok)
	wDelUsed := httptest.NewRecorder()
	router.ServeHTTP(wDelUsed, reqDelUsed)
	if wDelUsed.Code != http.StatusConflict {
		t.Fatalf("deleting channel with existing jobs MUST return 409, got %d: %s", wDelUsed.Code, wDelUsed.Body.String())
	}

	// 3. Updating a paused channel without specifying paused MUST preserve paused=true
	pausedTrue := true
	createPaused, _ := json.Marshal(map[string]any{"name": "maint", "maxConcurrency": 4, "paused": pausedTrue})
	reqCP := httptest.NewRequest(http.MethodPost, "/api/jobs/channels", bytes.NewReader(createPaused))
	reqCP.Header.Set("Authorization", "Bearer "+superTok)
	reqCP.Header.Set("Content-Type", "application/json")
	wCP := httptest.NewRecorder()
	router.ServeHTTP(wCP, reqCP)
	if wCP.Code != http.StatusOK {
		t.Fatalf("create paused channel failed: %d %s", wCP.Code, wCP.Body.String())
	}
	// Save via POST without paused field (same as Console edit form)
	editNoPaused, _ := json.Marshal(map[string]any{"name": "maint", "maxConcurrency": 12, "description": "updated"})
	reqEdit := httptest.NewRequest(http.MethodPost, "/api/jobs/channels", bytes.NewReader(editNoPaused))
	reqEdit.Header.Set("Authorization", "Bearer "+superTok)
	reqEdit.Header.Set("Content-Type", "application/json")
	wEdit := httptest.NewRecorder()
	router.ServeHTTP(wEdit, reqEdit)
	if wEdit.Code != http.StatusOK {
		t.Fatalf("edit channel failed: %d %s", wEdit.Code, wEdit.Body.String())
	}
	var maintCh JobChannel
	if err := ormDB.Where("name = ?", "maint").First(&maintCh).Error; err != nil || !maintCh.Paused || maintCh.MaxConcurrency != 12 {
		t.Fatalf("editing paused channel without paused field MUST preserve paused=true, got %+v err=%v", maintCh, err)
	}

	// 4. Service token with svc-jobs:enqueue MUST NOT access /api/jobs/workers (superadmin only)
	now := time.Now()
	svcTok, _ := jwt.NewWithClaims(jwt.SigningMethodRS256, pfauth.Claims{
		TokenType: "service", Svc: "svc-users", Scopes: []string{"svc-jobs:enqueue"}, TenantId: 0,
		RegisteredClaims: jwt.RegisteredClaims{Issuer: "pf-auth", ExpiresAt: jwt.NewNumericDate(now.Add(time.Hour))},
	}).SignedString(key)
	reqSvcW := httptest.NewRequest(http.MethodGet, "/api/jobs/workers", nil)
	reqSvcW.Header.Set("Authorization", "Bearer "+svcTok)
	wSvcW := httptest.NewRecorder()
	router.ServeHTTP(wSvcW, reqSvcW)
	if wSvcW.Code != http.StatusForbidden {
		t.Fatalf("service token GET /api/jobs/workers MUST be 403, got %d", wSvcW.Code)
	}

	// 5. Head-of-line blocking immunity: 60 pending P90 jobs on busy concurrency_key MUST NOT block P10 runnable job
	_ = ormDB.Where("1 = 1").Delete(&Job{}).Error
	_ = jobRepo.Create(ctx, &Job{
		Type: "hot.running", Channel: "default", Status: "running", ConcurrencyKey: "hot-key",
		Priority: 90, Webhook: "https://hooks.example.com/hot", LeaseToken: "tok-hot",
		LeaseUntil: func() *time.Time { tm := time.Now().Add(time.Minute); return &tm }(),
		RunAt:      time.Now().Add(time.Minute),
	})
	for i := 0; i < 60; i++ {
		_ = jobRepo.Create(ctx, &Job{
			Type: "hot.queued", Channel: "default", Status: "pending", ConcurrencyKey: "hot-key",
			Priority: 90, Webhook: "https://hooks.example.com/hot", RunAt: time.Now().Add(-time.Second),
		})
	}
	freeJob := &Job{
		Type: "free.runnable", Channel: "default", Status: "pending",
		Priority: 10, Webhook: "https://hooks.example.com/free", RunAt: time.Now().Add(-time.Second),
	}
	_ = jobRepo.Create(ctx, freeJob)
	claimed, err := claimNextJobs(ctx, 1)
	if err != nil || len(claimed) != 1 || claimed[0].job.ID != freeJob.ID {
		t.Fatalf("SQL NOT EXISTS must skip 60 blocked concurrency_key rows and claim freeJob=%d, got %+v err=%v", freeJob.ID, claimed, err)
	}

	// 6. Pool-full preemption via dispatchBatch (JOBS_WORKER_CONCURRENCY=1)
	_ = ormDB.Where("1 = 1").Delete(&Job{}).Error
	t.Setenv("JOBS_WORKER_CONCURRENCY", "1")
	t.Setenv("JOBS_CHANNELS", "default")
	origClient := webhookClient
	defer func() { webhookClient = origClient }()

	lowStarted := make(chan struct{})
	highRan := make(chan struct{})
	webhookClient = &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if strings.HasSuffix(req.URL.Path, "/pool-low") {
				close(lowStarted)
				<-req.Context().Done()
				return nil, req.Context().Err()
			}
			if strings.HasSuffix(req.URL.Path, "/pool-high") {
				close(highRan)
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(strings.NewReader(`{"ok":true}`)),
				Header:     make(http.Header),
			}, nil
		}),
	}
	lowJob := &Job{
		Type: "pool.low", Channel: "default", Status: "pending", Priority: 10, Preemptible: true,
		Webhook: "https://hooks.example.com/pool-low", RunAt: time.Now().Add(-time.Second),
	}
	_ = jobRepo.Create(ctx, lowJob)
	if err := dispatchBatch(ctx, ctx); err != nil {
		t.Fatalf("dispatchBatch low: %v", err)
	}
	<-lowStarted
	if activeCount.Load() != 1 {
		t.Fatalf("expected activeCount=1 synchronously, got %d", activeCount.Load())
	}

	highJob := &Job{
		Type: "pool.high", Channel: "default", Status: "pending", Priority: 99,
		Webhook: "https://hooks.example.com/pool-high", RunAt: time.Now().Add(-time.Second),
	}
	_ = jobRepo.Create(ctx, highJob)

	// Pool is completely full (freeSlots == 0), yet dispatchBatch MUST still trigger local preemption!
	if err := dispatchBatch(ctx, ctx); err != nil {
		t.Fatalf("dispatchBatch pool-full preemption: %v", err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for activeCount.Load() > 0 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if activeCount.Load() != 0 {
		t.Fatalf("preempted low job did not release local pool slot")
	}
	if err := dispatchBatch(ctx, ctx); err != nil {
		t.Fatalf("dispatchBatch high: %v", err)
	}
	select {
	case <-highRan:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for high-priority job after pool-full preemption")
	}
	inFlightWG.Wait()

	// 7. Callback 2xx MUST NOT shrink a longer lease already extended by /heartbeat
	_ = ormDB.Where("1 = 1").Delete(&Job{}).Error
	cbJob := &Job{
		Type: "long.cb", Channel: "default", Status: "pending", CallbackMode: true,
		Webhook: "http://svc-demo:8080/api/demo/long", RunAt: time.Now().Add(-time.Second),
	}
	_ = jobRepo.Create(ctx, cbJob)
	var longLeaseTarget time.Time
	webhookClient = &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			tok := req.Header.Get("X-PF-Job-Lease-Token")
			hbReq := httptest.NewRequest(http.MethodPost, "/api/jobs/"+strconv.FormatInt(cbJob.ID, 10)+"/heartbeat",
				strings.NewReader(`{"leaseToken":"`+tok+`","extendSeconds":1800}`))
			hbReq.Header.Set("Authorization", "Bearer "+superTok)
			hbReq.Header.Set("Content-Type", "application/json")
			wHB := httptest.NewRecorder()
			router.ServeHTTP(wHB, hbReq)
			if wHB.Code != http.StatusOK {
				t.Errorf("early heartbeat failed: %d %s", wHB.Code, wHB.Body.String())
			}
			longLeaseTarget = time.Now().Add(25 * time.Minute)
			return &http.Response{
				StatusCode: http.StatusAccepted,
				Body:       io.NopCloser(strings.NewReader(`{"accepted":true}`)),
				Header:     make(http.Header),
			}, nil
		}),
	}
	if err := deliverBatch(ctx); err != nil {
		t.Fatalf("deliverBatch long callback: %v", err)
	}
	cbAfter, _ := jobRepo.Find(ctx, cbJob.ID)
	if cbAfter == nil || cbAfter.LeaseUntil == nil || cbAfter.LeaseUntil.Before(longLeaseTarget) {
		t.Fatalf("callback 2xx MUST NOT shrink lease already extended by /heartbeat: got %+v", cbAfter)
	}

	// 8. Shorter/out-of-order /heartbeat MUST NOT shrink existing longer lease
	shortHB := httptest.NewRequest(http.MethodPost, "/api/jobs/"+strconv.FormatInt(cbJob.ID, 10)+"/heartbeat",
		strings.NewReader(`{"leaseToken":"`+cbAfter.LeaseToken+`","extendSeconds":60}`))
	shortHB.Header.Set("Authorization", "Bearer "+superTok)
	shortHB.Header.Set("Content-Type", "application/json")
	wShortHB := httptest.NewRecorder()
	router.ServeHTTP(wShortHB, shortHB)
	if wShortHB.Code != http.StatusOK {
		t.Fatalf("short heartbeat failed: %d %s", wShortHB.Code, wShortHB.Body.String())
	}
	cbAfterShort, _ := jobRepo.Find(ctx, cbJob.ID)
	if cbAfterShort == nil || cbAfterShort.LeaseUntil == nil || cbAfterShort.LeaseUntil.Before(longLeaseTarget) {
		t.Fatalf("shorter /heartbeat MUST NOT shrink existing longer lease: got %+v", cbAfterShort)
	}

	// 9. Reverse squatting immunity:
	//    (a) Tenant 1 cannot create a generic/unprefixed channel name like "billing" (must use t1-*)
	revSquat, _ := json.Marshal(map[string]any{"name": "billing", "maxConcurrency": 1, "paused": true})
	reqRev := httptest.NewRequest(http.MethodPost, "/api/jobs/channels", bytes.NewReader(revSquat))
	reqRev.Header.Set("Authorization", "Bearer "+t1Admin)
	reqRev.Header.Set("Content-Type", "application/json")
	wRev := httptest.NewRecorder()
	router.ServeHTTP(wRev, reqRev)
	if wRev.Code != http.StatusForbidden {
		t.Fatalf("tenant 1 creating unprefixed channel 'billing' MUST be 403, got %d: %s", wRev.Code, wRev.Body.String())
	}
	//    (b) Even if tenant 1 owns "t1-priv", platform superadmin enqueueing for tenant 0 into "t1-priv" is rejected (403)
	t1Priv, _ := json.Marshal(map[string]any{"name": "t1-priv", "maxConcurrency": 2, "paused": true})
	reqT1P := httptest.NewRequest(http.MethodPost, "/api/jobs/channels", bytes.NewReader(t1Priv))
	reqT1P.Header.Set("Authorization", "Bearer "+t1Admin)
	reqT1P.Header.Set("Content-Type", "application/json")
	wT1P := httptest.NewRecorder()
	router.ServeHTTP(wT1P, reqT1P)
	if wT1P.Code != http.StatusOK {
		t.Fatalf("tenant 1 create t1-priv failed: %d %s", wT1P.Code, wT1P.Body.String())
	}
	enqIntoT1, _ := json.Marshal(map[string]any{"type": "plat.job", "channel": "t1-priv", "webhook": "https://hooks.example.com/plat"})
	reqPlatT1 := httptest.NewRequest(http.MethodPost, "/api/jobs", bytes.NewReader(enqIntoT1))
	reqPlatT1.Header.Set("Authorization", "Bearer "+superTok)
	reqPlatT1.Header.Set("Content-Type", "application/json")
	wPlatT1 := httptest.NewRecorder()
	router.ServeHTTP(wPlatT1, reqPlatT1)
	if wPlatT1.Code != http.StatusForbidden {
		t.Fatalf("platform tenant-0 enqueue into tenant-1 private channel MUST be 403, got %d: %s", wPlatT1.Code, wPlatT1.Body.String())
	}

	// 10. Local pool-full preemption MUST ignore handed-off callback-mode jobs (not occupying local slot)
	//     and preempt the actually running in-memory local job instead.
	_ = ormDB.Where("1 = 1").Delete(&Job{}).Error
	cbHandedOff := &Job{
		Type: "cb.handedoff", Channel: "default", Status: "running", Priority: 5,
		Preemptible: true, CallbackMode: true, LeaseOwner: currentWorkerID(),
		LeaseToken: "tok-cb-handed", LeaseUntil: func() *time.Time { tm := time.Now().Add(10 * time.Minute); return &tm }(),
		RunAt: time.Now().Add(10 * time.Minute), Webhook: "http://svc-demo:8080/api/demo/cb",
	}
	_ = jobRepo.Create(ctx, cbHandedOff)

	slotStarted := make(chan struct{})
	urgentRan := make(chan struct{})
	webhookClient = &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if strings.HasSuffix(req.URL.Path, "/slot-low") {
				close(slotStarted)
				<-req.Context().Done()
				return nil, req.Context().Err()
			}
			if strings.HasSuffix(req.URL.Path, "/slot-urgent") {
				close(urgentRan)
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(strings.NewReader(`{"ok":true}`)),
				Header:     make(http.Header),
			}, nil
		}),
	}
	slotLow := &Job{
		Type: "slot.low", Channel: "default", Status: "pending", Priority: 10, Preemptible: true,
		Webhook: "https://hooks.example.com/slot-low", RunAt: time.Now().Add(-time.Second),
	}
	_ = jobRepo.Create(ctx, slotLow)
	if err := dispatchBatch(ctx, ctx); err != nil {
		t.Fatalf("dispatchBatch slotLow: %v", err)
	}
	<-slotStarted

	slotUrgent := &Job{
		Type: "slot.urgent", Channel: "default", Status: "pending", Priority: 99,
		Webhook: "https://hooks.example.com/slot-urgent", RunAt: time.Now().Add(-time.Second),
	}
	_ = jobRepo.Create(ctx, slotUrgent)

	if err := dispatchBatch(ctx, ctx); err != nil {
		t.Fatalf("dispatchBatch with handed-off callback + full pool: %v", err)
	}
	// Handed-off P5 callback job MUST NOT have been touched, while slotLow P10 MUST yield!
	deadline = time.Now().Add(3 * time.Second)
	for activeCount.Load() > 0 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	cbCheck, _ := jobRepo.Find(ctx, cbHandedOff.ID)
	if cbCheck == nil || cbCheck.PreemptRequestedAt != nil {
		t.Fatalf("handed-off callback job must NOT be selected as local pool-full victim: %+v", cbCheck)
	}
	if err := dispatchBatch(ctx, ctx); err != nil {
		t.Fatalf("dispatchBatch slotUrgent: %v", err)
	}
	select {
	case <-urgentRan:
	case <-time.After(3 * time.Second):
		t.Fatal("urgent job failed to run because handed-off callback blocked local pool preemption")
	}
	inFlightWG.Wait()

	// 11. In-flight callbackMode=true job in activeJobs MUST NEVER be picked by local pool-full preemption
	//     (prevents TOCTOU where callback hands off 2xx before DB update and gets spuriously preempted).
	_ = ormDB.Where("1 = 1").Delete(&Job{}).Error
	t.Setenv("JOBS_WORKER_CONCURRENCY", "1")
	cbInFlightStarted := make(chan struct{})
	cbInFlightRelease := make(chan struct{})
	webhookClient = &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if strings.HasSuffix(req.URL.Path, "/cb-inflight") {
				close(cbInFlightStarted)
				<-cbInFlightRelease
				return &http.Response{
					StatusCode: http.StatusAccepted,
					Body:       io.NopCloser(strings.NewReader(`{"accepted":true}`)),
					Header:     make(http.Header),
				}, nil
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(strings.NewReader(`{"ok":true}`)),
				Header:     make(http.Header),
			}, nil
		}),
	}
	cbInFlight := &Job{
		Type: "cb.inflight", Channel: "default", Status: "pending", Priority: 5,
		Preemptible: true, CallbackMode: true,
		Webhook: "http://svc-demo:8080/api/demo/cb-inflight", RunAt: time.Now().Add(-time.Second),
	}
	_ = jobRepo.Create(ctx, cbInFlight)
	if err := dispatchBatch(ctx, ctx); err != nil {
		t.Fatalf("dispatchBatch cbInFlight: %v", err)
	}
	<-cbInFlightStarted

	_ = jobRepo.Create(ctx, &Job{
		Type: "cb.waiter", Channel: "default", Status: "pending", Priority: 99,
		Webhook: "https://hooks.example.com/w", RunAt: time.Now().Add(-time.Second),
	})
	if err := dispatchBatch(ctx, ctx); err != nil {
		t.Fatalf("dispatchBatch while cbInFlight active: %v", err)
	}
	close(cbInFlightRelease)
	inFlightWG.Wait()
	cbInFlightAfter, _ := jobRepo.Find(ctx, cbInFlight.ID)
	if cbInFlightAfter == nil || cbInFlightAfter.Status != "running" || cbInFlightAfter.PreemptRequestedAt != nil {
		t.Fatalf("in-flight callbackMode job MUST NOT be marked preempted by local pool-full preemption: %+v", cbInFlightAfter)
	}
}
