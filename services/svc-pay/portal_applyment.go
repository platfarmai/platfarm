// 商户自助进件（specs/032）。
//
// 商户在商户中心自己填进件资料、提交审核。审核、提交渠道、轮询、签约后回填子商户号仍是 applyment.go 那一套，
// 这里不另起状态机，只立住三条边界：
//
//   - 范围：商户只看得到、改得动自己的（mch_no 相同）、自助填写的（source='merchant'）申请单，别的一律当不存在。
//   - 价格：费率与优惠费率活动由平台决定，商户提交的一概不采信（新建按结算规则的标准费率，已有活动的沿用原值）。
//   - 内部信息：响应里没有服务商、租户、审核员和录入人账号，也不回显渠道原始错误。
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5"

	"platfarm/svc-pay/channel"
)

const (
	// portalApplymentMax 每个商户最多留存多少份自助申请单（含已取消的），防止被反复新建塞库。
	portalApplymentMax = 10
	// portalPayloadMax 一次提交的 JSON 上限。图片只传文件编号，资料本身远小于这个数。
	portalPayloadMax = 256 << 10
)

// portalChannelOption 商户可以自助进件的渠道。
type portalChannelOption struct {
	IfCode string `json:"ifCode"`
	Name   string `json:"name"`
}

// portalOnboardingChannels 表单目前只覆盖微信普通服务商。支付宝直付通的资料项不同，先由平台代为录入。
// 是变量而不是常量：测试里要把桩渠道加进来。
var portalOnboardingChannels = []portalChannelOption{{IfCode: "wxpay_partner", Name: "微信支付"}}

// portalChannelStatus 一个渠道现在能不能开始办理；不能就写明原因（给商户看）。
type portalChannelStatus struct {
	portalChannelOption
	CanStart bool   `json:"canStart"`
	Reason   string `json:"reason,omitempty"`
}

// portalExtraKeys 商户可以填的 extra 项（微信进件表单用到的几项），其它键一律丢掉。
var portalExtraKeys = map[string]bool{
	"wx_qualification_type": true, "wx_contact_type": true, "wx_id_card_address": true,
	"wx_contact_id_no": true, "wx_contact_id_valid": true, "web_domain": true, "wx_company_address": true,
}

// portalImageKinds 商户可以上传的证照项。优惠费率活动的补充材料（activity_add*）跟活动走，不由商户传。
var portalImageKinds = map[string]bool{
	"license": true, "id_front": true, "id_back": true, "contact_id_front": true, "contact_id_back": true,
	"storefront": true, "interior": true, "mp_pic": true, "mini_program_pic": true,
	"app_pic": true, "app_pic_2": true, "app_pic_3": true, "app_pic_4": true,
}

// applymentStateLabel 状态的中文名（给商户看的提示用）。
var applymentStateLabel = map[string]string{
	channel.ApplymentDraft: "草稿", channel.ApplymentReviewing: "平台审核中", channel.ApplymentApproved: "平台已通过",
	channel.ApplymentSubmitted: "已提交微信", channel.ApplymentChannelAuditing: "微信审核中",
	channel.ApplymentNeedSign: "待签约", channel.ApplymentNeedVerify: "待验证", channel.ApplymentFinished: "已完成",
	channel.ApplymentRejected: "已驳回", channel.ApplymentCanceled: "已取消",
}

// standardRateBps 微信结算规则的标准费率（万分位）。与控制台表单里的 ruleRateBps 一致；不在表里的按 0.6%。
func standardRateBps(rule string) int {
	switch rule {
	case "711", "746": // 互联网服务
		return 100
	}
	return 60
}

// normalizePortalPayload 把商户提交的资料收拢成平台认可的样子。prev 是库里已有的资料（新建时为 nil）。
//
//   - 费率、优惠费率活动不由商户决定：已有活动（平台补充过）沿用原来的费率、活动与活动补充材料；
//     没有活动就按结算规则写标准费率。
//   - extra 只留表单用到的几项；证照项只收表单上有的，未知的证照项报错，不悄悄丢。
//
// 返回的资料里证件号等敏感字段还是明文，由调用方密封。
func normalizePortalPayload(next channel.Applyment, prev *channel.Applyment) (channel.Applyment, error) {
	for key := range next.Extra {
		if !portalExtraKeys[key] {
			delete(next.Extra, key)
		}
	}
	kept := map[string]string{}
	for kind, id := range next.Images {
		if strings.HasPrefix(kind, "activity_add") {
			continue // 活动补充材料不由商户传：没有活动就不留，有活动沿用平台那边传的
		}
		if !portalImageKinds[kind] {
			return next, fmt.Errorf("不支持的证照项 %q", kind)
		}
		kept[kind] = id
	}
	if prev != nil && prev.Activity.ID != "" {
		next.Rates = prev.Rates
		next.Activity = prev.Activity
		for kind, id := range prev.Images {
			if strings.HasPrefix(kind, "activity_add") {
				kept[kind] = id
			}
		}
	} else {
		next.Activity.ID, next.Activity.DebitBps, next.Activity.CreditBps = "", 0, 0
		next.Rates = nil
		rate := fmt.Sprintf(`[{"way_code":"WX_JSAPI","fee_rate_bps":%d,"settle_cycle":"T1"}]`, standardRateBps(next.Subject.MCC))
		if err := json.Unmarshal([]byte(rate), &next.Rates); err != nil {
			return next, err
		}
	}
	next.Images = kept
	return next, nil
}

// rowQuerier 库连接和事务都满足它：同一段检查既能在事务外展示，也能在事务里做最终裁决。
type rowQuerier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// portalStaticReason 不依赖申请单表的原因：商户状态、有没有服务商、服务商配没配这个渠道、是否已有渠道子商户号。
// 这几项走连接池，所以新建时要放在事务**之前**查：事务占着一条连接，里面不能再去借第二条
// （连接池只有几条时，几个并发新建会互相等死，整个服务跟着卡住）。能开始返回 ""。
func portalStaticReason(ctx context.Context, mch Merchant, ifCode string) (string, error) {
	if mch.State != stateActive {
		return "商户已停用，不能办理进件，请联系平台", nil
	}
	if mch.IsvNo == "" {
		return "你的商户还没有挂到服务商下，请联系平台处理后再办理", nil
	}
	if _, err := loadChannelParams(ctx, "isv", mch.IsvNo, ifCode); err != nil {
		if notFound(err) {
			return "平台还没有开通这个渠道的进件能力，请联系平台", nil
		}
		return "", err
	}
	// 已经有渠道子商户号（含平台手工配的）：不需要再办。
	params, err := loadChannelParams(ctx, "merchant", mch.MchNo, ifCode)
	if err != nil && !notFound(err) {
		return "", err
	}
	if params["sub_mchid"] != "" {
		return "这个渠道已经开通（子商户号 " + params["sub_mchid"] + "），不需要再办理", nil
	}
	return "", nil
}

// portalOpenReason 申请单表里的情形：已有在办或已完成的申请、自助申请单已达上限。查询走 q，
// 新建时它和咨询锁在同一个事务里。能开始返回 ""。
func portalOpenReason(ctx context.Context, q rowQuerier, mch Merchant, ifCode string) (string, error) {
	var state, source string
	err := q.QueryRow(ctx, `SELECT state, source FROM pay_applyment
		WHERE mch_no=$1 AND if_code=$2 AND state <> 'canceled'
		ORDER BY (state='finished') DESC, created_at DESC LIMIT 1`, mch.MchNo, ifCode).Scan(&state, &source)
	switch {
	case err == nil && state == channel.ApplymentFinished:
		return "这个渠道已经开通，不需要再办理", nil
	case err == nil && source == applymentSourceMerchant:
		return "你已经有一份申请在办理中，请在下面的列表里继续（被驳回的请修改后重新提交，不要了的请先取消）", nil
	case err == nil:
		return "平台正在为你办理这个渠道的进件，不需要自己填写，进展请向平台询问", nil
	case !notFound(err):
		return "", err
	}
	var total int
	if err := q.QueryRow(ctx, `SELECT count(*) FROM pay_applyment WHERE mch_no=$1 AND source='merchant'`, mch.MchNo).Scan(&total); err != nil {
		return "", err
	}
	if total >= portalApplymentMax {
		return fmt.Sprintf("自助申请单已达上限（%d 份，含已取消的），请联系平台", portalApplymentMax), nil
	}
	return "", nil
}

// portalCreateLockKey 新建申请单时的咨询锁键：同一商户同一渠道的新建在它上面互斥。
func portalCreateLockKey(mchNo, ifCode string) string { return "applyment:" + mchNo + ":" + ifCode }

func portalChannelStatuses(ctx context.Context, mch Merchant) ([]portalChannelStatus, error) {
	out := make([]portalChannelStatus, 0, len(portalOnboardingChannels))
	for _, opt := range portalOnboardingChannels {
		if _, err := channel.Onboarding(opt.IfCode); err != nil {
			continue // 这个部署没有注册该渠道
		}
		reason, err := portalStaticReason(ctx, mch, opt.IfCode)
		if err == nil && reason == "" {
			reason, err = portalOpenReason(ctx, db, mch, opt.IfCode)
		}
		if err != nil {
			return nil, err
		}
		out = append(out, portalChannelStatus{portalChannelOption: opt, CanStart: reason == "", Reason: reason})
	}
	return out, nil
}

// ── 对外的样子 ───────────────────────────────────────────────

// portalApplymentView 商户能看到的申请单：不含服务商、租户、审核员与录入人账号等平台内部信息。
type portalApplymentView struct {
	ApplymentID  string          `json:"applymentId"`
	IfCode       string          `json:"ifCode"`
	State        string          `json:"state"`
	RejectReason string          `json:"rejectReason"`
	ChannelMsg   string          `json:"channelMsg"`
	SignURL      string          `json:"signUrl"`
	SubMchID     string          `json:"subMchid"`
	Payload      json.RawMessage `json:"payload"`
	Actions      []string        `json:"actions"`
	CreatedAt    time.Time       `json:"createdAt"`
	UpdatedAt    time.Time       `json:"updatedAt"`
}

type portalMediaView struct {
	Kind     string `json:"kind"`
	FileID   string `json:"fileId"`
	Filename string `json:"filename"`
	Mime     string `json:"mime"`
	Size     int    `json:"size"`
}

// portalActions 商户在这个状态下能做什么。商户被停用后只能撤回、取消，不能再改资料或提交。
func portalActions(state string, canWrite bool) []string {
	out := []string{}
	switch state {
	case channel.ApplymentDraft:
		if canWrite {
			out = append(out, "edit", "submit-review")
		}
		out = append(out, "cancel")
	case channel.ApplymentReviewing:
		out = append(out, "withdraw")
	case channel.ApplymentRejected:
		if canWrite {
			out = append(out, "edit")
		}
		out = append(out, "cancel")
	}
	return out
}

func portalViewOf(a ApplymentRow, mch Merchant) portalApplymentView {
	v := portalApplymentView{
		ApplymentID: a.ApplymentID, IfCode: a.IfCode, State: a.State, SubMchID: a.SubMchID,
		Payload: maskedPayload(a.Payload), Actions: portalActions(a.State, mch.State == stateActive),
		CreatedAt: a.CreatedAt, UpdatedAt: a.UpdatedAt,
	}
	if a.State == channel.ApplymentRejected {
		v.RejectReason = a.RejectReason
	}
	// 平台自己提交或轮询渠道失败时 channel_msg 是适配器的原始错误（可能带服务商侧细节，带 platformMsgPrefix 前缀），不给商户看；
	// 渠道审核给的说明（审核中、待验证、待签约、驳回）是写给申请人的，要看。
	if a.State != channel.ApplymentApproved && !strings.HasPrefix(a.ChannelMsg, platformMsgPrefix) {
		v.ChannelMsg = a.ChannelMsg
	}
	if a.State == channel.ApplymentNeedSign || a.State == channel.ApplymentNeedVerify {
		v.SignURL = a.SignURL
	}
	return v
}

// portalApplymentOf 取路径参数指向的申请单：必须是这个商户自己的、自助填写的那种，其它一律当不存在。失败已写响应。
func portalApplymentOf(c *gin.Context, mch Merchant) (ApplymentRow, bool) {
	a, err := findApplyment(c.Request.Context(), c.Param("id"))
	if notFound(err) || (err == nil && (a.MchNo != mch.MchNo || a.Source != applymentSourceMerchant)) {
		c.JSON(http.StatusNotFound, gin.H{"error": "申请单不存在"})
		return ApplymentRow{}, false
	}
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "查询失败"})
		return ApplymentRow{}, false
	}
	return a, true
}

// portalCanWrite 停用的商户不能新建、修改或提交进件。失败已写响应。
func portalCanWrite(c *gin.Context, mch Merchant) bool {
	if mch.State == stateActive {
		return true
	}
	c.JSON(http.StatusForbidden, gin.H{"error": "商户已停用，不能办理进件，请联系平台", "code": "merchant_disabled"})
	return false
}

func logPortalApplyment(c *gin.Context, action, applymentID, mchNo string) {
	log.Printf(`{"event":"portal_applyment","action":%q,"applymentId":%q,"mchNo":%q,"by":%q}`,
		action, applymentID, mchNo, claimsOf(c).Username)
}

// ── 接口 ─────────────────────────────────────────────────────

// handlePortalListApplyments GET /portal/applyments：本商户的自助申请单，和每个渠道现在能不能开始办理。
func handlePortalListApplyments(c *gin.Context) {
	mch, _, ok := portalCaller(c)
	if !ok {
		return
	}
	ctx := c.Request.Context()
	rows, err := db.Query(ctx, `SELECT `+applymentCols+` FROM pay_applyment
		WHERE mch_no=$1 AND source='merchant' ORDER BY created_at DESC LIMIT 50`, mch.MchNo)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "查询失败"})
		return
	}
	defer rows.Close()
	items := []portalApplymentView{}
	for rows.Next() {
		if a, serr := scanApplyment(rows); serr == nil {
			items = append(items, portalViewOf(a, mch))
		}
	}
	rows.Close()
	channels, err := portalChannelStatuses(ctx, mch)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "查询失败"})
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"merchant": gin.H{"mchNo": mch.MchNo, "mchName": mch.MchName},
		"canWrite": mch.State == stateActive,
		"items":    items,
		"channels": channels,
	})
}

// handlePortalGetApplyment GET /portal/applyments/:id：详情 + 已保存的证照清单（不含字节）。
func handlePortalGetApplyment(c *gin.Context) {
	mch, _, ok := portalCaller(c)
	if !ok {
		return
	}
	a, ok := portalApplymentOf(c, mch)
	if !ok {
		return
	}
	media, _ := listMedia(c.Request.Context(), a.ApplymentID, false)
	files := []portalMediaView{}
	for _, m := range media {
		files = append(files, portalMediaView{Kind: m.Kind, FileID: m.FileID, Filename: m.Filename, Mime: m.Mime, Size: m.Size})
	}
	c.JSON(http.StatusOK, gin.H{"applyment": portalViewOf(a, mch), "media": files})
}

// handlePortalCreateApplyment POST /portal/applyments {ifCode, payload}：商户新建草稿。
func handlePortalCreateApplyment(c *gin.Context) {
	mch, _, ok := portalCaller(c)
	if !ok || !portalCanWrite(c, mch) {
		return
	}
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, portalPayloadMax)
	var in struct {
		IfCode  string            `json:"ifCode"`
		Payload channel.Applyment `json:"payload"`
	}
	if c.ShouldBindJSON(&in) != nil || in.IfCode == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "ifCode、payload 必填"})
		return
	}
	known := false
	for _, opt := range portalOnboardingChannels {
		known = known || opt.IfCode == in.IfCode
	}
	if _, err := channel.Onboarding(in.IfCode); err != nil || !known {
		c.JSON(http.StatusBadRequest, gin.H{"error": "这个渠道暂不支持自助进件，请联系平台"})
		return
	}
	payload, err := normalizePortalPayload(in.Payload, nil)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	if problems := applymentProblems(in.IfCode, payload); len(problems) > 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "资料不完整", "problems": problems})
		return
	}
	sealed, err := sealPayload(payload)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "密封资料失败"})
		return
	}
	raw, _ := json.Marshal(sealed)
	id := newOrderID("AP")
	actor := claimsOf(c).Username
	ctx := c.Request.Context()

	// 不依赖申请单表的检查先做，且在事务之外（见 portalStaticReason）。
	reason, err := portalStaticReason(ctx, mch, in.IfCode)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "创建失败"})
		return
	}
	if reason != "" {
		c.JSON(http.StatusConflict, gin.H{"error": reason, "code": "cannot_start"})
		return
	}

	// 同一商户同一渠道的并发新建互斥：先拿锁再查再写，同时到的只会成一份。
	// 用 try 版本：抢不到就直接告诉对方「上一次还在处理」，不排队——排队的请求会占着连接池里的连接干等。
	tx, err := db.Begin(ctx)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "创建失败"})
		return
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var locked bool
	if err := tx.QueryRow(ctx, `SELECT pg_try_advisory_xact_lock(hashtextextended($1, 0))`,
		portalCreateLockKey(mch.MchNo, in.IfCode)).Scan(&locked); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "创建失败"})
		return
	}
	if !locked {
		c.JSON(http.StatusConflict, gin.H{"error": "上一次提交还在处理中，请几秒后刷新页面再看", "code": "busy"})
		return
	}
	reason, err = portalOpenReason(ctx, tx, mch, in.IfCode)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "创建失败"})
		return
	}
	if reason != "" {
		c.JSON(http.StatusConflict, gin.H{"error": reason, "code": "cannot_start"})
		return
	}
	if _, err := tx.Exec(ctx, `INSERT INTO pay_applyment
		(applyment_id, isv_no, mch_no, if_code, business_code, payload, created_by, edited_by, tenant_id, source)
		VALUES ($1,$2,$3,$4,$1,$5,$6,$6,$7,$8)`,
		id, mch.IsvNo, mch.MchNo, in.IfCode, raw, actor, mch.TenantID, applymentSourceMerchant); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "创建失败"})
		return
	}
	if err := tx.Commit(ctx); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "创建失败"})
		return
	}
	if err := storeMedia(ctx, c.GetHeader("Authorization"), id, payload.Images); err != nil {
		_, _ = db.Exec(ctx, `DELETE FROM pay_applyment WHERE applyment_id=$1`, id)
		c.JSON(http.StatusBadGateway, gin.H{"error": "读取上传的图片失败: " + err.Error()})
		return
	}
	logTransition(id, "", channel.ApplymentDraft, "portal:"+actor)
	logPortalApplyment(c, "create", id, mch.MchNo)
	a, _ := findApplyment(ctx, id)
	c.JSON(http.StatusOK, gin.H{"applyment": portalViewOf(a, mch)})
}

// handlePortalUpdateApplyment PUT /portal/applyments/:id {payload}：草稿或被驳回的申请改资料 → 草稿。
func handlePortalUpdateApplyment(c *gin.Context) {
	mch, _, ok := portalCaller(c)
	if !ok {
		return
	}
	a, ok := portalApplymentOf(c, mch)
	if !ok || !portalCanWrite(c, mch) {
		return
	}
	if a.State != channel.ApplymentDraft && a.State != channel.ApplymentRejected {
		c.JSON(http.StatusConflict, gin.H{"error": "当前状态（" + applymentStateLabel[a.State] + "）不能修改资料"})
		return
	}
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, portalPayloadMax)
	var in struct {
		Payload channel.Applyment `json:"payload"`
	}
	if c.ShouldBindJSON(&in) != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "payload 必填"})
		return
	}
	var prev channel.Applyment
	if json.Unmarshal(a.Payload, &prev) != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "读取原资料失败"})
		return
	}
	next := mergePrevSecrets(in.Payload, a.Payload)
	next, err := normalizePortalPayload(next, &prev)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	if problems := applymentProblems(a.IfCode, next); len(problems) > 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "资料不完整", "problems": problems})
		return
	}
	sealed, err := sealPayload(next)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "密封资料失败"})
		return
	}
	raw, _ := json.Marshal(sealed)
	ctx := c.Request.Context()
	plan, err := planMedia(ctx, c.GetHeader("Authorization"), a.ApplymentID, next.Images)
	if err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": "读取上传的图片失败: " + err.Error()})
		return
	}
	actor := claimsOf(c).Username
	// 状态 CAS 与证照写入同一个事务：并发提交审核把状态推走了，这次保存整体作废，证照不会在审核期间被换掉。
	// edited_by：运营已经动过资料（补活动等）的，商户再改也不覆盖，否则「改过资料的人不能自己审核」会被商户的一次编辑洗掉。
	moved, err := saveApplymentEdit(ctx, a.ApplymentID, plan, `UPDATE pay_applyment SET payload=$3, state='draft', reject_reason='', channel_msg='',
		edited_by=CASE WHEN edited_by <> '' AND edited_by <> created_by THEN edited_by ELSE $4 END, updated_at=now()
		WHERE applyment_id=$1 AND state=$2 AND source='merchant'`,
		a.ApplymentID, a.State, raw, actor)
	if errors.Is(err, errMediaChanged) {
		c.JSON(http.StatusConflict, gin.H{"error": "图片正被另一处修改，请刷新后再试"})
		return
	}
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "保存失败"})
		return
	}
	if !moved {
		c.JSON(http.StatusConflict, gin.H{"error": "状态已变化，请刷新后再试"})
		return
	}
	logTransition(a.ApplymentID, a.State, channel.ApplymentDraft, "payload updated by portal:"+actor)
	logPortalApplyment(c, "update", a.ApplymentID, mch.MchNo)
	a, _ = findApplyment(ctx, a.ApplymentID)
	c.JSON(http.StatusOK, gin.H{"applyment": portalViewOf(a, mch)})
}

// portalTransition 商户自己能推动的几个状态流转（提交审核、撤回、取消）：CAS，状态不对就 409。
func portalTransition(c *gin.Context, action string, from []string, to, doing string, needWrite bool) {
	mch, _, ok := portalCaller(c)
	if !ok {
		return
	}
	a, ok := portalApplymentOf(c, mch)
	if !ok || (needWrite && !portalCanWrite(c, mch)) {
		return
	}
	ctx := c.Request.Context()
	moved, err := casApplyment(ctx, a.ApplymentID, from, to)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "更新失败"})
		return
	}
	if !moved {
		c.JSON(http.StatusConflict, gin.H{"error": "当前状态（" + applymentStateLabel[a.State] + "）不能" + doing + "，请刷新后再看"})
		return
	}
	actor := claimsOf(c).Username
	logTransition(a.ApplymentID, a.State, to, "portal:"+actor)
	logPortalApplyment(c, action, a.ApplymentID, mch.MchNo)
	a, _ = findApplyment(ctx, a.ApplymentID)
	c.JSON(http.StatusOK, gin.H{"applyment": portalViewOf(a, mch)})
}

// handlePortalSubmitReview POST /portal/applyments/:id/submit-review：草稿 → 平台审核中。
func handlePortalSubmitReview(c *gin.Context) {
	portalTransition(c, "submit-review", []string{channel.ApplymentDraft}, channel.ApplymentReviewing, "提交审核", true)
}

// handlePortalWithdraw POST /portal/applyments/:id/withdraw：平台审核中 → 草稿，商户想再改改资料时用。
// 平台那边正好点了通过的话，两边抢同一个状态 CAS，只会成一个。
func handlePortalWithdraw(c *gin.Context) {
	portalTransition(c, "withdraw", []string{channel.ApplymentReviewing}, channel.ApplymentDraft, "撤回", false)
}

// handlePortalCancel POST /portal/applyments/:id/cancel：草稿、审核中、被驳回的申请可以取消；已交给微信的不行。
func handlePortalCancel(c *gin.Context) {
	portalTransition(c, "cancel", []string{channel.ApplymentDraft, channel.ApplymentReviewing, channel.ApplymentRejected},
		channel.ApplymentCanceled, "取消", false)
}

// handlePortalApplymentUploadURL POST /portal/applyments/upload-url {filename, mime, size}：转发 svc-file，文件归属商户自己。
func handlePortalApplymentUploadURL(c *gin.Context) {
	mch, _, ok := portalCaller(c)
	if !ok || !portalCanWrite(c, mch) {
		return
	}
	proxyApplymentUpload(c)
}

// handlePortalApplymentMedia GET /portal/applyments/:id/media/:kind：回显已保存的证照原图。
func handlePortalApplymentMedia(c *gin.Context) {
	mch, _, ok := portalCaller(c)
	if !ok {
		return
	}
	a, ok := portalApplymentOf(c, mch)
	if !ok {
		return
	}
	writeApplymentMedia(c, a.ApplymentID)
}

// handlePortalApplymentFile GET /portal/applyment-files/:fileId：保存草稿前预览刚上传的图片（归属判定在 svc-file）。
func handlePortalApplymentFile(c *gin.Context) {
	if _, _, ok := portalCaller(c); !ok {
		return
	}
	previewUploadedFile(c)
}
