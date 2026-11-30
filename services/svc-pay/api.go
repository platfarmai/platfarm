// 商户开放 API。身份来自 app token（网关已验 scope），资金类请求另验商户签名：
// 头 X-Pay-App-Id / X-Pay-Timestamp / X-Pay-Nonce / X-Pay-Signature。
package main

import (
	"context"
	"crypto/hmac"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5"

	"platfarm/svc-pay/channel"
	"platfarm/svc-pay/channel/sandbox"
)

const (
	sigWindow   = 5 * time.Minute
	nonceTTL    = 10 * time.Minute
	orderTTL    = 2 * time.Hour
	maxBodyByte = 1 << 20
)

// signedApp 校验商户签名并返回应用与其商户。失败已写响应。
func signedApp(c *gin.Context, body []byte) (App, Merchant, bool) {
	appID := c.GetHeader("X-Pay-App-Id")
	ts := c.GetHeader("X-Pay-Timestamp")
	nonce := c.GetHeader("X-Pay-Nonce")
	sig := c.GetHeader("X-Pay-Signature")
	if appID == "" || ts == "" || nonce == "" || sig == "" {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "缺少签名头"})
		return App{}, Merchant{}, false
	}
	sec, err := strconv.ParseInt(ts, 10, 64)
	if err != nil {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "时间戳非法"})
		return App{}, Merchant{}, false
	}
	when := time.Unix(sec, 0)
	if d := time.Since(when); d > sigWindow || d < -time.Minute {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "时间戳超出窗口"})
		return App{}, Merchant{}, false
	}
	app, err := loadApp(c.Request.Context(), appID)
	if err != nil || app.State != stateActive {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "应用不存在或已停用"})
		return App{}, Merchant{}, false
	}
	secret, err := open(app.AppSecret)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "读取应用密钥失败"})
		return App{}, Merchant{}, false
	}
	want := signPayload(secret, appID, ts, nonce, c.Request.Method, c.Request.URL.RequestURI(), string(body))
	if !hmac.Equal([]byte(want), []byte(sig)) {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "签名不匹配"})
		return App{}, Merchant{}, false
	}
	fresh, err := rememberNonce(c.Request.Context(), appID, nonce)
	if err != nil {
		// 防重放存储不可用时拒绝，而不是放行。
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "防重放校验暂不可用，请稍后重试"})
		return App{}, Merchant{}, false
	}
	if !fresh {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "重复请求"})
		return App{}, Merchant{}, false
	}
	mch, err := loadMerchant(c.Request.Context(), app.MchNo)
	if err != nil || mch.State != stateActive {
		c.JSON(http.StatusForbidden, gin.H{"error": "商户不存在或已停用"})
		return App{}, Merchant{}, false
	}
	// app token 最长有效 1 小时；仅停止签发还不够，已停用门户的商户在此立即拒绝。
	p, err := loadPortalByMch(c.Request.Context(), mch.MchNo)
	if err != nil && !notFound(err) {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "商户访问状态暂不可用"})
		return App{}, Merchant{}, false
	}
	if err == nil && p.State != stateActive {
		c.JSON(http.StatusForbidden, gin.H{"error": "商户登录与 API 访问已停用，请联系平台", "code": "portal_disabled"})
		return App{}, Merchant{}, false
	}
	return app, mch, true
}

// rememberNonce 记录一次性随机串，已见过返回 false。Redis 出错返回 error（调用方拒绝请求）；
// 没配 Redis 时用进程内缓存——单副本有效，多副本必须配 Redis。
func rememberNonce(ctx context.Context, appID, nonce string) (bool, error) {
	if rdb == nil {
		return localNonces.remember(appID+":"+nonce, nonceTTL), nil
	}
	return rdb.SetNX(ctx, "pay:nonce:"+appID+":"+nonce, "1", nonceTTL).Result()
}

type nonceCache struct {
	mu   sync.Mutex
	seen map[string]time.Time
}

var localNonces = &nonceCache{seen: map[string]time.Time{}}

func (n *nonceCache) remember(key string, ttl time.Duration) bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	now := time.Now()
	if exp, ok := n.seen[key]; ok && now.Before(exp) {
		return false
	}
	if len(n.seen) > 50000 {
		for k, exp := range n.seen {
			if now.After(exp) {
				delete(n.seen, k)
			}
		}
	}
	n.seen[key] = now.Add(ttl)
	return true
}

type createOrderIn struct {
	MchOrderNo   string            `json:"mchOrderNo"`
	WayCode      string            `json:"wayCode"`
	Amount       int64             `json:"amount"`
	Currency     string            `json:"currency"`
	Subject      string            `json:"subject"`
	Body         string            `json:"body"`
	ClientIP     string            `json:"clientIp"`
	NotifyURL    string            `json:"notifyUrl"`
	ReturnURL    string            `json:"returnUrl"`
	ExtParam     string            `json:"extParam"`
	ChannelExtra map[string]string `json:"channelExtra"`
}

func handleCreateOrder(c *gin.Context) {
	body, err := io.ReadAll(io.LimitReader(c.Request.Body, maxBodyByte))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "读取请求失败"})
		return
	}
	app, mch, ok := signedApp(c, body)
	if !ok {
		return
	}
	var in createOrderIn
	if json.Unmarshal(body, &in) != nil || in.MchOrderNo == "" || in.WayCode == "" || in.Subject == "" || in.Amount <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "mchOrderNo、wayCode、subject、amount 必填且金额为正"})
		return
	}
	if in.NotifyURL != "" && !validNotifyURL(in.NotifyURL) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "notifyUrl 必须是公网 https 地址"})
		return
	}
	ctx := c.Request.Context()
	passage, err := loadPassage(ctx, app.AppID, in.WayCode)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "该应用未配置此支付方式"})
		return
	}
	ch, err := channel.Get(passage.IfCode)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	provider, sub, err := resolveParams(ctx, mch, passage.IfCode)
	if err != nil {
		c.JSON(http.StatusConflict, gin.H{"error": "渠道参数未配置: " + err.Error()})
		return
	}
	if miss := missingChannelParams(mch, passage.IfCode, provider, sub); miss != "" {
		c.JSON(http.StatusConflict, gin.H{"error": miss, "code": "channel_params_incomplete"})
		return
	}

	exp := time.Now().Add(orderTTL)
	// 不动真钱的渠道（沙箱）：手续费照算给商户看，但没有返佣、没有代理商分润。
	simulated := channel.Simulated(passage.IfCode)
	rebateBps := 0
	if !simulated {
		baseBps := merchantRebateRate(ctx, mch) // 商户单独设了就用它，否则跟随服务商
		// 渠道返佣出自它收的手续费，不会比这条通道的手续费率还高（rebate_rules.go）：配置时有检查，
		// 这里再封一次，历史数据或绕过检查的修改也不会记出多余的返佣，代理商分润也从封顶后的返佣里分。
		if rebateBps = capRebateBps(baseBps, passage.RateBps); rebateBps != baseBps {
			log.Printf(`{"event":"rebate_capped","mchNo":%q,"isvNo":%q,"appId":%q,"wayCode":%q,"rebateBps":%d,"feeRateBps":%d}`,
				mch.MchNo, mch.IsvNo, app.AppID, in.WayCode, baseBps, passage.RateBps)
		}
	}
	order := Order{
		PayOrderID: newOrderID("P"), MchNo: mch.MchNo, IsvNo: mch.IsvNo, AppID: app.AppID,
		MchType: mch.MchType, MchOrderNo: in.MchOrderNo, IfCode: passage.IfCode, WayCode: in.WayCode,
		Amount: in.Amount, Currency: or(in.Currency, "CNY"), FeeRateBps: passage.RateBps,
		FeeAmount: feeAmount(in.Amount, passage.RateBps), Subject: in.Subject, Body: in.Body,
		ClientIP: in.ClientIP, NotifyURL: in.NotifyURL, ReturnURL: in.ReturnURL,
		ExtParam: in.ExtParam, ExpiredAt: &exp, TenantID: mch.TenantID,
		RebateRateBps: rebateBps, RebateAmount: feeAmount(in.Amount, rebateBps),
	}
	// 代理商分润随订单快照；算不出来就不下单——漏记的分润事后补不回来。
	if !simulated {
		order.AgentNo, order.AgentAmount, order.AgentShares, err = orderAgentPlan(ctx, mch, in.Amount, rebateBps)
	}
	if err != nil {
		log.Printf("order agent plan %s: %v", mch.MchNo, err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "建单失败"})
		return
	}
	if len(in.ChannelExtra) > 0 {
		extra, _ := json.Marshal(in.ChannelExtra)
		order.ChannelExtra = string(extra)
	}
	saved, dup, err := insertOrder(ctx, order)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "建单失败"})
		return
	}
	// 幂等：同商户订单号已存在且已下过单，直接返回，不再次调用渠道。
	if dup && saved.State != orderCreated {
		c.JSON(http.StatusOK, gin.H{"order": saved, "idempotent": true})
		return
	}
	// 之后一律用库里的那一行：状态推进是 CAS，必须从落库后的 created 出发
	// （用本地还没有 state 的结构体去推进，渠道结果会被静默丢掉）。
	order = saved
	if dup && order.ExpiredAt != nil && order.ExpiredAt.Before(time.Now()) {
		c.JSON(http.StatusConflict, gin.H{"error": "订单已过期，请换商户订单号重新下单", "order": saved})
		return
	}
	var expireAt time.Time
	if order.ExpiredAt != nil {
		expireAt = *order.ExpiredAt
	}

	res, err := ch.Pay(ctx, channel.PayIn{
		PayOrderID: order.PayOrderID, WayCode: order.WayCode, Amount: order.Amount,
		Currency: order.Currency, Subject: order.Subject, Body: order.Body, ClientIP: order.ClientIP,
		NotifyURL: publicNotifyURL(order.IfCode, order.PayOrderID), ChannelExtra: in.ChannelExtra,
		ExpireAt: expireAt, Provider: provider, Sub: sub,
	})
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	// 同步即终态的渠道（如付款码）也在这里记台账 / 入通知，不能只靠回调。
	saved, err = applyOrderResult(ctx, order, res)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "更新订单失败"})
		return
	}
	if foldOrderState(res) == "" {
		// UNKNOWN：渠道超时或状态不明，不动订单，交给补单查询。
		c.JSON(http.StatusOK, gin.H{"order": saved, "pending": true})
		return
	}
	c.JSON(http.StatusOK, gin.H{"order": saved, "credential": res.Credential})
}

func handleCloseOrder(c *gin.Context) {
	body, err := io.ReadAll(io.LimitReader(c.Request.Body, maxBodyByte))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "读取请求失败"})
		return
	}
	app, mch, ok := signedApp(c, body)
	if !ok {
		return
	}
	mchOrderNo := c.Param("mchOrderNo")
	if mchOrderNo == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "mchOrderNo 必填"})
		return
	}
	ctx := c.Request.Context()
	order, err := findOrderByMch(ctx, app.MchNo, mchOrderNo)
	if notFound(err) {
		c.JSON(http.StatusNotFound, gin.H{"error": "订单不存在"})
		return
	}
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "查询失败"})
		return
	}
	if order.State == orderClosed || order.State == orderFailed {
		c.JSON(http.StatusOK, gin.H{"order": order, "idempotent": true})
		return
	}
	if order.State != orderCreated && order.State != orderPaying {
		c.JSON(http.StatusConflict, gin.H{"error": "订单状态 " + order.State + " 不可关闭"})
		return
	}
	ch, err := channel.Get(order.IfCode)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	provider, sub, err := resolveParams(ctx, mch, order.IfCode)
	if err != nil {
		c.JSON(http.StatusConflict, gin.H{"error": "渠道参数未配置"})
		return
	}
	ref := orderRef(order, provider, sub)
	if err := ch.Close(ctx, ref); err != nil {
		// 关单失败最常见的原因是已经付了：查一次，已支付就如实推进并告诉商户。
		if res, qerr := ch.Query(ctx, ref); qerr == nil && res.State == channel.StateSuccess {
			if paid, aerr := applyOrderResult(ctx, order, res); aerr == nil {
				c.JSON(http.StatusConflict, gin.H{"error": "订单已支付，不能关闭", "order": paid})
				return
			}
		}
		c.JSON(http.StatusBadGateway, gin.H{"error": err.Error()})
		return
	}
	if _, err := casOrder(ctx, order.PayOrderID, order.State, orderClosed, "", "", "CLOSED", "商户关单"); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "关单失败"})
		return
	}
	order, _ = findOrder(ctx, order.PayOrderID)
	c.JSON(http.StatusOK, gin.H{"order": order})
}

// handleMockOrder POST /v1/orders/:mchOrderNo/mock（scope pay.order.create）。
// 仅在 PAY_SANDBOX=on 且订单归属 sandbox 渠道时生效，供合作方联调立即推进支付终态与下游通知，
// 绝不允许作用于任何真实渠道订单。
func handleMockOrder(c *gin.Context) {
	body, err := io.ReadAll(io.LimitReader(c.Request.Body, maxBodyByte))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "读取请求失败"})
		return
	}
	app, _, ok := signedApp(c, body)
	if !ok {
		return
	}
	if _, err := channel.Get(sandbox.IfCode); err != nil {
		c.JSON(http.StatusForbidden, gin.H{"error": "沙箱渠道未启用"})
		return
	}
	var in struct {
		State string `json:"state"`
	}
	if len(body) > 0 && json.Unmarshal(body, &in) != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请求体必须是合法 JSON"})
		return
	}
	if in.State == "" {
		in.State = orderSuccess
	}
	if in.State != orderSuccess && in.State != orderFailed {
		c.JSON(http.StatusBadRequest, gin.H{"error": "state 只能是 success 或 failed"})
		return
	}
	ctx := c.Request.Context()
	order, err := findOrderByMch(ctx, app.MchNo, c.Param("mchOrderNo"))
	if notFound(err) {
		c.JSON(http.StatusNotFound, gin.H{"error": "订单不存在"})
		return
	}
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "查询失败"})
		return
	}
	if order.IfCode != sandbox.IfCode {
		c.JSON(http.StatusBadRequest, gin.H{"error": "仅 sandbox 渠道订单可模拟支付结果"})
		return
	}
	if order.State == in.State {
		c.JSON(http.StatusOK, gin.H{"order": order, "idempotent": true})
		return
	}
	if order.State != orderCreated && order.State != orderPaying {
		c.JSON(http.StatusConflict, gin.H{"error": "订单状态 " + order.State + " 不可模拟支付"})
		return
	}
	res := sandbox.Paid(order.PayOrderID, order.Amount)
	if in.State == orderFailed {
		res = sandbox.Failed(order.PayOrderID)
	}
	saved, err := applyOrderResult(ctx, order, res)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "更新订单失败"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"order": saved})
}

// reconcileOrder 向渠道查一次未终态订单，按确定结果推进（见 applyOrderResult）。
func reconcileOrder(ctx context.Context, order Order) (Order, error) {
	if order.State != orderCreated && order.State != orderPaying {
		return order, nil
	}
	ch, err := channel.Get(order.IfCode)
	if err != nil {
		return order, err
	}
	mch, err := loadMerchant(ctx, order.MchNo)
	if err != nil {
		return order, err
	}
	provider, sub, err := resolveParams(ctx, mch, order.IfCode)
	if err != nil {
		return order, err
	}
	res, err := ch.Query(ctx, orderRef(order, provider, sub))
	if err != nil {
		return order, err
	}
	return applyOrderResult(ctx, order, res)
}

// orderRef 查单 / 关单时交给渠道的定位信息。
func orderRef(o Order, provider, sub map[string]string) channel.OrderRef {
	return channel.OrderRef{
		PayOrderID: o.PayOrderID, ChannelOrderNo: o.ChannelOrderNo, WayCode: o.WayCode,
		Amount: o.Amount, CreatedAt: o.CreatedAt, Provider: provider, Sub: sub,
	}
}

var errAmountMismatch = errors.New("渠道金额与本地单据不一致")

// applyOrderResult 按渠道结果推进支付单，只认确定结果：
//   - UNKNOWN 不动；WAITING 只把 created 推到 paying；
//   - SUCCESS / FAIL 把未终态的单推到终态（台账、下游通知同事务）；
//   - 已关闭 / 已失败的单收到确定的 SUCCESS：钱已经收了，推进到 success 并标 LATE_PAYMENT，
//     商户会收到成功通知（可再走退款），而不是被静默吞掉。
//
// 渠道报告的成功金额与订单不符时不推进，返回 errAmountMismatch。
func applyOrderResult(ctx context.Context, o Order, res channel.Result) (Order, error) {
	if res.State == channel.StateSuccess && res.Amount != 0 && res.Amount != o.Amount {
		log.Printf(`{"event":"order_amount_mismatch","payOrderId":%q,"order":%d,"channel":%d}`, o.PayOrderID, o.Amount, res.Amount)
		return o, errAmountMismatch
	}
	to := foldOrderState(res)
	var err error
	switch {
	case to == "":
	case o.State == orderCreated || o.State == orderPaying:
		if to != orderPaying {
			_, err = finishOrder(ctx, o.PayOrderID, o.State, to, res.ChannelOrderNo, res.ChannelUser, res.ErrCode, res.ErrMsg)
		} else if o.State == orderCreated {
			_, err = casOrder(ctx, o.PayOrderID, orderCreated, orderPaying, res.ChannelOrderNo, res.ChannelUser, "", "")
		}
	case to == orderSuccess && (o.State == orderClosed || o.State == orderFailed):
		var late bool
		late, err = finishOrder(ctx, o.PayOrderID, o.State, orderSuccess, res.ChannelOrderNo, res.ChannelUser,
			"LATE_PAYMENT", "订单已"+o.State+"后渠道确认已支付")
		if late {
			log.Printf(`{"event":"late_payment","payOrderId":%q,"from":%q,"amount":%d}`, o.PayOrderID, o.State, o.Amount)
		}
	}
	if err != nil {
		return o, err
	}
	return findOrder(ctx, o.PayOrderID)
}

// applyRefundResult 按渠道结果推进退款单：UNKNOWN 保持原状态（created 由 worker 用原退款单号重提，
// 渠道按单号幂等），只记下原因；WAITING 把 created 推到 processing；SUCCESS / FAIL 进终态。
func applyRefundResult(ctx context.Context, r Refund, res channel.Result) (Refund, error) {
	if res.State == channel.StateSuccess && res.Amount != 0 && res.Amount != r.RefundAmount {
		log.Printf(`{"event":"refund_amount_mismatch","refundOrderId":%q,"refund":%d,"channel":%d}`, r.RefundOrderID, r.RefundAmount, res.Amount)
		return r, errAmountMismatch
	}
	to := foldRefundState(res)
	var err error
	switch {
	case r.State != refundCreated && r.State != refundProcessing:
	case to == "":
		_, err = db.Exec(ctx, `UPDATE pay_refund SET err_code=$2, err_msg=$3, updated_at=now()
			WHERE refund_order_id=$1 AND state IN ('created','processing')`, r.RefundOrderID, res.ErrCode, trunc(res.ErrMsg, 500))
	case to == refundProcessing:
		if r.State == refundCreated {
			_, err = casRefund(ctx, r.RefundOrderID, refundCreated, refundProcessing, res.ChannelOrderNo, res.ErrCode, trunc(res.ErrMsg, 500))
		}
	default:
		_, err = finishRefund(ctx, r.RefundOrderID, r.State, to, res.ChannelOrderNo, res.ErrCode, trunc(res.ErrMsg, 500))
	}
	if err != nil {
		return r, err
	}
	return findRefund(ctx, r.RefundOrderID)
}

func handleQueryOrder(c *gin.Context) {
	app, _, ok := signedApp(c, nil)
	if !ok {
		return
	}
	mchOrderNo := c.Param("mchOrderNo")
	o, err := findOrderByMch(c.Request.Context(), app.MchNo, mchOrderNo)
	if notFound(err) {
		c.JSON(http.StatusNotFound, gin.H{"error": "订单不存在"})
		return
	}
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "查询失败"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"order": o})
}

// handleQueryRefund GET /v1/refunds/:mchRefundNo（scope pay.refund.query）。
// 只读本地状态：处理中的退款由 refundWorker 每分钟向渠道查询推进，这里不替商户打渠道。
func handleQueryRefund(c *gin.Context) {
	app, _, ok := signedApp(c, nil)
	if !ok {
		return
	}
	r, err := findRefundByMch(c.Request.Context(), app.MchNo, c.Param("mchRefundNo"))
	if notFound(err) {
		c.JSON(http.StatusNotFound, gin.H{"error": "退款单不存在"})
		return
	}
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "查询失败"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"refund": r})
}

type createRefundIn struct {
	MchOrderNo   string `json:"mchOrderNo"`
	MchRefundNo  string `json:"mchRefundNo"`
	RefundAmount int64  `json:"refundAmount"`
	Reason       string `json:"reason"`
	NotifyURL    string `json:"notifyUrl"`
}

func handleCreateRefund(c *gin.Context) {
	body, err := io.ReadAll(io.LimitReader(c.Request.Body, maxBodyByte))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "读取请求失败"})
		return
	}
	app, mch, ok := signedApp(c, body)
	if !ok {
		return
	}
	var in createRefundIn
	if json.Unmarshal(body, &in) != nil || in.MchOrderNo == "" || in.MchRefundNo == "" || in.RefundAmount <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "mchOrderNo、mchRefundNo、refundAmount 必填"})
		return
	}
	if in.NotifyURL != "" && !validNotifyURL(in.NotifyURL) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "notifyUrl 必须是公网 https 地址"})
		return
	}
	ctx := c.Request.Context()
	if existing, ferr := findRefundByMch(ctx, mch.MchNo, in.MchRefundNo); ferr == nil {
		c.JSON(http.StatusOK, gin.H{"refund": existing, "idempotent": true})
		return
	}
	order, err := findOrderByMch(ctx, mch.MchNo, in.MchOrderNo)
	if notFound(err) {
		c.JSON(http.StatusNotFound, gin.H{"error": "支付订单不存在"})
		return
	}
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "查询失败"})
		return
	}
	if order.AppID != app.AppID {
		c.JSON(http.StatusForbidden, gin.H{"error": "订单不属于该应用"})
		return
	}
	refund := Refund{
		RefundOrderID: newOrderID("R"), PayOrderID: order.PayOrderID, MchNo: mch.MchNo,
		IsvNo: mch.IsvNo, AppID: app.AppID, MchRefundNo: in.MchRefundNo, IfCode: order.IfCode,
		WayCode: order.WayCode, RefundAmount: in.RefundAmount, Reason: in.Reason,
		NotifyURL: in.NotifyURL, TenantID: mch.TenantID, Source: refundSourceAPI,
	}
	saved, pending, err := submitRefund(ctx, mch, order, refund)
	if err != nil {
		writeRefundErr(c, err)
		return
	}
	if pending {
		c.JSON(http.StatusOK, gin.H{"refund": saved, "pending": true})
		return
	}
	c.JSON(http.StatusOK, gin.H{"refund": saved})
}

// refundErr 提交退款过程中带 HTTP 状态的业务错误。开放 API 退款与平台协助退款共用 submitRefund，
// 各自把它写成响应。
type refundErr struct {
	status int
	msg    string
}

func (e *refundErr) Error() string { return e.msg }

func writeRefundErr(c *gin.Context, err error) {
	var re *refundErr
	if errors.As(err, &re) {
		c.JSON(re.status, gin.H{"error": re.msg})
		return
	}
	c.JSON(http.StatusInternalServerError, gin.H{"error": "退款失败"})
}

// submitRefund 退款的共用核心：占额度落退款单 → 调渠道 → 按渠道结果推进。开放 API 退款与平台协助退款都走它，
// 额度、幂等、手续费／返佣／代理商冲回、渠道调用与恢复 worker 因此只有一份实现（specs/031）。
// refund 由调用方填好（含 Source、CreatedBy、NotifyURL）；pending=true 表示渠道结果未知，由 refundWorker 继续推进。
func submitRefund(ctx context.Context, mch Merchant, order Order, refund Refund) (Refund, bool, error) {
	ch, err := channel.Get(order.IfCode)
	if err != nil {
		return Refund{}, false, &refundErr{http.StatusBadRequest, err.Error()}
	}
	provider, sub, err := resolveParams(ctx, mch, order.IfCode)
	if err != nil {
		return Refund{}, false, &refundErr{http.StatusConflict, "渠道参数未配置"}
	}
	saved, err := createRefund(ctx, refund)
	if err != nil {
		return Refund{}, false, &refundErr{http.StatusConflict, err.Error()}
	}
	res, err := ch.Refund(ctx, channel.RefundIn{
		RefundOrderID: saved.RefundOrderID, PayOrderID: order.PayOrderID,
		PayAmount: order.Amount, RefundAmount: saved.RefundAmount, Reason: saved.Reason,
		NotifyURL: publicNotifyURL(order.IfCode, saved.RefundOrderID), Provider: provider, Sub: sub,
	})
	if err != nil {
		// 适配器在发出请求前就拒绝了（参数或能力问题）：渠道侧没有这笔退款，确定失败并退回额度。
		_, _ = finishRefund(ctx, saved.RefundOrderID, refundCreated, refundFailed, "", "SYS", trunc(err.Error(), 500))
		return Refund{}, false, &refundErr{http.StatusBadGateway, err.Error()}
	}
	saved, err = applyRefundResult(ctx, saved, res)
	if err != nil {
		return Refund{}, false, &refundErr{http.StatusInternalServerError, "更新退款单失败"}
	}
	return saved, foldRefundState(res) == "", nil
}

// foldOrderState 渠道四态 → 支付单状态。UNKNOWN 返回空，调用方不得推进。
func foldOrderState(res channel.Result) string {
	switch res.State {
	case channel.StateSuccess:
		return orderSuccess
	case channel.StateFail:
		return orderFailed
	case channel.StateWaiting:
		return orderPaying
	default:
		return ""
	}
}

// foldRefundState 渠道四态 → 退款单状态。
func foldRefundState(res channel.Result) string {
	switch res.State {
	case channel.StateSuccess:
		return refundSuccess
	case channel.StateFail:
		return refundFailed
	case channel.StateWaiting:
		return refundProcessing
	default:
		return ""
	}
}

// resolveParams 拼出服务商参数与子商户参数。不需要参数的渠道（沙箱）没有配置行时按空参数处理。
func resolveParams(ctx context.Context, mch Merchant, ifCode string) (map[string]string, map[string]string, error) {
	optional := channel.ParamsOptional(ifCode)
	sub, err := loadChannelParams(ctx, "merchant", mch.MchNo, ifCode)
	if optional && notFound(err) {
		sub, err = map[string]string{}, nil
	}
	if err != nil {
		return nil, nil, fmt.Errorf("商户 %s", mch.MchNo)
	}
	if mch.MchType == 1 || mch.IsvNo == "" {
		return sub, map[string]string{}, nil
	}
	provider, err := loadChannelParams(ctx, "isv", mch.IsvNo, ifCode)
	if optional && notFound(err) {
		provider, err = map[string]string{}, nil
	}
	if err != nil {
		return nil, nil, fmt.Errorf("服务商 %s", mch.IsvNo)
	}
	return provider, sub, nil
}

// missingChannelParams 下单前核对渠道声明为必填的参数，返回给调用方看的说明；齐全返回空串。
// 缺了就不建单、不调渠道：否则渠道只回一句字段级的参数错误（如微信的“/body/sp_appid 字节数 0”），
// 还白占一个商户订单号。只在下单处检查——进件、退款用不到全部字段（进件就不需要 sp_appid）。
// 只管服务商模式：普通商户没有服务商一层，它的参数集合由渠道自己解释。
func missingChannelParams(mch Merchant, ifCode string, provider, sub map[string]string) string {
	if mch.MchType == 1 || mch.IsvNo == "" {
		return ""
	}
	missing := func(fields []channel.ParamField, params map[string]string) []string {
		var out []string
		for _, f := range fields {
			if f.Required && strings.TrimSpace(params[f.Key]) == "" {
				out = append(out, fmt.Sprintf("「%s」（%s）", f.Label, f.Key))
			}
		}
		return out
	}
	var parts []string
	if m := missing(channel.Fields(ifCode, "isv"), provider); len(m) > 0 {
		parts = append(parts, fmt.Sprintf("服务商 %s 缺少 %s", mch.IsvNo, strings.Join(m, "、")))
	}
	if m := missing(channel.Fields(ifCode, "merchant"), sub); len(m) > 0 {
		parts = append(parts, fmt.Sprintf("商户 %s 缺少 %s", mch.MchNo, strings.Join(m, "、")))
	}
	if len(parts) == 0 {
		return ""
	}
	return "渠道参数不完整，暂时不能下单：" + strings.Join(parts, "；") + "。请平台运营在后台「应用·通道」页的渠道参数里补全。"
}

func or(v, def string) string {
	if v == "" {
		return def
	}
	return v
}

// 保证 pgx 错误分类在本文件可见，避免漏导入。
var _ = errors.Is(pgx.ErrNoRows, pgx.ErrNoRows)
