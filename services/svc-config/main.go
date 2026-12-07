// svc-config — 多租户动态配置与密钥保管底座服务。
// 支持自包含 PostgreSQL（默认）及外部 Nacos / Apollo 上游桥接，
// 并同时提供原生 REST + 热监听 API 与 Nacos / Apollo 下游客户端兼容协议。
package main

import (
	"context"
	"embed"
	"fmt"
	"io/fs"
	"log"
	"net/http"
	"os"
	"os/signal"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/platfarmai/sdk/go/pfinertia"
	"github.com/platfarmai/sdk/go/pform"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const (
	mount         = "/api/config"
	consolePrefix = mount + "/console"
	pfUIHead      = `<link rel="stylesheet" href="/platform/ui/v1/pf-ui.css"><link rel="stylesheet" href="/platform/ui/v1/tw.css"><script type="module" src="/platform/ui/v1/pf-ui.js"></script>`
	maskedValue   = "********"
)

//go:embed all:web/dist
var distFS embed.FS

var (
	draining atomic.Bool
	nsRe     = regexp.MustCompile(`^[a-zA-Z0-9_.-]{1,64}$`)
	keyRe    = regexp.MustCompile(`^[a-zA-Z0-9_.:/-]{1,128}$`)
)

type configState struct {
	db       *gorm.DB
	repo     *pform.Repo[ConfigItem]
	box      *secretBox
	upstream upstreamDriver
}

func main() {
	mustLoadPub()
	ormDB := openDBWithRetry(pform.MustEnvDSN("CONFIG_DATABASE_URL"))
	if err := runMigrations(ormDB); err != nil {
		log.Fatalf("migrate: %v", err)
	}

	gin.SetMode(gin.ReleaseMode)
	r, _ := newRouter(ormDB, newUpstreamDriverFromEnv())

	srv := &http.Server{Addr: ":8080", Handler: r}
	go func() {
		log.Println("svc-config listening on :8080")
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatal(err)
		}
	}()
	ch := make(chan os.Signal, 1)
	signal.Notify(ch, syscall.SIGINT, syscall.SIGTERM)
	<-ch
	draining.Store(true)
	sctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	_ = srv.Shutdown(sctx)
}

func newRouter(ormDB *gorm.DB, upstream upstreamDriver) (*gin.Engine, *pfinertia.Engine) {
	if upstream == nil {
		upstream = newUpstreamDriverFromEnv()
	}
	st := &configState{
		db:       ormDB,
		repo:     pform.NewRepo[ConfigItem](ormDB),
		box:      mustInitSecretBox(ormDB),
		upstream: upstream,
	}

	subFS, err := fs.Sub(distFS, "web/dist")
	if err != nil {
		panic(err)
	}
	inertia := pfinertia.New(pfinertia.Config{
		RootTitle: "PlatFarm 动态配置",
		BasePath:  consolePrefix,
		DistFS:    subFS,
		EntryName: "src/main.js",
		HeadHTML:  pfUIHead,
	})

	r := gin.New()
	r.Use(gin.Recovery(), inertia.Middleware())

	r.GET("/healthz", func(c *gin.Context) { c.JSON(200, gin.H{"ok": true}) })
	r.GET("/readyz", func(c *gin.Context) {
		if draining.Load() {
			c.JSON(503, gin.H{"error": "draining"})
			return
		}
		c.JSON(200, gin.H{"ok": true})
	})

	r.GET(mount+"/me", func(c *gin.Context) {
		claims, err := identity(c)
		if err != nil {
			c.JSON(401, gin.H{"error": err.Error()})
			return
		}
		c.JSON(200, gin.H{
			"service":  "svc-config",
			"backend":  st.upstream.Name(),
			"userId":   claims.UserId,
			"username": claims.Username,
			"role":     claims.Role,
			"tenantId": claims.TenantId,
		})
	})

	mountConsole(r, inertia, st)

	api := r.Group(mount, func(c *gin.Context) {
		claims, err := identity(c)
		if err != nil {
			c.AbortWithStatusJSON(401, gin.H{"error": err.Error()})
			return
		}
		c.Set("claims", claims)
	})
	api.GET("/backend", func(c *gin.Context) {
		c.JSON(200, gin.H{
			"driver": st.upstream.Name(),
			"compat": gin.H{
				"nacos":  mount + "/compat/nacos/v1/cs/configs",
				"apollo": mount + "/compat/apollo/configs/:appId/:cluster/:namespace",
			},
		})
	})
	api.GET("/items", st.handleListItems())
	api.GET("/watch", st.handleWatch())
	api.PUT("/items/:namespace/:key", st.handleUpsert(inertia))
	api.DELETE("/items/:namespace/:key", st.handleDelete(inertia))

	// 下游 Nacos / Apollo 客户端兼容协议端点
	api.GET("/compat/nacos/v1/cs/configs", st.handleNacosGet())
	api.POST("/compat/nacos/v1/cs/configs", st.handleNacosPost())
	api.DELETE("/compat/nacos/v1/cs/configs", st.handleNacosDelete())
	api.GET("/compat/apollo/configs/:appId/:cluster/:namespace", st.handleApolloGet())

	return r, inertia
}

// ── 核心读写逻辑（含上游同步与本地 HA 镜像缓存）────────────────

type itemDTO struct {
	ID        int64  `json:"id"`
	TenantID  int    `json:"tenantId"`
	Namespace string `json:"namespace"`
	Key       string `json:"key"`
	Value     string `json:"value"`
	ValType   string `json:"valType"`
	Encrypted bool   `json:"encrypted"`
	Version   int64  `json:"version"`
	UpdatedBy string `json:"updatedBy"`
	UpdatedAt string `json:"updatedAt"`
}

func (st *configState) syncUpstreamNamespace(ctx context.Context, tenantID int, namespace string) {
	if st.upstream == nil || st.upstream.Name() == "postgres" {
		return
	}
	kv, err := st.upstream.FetchNamespace(ctx, tenantID, namespace)
	if err != nil || len(kv) == 0 {
		return // 上游不可达时自动降级读取本地 PostgreSQL 缓存
	}
	for k, v := range kv {
		_ = st.upsertLocal(ctx, tenantID, namespace, k, v, "text", false, "upstream:"+st.upstream.Name())
	}
}

func (st *configState) nextVersion(ctx context.Context, tenantID int, namespace string) int64 {
	var maxVer int64
	_ = st.db.WithContext(ctx).
		Model(&ConfigItem{}).
		Where("tenant_id = ? AND namespace = ?", tenantID, namespace).
		Select("COALESCE(MAX(version), 0)").
		Scan(&maxVer).Error
	return maxVer + 1
}

func (st *configState) upsertLocal(ctx context.Context, tenantID int, namespace, key, plainVal, valType string, encrypted bool, actor string) error {
	stored := plainVal
	if encrypted {
		var err error
		stored, err = st.box.seal(plainVal)
		if err != nil {
			return err
		}
		if valType == "" || valType == "text" {
			valType = "secret"
		}
	} else if valType == "" {
		valType = "text"
	}

	ver := st.nextVersion(ctx, tenantID, namespace)
	now := time.Now().UTC()
	item := ConfigItem{
		TenantID:  tenantID,
		Namespace: namespace,
		CfgKey:    key,
		CfgValue:  stored,
		ValType:   valType,
		Encrypted: encrypted,
		Version:   ver,
		UpdatedBy: actor,
		UpdatedAt: now,
	}
	return st.db.WithContext(ctx).
		Clauses(clause.OnConflict{
			Columns: []clause.Column{{Name: "tenant_id"}, {Name: "namespace"}, {Name: "cfg_key"}},
			DoUpdates: clause.Assignments(map[string]any{
				"cfg_value":  stored,
				"val_type":   valType,
				"encrypted":  encrypted,
				"version":    ver,
				"updated_by": actor,
				"updated_at": now,
			}),
		}).Create(&item).Error
}

func (st *configState) saveConfig(ctx context.Context, tenantID int, namespace, key, plainVal, valType string, encrypted bool, actor string) error {
	if st.upstream != nil && st.upstream.Name() != "postgres" && !encrypted {
		if err := st.upstream.Publish(ctx, tenantID, namespace, key, plainVal, valType, actor); err != nil {
			return err
		}
	}
	return st.upsertLocal(ctx, tenantID, namespace, key, plainVal, valType, encrypted, actor)
}

func (st *configState) deleteConfig(ctx context.Context, tenantID int, namespace, key string) (int64, error) {
	if st.upstream != nil && st.upstream.Name() != "postgres" {
		_ = st.upstream.Remove(ctx, tenantID, namespace, key)
	}
	res := st.db.WithContext(ctx).
		Where("tenant_id = ? AND namespace = ? AND cfg_key = ?", tenantID, namespace, key).
		Delete(&ConfigItem{})
	return res.RowsAffected, res.Error
}

func (st *configState) queryNamespace(ctx context.Context, tenantID int, namespace string, revealSecrets bool) ([]itemDTO, int64, error) {
	if namespace != "" {
		st.syncUpstreamNamespace(ctx, tenantID, namespace)
	}
	var rows []ConfigItem
	q := st.db.WithContext(ctx).Where("tenant_id = ?", tenantID)
	if namespace != "" {
		q = q.Where("namespace = ?", namespace)
	}
	if err := q.Order("namespace ASC, cfg_key ASC").Limit(500).Find(&rows).Error; err != nil {
		return nil, 0, err
	}
	var maxVer int64
	out := make([]itemDTO, 0, len(rows))
	for _, r := range rows {
		if r.Version > maxVer {
			maxVer = r.Version
		}
		val := r.CfgValue
		if r.Encrypted {
			if revealSecrets {
				val = st.box.open(r.CfgValue)
			} else {
				val = maskedValue
			}
		}
		ts := ""
		if !r.UpdatedAt.IsZero() {
			ts = r.UpdatedAt.UTC().Format(time.RFC3339)
		}
		out = append(out, itemDTO{
			ID:        r.ID,
			TenantID:  r.TenantID,
			Namespace: r.Namespace,
			Key:       r.CfgKey,
			Value:     val,
			ValType:   r.ValType,
			Encrypted: r.Encrypted,
			Version:   r.Version,
			UpdatedBy: r.UpdatedBy,
			UpdatedAt: ts,
		})
	}
	return out, maxVer, nil
}

// ── REST 与热更新监听端点 ────────────────────────────────────

func canReadServiceScope(claims *Claims) bool {
	if claims == nil {
		return false
	}
	return claims.HasScope("svc-config:read") || claims.HasScope("svc-config:write")
}

func canWriteConfig(claims *Claims) bool {
	if claims == nil {
		return false
	}
	if claims.Role == "admin" {
		return true
	}
	if claims.TokenType == "service" || claims.CallerSvc != "" {
		return claims.HasScope("svc-config:write")
	}
	return false
}

func canRevealSecrets(claims *Claims, targetTenant int) bool {
	if claims == nil {
		return false
	}
	if claims.TokenType == "service" {
		return canReadServiceScope(claims) && (claims.TenantId == 0 || claims.TenantId == targetTenant)
	}
	if claims.CallerSvc != "" && canReadServiceScope(claims) {
		return claims.IsSuperAdmin() || claims.TenantId == targetTenant
	}
	if claims.Role == "admin" && (claims.TenantId == 0 || claims.TenantId == targetTenant) {
		return true
	}
	return false
}

func resolveItemsTenant(c *gin.Context, claims *Claims, needWrite bool) (int, bool) {
	if claims == nil {
		c.JSON(401, gin.H{"error": "authentication required"})
		return 0, false
	}
	if claims.TokenType == "service" {
		if needWrite && !claims.HasScope("svc-config:write") {
			c.JSON(403, gin.H{"error": "svc-config:write scope required"})
			return 0, false
		}
		if !needWrite && !canReadServiceScope(claims) {
			c.JSON(403, gin.H{"error": "svc-config:read scope required"})
			return 0, false
		}
	}
	raw := strings.TrimSpace(firstNonEmpty(c.Query("tenantId"), c.Query("tenant")))
	if raw == "" {
		return claims.TenantId, true
	}
	tid, err := strconv.Atoi(raw)
	if err != nil || tid < 0 {
		c.JSON(400, gin.H{"error": "invalid tenantId"})
		return 0, false
	}
	if tid == claims.TenantId {
		return tid, true
	}
	canOverride := claims.IsSuperAdmin() || (claims.TokenType == "service" && claims.TenantId == 0)
	if !canOverride {
		c.JSON(403, gin.H{"error": "cannot override tenantId"})
		return 0, false
	}
	return tid, true
}

func actorName(claims *Claims) string {
	if claims == nil {
		return ""
	}
	if claims.Username != "" {
		return claims.Username
	}
	return claims.EffectiveSvc()
}

func (st *configState) handleListItems() gin.HandlerFunc {
	return func(c *gin.Context) {
		claims := claimsOf(c)
		tid, ok := resolveItemsTenant(c, claims, false)
		if !ok {
			return
		}
		ns := strings.TrimSpace(c.Query("namespace"))
		reveal := false
		if claims.TokenType == "service" {
			reveal = canRevealSecrets(claims, tid)
		} else if c.Query("reveal") == "1" {
			reveal = canRevealSecrets(claims, tid)
		}
		items, ver, err := st.queryNamespace(c.Request.Context(), tid, ns, reveal)
		if err != nil {
			c.JSON(500, gin.H{"error": "query failed"})
			return
		}
		c.JSON(200, gin.H{"backend": st.upstream.Name(), "version": ver, "items": items})
	}
}

func (st *configState) handleWatch() gin.HandlerFunc {
	return func(c *gin.Context) {
		claims := claimsOf(c)
		tid, ok := resolveItemsTenant(c, claims, false)
		if !ok {
			return
		}
		ns := strings.TrimSpace(c.DefaultQuery("namespace", "default"))
		since, _ := strconv.ParseInt(c.DefaultQuery("sinceVersion", "0"), 10, 64)
		reveal := canRevealSecrets(claims, tid)
		items, ver, err := st.queryNamespace(c.Request.Context(), tid, ns, reveal)
		if err != nil {
			c.JSON(500, gin.H{"error": "watch failed"})
			return
		}
		if ver <= since {
			c.JSON(200, gin.H{"changed": false, "version": ver})
			return
		}
		kv := make(map[string]string, len(items))
		for _, it := range items {
			kv[it.Key] = it.Value
		}
		c.JSON(200, gin.H{"changed": true, "version": ver, "configs": kv, "items": items})
	}
}

func (st *configState) handleUpsert(inertia *pfinertia.Engine) gin.HandlerFunc {
	return func(c *gin.Context) {
		claims := claimsOf(c)
		if !canWriteConfig(claims) {
			c.JSON(403, gin.H{"error": "admin or svc-config:write scope required"})
			return
		}
		tid, ok := resolveItemsTenant(c, claims, true)
		if !ok {
			return
		}
		ns := strings.TrimSpace(c.Param("namespace"))
		key := strings.TrimSpace(c.Param("key"))
		if !nsRe.MatchString(ns) || !keyRe.MatchString(key) {
			c.JSON(400, gin.H{"error": "invalid namespace or key"})
			return
		}
		var in struct {
			Value     string `json:"value"`
			ValType   string `json:"valType"`
			Encrypted bool   `json:"encrypted"`
		}
		if err := c.ShouldBindJSON(&in); err != nil {
			c.JSON(400, gin.H{"error": "invalid json"})
			return
		}
		if in.ValType == "secret" {
			in.Encrypted = true
		}
		if err := st.saveConfig(c.Request.Context(), tid, ns, key, in.Value, in.ValType, in.Encrypted, actorName(claims)); err != nil {
			if pfinertia.IsInertia(c) {
				inertia.SetFlash(c, "error", "配置写入失败: "+err.Error())
				inertia.Redirect(c, consoleBackURL(c))
				return
			}
			c.JSON(502, gin.H{"error": err.Error()})
			return
		}
		if pfinertia.IsInertia(c) {
			inertia.SetFlash(c, "success", "配置已更新并触发新版本号")
			inertia.Redirect(c, consoleBackURL(c))
			return
		}
		c.JSON(200, gin.H{"ok": true})
	}
}

func (st *configState) handleDelete(inertia *pfinertia.Engine) gin.HandlerFunc {
	return func(c *gin.Context) {
		claims := claimsOf(c)
		if !canWriteConfig(claims) {
			c.JSON(403, gin.H{"error": "admin or svc-config:write scope required"})
			return
		}
		tid, ok := resolveItemsTenant(c, claims, true)
		if !ok {
			return
		}
		ns := strings.TrimSpace(c.Param("namespace"))
		key := strings.TrimSpace(c.Param("key"))
		affected, err := st.deleteConfig(c.Request.Context(), tid, ns, key)
		if err != nil {
			c.JSON(500, gin.H{"error": "delete failed"})
			return
		}
		if affected == 0 {
			if pfinertia.IsInertia(c) {
				inertia.SetFlash(c, "error", "未找到该配置项")
				inertia.Redirect(c, consoleBackURL(c))
				return
			}
			c.JSON(404, gin.H{"error": "config not found"})
			return
		}
		if pfinertia.IsInertia(c) {
			inertia.SetFlash(c, "success", "配置已删除")
			inertia.Redirect(c, consoleBackURL(c))
			return
		}
		c.JSON(200, gin.H{"ok": true})
	}
}

// ── 下游兼容协议：Nacos v1 OpenAPI & Apollo Config Service ───

func (st *configState) handleNacosGet() gin.HandlerFunc {
	return func(c *gin.Context) {
		claims := claimsOf(c)
		if claims.TokenType == "service" && !canReadServiceScope(claims) {
			c.String(403, "svc-config:read scope required")
			return
		}
		dataID := strings.TrimSpace(c.Query("dataId"))
		group := strings.TrimSpace(c.Query("group"))
		if (group == "" || group == "DEFAULT_GROUP") && strings.TrimSpace(c.Query("namespace")) != "" {
			group = strings.TrimSpace(c.Query("namespace"))
		}
		if group == "" {
			group = "DEFAULT_GROUP"
		}
		if dataID == "" {
			c.String(400, "dataId required")
			return
		}
		tid := resolveCompatTenant(claims, c.Query("tenant"))
		reveal := canRevealSecrets(claims, tid)
		items, _, err := st.queryNamespace(c.Request.Context(), tid, group, reveal)
		if err != nil {
			c.String(500, "query error")
			return
		}
		for _, it := range items {
			if it.Key == dataID {
				if it.Encrypted && !reveal {
					c.String(403, "forbidden")
					return
				}
				c.Data(200, "text/plain; charset=utf-8", []byte(it.Value))
				return
			}
		}
		c.String(404, "config data not exist")
	}
}

func (st *configState) handleNacosPost() gin.HandlerFunc {
	return func(c *gin.Context) {
		claims := claimsOf(c)
		if !canWriteConfig(claims) {
			c.String(403, "false")
			return
		}
		dataID := strings.TrimSpace(firstNonEmpty(c.PostForm("dataId"), c.Query("dataId")))
		group := strings.TrimSpace(firstNonEmpty(c.PostForm("group"), c.Query("group")))
		if (group == "" || group == "DEFAULT_GROUP") && strings.TrimSpace(firstNonEmpty(c.PostForm("namespace"), c.Query("namespace"))) != "" {
			group = strings.TrimSpace(firstNonEmpty(c.PostForm("namespace"), c.Query("namespace")))
		}
		if group == "" {
			group = "DEFAULT_GROUP"
		}
		content := firstNonEmpty(c.PostForm("content"), c.Query("content"))
		valType := strings.TrimSpace(firstNonEmpty(c.PostForm("type"), c.Query("type"), "text"))
		tenantRaw := firstNonEmpty(c.PostForm("tenant"), c.Query("tenant"))
		if !nsRe.MatchString(group) || !keyRe.MatchString(dataID) {
			c.String(400, "false")
			return
		}
		tid := resolveCompatTenant(claims, tenantRaw)
		if err := st.saveConfig(c.Request.Context(), tid, group, dataID, content, valType, valType == "secret", actorName(claims)); err != nil {
			c.String(500, "false")
			return
		}
		c.Data(200, "text/plain; charset=utf-8", []byte("true"))
	}
}

func (st *configState) handleNacosDelete() gin.HandlerFunc {
	return func(c *gin.Context) {
		claims := claimsOf(c)
		if !canWriteConfig(claims) {
			c.String(403, "false")
			return
		}
		dataID := strings.TrimSpace(c.Query("dataId"))
		group := strings.TrimSpace(c.Query("group"))
		if (group == "" || group == "DEFAULT_GROUP") && strings.TrimSpace(c.Query("namespace")) != "" {
			group = strings.TrimSpace(c.Query("namespace"))
		}
		if group == "" {
			group = "DEFAULT_GROUP"
		}
		tid := resolveCompatTenant(claims, c.Query("tenant"))
		_, err := st.deleteConfig(c.Request.Context(), tid, group, dataID)
		if err != nil {
			c.String(500, "false")
			return
		}
		c.Data(200, "text/plain; charset=utf-8", []byte("true"))
	}
}

func (st *configState) handleApolloGet() gin.HandlerFunc {
	return func(c *gin.Context) {
		claims := claimsOf(c)
		if claims.TokenType == "service" && !canReadServiceScope(claims) {
			c.JSON(403, gin.H{"error": "svc-config:read scope required"})
			return
		}
		appID := c.Param("appId")
		cluster := c.Param("cluster")
		ns := strings.TrimSuffix(c.Param("namespace"), ".properties")
		tid := resolveCompatTenant(claims, c.Query("tenant"))
		reveal := canRevealSecrets(claims, tid)
		items, ver, err := st.queryNamespace(c.Request.Context(), tid, ns, reveal)
		if err != nil {
			c.JSON(500, gin.H{"error": "apollo query failed"})
			return
		}
		releaseKey := fmt.Sprintf("%s-%s-%s-v%d", appID, cluster, ns, ver)
		if c.Query("releaseKey") != "" && c.Query("releaseKey") == releaseKey {
			c.Status(http.StatusNotModified)
			return
		}
		cfgs := make(map[string]string, len(items))
		for _, it := range items {
			cfgs[it.Key] = it.Value
		}
		c.JSON(200, gin.H{
			"appId":          appID,
			"cluster":        cluster,
			"namespaceName":  ns,
			"configurations": cfgs,
			"releaseKey":     releaseKey,
		})
	}
}

// ── Inertia Console 管理界面 ────────────────────────────────

func mountConsole(r *gin.Engine, inertia *pfinertia.Engine, st *configState) {
	inertia.MountStatic(r)

	renderConsole := func(c *gin.Context) {
		claims := consoleClaims(c)
		filterNS := strings.TrimSpace(c.Query("namespace"))

		authProp := gin.H{
			"authenticated": claims != nil,
			"isAdmin":       claims != nil && claims.Role == "admin",
		}
		if claims != nil {
			authProp["userId"] = claims.UserId
			authProp["username"] = claims.Username
			authProp["role"] = claims.Role
			authProp["tenantId"] = claims.TenantId
		}

		inertia.Render(c, "Console/Index", pfinertia.Props{
			"auth":    authProp,
			"backend": st.upstream.Name(),
			"filters": gin.H{"namespace": filterNS},
			"items": pfinertia.LazyOnVisit(func(c *gin.Context) (any, error) {
				if claims == nil {
					return []itemDTO{}, nil
				}
				items, _, err := st.queryNamespace(c.Request.Context(), claims.TenantId, filterNS, false)
				return items, err
			}),
		})
	}

	r.GET(consolePrefix, renderConsole)
	r.GET(consolePrefix+"/", renderConsole)

	r.POST(consolePrefix+"/save", func(c *gin.Context) {
		claims, err := identity(c)
		if err != nil {
			c.AbortWithStatusJSON(401, gin.H{"error": err.Error()})
			return
		}
		if claims.Role != "admin" {
			c.AbortWithStatusJSON(403, gin.H{"error": "admin required"})
			return
		}
		var in struct {
			Namespace string `json:"namespace"`
			Key       string `json:"key"`
			Value     string `json:"value"`
			ValType   string `json:"valType"`
			Encrypted bool   `json:"encrypted"`
		}
		if err := c.ShouldBindJSON(&in); err != nil {
			if pfinertia.IsInertia(c) {
				inertia.SetFlash(c, "error", "请求格式无效")
				inertia.Redirect(c, consoleBackURL(c))
				return
			}
			c.JSON(400, gin.H{"error": "invalid body"})
			return
		}
		in.Namespace = strings.TrimSpace(in.Namespace)
		if in.Namespace == "" {
			in.Namespace = "default"
		}
		in.Key = strings.TrimSpace(in.Key)
		errs := map[string]string{}
		if !nsRe.MatchString(in.Namespace) {
			errs["namespace"] = "命名空间仅允许字母、数字、点、下划线或连字符"
		}
		if !keyRe.MatchString(in.Key) {
			errs["key"] = "配置键名非法"
		}
		if len(errs) > 0 {
			if pfinertia.IsInertia(c) {
				inertia.SetValidationErrors(c, errs)
				inertia.Redirect(c, consoleBackURL(c))
				return
			}
			c.JSON(400, gin.H{"error": "validation failed", "errors": errs})
			return
		}
		if in.ValType == "secret" {
			in.Encrypted = true
		}
		if err := st.saveConfig(c.Request.Context(), claims.TenantId, in.Namespace, in.Key, in.Value, in.ValType, in.Encrypted, claims.Username); err != nil {
			if pfinertia.IsInertia(c) {
				inertia.SetFlash(c, "error", "保存失败: "+err.Error())
				inertia.Redirect(c, consoleBackURL(c))
				return
			}
			c.JSON(500, gin.H{"error": err.Error()})
			return
		}
		if pfinertia.IsInertia(c) {
			inertia.SetFlash(c, "success", "配置已保存")
			inertia.Redirect(c, consoleBackURL(c))
			return
		}
		c.JSON(200, gin.H{"ok": true})
	})
}

func consoleBackURL(c *gin.Context) string {
	ref := strings.TrimSpace(c.GetHeader("Referer"))
	if idx := strings.Index(ref, consolePrefix); idx >= 0 {
		return ref[idx:]
	}
	return consolePrefix
}

func claimsOf(c *gin.Context) *Claims { return c.MustGet("claims").(*Claims) }

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

func openDBWithRetry(dsn string) *gorm.DB {
	for i := 0; i < 30; i++ {
		ormDB, err := pform.Open(dsn)
		if err == nil {
			if sqlDB, dbErr := ormDB.DB(); dbErr == nil && sqlDB.Ping() == nil {
				return ormDB
			}
		}
		log.Printf("waiting for database (%d/30)", i+1)
		time.Sleep(2 * time.Second)
	}
	log.Fatal("database unreachable")
	return nil
}

func mustEnv(name string) string {
	v := os.Getenv(name)
	if v == "" {
		log.Fatalf("%s is required", name)
	}
	return v
}
