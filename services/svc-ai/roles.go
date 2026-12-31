// roles.go — 平台默认 LLM 角色别名池（role-fast / role-reasoning / role-audit）与自动降级路由链。
package main

import (
	"context"
	"net/http"
	"os"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/platfarmai/sdk/go/pform"
	"gorm.io/gorm"
)

const (
	RoleFast      = "role-fast"
	RoleReasoning = "role-reasoning"
	RoleAudit     = "role-audit"
)

var canonicalRoles = []string{RoleFast, RoleReasoning, RoleAudit}

var roleEnvVars = map[string]string{
	RoleFast:      "AI_ROLE_FAST_MODEL",
	RoleReasoning: "AI_ROLE_REASONING_MODEL",
	RoleAudit:     "AI_ROLE_AUDIT_MODEL",
}

// normalizeRoleAlias canonicalizes role-fast / role:fast (case-insensitive) to canonical role names.
func normalizeRoleAlias(model string) (string, bool) {
	norm := strings.ReplaceAll(strings.ToLower(strings.TrimSpace(model)), ":", "-")
	if _, ok := roleEnvVars[norm]; ok {
		return norm, true
	}
	return "", false
}

func lookupEnabledAlias(ctx context.Context, db *gorm.DB, alias string) (*route, error) {
	aliasTable := (ModelAlias{}).TableName()
	provTable := (Provider{}).TableName()

	var r route
	err := db.WithContext(ctx).
		Table(aliasTable + " a").
		Select("a.alias AS alias, p.name AS provider_name, p.kind AS kind, p.base_url AS base_url, p.api_key AS api_key, p.proxy_mode AS proxy_mode, p.proxy_url AS proxy_url, a.model AS model").
		Joins("JOIN " + provTable + " p ON p.id = a.provider_id").
		Where("a.alias = ? AND a.enabled = ? AND p.enabled = ?", alias, true, true).
		Take(&r).Error
	if err != nil {
		return nil, err
	}
	return &r, nil
}

func listEnabledProviders(ctx context.Context, db *gorm.DB) ([]Provider, error) {
	provRepo := pform.NewRepo[Provider](db)
	return provRepo.All(ctx, func(q *gorm.DB) *gorm.DB {
		return q.Where("enabled = ?", true).Order("id ASC")
	})
}

func providerToRoute(p Provider, alias, model string) *route {
	return &route{
		Alias:        alias,
		ProviderName: p.Name,
		Kind:         p.Kind,
		BaseURL:      p.BaseURL,
		APIKey:       p.APIKey,
		ProxyMode:    p.ProxyMode,
		ProxyURL:     p.ProxyURL,
		Model:        model,
	}
}

func selectProviderForTarget(providers []Provider, target string) (Provider, string) {
	target = strings.TrimSpace(target)
	if idx := strings.IndexByte(target, '/'); idx > 0 && idx < len(target)-1 {
		prefix := strings.TrimSpace(target[:idx])
		rest := strings.TrimSpace(target[idx+1:])
		for _, p := range providers {
			if strings.EqualFold(p.Name, prefix) {
				return p, rest
			}
		}
	}

	lower := strings.ToLower(target)
	vendorHints := []struct {
		modelPrefixes []string
		nameTokens    []string
		preferKind    string
	}{
		{modelPrefixes: []string{"claude"}, nameTokens: []string{"anthropic", "claude"}, preferKind: "anthropic"},
		{modelPrefixes: []string{"deepseek"}, nameTokens: []string{"deepseek"}, preferKind: "openai"},
		{modelPrefixes: []string{"gpt-", "o1", "o3", "o4", "chatgpt"}, nameTokens: []string{"openai"}, preferKind: "openai"},
		{modelPrefixes: []string{"gemini"}, nameTokens: []string{"gemini", "google"}, preferKind: "openai"},
		{modelPrefixes: []string{"qwen"}, nameTokens: []string{"qwen", "dashscope", "aliyun"}, preferKind: "openai"},
		{modelPrefixes: []string{"kimi", "moonshot"}, nameTokens: []string{"kimi", "moonshot"}, preferKind: "openai"},
	}
	for _, hint := range vendorHints {
		matchedPrefix := false
		for _, mp := range hint.modelPrefixes {
			if strings.HasPrefix(lower, mp) {
				matchedPrefix = true
				break
			}
		}
		if !matchedPrefix {
			continue
		}
		for _, p := range providers {
			pName := strings.ToLower(p.Name)
			for _, tok := range hint.nameTokens {
				if strings.Contains(pName, tok) {
					return p, target
				}
			}
		}
		for _, p := range providers {
			if p.Kind == hint.preferKind {
				return p, target
			}
		}
	}
	return providers[0], target
}

func resolveRoleChainDetailed(ctx context.Context, db *gorm.DB, role string) (chain []*route, configured bool, err error) {
	seen := map[string]bool{}
	appendRoute := func(rt *route) {
		if rt == nil {
			return
		}
		key := rt.ProviderName + "\x00" + rt.Model
		if seen[key] {
			return
		}
		seen[key] = true
		chain = append(chain, rt)
	}

	// (a) DB ModelAlias rows: exact role alias + ordered fallbacks (role-*-fallback, role-*-2, role-*-3).
	dbCandidates := []string{
		role,
		role + "-fallback",
		role + "-2",
		role + "-3",
	}
	for _, cand := range dbCandidates {
		if rt, lerr := lookupEnabledAlias(ctx, db, cand); lerr == nil && rt != nil {
			appendRoute(rt)
		}
	}

	var cachedProviders []Provider
	providersLoaded := false
	loadProviders := func() ([]Provider, error) {
		if !providersLoaded {
			var perr error
			cachedProviders, perr = listEnabledProviders(ctx, db)
			if perr != nil {
				return nil, perr
			}
			providersLoaded = true
		}
		return cachedProviders, nil
	}

	// (b) Env overrides (AI_ROLE_FAST_MODEL / AI_ROLE_REASONING_MODEL / AI_ROLE_AUDIT_MODEL),
	// supporting comma-separated fallback lists like "gpt-4o-mini,deepseek-chat".
	if rawEnv := strings.TrimSpace(os.Getenv(roleEnvVars[role])); rawEnv != "" {
		for _, part := range strings.Split(rawEnv, ",") {
			target := strings.TrimSpace(part)
			if target == "" {
				continue
			}
			if rt, lerr := lookupEnabledAlias(ctx, db, target); lerr == nil && rt != nil {
				appendRoute(rt)
				continue
			}
			provs, perr := loadProviders()
			if perr != nil {
				return nil, false, perr
			}
			if len(provs) > 0 {
				p, upstreamModel := selectProviderForTarget(provs, target)
				appendRoute(providerToRoute(p, role, upstreamModel))
			}
		}
	}

	configured = len(chain) > 0

	// (c) Final fallback: first enabled provider if no explicit role mapping is configured.
	if len(chain) == 0 {
		provs, perr := loadProviders()
		if perr != nil {
			return nil, false, perr
		}
		if len(provs) == 0 {
			return nil, false, gorm.ErrRecordNotFound
		}
		appendRoute(providerToRoute(provs[0], role, role))
	}

	return chain, configured, nil
}

// resolveRouteChain resolves a primary route plus any ordered fallback routes for model.
// Supports canonical role aliases (role-fast / role-reasoning / role-audit and role:* variants)
// as well as normal DB aliases and direct passthrough to the first enabled provider.
func resolveRouteChain(ctx context.Context, db *gorm.DB, model string) ([]*route, error) {
	if role, isRole := normalizeRoleAlias(model); isRole {
		chain, _, err := resolveRoleChainDetailed(ctx, db, role)
		return chain, err
	}

	seen := map[string]bool{}
	var chain []*route
	appendRoute := func(rt *route) {
		if rt == nil {
			return
		}
		key := rt.ProviderName + "\x00" + rt.Model
		if seen[key] {
			return
		}
		seen[key] = true
		chain = append(chain, rt)
	}

	if rt, err := lookupEnabledAlias(ctx, db, model); err == nil && rt != nil {
		appendRoute(rt)
		if fb, ferr := lookupEnabledAlias(ctx, db, model+"-fallback"); ferr == nil && fb != nil {
			appendRoute(fb)
		}
		return chain, nil
	}

	provRepo := pform.NewRepo[Provider](db)
	var p Provider
	if err := provRepo.Query(ctx).Where("enabled = ?", true).Order("id ASC").First(&p).Error; err != nil {
		return nil, err
	}
	appendRoute(providerToRoute(p, "", model))
	return chain, nil
}

func isRetryableUpstreamStatus(statusCode int) bool {
	return statusCode == http.StatusTooManyRequests || statusCode >= 500
}

type roleFallbackInfo struct {
	Provider string `json:"provider"`
	Kind     string `json:"kind"`
	Model    string `json:"model"`
	Alias    string `json:"alias,omitempty"`
}

type roleStatusDTO struct {
	Role          string             `json:"role"`
	EnvVar        string             `json:"envVar"`
	Configured    bool               `json:"configured"`
	Available     bool               `json:"available"`
	Provider      string             `json:"provider"`
	Kind          string             `json:"kind,omitempty"`
	Model         string             `json:"model"`
	FallbackCount int                `json:"fallbackCount"`
	Fallbacks     []roleFallbackInfo `json:"fallbacks"`
}

// handleGetRoles serves GET /api/ai/v1/roles for any valid pfk-* or platform JWT caller.
// Exposes resolved provider name, model, and fallback count for each canonical role — NEVER API keys.
func handleGetRoles(db *gorm.DB) gin.HandlerFunc {
	return func(c *gin.Context) {
		if _, _, ok := resolveGatewayCaller(c, db); !ok {
			return
		}
		ctx := c.Request.Context()
		items := make([]roleStatusDTO, 0, len(canonicalRoles))
		for _, role := range canonicalRoles {
			status := roleStatusDTO{
				Role:      role,
				EnvVar:    roleEnvVars[role],
				Fallbacks: []roleFallbackInfo{},
			}
			chain, configured, err := resolveRoleChainDetailed(ctx, db, role)
			status.Configured = configured
			if err == nil && len(chain) > 0 {
				primary := chain[0]
				status.Available = true
				status.Provider = primary.ProviderName
				status.Kind = primary.Kind
				status.Model = primary.Model
				if len(chain) > 1 {
					status.FallbackCount = len(chain) - 1
					for _, fb := range chain[1:] {
						status.Fallbacks = append(status.Fallbacks, roleFallbackInfo{
							Provider: fb.ProviderName,
							Kind:     fb.Kind,
							Model:    fb.Model,
							Alias:    fb.Alias,
						})
					}
				}
			}
			items = append(items, status)
		}
		c.JSON(http.StatusOK, gin.H{"roles": items})
	}
}
