package main

import "github.com/platfarmai/sdk/go/pfnet"

// 通知 webhook 统一走 pfnet 强校验（阻断私网/环回/元数据 IP、core-net 内部服务名及非标准数值 IP）。
func validateWebhook(raw string) error {
	return pfnet.ValidateExternalURL(raw)
}
