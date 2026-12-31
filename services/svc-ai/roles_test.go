package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/platfarmai/sdk/go/pfauth"
	"github.com/platfarmai/sdk/go/pform"
	"gorm.io/gorm"
)

func openRoleTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := pform.Open(":memory:")
	if err != nil {
		t.Fatalf("pform.Open: %v", err)
	}
	if err := runMigrations(db); err != nil {
		t.Fatalf("runMigrations: %v", err)
	}
	return db
}

func TestNormalizeRoleAlias(t *testing.T) {
	cases := map[string]string{
		"role-fast":      RoleFast,
		"role:fast":      RoleFast,
		"ROLE:REASONING": RoleReasoning,
		" role-audit ":   RoleAudit,
		"role:audit":     RoleAudit,
	}
	for raw, want := range cases {
		got, ok := normalizeRoleAlias(raw)
		if !ok || got != want {
			t.Fatalf("normalizeRoleAlias(%q) = (%q, %v), want (%q, true)", raw, got, ok, want)
		}
	}
	if _, ok := normalizeRoleAlias("gpt-4o-mini"); ok {
		t.Fatal("gpt-4o-mini should not be treated as role alias")
	}
}

func TestResolveRouteChain_DBAliasesEnvAndDefaultFallback(t *testing.T) {
	ctx := context.Background()
	db := openRoleTestDB(t)

	provRepo := pform.NewRepo[Provider](db)
	aliasRepo := pform.NewRepo[ModelAlias](db)

	pOpenAI := &Provider{Name: "openai-primary", Kind: "openai", BaseURL: "https://api.openai.com/v1", APIKey: "sk-openai-secret-key", ProxyMode: "direct", Enabled: true}
	pDeepSeek := &Provider{Name: "deepseek-backup", Kind: "openai", BaseURL: "https://api.deepseek.com/v1", APIKey: "sk-deepseek-secret-key", ProxyMode: "direct", Enabled: true}
	pAnthropic := &Provider{Name: "anthropic-audit", Kind: "anthropic", BaseURL: "https://api.anthropic.com", APIKey: "sk-ant-secret-key", ProxyMode: "direct", Enabled: true}
	for _, p := range []*Provider{pOpenAI, pDeepSeek, pAnthropic} {
		if err := provRepo.Create(ctx, p); err != nil {
			t.Fatalf("create provider %s: %v", p.Name, err)
		}
	}

	// (a) DB ModelAlias rows for role-fast + role-fast-fallback + role-fast-2
	for _, a := range []*ModelAlias{
		{Alias: "role-fast", ProviderID: pOpenAI.ID, Model: "gpt-4o-mini", Enabled: true},
		{Alias: "role-fast-fallback", ProviderID: pDeepSeek.ID, Model: "deepseek-chat", Enabled: true},
		{Alias: "role-fast-2", ProviderID: pAnthropic.ID, Model: "claude-3-5-haiku", Enabled: true},
	} {
		if err := aliasRepo.Create(ctx, a); err != nil {
			t.Fatalf("create alias %s: %v", a.Alias, err)
		}
	}

	// Colon variant role:fast resolves identically to role-fast with full fallback chain
	chain, err := resolveRouteChain(ctx, db, "role:fast")
	if err != nil {
		t.Fatalf("resolveRouteChain(role:fast): %v", err)
	}
	if len(chain) != 3 {
		t.Fatalf("expected 3 routes in role-fast chain, got %d: %+v", len(chain), chain)
	}
	if chain[0].ProviderName != "openai-primary" || chain[0].Model != "gpt-4o-mini" {
		t.Fatalf("unexpected primary route: %+v", chain[0])
	}
	if chain[1].ProviderName != "deepseek-backup" || chain[1].Model != "deepseek-chat" {
		t.Fatalf("unexpected first fallback route: %+v", chain[1])
	}
	if chain[2].ProviderName != "anthropic-audit" || chain[2].Model != "claude-3-5-haiku" {
		t.Fatalf("unexpected second fallback route: %+v", chain[2])
	}

	// resolveRoute returns chain[0]
	primary, err := resolveRoute(ctx, db, "role-fast")
	if err != nil || primary.ProviderName != "openai-primary" || primary.Model != "gpt-4o-mini" {
		t.Fatalf("resolveRoute(role-fast) = %+v, err=%v", primary, err)
	}

	// (b) Env override comma-separated list for role-reasoning
	t.Setenv("AI_ROLE_REASONING_MODEL", "gpt-4o-mini,deepseek-chat,claude-3-7-sonnet")
	rChain, err := resolveRouteChain(ctx, db, "role:reasoning")
	if err != nil {
		t.Fatalf("resolveRouteChain(role:reasoning): %v", err)
	}
	if len(rChain) != 3 {
		t.Fatalf("expected 3 routes from AI_ROLE_REASONING_MODEL, got %d: %+v", len(rChain), rChain)
	}
	if rChain[0].ProviderName != "openai-primary" || rChain[0].Model != "gpt-4o-mini" {
		t.Fatalf("unexpected reasoning[0]: %+v", rChain[0])
	}
	if rChain[1].ProviderName != "deepseek-backup" || rChain[1].Model != "deepseek-chat" {
		t.Fatalf("unexpected reasoning[1]: %+v", rChain[1])
	}
	if rChain[2].ProviderName != "anthropic-audit" || rChain[2].Model != "claude-3-7-sonnet" {
		t.Fatalf("unexpected reasoning[2]: %+v", rChain[2])
	}

	// (c) Unconfigured role-audit falls back to first enabled provider (openai-primary)
	t.Setenv("AI_ROLE_AUDIT_MODEL", "")
	aChain, err := resolveRouteChain(ctx, db, "role-audit")
	if err != nil || len(aChain) != 1 {
		t.Fatalf("expected 1 default route for role-audit, got %d err=%v", len(aChain), err)
	}
	if aChain[0].ProviderName != "openai-primary" {
		t.Fatalf("expected first enabled provider openai-primary, got %+v", aChain[0])
	}
}

func TestProxyModel_AutomaticFallbackOn4295xxAndTransportError(t *testing.T) {
	gin.SetMode(gin.TestMode)
	priv := setupAITestAuth(t)
	t.Setenv("PF_ACCEPT_SERVICE_TOKENS", "*")
	pfauth.Load()

	var primaryMode atomic.Int32 // 429, 503, 400
	var primaryHits, fallbackHits atomic.Int32

	primarySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		primaryHits.Add(1)
		code := int(primaryMode.Load())
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		_, _ = w.Write([]byte(`{"error":{"message":"primary failed"}}`))
	}))
	defer primarySrv.Close()

	fallbackSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fallbackHits.Add(1)
		var req map[string]any
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"chatcmpl_fb","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"from-fallback:` + req["model"].(string) + `"},"finish_reason":"stop"}],"usage":{"prompt_tokens":5,"completion_tokens":7}}`))
	}))
	defer fallbackSrv.Close()

	db := openRoleTestDB(t)
	ctx := context.Background()
	provRepo := pform.NewRepo[Provider](db)
	aliasRepo := pform.NewRepo[ModelAlias](db)

	p1 := &Provider{Name: "primary-gw", Kind: "openai", BaseURL: primarySrv.URL, APIKey: "sk-primary-secret", ProxyMode: "direct", Enabled: true}
	p2 := &Provider{Name: "backup-gw", Kind: "openai", BaseURL: fallbackSrv.URL, APIKey: "sk-backup-secret", ProxyMode: "direct", Enabled: true}
	_ = provRepo.Create(ctx, p1)
	_ = provRepo.Create(ctx, p2)

	_ = aliasRepo.Create(ctx, &ModelAlias{Alias: "role-fast", ProviderID: p1.ID, Model: "fast-v1", Enabled: true})
	_ = aliasRepo.Create(ctx, &ModelAlias{Alias: "role-fast-fallback", ProviderID: p2.ID, Model: "fast-v2", Enabled: true})

	svcTok := signAITestJWT(t, priv, pfauth.Claims{TokenType: "service", Svc: "svc-autoearn", Scopes: []string{"svc-ai:call"}})
	r, _ := newRouter(db)

	callChat := func(model string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/api/ai/v1/chat/completions", bytes.NewBufferString(`{"model":"`+model+`","messages":[{"role":"user","content":"ping"}]}`))
		req.Header.Set("Authorization", "Bearer "+svcTok)
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		return w
	}

	// 1. Primary returns 429 -> automatically retries once on backup-gw and emits X-PF-AI-Fallback
	primaryMode.Store(http.StatusTooManyRequests)
	w := callChat("role:fast")
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200 after 429 fallback, got %d: %s", w.Code, w.Body.String())
	}
	if got := w.Header().Get("X-PF-AI-Fallback"); got != "backup-gw" {
		t.Fatalf("expected X-PF-AI-Fallback=backup-gw, got %q", got)
	}
	if !strings.Contains(w.Body.String(), "from-fallback:fast-v2") {
		t.Fatalf("expected fallback model response, got %s", w.Body.String())
	}

	// 2. Primary returns 503 -> automatically retries once on backup-gw
	primaryMode.Store(http.StatusServiceUnavailable)
	w = callChat("role-fast")
	if w.Code != http.StatusOK || w.Header().Get("X-PF-AI-Fallback") != "backup-gw" {
		t.Fatalf("expected 200 + X-PF-AI-Fallback on 503, got %d hdr=%q body=%s", w.Code, w.Header().Get("X-PF-AI-Fallback"), w.Body.String())
	}

	// 3. Primary returns 400 (non-retryable client error) -> MUST NOT retry on fallback
	beforeFB := fallbackHits.Load()
	primaryMode.Store(http.StatusBadRequest)
	w = callChat("role-fast")
	if w.Code != http.StatusBadRequest || w.Header().Get("X-PF-AI-Fallback") != "" {
		t.Fatalf("expected 400 without fallback, got %d hdr=%q", w.Code, w.Header().Get("X-PF-AI-Fallback"))
	}
	if fallbackHits.Load() != beforeFB {
		t.Fatalf("fallback must not be called on 400")
	}

	// 4. Primary transport error (closed server) -> automatically retries once on backup-gw
	deadSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	deadURL := deadSrv.URL
	deadSrv.Close()
	_ = provRepo.Updates(ctx, p1.ID, map[string]any{"base_url": deadURL})

	w = callChat("role-fast")
	if w.Code != http.StatusOK || w.Header().Get("X-PF-AI-Fallback") != "backup-gw" {
		t.Fatalf("expected 200 + X-PF-AI-Fallback on transport error, got %d hdr=%q body=%s", w.Code, w.Header().Get("X-PF-AI-Fallback"), w.Body.String())
	}
}

func TestGetRolesEndpoint_AuthAndNeverLeaksAPIKeys(t *testing.T) {
	gin.SetMode(gin.TestMode)
	priv := setupAITestAuth(t)
	t.Setenv("PF_ACCEPT_SERVICE_TOKENS", "*")
	pfauth.Load()

	db := openRoleTestDB(t)
	ctx := context.Background()
	provRepo := pform.NewRepo[Provider](db)
	aliasRepo := pform.NewRepo[ModelAlias](db)
	keyRepo := pform.NewRepo[VirtualKey](db)

	secret1 := "sk-super-secret-primary-999999"
	secret2 := "sk-super-secret-backup-888888"
	p1 := &Provider{Name: "openai-main", Kind: "openai", BaseURL: "https://api.openai.com/v1", APIKey: secret1, ProxyMode: "direct", Enabled: true}
	p2 := &Provider{Name: "deepseek-fb", Kind: "openai", BaseURL: "https://api.deepseek.com/v1", APIKey: secret2, ProxyMode: "direct", Enabled: true}
	_ = provRepo.Create(ctx, p1)
	_ = provRepo.Create(ctx, p2)

	_ = aliasRepo.Create(ctx, &ModelAlias{Alias: "role-fast", ProviderID: p1.ID, Model: "gpt-4o-mini", Enabled: true})
	_ = aliasRepo.Create(ctx, &ModelAlias{Alias: "role-fast-fallback", ProviderID: p2.ID, Model: "deepseek-chat", Enabled: true})
	t.Setenv("AI_ROLE_REASONING_MODEL", "o3-mini,deepseek-reasoner")
	t.Setenv("AI_ROLE_AUDIT_MODEL", "")

	plainKey := "pfk-test-roles-key-123456"
	_ = keyRepo.Create(ctx, &VirtualKey{Name: "autoearn-key", KeyHash: hashKey(plainKey), Enabled: true})

	r, _ := newRouter(db)

	// 1. Unauthenticated -> 401
	unauthW := httptest.NewRecorder()
	r.ServeHTTP(unauthW, httptest.NewRequest(http.MethodGet, "/api/ai/v1/roles", nil))
	if unauthW.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for unauthenticated /v1/roles, got %d", unauthW.Code)
	}

	// 2. Valid pfk-* key -> 200 and NEVER exposes any API key
	keyReq := httptest.NewRequest(http.MethodGet, "/api/ai/v1/roles", nil)
	keyReq.Header.Set("x-api-key", plainKey)
	keyW := httptest.NewRecorder()
	r.ServeHTTP(keyW, keyReq)
	if keyW.Code != http.StatusOK {
		t.Fatalf("expected 200 with pfk-* key, got %d: %s", keyW.Code, keyW.Body.String())
	}
	rawBody := keyW.Body.String()
	if strings.Contains(rawBody, secret1) || strings.Contains(rawBody, secret2) || strings.Contains(rawBody, "apiKey") || strings.Contains(rawBody, "api_key") {
		t.Fatalf("GET /v1/roles MUST NEVER expose API keys: %s", rawBody)
	}

	var parsed struct {
		Roles []roleStatusDTO `json:"roles"`
	}
	if err := json.Unmarshal(keyW.Body.Bytes(), &parsed); err != nil {
		t.Fatalf("unmarshal roles: %v", err)
	}
	if len(parsed.Roles) != 3 {
		t.Fatalf("expected 3 canonical roles, got %d: %+v", len(parsed.Roles), parsed.Roles)
	}
	byRole := map[string]roleStatusDTO{}
	for _, item := range parsed.Roles {
		byRole[item.Role] = item
	}
	if rf := byRole[RoleFast]; !rf.Configured || !rf.Available || rf.Provider != "openai-main" || rf.Model != "gpt-4o-mini" || rf.FallbackCount != 1 {
		t.Fatalf("unexpected role-fast status: %+v", rf)
	}
	if rr := byRole[RoleReasoning]; !rr.Configured || !rr.Available || rr.Provider != "openai-main" || rr.Model != "o3-mini" || rr.FallbackCount != 1 {
		t.Fatalf("unexpected role-reasoning status: %+v", rr)
	}
	if ra := byRole[RoleAudit]; ra.Configured || !ra.Available || ra.Provider != "openai-main" || ra.FallbackCount != 0 {
		t.Fatalf("unexpected role-audit status: %+v", ra)
	}

	// 3. Valid platform service JWT -> 200
	svcTok := signAITestJWT(t, priv, pfauth.Claims{TokenType: "service", Svc: "svc-autoearn", Scopes: []string{"svc-ai:call"}})
	svcReq := httptest.NewRequest(http.MethodGet, "/api/ai/v1/roles", nil)
	svcReq.Header.Set("Authorization", "Bearer "+svcTok)
	svcW := httptest.NewRecorder()
	r.ServeHTTP(svcW, svcReq)
	if svcW.Code != http.StatusOK {
		t.Fatalf("expected 200 with service JWT, got %d: %s", svcW.Code, svcW.Body.String())
	}
}
