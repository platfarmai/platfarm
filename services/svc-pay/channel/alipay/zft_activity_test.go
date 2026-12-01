package alipay

import (
	"context"
	"strings"
	"testing"

	"platfarm/svc-pay/channel"
)

func TestZFTApplymentRejectsUnsupportedBankBranchID(t *testing.T) {
	var a channel.Applyment
	a.SettlementAccount.BankBranchID = "001234567890"
	_, err := (&zft{}).SubmitApplyment(context.Background(), channel.ApplymentIn{Payload: a})
	if err == nil || !strings.Contains(err.Error(), "bank_branch_id") {
		t.Fatalf("expected rejection before request, got %v", err)
	}
}

// 优惠费率活动是微信的东西：直付通进件遇到带活动的申请单要明确拒绝，不能悄悄丢掉。
func TestZFTApplymentRejectsWeChatActivity(t *testing.T) {
	var a channel.Applyment
	if p := (&zft{}).ApplymentProblems(a); len(p) != 0 {
		t.Fatalf("没有活动不该有问题: %v", p)
	}
	a.Activity.ID = "20191030111cff5b5e"
	a.Activity.DebitBps = 30
	if p := (&zft{}).ApplymentProblems(a); len(p) != 1 || !strings.Contains(p[0], "只适用微信") {
		t.Fatalf("problems: %v", p)
	}
	// 提交时同样拦下，不会发出任何请求。
	_, err := (&zft{}).SubmitApplyment(context.Background(), channel.ApplymentIn{BusinessCode: "BC", Payload: a})
	if err == nil || !strings.Contains(err.Error(), "直付通进件要求") {
		t.Fatalf("expected preflight error, got %v", err)
	}
}
