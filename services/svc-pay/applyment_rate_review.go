package main

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"platfarm/svc-pay/channel"
)

// 费率选择和批准在同一条版本 CAS 中保存，商户不能自行确认费率。
type applymentRateReview struct {
	Mode       string `json:"mode"` // standard|activity，必须显式选择
	ActivityID string `json:"activityId"`
	DebitBps   int    `json:"debitBps"`
	CreditBps  int    `json:"creditBps"`
}

func reviewedRatePayload(a ApplymentRow, review *applymentRateReview) (json.RawMessage, error) {
	if review == nil || (review.Mode != "standard" && review.Mode != "activity") {
		return nil, fmt.Errorf("请先处理费率：明确选择标准费率或优惠活动，再审核通过")
	}
	var payload channel.Applyment
	if err := json.Unmarshal(a.Payload, &payload); err != nil {
		return nil, fmt.Errorf("进件资料读取失败")
	}
	rate := standardRateBps(payload.Subject.MCC)
	if review.Mode == "standard" {
		if review.ActivityID != "" || review.DebitBps != 0 || review.CreditBps != 0 {
			return nil, fmt.Errorf("选择标准费率时不能同时提交优惠活动或活动费率")
		}
		payload.Activity.ID = ""
		payload.Activity.DebitBps, payload.Activity.CreditBps = 0, 0
	} else {
		payload.Activity.ID = strings.TrimSpace(review.ActivityID)
		if payload.Activity.ID == "" {
			return nil, fmt.Errorf("选择优惠活动时必须填写活动 ID")
		}
		payload.Activity.DebitBps, payload.Activity.CreditBps = review.DebitBps, review.CreditBps
		rate = max(review.DebitBps, review.CreditBps)
	}
	for i := range payload.Rates {
		payload.Rates[i].FeeRateBps = rate
	}
	plain, err := openPayload(payload)
	if err != nil {
		return nil, fmt.Errorf("进件资料解封失败")
	}
	if problems := applymentProblems(a.IfCode, plain); len(problems) > 0 {
		return nil, fmt.Errorf("费率审核未通过：%s", strings.Join(problems, "；"))
	}
	// 序列化的仍是密封资料，不把校验时解开的敏感字段写回。
	return json.Marshal(payload)
}

func approveWithRateReview(ctx context.Context, a ApplymentRow, reviewer string, seen time.Time, payload json.RawMessage) (bool, error) {
	tag, err := db.Exec(ctx, `UPDATE pay_applyment SET state='approved', payload=$4,
		reviewer=$2, reject_reason='', reviewed_at=now(), updated_at=now()
		WHERE applyment_id=$1 AND state='reviewing' AND updated_at=$3`, a.ApplymentID, reviewer, seen, payload)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() == 1, nil
}
