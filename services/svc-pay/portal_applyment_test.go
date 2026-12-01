package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5/pgxpool"

	"platfarm/svc-pay/channel"
)

// 商户自助进件（specs/032）。

const paBase = "/api/pay/portal/applyments"

func TestPortalApplyment_bankFieldsSurviveNormalization(t *testing.T) {
	var a channel.Applyment
	if err := json.Unmarshal([]byte(`{"settlement_account":{"bank_branch_id":"001234567890","branch":"示例支行","address_code":"110108"}}`), &a); err != nil {
		t.Fatal(err)
	}
	next, err := normalizePortalPayload(a, nil)
	if err != nil {
		t.Fatal(err)
	}
	if next.SettlementAccount != a.SettlementAccount {
		t.Fatal("商户资料规范化不应丢失联行号、支行名称或独立开户地区")
	}
	// 更新时允许清空联行号，恢复按名称提交，不能自动沿用旧值。
	a.SettlementAccount.BankBranchID = ""
	updated, err := normalizePortalPayload(a, &next)
	if err != nil || updated.SettlementAccount.BankBranchID != "" {
		t.Fatalf("联行号清空未生效: %v", err)
	}
}

// paBind 登记一个商户和它的登录账号（挂在同一个服务商下，服务商配了桩渠道）。
func paBind(t *testing.T, mchNo, user string, userID int) {
	t.Helper()
	seedISVAndMerchant(t, "ISV-PA", mchNo, "stub_channel")
	bindPortal(t, mchNo, user, userID)
}

// paSetup 准备路由、桩文件下载，并把桩渠道加进「可自助进件的渠道」。
func paSetup(t *testing.T, mchNo, user string, userID int) *gin.Engine {
	t.Helper()
	requireDB(t)
	fetchFile = stubFetchFile
	t.Cleanup(func() { fetchFile = stubFetchFile })
	prev := portalOnboardingChannels
	portalOnboardingChannels = []portalChannelOption{{IfCode: "stub_channel", Name: "桩渠道"}}
	t.Cleanup(func() { portalOnboardingChannels = prev })
	paBind(t, mchNo, user, userID)
	return testRouter()
}

// paPayload 商户提交的资料：故意带上商户不该决定的东西（费率、优惠费率活动、活动补充材料、乱写的 extra）。
func paPayload() map[string]any {
	p := samplePayload()
	p["rates"] = []map[string]any{{"way_code": "WX_JSAPI", "fee_rate_bps": 1, "settle_cycle": "T1"}}
	p["activity"] = map[string]any{"id": "20191030111cff5b5e", "debit_bps": 20, "credit_bps": 20}
	p["images"] = map[string]string{"license": "101", "id_front": "102", "id_back": "103", "activity_add": "104"}
	p["extra"] = map[string]string{"evil": "x", "wx_qualification_type": "零售"}
	return p
}

func paCreate(t *testing.T, r *gin.Engine, user string) resp {
	t.Helper()
	return call(t, r, user, http.MethodPost, paBase, map[string]any{"ifCode": "stub_channel", "payload": paPayload()})
}

func paID(t *testing.T, res resp) string {
	t.Helper()
	mustCode(t, res, 200)
	return res.Body["applyment"].(map[string]any)["applymentId"].(string)
}

func paView(t *testing.T, r *gin.Engine, user, id string) map[string]any {
	t.Helper()
	res := call(t, r, user, http.MethodGet, paBase+"/"+id, nil)
	mustCode(t, res, 200)
	return res.Body["applyment"].(map[string]any)
}

func paActions(v map[string]any) string {
	var out []string
	for _, a := range v["actions"].([]any) {
		out = append(out, a.(string))
	}
	return strings.Join(out, ",")
}

func paStoredPayload(t *testing.T, id string) channel.Applyment {
	t.Helper()
	var raw []byte
	if err := db.QueryRow(context.Background(), `SELECT payload FROM pay_applyment WHERE applyment_id=$1`, id).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var a channel.Applyment
	if err := json.Unmarshal(raw, &a); err != nil {
		t.Fatal(err)
	}
	return a
}

// 新建：来源记 merchant、证件号密封；商户填的费率、活动、活动材料、乱写的 extra 一概不采信；响应里没有平台内部信息。
func TestPortalApplyment_createAndPricingNotTrusted(t *testing.T) {
	r := paSetup(t, "M-PA1", "pa1", 4101)
	ctx := context.Background()

	res := call(t, r, "pa1", http.MethodGet, paBase, nil)
	mustCode(t, res, 200)
	chs := res.Body["channels"].([]any)
	if len(chs) != 1 || chs[0].(map[string]any)["canStart"] != true || chs[0].(map[string]any)["ifCode"] != "stub_channel" {
		t.Fatalf("channels: %v", res.Body["channels"])
	}

	res = paCreate(t, r, "pa1")
	id := paID(t, res)
	ap := res.Body["applyment"].(map[string]any)
	if ap["state"] != channel.ApplymentDraft || paActions(ap) != "edit,submit-review,cancel" {
		t.Fatalf("draft view: %v", ap)
	}
	for _, k := range []string{"isvNo", "tenantId", "createdBy", "editedBy", "reviewer", "businessCode", "source", "pollCount", "unexpressed"} {
		if _, has := ap[k]; has {
			t.Fatalf("商户视图不该带平台内部字段 %s: %v", k, ap)
		}
	}
	if got := ap["payload"].(map[string]any)["legal_person"].(map[string]any)["id_no"]; got != "110***1234" {
		t.Fatalf("id_no 要脱敏回显: %v", got)
	}

	var source, createdBy string
	if err := db.QueryRow(ctx, `SELECT source, created_by FROM pay_applyment WHERE applyment_id=$1`, id).Scan(&source, &createdBy); err != nil {
		t.Fatal(err)
	}
	if source != applymentSourceMerchant || createdBy != "pa1" {
		t.Fatalf("source=%s created_by=%s", source, createdBy)
	}
	stored := paStoredPayload(t, id)
	if len(stored.Rates) != 1 || stored.Rates[0].FeeRateBps != 60 || stored.Rates[0].WayCode != "WX_JSAPI" {
		t.Fatalf("费率要按结算规则写标准值，不采信商户填的 1 bps: %+v", stored.Rates)
	}
	if stored.Activity.ID != "" || stored.Activity.DebitBps != 0 || stored.Activity.CreditBps != 0 {
		t.Fatalf("商户不能给自己挂优惠费率活动: %+v", stored.Activity)
	}
	if _, has := stored.Images["activity_add"]; has {
		t.Fatalf("商户不能传活动补充材料: %v", stored.Images)
	}
	if _, has := stored.Extra["evil"]; has || stored.Extra["wx_qualification_type"] != "零售" {
		t.Fatalf("extra 只留表单用到的键: %v", stored.Extra)
	}
	if stored.LegalPerson.IDNo == "110101199001011234" || stored.LegalPerson.IDNo == "" {
		t.Fatalf("证件号要密封落库: %q", stored.LegalPerson.IDNo)
	}
	var media int
	_ = db.QueryRow(ctx, `SELECT count(*) FROM pay_applyment_media WHERE applyment_id=$1`, id).Scan(&media)
	if media != 3 {
		t.Fatalf("media rows = %d, want 3 (activity_add 不该留)", media)
	}

	// 运营台列表标出来源。
	res = call(t, r, "op", http.MethodGet, "/api/pay/admin/applyments?mchNo=M-PA1", nil)
	mustCode(t, res, 200)
	if items := res.Body["items"].([]any); len(items) != 1 || items[0].(map[string]any)["source"] != "merchant" {
		t.Fatalf("admin list: %v", res.Body["items"])
	}
}

// 越权：别的商户、没绑定商户的账号、运营录入的申请单，都看不到也改不了。
func TestPortalApplyment_scope(t *testing.T) {
	r := paSetup(t, "M-PA2", "pa2", 4102)
	paBind(t, "M-PA2B", "pa2b", 4202)
	id := paID(t, paCreate(t, r, "pa2"))

	for _, c := range []struct {
		method, path string
		body         any
	}{
		{http.MethodGet, paBase + "/" + id, nil},
		{http.MethodPut, paBase + "/" + id, map[string]any{"payload": paPayload()}},
		{http.MethodPost, paBase + "/" + id + "/submit-review", nil},
		{http.MethodPost, paBase + "/" + id + "/withdraw", nil},
		{http.MethodPost, paBase + "/" + id + "/cancel", nil},
		{http.MethodGet, paBase + "/" + id + "/media/license", nil},
	} {
		if got := call(t, r, "pa2b", c.method, c.path, c.body); got.Code != 404 {
			t.Fatalf("别的商户 %s %s: %d, want 404 %v", c.method, c.path, got.Code, got.Body)
		}
	}
	// 自己的列表里只有自己的。
	res := call(t, r, "pa2b", http.MethodGet, paBase, nil)
	mustCode(t, res, 200)
	if n := len(res.Body["items"].([]any)); n != 0 {
		t.Fatalf("别人的申请单混进了列表: %v", res.Body["items"])
	}
	// 没绑定商户的账号。
	if got := call(t, r, "nobody", http.MethodGet, paBase, nil); got.Code != 404 || got.Body["code"] != "no_portal" {
		t.Fatalf("nobody: %d %v", got.Code, got.Body)
	}
	// 门户用户不能用 ?mchNo= 偷看别的商户（要 operator 角色）。
	mustCode(t, call(t, r, "pa2b", http.MethodGet, paBase+"?mchNo=M-PA2", nil), 403)

	// 运营录入的申请单：商户看不到，也不能动。
	res = call(t, r, "op", http.MethodPost, "/api/pay/admin/applyments",
		map[string]any{"mchNo": "M-PA2", "ifCode": "stub_channel", "payload": samplePayload()})
	mustCode(t, res, 200)
	opID := res.Body["applyment"].(map[string]any)["applymentId"].(string)
	mustCode(t, call(t, r, "pa2", http.MethodGet, paBase+"/"+opID, nil), 404)
	mustCode(t, call(t, r, "pa2", http.MethodPost, paBase+"/"+opID+"/cancel", nil), 404)
	mustCode(t, call(t, r, "pa2", http.MethodPut, paBase+"/"+opID, map[string]any{"payload": paPayload()}), 404)
	res = call(t, r, "pa2", http.MethodGet, paBase, nil)
	mustCode(t, res, 200)
	if items := res.Body["items"].([]any); len(items) != 1 || items[0].(map[string]any)["applymentId"] != id {
		t.Fatalf("列表里只该有自助填写的那一份: %v", items)
	}
	// 商户没有 operator / reviewer 角色，运营接口对它一律 403。
	mustCode(t, call(t, r, "pa2", http.MethodPost, "/api/pay/admin/applyments/"+id+"/approve", nil), 403)
	mustCode(t, call(t, r, "pa2", http.MethodGet, "/api/pay/admin/applyments", nil), 403)
}

// 同一商户同一渠道同时只有一份在办的申请：并发新建只成一份；取消后可以再建；总数有上限。
func TestPortalApplyment_oneOpenAtATimeAndCap(t *testing.T) {
	r := paSetup(t, "M-PA3", "pa3", 4103)

	const n = 6
	codes := make([]int, n)
	ids := make([]string, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			res := paCreate(t, r, "pa3")
			codes[i] = res.Code
			if res.Code == 200 {
				ids[i] = res.Body["applyment"].(map[string]any)["applymentId"].(string)
			}
		}(i)
	}
	wg.Wait()
	won, lost, winner := 0, 0, ""
	for i, c := range codes {
		switch c {
		case 200:
			won++
			winner = ids[i]
		case 409:
			lost++
		default:
			t.Fatalf("unexpected code %d", c)
		}
	}
	if won != 1 || lost != n-1 {
		t.Fatalf("并发新建应当只成一份：成 %d 败 %d (%v)", won, lost, codes)
	}
	var total int
	_ = db.QueryRow(context.Background(), `SELECT count(*) FROM pay_applyment WHERE mch_no='M-PA3'`).Scan(&total)
	if total != 1 {
		t.Fatalf("库里有 %d 份", total)
	}
	res := paCreate(t, r, "pa3")
	mustCode(t, res, 409)
	if res.Body["code"] != "cannot_start" || !strings.Contains(fmt.Sprint(res.Body["error"]), "办理中") {
		t.Fatalf("重复新建要讲清楚原因: %v", res.Body)
	}

	// 取消后可以再建；累计 portalApplymentMax 份（含已取消）后不再给建。
	mustCode(t, call(t, r, "pa3", http.MethodPost, paBase+"/"+winner+"/cancel", nil), 200)
	for i := 1; i < portalApplymentMax; i++ {
		id := paID(t, paCreate(t, r, "pa3"))
		mustCode(t, call(t, r, "pa3", http.MethodPost, paBase+"/"+id+"/cancel", nil), 200)
	}
	res = paCreate(t, r, "pa3")
	mustCode(t, res, 409)
	if !strings.Contains(fmt.Sprint(res.Body["error"]), "上限") {
		t.Fatalf("到上限要说明: %v", res.Body)
	}
}

// 互斥靠的是数据库咨询锁，不是碰运气：别的事务占着同一把锁时，新建立刻被拒（409 busy），不排队；
// 锁放开后再建就成功。别的商户的锁键不同，不受影响。
// （并发用例只能说明结果，抓不到“没加锁但这次没撞上”；这个用例拆掉锁就会红。）
func TestPortalApplyment_createRefusedWhileTheLockIsHeld(t *testing.T) {
	r := paSetup(t, "M-PA3B", "pa3b", 4113)
	ctx := context.Background()
	tx, err := db.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, portalCreateLockKey("M-PA3B", "stub_channel")); err != nil {
		t.Fatal(err)
	}
	done := make(chan resp, 1)
	go func() { done <- paCreate(t, r, "pa3b") }()
	select {
	case res := <-done:
		if res.Code != 409 || res.Body["code"] != "busy" {
			t.Fatalf("锁被别人占着，新建应当立刻 409 busy：%d %v", res.Code, res.Body)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("锁被别人占着，新建不该排队干等（会占着连接池里的连接）")
	}
	var n int
	_ = db.QueryRow(ctx, `SELECT count(*) FROM pay_applyment WHERE mch_no='M-PA3B'`).Scan(&n)
	if n != 0 {
		t.Fatalf("被拒的新建不该留下申请单: %d", n)
	}
	// 别的商户的锁键不同，不受影响。
	paBind(t, "M-PA3C", "pa3c", 4115)
	mustCode(t, paCreate(t, r, "pa3c"), 200)

	if err := tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	mustCode(t, paCreate(t, r, "pa3b"), 200)
}

// 连接池收小到 4 条（生产机核数少，默认池就是这么大）时，并发新建不能把整个服务卡死：
// 事务里占着连接，就不能再去借第二条连接；抢不到锁的请求也不能占着连接干等。
func TestPortalApplyment_concurrentCreateDoesNotStarveThePool(t *testing.T) {
	r := paSetup(t, "M-PA3D", "pa3d", 4116)
	ctx := context.Background()
	cfg, err := pgxpool.ParseConfig(os.Getenv("PAY_TEST_DATABASE_URL"))
	if err != nil {
		t.Fatal(err)
	}
	cfg.MaxConns = 4
	small, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	prev := db
	db = small
	// 卡死时 Close 会一直等连接归还，放到后台，别连带把测试进程拖死。
	t.Cleanup(func() { db = prev; go small.Close() })

	const n = 8
	codes := make([]int, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			codes[i] = paCreate(t, r, "pa3d").Code
		}(i)
	}
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("并发新建把连接池占死了：事务里不能再去借别的连接，抢不到锁的也不能占着连接等")
	}
	won := 0
	for _, c := range codes {
		if c == 200 {
			won++
		} else if c != 409 {
			t.Fatalf("unexpected code %d in %v", c, codes)
		}
	}
	if won != 1 {
		t.Fatalf("应当只成一份: %v", codes)
	}
}

// 不能开始的各种原因：都明确告诉商户，并且后端新建同样拒绝。
func TestPortalApplyment_cannotStartReasons(t *testing.T) {
	r := paSetup(t, "M-PA4", "pa4", 4104)
	ctx := context.Background()
	reasonOf := func(user string) (bool, string) {
		res := call(t, r, user, http.MethodGet, paBase, nil)
		mustCode(t, res, 200)
		chs := res.Body["channels"].([]any)
		if len(chs) != 1 {
			t.Fatalf("channels: %v", chs)
		}
		ch := chs[0].(map[string]any)
		reason, _ := ch["reason"].(string)
		return ch["canStart"] == true, reason
	}
	mustBlocked := func(user, want string) {
		t.Helper()
		ok, reason := reasonOf(user)
		if ok || !strings.Contains(reason, want) {
			t.Fatalf("canStart=%v reason=%q, want 含 %q", ok, reason, want)
		}
		res := paCreate(t, r, user)
		if res.Code != 409 && res.Code != 403 {
			t.Fatalf("新建应当被拒绝: %d %v", res.Code, res.Body)
		}
	}

	// 运营已经在为商户办理。
	res := call(t, r, "op", http.MethodPost, "/api/pay/admin/applyments",
		map[string]any{"mchNo": "M-PA4", "ifCode": "stub_channel", "payload": samplePayload()})
	mustCode(t, res, 200)
	opID := res.Body["applyment"].(map[string]any)["applymentId"].(string)
	mustBlocked("pa4", "平台正在为你办理")
	mustCode(t, call(t, r, "op", http.MethodPost, "/api/pay/admin/applyments/"+opID+"/cancel", nil), 200)
	if ok, reason := reasonOf("pa4"); !ok {
		t.Fatalf("取消后应当能办: %q", reason)
	}

	// 已经有渠道子商户号（哪怕是平台手工配的）。
	sealed, err := mustSealParams(map[string]string{"sub_mchid": "1900000999"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(ctx, `INSERT INTO pay_channel_config (owner_type, owner_id, if_code, if_params)
		VALUES ('merchant','M-PA4','stub_channel',$1)`, sealed); err != nil {
		t.Fatal(err)
	}
	mustBlocked("pa4", "已经开通")
	if _, err := db.Exec(ctx, `DELETE FROM pay_channel_config WHERE owner_type='merchant' AND owner_id='M-PA4'`); err != nil {
		t.Fatal(err)
	}

	// 服务商没配这个渠道。
	if _, err := db.Exec(ctx, `INSERT INTO pay_isv (isv_no, isv_name) VALUES ('ISV-PA-NOCFG','x') ON CONFLICT DO NOTHING`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(ctx, `UPDATE pay_merchant SET isv_no='ISV-PA-NOCFG' WHERE mch_no='M-PA4'`); err != nil {
		t.Fatal(err)
	}
	mustBlocked("pa4", "还没有开通这个渠道")

	// 商户没挂服务商。
	if _, err := db.Exec(ctx, `UPDATE pay_merchant SET isv_no='' WHERE mch_no='M-PA4'`); err != nil {
		t.Fatal(err)
	}
	mustBlocked("pa4", "还没有挂到服务商")

	// 商户被停用：不能新建、改、提交、传图；能看、能撤回、能取消。
	if _, err := db.Exec(ctx, `UPDATE pay_merchant SET isv_no='ISV-PA', state='disabled' WHERE mch_no='M-PA4'`); err != nil {
		t.Fatal(err)
	}
	mustBlocked("pa4", "已停用")
	got := call(t, r, "pa4", http.MethodGet, paBase, nil)
	if got.Body["canWrite"] != false {
		t.Fatalf("canWrite: %v", got.Body["canWrite"])
	}
	mustCode(t, call(t, r, "pa4", http.MethodPost, paBase+"/upload-url",
		map[string]any{"filename": "a.jpg", "mime": "image/jpeg", "size": 10}), 403)
}

// 停用的商户手里已经有的申请单：只能撤回、取消，不能改、不能提交。
func TestPortalApplyment_disabledMerchantKeepsOnlyRetreat(t *testing.T) {
	r := paSetup(t, "M-PA4B", "pa4b", 4114)
	id := paID(t, paCreate(t, r, "pa4b"))
	if _, err := db.Exec(context.Background(), `UPDATE pay_merchant SET state='disabled' WHERE mch_no='M-PA4B'`); err != nil {
		t.Fatal(err)
	}
	v := paView(t, r, "pa4b", id)
	if paActions(v) != "cancel" {
		t.Fatalf("停用后只剩取消: %v", v["actions"])
	}
	mustCode(t, call(t, r, "pa4b", http.MethodPut, paBase+"/"+id, map[string]any{"payload": paPayload()}), 403)
	mustCode(t, call(t, r, "pa4b", http.MethodPost, paBase+"/"+id+"/submit-review", nil), 403)
	mustCode(t, call(t, r, "pa4b", http.MethodPost, paBase+"/"+id+"/cancel", nil), 200)
}

// 完整生命周期：草稿 → 提交审核 → 撤回改资料 → 再提交 → 平台审核员通过并提交渠道 → 签约 → 完成。
func TestPortalApplyment_lifecycle(t *testing.T) {
	r := paSetup(t, "M-PA5", "pa5", 4105)
	ctx := context.Background()
	id := paID(t, paCreate(t, r, "pa5"))

	res := call(t, r, "pa5", http.MethodPost, paBase+"/"+id+"/submit-review", nil)
	mustCode(t, res, 200)
	v := res.Body["applyment"].(map[string]any)
	if v["state"] != channel.ApplymentReviewing || paActions(v) != "withdraw" {
		t.Fatalf("reviewing view: %v", v)
	}
	// 审核中：不能改资料，不能重复提交。
	mustCode(t, call(t, r, "pa5", http.MethodPut, paBase+"/"+id, map[string]any{"payload": paPayload()}), 409)
	mustCode(t, call(t, r, "pa5", http.MethodPost, paBase+"/"+id+"/submit-review", nil), 409)

	// 撤回 → 改资料 → 再提交。
	res = call(t, r, "pa5", http.MethodPost, paBase+"/"+id+"/withdraw", nil)
	mustCode(t, res, 200)
	if res.Body["applyment"].(map[string]any)["state"] != channel.ApplymentDraft {
		t.Fatalf("withdraw: %v", res.Body)
	}
	p := paPayload()
	p["subject"].(map[string]any)["short_name"] = "改过的店"
	mustCode(t, call(t, r, "pa5", http.MethodPut, paBase+"/"+id, map[string]any{"payload": p}), 200)
	if got := paStoredPayload(t, id); got.Subject.ShortName != "改过的店" {
		t.Fatalf("资料没改上: %q", got.Subject.ShortName)
	}
	mustCode(t, call(t, r, "pa5", http.MethodPost, paBase+"/"+id+"/submit-review", nil), 200)

	// 商户自己不能审核；平台审核员（不是录入人）通过，系统随即提交渠道。
	mustCode(t, call(t, r, "pa5", http.MethodPost, "/api/pay/admin/applyments/"+id+"/approve", nil), 403)
	stub.setView(channel.ApplymentView{})
	res = call(t, r, "reviewer", http.MethodPost, "/api/pay/admin/applyments/"+id+"/approve", paToken(t, r, "op", id))
	mustCode(t, res, 200)
	if res.Body["applyment"].(map[string]any)["state"] != channel.ApplymentSubmitted {
		t.Fatalf("approve: %v", res.Body)
	}

	// 已交给渠道：商户不能撤回、取消、改，也看不到不该看的东西。
	v = paView(t, r, "pa5", id)
	if v["state"] != channel.ApplymentSubmitted || paActions(v) != "" || v["signUrl"] != "" {
		t.Fatalf("submitted view: %v", v)
	}
	mustCode(t, call(t, r, "pa5", http.MethodPost, paBase+"/"+id+"/withdraw", nil), 409)
	mustCode(t, call(t, r, "pa5", http.MethodPost, paBase+"/"+id+"/cancel", nil), 409)
	mustCode(t, call(t, r, "pa5", http.MethodPut, paBase+"/"+id, map[string]any{"payload": p}), 409)

	// 渠道要求签约：商户拿到签约链接。
	stub.setView(channel.ApplymentView{State: channel.ApplymentNeedSign, RawState: "APPLYMENT_STATE_TO_BE_SIGNED", SignURL: "https://sign/pa5"})
	mustCode(t, call(t, r, "op", http.MethodPost, "/api/pay/admin/applyments/"+id+"/sync", nil), 200)
	v = paView(t, r, "pa5", id)
	if v["state"] != channel.ApplymentNeedSign || v["signUrl"] != "https://sign/pa5" {
		t.Fatalf("need_sign view: %v", v)
	}
	// 完成：看到子商户号，签约链接不再给；渠道也不能再新建。
	stub.setView(channel.ApplymentView{State: channel.ApplymentFinished, RawState: "APPLYMENT_STATE_FINISHED", SubMchID: "1900005"})
	mustCode(t, call(t, r, "op", http.MethodPost, "/api/pay/admin/applyments/"+id+"/sync", nil), 200)
	v = paView(t, r, "pa5", id)
	if v["state"] != channel.ApplymentFinished || v["subMchid"] != "1900005" || v["signUrl"] != "" {
		t.Fatalf("finished view: %v", v)
	}
	params, err := loadChannelParams(ctx, "merchant", "M-PA5", "stub_channel")
	if err != nil || params["sub_mchid"] != "1900005" {
		t.Fatalf("子商户号没有回填: %v %v", params, err)
	}
	res = call(t, r, "pa5", http.MethodGet, paBase, nil)
	ch := res.Body["channels"].([]any)[0].(map[string]any)
	if ch["canStart"] != false || !strings.Contains(fmt.Sprint(ch["reason"]), "已经开通") {
		t.Fatalf("开通后不能再办: %v", ch)
	}
}

// 驳回：商户看到原因，改完重新提交；审核通过后原因不再展示；平台自己提交渠道失败的原始错误不给商户看。
func TestPortalApplyment_rejectAndRawChannelErrorHidden(t *testing.T) {
	r := paSetup(t, "M-PA6", "pa6", 4106)
	id := paID(t, paCreate(t, r, "pa6"))
	mustCode(t, call(t, r, "pa6", http.MethodPost, paBase+"/"+id+"/submit-review", nil), 200)

	res := call(t, r, "reviewer", http.MethodPost, "/api/pay/admin/applyments/"+id+"/reject", map[string]any{"reason": "营业执照照片不清晰，请重拍"})
	mustCode(t, res, 200)
	v := paView(t, r, "pa6", id)
	if v["state"] != channel.ApplymentRejected || v["rejectReason"] != "营业执照照片不清晰，请重拍" || paActions(v) != "edit,cancel" {
		t.Fatalf("rejected view: %v", v)
	}
	mustCode(t, call(t, r, "pa6", http.MethodPut, paBase+"/"+id, map[string]any{"payload": paPayload()}), 200)
	v = paView(t, r, "pa6", id)
	if v["state"] != channel.ApplymentDraft || v["rejectReason"] != "" {
		t.Fatalf("改完回到草稿并清掉原因: %v", v)
	}
	mustCode(t, call(t, r, "pa6", http.MethodPost, paBase+"/"+id+"/submit-review", nil), 200)

	// 平台提交渠道失败：留在 approved，channel_msg 是适配器的原始错误，商户看不到。
	stub.mu.Lock()
	stub.submitErr = fmt.Errorf("wxpay 401 SIGN_ERROR sp_mchid=1900000109")
	stub.mu.Unlock()
	t.Cleanup(func() { stub.mu.Lock(); stub.submitErr = nil; stub.mu.Unlock() })
	res = call(t, r, "reviewer", http.MethodPost, "/api/pay/admin/applyments/"+id+"/approve", paToken(t, r, "op", id))
	mustCode(t, res, 200)
	if res.Body["channelError"] == nil {
		t.Fatalf("应当提交渠道失败: %v", res.Body)
	}
	v = paView(t, r, "pa6", id)
	if v["state"] != channel.ApplymentApproved || v["channelMsg"] != "" || paActions(v) != "" {
		t.Fatalf("approved view 不该带渠道原始错误: %v", v)
	}
	raw, _ := json.Marshal(v)
	if strings.Contains(string(raw), "1900000109") {
		t.Fatalf("泄露了服务商商户号: %s", raw)
	}
}

// 优惠费率活动由平台决定：运营给申请单补了活动以后，商户再改资料也改不掉，活动补充材料也不会被冲掉。
func TestPortalApplyment_operatorActivitySurvivesMerchantEdit(t *testing.T) {
	r := paSetup(t, "M-PA8", "pa8", 4108)
	ctx := context.Background()
	id := paID(t, paCreate(t, r, "pa8"))

	// 运营在控制台给这份申请单补活动（费率 0.38%）和活动补充材料。
	p := samplePayload()
	p["rates"] = []map[string]any{{"way_code": "WX_JSAPI", "fee_rate_bps": 38, "settle_cycle": "T1"}}
	p["activity"] = map[string]any{"id": "20191030111cff5b5e", "debit_bps": 38, "credit_bps": 38}
	p["images"] = map[string]string{"license": "101", "id_front": "102", "id_back": "103", "activity_add": "104"}
	mustCode(t, call(t, r, "op", http.MethodPut, "/api/pay/admin/applyments/"+id, map[string]any{"payload": p}), 200)

	// 此后 104 号文件只有运营拥有：商户的 token 取不到。商户改资料时不该再去拉它。
	fetchFile = func(ctx context.Context, bearer, fileID string) (fetchedFile, error) {
		if fileID == "104" {
			return fetchedFile{}, fmt.Errorf("文件 104 不归当前账号")
		}
		return stubFetchFile(ctx, bearer, fileID)
	}
	mine := paPayload() // 商户还是照旧提交 1 bps 与 20 bps 的活动
	mine["subject"].(map[string]any)["short_name"] = "商户改的名字"
	mustCode(t, call(t, r, "pa8", http.MethodPut, paBase+"/"+id, map[string]any{"payload": mine}), 200)

	got := paStoredPayload(t, id)
	if got.Subject.ShortName != "商户改的名字" {
		t.Fatalf("商户的修改没有保存: %q", got.Subject.ShortName)
	}
	if got.Activity.ID != "20191030111cff5b5e" || got.Activity.DebitBps != 38 || got.Activity.CreditBps != 38 {
		t.Fatalf("运营补的活动被冲掉了: %+v", got.Activity)
	}
	if len(got.Rates) != 1 || got.Rates[0].FeeRateBps != 38 {
		t.Fatalf("费率被冲掉了: %+v", got.Rates)
	}
	if got.Images["activity_add"] != "104" {
		t.Fatalf("活动补充材料被冲掉了: %v", got.Images)
	}
	var n int
	_ = db.QueryRow(ctx, `SELECT count(*) FROM pay_applyment_media WHERE applyment_id=$1 AND kind='activity_add'`, id).Scan(&n)
	if n != 1 {
		t.Fatalf("activity_add 证照行没了")
	}
}

// 校验：缺项逐条列出；未知证照项、过大的请求、非法渠道都拒绝。
func TestPortalApplyment_validation(t *testing.T) {
	r := paSetup(t, "M-PA9", "pa9", 4109)

	bad := paPayload()
	delete(bad, "contact")
	res := call(t, r, "pa9", http.MethodPost, paBase, map[string]any{"ifCode": "stub_channel", "payload": bad})
	mustCode(t, res, 400)
	if probs, _ := res.Body["problems"].([]any); len(probs) == 0 {
		t.Fatalf("要逐条列出问题: %v", res.Body)
	}

	odd := paPayload()
	odd["images"] = map[string]string{"license": "101", "id_front": "102", "id_back": "103", "shell": "105"}
	res = call(t, r, "pa9", http.MethodPost, paBase, map[string]any{"ifCode": "stub_channel", "payload": odd})
	mustCode(t, res, 400)
	if !strings.Contains(fmt.Sprint(res.Body["error"]), "shell") {
		t.Fatalf("未知证照项要报出来: %v", res.Body)
	}

	huge := paPayload()
	huge["subject"].(map[string]any)["name"] = strings.Repeat("字", 100<<10)
	mustCode(t, call(t, r, "pa9", http.MethodPost, paBase, map[string]any{"ifCode": "stub_channel", "payload": huge}), 400)

	mustCode(t, call(t, r, "pa9", http.MethodPost, paBase, map[string]any{"ifCode": "wxpay_partner", "payload": paPayload()}), 400)
	mustCode(t, call(t, r, "pa9", http.MethodPost, paBase, map[string]any{"payload": paPayload()}), 400)

	// 失败的新建不留半份申请单。
	var n int
	_ = db.QueryRow(context.Background(), `SELECT count(*) FROM pay_applyment WHERE mch_no='M-PA9'`).Scan(&n)
	if n != 0 {
		t.Fatalf("失败的新建留下了 %d 份", n)
	}
	// 图片拉取失败：新建回滚。
	fetchFile = func(context.Context, string, string) (fetchedFile, error) { return fetchedFile{}, fmt.Errorf("boom") }
	mustCode(t, paCreate(t, r, "pa9"), 502)
	_ = db.QueryRow(context.Background(), `SELECT count(*) FROM pay_applyment WHERE mch_no='M-PA9'`).Scan(&n)
	if n != 0 {
		t.Fatalf("图片拉取失败应当回滚，找到 %d 份", n)
	}
}

// 敏感字段：回显脱敏；改资料时留空或原样回传掩码沿用原值，填新值才换。
func TestPortalApplyment_secretsKeptOnEdit(t *testing.T) {
	r := paSetup(t, "M-PA10", "pa10", 4110)
	id := paID(t, paCreate(t, r, "pa10"))

	p := paPayload()
	p["legal_person"].(map[string]any)["id_no"] = ""
	p["settlement_account"].(map[string]any)["account_no"] = "" // 留空 = 沿用原来的完整账号
	mustCode(t, call(t, r, "pa10", http.MethodPut, paBase+"/"+id, map[string]any{"payload": p}), 200)
	stored := paStoredPayload(t, id)
	idNo, err := open(stored.LegalPerson.IDNo)
	if err != nil || idNo != "110101199001011234" {
		t.Fatalf("证件号应当沿用原值: %q %v", idNo, err)
	}
	acct, err := open(stored.SettlementAccount.AccountNo)
	if err != nil || acct != "6225881234567890" {
		t.Fatalf("账号应当沿用原值: %q %v", acct, err)
	}

	p = paPayload()
	p["legal_person"].(map[string]any)["id_no"] = "110101199202022345"
	mustCode(t, call(t, r, "pa10", http.MethodPut, paBase+"/"+id, map[string]any{"payload": p}), 200)
	stored = paStoredPayload(t, id)
	if idNo, _ = open(stored.LegalPerson.IDNo); idNo != "110101199202022345" {
		t.Fatalf("填了新值应当换掉: %q", idNo)
	}
}

// 运营「商户视角」：带 ?mchNo= 就能替商户办；录入人记运营自己，双人复核照样生效。
func TestPortalApplyment_operatorViewAs(t *testing.T) {
	r := paSetup(t, "M-PA11", "pa11", 4111)

	res := call(t, r, "reviewer", http.MethodPost, paBase+"?mchNo=M-PA11",
		map[string]any{"ifCode": "stub_channel", "payload": paPayload()})
	id := paID(t, res)
	var createdBy, source string
	if err := db.QueryRow(context.Background(), `SELECT created_by, source FROM pay_applyment WHERE applyment_id=$1`, id).Scan(&createdBy, &source); err != nil {
		t.Fatal(err)
	}
	if createdBy != "reviewer" || source != applymentSourceMerchant {
		t.Fatalf("created_by=%s source=%s", createdBy, source)
	}
	mustCode(t, call(t, r, "reviewer", http.MethodPost, paBase+"/"+id+"/submit-review?mchNo=M-PA11", nil), 200)
	// 录入的人自己不能审核（平台管理员除外）。
	got := call(t, r, "reviewer", http.MethodPost, "/api/pay/admin/applyments/"+id+"/approve", nil)
	if got.Code != 403 {
		t.Fatalf("录入人不能自己审核: %d %v", got.Code, got.Body)
	}
	// 没有 operator 角色的人带 mchNo 进不来。
	mustCode(t, call(t, r, "nobody", http.MethodGet, paBase+"?mchNo=M-PA11", nil), 403)
	// 商户本人看得到运营代办的这份（来源都是 merchant）。
	if v := paView(t, r, "pa11", id); v["state"] != channel.ApplymentReviewing {
		t.Fatalf("商户本人视角: %v", v)
	}
}

// 证照：商户能回看自己的图片，别人不能；保存前能预览刚上传的；上传链接校验大小与文件名。
func TestPortalApplyment_media(t *testing.T) {
	r := paSetup(t, "M-PA12", "pa12", 4121)
	paBind(t, "M-PA12B", "pa12b", 4122)
	id := paID(t, paCreate(t, r, "pa12"))

	w := callRaw(t, r, "pa12", http.MethodGet, paBase+"/"+id+"/media/license")
	if w.Code != 200 || w.Body.String() != "JPG101" || w.Header().Get("Content-Type") != "image/jpeg" {
		t.Fatalf("media: %d %q %q", w.Code, w.Body.String(), w.Header().Get("Content-Type"))
	}
	if w.Header().Get("Cache-Control") != "private, no-store" {
		t.Fatalf("证件照不能被缓存: %q", w.Header().Get("Cache-Control"))
	}
	if w = callRaw(t, r, "pa12", http.MethodGet, paBase+"/"+id+"/media/nope"); w.Code != 404 {
		t.Fatalf("不存在的证照项: %d", w.Code)
	}
	if w = callRaw(t, r, "pa12b", http.MethodGet, paBase+"/"+id+"/media/license"); w.Code != 404 {
		t.Fatalf("别的商户看证照: %d", w.Code)
	}
	if w = callRaw(t, r, "pa12", http.MethodGet, "/api/pay/portal/applyment-files/101"); w.Code != 200 {
		t.Fatalf("预览刚上传的图片: %d", w.Code)
	}
	if w = callRaw(t, r, "pa12", http.MethodGet, "/api/pay/portal/applyment-files/abc"); w.Code != 400 {
		t.Fatalf("文件编号必须是数字: %d", w.Code)
	}
	if w = callRaw(t, r, "nobody", http.MethodGet, "/api/pay/portal/applyment-files/101"); w.Code != 404 {
		t.Fatalf("没绑定商户的账号不能用预览: %d", w.Code)
	}
	mustCode(t, call(t, r, "pa12", http.MethodPost, paBase+"/upload-url", map[string]any{"mime": "image/jpeg", "size": 10}), 400)
	mustCode(t, call(t, r, "pa12", http.MethodPost, paBase+"/upload-url",
		map[string]any{"filename": "big.jpg", "mime": "image/jpeg", "size": 3 << 20}), 400)

	// 详情里的证照清单不带渠道 media_id。
	res := call(t, r, "pa12", http.MethodGet, paBase+"/"+id, nil)
	mustCode(t, res, 200)
	media := res.Body["media"].([]any)
	if len(media) != 3 {
		t.Fatalf("media: %v", media)
	}
	if _, has := media[0].(map[string]any)["mediaId"]; has {
		t.Fatalf("渠道 media_id 不给商户: %v", media[0])
	}
}
