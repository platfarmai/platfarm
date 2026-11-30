package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"platfarm/svc-pay/channel"
)

// 平台协助退款（specs/031 M1）。

const arNotify = "https://merchant.example/notify"

func arRefund(t *testing.T, user, payOrderID, requestID string, amount int64, reason string) resp {
	t.Helper()
	return call(t, testRouter(), user, http.MethodPost, "/api/pay/admin/orders/"+payOrderID+"/refund",
		map[string]any{"requestId": requestID, "amount": amount, "reason": reason})
}

func arList(t *testing.T, user, payOrderID string) resp {
	t.Helper()
	return call(t, testRouter(), user, http.MethodGet, "/api/pay/admin/orders/"+payOrderID+"/refunds", nil)
}

// arOrder 一笔已支付、带 notifyUrl 的订单（手续费 0.60%，返佣 0.20%）。
func arOrder(t *testing.T, mchNo, isvNo, appID, payOrderID string, amount int64) Order {
	t.Helper()
	o := seedSuccessOrder(t, mchNo, isvNo, appID, payOrderID, amount, 60, 20)
	if _, err := db.Exec(context.Background(), `UPDATE pay_order SET notify_url=$2 WHERE pay_order_id=$1`, payOrderID, arNotify); err != nil {
		t.Fatal(err)
	}
	o.NotifyURL = arNotify
	return o
}

// arLedger 某笔退款记的台账，形如 "fee_refund:600"。
func arLedger(t *testing.T, refundOrderID string) []string {
	t.Helper()
	rows, err := db.Query(context.Background(),
		`SELECT kind, amount FROM pay_ledger WHERE ref_type='refund' AND ref_id=$1 ORDER BY kind, ref_sub`, refundOrderID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var kind string
		var amount int64
		if err := rows.Scan(&kind, &amount); err != nil {
			t.Fatal(err)
		}
		out = append(out, fmt.Sprintf("%s:%d", kind, amount))
	}
	return out
}

// arOrderRefund 订单上的退款额度（含处理中占着的）与退款状态。
func arOrderRefund(t *testing.T, payOrderID string) (int64, string) {
	t.Helper()
	var amount int64
	var state string
	if err := db.QueryRow(context.Background(), `SELECT refund_amount, refund_state FROM pay_order WHERE pay_order_id=$1`, payOrderID).
		Scan(&amount, &state); err != nil {
		t.Fatal(err)
	}
	return amount, state
}

func stubRefundCalls() []string {
	stub.mu.Lock()
	defer stub.mu.Unlock()
	return append([]string(nil), stub.refundCalls...)
}

// 协助退款与商户自己调开放 API 退款走同一条核心：订单、台账、下游通知逐项一致；
// 控制台能看到操作人，开放 API 看不到。
func TestAssistedRefund_matchesOpenAPIRefund(t *testing.T) {
	requireDB(t)
	t.Setenv("PAY_ASSISTED_REFUND_NOTIFY", "on") // 默认不通知；这个用例要核对打开后的通知
	ctx := context.Background()
	stub.resetLifecycle()
	defer stub.resetLifecycle()
	app, secret := seedStubMerchant(t, "ISV-AR1", "M-AR1", "A-AR1")
	arOrder(t, "M-AR1", "ISV-AR1", app.AppID, "P-AR1-A", 100000)
	arOrder(t, "M-AR1", "ISV-AR1", app.AppID, "P-AR1-B", 100000)

	// 26 个汉字 = 78 字节，是原因的上限以内。
	reason := strings.Repeat("退", 26)
	got := arRefund(t, "admin", "P-AR1-A", "11111111-aaaa-bbbb-cccc-000000000001", 100000, reason)
	mustCode(t, got, 200)
	rf, _ := got.Body["refund"].(map[string]any)
	const wantNo = "ADM11111111aaaabbbbcccc000000000001"
	if rf["state"] != refundSuccess || rf["source"] != "admin" || rf["createdBy"] != "admin" || rf["reason"] != reason ||
		rf["mchRefundNo"] != wantNo || got.Body["merchantNotify"] != "queued" || got.Body["idempotent"] == true {
		t.Fatalf("assisted refund: %v", got.Body)
	}
	viaAPI := callSigned(t, partnerRouter(), app.AppID, secret, http.MethodPost, "/api/pay/v1/refunds",
		map[string]any{"mchOrderNo": "M-P-AR1-B", "mchRefundNo": "AR1-API-1", "refundAmount": 100000, "notifyUrl": arNotify})
	mustCode(t, viaAPI, 200)

	if amount, state := arOrderRefund(t, "P-AR1-A"); amount != 100000 || state != refundFull {
		t.Fatalf("order after assisted refund: %d %s", amount, state)
	}
	assistedID := rf["refundOrderId"].(string)
	apiID := field(t, viaAPI, "refund", "refundOrderId").(string)
	la, lb := arLedger(t, assistedID), arLedger(t, apiID)
	if len(la) == 0 || strings.Join(la, ",") != strings.Join(lb, ",") {
		t.Fatalf("台账与开放 API 路径不一致: assisted=%v api=%v", la, lb)
	}
	// 下游通知：发到原订单的 notifyUrl，关联原订单靠 payOrderId，退款单号是平台的 ADM 号。
	state, payload, _ := notifyRow(t, assistedID, "refund")
	if state != "notifying" || !strings.Contains(payload, `"payOrderId":"P-AR1-A"`) || !strings.Contains(payload, `"mchOrderNo":"`+wantNo+`"`) ||
		!strings.Contains(payload, `"orderType":"refund"`) {
		t.Fatalf("notify: %s %s", state, payload)
	}
	var url string
	if err := db.QueryRow(ctx, `SELECT notify_url FROM pay_notify WHERE order_id=$1 AND order_type='refund'`, assistedID).Scan(&url); err != nil || url != arNotify {
		t.Fatalf("notify url = %q %v", url, err)
	}
	if n := len(stubRefundCalls()); n != 2 {
		t.Fatalf("渠道应被调用 2 次（协助 1 + API 1），实际 %d", n)
	}

	// 商户自己能按这个退款单号查到，看得到来源，但看不到操作人。
	q := callSigned(t, partnerRouter(), app.AppID, secret, http.MethodGet, "/api/pay/v1/refunds/"+wantNo, nil)
	mustCode(t, q, 200)
	obj, _ := q.Body["refund"].(map[string]any)
	if _, leaked := obj["createdBy"]; leaked || obj["source"] != "admin" {
		t.Fatalf("开放 API 的退款单: %v", obj)
	}
	// 商户自己调 API 的退款来源是 api。
	if src := field(t, viaAPI, "refund", "source"); src != "api" {
		t.Fatalf("api refund source = %v", src)
	}
}

func TestAssistedRefund_partialRefundsAndListing(t *testing.T) {
	requireDB(t)
	stub.resetLifecycle()
	defer stub.resetLifecycle()
	app, _ := seedStubMerchant(t, "ISV-AR2", "M-AR2", "A-AR2")
	arOrder(t, "M-AR2", "ISV-AR2", app.AppID, "P-AR2", 1000)

	before := arList(t, "admin", "P-AR2")
	mustCode(t, before, 200)
	if before.Body["refundable"].(float64) != 1000 || before.Body["canRefund"] != true || before.Body["notifyUrlSet"] != true ||
		before.Body["merchantState"] != stateActive || before.Body["appState"] != stateActive {
		t.Fatalf("list before: %v", before.Body)
	}

	mustCode(t, arRefund(t, "admin", "P-AR2", "aaaaaaaa-0000-0000-0000-000000000002", 400, "部分退款"), 200)
	if amount, state := arOrderRefund(t, "P-AR2"); amount != 400 || state != refundPartial {
		t.Fatalf("after 400: %d %s", amount, state)
	}
	mid := arList(t, "admin", "P-AR2")
	items := mid.Body["items"].([]any)
	if mid.Body["refundable"].(float64) != 600 || len(items) != 1 || items[0].(map[string]any)["source"] != "admin" ||
		items[0].(map[string]any)["createdBy"] != "admin" {
		t.Fatalf("list mid: %v", mid.Body)
	}

	mustCode(t, arRefund(t, "admin", "P-AR2", "aaaaaaaa-0000-0000-0000-000000000003", 600, "退剩余"), 200)
	if amount, state := arOrderRefund(t, "P-AR2"); amount != 1000 || state != refundFull {
		t.Fatalf("after 1000: %d %s", amount, state)
	}
	mustCode(t, arRefund(t, "admin", "P-AR2", "aaaaaaaa-0000-0000-0000-000000000004", 1, "再退一分"), 409)
	if after := arList(t, "admin", "P-AR2"); after.Body["refundable"].(float64) != 0 || len(after.Body["items"].([]any)) != 2 {
		t.Fatalf("list after: %v", after.Body)
	}
}

// 同一个 requestId 只退一笔：重复点击、超时重试都落到同一个退款单。
func TestAssistedRefund_sameRequestIDIsIdempotent(t *testing.T) {
	requireDB(t)
	stub.resetLifecycle()
	defer stub.resetLifecycle()
	app, _ := seedStubMerchant(t, "ISV-AR3", "M-AR3", "A-AR3")
	arOrder(t, "M-AR3", "ISV-AR3", app.AppID, "P-AR3", 1000)
	id := "bbbbbbbb-1111-2222-3333-444444444444"

	first := arRefund(t, "admin", "P-AR3", id, 500, "重复提交测试")
	second := arRefund(t, "admin", "P-AR3", id, 500, "重复提交测试")
	mustCode(t, first, 200)
	mustCode(t, second, 200)
	if second.Body["idempotent"] != true || first.Body["refund"].(map[string]any)["refundOrderId"] != second.Body["refund"].(map[string]any)["refundOrderId"] {
		t.Fatalf("second call: %v", second.Body)
	}
	if n := len(stubRefundCalls()); n != 1 {
		t.Fatalf("渠道被调用 %d 次，应只有 1 次", n)
	}
	// 同一个 requestId 不能拿去退另一个金额。
	mustCode(t, arRefund(t, "admin", "P-AR3", id, 400, "重复提交测试"), 409)
	if amount, _ := arOrderRefund(t, "P-AR3"); amount != 500 {
		t.Fatalf("额度被占了 %d，应只占一次 500", amount)
	}
}

// 两个人同时对同一笔订单退全额：只有一笔成功，不会多退。
func TestAssistedRefund_concurrentRefundsNeverOverRefund(t *testing.T) {
	requireDB(t)
	stub.resetLifecycle()
	defer stub.resetLifecycle()
	app, _ := seedStubMerchant(t, "ISV-AR4", "M-AR4", "A-AR4")
	arOrder(t, "M-AR4", "ISV-AR4", app.AppID, "P-AR4", 1000)
	r := testRouter()

	codes := make([]int, 2)
	var wg sync.WaitGroup
	for i := range codes {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			codes[i] = call(t, r, "admin", http.MethodPost, "/api/pay/admin/orders/P-AR4/refund", map[string]any{
				"requestId": fmt.Sprintf("cccccccc-0000-0000-0000-00000000000%d", i), "amount": 1000, "reason": "并发测试",
			}).Code
		}(i)
	}
	wg.Wait()
	ok, conflict := 0, 0
	for _, c := range codes {
		switch c {
		case 200:
			ok++
		case 409:
			conflict++
		}
	}
	if ok != 1 || conflict != 1 {
		t.Fatalf("status codes %v，应是一个 200、一个 409", codes)
	}
	if amount, state := arOrderRefund(t, "P-AR4"); amount != 1000 || state != refundFull {
		t.Fatalf("order: %d %s", amount, state)
	}
	if n := len(stubRefundCalls()); n != 1 {
		t.Fatalf("渠道被调用 %d 次", n)
	}
}

// 不合规的请求一律被拒，而且不占额度。
func TestAssistedRefund_guards(t *testing.T) {
	requireDB(t)
	stub.resetLifecycle()
	defer stub.resetLifecycle()
	app, _ := seedStubMerchant(t, "ISV-AR5", "M-AR5", "A-AR5")
	arOrder(t, "M-AR5", "ISV-AR5", app.AppID, "P-AR5", 1000)
	seedPayingOrder(t, "M-AR5", "ISV-AR5", app.AppID, "P-AR5-PAYING", 1000, "", time.Hour)
	arOrder(t, "M-AR5", "ISV-AR5", app.AppID, "P-AR5-SETTLE", 1000)
	if _, err := db.Exec(context.Background(), `UPDATE pay_order SET settle_state=$1 WHERE pay_order_id='P-AR5-SETTLE'`, orderSettlePending); err != nil {
		t.Fatal(err)
	}

	good := "dddddddd-0000-0000-0000-000000000001"
	cases := []struct {
		name  string
		order string
		id    string
		amt   int64
		why   string
		want  int
	}{
		{"requestId 太短", "P-AR5", "short", 100, "原因写清楚", 400},
		{"requestId 含非法字符", "P-AR5", "dddddddd_0000_0000_0000_000000000001", 100, "原因写清楚", 400},
		{"金额为 0", "P-AR5", good, 0, "原因写清楚", 400},
		{"金额为负", "P-AR5", good, -5, "原因写清楚", 400},
		{"原因为空", "P-AR5", good, 100, "   ", 400},
		{"原因只有 1 个字", "P-AR5", good, 100, "错", 400},
		{"原因超过 80 字节", "P-AR5", good, 100, strings.Repeat("退", 27), 400},
		{"超出可退余额", "P-AR5", good, 1001, "原因写清楚", 409},
		{"订单还没支付成功", "P-AR5-PAYING", good, 100, "原因写清楚", 409},
		{"订单正在确认结算", "P-AR5-SETTLE", good, 100, "原因写清楚", 409},
		{"订单不存在", "P-NOPE", good, 100, "原因写清楚", 404},
	}
	for _, c := range cases {
		if got := arRefund(t, "admin", c.order, c.id, c.amt, c.why); got.Code != c.want {
			t.Errorf("%s: status %d, want %d: %v", c.name, got.Code, c.want, got.Body)
		}
	}
	for _, id := range []string{"P-AR5", "P-AR5-PAYING", "P-AR5-SETTLE"} {
		if amount, _ := arOrderRefund(t, id); amount != 0 {
			t.Errorf("被拒绝的请求占了 %s 的额度 %d", id, amount)
		}
	}
	if n := len(stubRefundCalls()); n != 0 {
		t.Errorf("被拒绝的请求调了 %d 次渠道", n)
	}
}

func TestAssistedRefund_onlyPlatformAdmin(t *testing.T) {
	requireDB(t)
	stub.resetLifecycle()
	defer stub.resetLifecycle()
	app, _ := seedStubMerchant(t, "ISV-AR6", "M-AR6", "A-AR6")
	arOrder(t, "M-AR6", "ISV-AR6", app.AppID, "P-AR6", 1000)

	// 只有 operator 角色、同时有 operator 与 reviewer、什么角色都没有：都不能发起退款。
	for i, user := range []string{"op", "reviewer", "nobody"} {
		id := fmt.Sprintf("eeeeeeee-0000-0000-0000-00000000000%d", i)
		if got := arRefund(t, user, "P-AR6", id, 100, "越权测试"); got.Code != 403 {
			t.Errorf("%s: status %d, want 403: %v", user, got.Code, got.Body)
		}
	}
	if amount, _ := arOrderRefund(t, "P-AR6"); amount != 0 {
		t.Fatalf("被拒绝的请求占了额度 %d", amount)
	}
	// operator 可以看退款记录，但控制台不给他退款按钮。
	seen := arList(t, "op", "P-AR6")
	mustCode(t, seen, 200)
	if seen.Body["canRefund"] != false {
		t.Fatalf("operator list: %v", seen.Body)
	}
	mustCode(t, arList(t, "nobody", "P-AR6"), 403)
	for user, want := range map[string]bool{"admin": true, "op": false} {
		orders := call(t, testRouter(), user, http.MethodGet, "/api/pay/admin/orders", nil)
		mustCode(t, orders, 200)
		if orders.Body["canRefund"] != want {
			t.Errorf("%s: orders canRefund = %v, want %v", user, orders.Body["canRefund"], want)
		}
	}
	mustCode(t, arRefund(t, "admin", "P-AR6", "eeeeeeee-0000-0000-0000-000000000009", 100, "管理员可以"), 200)
}

// 商户、应用、商户登录都被停用时，商户系统退不了款——这正是需要协助的场景。
func TestAssistedRefund_worksWhenMerchantAppAndPortalAreDisabled(t *testing.T) {
	requireDB(t)
	stub.resetLifecycle()
	defer stub.resetLifecycle()
	ctx := context.Background()
	app, secret := seedStubMerchant(t, "ISV-AR7", "M-AR7", "A-AR7")
	bindPortal(t, "M-AR7", "ar7", 871)
	arOrder(t, "M-AR7", "ISV-AR7", app.AppID, "P-AR7", 1000)
	for _, q := range []string{
		`UPDATE pay_merchant SET state='disabled' WHERE mch_no='M-AR7'`,
		`UPDATE pay_app SET state='disabled' WHERE app_id='A-AR7'`,
		`UPDATE pay_merchant_portal SET state='disabled' WHERE mch_no='M-AR7'`,
	} {
		if _, err := db.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	// 商户自己的开放 API 确实被挡住了。
	blocked := callSigned(t, partnerRouter(), app.AppID, secret, http.MethodPost, "/api/pay/v1/refunds",
		map[string]any{"mchOrderNo": "M-P-AR7", "mchRefundNo": "AR7-API", "refundAmount": 100})
	if blocked.Code == 200 {
		t.Fatalf("停用后开放 API 不该能退款: %v", blocked.Body)
	}

	view := arList(t, "admin", "P-AR7")
	mustCode(t, view, 200)
	if view.Body["merchantState"] != stateDisabled || view.Body["appState"] != stateDisabled {
		t.Fatalf("list: %v", view.Body)
	}
	got := arRefund(t, "admin", "P-AR7", "ffffffff-0000-0000-0000-000000000007", 1000, "商户已停用，平台代退")
	mustCode(t, got, 200)
	if field(t, got, "refund", "state") != refundSuccess {
		t.Fatalf("refund: %v", got.Body)
	}
}

// 适配器在发出请求前就拒绝：退款单确定失败、额度退回，之后还能再退。
func TestAssistedRefund_channelRejectsBeforeSendingReleasesQuota(t *testing.T) {
	requireDB(t)
	stub.resetLifecycle()
	defer stub.resetLifecycle()
	ctx := context.Background()
	app, _ := seedStubMerchant(t, "ISV-AR8", "M-AR8", "A-AR8")
	arOrder(t, "M-AR8", "ISV-AR8", app.AppID, "P-AR8", 1000)

	setStub(func(s *stubChannel) { s.refundErr = errors.New("adapter: 缺少子商户号") })
	rejected := arRefund(t, "admin", "P-AR8", "99999999-0000-0000-0000-000000000001", 1000, "渠道拒绝测试")
	mustCode(t, rejected, 502)
	var state string
	if err := db.QueryRow(ctx, `SELECT state FROM pay_refund WHERE pay_order_id='P-AR8'`).Scan(&state); err != nil || state != refundFailed {
		t.Fatalf("refund state = %q %v", state, err)
	}
	if amount, _ := arOrderRefund(t, "P-AR8"); amount != 0 {
		t.Fatalf("额度没有退回: %d", amount)
	}

	setStub(func(s *stubChannel) { s.refundErr = nil })
	mustCode(t, arRefund(t, "admin", "P-AR8", "99999999-0000-0000-0000-000000000002", 1000, "渠道恢复后重试"), 200)
}

// 渠道结果未知：退款单留在 created，响应 pending，由恢复 worker 用同一个退款单号重提。
func TestAssistedRefund_unknownChannelResultIsResubmitted(t *testing.T) {
	requireDB(t)
	stub.resetLifecycle()
	defer stub.resetLifecycle()
	ctx := context.Background()
	app, _ := seedStubMerchant(t, "ISV-AR9", "M-AR9", "A-AR9")
	arOrder(t, "M-AR9", "ISV-AR9", app.AppID, "P-AR9", 1000)

	setStub(func(s *stubChannel) { s.refundRes = &channel.Result{State: channel.StateUnknown, ErrCode: "SYSTEMERROR", ErrMsg: "系统繁忙"} })
	got := arRefund(t, "admin", "P-AR9", "88888888-0000-0000-0000-000000000001", 1000, "未知结果测试")
	mustCode(t, got, 200)
	rf := got.Body["refund"].(map[string]any)
	if got.Body["pending"] != true || rf["state"] != refundCreated {
		t.Fatalf("pending: %v", got.Body)
	}
	if amount, _ := arOrderRefund(t, "P-AR9"); amount != 1000 {
		t.Fatalf("未知结果期间额度应继续占着: %d", amount)
	}

	setStub(func(s *stubChannel) { s.refundRes = nil })
	pending, err := findRefund(ctx, rf["refundOrderId"].(string))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := resubmitRefund(ctx, pending); err != nil {
		t.Fatal(err)
	}
	done, _ := findRefund(ctx, pending.RefundOrderID)
	if done.State != refundSuccess || done.Source != refundSourceAdmin || done.CreatedBy != "admin" {
		t.Fatalf("resubmitted refund: %+v", done)
	}
	if calls := stubRefundCalls(); len(calls) != 2 || calls[0] != calls[1] {
		t.Fatalf("应当用同一个退款单号重提: %v", calls)
	}
}

// 沙箱订单也能协助退款，走同一条路径，但不写台账。
func TestAssistedRefund_sandboxOrderWritesNoLedger(t *testing.T) {
	requireDB(t)
	ctx := context.Background()
	app, secret := seedSandboxApp(t, "ISV-AR10", "M-AR10", "A-AR10", "WX_NATIVE")
	r := partnerRouter()
	created := callSigned(t, r, app.AppID, secret, http.MethodPost, "/api/pay/v1/orders", map[string]any{
		"mchOrderNo": "AR10-1", "wayCode": "WX_NATIVE", "amount": 1000, "subject": "沙箱", "notifyUrl": arNotify})
	mustCode(t, created, 200)
	payOrderID := field(t, created, "order", "payOrderId").(string)
	mustCode(t, callSigned(t, r, app.AppID, secret, http.MethodPost, "/api/pay/v1/orders/AR10-1/mock", nil), 200)

	got := arRefund(t, "admin", payOrderID, "77777777-0000-0000-0000-000000000001", 400, "沙箱协助退款")
	mustCode(t, got, 200)
	if field(t, got, "refund", "state") != refundSuccess {
		t.Fatalf("refund: %v", got.Body)
	}
	var rows int
	if err := db.QueryRow(ctx, `SELECT count(*) FROM pay_ledger WHERE mch_no='M-AR10' OR isv_no='ISV-AR10'`).Scan(&rows); err != nil || rows != 0 {
		t.Fatalf("沙箱订单写了 %d 行台账 %v", rows, err)
	}
	if amount, state := arOrderRefund(t, payOrderID); amount != 400 || state != refundPartial {
		t.Fatalf("order: %d %s", amount, state)
	}
}

// 默认不通知商户（「协助退款暂时不需要通知」）：订单带 notifyUrl 也一样，退款照退、台账照记，
// 但不入下游通知队列，响应与列表都明说。开放 API 自己发起的退款不受影响（matchesOpenAPIRefund 已覆盖）。
func TestAssistedRefund_doesNotNotifyMerchantByDefault(t *testing.T) {
	requireDB(t)
	stub.resetLifecycle()
	defer stub.resetLifecycle()
	app, _ := seedStubMerchant(t, "ISV-AR12", "M-AR12", "A-AR12")
	arOrder(t, "M-AR12", "ISV-AR12", app.AppID, "P-AR12", 1000) // 带 notifyUrl 的订单

	if view := arList(t, "admin", "P-AR12"); view.Body["notifyUrlSet"] != true || view.Body["notifyEnabled"] != false {
		t.Fatalf("list: %v", view.Body)
	}
	got := arRefund(t, "admin", "P-AR12", "77777777-0000-0000-0000-000000000001", 1000, "默认不通知")
	mustCode(t, got, 200)
	if got.Body["merchantNotify"] != "off" || field(t, got, "refund", "state") != refundSuccess {
		t.Fatalf("response: %v", got.Body)
	}
	refundID := field(t, got, "refund", "refundOrderId").(string)
	var n int
	if err := db.QueryRow(context.Background(), `SELECT count(*) FROM pay_notify WHERE order_id=$1 AND order_type='refund'`, refundID).Scan(&n); err != nil || n != 0 {
		t.Fatalf("notify rows = %d %v", n, err)
	}
	if ledger := arLedger(t, refundID); len(ledger) == 0 {
		t.Fatalf("台账应当照记: %v", ledger)
	}
}

// 原订单没有 notifyUrl：退款照退，响应里明说商户不会收到通知，也不入通知队列。
func TestAssistedRefund_noNotifyURLMeansNoMerchantNotification(t *testing.T) {
	requireDB(t)
	t.Setenv("PAY_ASSISTED_REFUND_NOTIFY", "on") // 通知打开的前提下，订单没有地址才是「none」；关闭时是「off」
	stub.resetLifecycle()
	defer stub.resetLifecycle()
	app, _ := seedStubMerchant(t, "ISV-AR11", "M-AR11", "A-AR11")
	seedSuccessOrder(t, "M-AR11", "ISV-AR11", app.AppID, "P-AR11", 1000, 60, 20)

	if view := arList(t, "admin", "P-AR11"); view.Body["notifyUrlSet"] != false {
		t.Fatalf("list: %v", view.Body)
	}
	got := arRefund(t, "admin", "P-AR11", "66666666-0000-0000-0000-000000000001", 1000, "无通知地址")
	mustCode(t, got, 200)
	if got.Body["merchantNotify"] != "none" {
		t.Fatalf("response: %v", got.Body)
	}
	var n int
	refundID := field(t, got, "refund", "refundOrderId").(string)
	if err := db.QueryRow(context.Background(), `SELECT count(*) FROM pay_notify WHERE order_id=$1 AND order_type='refund'`, refundID).Scan(&n); err != nil || n != 0 {
		t.Fatalf("notify rows = %d %v", n, err)
	}
}
