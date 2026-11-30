package main

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

// 商户单独的返佣费率（pay_merchant.rebate_rate_bps）：参加微信优惠费率活动的商户，
// 价差和服务商统一的返佣不同。它是服务商的收入，约束与服务商级的一样：不高于通道手续费率。

func rbSetMerchantRebate(t *testing.T, user, mchNo string, body map[string]any) resp {
	t.Helper()
	return call(t, testRouter(), user, http.MethodPut, "/api/pay/admin/merchants/"+mchNo+"/rebate", body)
}

func rbMerchantRebate(t *testing.T, mchNo string) *int {
	t.Helper()
	var v *int
	if err := db.QueryRow(context.Background(), `SELECT rebate_rate_bps FROM pay_merchant WHERE mch_no=$1`, mchNo).Scan(&v); err != nil {
		t.Fatal(err)
	}
	return v
}

func TestMerchantRebate_setClearAndConstraints(t *testing.T) {
	requireDB(t)
	ctx := context.Background()
	app, _ := seedStubMerchant(t, "ISV-MR1", "M-MR1", "A-MR1")
	mustCode(t, rbPutPassage(t, "op", app.AppID, "stub_channel", 60), 200)

	set := rbSetMerchantRebate(t, "op", "M-MR1", map[string]any{"rebateRateBps": 40})
	mustCode(t, set, 200)
	if set.Body["effectiveRebateBps"].(float64) != 40 {
		t.Fatalf("response: %v", set.Body)
	}
	if v := rbMerchantRebate(t, "M-MR1"); v == nil || *v != 40 {
		t.Fatalf("stored = %v", v)
	}
	// 管理端的商户列表带出它；没单独设置的商户是 null。
	seedISVAndMerchant(t, "ISV-MR1", "M-MR1X", "stub_channel")
	list := call(t, testRouter(), "op", http.MethodGet, "/api/pay/admin/merchants", nil)
	mustCode(t, list, 200)
	seen := map[string]any{}
	for _, it := range list.Body["items"].([]any) {
		m := it.(map[string]any)
		seen[m["mchNo"].(string)] = m["rebateRateBps"]
	}
	if seen["M-MR1"] != float64(40) || seen["M-MR1X"] != nil {
		t.Fatalf("merchant list rebateRateBps: %v", seen)
	}

	// 高于该商户通道的手续费率（60）：拒绝，原值不变，说明里点名商户和两个费率。
	over := rbSetMerchantRebate(t, "op", "M-MR1", map[string]any{"rebateRateBps": 61})
	mustCode(t, over, 409)
	msg, _ := over.Body["error"].(string)
	if over.Body["code"] != "rebate_exceeds_fee" || !strings.Contains(msg, "M-MR1") || !strings.Contains(msg, "0.61%") || !strings.Contains(msg, "0.60%") {
		t.Fatalf("message: %v", over.Body)
	}
	if v := rbMerchantRebate(t, "M-MR1"); v == nil || *v != 40 {
		t.Fatalf("被拒绝的修改改了库: %v", v)
	}
	// 参数不合法、没有角色、商户不存在。
	for name, body := range map[string]map[string]any{
		"超出 1000":     {"rebateRateBps": 1001},
		"负数":          {"rebateRateBps": -1},
		"什么都没给":       {},
		"两种都给":        {"rebateRateBps": 10, "inherit": true},
		"inherit 为假":  {"inherit": false},
	} {
		if got := rbSetMerchantRebate(t, "op", "M-MR1", body); got.Code != 400 {
			t.Errorf("%s: status %d, want 400: %v", name, got.Code, got.Body)
		}
	}
	mustCode(t, rbSetMerchantRebate(t, "nobody", "M-MR1", map[string]any{"rebateRateBps": 10}), 403)
	mustCode(t, rbSetMerchantRebate(t, "op", "M-NOPE", map[string]any{"rebateRateBps": 10}), 404)

	// 返佣是服务商的收入：服务商属于别的租户时，非平台管理员不能改。
	if _, err := db.Exec(ctx, `UPDATE pay_isv SET tenant_id=606 WHERE isv_no='ISV-MR1'`); err != nil {
		t.Fatal(err)
	}
	mustCode(t, rbSetMerchantRebate(t, "op", "M-MR1", map[string]any{"rebateRateBps": 10}), 403)
	mustCode(t, rbSetMerchantRebate(t, "admin", "M-MR1", map[string]any{"rebateRateBps": 10}), 200)
	if _, err := db.Exec(ctx, `UPDATE pay_isv SET tenant_id=0 WHERE isv_no='ISV-MR1'`); err != nil {
		t.Fatal(err)
	}

	// 不挂服务商的商户没有返佣可设。
	if _, err := db.Exec(ctx, `INSERT INTO pay_merchant (mch_no, mch_name, mch_type, isv_no) VALUES ('M-MR1N','M-MR1N',1,'')`); err != nil {
		t.Fatal(err)
	}
	mustCode(t, rbSetMerchantRebate(t, "op", "M-MR1N", map[string]any{"rebateRateBps": 10}), 400)

	// 改回跟随服务商（返佣 0）：库里变回 NULL。
	mustCode(t, rbSetMerchantRebate(t, "op", "M-MR1", map[string]any{"inherit": true}), 200)
	if v := rbMerchantRebate(t, "M-MR1"); v != nil {
		t.Fatalf("inherit 之后应是 NULL: %d", *v)
	}
}

// 服务商级的检查只看跟随服务商返佣的商户；有单独设置的商户有自己的约束。
func TestMerchantRebate_isvLevelChecksSkipMerchantsWithOwnRebate(t *testing.T) {
	requireDB(t)
	appA, _ := seedStubMerchant(t, "ISV-MR2", "M-MR2A", "A-MR2A")
	appB, _ := seedStubMerchant(t, "ISV-MR2", "M-MR2B", "A-MR2B")
	mustCode(t, rbPutPassage(t, "op", appA.AppID, "stub_channel", 60), 200)
	mustCode(t, rbPutPassage(t, "op", appB.AppID, "stub_channel", 20), 200)
	mustCode(t, rbSetMerchantRebate(t, "op", "M-MR2A", map[string]any{"rebateRateBps": 40}), 200)
	mustCode(t, rbSetMerchantRebate(t, "op", "M-MR2B", map[string]any{"rebateRateBps": 10}), 200)

	// 名下商户都有单独设置，没有“跟随”的商户：服务商返佣 100 不被它们的通道（60、20）拦住。
	mustCode(t, rbSetRebate(t, "op", "ISV-MR2", 100), 200)
	// 但通道改到商户自己的返佣以下，要被拒，说明里写的是“商户 … 单独设置的”。
	low := rbPutPassage(t, "op", appB.AppID, "stub_channel", 5)
	mustCode(t, low, 409)
	if msg, _ := low.Body["error"].(string); !strings.Contains(msg, "商户 M-MR2B 单独设置的") || !strings.Contains(msg, "0.10%") {
		t.Fatalf("message: %v", low.Body)
	}
	mustCode(t, rbPutPassage(t, "op", appB.AppID, "stub_channel", 10), 200)

	// 一个跟随服务商返佣的商户：服务商返佣 100 高于它的通道 30，建不出这条通道。
	appC, _ := seedStubMerchant(t, "ISV-MR2", "M-MR2C", "A-MR2C")
	mustCode(t, rbPutPassage(t, "op", appC.AppID, "stub_channel", 30), 409)
	mustCode(t, rbSetRebate(t, "op", "ISV-MR2", 30), 200)
	mustCode(t, rbPutPassage(t, "op", appC.AppID, "stub_channel", 30), 200)
	// 服务商返佣再升到 50：被跟随的 C（通道 30）拦住，A、B 有单独设置不算。
	up := rbSetRebate(t, "op", "ISV-MR2", 50)
	mustCode(t, up, 409)
	if msg, _ := up.Body["error"].(string); !strings.Contains(msg, "M-MR2C") {
		t.Fatalf("应点名跟随的商户 C: %v", up.Body)
	}
	// 改回跟随也要检查：B 的通道 10 低于现在的服务商返佣 30。
	mustCode(t, rbSetMerchantRebate(t, "op", "M-MR2B", map[string]any{"inherit": true}), 409)
	mustCode(t, rbSetRebate(t, "op", "ISV-MR2", 10), 200)
	mustCode(t, rbSetMerchantRebate(t, "op", "M-MR2B", map[string]any{"inherit": true}), 200)
}

// 下单：商户单独设置的返佣优先于服务商的；0 是有效的单独设置；仍然受通道手续费率封顶。
func TestMerchantRebate_orderUsesMerchantOwnRebate(t *testing.T) {
	requireDB(t)
	ctx := context.Background()
	stub.resetLifecycle()
	defer stub.resetLifecycle()
	app, secret := seedStubMerchant(t, "ISV-MR3", "M-MR3", "A-MR3")
	mustCode(t, rbPutPassage(t, "op", app.AppID, "stub_channel", 60), 200)
	mustCode(t, rbSetRebate(t, "op", "ISV-MR3", 10), 200)
	r := partnerRouter()
	place := func(no string) Order {
		t.Helper()
		mustCode(t, callSigned(t, r, app.AppID, secret, http.MethodPost, "/api/pay/v1/orders", map[string]any{
			"mchOrderNo": no, "wayCode": "STUB_PAY", "amount": 100000, "subject": "返佣"}), 200)
		o, err := findOrderByMch(ctx, "M-MR3", no)
		if err != nil {
			t.Fatal(err)
		}
		return o
	}

	// 跟随服务商：10 → 100 分。
	if o := place("MR3-1"); o.FeeAmount != 600 || o.RebateRateBps != 10 || o.RebateAmount != 100 {
		t.Fatalf("跟随服务商: fee=%d rebate=%d/%d", o.FeeAmount, o.RebateRateBps, o.RebateAmount)
	}
	// 单独设 40：40 → 400 分，不再用服务商的 10。
	mustCode(t, rbSetMerchantRebate(t, "op", "M-MR3", map[string]any{"rebateRateBps": 40}), 200)
	if o := place("MR3-2"); o.RebateRateBps != 40 || o.RebateAmount != 400 {
		t.Fatalf("单独设置: rebate=%d/%d", o.RebateRateBps, o.RebateAmount)
	}
	// 单独设 0：这个商户不记返佣，哪怕服务商是 10。
	mustCode(t, rbSetMerchantRebate(t, "op", "M-MR3", map[string]any{"rebateRateBps": 0}), 200)
	if o := place("MR3-3"); o.RebateRateBps != 0 || o.RebateAmount != 0 {
		t.Fatalf("单独设 0: rebate=%d/%d", o.RebateRateBps, o.RebateAmount)
	}
	// 绕过检查的历史数据：单独设置 90 高于通道 60，下单照样封顶到 60。
	if _, err := db.Exec(ctx, `UPDATE pay_merchant SET rebate_rate_bps=90 WHERE mch_no='M-MR3'`); err != nil {
		t.Fatal(err)
	}
	if o := place("MR3-4"); o.RebateRateBps != 60 || o.RebateAmount != 600 || o.RebateAmount > o.FeeAmount {
		t.Fatalf("封顶: fee=%d rebate=%d/%d", o.FeeAmount, o.RebateRateBps, o.RebateAmount)
	}
	// 改回跟随：又用服务商的 10。
	if _, err := db.Exec(ctx, `UPDATE pay_merchant SET rebate_rate_bps=NULL WHERE mch_no='M-MR3'`); err != nil {
		t.Fatal(err)
	}
	if o := place("MR3-5"); o.RebateRateBps != 10 {
		t.Fatalf("跟随: rebate=%d", o.RebateRateBps)
	}
}

func toJSON(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

// 返佣（服务商统一的、商户单独设置的）是服务商的收入：商户的商户中心和开放 API 都看不到，管理端能看到。
func TestMerchantRebate_notVisibleToTheMerchant(t *testing.T) {
	requireDB(t)
	stub.resetLifecycle()
	defer stub.resetLifecycle()
	app, secret := seedStubMerchant(t, "ISV-MR4", "M-MR4", "A-MR4")
	mustCode(t, rbPutPassage(t, "op", app.AppID, "stub_channel", 60), 200)
	mustCode(t, rbSetMerchantRebate(t, "op", "M-MR4", map[string]any{"rebateRateBps": 33}), 200)
	bindPortal(t, "M-MR4", "mr4", 884)

	leaks := func(what string, body map[string]any) {
		t.Helper()
		if raw := strings.ToLower(toJSON(body)); strings.Contains(raw, "rebate") {
			t.Errorf("%s 泄露了返佣: %s", what, raw)
		}
	}
	// 商户中心：概览、应用与通道。
	me := call(t, testRouter(), "mr4", http.MethodGet, "/api/pay/portal/me", nil)
	mustCode(t, me, 200)
	leaks("商户中心概览", me.Body)
	apps := call(t, testRouter(), "mr4", http.MethodGet, "/api/pay/portal/apps", nil)
	mustCode(t, apps, 200)
	leaks("商户中心应用列表", apps.Body)

	// 开放 API：下单与查单响应里的订单。
	r := partnerRouter()
	created := callSigned(t, r, app.AppID, secret, http.MethodPost, "/api/pay/v1/orders", map[string]any{
		"mchOrderNo": "MR4-1", "wayCode": "STUB_PAY", "amount": 100000, "subject": "返佣可见性"})
	mustCode(t, created, 200)
	leaks("开放 API 下单响应", created.Body)
	queried := callSigned(t, r, app.AppID, secret, http.MethodGet, "/api/pay/v1/orders/MR4-1", nil)
	mustCode(t, queried, 200)
	leaks("开放 API 查单响应", queried.Body)

	// 商户中心的订单列表（商户自己的订单）。
	orders := call(t, testRouter(), "mr4", http.MethodGet, "/api/pay/portal/orders", nil)
	mustCode(t, orders, 200)
	leaks("商户中心订单列表", orders.Body)

	// 管理端看得到：这笔订单按商户单独设置的 33 记返佣，100000 分 × 0.33% = 330 分。
	admin := call(t, testRouter(), "admin", http.MethodGet, "/api/pay/admin/orders", nil)
	mustCode(t, admin, 200)
	var found bool
	for _, it := range admin.Body["items"].([]any) {
		if o := it.(map[string]any); o["mchOrderNo"] == "MR4-1" {
			found = true
			if o["rebateRateBps"] != float64(33) || o["rebateAmount"] != float64(330) {
				t.Errorf("管理端订单的返佣: %v / %v", o["rebateRateBps"], o["rebateAmount"])
			}
		}
	}
	if !found {
		t.Fatal("管理端订单列表里没有这笔订单")
	}
}
