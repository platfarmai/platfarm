package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	"platfarm/svc-pay/channel"
)

// 商户自助进件的加固（独立评审发现的几处）：
// 证照与状态 CAS 同一个事务、批准绑定内容版本、商户编辑洗不掉运营的 edited_by、
// 平台自己的错误不给商户看、upload-url 限制请求体。

// paToken 审核员打开详情时看到的版本令牌（updatedAt）：商户自助的申请单批准时必须带。
func paToken(t *testing.T, r *gin.Engine, user, id string) map[string]any {
	t.Helper()
	res := call(t, r, user, http.MethodGet, "/api/pay/admin/applyments/"+id, nil)
	mustCode(t, res, 200)
	return map[string]any{"updatedAt": res.Body["applyment"].(map[string]any)["updatedAt"]}
}

// 批准绑定内容版本：审核员看页面期间，商户撤回、改资料、再提交，状态又回到审核中；
// 旧页面点通过必须被拒，不然批准的是没看过的内容。商户自助的申请单不带令牌也不行。
func TestPortalApplyment_approveBoundToVersion(t *testing.T) {
	r := paSetup(t, "M-PH1", "ph1", 4301)
	id := paID(t, paCreate(t, r, "ph1"))
	admin := "/api/pay/admin/applyments/" + id
	mustCode(t, call(t, r, "ph1", http.MethodPost, paBase+"/"+id+"/submit-review", nil), 200)

	stale := paToken(t, r, "op", id) // 审核员打开了详情
	mustCode(t, call(t, r, "ph1", http.MethodPost, paBase+"/"+id+"/withdraw", nil), 200)
	p := paPayload()
	p["subject"].(map[string]any)["short_name"] = "审核期间被换掉的店名"
	mustCode(t, call(t, r, "ph1", http.MethodPut, paBase+"/"+id, map[string]any{"payload": p}), 200)
	mustCode(t, call(t, r, "ph1", http.MethodPost, paBase+"/"+id+"/submit-review", nil), 200)

	mustCode(t, call(t, r, "reviewer", http.MethodPost, admin+"/approve", stale), 409)
	mustCode(t, call(t, r, "reviewer", http.MethodPost, admin+"/approve", nil), 400)
	mustCode(t, call(t, r, "reviewer", http.MethodPost, admin+"/approve", map[string]any{"updatedAt": "昨天"}), 400)
	if st := paView(t, r, "ph1", id)["state"]; st != channel.ApplymentReviewing {
		t.Fatalf("被拒后仍应在审核中: %v", st)
	}

	stub.setView(channel.ApplymentView{})
	res := call(t, r, "reviewer", http.MethodPost, admin+"/approve", paToken(t, r, "op", id)) // 重新打开、核对后
	mustCode(t, res, 200)
	if res.Body["applyment"].(map[string]any)["state"] != channel.ApplymentSubmitted {
		t.Fatalf("approve: %v", res.Body)
	}
}

// 证照与状态 CAS 同一个事务：另一个请求在状态变化之前就规划好了新证照，保存时状态已经被推走，
// 整体作废、证照不变；状态符合时同样的保存会生效。
func TestPortalApplyment_staleEditDoesNotTouchMedia(t *testing.T) {
	r := paSetup(t, "M-PH2", "ph2", 4302)
	ctx := context.Background()
	id := paID(t, paCreate(t, r, "ph2"))
	mustCode(t, call(t, r, "ph2", http.MethodPost, paBase+"/"+id+"/submit-review", nil), 200) // 已不是草稿

	images := paPayload()["images"].(map[string]string)
	images["license"] = "201"
	plan, err := planMedia(ctx, "Bearer x", id, images)
	if err != nil {
		t.Fatal(err)
	}
	moved, err := saveApplymentEdit(ctx, id, plan,
		`UPDATE pay_applyment SET updated_at=now() WHERE applyment_id=$1 AND state=$2`, id, channel.ApplymentDraft)
	if err != nil || moved {
		t.Fatalf("状态已变化，应当整体作废: moved=%v err=%v", moved, err)
	}
	license := func() string {
		var f string
		_ = db.QueryRow(ctx, `SELECT file_id FROM pay_applyment_media WHERE applyment_id=$1 AND kind='license'`, id).Scan(&f)
		return f
	}
	if got := license(); got != "101" {
		t.Fatalf("证照被偷偷换了: %q", got)
	}

	moved, err = saveApplymentEdit(ctx, id, plan,
		`UPDATE pay_applyment SET updated_at=now() WHERE applyment_id=$1 AND state=$2`, id, channel.ApplymentReviewing)
	if err != nil || !moved {
		t.Fatalf("状态符合时应当保存: moved=%v err=%v", moved, err)
	}
	if got := license(); got != "201" {
		t.Fatalf("证照没换上: %q", got)
	}

	// 规划之后、落库之前，别处把「不用重新取」的那张图换了：整体作废。
	plan2, err := planMedia(ctx, "Bearer x", id, images) // license 已是 201 → 记入 same
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(ctx, `UPDATE pay_applyment_media SET file_id='999' WHERE applyment_id=$1 AND kind='license'`, id); err != nil {
		t.Fatal(err)
	}
	if moved, err = saveApplymentEdit(ctx, id, plan2,
		`UPDATE pay_applyment SET updated_at=now() WHERE applyment_id=$1`, id); moved || err != errMediaChanged {
		t.Fatalf("应当报图片被改: moved=%v err=%v", moved, err)
	}
}

// 商户改资料不能洗掉运营的 edited_by（否则「改过资料的人不能自己审核」被商户的一次编辑绕过）；
// 商户自己改的，edited_by 记商户自己。
func TestPortalApplyment_merchantEditKeepsOperatorsEditedBy(t *testing.T) {
	r := paSetup(t, "M-PH3", "ph3", 4303)
	ctx := context.Background()
	id := paID(t, paCreate(t, r, "ph3"))
	editedBy := func() string {
		var by string
		_ = db.QueryRow(ctx, `SELECT edited_by FROM pay_applyment WHERE applyment_id=$1`, id).Scan(&by)
		return by
	}

	if _, err := db.Exec(ctx, `UPDATE pay_applyment SET edited_by='op-a' WHERE applyment_id=$1`, id); err != nil {
		t.Fatal(err)
	}
	mustCode(t, call(t, r, "ph3", http.MethodPut, paBase+"/"+id, map[string]any{"payload": paPayload()}), 200)
	if got := editedBy(); got != "op-a" {
		t.Fatalf("商户的编辑洗掉了运营的 edited_by: %q", got)
	}

	if _, err := db.Exec(ctx, `UPDATE pay_applyment SET edited_by='' WHERE applyment_id=$1`, id); err != nil {
		t.Fatal(err)
	}
	mustCode(t, call(t, r, "ph3", http.MethodPut, paBase+"/"+id, map[string]any{"payload": paPayload()}), 200)
	if got := editedBy(); got != "ph3" {
		t.Fatalf("商户自己改的应当记商户: %q", got)
	}
}

// 平台自己轮询渠道失败时的原始错误：运营台看得到（带前缀），商户看不到；渠道给申请人的说明照常给。
func TestPortalApplyment_pollErrorsAreNotShownToMerchant(t *testing.T) {
	r := paSetup(t, "M-PH4", "ph4", 4304)
	ctx := context.Background()
	id := paID(t, paCreate(t, r, "ph4"))
	admin := "/api/pay/admin/applyments/" + id
	mustCode(t, call(t, r, "ph4", http.MethodPost, paBase+"/"+id+"/submit-review", nil), 200)
	stub.setView(channel.ApplymentView{})
	mustCode(t, call(t, r, "reviewer", http.MethodPost, admin+"/approve", paToken(t, r, "op", id)), 200)

	stub.mu.Lock()
	stub.queryErr = fmt.Errorf("wxpay 502 sp_mchid=1900000109 dial tcp 10.0.0.8")
	stub.mu.Unlock()
	t.Cleanup(func() { stub.mu.Lock(); stub.queryErr = nil; stub.mu.Unlock() })
	_ = call(t, r, "op", http.MethodPost, admin+"/sync", nil) // 失败，原始错误写进 channel_msg

	var msg, state string
	if err := db.QueryRow(ctx, `SELECT channel_msg, state FROM pay_applyment WHERE applyment_id=$1`, id).Scan(&msg, &state); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(msg, platformMsgPrefix) || !strings.Contains(msg, "1900000109") || state != channel.ApplymentSubmitted {
		t.Fatalf("运营台应能看到带前缀的原始错误: state=%s msg=%q", state, msg)
	}
	v := paView(t, r, "ph4", id)
	raw, _ := json.Marshal(v)
	if v["channelMsg"] != "" || strings.Contains(string(raw), "1900000109") {
		t.Fatalf("商户不该看到平台的原始错误: %s", raw)
	}

	// 渠道给申请人的说明：照常给商户。
	stub.mu.Lock()
	stub.queryErr = nil
	stub.mu.Unlock()
	stub.setView(channel.ApplymentView{State: channel.ApplymentSubmitted, RawState: "APPLYMENT_STATE_AUDITING", Message: "资料审核中，请耐心等待"})
	mustCode(t, call(t, r, "op", http.MethodPost, admin+"/sync", nil), 200)
	if v := paView(t, r, "ph4", id); v["channelMsg"] != "资料审核中，请耐心等待" {
		t.Fatalf("渠道给申请人的说明应当照常展示: %v", v["channelMsg"])
	}
}

// upload-url 只收文件名、类型、大小：请求体有上限，超大的 JSON 直接 400，不吃内存也不转发。
func TestPortalApplyment_uploadURLBodyIsCapped(t *testing.T) {
	r := paSetup(t, "M-PH5", "ph5", 4305)
	huge := map[string]any{"filename": strings.Repeat("a", 20000), "mime": "image/png", "size": 10}
	mustCode(t, call(t, r, "ph5", http.MethodPost, paBase+"/upload-url", huge), 400)
}
