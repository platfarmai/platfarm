// webhook 目标约束（审计 H1）：外部回调统一走 pfnet SSRF / DNS Rebinding 防护，
// 仅严格不含点号的 core-net 内部服务名（auth / svc-*）可被识别为平台内回调并附带 service token，
// 彻底杜绝 https://svc-hook.example.com 等外部域名骗取平台服务凭据。
package main

import (
	"strings"

	"github.com/platfarmai/sdk/go/pfnet"
)

func validateWebhook(raw string) error {
	if platformWebhook(raw) {
		return nil
	}
	return pfnet.ValidateExternalURL(raw)
}

// platformWebhook 仅匹配严格 core-net 单标签内部服务 URL（auth 或 svc-<name>）。
func platformWebhook(raw string) bool {
	svc, ok := pfnet.IsInternalServiceURL(raw)
	return ok && (svc == "auth" || strings.HasPrefix(svc, "svc-"))
}
