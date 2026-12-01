package main

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"platfarm/svc-pay/channel"
)

func rateReviewFixture(t *testing.T) json.RawMessage {
	t.Helper()
	raw, _ := json.Marshal(samplePayload())
	var p channel.Applyment
	if err := json.Unmarshal(raw, &p); err != nil {
		t.Fatal(err)
	}
	p.Contact.Email = "test@example.com"
	p.Extra = map[string]string{"wx_qualification_type": "零售"}
	p.Images["storefront"], p.Images["interior"] = "104", "105"
	p.Activity.ID, p.Activity.DebitBps, p.Activity.CreditBps = "20191030111cff5b5e", 30, 38
	sealed, err := sealPayload(p)
	if err != nil {
		t.Fatal(err)
	}
	raw, err = json.Marshal(sealed)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestRateReview_ValidationAndSealedPayload(t *testing.T) {
	a := ApplymentRow{IfCode: "wxpay_partner", Payload: rateReviewFixture(t)}
	for _, tc := range []struct {
		name    string
		review  *applymentRateReview
		invalid bool
	}{
		{"missing", nil, true},
		{"no choice", &applymentRateReview{}, true},
		{"unknown choice", &applymentRateReview{Mode: "skip"}, true},
		{"standard", &applymentRateReview{Mode: "standard"}, false},
		{"standard with hidden activity", &applymentRateReview{Mode: "standard", ActivityID: "abc"}, true},
		{"missing id", &applymentRateReview{Mode: "activity", DebitBps: 30, CreditBps: 38}, true},
		{"missing credit", &applymentRateReview{Mode: "activity", ActivityID: "20191030111cff5b5e", DebitBps: 30}, true},
		{"outside range", &applymentRateReview{Mode: "activity", ActivityID: "20191030111cff5b5e", DebitBps: 19, CreditBps: 38}, true},
		{"activity", &applymentRateReview{Mode: "activity", ActivityID: "20191030111cff5b5e", DebitBps: 30, CreditBps: 38}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw, err := reviewedRatePayload(a, tc.review)
			if (err != nil) != tc.invalid {
				t.Fatalf("invalid=%v err=%v", tc.invalid, err)
			}
			if tc.invalid {
				return
			}
			var got, before channel.Applyment
			_ = json.Unmarshal(raw, &got)
			_ = json.Unmarshal(a.Payload, &before)
			if got.SettlementAccount != before.SettlementAccount || got.LegalPerson != before.LegalPerson {
				t.Fatal("rate review changed sealed identity/bank fields")
			}
			if strings.Contains(string(raw), "6225881234567890") {
				t.Fatal("plaintext account persisted")
			}
			if tc.review.Mode == "standard" {
				if got.Activity.ID != "" || got.Activity.DebitBps != 0 || got.Activity.CreditBps != 0 || got.Rates[0].FeeRateBps != 60 {
					t.Fatal("standard rate did not replace old activity")
				}
			} else if got.Activity.DebitBps != 30 || got.Activity.CreditBps != 38 || got.Rates[0].FeeRateBps != 38 {
				t.Fatal("activity rates not applied")
			}
		})
	}
}

func TestRateReview_ApprovalGateAndAtomicVersion(t *testing.T) {
	requireDB(t)
	fetchFile = stubFetchFile
	seedISVAndMerchant(t, "ISV-RATE-REVIEW", "M-RATE-REVIEW", "stub_channel")
	r := testRouter()
	res := call(t, r, "op", http.MethodPost, "/api/pay/admin/applyments", map[string]any{"mchNo": "M-RATE-REVIEW", "ifCode": "stub_channel", "payload": samplePayload()})
	mustCode(t, res, 200)
	id := res.Body["applyment"].(map[string]any)["applymentId"].(string)
	ctx := context.Background()
	raw := rateReviewFixture(t)
	// No wx provider is configured: approval can persist, but submission cannot contact a real channel.
	_, err := db.Exec(ctx, `UPDATE pay_applyment SET if_code='wxpay_partner', state='reviewing', payload=$2 WHERE applyment_id=$1`, id, raw)
	if err != nil {
		t.Fatal(err)
	}
	path := "/api/pay/admin/applyments/" + id + "/approve"
	token := paToken(t, r, "op", id)
	mustCode(t, call(t, r, "reviewer", http.MethodPost, path, nil), 400)
	mustCode(t, call(t, r, "reviewer", http.MethodPost, path, token), 400)
	token["rateReview"] = map[string]any{"mode": "activity", "activityId": "20191030111cff5b5e", "debitBps": 19, "creditBps": 30}
	mustCode(t, call(t, r, "reviewer", http.MethodPost, path, token), 400)
	token["rateReview"] = map[string]any{"mode": "standard", "debitBps": "bad"}
	mustCode(t, call(t, r, "reviewer", http.MethodPost, path, token), 400)
	a, _ := findApplyment(ctx, id)
	if a.State != "reviewing" || string(a.Payload) != string(raw) {
		// JSONB canonicalizes whitespace/order, compare decoded contents below.
		var before, after channel.Applyment
		_ = json.Unmarshal(raw, &before)
		_ = json.Unmarshal(a.Payload, &after)
		if a.State != "reviewing" || before.Activity != after.Activity {
			t.Fatal("failed approval changed state or pricing")
		}
	}
	token["rateReview"] = map[string]any{"mode": "standard"}
	mustCode(t, call(t, r, "op", http.MethodPost, path, token), 403)
	_, err = db.Exec(ctx, `UPDATE pay_applyment SET updated_at=updated_at+interval '1 second' WHERE applyment_id=$1`, id)
	if err != nil {
		t.Fatal(err)
	}
	mustCode(t, call(t, r, "reviewer", http.MethodPost, path, token), 409)
	a, _ = findApplyment(ctx, id)
	var still channel.Applyment
	_ = json.Unmarshal(a.Payload, &still)
	if still.Activity.ID == "" || a.State != "reviewing" {
		t.Fatal("stale approval changed pricing")
	}
	token = paToken(t, r, "op", id)
	token["rateReview"] = map[string]any{"mode": "activity", "activityId": "20191030111cff5b5e", "debitBps": 25, "creditBps": 35}
	res = call(t, r, "reviewer", http.MethodPost, path, token)
	mustCode(t, res, 200)
	a, _ = findApplyment(ctx, id)
	var stored channel.Applyment
	_ = json.Unmarshal(a.Payload, &stored)
	if a.State != "approved" || a.Reviewer != "reviewer" || stored.Activity.DebitBps != 25 || stored.Activity.CreditBps != 35 || stored.Rates[0].FeeRateBps != 35 {
		t.Fatal("approval did not atomically save selected rates")
	}
	// Replaying the previous approval must not replace the approved price.
	token["rateReview"] = map[string]any{"mode": "standard"}
	mustCode(t, call(t, r, "reviewer", http.MethodPost, path, token), 409)
}
