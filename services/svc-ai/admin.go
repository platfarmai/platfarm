// 管理面（admin 角色）：providers / model_aliases / ai_keys CRUD + 用量汇总（pform + pfinertia）。
package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/platfarmai/sdk/go/pfinertia"
	"github.com/platfarmai/sdk/go/pform"
	"gorm.io/gorm"
)

func idParam(c *gin.Context) (int64, bool) {
	id, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil || id <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "无效 id"})
		return 0, false
	}
	return id, true
}

func maskKey(k string) string {
	if len(k) <= 8 {
		return "****"
	}
	return k[:4] + "****" + k[len(k)-4:]
}

func aiConsoleBackURL(c *gin.Context, defaultTab string) string {
	ref := strings.TrimSpace(c.GetHeader("Referer"))
	if idx := strings.Index(ref, consolePrefix); idx >= 0 {
		return ref[idx:]
	}
	if defaultTab != "" {
		return consolePrefix + "?tab=" + defaultTab
	}
	return consolePrefix
}

// ── DTOs & Shared Query Helpers ─────────────────────

type providerDTO struct {
	ID        int64     `json:"id"`
	Name      string    `json:"name"`
	Kind      string    `json:"kind"`
	BaseURL   string    `json:"baseUrl"`
	ProxyMode string    `json:"proxyMode"`
	ProxyURL  string    `json:"proxyUrl"`
	KeyMasked string    `json:"keyMasked"`
	Enabled   bool      `json:"enabled"`
	CreatedAt time.Time `json:"createdAt"`
}

func fetchProviders(ctx context.Context, db *gorm.DB) ([]providerDTO, error) {
	repo := pform.NewRepo[Provider](db)
	rows, err := repo.All(ctx, func(q *gorm.DB) *gorm.DB {
		return q.Order("id ASC")
	})
	if err != nil {
		return nil, err
	}
	out := make([]providerDTO, 0, len(rows))
	for _, p := range rows {
		pm := p.ProxyMode
		if pm == "" {
			pm = "auto"
		}
		out = append(out, providerDTO{
			ID:        p.ID,
			Name:      p.Name,
			Kind:      p.Kind,
			BaseURL:   p.BaseURL,
			ProxyMode: pm,
			ProxyURL:  p.ProxyURL,
			KeyMasked: maskKey(p.APIKey),
			Enabled:   p.Enabled,
			CreatedAt: p.CreatedAt,
		})
	}
	return out, nil
}

type aliasDTO struct {
	ID           int64  `gorm:"column:id" json:"id"`
	Alias        string `gorm:"column:alias" json:"alias"`
	ProviderID   int64  `gorm:"column:provider_id" json:"providerId"`
	ProviderName string `gorm:"column:provider_name" json:"providerName"`
	Model        string `gorm:"column:model" json:"model"`
	Enabled      bool   `gorm:"column:enabled" json:"enabled"`
}

func fetchAliases(ctx context.Context, db *gorm.DB) ([]aliasDTO, error) {
	aliasTable := (ModelAlias{}).TableName()
	provTable := (Provider{}).TableName()
	out := make([]aliasDTO, 0)
	err := db.WithContext(ctx).
		Table(aliasTable + " a").
		Select("a.id AS id, a.alias AS alias, a.provider_id AS provider_id, p.name AS provider_name, a.model AS model, a.enabled AS enabled").
		Joins("JOIN " + provTable + " p ON p.id = a.provider_id").
		Order("a.id ASC").
		Scan(&out).Error
	if err != nil {
		return nil, err
	}
	if out == nil {
		out = []aliasDTO{}
	}
	return out, nil
}

type keyDTO struct {
	ID         int64      `json:"id"`
	Name       string     `json:"name"`
	Enabled    bool       `json:"enabled"`
	CreatedAt  time.Time  `json:"createdAt"`
	LastUsedAt *time.Time `json:"lastUsedAt"`
}

func fetchKeys(ctx context.Context, db *gorm.DB) ([]keyDTO, error) {
	repo := pform.NewRepo[VirtualKey](db)
	rows, err := repo.All(ctx, func(q *gorm.DB) *gorm.DB {
		return q.Order("id ASC")
	})
	if err != nil {
		return nil, err
	}
	out := make([]keyDTO, 0, len(rows))
	for _, k := range rows {
		out = append(out, keyDTO{
			ID:         k.ID,
			Name:       k.Name,
			Enabled:    k.Enabled,
			CreatedAt:  k.CreatedAt,
			LastUsedAt: k.LastUsedAt,
		})
	}
	return out, nil
}

type usageKeyAgg struct {
	Key          string `gorm:"column:key_name" json:"key"`
	Calls        int    `gorm:"column:calls" json:"calls"`
	InputTokens  int64  `gorm:"column:input_tokens" json:"inputTokens"`
	OutputTokens int64  `gorm:"column:output_tokens" json:"outputTokens"`
	Errors       int    `gorm:"column:errors" json:"errors"`
}

type usageModelAgg struct {
	Model        string `gorm:"column:model" json:"model"`
	Calls        int    `gorm:"column:calls" json:"calls"`
	InputTokens  int64  `gorm:"column:input_tokens" json:"inputTokens"`
	OutputTokens int64  `gorm:"column:output_tokens" json:"outputTokens"`
}

type usageRecentRow struct {
	KeyName      string    `json:"keyName"`
	Alias        string    `json:"alias"`
	Provider     string    `json:"provider"`
	Model        string    `json:"model"`
	InputTokens  int       `json:"inputTokens"`
	OutputTokens int       `json:"outputTokens"`
	Status       int       `json:"status"`
	LatencyMs    int       `json:"latencyMs"`
	CreatedAt    time.Time `json:"createdAt"`
}

func fetchUsageSummary(ctx context.Context, db *gorm.DB, days int) (gin.H, error) {
	if days <= 0 || days > 90 {
		days = 7
	}
	since := time.Now().AddDate(0, 0, -days)
	usageTable := (UsageLog{}).TableName()

	byKey := make([]usageKeyAgg, 0)
	if err := db.WithContext(ctx).
		Table(usageTable).
		Select("key_name, COUNT(*) AS calls, COALESCE(SUM(input_tokens), 0) AS input_tokens, COALESCE(SUM(output_tokens), 0) AS output_tokens, COALESCE(SUM(CASE WHEN status <> 200 THEN 1 ELSE 0 END), 0) AS errors").
		Where("created_at > ?", since).
		Group("key_name").
		Order("COUNT(*) DESC").
		Scan(&byKey).Error; err != nil {
		return nil, err
	}
	if byKey == nil {
		byKey = []usageKeyAgg{}
	}

	byModel := make([]usageModelAgg, 0)
	_ = db.WithContext(ctx).
		Table(usageTable).
		Select("model, COUNT(*) AS calls, COALESCE(SUM(input_tokens), 0) AS input_tokens, COALESCE(SUM(output_tokens), 0) AS output_tokens").
		Where("created_at > ?", since).
		Group("model").
		Order("COUNT(*) DESC").
		Scan(&byModel).Error
	if byModel == nil {
		byModel = []usageModelAgg{}
	}

	usageRepo := pform.NewRepo[UsageLog](db)
	rows, err := usageRepo.All(ctx, func(q *gorm.DB) *gorm.DB {
		return q.Order("created_at DESC, id DESC").Limit(50)
	})
	recent := make([]usageRecentRow, 0, len(rows))
	if err == nil {
		for _, r := range rows {
			recent = append(recent, usageRecentRow{
				KeyName:      r.KeyName,
				Alias:        r.Alias,
				Provider:     r.Provider,
				Model:        r.Model,
				InputTokens:  r.InputTokens,
				OutputTokens: r.OutputTokens,
				Status:       r.Status,
				LatencyMs:    r.LatencyMs,
				CreatedAt:    r.CreatedAt,
			})
		}
	}

	return gin.H{
		"byKey":   byKey,
		"byModel": byModel,
		"recent":  recent,
	}, nil
}

// ── providers ───────────────────────────────────────

func listProviders(db *gorm.DB) gin.HandlerFunc {
	return func(c *gin.Context) {
		out, err := fetchProviders(c.Request.Context(), db)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		c.JSON(http.StatusOK, gin.H{"providers": out})
	}
}

func createProvider(db *gorm.DB, inertia *pfinertia.Engine) gin.HandlerFunc {
	repo := pform.NewRepo[Provider](db)
	return func(c *gin.Context) {
		var in struct {
			Name      string `json:"name" binding:"required"`
			Kind      string `json:"kind"`
			BaseURL   string `json:"baseUrl"`
			ProxyMode string `json:"proxyMode"`
			ProxyURL  string `json:"proxyUrl"`
			APIKey    string `json:"apiKey" binding:"required"`
		}
		if err := c.ShouldBindJSON(&in); err != nil {
			if pfinertia.IsInertia(c) {
				inertia.SetFlash(c, "error", "请完整填写 Provider 名称与 API Key")
				inertia.Redirect(c, aiConsoleBackURL(c, "providers"))
				return
			}
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}
		in.Name = strings.TrimSpace(in.Name)
		if in.Kind == "" {
			in.Kind = "anthropic"
		}
		if in.Kind != "anthropic" && in.Kind != "openai" {
			if pfinertia.IsInertia(c) {
				inertia.SetFlash(c, "error", "kind 仅支持 anthropic / openai")
				inertia.Redirect(c, aiConsoleBackURL(c, "providers"))
				return
			}
			c.JSON(http.StatusBadRequest, gin.H{"error": "kind 仅支持 anthropic / openai"})
			return
		}
		if strings.TrimSpace(in.BaseURL) == "" {
			if in.Kind == "openai" {
				in.BaseURL = "https://api.openai.com/v1"
			} else {
				in.BaseURL = "https://api.anthropic.com"
			}
		}
		pm := strings.ToLower(strings.TrimSpace(in.ProxyMode))
		switch pm {
		case "auto", "direct", "proxy", "custom":
		default:
			pm = "auto"
		}
		entity := &Provider{
			Name:      in.Name,
			Kind:      in.Kind,
			BaseURL:   strings.TrimSpace(in.BaseURL),
			ProxyMode: pm,
			ProxyURL:  strings.TrimSpace(in.ProxyURL),
			APIKey:    in.APIKey,
			Enabled:   true,
		}
		if err := repo.Create(c.Request.Context(), entity); err != nil {
			if pfinertia.IsInertia(c) {
				inertia.SetFlash(c, "error", err.Error())
				inertia.Redirect(c, aiConsoleBackURL(c, "providers"))
				return
			}
			c.JSON(http.StatusConflict, gin.H{"error": err.Error()})
			return
		}
		if pfinertia.IsInertia(c) {
			inertia.SetFlash(c, "success", "Provider 已添加")
			inertia.Redirect(c, aiConsoleBackURL(c, "providers"))
			return
		}
		c.JSON(http.StatusOK, gin.H{"id": entity.ID})
	}
}

func updateProvider(db *gorm.DB, inertia *pfinertia.Engine) gin.HandlerFunc {
	repo := pform.NewRepo[Provider](db)
	return func(c *gin.Context) {
		id, ok := idParam(c)
		if !ok {
			return
		}
		var in struct {
			BaseURL   *string `json:"baseUrl"`
			ProxyMode *string `json:"proxyMode"`
			ProxyURL  *string `json:"proxyUrl"`
			APIKey    *string `json:"apiKey"`
			Enabled   *bool   `json:"enabled"`
		}
		if err := c.ShouldBindJSON(&in); err != nil {
			if pfinertia.IsInertia(c) {
				inertia.SetFlash(c, "error", err.Error())
				inertia.Redirect(c, aiConsoleBackURL(c, "providers"))
				return
			}
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}
		updates := map[string]any{}
		if in.BaseURL != nil {
			updates["base_url"] = *in.BaseURL
		}
		if in.ProxyMode != nil {
			pm := strings.ToLower(strings.TrimSpace(*in.ProxyMode))
			if pm == "auto" || pm == "direct" || pm == "proxy" || pm == "custom" {
				updates["proxy_mode"] = pm
			}
		}
		if in.ProxyURL != nil {
			updates["proxy_url"] = strings.TrimSpace(*in.ProxyURL)
		}
		if in.APIKey != nil && *in.APIKey != "" {
			updates["api_key"] = *in.APIKey
		}
		if in.Enabled != nil {
			updates["enabled"] = *in.Enabled
		}
		if err := repo.Updates(c.Request.Context(), id, updates); err != nil {
			if pfinertia.IsInertia(c) {
				inertia.SetFlash(c, "error", err.Error())
				inertia.Redirect(c, aiConsoleBackURL(c, "providers"))
				return
			}
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		if pfinertia.IsInertia(c) {
			inertia.SetFlash(c, "success", "Provider 已更新")
			inertia.Redirect(c, aiConsoleBackURL(c, "providers"))
			return
		}
		c.JSON(http.StatusOK, gin.H{"ok": true})
	}
}

func deleteProvider(db *gorm.DB, inertia *pfinertia.Engine) gin.HandlerFunc {
	repo := pform.NewRepo[Provider](db)
	return func(c *gin.Context) {
		id, ok := idParam(c)
		if !ok {
			return
		}
		if err := repo.Delete(c.Request.Context(), id); err != nil {
			if pfinertia.IsInertia(c) {
				inertia.SetFlash(c, "error", err.Error())
				inertia.Redirect(c, aiConsoleBackURL(c, "providers"))
				return
			}
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		if pfinertia.IsInertia(c) {
			inertia.SetFlash(c, "success", "Provider 已删除")
			inertia.Redirect(c, aiConsoleBackURL(c, "providers"))
			return
		}
		c.JSON(http.StatusOK, gin.H{"ok": true})
	}
}

// ── model aliases ───────────────────────────────────

func listAliases(db *gorm.DB) gin.HandlerFunc {
	return func(c *gin.Context) {
		out, err := fetchAliases(c.Request.Context(), db)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		c.JSON(http.StatusOK, gin.H{"aliases": out})
	}
}

func createAlias(db *gorm.DB, inertia *pfinertia.Engine) gin.HandlerFunc {
	repo := pform.NewRepo[ModelAlias](db)
	return func(c *gin.Context) {
		var in struct {
			Alias      string `json:"alias" binding:"required"`
			ProviderID int64  `json:"providerId" binding:"required"`
			Model      string `json:"model" binding:"required"`
		}
		if err := c.ShouldBindJSON(&in); err != nil {
			if pfinertia.IsInertia(c) {
				inertia.SetFlash(c, "error", "请完整填写别名、Provider 与真实模型")
				inertia.Redirect(c, aiConsoleBackURL(c, "aliases"))
				return
			}
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}
		entity := &ModelAlias{
			Alias:      strings.TrimSpace(in.Alias),
			ProviderID: in.ProviderID,
			Model:      strings.TrimSpace(in.Model),
			Enabled:    true,
		}
		if err := repo.Create(c.Request.Context(), entity); err != nil {
			if pfinertia.IsInertia(c) {
				inertia.SetFlash(c, "error", err.Error())
				inertia.Redirect(c, aiConsoleBackURL(c, "aliases"))
				return
			}
			c.JSON(http.StatusConflict, gin.H{"error": err.Error()})
			return
		}
		if pfinertia.IsInertia(c) {
			inertia.SetFlash(c, "success", "模型别名已添加")
			inertia.Redirect(c, aiConsoleBackURL(c, "aliases"))
			return
		}
		c.JSON(http.StatusOK, gin.H{"id": entity.ID})
	}
}

func deleteAlias(db *gorm.DB, inertia *pfinertia.Engine) gin.HandlerFunc {
	repo := pform.NewRepo[ModelAlias](db)
	return func(c *gin.Context) {
		id, ok := idParam(c)
		if !ok {
			return
		}
		if err := repo.Delete(c.Request.Context(), id); err != nil {
			if pfinertia.IsInertia(c) {
				inertia.SetFlash(c, "error", err.Error())
				inertia.Redirect(c, aiConsoleBackURL(c, "aliases"))
				return
			}
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		if pfinertia.IsInertia(c) {
			inertia.SetFlash(c, "success", "模型别名已删除")
			inertia.Redirect(c, aiConsoleBackURL(c, "aliases"))
			return
		}
		c.JSON(http.StatusOK, gin.H{"ok": true})
	}
}

// ── ai keys ─────────────────────────────────────────

func listKeys(db *gorm.DB) gin.HandlerFunc {
	return func(c *gin.Context) {
		out, err := fetchKeys(c.Request.Context(), db)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		c.JSON(http.StatusOK, gin.H{"keys": out})
	}
}

// createKey：生成 pfk- 虚拟 key，明文仅本次响应返回。
func createKey(db *gorm.DB, inertia *pfinertia.Engine) gin.HandlerFunc {
	repo := pform.NewRepo[VirtualKey](db)
	return func(c *gin.Context) {
		var in struct {
			Name string `json:"name" binding:"required"`
		}
		if err := c.ShouldBindJSON(&in); err != nil {
			if pfinertia.IsInertia(c) {
				inertia.SetFlash(c, "error", "请填写虚拟 Key 名称")
				inertia.Redirect(c, aiConsoleBackURL(c, "keys"))
				return
			}
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}
		in.Name = strings.TrimSpace(in.Name)
		raw := make([]byte, 24)
		if _, err := rand.Read(raw); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		plain := "pfk-" + hex.EncodeToString(raw)
		entity := &VirtualKey{
			Name:    in.Name,
			KeyHash: hashKey(plain),
			Enabled: true,
		}
		if err := repo.Create(c.Request.Context(), entity); err != nil {
			if pfinertia.IsInertia(c) {
				inertia.SetFlash(c, "error", err.Error())
				inertia.Redirect(c, aiConsoleBackURL(c, "keys"))
				return
			}
			c.JSON(http.StatusConflict, gin.H{"error": err.Error()})
			return
		}
		notice := "明文 key 仅此一次返回，请立即保存"
		if pfinertia.IsInertia(c) {
			inertia.SetFlash(c, "createdKey", gin.H{
				"id":     entity.ID,
				"name":   entity.Name,
				"key":    plain,
				"notice": notice,
			})
			inertia.SetFlash(c, "success", "虚拟 Key 已创建")
			inertia.Redirect(c, aiConsoleBackURL(c, "keys"))
			return
		}
		c.JSON(http.StatusOK, gin.H{"id": entity.ID, "key": plain, "notice": notice})
	}
}

func updateKey(db *gorm.DB, inertia *pfinertia.Engine) gin.HandlerFunc {
	repo := pform.NewRepo[VirtualKey](db)
	return func(c *gin.Context) {
		id, ok := idParam(c)
		if !ok {
			return
		}
		var in struct {
			Enabled *bool `json:"enabled"`
		}
		if err := c.ShouldBindJSON(&in); err != nil || in.Enabled == nil {
			if pfinertia.IsInertia(c) {
				inertia.SetFlash(c, "error", "enabled required")
				inertia.Redirect(c, aiConsoleBackURL(c, "keys"))
				return
			}
			c.JSON(http.StatusBadRequest, gin.H{"error": "enabled required"})
			return
		}
		if err := repo.Updates(c.Request.Context(), id, map[string]any{"enabled": *in.Enabled}); err != nil {
			if pfinertia.IsInertia(c) {
				inertia.SetFlash(c, "error", err.Error())
				inertia.Redirect(c, aiConsoleBackURL(c, "keys"))
				return
			}
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		if pfinertia.IsInertia(c) {
			inertia.SetFlash(c, "success", "虚拟 Key 状态已更新")
			inertia.Redirect(c, aiConsoleBackURL(c, "keys"))
			return
		}
		c.JSON(http.StatusOK, gin.H{"ok": true})
	}
}

func deleteKey(db *gorm.DB, inertia *pfinertia.Engine) gin.HandlerFunc {
	repo := pform.NewRepo[VirtualKey](db)
	return func(c *gin.Context) {
		id, ok := idParam(c)
		if !ok {
			return
		}
		if err := repo.Delete(c.Request.Context(), id); err != nil {
			if pfinertia.IsInertia(c) {
				inertia.SetFlash(c, "error", err.Error())
				inertia.Redirect(c, aiConsoleBackURL(c, "keys"))
				return
			}
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		if pfinertia.IsInertia(c) {
			inertia.SetFlash(c, "success", "虚拟 Key 已删除")
			inertia.Redirect(c, aiConsoleBackURL(c, "keys"))
			return
		}
		c.JSON(http.StatusOK, gin.H{"ok": true})
	}
}

// ── usage ───────────────────────────────────────────

func usageSummary(db *gorm.DB) gin.HandlerFunc {
	return func(c *gin.Context) {
		days, _ := strconv.Atoi(c.DefaultQuery("days", "7"))
		out, err := fetchUsageSummary(c.Request.Context(), db, days)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		c.JSON(http.StatusOK, out)
	}
}
