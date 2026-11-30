// 平台协助退款（specs/031 M1）：平台管理员在控制台代商户给已支付订单退款。
//
// 真实订单原来只能由商户自己的业务系统调开放 API 退款；商户没有开发能力、已被停用、丢了密钥时，
// 平台没有任何入口。这里补上这个入口，但不新增资金逻辑：和开放 API 共用 submitRefund，
// 额度、幂等、手续费／返佣／代理商冲回、渠道调用和恢复 worker 都是同一份实现。
//
// 与开放 API 退款的区别只有四点：
//   - 只有平台管理员能发起，必须写明原因（原因会随渠道的退款消息展示给付款人）；
//   - 商户、应用、商户门户停用时仍可退款——停用后商户系统退不了，正是需要协助的场景；
//   - 退款单号由控制台生成的 requestId 派生（ADM + requestId），重复点击、超时重试落到同一笔；
//   - 下游退款通知：目前默认不发（用户 2026-11-30 决定「协助退款暂时不需要通知」），见 assistedRefundNotifies；
//     打开后发到原订单的 notifyUrl，商户的订单系统才会知道钱已经退了。
package main

import (
	"errors"
	"log"
	"net/http"
	"os"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
)

const (
	assistedRefundDenied = "协助退款只有平台管理员可以操作"
	// 渠道的退款原因上限是 80；按字节算最保守（约 26 个汉字），不管渠道按字符还是按字节数都不会被拒。
	assistedReasonMaxBytes = 80
)

// requestID 由控制台每次打开退款面板时生成（UUID），重复提交靠它去重。
var requestIDRe = regexp.MustCompile(`^[A-Za-z0-9-]{8,64}$`)

// assistedRefundNo 协助退款的商户退款单号：ADM + requestId（去掉连字符）。
// 同一个 requestId 永远得到同一个单号，开放 API 已有的“同商户退款单号即幂等”就能挡住重复退款。
func assistedRefundNo(requestID string) string { return "ADM" + strings.ReplaceAll(requestID, "-", "") }

// adminRefund 管理端看到的退款单：比开放 API 多一个操作人。
type adminRefund struct {
	Refund
	CreatedBy string `json:"createdBy"`
}

func toAdminRefund(r Refund) adminRefund { return adminRefund{Refund: r, CreatedBy: r.CreatedBy} }

// assistedRefundNotifies 协助退款到终态时是否通知商户。默认不通知（用户 2026-11-30：「协助退款暂时不需要通知」）：
// 通知发往原订单的 notifyUrl，而商户的付款回调入口未必认识 orderType=refund（EIS 商店就会 401 拒收，
// 重试 7 次后记失败）。设环境变量 PAY_ASSISTED_REFUND_NOTIFY=on 即可恢复，不用改代码。
// 开放 API 自己发起的退款不受影响，仍按请求里的 notifyUrl 通知。
func assistedRefundNotifies() bool { return os.Getenv("PAY_ASSISTED_REFUND_NOTIFY") == "on" }

// assistedNotifyURL 协助退款单要带的 notifyUrl：开关关闭时为空，退款单就不入下游通知队列。
func assistedNotifyURL(o Order) string {
	if assistedRefundNotifies() {
		return o.NotifyURL
	}
	return ""
}

// merchantNotifyMode 退款到终态时商户会不会收到通知：queued = 会；off = 平台关闭了协助退款通知；none = 订单没有通知地址。
func merchantNotifyMode(notifyURL string) string {
	if notifyURL != "" {
		return "queued"
	}
	if !assistedRefundNotifies() {
		return "off"
	}
	return "none"
}

// handleAdminCreateRefund POST /admin/orders/:payOrderId/refund {requestId, amount, reason}
func handleAdminCreateRefund(c *gin.Context) {
	claims, ok := requirePlatformAdmin(c, assistedRefundDenied)
	if !ok {
		return
	}
	var in struct {
		RequestID string `json:"requestId"`
		Amount    int64  `json:"amount"`
		Reason    string `json:"reason"`
	}
	if c.ShouldBindJSON(&in) != nil || !requestIDRe.MatchString(in.RequestID) || in.Amount <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "requestId（8–64 位字母、数字或连字符）与 amount（分，正整数）必填"})
		return
	}
	reason := strings.TrimSpace(in.Reason)
	if utf8.RuneCountInString(reason) < 2 || len(reason) > assistedReasonMaxBytes {
		c.JSON(http.StatusBadRequest, gin.H{"error": "reason 必填：至少 2 个字，最长 80 字节（约 26 个汉字）。原因会随退款消息展示给付款人，请写简短、对外可见的说明"})
		return
	}

	ctx := c.Request.Context()
	order, err := findOrder(ctx, c.Param("payOrderId"))
	if notFound(err) {
		c.JSON(http.StatusNotFound, gin.H{"error": "支付订单不存在"})
		return
	}
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "查询失败"})
		return
	}
	if denyOtherTenant(c, claims, order.TenantID, "订单") {
		return
	}

	refundNo := assistedRefundNo(in.RequestID)
	replay := func(r Refund) bool { // 同一个 requestId 只能对应同一笔订单、同一个金额
		if r.PayOrderID != order.PayOrderID || r.RefundAmount != in.Amount {
			c.JSON(http.StatusConflict, gin.H{"error": "requestId 已用于另一笔退款，请刷新页面后重试"})
			return false
		}
		c.JSON(http.StatusOK, gin.H{"refund": toAdminRefund(r), "idempotent": true, "merchantNotify": merchantNotifyMode(r.NotifyURL)})
		return true
	}
	existing, ferr := findRefundByMch(ctx, order.MchNo, refundNo)
	if ferr == nil {
		replay(existing)
		return
	}
	if !notFound(ferr) {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "查询失败"})
		return
	}

	mch, err := loadMerchant(ctx, order.MchNo)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "查询失败"})
		return
	}
	refund := Refund{
		RefundOrderID: newOrderID("R"), PayOrderID: order.PayOrderID, MchNo: mch.MchNo,
		IsvNo: mch.IsvNo, AppID: order.AppID, MchRefundNo: refundNo, IfCode: order.IfCode,
		WayCode: order.WayCode, RefundAmount: in.Amount, Reason: reason,
		NotifyURL: assistedNotifyURL(order), TenantID: mch.TenantID, Source: refundSourceAdmin, CreatedBy: claims.Username,
	}
	saved, pending, err := submitRefund(ctx, mch, order, refund)
	if err != nil {
		// 两个相同 requestId 的请求同时到：后到的撞上唯一键，按重放处理而不是报错。
		var re *refundErr
		if errors.As(err, &re) && re.status == http.StatusConflict && strings.Contains(re.msg, "商户退款单号已存在") {
			if dup, derr := findRefundByMch(ctx, order.MchNo, refundNo); derr == nil {
				replay(dup)
				return
			}
		}
		writeRefundErr(c, err)
		return
	}
	log.Printf(`{"event":"assisted_refund","payOrderId":%q,"refundOrderId":%q,"mchNo":%q,"amount":%d,"state":%q,"by":%q}`,
		order.PayOrderID, saved.RefundOrderID, saved.MchNo, saved.RefundAmount, saved.State, claims.Username)
	c.JSON(http.StatusOK, gin.H{"refund": toAdminRefund(saved), "pending": pending, "merchantNotify": merchantNotifyMode(saved.NotifyURL)})
}

// handleAdminListRefunds GET /admin/orders/:payOrderId/refunds：这笔订单的全部退款（含商户自己调 API 发起的），
// 以及控制台退款面板要用的信息：还能退多少、商户会不会收到通知、商户／应用是否已停用。
func handleAdminListRefunds(c *gin.Context) {
	claims, ok := requireOperator(c)
	if !ok {
		return
	}
	ctx := c.Request.Context()
	order, err := findOrder(ctx, c.Param("payOrderId"))
	if notFound(err) {
		c.JSON(http.StatusNotFound, gin.H{"error": "支付订单不存在"})
		return
	}
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "查询失败"})
		return
	}
	if denyOtherTenant(c, claims, order.TenantID, "订单") {
		return
	}
	rows, err := db.Query(ctx, `SELECT `+refundCols+` FROM pay_refund WHERE pay_order_id=$1 ORDER BY created_at`, order.PayOrderID)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "查询失败"})
		return
	}
	defer rows.Close()
	items := []adminRefund{}
	for rows.Next() {
		if r, serr := scanRefund(rows); serr == nil {
			items = append(items, toAdminRefund(r))
		}
	}
	if rows.Err() != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "查询失败"})
		return
	}
	mch, err := loadMerchant(ctx, order.MchNo)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "查询失败"})
		return
	}
	app, err := loadApp(ctx, order.AppID)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "查询失败"})
		return
	}
	// order.RefundAmount 含处理中的退款占着的额度：新退款只能用剩下的。
	var refundable int64
	if order.State == orderSuccess && order.Amount > order.RefundAmount {
		refundable = order.Amount - order.RefundAmount
	}
	c.JSON(http.StatusOK, gin.H{
		"items": items, "refundable": refundable, "notifyUrlSet": order.NotifyURL != "", "notifyEnabled": assistedRefundNotifies(),
		"merchantState": mch.State, "appState": app.State, "settleState": order.SettleState,
		"canRefund": isPlatformAdmin(claims),
	})
}
