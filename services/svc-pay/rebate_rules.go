// 返佣与手续费的约束。
//
// 渠道返给服务商的钱出自它向商户收的手续费，不可能比手续费还多。所以对服务商名下每条真实渠道的通道：
//
//	服务商返佣费率 ≤ 通道手续费率
//
// 三道防线，缺一不可：
//
//  1. 配置时拒绝。改服务商返佣费率、设置或重新启用通道、给商户换服务商，只要会让上式不成立就返回 409。
//     检查与写入在同一个事务里，并锁住服务商行（改返佣拿排他锁，设通道 / 换服务商拿共享锁），
//     并发的两次修改不会各自通过检查、再一起把它破坏。
//  2. 下单时封顶。订单上快照的返佣费率 = min(服务商返佣费率, 这条通道的手续费率)（capRebateBps）。
//     历史数据、直接改库、绕过上面检查的任何路径，都不会在台账里记出比手续费更多的返佣；
//     代理商分润从封顶后的返佣里分，同样不会超。
//  3. 不动真钱的渠道（沙箱）不产生返佣，不受约束。
//
// 商户可以单独设返佣费率（pay_merchant.rebate_rate_bps，NULL = 跟随服务商）：参加微信优惠费率活动的商户，
// 价差和服务商统一的返佣不同。有单独设置的商户，适用的返佣费率就是它自己的，约束同样是不高于它每条通道的
// 手续费率；服务商级的检查（isvPassageConflict）跳过这类商户，设置通道时（passageRateConflict）按它自己的比。
//
// 代理商费率的上下级约束在 agents.go：一级 ≤ 服务商返佣，下级 ≤ 上级。
package main

import (
	"context"
	"fmt"

	"platfarm/svc-pay/channel"
)

// bpsPct 万分位费率的展示：38 → "0.38%"。
func bpsPct(bps int) string { return fmt.Sprintf("%.2f%%", float64(bps)/100) }

// capRebateBps 一笔订单实际适用的返佣费率：不高于它那条通道的手续费率，也不为负。
// 手续费率为 0 的通道没有可返的钱，返佣费率就是 0。
func capRebateBps(isvRebateBps, feeRateBps int) int {
	switch {
	case isvRebateBps <= 0 || feeRateBps <= 0:
		return 0
	case isvRebateBps > feeRateBps:
		return feeRateBps
	default:
		return isvRebateBps
	}
}

// rebateConflict 手续费率低于待设返佣费率的一条真实渠道通道。
type rebateConflict struct {
	MchNo    string
	AppID    string
	WayCode  string
	IfCode   string
	RateBps  int
	TenantID int
}

// firstRebateConflict 按 SQL 给出的顺序（手续费率从低到高）取第一条真实渠道通道；
// 沙箱等不动真钱的渠道不产生返佣，不算冲突。没有返回 nil。
func firstRebateConflict(ctx context.Context, q querier, sql string, args ...any) (*rebateConflict, error) {
	rows, err := q.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var c rebateConflict
		if err := rows.Scan(&c.MchNo, &c.AppID, &c.WayCode, &c.IfCode, &c.RateBps, &c.TenantID); err != nil {
			return nil, err
		}
		if !channel.Simulated(c.IfCode) {
			return &c, nil
		}
	}
	return nil, rows.Err()
}

// isvPassageConflict 服务商名下手续费率低于 rebateBps 的启用中真实渠道通道（最低的一条）。
// 只看跟随服务商返佣的商户；单独设了返佣费率的商户有自己的约束（见 handleSetMerchantRebate）。
func isvPassageConflict(ctx context.Context, q querier, isvNo string, rebateBps int) (*rebateConflict, error) {
	return firstRebateConflict(ctx, q, `SELECT p.mch_no, p.app_id, p.way_code, p.if_code, p.rate_bps, p.tenant_id
		FROM pay_passage p JOIN pay_merchant m ON m.mch_no=p.mch_no
		WHERE m.isv_no=$1 AND m.rebate_rate_bps IS NULL AND p.state='active' AND p.rate_bps < $2
		ORDER BY p.rate_bps, p.mch_no, p.app_id, p.way_code`, isvNo, rebateBps)
}

// merchantRebateRate 这个商户的订单适用的返佣费率（封顶前）：单独设了就用它，否则跟随服务商；没挂服务商就没有返佣。
func merchantRebateRate(ctx context.Context, mch Merchant) int {
	if mch.IsvNo == "" {
		return 0
	}
	if mch.RebateRateBps != nil {
		return *mch.RebateRateBps
	}
	return isvRebateRate(ctx, mch.IsvNo)
}

// merchantPassageConflict 商户名下手续费率低于 rebateBps 的启用中真实渠道通道（给商户换服务商之前用）。
func merchantPassageConflict(ctx context.Context, q querier, mchNo string, rebateBps int) (*rebateConflict, error) {
	return firstRebateConflict(ctx, q, `SELECT p.mch_no, p.app_id, p.way_code, p.if_code, p.rate_bps, p.tenant_id
		FROM pay_passage p WHERE p.mch_no=$1 AND p.state='active' AND p.rate_bps < $2
		ORDER BY p.rate_bps, p.app_id, p.way_code`, mchNo, rebateBps)
}

// passageRateConflict 设置某条通道的手续费率前的检查，返回要给操作员看的说明；通过返回空串。
// isvRebateBps 是服务商的返佣费率；商户单独设了返佣的，按它自己的比。
// 商户不挂服务商（没有返佣）与不动真钱的渠道不受约束。
func passageRateConflict(mch Merchant, isvRebateBps int, ifCode string, rateBps int) string {
	if mch.IsvNo == "" || channel.Simulated(ifCode) {
		return ""
	}
	rebate, who, fix := isvRebateBps, "服务商 "+mch.IsvNo+" 的", "先到「商户」页把服务商的返佣费率"
	if mch.RebateRateBps != nil {
		rebate, who, fix = *mch.RebateRateBps, "商户 "+mch.MchNo+" 单独设置的", "先到「商户」页把这个商户单独设置的返佣费率"
	}
	if rateBps >= rebate {
		return ""
	}
	return fmt.Sprintf("手续费率 %s 低于%s返佣费率 %s。渠道返给服务商的钱出自它向商户收的手续费，手续费率不能比返佣费率低："+
		"请填微信 / 支付宝实际向商户收取的费率；如果确实只有这么低，%s降到 %s 以内，再设置这条通道。",
		bpsPct(rateBps), who, bpsPct(rebate), fix, bpsPct(rateBps))
}

// rebateTooHighMsg 服务商返佣费率高于它名下某条通道的手续费率。
// 这条通道属于调用者看不到的租户时不带商户与应用标识：别的租户的数据不外泄。
func rebateTooHighMsg(claims *Claims, rebateBps int, c *rebateConflict) string {
	where := "有商户的一条通道"
	if inTenant(claims, c.TenantID) {
		where = fmt.Sprintf("商户 %s 的应用 %s 的 %s 通道", c.MchNo, c.AppID, c.WayCode)
	}
	return fmt.Sprintf("返佣费率 %s 高于%s的手续费率 %s。渠道返给服务商的钱出自它向商户收的手续费，不会比手续费还多："+
		"请把返佣费率降到 %s 以内；如果那条通道的手续费率填错了，先到「应用·通道」改成实际向商户收取的费率。",
		bpsPct(rebateBps), where, bpsPct(c.RateBps), bpsPct(c.RateBps))
}

// merchantOwnRebateTooHighMsg 给商户单独设的返佣费率（或改回跟随服务商后适用的服务商返佣）高于它某条通道的手续费率。
func merchantOwnRebateTooHighMsg(mchNo string, rebateBps int, c *rebateConflict) string {
	return fmt.Sprintf("返佣费率 %s 高于商户 %s 的应用 %s 的 %s 通道的手续费率 %s。渠道返给服务商的钱出自它向商户收的手续费，不会比手续费还多："+
		"请把返佣费率降到 %s 以内；如果那条通道的手续费率填错了，先到「应用·通道」改成实际向商户收取的费率。",
		bpsPct(rebateBps), mchNo, c.AppID, c.WayCode, bpsPct(c.RateBps), bpsPct(c.RateBps))
}

// merchantMoveMsg 给商户换服务商时，新服务商的返佣费率高于该商户已有的某条通道的手续费率。
func merchantMoveMsg(isvNo string, rebateBps int, c *rebateConflict) string {
	return fmt.Sprintf("该商户的应用 %s 的 %s 通道手续费率只有 %s，低于服务商 %s 的返佣费率 %s。"+
		"渠道返给服务商的钱出自它向商户收的手续费：请先把这条通道的手续费率改成实际收取的费率，再更换服务商。",
		c.AppID, c.WayCode, bpsPct(c.RateBps), isvNo, bpsPct(rebateBps))
}
