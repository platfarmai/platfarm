// interop.go — Nacos 与 Apollo 双向互通层：
//  1. 上游驱动模式（CONFIG_BACKEND=postgres|nacos|apollo）：
//     当企业已有存量 Nacos 或 Apollo 集群时，svc-config 可将读写操作桥接到上游配置中心，
//     并在本地 PostgreSQL 落一份高可用镜像缓存（上游短暂抖动时自动降级读本地缓存）。
//  2. 下游协议兼容层（/api/config/compat/nacos/... 与 /api/config/compat/apollo/...）：
//     允许使用原生 Nacos OpenAPI 或 Apollo HTTP 协议编写的微服务/插件直接连接 svc-config，
//     无需额外部署重型 Java Nacos/Apollo 集群。
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

type upstreamDriver interface {
	Name() string
	FetchNamespace(ctx context.Context, tenantID int, namespace string) (map[string]string, error)
	Publish(ctx context.Context, tenantID int, namespace, key, value, valType, actor string) error
	Remove(ctx context.Context, tenantID int, namespace, key string) error
}

func newUpstreamDriverFromEnv() upstreamDriver {
	mode := strings.ToLower(strings.TrimSpace(os.Getenv("CONFIG_BACKEND")))
	switch mode {
	case "nacos":
		addr := strings.TrimRight(strings.TrimSpace(os.Getenv("NACOS_ADDR")), "/")
		if addr != "" {
			return &nacosUpstream{
				addr:      addr,
				namespace: strings.TrimSpace(os.Getenv("NACOS_NAMESPACE")),
				username:  strings.TrimSpace(os.Getenv("NACOS_USERNAME")),
				password:  strings.TrimSpace(os.Getenv("NACOS_PASSWORD")),
				http:      &http.Client{Timeout: 5 * time.Second},
			}
		}
	case "apollo":
		cfgURL := strings.TrimRight(strings.TrimSpace(os.Getenv("APOLLO_CONFIG_URL")), "/")
		if cfgURL != "" {
			appID := strings.TrimSpace(os.Getenv("APOLLO_APP_ID"))
			if appID == "" {
				appID = "platfarm"
			}
			cluster := strings.TrimSpace(os.Getenv("APOLLO_CLUSTER"))
			if cluster == "" {
				cluster = "default"
			}
			return &apolloUpstream{
				configURL: cfgURL,
				portalURL: strings.TrimRight(strings.TrimSpace(os.Getenv("APOLLO_PORTAL_URL")), "/"),
				appID:     appID,
				cluster:   cluster,
				token:     strings.TrimSpace(os.Getenv("APOLLO_TOKEN")),
				http:      &http.Client{Timeout: 5 * time.Second},
			}
		}
	}
	return &postgresUpstream{}
}

// ── 1. Postgres 默认自包含驱动 ───────────────────────────────

type postgresUpstream struct{}

func (*postgresUpstream) Name() string { return "postgres" }
func (*postgresUpstream) FetchNamespace(context.Context, int, string) (map[string]string, error) {
	return nil, nil
}
func (*postgresUpstream) Publish(context.Context, int, string, string, string, string, string) error {
	return nil
}
func (*postgresUpstream) Remove(context.Context, int, string, string) error { return nil }

// ── 2. Nacos OpenAPI 桥接驱动 ───────────────────────────────

type nacosUpstream struct {
	addr      string
	namespace string
	username  string
	password  string
	http      *http.Client
}

func (*nacosUpstream) Name() string { return "nacos" }

func (n *nacosUpstream) nacosTenant(tenantID int) string {
	if n.namespace != "" {
		if tenantID > 0 {
			return fmt.Sprintf("%s-%d", n.namespace, tenantID)
		}
		return n.namespace
	}
	if tenantID > 0 {
		return fmt.Sprintf("pf-tenant-%d", tenantID)
	}
	return ""
}

func (n *nacosUpstream) accessToken(ctx context.Context) string {
	if n.username == "" {
		return ""
	}
	form := url.Values{"username": {n.username}, "password": {n.password}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, n.addr+"/nacos/v1/auth/login", strings.NewReader(form.Encode()))
	if err != nil {
		return ""
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := n.http.Do(req)
	if err != nil {
		return ""
	}
	defer resp.Body.Close()
	var out struct {
		AccessToken string `json:"accessToken"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return out.AccessToken
}

// FetchNamespace 从 Nacos 拉取指定 group(=namespace) 下聚合 JSON（dataId="_platfarm_bundle" 或按搜索接口列举）。
func (n *nacosUpstream) FetchNamespace(ctx context.Context, tenantID int, namespace string) (map[string]string, error) {
	q := url.Values{
		"search":   {"accurate"},
		"dataId":   {""},
		"group":    {namespace},
		"pageNo":   {"1"},
		"pageSize": {"200"},
	}
	if t := n.nacosTenant(tenantID); t != "" {
		q.Set("tenant", t)
	}
	if tok := n.accessToken(ctx); tok != "" {
		q.Set("accessToken", tok)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, n.addr+"/nacos/v1/cs/configs?"+q.Encode(), nil)
	if err != nil {
		return nil, err
	}
	resp, err := n.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("nacos list HTTP %d", resp.StatusCode)
	}
	var page struct {
		PageItems []struct {
			DataID  string `json:"dataId"`
			Content string `json:"content"`
		} `json:"pageItems"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&page); err != nil {
		return nil, err
	}
	out := make(map[string]string, len(page.PageItems))
	for _, item := range page.PageItems {
		if item.DataID != "" {
			out[item.DataID] = item.Content
		}
	}
	return out, nil
}

func (n *nacosUpstream) Publish(ctx context.Context, tenantID int, namespace, key, value, valType, _ string) error {
	form := url.Values{
		"dataId":  {key},
		"group":   {namespace},
		"content": {value},
		"type":    {valType},
	}
	if t := n.nacosTenant(tenantID); t != "" {
		form.Set("tenant", t)
	}
	if tok := n.accessToken(ctx); tok != "" {
		form.Set("accessToken", tok)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, n.addr+"/nacos/v1/cs/configs", strings.NewReader(form.Encode()))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := n.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK || strings.TrimSpace(string(body)) == "false" {
		return fmt.Errorf("nacos publish failed: HTTP %d %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	return nil
}

func (n *nacosUpstream) Remove(ctx context.Context, tenantID int, namespace, key string) error {
	q := url.Values{"dataId": {key}, "group": {namespace}}
	if t := n.nacosTenant(tenantID); t != "" {
		q.Set("tenant", t)
	}
	if tok := n.accessToken(ctx); tok != "" {
		q.Set("accessToken", tok)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, n.addr+"/nacos/v1/cs/configs?"+q.Encode(), nil)
	if err != nil {
		return err
	}
	resp, err := n.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("nacos delete HTTP %d", resp.StatusCode)
	}
	return nil
}

// ── 3. Apollo Config / Portal OpenAPI 桥接驱动 ──────────────

type apolloUpstream struct {
	configURL string
	portalURL string
	appID     string
	cluster   string
	token     string
	http      *http.Client
}

func (*apolloUpstream) Name() string { return "apollo" }

func (a *apolloUpstream) clusterForTenant(tenantID int) string {
	if tenantID > 0 {
		return fmt.Sprintf("%s-t%d", a.cluster, tenantID)
	}
	return a.cluster
}

func (a *apolloUpstream) FetchNamespace(ctx context.Context, tenantID int, namespace string) (map[string]string, error) {
	u := fmt.Sprintf("%s/configs/%s/%s/%s",
		a.configURL,
		url.PathEscape(a.appID),
		url.PathEscape(a.clusterForTenant(tenantID)),
		url.PathEscape(namespace),
	)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	resp, err := a.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return map[string]string{}, nil
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("apollo configs HTTP %d", resp.StatusCode)
	}
	var payload struct {
		Configurations map[string]string `json:"configurations"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		return nil, err
	}
	if payload.Configurations == nil {
		return map[string]string{}, nil
	}
	return payload.Configurations, nil
}

func (a *apolloUpstream) Publish(ctx context.Context, tenantID int, namespace, key, value, _, actor string) error {
	if a.portalURL == "" || a.token == "" {
		return nil // 只读订阅外部 Apollo Config Service 时跳过回写 Portal
	}
	if actor == "" {
		actor = "apollo"
	}
	itemURL := fmt.Sprintf("%s/openapi/v1/envs/PRO/apps/%s/clusters/%s/namespaces/%s/items/%s?createIfNotExists=true",
		a.portalURL,
		url.PathEscape(a.appID),
		url.PathEscape(a.clusterForTenant(tenantID)),
		url.PathEscape(namespace),
		url.PathEscape(key),
	)
	raw, _ := json.Marshal(map[string]any{
		"key":                      key,
		"value":                    value,
		"dataChangeCreatedBy":      actor,
		"dataChangeLastModifiedBy": actor,
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, itemURL, bytes.NewReader(raw))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", a.token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := a.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return fmt.Errorf("apollo portal put HTTP %d", resp.StatusCode)
	}
	return nil
}

func (a *apolloUpstream) Remove(ctx context.Context, tenantID int, namespace, key string) error {
	if a.portalURL == "" || a.token == "" {
		return nil
	}
	delURL := fmt.Sprintf("%s/openapi/v1/envs/PRO/apps/%s/clusters/%s/namespaces/%s/items/%s?operator=platfarm",
		a.portalURL,
		url.PathEscape(a.appID),
		url.PathEscape(a.clusterForTenant(tenantID)),
		url.PathEscape(namespace),
		url.PathEscape(key),
	)
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, delURL, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", a.token)
	resp, err := a.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 && resp.StatusCode != http.StatusNotFound {
		return fmt.Errorf("apollo portal delete HTTP %d", resp.StatusCode)
	}
	return nil
}

// resolveCompatTenant 从 Nacos tenant 参数（如 "pf-tenant-3" 或纯数字 "3"）提取租户 ID。
// 仅允许 service token（未绑定特定非 0 租户）或平台超级管理员（role=="admin" && tenantId==0）跨租户指定 ?tenant=；
// 普通用户（含 tenantId==0 && role!="admin"）及租户管理员一律强制锁定为自身 claims.TenantId，杜绝跨租户越权。
func resolveCompatTenant(claims *Claims, rawTenant string) int {
	if claims == nil {
		return 0
	}
	if claims.TenantId != 0 {
		return claims.TenantId
	}
	if claims.TokenType != "service" && !claims.IsSuperAdmin() {
		return claims.TenantId
	}
	rawTenant = strings.TrimSpace(rawTenant)
	if rawTenant == "" {
		return claims.TenantId
	}
	if strings.HasPrefix(rawTenant, "pf-tenant-") {
		if id, err := strconv.Atoi(strings.TrimPrefix(rawTenant, "pf-tenant-")); err == nil && id >= 0 {
			return id
		}
	}
	if id, err := strconv.Atoi(rawTenant); err == nil && id >= 0 {
		return id
	}
	return claims.TenantId
}
