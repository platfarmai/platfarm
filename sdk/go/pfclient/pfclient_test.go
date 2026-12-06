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

func TestChainHelpers(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/auth/service-token", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"accessToken": "svc-tok-chain", "expiresIn": 300})
	})
	mux.HandleFunc("/api/chain/query/owner-of", func(w http.ResponseWriter, r *http.Request) {
		var in ChainOwnerRequest
		_ = json.NewDecoder(r.Body).Decode(&in)
		_ = json.NewEncoder(w).Encode(ChainOwnerResult{
			Chain:    in.Chain,
			Contract: in.Contract,
			TokenID:  in.TokenID,
			Owner:    "0x71C7656EC7ab88b098defB751B7401B5f6d8976F",
		})
	})
	mux.HandleFunc("/api/chain/query/resolve", func(w http.ResponseWriter, r *http.Request) {
		var in ChainResolveRequest
		_ = json.NewDecoder(r.Body).Decode(&in)
		_ = json.NewEncoder(w).Encode(ChainResolveResult{
			Name:     in.Name,
			Chain:    "ethereum",
			Address:  "0xd8dA6BF26964aF9D7eEd9e03E53415D37aA96045",
			Resolved: true,
		})
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	cli := New(Config{GatewayURL: srv.URL, ClientID: "svc-nftmail", ClientSecret: "sec"})
	own, err := cli.ChainOwnerOf(context.Background(), ChainOwnerRequest{
		Chain: "ethereum", Contract: "0xBC4CA0EdA7647A8aB7C2061c2E118A18a936f13D", TokenID: "8888",
	})
	if err != nil || own.Owner != "0x71C7656EC7ab88b098defB751B7401B5f6d8976F" {
		t.Fatalf("ChainOwnerOf failed: %+v err=%v", own, err)
	}
	res, err := cli.ChainResolveName(context.Background(), ChainResolveRequest{Name: "vitalik.eth"})
	if err != nil || !res.Resolved {
		t.Fatalf("ChainResolveName failed: %+v err=%v", res, err)
	}
}

func TestBillingHoldHelpers(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/auth/service-token", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"accessToken": "svc-tok-hold", "expiresIn": 300})
	})
	mux.HandleFunc("/api/billing/holds", func(w http.ResponseWriter, r *http.Request) {
		var in BillingCreateHoldRequest
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
			t.Fatalf("decode create hold: %v", err)
		}
		_ = json.NewEncoder(w).Encode(BillingHoldResult{
			OK:          true,
			Balance:     900,
			HeldBalance: in.Amount,
			Hold: BillingHold{
				ID:                  11,
				HoldNo:              "hld_test_001",
				TenantID:            in.TenantID,
				IdempotencyKey:      in.IdempotencyKey,
				Amount:              in.Amount,
				RemainingAmount:     in.Amount,
				Status:              "held",
				OnExpire:            "release",
				AllowPartialCapture: true,
				TargetTenantID:      in.TargetTenantID,
			},
		})
	})
	mux.HandleFunc("/api/billing/holds/hld_test_001/capture", func(w http.ResponseWriter, r *http.Request) {
		var in BillingCaptureHoldRequest
		_ = json.NewDecoder(r.Body).Decode(&in)
		amt := int64(100)
		if in.Amount != nil {
			amt = *in.Amount
		}
		_ = json.NewEncoder(w).Encode(BillingHoldResult{
			OK:          true,
			Balance:     963,
			HeldBalance: 0,
			Hold: BillingHold{
				ID:              11,
				HoldNo:          "hld_test_001",
				Amount:          100,
				CapturedAmount:  amt,
				ReleasedAmount:  100 - amt,
				RemainingAmount: 0,
				Status:          "captured",
			},
		})
	})
	mux.HandleFunc("/api/billing/holds/hld_test_001/release", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(BillingHoldResult{
			OK:          true,
			Balance:     1000,
			HeldBalance: 0,
			Hold: BillingHold{
				ID:              11,
				HoldNo:          "hld_test_001",
				Amount:          100,
				ReleasedAmount:  100,
				RemainingAmount: 0,
				Status:          "released",
			},
		})
	})
	mux.HandleFunc("/api/billing/holds/hld_test_001", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"hold": BillingHold{ID: 11, HoldNo: "hld_test_001", Status: "held", Amount: 100, RemainingAmount: 100},
		})
	})

	srv := httptest.NewServer(mux)
	defer srv.Close()

	cli := New(Config{GatewayURL: srv.URL, ClientID: "svc-escrow", ClientSecret: "sec"})

	created, err := cli.BillingCreateHold(context.Background(), BillingCreateHoldRequest{
		TenantID:       1,
		Amount:         100,
		IdempotencyKey: "hold-key-1",
		TargetTenantID: 2,
		Reason:         "escrow",
	})
	if err != nil || !created.OK || created.Hold.HoldNo != "hld_test_001" || created.HeldBalance != 100 {
		t.Fatalf("BillingCreateHold failed: %+v err=%v", created, err)
	}

	got, err := cli.BillingGetHold(context.Background(), created.Hold.HoldNo)
	if err != nil || got.ID != 11 {
		t.Fatalf("BillingGetHold failed: %+v err=%v", got, err)
	}

	capAmt := int64(37)
	captured, err := cli.BillingCaptureHold(context.Background(), created.Hold.HoldNo, BillingCaptureHoldRequest{
		Amount: &capAmt,
		Reason: "token metering",
	})
	if err != nil || captured.Hold.Status != "captured" || captured.Hold.CapturedAmount != 37 || captured.Hold.ReleasedAmount != 63 {
		t.Fatalf("BillingCaptureHold failed: %+v err=%v", captured, err)
	}

	released, err := cli.BillingReleaseHold(context.Background(), created.Hold.HoldNo, BillingReleaseHoldRequest{
		Reason: "order cancelled",
	})
	if err != nil || released.Hold.Status != "released" || released.Balance != 1000 {
		t.Fatalf("BillingReleaseHold failed: %+v err=%v", released, err)
	}
}
