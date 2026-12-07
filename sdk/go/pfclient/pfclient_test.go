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

func TestConfigHelpersAndInvalidateToken(t *testing.T) {
	var tokenIssues int
	mux := http.NewServeMux()
	mux.HandleFunc("/auth/service-token", func(w http.ResponseWriter, r *http.Request) {
		tokenIssues++
		_ = json.NewEncoder(w).Encode(map[string]any{
			"accessToken": "tok-" + string(rune('0'+tokenIssues)),
			"expiresIn":   300,
		})
	})
	mux.HandleFunc("/api/config/watch", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("namespace") != "integrations" {
			t.Fatalf("unexpected namespace: %s", r.URL.Query().Get("namespace"))
		}
		_ = json.NewEncoder(w).Encode(ConfigWatchResponse{
			Changed: true,
			Version: 7,
			Configs: map[string]string{"cf_api_token": "secret-cf-token"},
		})
	})
	mux.HandleFunc("/api/config/items/integrations/cf_api_token", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPut && r.Method != http.MethodDelete {
			t.Fatalf("unexpected method: %s", r.Method)
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	})

	srv := httptest.NewServer(mux)
	defer srv.Close()

	cli := New(Config{GatewayURL: srv.URL, ClientID: "svc-domains", ClientSecret: "sec"})
	kv, ver, err := cli.ConfigNamespace(context.Background(), "integrations")
	if err != nil || ver != 7 || kv["cf_api_token"] != "secret-cf-token" {
		t.Fatalf("ConfigNamespace failed: kv=%v ver=%d err=%v", kv, ver, err)
	}
	if err := cli.ConfigUpsert(context.Background(), "integrations", "cf_api_token", ConfigUpsertRequest{
		Value: "new-sec", ValType: "secret", Encrypted: true,
	}); err != nil {
		t.Fatalf("ConfigUpsert failed: %v", err)
	}
	cli.InvalidateToken()
	if err := cli.ConfigDelete(context.Background(), "integrations", "cf_api_token"); err != nil {
		t.Fatalf("ConfigDelete failed: %v", err)
	}
	if tokenIssues != 2 {
		t.Fatalf("expected 2 token issues after InvalidateToken, got %d", tokenIssues)
	}
}

func TestExternalURLBlockedAndKongNegativeCache(t *testing.T) {
	var hits atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("/auth/service-token", func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]any{"accessToken": "svc-tok", "expiresIn": 300})
	})
	var rtHits atomic.Int32
	mux.HandleFunc("/api/realtime/", func(w http.ResponseWriter, r *http.Request) {
		rtHits.Add(1)
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"message":"no Route matched with those values"}`))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	cli := New(Config{GatewayURL: srv.URL, ClientID: "svc-desk", ClientSecret: "sec"})

	// 1. External or non-leading-slash URLs MUST fail immediately without minting tokens or sending HTTP requests
	for _, bad := range []string{
		"http://evil.example.com/steal",
		"https://evil.example.com/steal",
		"//evil.example.com/steal",
		"api/billing/wallet",
	} {
		err := cli.DoJSON(context.Background(), http.MethodGet, bad, nil, nil)
		if err != ErrExternalURLForbidden {
			t.Fatalf("DoJSON(%q) = %v, want ErrExternalURLForbidden", bad, err)
		}
	}
	if hits.Load() != 0 {
		t.Fatalf("expected 0 token mints when blocking external URLs, got %d", hits.Load())
	}

	// 2. Kong 404 negative cache on optional sibling plugin
	err := cli.RealtimePush(context.Background(), RealtimePushRequest{Event: "ping", Data: "x"})
	if err == nil || !isCapabilityUnavailableErr(err) {
		t.Fatalf("expected ErrCapabilityUnavailable on Kong 404, got %v", err)
	}
	if rtHits.Load() != 1 {
		t.Fatalf("expected 1 HTTP call before negative cache, got %d", rtHits.Load())
	}

	// Second call + IsCapabilityAvailable hit negative cache with 0 network I/O
	if cli.IsCapabilityAvailable(context.Background(), "/api/realtime") {
		t.Fatalf("expected IsCapabilityAvailable=false while cached")
	}
	if err2 := cli.RealtimePush(context.Background(), RealtimePushRequest{Event: "ping2"}); !isCapabilityUnavailableErr(err2) {
		t.Fatalf("expected cached ErrCapabilityUnavailable, got %v", err2)
	}
	if rtHits.Load() != 1 {
		t.Fatalf("expected 0 extra network calls while negative-cached, got %d total", rtHits.Load())
	}

	cli.ClearNegativeCache()
	if cli.IsCapabilityAvailable(context.Background(), "/api/realtime") {
		t.Fatalf("expected probe after ClearNegativeCache to detect Kong 404")
	}
	if rtHits.Load() != 2 {
		t.Fatalf("expected probe after ClearNegativeCache to hit gateway once, got %d", rtHits.Load())
	}
}

func isCapabilityUnavailableErr(err error) bool {
	return err != nil && (err == ErrCapabilityUnavailable || len(err.Error()) >= len(ErrCapabilityUnavailable.Error()) &&
		err.Error()[:len(ErrCapabilityUnavailable.Error())] == ErrCapabilityUnavailable.Error())
}

func TestWireContractsNotifyJobsConfigGetPayAndIdentities(t *testing.T) {
	var configAttempts atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("/auth/service-token", func(w http.ResponseWriter, r *http.Request) {
		n := configAttempts.Load()
		_ = json.NewEncoder(w).Encode(map[string]any{
			"accessToken": "tok-" + string(rune('A'+n)),
			"expiresIn":   300,
		})
	})
	mux.HandleFunc("/api/notify/send", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body["to"] != "ops@example.com" || body["recipient"] != "ops@example.com" {
			t.Fatalf("expected both to and recipient populated, got %+v", body)
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"id":1,"status":"pending"}`))
	})
	mux.HandleFunc("/api/jobs/enqueue", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body["runAt"] == nil || body["runAt"] == "" {
			t.Fatalf("expected runAt RFC3339 populated from DelaySeconds, got %+v", body)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"id": 88})
	})
	mux.HandleFunc("/api/config/compat/nacos/v1/cs/configs", func(w http.ResponseWriter, r *http.Request) {
		attempt := configAttempts.Add(1)
		if attempt == 1 {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		q := r.URL.Query()
		if q.Get("group") != "payments" || q.Get("namespace") != "payments" || q.Get("dataId") != "stripe_key" {
			t.Fatalf("unexpected query params: %s", r.URL.RawQuery)
		}
		if r.Header.Get("X-PF-User-Token") != "u-tok" {
			t.Fatalf("missing OBO header in ConfigGet: %q", r.Header.Get("X-PF-User-Token"))
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("sk_live_abc"))
	})
	mux.HandleFunc("/api/pay/v1/orders", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body["mchOrderNo"] != "ORD-100" || body["ifCode"] != "sandbox" {
			t.Fatalf("expected mchOrderNo and ifCode synced from BizOrderNo/Channel, got %+v", body)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"orderNo":    "PO20261207001",
			"mchOrderNo": "ORD-100",
			"ifCode":     "sandbox",
			"amount":     1990,
			"currency":   "USD",
			"state":      "WAITING",
			"payUrl":     "https://pay.local/checkout/PO20261207001",
		})
	})
	mux.HandleFunc("/api/pay/v1/orders/PO20261207001", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"orderNo":    "PO20261207001",
			"mchOrderNo": "ORD-100",
			"ifCode":     "sandbox",
			"amount":     1990,
			"state":      "SUCCESS",
		})
	})
	mux.HandleFunc("/api/pay/v1/refunds", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body["orderNo"] != "PO20261207001" || body["mchRefundNo"] != "REF-1" {
			t.Fatalf("unexpected refund payload: %+v", body)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"refundNo":    "RF20261207001",
			"orderNo":     "PO20261207001",
			"mchRefundNo": "REF-1",
			"ifCode":      "sandbox",
			"amount":      500,
			"currency":    "USD",
			"state":       "SUCCESS",
		})
	})
	mux.HandleFunc("/auth/identities", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"items": []map[string]any{
				{"provider": "github", "externalId": "gh_42", "userId": 7},
				{"provider": "siwe", "externalId": "0xabc", "userId": 7},
			},
		})
	})

	srv := httptest.NewServer(mux)
	defer srv.Close()

	cli := New(Config{GatewayURL: srv.URL, ClientID: "svc-sub", ClientSecret: "sec"})
	ctx := WithUserToken(context.Background(), "u-tok")

	if err := cli.NotifySend(ctx, NotifyRequest{
		Channel: "email", Recipient: "ops@example.com", Subject: "Hi", Body: "Hello",
	}); err != nil {
		t.Fatalf("NotifySend failed: %v", err)
	}

	jobID, err := cli.JobsEnqueue(ctx, JobEnqueueRequest{
		Type: "sync", Webhook: "http://svc-sub:8080/hook", DelaySeconds: 60,
	})
	if err != nil || jobID != 88 {
		t.Fatalf("JobsEnqueue failed: id=%d err=%v", jobID, err)
	}

	val, err := cli.ConfigGet(ctx, "payments", "stripe_key")
	if err != nil || val != "sk_live_abc" {
		t.Fatalf("ConfigGet failed: val=%q err=%v", val, err)
	}

	ord, err := cli.PayCreateOrder(ctx, PayCreateOrderRequest{
		BizOrderNo: "ORD-100", Channel: "sandbox", Amount: 1990, Subject: "Pro",
	})
	if err != nil || ord.OrderNo != "PO20261207001" || ord.State != "WAITING" || ord.Status != "WAITING" {
		t.Fatalf("PayCreateOrder failed: %+v err=%v", ord, err)
	}

	queried, err := cli.PayGetOrder(ctx, "PO20261207001")
	if err != nil || queried.State != "SUCCESS" || queried.Status != "SUCCESS" {
		t.Fatalf("PayGetOrder failed: %+v err=%v", queried, err)
	}

	ref, err := cli.PayRefundOrder(ctx, PayRefundRequest{
		OrderNo: "PO20261207001", MchRefundNo: "REF-1", Amount: 500, Reason: "partial",
	})
	if err != nil || ref.RefundNo != "RF20261207001" || ref.State != "SUCCESS" {
		t.Fatalf("PayRefundOrder failed: %+v err=%v", ref, err)
	}

	idents, err := cli.UserIdentities(ctx)
	if err != nil || len(idents) != 2 || idents[0].Provider != "github" || idents[1].ExternalID != "0xabc" {
		t.Fatalf("UserIdentities failed: %+v err=%v", idents, err)
	}
}
