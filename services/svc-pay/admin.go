// 管理接口：平台 admin 或持有 operator 角色的用户（角色来自 svc-grants，见 roles.go）。
package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"net/http"

	"github.com/gin-gonic/gin"

	"platfarm/svc-pay/channel"
	"platfarm/svc-pay/channel/wxpay"
)

func requireOperator(c *gin.Context) (*Claims, bool) { return requireRole(c, roleOperator) }

// handleSyncPlatformCert POST /admin/channel-config/wxpay/platform-cert {ownerType, ownerId}：
// 用已配置的服务商参数拉取微信平台证书，解密后把公钥与序列号并入渠道参数
// （wx_platform_cert / wx_platform_cert_serial）。证书模式商户的回调验签与进件敏感字段加密依赖它。
func handleSyncPlatformCert(c *gin.Context) {
	claims, ok := requireOperator(c)
	if !ok {
		return
	}
	var in struct {
		OwnerType string `json:"ownerType"`
		OwnerID   string `json:"ownerId"`
		IfCode    string `json:"ifCode"`
	}
	if c.ShouldBindJSON(&in) != nil || in.OwnerID == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "ownerId 必填"})
		return
	}
	if in.OwnerType == "" {
		in.OwnerType = "isv"
	}
	if in.IfCode == "" {
		in.IfCode = "wxpay_partner"
	}
	if in.IfCode != "wxpay_partner" && in.IfCode != "wxpay_ecommerce" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "只有微信渠道有平台证书"})
		return
	}
	ctx := c.Request.Context()
	tenant, err := ownerTenant(ctx, in.OwnerType, in.OwnerID)
	if notFound(err) {
		c.JSON(http.StatusNotFound, gin.H{"error": "参数归属不存在"})
		return
	}
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "查询失败"})
		return
	}
	if denyOtherTenant(c, claims, tenant, "参数归属") {
		return
	}
	params, err := loadChannelParams(ctx, in.OwnerType, in.OwnerID, in.IfCode)
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": in.IfCode + " 渠道参数未配置"})
		return
	}
	cert, err := wxpay.FetchPlatformCert(ctx, params)
	if err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": err.Error()})
		return
	}
	// 只并入这两个键：拉证书期间别人改过的其它参数不能被这里的旧快照盖回去。
	if err := mergeChannelParams(ctx, in.OwnerType, in.OwnerID, in.IfCode, map[string]string{
		"wx_platform_cert": cert.PublicKeyPEM, "wx_platform_cert_serial": cert.Serial,
	}, tenant); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "保存失败"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"serial": cert.Serial, "notAfter": cert.NotAfter})
}

// ── 服务商 ──────────────────────────────────────────────────

func handleCreateISV(c *gin.Context) {
	claims, ok := requireOperator(c)
	if !ok {
		return
	}
	var in struct {
		IsvNo         string `json:"isvNo"`
		IsvName       string `json:"isvName"`
		FundMode      string `json:"fundMode"`
		RebateRateBps int    `json:"rebateRateBps"` // 渠道返佣费率（万分位），下单时快照到订单
		TenantID      *int   `json:"tenantId"`      // 仅平台管理员可指定；默认调用者租户
	}
	if c.ShouldBindJSON(&in) != nil || in.IsvNo == "" || in.IsvName == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "isvNo 与 isvName 必填"})
		return
	}
	tenant, ok := targetTenant(c, claims, in.TenantID)
	if !ok {
		return
	}
	if in.FundMode == "" {
		in.FundMode = "direct"
	}
	if in.FundMode != "direct" && in.FundMode != "controlled" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "fundMode 只能是 direct 或 controlled"})
		return
	}
	if in.RebateRateBps < 0 || in.RebateRateBps > 1000 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "rebateRateBps 须在 0..1000"})
		return
	}
	ctx := c.Request.Context()
	tx, err := db.Begin(ctx)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "创建失败"})
		return
	}
	defer func() { _ = tx.Rollback(ctx) }()
	// 已存在的服务商：锁住它的行，先确认归属，再检查返佣费率不高于它名下任何一条真实渠道通道的手续费率
	// （rebate_rules.go）。这把排他锁与设置通道时的共享锁互斥，检查与写入之间不会插进一条更低的通道。
	var curTenant int
	switch err := tx.QueryRow(ctx, `SELECT tenant_id FROM pay_isv WHERE isv_no=$1 FOR UPDATE`, in.IsvNo).Scan(&curTenant); {
	case err == nil:
		if !inTenant(claims, curTenant) {
			c.JSON(http.StatusForbidden, gin.H{"error": "服务商不属于当前租户"})
			return
		}
		if in.RebateRateBps > 0 {
			conflict, cerr := isvPassageConflict(ctx, tx, in.IsvNo, in.RebateRateBps)
			if cerr != nil {
				c.JSON(http.StatusInternalServerError, gin.H{"error": "查询失败"})
				return
			}
			if conflict != nil {
				c.JSON(http.StatusConflict, gin.H{"error": rebateTooHighMsg(claims, in.RebateRateBps, conflict), "code": "rebate_exceeds_fee"})
				return
			}
		}
	case !notFound(err):
		c.JSON(http.StatusInternalServerError, gin.H{"error": "创建失败"})
		return
	}
	// 已存在的服务商只能由其所属租户（或平台管理员）修改；归属租户不随更新改变。
	tag, err := tx.Exec(ctx, `INSERT INTO pay_isv (isv_no, isv_name, fund_mode, rebate_rate_bps, tenant_id)
		VALUES ($1,$2,$3,$4,$5)
		ON CONFLICT (isv_no) DO UPDATE SET isv_name=$2, fund_mode=$3, rebate_rate_bps=$4, updated_at=now()
		WHERE pay_isv.tenant_id=$6 OR $7::bool`,
		in.IsvNo, in.IsvName, in.FundMode, in.RebateRateBps, tenant, claims.TenantId, isPlatformAdmin(claims))
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "创建失败"})
		return
	}
	if tag.RowsAffected() == 0 {
		c.JSON(http.StatusForbidden, gin.H{"error": "服务商不属于当前租户"})
		return
	}
	if err := tx.Commit(ctx); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "创建失败"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"isvNo": in.IsvNo, "fundMode": in.FundMode})
}

func handleListISVs(c *gin.Context) {
	claims, ok := requireOperator(c)
	if !ok {
		return
	}
	scope, args := tenantScope(claims)
	// 平台（租户 0）的服务商可被各租户挂靠，列表里一并给出。
	rows, err := db.Query(c.Request.Context(), `SELECT isv_no, isv_name, fund_mode, rebate_rate_bps, state, tenant_id
		FROM pay_isv WHERE `+scope+` OR tenant_id=0 ORDER BY created_at DESC LIMIT 200`, args...)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "查询失败"})
		return
	}
	defer rows.Close()
	type isvItem struct {
		IsvNo         string `json:"isvNo"`
		IsvName       string `json:"isvName"`
		FundMode      string `json:"fundMode"`
		RebateRateBps int    `json:"rebateRateBps"`
		State         string `json:"state"`
		TenantID      int    `json:"tenantId"`
	}
	items := []isvItem{}
	for rows.Next() {
		var it isvItem
		if rows.Scan(&it.IsvNo, &it.IsvName, &it.FundMode, &it.RebateRateBps, &it.State, &it.TenantID) == nil {
			items = append(items, it)
		}
	}
	c.JSON(http.StatusOK, gin.H{"items": items})
}

// targetTenant 新建对象的归属租户：默认调用者租户；只有平台管理员能指定其他租户。失败已写响应。
func targetTenant(c *gin.Context, claims *Claims, requested *int) (int, bool) {
	if requested == nil || *requested == claims.TenantId {
		return claims.TenantId, true
	}
	if !isPlatformAdmin(claims) {
		c.JSON(http.StatusForbidden, gin.H{"error": "只有平台管理员可以为其他租户创建"})
		return 0, false
	}
	return *requested, true
}

// ── 商户 ────────────────────────────────────────────────────

func handleCreateMerchant(c *gin.Context) {
	claims, ok := requireOperator(c)
	if !ok {
		return
	}
	var in struct {
		MchNo        string `json:"mchNo"`
		MchName      string `json:"mchName"`
		MchShortName string `json:"mchShortName"`
		MchType      int    `json:"mchType"`
		IsvNo        string `json:"isvNo"`
		ContactName  string `json:"contactName"`
		ContactPhone string `json:"contactPhone"`
		TenantID     *int   `json:"tenantId"` // 仅平台管理员可指定；默认调用者租户
	}
	if c.ShouldBindJSON(&in) != nil || in.MchName == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "mchName 必填"})
		return
	}
	if in.MchNo == "" {
		in.MchNo = newOrderID("M")
	}
	if in.MchType == 0 {
		in.MchType = 2
	}
	tenant, ok := targetTenant(c, claims, in.TenantID)
	if !ok {
		return
	}
	// 挂到服务商下等于使用它的渠道凭据：只能挂本租户或平台（租户 0）的服务商。
	if in.IsvNo != "" {
		isvTenant, err := ownerTenant(c.Request.Context(), "isv", in.IsvNo)
		if notFound(err) {
			c.JSON(http.StatusNotFound, gin.H{"error": "服务商不存在"})
			return
		}
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "查询失败"})
			return
		}
		if !isvUsable(isvTenant, tenant) {
			c.JSON(http.StatusForbidden, gin.H{"error": "服务商不属于当前租户"})
			return
		}
	}
	_, err := db.Exec(c.Request.Context(), `INSERT INTO pay_merchant
		(mch_no, mch_name, mch_short_name, mch_type, isv_no, contact_name, contact_phone, tenant_id)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8)`,
		in.MchNo, in.MchName, in.MchShortName, in.MchType, in.IsvNo, in.ContactName, in.ContactPhone, tenant)
	if isUniqueViolation(err) {
		c.JSON(http.StatusConflict, gin.H{"error": "商户号已存在"})
		return
	}
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "创建失败"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"mchNo": in.MchNo})
}

func handleListMerchants(c *gin.Context) {
	claims, ok := requireOperator(c)
	if !ok {
		return
	}
	scope, args := tenantScope(claims)
	rows, err := db.Query(c.Request.Context(), `SELECT `+merchantCols+`
		FROM pay_merchant WHERE `+scope+` ORDER BY created_at DESC LIMIT 200`, args...)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "查询失败"})
		return
	}
	items := []*merchantItem{}
	byNo := map[string]*merchantItem{}
	nos := []string{}
	for rows.Next() {
		m := &merchantItem{SubAccounts: []subAccount{}}
		if rows.Scan(m.scanDest()...) == nil {
			m.Rebate = m.RebateRateBps
			items = append(items, m)
			byNo[m.MchNo] = m
			nos = append(nos, m.MchNo)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "查询失败"})
		return
	}
	if len(nos) > 0 {
		subs, err := merchantSubAccounts(c.Request.Context(), nos)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "查询失败"})
			return
		}
		for no, list := range subs {
			byNo[no].SubAccounts = list
		}
		prows, err := db.Query(c.Request.Context(), `SELECT mch_no, username, open_app_key, state FROM pay_merchant_portal
			WHERE mch_no = ANY($1)`, nos)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "查询失败"})
			return
		}
		defer prows.Close()
		for prows.Next() {
			var no string
			var p portalView
			if prows.Scan(&no, &p.Username, &p.AppKey, &p.State) == nil {
				byNo[no].Portal = &p
			}
		}
	}
	c.JSON(http.StatusOK, gin.H{"items": items})
}

// merchantSubAccounts 一批商户各自在各渠道的子商户号。
func merchantSubAccounts(ctx context.Context, mchNos []string) (map[string][]subAccount, error) {
	out := map[string][]subAccount{}
	rows, err := db.Query(ctx, `SELECT owner_id, if_code, if_params FROM pay_channel_config
		WHERE owner_type='merchant' AND state='active' AND owner_id = ANY($1) ORDER BY if_code`, mchNos)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var ownerID, ifCode, sealed string
		if rows.Scan(&ownerID, &ifCode, &sealed) != nil {
			continue
		}
		plain, err := open(sealed)
		if err != nil {
			continue
		}
		if no := subAccountNo(parseParams(plain)); no != "" {
			out[ownerID] = append(out[ownerID], subAccount{IfCode: ifCode, SubMchID: no})
		}
	}
	return out, rows.Err()
}

// subAccount 商户在某个渠道的子商户号（微信特约 / 二级商户号 sub_mchid，支付宝直付通 smid）。
type subAccount struct {
	IfCode   string `json:"ifCode"`
	SubMchID string `json:"subMchid"`
}

// merchantItem 商户列表行：台账字段 + 各渠道的子商户号 + 商户登录开通情况。子商户号不是密钥，可以回显。
type merchantItem struct {
	Merchant
	// Rebate 商户单独的返佣费率（万分位），null = 跟随服务商。服务商的收入，只在管理端出现。
	Rebate      *int         `json:"rebateRateBps"`
	SubAccounts []subAccount `json:"subAccounts"`
	Portal      *portalView  `json:"portal,omitempty"` // nil = 还没开通商户登录
}

func subAccountNo(params map[string]string) string {
	for _, k := range []string{"sub_mchid", "smid"} {
		if v := params[k]; v != "" {
			return v
		}
	}
	return ""
}

// ── 应用 ────────────────────────────────────────────────────

func handleCreateApp(c *gin.Context) {
	claims, ok := requireOperator(c)
	if !ok {
		return
	}
	var in struct {
		AppName string `json:"appName"`
		MchNo   string `json:"mchNo"`
	}
	if c.ShouldBindJSON(&in) != nil || in.MchNo == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "mchNo 必填"})
		return
	}
	mch, err := loadMerchant(c.Request.Context(), in.MchNo)
	if notFound(err) {
		c.JSON(http.StatusNotFound, gin.H{"error": "商户不存在"})
		return
	}
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "查询失败"})
		return
	}
	if denyOtherTenant(c, claims, mch.TenantID, "商户") {
		return
	}
	appID, secret, err := createApp(c.Request.Context(), mch, in.AppName)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "创建失败"})
		return
	}
	// 明文密钥只此一次。
	c.JSON(http.StatusOK, gin.H{"appId": appID, "appSecret": secret, "note": "密钥仅显示一次"})
}

// createApp 给商户建一个应用，返回 App-Id 与签名密钥明文。
// 签名校验需要原文，故密封而非哈希；库泄露本身还原不了明文。
func createApp(ctx context.Context, mch Merchant, name string) (appID, secret string, err error) {
	secret = newSecret()
	sealed, err := seal(secret)
	if err != nil {
		return "", "", err
	}
	appID = newOrderID("A")
	if _, err = db.Exec(ctx, `INSERT INTO pay_app (app_id, app_name, mch_no, app_secret, tenant_id)
		VALUES ($1,$2,$3,$4,$5)`, appID, name, mch.MchNo, sealed, mch.TenantID); err != nil {
		return "", "", err
	}
	return appID, secret, nil
}

// ── 渠道参数与路由 ──────────────────────────────────────────

func handlePutChannelConfig(c *gin.Context) {
	claims, ok := requireOperator(c)
	if !ok {
		return
	}
	var in struct {
		OwnerType string            `json:"ownerType"`
		OwnerID   string            `json:"ownerId"`
		IfCode    string            `json:"ifCode"`
		Params    map[string]string `json:"params"`
		// Merge 为 true 时在已有参数上叠加（非空覆盖、空串删除、未出现的键保留）；
		// 默认整体替换，会丢掉没有带上的键（包括同步来的平台证书）。
		Merge bool `json:"merge"`
	}
	if c.ShouldBindJSON(&in) != nil || in.OwnerID == "" || in.IfCode == "" || len(in.Params) == 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "ownerId、ifCode、params 必填"})
		return
	}
	if in.OwnerType != "isv" && in.OwnerType != "merchant" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "ownerType 只能是 isv 或 merchant"})
		return
	}
	if channel.Ways(in.IfCode) == nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "未知渠道 " + in.IfCode})
		return
	}
	// 渠道参数决定钱进谁的账户：只能改本租户服务商/商户的参数。
	tenant, err := ownerTenant(c.Request.Context(), in.OwnerType, in.OwnerID)
	if notFound(err) {
		c.JSON(http.StatusNotFound, gin.H{"error": "参数归属不存在"})
		return
	}
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "查询失败"})
		return
	}
	if denyOtherTenant(c, claims, tenant, "参数归属") {
		return
	}
	if bad := channel.CheckParams(in.IfCode, in.OwnerType, in.Params); bad != "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": bad, "code": "channel_params_format"})
		return
	}
	if in.Merge {
		if err := mergeChannelParams(c.Request.Context(), in.OwnerType, in.OwnerID, in.IfCode, in.Params, tenant); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "保存失败"})
			return
		}
		c.JSON(http.StatusOK, gin.H{"ok": true})
		return
	}
	sealed, err := mustSealParams(in.Params)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "加密失败"})
		return
	}
	_, err = db.Exec(c.Request.Context(), `INSERT INTO pay_channel_config (owner_type, owner_id, if_code, if_params, tenant_id)
		VALUES ($1,$2,$3,$4,$5)
		ON CONFLICT (owner_type, owner_id, if_code) DO UPDATE SET if_params=$4, tenant_id=$5, updated_at=now()`,
		in.OwnerType, in.OwnerID, in.IfCode, sealed, tenant)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "保存失败"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true})
}

func handlePutPassage(c *gin.Context) {
	claims, ok := requireOperator(c)
	if !ok {
		return
	}
	var in struct {
		AppID   string `json:"appId"`
		IfCode  string `json:"ifCode"`
		WayCode string `json:"wayCode"`
		RateBps int    `json:"rateBps"`
	}
	if c.ShouldBindJSON(&in) != nil || in.AppID == "" || in.IfCode == "" || in.WayCode == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "appId、ifCode、wayCode 必填"})
		return
	}
	if in.RateBps < 0 || in.RateBps > 10000 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "rateBps 须在 0..10000（万分位）"})
		return
	}
	supported := false
	for _, w := range channel.Ways(in.IfCode) {
		if w == in.WayCode {
			supported = true
		}
	}
	if !supported {
		c.JSON(http.StatusBadRequest, gin.H{"error": "渠道不支持该支付方式"})
		return
	}
	app, err := loadApp(c.Request.Context(), in.AppID)
	if notFound(err) {
		c.JSON(http.StatusNotFound, gin.H{"error": "应用不存在"})
		return
	}
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "查询失败"})
		return
	}
	if denyOtherTenant(c, claims, app.TenantID, "应用") {
		return
	}
	// 手续费率不能低于服务商的返佣费率（rebate_rules.go）。服务商行拿共享锁：与改返佣费率（排他锁）互斥，
	// 检查与写入之间返佣费率不会被改高。启用已停用的通道也走这里，同样重新检查。
	ctx := c.Request.Context()
	mch, err := loadMerchant(ctx, app.MchNo)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "查询失败"})
		return
	}
	tx, err := db.Begin(ctx)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "保存失败"})
		return
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if mch.IsvNo != "" && !channel.Simulated(in.IfCode) {
		var isvBps int
		if err := tx.QueryRow(ctx, `SELECT rebate_rate_bps FROM pay_isv WHERE isv_no=$1 FOR SHARE`, mch.IsvNo).
			Scan(&isvBps); err != nil && !notFound(err) {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "查询失败"})
			return
		}
		if msg := passageRateConflict(mch, isvBps, in.IfCode, in.RateBps); msg != "" {
			c.JSON(http.StatusConflict, gin.H{"error": msg, "code": "fee_below_rebate"})
			return
		}
	}
	if _, err = tx.Exec(ctx, `INSERT INTO pay_passage (app_id, mch_no, if_code, way_code, rate_bps, tenant_id)
		VALUES ($1,$2,$3,$4,$5,$6)
		ON CONFLICT (app_id, way_code) DO UPDATE SET if_code=$3, rate_bps=$5, state='active', updated_at=now()`,
		in.AppID, app.MchNo, in.IfCode, in.WayCode, in.RateBps, app.TenantID); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "保存失败"})
		return
	}
	if err := tx.Commit(ctx); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "保存失败"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true})
}

// ── 只读查询 ────────────────────────────────────────────────

func handleListOrders(c *gin.Context) {
	claims, ok := requireOperator(c)
	if !ok {
		return
	}
	scope, args := tenantScope(claims)
	rows, err := db.Query(c.Request.Context(), `SELECT `+orderCols+` FROM pay_order
		WHERE `+scope+` ORDER BY created_at DESC LIMIT 100`, args...)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "查询失败"})
		return
	}
	defer rows.Close()
	items := []adminOrder{}
	for rows.Next() {
		o, serr := scanOrder(rows)
		if serr != nil {
			continue
		}
		it := adminOrder{Order: o, RebateRate: o.RebateRateBps, RebateAmt: o.RebateAmount}
		// 分润是服务商与代理商之间的账：只给服务商所在租户看（代理商的租户就是服务商的租户）。
		if len(o.AgentShares) > 0 && inTenant(claims, o.AgentShares[0].TenantID) {
			it.AgentNo, it.AgentAmount, it.AgentShares = o.AgentNo, o.AgentAmount, o.AgentShares
		}
		items = append(items, it)
	}
	// canRefund：控制台据此决定要不要显示「退款」按钮（协助退款只有平台管理员能用）。
	c.JSON(http.StatusOK, gin.H{"items": items, "canRefund": isPlatformAdmin(claims)})
}

// adminOrder 管理端的订单视图：比开放 API 返回的 Order 多带服务商返佣与代理商分润快照
// （都是服务商的收入或账，商户看不到）。
type adminOrder struct {
	Order
	RebateRate  int          `json:"rebateRateBps"`
	RebateAmt   int64        `json:"rebateAmount"`
	AgentNo     string       `json:"agentNo,omitempty"`
	AgentAmount int64        `json:"agentAmount,omitempty"`
	AgentShares []AgentShare `json:"agentShares,omitempty"`
}

func newSecret() string {
	buf := make([]byte, 24)
	_, _ = rand.Read(buf)
	return hex.EncodeToString(buf)
}

// 避免 json 导入在重构时丢失（响应结构都走 gin.H）。
var _ = json.Marshal
