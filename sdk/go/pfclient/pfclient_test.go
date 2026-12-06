package pfclient

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

func TestTokenCachingAutoRefreshAndOBOHeaders(t *testing.T) {
	var tokenMints atomic.Int32
	var billingCalls atomic.Int32

	mux := http.NewServeMux()
	mux.HandleFunc("/auth/service-token", func(w http.ResponseWriter, r *http.Request) {
		n := tokenMints.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"accessToken": "svc-tok-" + string(rune('0'+n)),
			"tokenType":   "service",
			"expiresIn":   300,
		})
	})
	mux.HandleFunc("/api/billing/charge", func(w http.ResponseWriter, r *http.Request) {
		call := billingCalls.Add(1)
		// Simulate first token revoked/expired -> 401 -> pfclient should refresh once transparently!
		if call == 2 && r.Header.Get("Authorization") == "Bearer svc-tok-1" {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":"token revoked"}`))
			return
		}
		if r.Header.Get("X-Request-Id") != "req-99" || r.Header.Get("X-PF-User-Token") != "user-jwt-abc" {
			t.Errorf("missing propagated headers: req=%q obo=%q", r.Header.Get("X-Request-Id"), r.Header.Get("X-PF-User-Token"))
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"ok":       true,
			"tenantId": 7,
			"balance":  850,
			"entryId":  42,
		})
	})

	srv := httptest.NewServer(mux)
	defer srv.Close()

	cli := New(Config{
		GatewayURL:   srv.URL,
		ClientID:     "svc-sub",
		ClientSecret: "sec-123",
	})

	ctx := WithUserToken(WithRequestID(context.Background(), "req-99"), "Bearer user-jwt-abc")

	// Call 1: mints svc-tok-1 and caches it
	res1, err := cli.BillingCharge(ctx, LedgerMutationRequest{
		TenantID: 7, Amount: 150, Subject: "Pro Plan", IdempotencyKey: "idem-1",
	})
	if err != nil || res1.Balance != 850 {
		t.Fatalf("call 1 failed: res=%+v err=%v", res1, err)
	}
	if tokenMints.Load() != 1 {
		t.Fatalf("expected 1 token mint, got %d", tokenMints.Load())
	}

	// Call 2: hits simulated 401 on svc-tok-1 -> invalidates cache -> mints svc-tok-2 -> succeeds!
	res2, err := cli.BillingCharge(ctx, LedgerMutationRequest{
		TenantID: 7, Amount: 150, Subject: "Pro Plan", IdempotencyKey: "idem-2",
	})
	if err != nil || res2.EntryID != 42 {
		t.Fatalf("call 2 auto-retry failed: res=%+v err=%v", res2, err)
	}
	if tokenMints.Load() != 2 {
		t.Fatalf("expected 2 token mints after 401 retry, got %d", tokenMints.Load())
	}
}
