package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/platfarmai/sdk/go/pfauth"
	"github.com/platfarmai/sdk/go/pform"
)

func TestSelectProviderHTTPClientRouting(t *testing.T) {
	t.Setenv("PF_OUTBOUND_PROXY", "http://127.0.0.1:7897")

	// Domestic hosts in auto mode MUST bypass proxy
	_, viaCN := selectProviderHTTPClient("auto", "", "https://api.deepseek.com/v1")
	if viaCN != "auto->direct" {
		t.Fatalf("expected auto->direct for deepseek, got %s", viaCN)
	}

	// Overseas hosts in auto mode MUST route through PF_OUTBOUND_PROXY
	_, viaUS := selectProviderHTTPClient("auto", "", "https://api.anthropic.com")
	if viaUS != "auto->proxy" {
		t.Fatalf("expected auto->proxy for anthropic, got %s", viaUS)
	}

	// Explicit direct overrides PF_OUTBOUND_PROXY even for overseas URL
	_, viaForcedDirect := selectProviderHTTPClient("direct", "", "https://api.openai.com/v1")
	if viaForcedDirect != "direct" {
		t.Fatalf("expected direct, got %s", viaForcedDirect)
	}
}

func TestCliTasksTerminalTicketAndWSProxy(t *testing.T) {
	gin.SetMode(gin.TestMode)
	priv := setupAITestAuth(t)
	t.Setenv("PF_ACCEPT_SERVICE_TOKENS", "*")
	pfauth.Load()

	adminTok := signAITestJWT(t, priv, pfauth.Claims{
		TokenType: "access",
		UserId:    1,
		Username:  "admin",
		Role:      "admin",
	})
	svcTok := signAITestJWT(t, priv, pfauth.Claims{
		TokenType: "service",
		Svc:       "svc-cms",
		Scopes:    []string{"svc-ai:cli"},
	})

	// Mock ai-cli-worker HTTP + WebSocket server
	wsUp := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	mockWorker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v1/runners":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"runners": []map[string]any{
					{"id": "claude", "title": "Claude Code", "installed": true, "loggedIn": true, "ready": true},
				},
				"proxy": map[string]any{"configured": false},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/execute":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"outputText": `{"title":"CLI Article"}`,
				"outputJson": map[string]any{"title": "CLI Article"},
				"durationMs": 42,
			})
		case r.Method == http.MethodGet && r.URL.Path == "/v1/pty/ws":
			c, err := wsUp.Upgrade(w, r, nil)
			if err != nil {
				return
			}
			defer c.Close()
			_ = c.WriteMessage(websocket.TextMessage, []byte(`{"type":"output","data":"login-url: https://console.anthropic.com/oauth"}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer mockWorker.Close()

	t.Setenv("AI_CLI_WORKER_URL", mockWorker.URL)
	t.Setenv("AI_CLI_WORKER_TOKEN", "worker-test-tok")

	ormDB, err := pform.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	if err := runMigrations(ormDB); err != nil {
		t.Fatalf("migrate: %v", err)
	}

	r, _ := newRouter(ormDB)
	srv := httptest.NewServer(r)
	defer srv.Close()

	// 1. Submit CLI task using service token + Idempotency-Key
	subBody := []byte(`{"runner":"claude","prompt":"Write summary","idempotencyKey":"idem-cli-1"}`)
	req1, _ := http.NewRequest(http.MethodPost, srv.URL+"/api/ai/v1/cli/tasks", bytes.NewReader(subBody))
	req1.Header.Set("Authorization", "Bearer "+svcTok)
	req1.Header.Set("Content-Type", "application/json")
	resp1, err := http.DefaultClient.Do(req1)
	if err != nil || resp1.StatusCode != http.StatusAccepted {
		t.Fatalf("expected 202 Accepted, got %v err=%v", resp1, err)
	}
	var created struct {
		ID string `json:"id"`
	}
	_ = json.NewDecoder(resp1.Body).Decode(&created)
	resp1.Body.Close()

	// Duplicate submission returns deduplicated=true
	reqDup, _ := http.NewRequest(http.MethodPost, srv.URL+"/api/ai/v1/cli/tasks", bytes.NewReader(subBody))
	reqDup.Header.Set("Authorization", "Bearer "+svcTok)
	reqDup.Header.Set("Content-Type", "application/json")
	respDup, _ := http.DefaultClient.Do(reqDup)
	var dupOut map[string]any
	_ = json.NewDecoder(respDup.Body).Decode(&dupOut)
	respDup.Body.Close()
	if dupOut["deduplicated"] != true || dupOut["id"] != created.ID {
		t.Fatalf("expected deduplicated task %s, got %+v", created.ID, dupOut)
	}

	// Poll until done
	var taskStatus string
	for i := 0; i < 20; i++ {
		pollReq, _ := http.NewRequest(http.MethodGet, srv.URL+"/api/ai/v1/cli/tasks/"+created.ID, nil)
		pollReq.Header.Set("Authorization", "Bearer "+svcTok)
		pollResp, _ := http.DefaultClient.Do(pollReq)
		var detail map[string]any
		_ = json.NewDecoder(pollResp.Body).Decode(&detail)
		pollResp.Body.Close()
		taskStatus, _ = detail["status"].(string)
		if taskStatus == "done" {
			break
		}
		time.Sleep(30 * time.Millisecond)
	}
	if taskStatus != "done" {
		t.Fatalf("expected cli task status=done, got %q", taskStatus)
	}

	// 2. Mint 60s single-use terminal ticket and connect via WebSocket
	tktReq, _ := http.NewRequest(http.MethodPost, srv.URL+"/api/ai/admin/cli/terminal-ticket", bytes.NewReader([]byte(`{"preset":"claude"}`)))
	tktReq.Header.Set("Authorization", "Bearer "+adminTok)
	tktReq.Header.Set("Content-Type", "application/json")
	tktResp, err := http.DefaultClient.Do(tktReq)
	if err != nil || tktResp.StatusCode != http.StatusOK {
		t.Fatalf("mint terminal ticket failed: %v", err)
	}
	var tktOut struct {
		Ticket string `json:"ticket"`
	}
	_ = json.NewDecoder(tktResp.Body).Decode(&tktOut)
	tktResp.Body.Close()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/api/ai/admin/cli/terminal/ws?ticket=" + tktOut.Ticket
	wsConn, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatalf("dial terminal ws: %v", err)
	}
	_, msg, err := wsConn.ReadMessage()
	wsConn.Close()
	if err != nil || !strings.Contains(string(msg), "console.anthropic.com/oauth") {
		t.Fatalf("expected bridged PTY output, got %q err=%v", string(msg), err)
	}

	// Reusing the same ticket a second time MUST be rejected (single-use)
	if _, replayResp, rerr := websocket.DefaultDialer.Dial(wsURL, nil); rerr == nil {
		t.Fatalf("expected single-use ticket replay to fail, but succeeded")
	} else if replayResp != nil && replayResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 on replayed ticket, got %d", replayResp.StatusCode)
	}

	// 3. Security hardening checks: prefix bypass, task IDOR, CLI RCE guard, allowedTools, webhookUrl SSRF, tenantAdmin
	adminPrefixUserTok := signAITestJWT(t, priv, pfauth.Claims{
		TokenType: "access", UserId: 99, Username: "admin_hacker", Role: "user", TenantId: 2,
	})
	otherSvcTok := signAITestJWT(t, priv, pfauth.Claims{
		TokenType: "service", Svc: "svc-other", TenantId: 2, Scopes: []string{"svc-ai:cli"},
	})
	tenantAdminTok := signAITestJWT(t, priv, pfauth.Claims{
		TokenType: "access", UserId: 88, Username: "tadmin", Role: "admin", TenantId: 5,
	})

	// Regular user CANNOT submit CLI tasks
	uSubReq, _ := http.NewRequest(http.MethodPost, srv.URL+"/api/ai/v1/cli/tasks", bytes.NewReader([]byte(`{"runner":"claude","prompt":"whoami"}`)))
	uSubReq.Header.Set("Authorization", "Bearer "+adminPrefixUserTok)
	uSubReq.Header.Set("Content-Type", "application/json")
	uSubResp, _ := http.DefaultClient.Do(uSubReq)
	uSubResp.Body.Close()
	if uSubResp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 when regular user submits CLI task, got %d", uSubResp.StatusCode)
	}

	// "user:admin_hacker" MUST NOT see svc-cms's tasks via list or get (IDOR)
	listReq, _ := http.NewRequest(http.MethodGet, srv.URL+"/api/ai/v1/cli/tasks", nil)
	listReq.Header.Set("Authorization", "Bearer "+adminPrefixUserTok)
	listResp, _ := http.DefaultClient.Do(listReq)
	var listBody struct {
		Items []CliTask `json:"items"`
	}
	_ = json.NewDecoder(listResp.Body).Decode(&listBody)
	listResp.Body.Close()
	if len(listBody.Items) != 0 {
		t.Fatalf("user:admin_hacker bypassed caller scoping and saw %d tasks!", len(listBody.Items))
	}

	idorReq, _ := http.NewRequest(http.MethodGet, srv.URL+"/api/ai/v1/cli/tasks/"+created.ID, nil)
	idorReq.Header.Set("Authorization", "Bearer "+otherSvcTok)
	idorResp, _ := http.DefaultClient.Do(idorReq)
	idorResp.Body.Close()
	if idorResp.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 on cross-caller GET /v1/cli/tasks/:id IDOR, got %d", idorResp.StatusCode)
	}

	// Non-superadmin service token CANNOT request Bash in allowedTools or internal SSRF webhookUrl
	bashReq, _ := http.NewRequest(http.MethodPost, srv.URL+"/api/ai/v1/cli/tasks", bytes.NewReader([]byte(`{"runner":"claude","prompt":"ls","allowedTools":"Bash"}`)))
	bashReq.Header.Set("Authorization", "Bearer "+svcTok)
	bashReq.Header.Set("Content-Type", "application/json")
	bashResp, _ := http.DefaultClient.Do(bashReq)
	bashResp.Body.Close()
	if bashResp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for disallowed Bash tool on non-superadmin, got %d", bashResp.StatusCode)
	}

	ssrfReq, _ := http.NewRequest(http.MethodPost, srv.URL+"/api/ai/v1/cli/tasks", bytes.NewReader([]byte(`{"runner":"claude","prompt":"ls","webhookUrl":"http://169.254.169.254/latest/meta-data"}`)))
	ssrfReq.Header.Set("Authorization", "Bearer "+svcTok)
	ssrfReq.Header.Set("Content-Type", "application/json")
	ssrfResp, _ := http.DefaultClient.Do(ssrfReq)
	ssrfResp.Body.Close()
	if ssrfResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 on SSRF webhookUrl, got %d", ssrfResp.StatusCode)
	}

	// Tenant admin (tenantId > 0) CANNOT access /api/ai/admin/providers
	taReq, _ := http.NewRequest(http.MethodGet, srv.URL+"/api/ai/admin/providers", nil)
	taReq.Header.Set("Authorization", "Bearer "+tenantAdminTok)
	taResp, _ := http.DefaultClient.Do(taReq)
	taResp.Body.Close()
	if taResp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for tenant admin on global /api/ai/admin/*, got %d", taResp.StatusCode)
	}
}
