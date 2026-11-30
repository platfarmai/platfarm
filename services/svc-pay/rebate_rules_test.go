package main

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"platfarm/svc-pay/channel/sandbox"
)

func TestRebateRules_capRebateBps(t *testing.T) {
	cases := []struct{ isv, fee, want int }{
		{100, 30, 30}, {30, 30, 30}, {20, 30, 20}, {0, 30, 0}, {30, 0, 0}, {-1, 30, 0}, {30, -5, 0}, {1000, 1, 1},
	}
	for _, c := range cases {
		if got := capRebateBps(c.isv, c.fee); got != c.want {
			t.Errorf("capRebateBps(%d, %d) = %d, want %d", c.isv, c.fee, got, c.want)
		}
	}
	// 同一笔金额按同样的四舍五入取整：返佣费率不高于手续费率，返佣金额就一定不高于手续费金额。
	for amount := int64(1); amount <= 5000; amount += 7 {
		for _, fee := range []int{1, 20, 30, 38, 60, 100} {
			if rebate, feeAmt := feeAmount(amount, capRebateBps(100, fee)), feeAmount(amount, fee); rebate > feeAmt {
				t.Fatalf("amount=%d fee=%dbps: rebate %d > fee %d", amount, fee, rebate, feeAmt)
			}
		}
	}
	if bpsPct(30) != "0.30%" || bpsPct(100) != "1.00%" || bpsPct(5) != "0.05%" {
		t.Fatalf("bpsPct: %s %s %s", bpsPct(30), bpsPct(100), bpsPct(5))
	}
}

func rbPutPassageWay(t *testing.T, user, appID, ifCode, wayCode string, rate int) resp {
	t.Helper()
	return call(t, testRouter(), user, http.MethodPut, "/api/pay/admin/passages",
		map[string]any{"appId": appID, "ifCode": ifCode, "wayCode": wayCode, "rateBps": rate})
}

func rbPutPassage(t *testing.T, user, appID, ifCode string, rate int) resp {
	t.Helper()
	return rbPutPassageWay(t, user, appID, ifCode, "STUB_PAY", rate)
}

func rbSetRebate(t *testing.T, user, isvNo string, bps int) resp {
	t.Helper()
	return call(t, testRouter(), user, http.MethodPost, "/api/pay/admin/isv",
		map[string]any{"isvNo": isvNo, "isvName": isvNo, "fundMode": "direct", "rebateRateBps": bps})
}

func rbStoredRebate(t *testing.T, isvNo string) int {
	t.Helper()
	var bps int
	if err := db.QueryRow(context.Background(), `SELECT rebate_rate_bps FROM pay_isv WHERE isv_no=$1`, isvNo).Scan(&bps); err != nil {
		t.Fatal(err)
	}
	return bps
}

// 服务商返佣费率不能高于它名下任何一条真实渠道通道的手续费率。
func TestRebateRules_isvRebateCannotExceedChannelFee(t *testing.T) {
	requireDB(t)
	ctx := context.Background()
	app, _ := seedStubMerchant(t, "ISV-RB1", "M-RB1", "A-RB1")
	mustCode(t, rbPutPassage(t, "op", app.AppID, "stub_channel", 30), 200)

	// 高于通道手续费率：拒绝、不改库，说明里点名那条通道和两个费率。
	over := rbSetRebate(t, "op", "ISV-RB1", 31)
	mustCode(t, over, 409)
	msg, _ := over.Body["error"].(string)
	if over.Body["code"] != "rebate_exceeds_fee" || !strings.Contains(msg, "0.31%") || !strings.Contains(msg, "0.30%") ||
		!strings.Contains(msg, "M-RB1") || !strings.Contains(msg, "A-RB1") {
		t.Fatalf("message: %v", over.Body)
	}
	if got := rbStoredRebate(t, "ISV-RB1"); got != 0 {
		t.Fatalf("被拒绝的修改仍写进了库: %d", got)
	}
	// 等于手续费率可以；降到 0 可以。
	mustCode(t, rbSetRebate(t, "op", "ISV-RB1", 30), 200)
	if got := rbStoredRebate(t, "ISV-RB1"); got != 30 {
		t.Fatalf("stored = %d", got)
	}
	mustCode(t, rbSetRebate(t, "op", "ISV-RB1", 0), 200)

	// 以名下最低的那条为准：再来一个费率 20 的应用，30 不再可行，20 可行。
	second, _ := seedApp(t, "M-RB1", "A-RB1B")
	mustCode(t, rbPutPassage(t, "op", second.AppID, "stub_channel", 20), 200)
	mustCode(t, rbSetRebate(t, "op", "ISV-RB1", 30), 409)
	mustCode(t, rbSetRebate(t, "op", "ISV-RB1", 20), 200)

	// 停用的通道不算：停掉费率 20 的那条，返佣可以到 30。
	mustCode(t, call(t, testRouter(), "op", http.MethodDelete, "/api/pay/admin/passages?appId=A-RB1B&wayCode=STUB_PAY", nil), 200)
	mustCode(t, rbSetRebate(t, "op", "ISV-RB1", 30), 200)
	// 重新启用要重新检查：费率 20 低于现在的返佣 30，被拒，通道保持停用。
	mustCode(t, rbPutPassage(t, "op", second.AppID, "stub_channel", 20), 409)
	if _, err := loadPassage(ctx, second.AppID, "STUB_PAY"); !notFound(err) {
		t.Fatalf("被拒绝的重新启用让通道恢复了: %v", err)
	}
	// 不低于返佣的费率可以启用。
	mustCode(t, rbPutPassage(t, "op", second.AppID, "stub_channel", 30), 200)
}

// 通道属于调用者看不到的租户时，说明里不带商户与应用标识；平台管理员看得到。
func TestRebateRules_conflictDetailsStayInsideTenant(t *testing.T) {
	requireDB(t)
	app, _ := seedStubMerchant(t, "ISV-RB2", "M-RB2", "A-RB2")
	mustCode(t, rbPutPassage(t, "op", app.AppID, "stub_channel", 25), 200)
	if _, err := db.Exec(context.Background(), `UPDATE pay_passage SET tenant_id=505 WHERE app_id=$1`, app.AppID); err != nil {
		t.Fatal(err)
	}

	hidden := rbSetRebate(t, "op", "ISV-RB2", 30)
	mustCode(t, hidden, 409)
	if msg, _ := hidden.Body["error"].(string); strings.Contains(msg, "M-RB2") || strings.Contains(msg, "A-RB2") || !strings.Contains(msg, "0.25%") {
		t.Fatalf("别的租户的商户 / 应用标识泄露，或缺少费率: %v", hidden.Body)
	}
	shown := rbSetRebate(t, "admin", "ISV-RB2", 30)
	mustCode(t, shown, 409)
	if msg, _ := shown.Body["error"].(string); !strings.Contains(msg, "M-RB2") || !strings.Contains(msg, "A-RB2") {
		t.Fatalf("平台管理员应看到具体通道: %v", shown.Body)
	}
}

// 沙箱不产生返佣；商户不挂服务商也没有返佣：都不受这条约束。
func TestRebateRules_sandboxAndMerchantsWithoutIsvAreExempt(t *testing.T) {
	requireDB(t)
	ctx := context.Background()
	sbx, _ := seedSandboxApp(t, "ISV-RB3", "M-RB3", "A-RB3", "WX_NATIVE")
	if _, err := db.Exec(ctx, `UPDATE pay_isv SET rebate_rate_bps=38 WHERE isv_no='ISV-RB3'`); err != nil {
		t.Fatal(err)
	}
	// 沙箱通道手续费率 0 也可以设，也不挡服务商把返佣调到 40。
	mustCode(t, rbPutPassageWay(t, "op", sbx.AppID, sandbox.IfCode, "WX_NATIVE", 0), 200)
	mustCode(t, rbSetRebate(t, "op", "ISV-RB3", 40), 200)

	// 不挂服务商的商户：任何费率都可以。
	if _, err := db.Exec(ctx, `INSERT INTO pay_merchant (mch_no, mch_name, mch_type, isv_no) VALUES ('M-RB3N','M-RB3N',1,'')`); err != nil {
		t.Fatal(err)
	}
	own, _ := seedApp(t, "M-RB3N", "A-RB3N")
	mustCode(t, rbPutPassage(t, "op", own.AppID, "stub_channel", 0), 200)
}

// 通道手续费率不能低于服务商的返佣费率；改已有通道、重新启用同样检查。
func TestRebateRules_passageCannotUndercutRebate(t *testing.T) {
	requireDB(t)
	app, _ := seedStubMerchant(t, "ISV-RB4", "M-RB4", "A-RB4")
	if _, err := db.Exec(context.Background(), `UPDATE pay_isv SET rebate_rate_bps=38 WHERE isv_no='ISV-RB4'`); err != nil {
		t.Fatal(err)
	}

	low := rbPutPassage(t, "op", app.AppID, "stub_channel", 37)
	mustCode(t, low, 409)
	msg, _ := low.Body["error"].(string)
	if low.Body["code"] != "fee_below_rebate" || !strings.Contains(msg, "0.37%") || !strings.Contains(msg, "0.38%") || !strings.Contains(msg, "ISV-RB4") {
		t.Fatalf("message: %v", low.Body)
	}
	if _, err := loadPassage(context.Background(), app.AppID, "STUB_PAY"); !notFound(err) {
		t.Fatalf("被拒绝的设置建出了通道: %v", err)
	}
	mustCode(t, rbPutPassage(t, "op", app.AppID, "stub_channel", 38), 200)
	mustCode(t, rbPutPassage(t, "op", app.AppID, "stub_channel", 60), 200)
	// 已有通道改低到返佣以下：拒绝，原费率不变。
	mustCode(t, rbPutPassage(t, "op", app.AppID, "stub_channel", 10), 409)
	if p, err := loadPassage(context.Background(), app.AppID, "STUB_PAY"); err != nil || p.RateBps != 60 {
		t.Fatalf("passage after rejected edit: %+v %v", p, err)
	}
}

// 商户换到返佣费率更高的服务商之前，它已有通道的手续费率不能低于新服务商的返佣。
func TestRebateRules_merchantMoveIsChecked(t *testing.T) {
	requireDB(t)
	ctx := context.Background()
	app, _ := seedStubMerchant(t, "ISV-RB5A", "M-RB5", "A-RB5")
	seedISVAndMerchant(t, "ISV-RB5B", "M-RB5X", "stub_channel")
	mustCode(t, rbPutPassage(t, "op", app.AppID, "stub_channel", 20), 200)
	if _, err := db.Exec(ctx, `UPDATE pay_isv SET rebate_rate_bps=38 WHERE isv_no='ISV-RB5B'`); err != nil {
		t.Fatal(err)
	}
	move := func() resp {
		return call(t, testRouter(), "op", http.MethodPut, "/api/pay/admin/merchants/M-RB5", map[string]any{"isvNo": "ISV-RB5B"})
	}

	blocked := move()
	mustCode(t, blocked, 409)
	msg, _ := blocked.Body["error"].(string)
	if blocked.Body["code"] != "rebate_exceeds_fee" || !strings.Contains(msg, "0.20%") || !strings.Contains(msg, "0.38%") {
		t.Fatalf("message: %v", blocked.Body)
	}
	if m, _ := loadMerchant(ctx, "M-RB5"); m.IsvNo != "ISV-RB5A" {
		t.Fatalf("被拒绝的换服务商仍然生效: %s", m.IsvNo)
	}
	// 通道手续费率改成不低于新服务商返佣后，可以换。
	mustCode(t, rbPutPassage(t, "op", app.AppID, "stub_channel", 38), 200)
	mustCode(t, move(), 200)
	if m, _ := loadMerchant(ctx, "M-RB5"); m.IsvNo != "ISV-RB5B" {
		t.Fatalf("isv = %s", m.IsvNo)
	}
}

// 兜底：即使绕过了配置检查（历史数据、直接改库），订单上快照的返佣也不会高于这条通道的手续费，
// 代理商分润从封顶后的返佣里分；手续费率为 0 的通道不产生返佣。
func TestRebateRules_orderSnapshotCapsLegacyRebate(t *testing.T) {
	requireDB(t)
	ctx := context.Background()
	stub.resetLifecycle()
	defer stub.resetLifecycle()
	app, secret := seedStubMerchant(t, "ISV-RB6", "M-RB6", "A-RB6")
	mustCode(t, rbPutPassage(t, "op", app.AppID, "stub_channel", 30), 200)
	// 模拟历史数据：服务商返佣 100，高于通道手续费率 30。
	if _, err := db.Exec(ctx, `UPDATE pay_isv SET rebate_rate_bps=100 WHERE isv_no='ISV-RB6'`); err != nil {
		t.Fatal(err)
	}
	agent := createTestAgent(t, "op", map[string]any{"agentNo": "G-RB6", "agentName": "一级", "isvNo": "ISV-RB6", "rateBps": 50})
	mustCode(t, call(t, testRouter(), "op", http.MethodPut, "/api/pay/admin/merchants/M-RB6/agent", map[string]any{"agentNo": agent}), 200)

	r := partnerRouter()
	mustCode(t, callSigned(t, r, app.AppID, secret, http.MethodPost, "/api/pay/v1/orders", map[string]any{
		"mchOrderNo": "RB6-1", "wayCode": "STUB_PAY", "amount": 100000, "subject": "封顶"}), 200)
	o, err := findOrderByMch(ctx, "M-RB6", "RB6-1")
	if err != nil {
		t.Fatal(err)
	}
	if o.FeeAmount != 300 || o.RebateRateBps != 30 || o.RebateAmount != 300 {
		t.Fatalf("返佣没有按手续费率封顶: fee=%d rebate=%d/%d", o.FeeAmount, o.RebateRateBps, o.RebateAmount)
	}
	if o.RebateAmount > o.FeeAmount {
		t.Fatalf("返佣 %d 高于手续费 %d", o.RebateAmount, o.FeeAmount)
	}
	// 代理商费率 50 也被封顶到 30：分到的不会超过订单上的返佣。
	if o.AgentAmount != 300 || len(o.AgentShares) != 1 || o.AgentShares[0].RateBps != 30 || o.AgentShares[0].Amount != 300 {
		t.Fatalf("代理商分润没有按封顶后的返佣算: %d %+v", o.AgentAmount, o.AgentShares)
	}

	// 手续费率为 0 的通道：配置检查拒绝（返佣 100 > 0）；历史数据里存在时下单也不记返佣、不分润。
	zero, zeroSecret := seedApp(t, "M-RB6", "A-RB6Z")
	mustCode(t, rbPutPassage(t, "op", zero.AppID, "stub_channel", 0), 409)
	if _, err := db.Exec(ctx, `INSERT INTO pay_passage (app_id, mch_no, if_code, way_code, rate_bps)
		VALUES ($1,'M-RB6','stub_channel','STUB_PAY',0)`, zero.AppID); err != nil {
		t.Fatal(err)
	}
	mustCode(t, callSigned(t, r, zero.AppID, zeroSecret, http.MethodPost, "/api/pay/v1/orders", map[string]any{
		"mchOrderNo": "RB6-2", "wayCode": "STUB_PAY", "amount": 100000, "subject": "零费率"}), 200)
	z, err := findOrderByMch(ctx, "M-RB6", "RB6-2")
	if err != nil {
		t.Fatal(err)
	}
	if z.FeeAmount != 0 || z.RebateRateBps != 0 || z.RebateAmount != 0 || z.AgentAmount != 0 || len(z.AgentShares) != 0 {
		t.Fatalf("零手续费订单记了返佣或分润: fee=%d rebate=%d/%d agent=%d %+v", z.FeeAmount, z.RebateRateBps, z.RebateAmount, z.AgentAmount, z.AgentShares)
	}
}
