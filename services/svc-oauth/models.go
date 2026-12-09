package main

import (
	"os"
	"strings"
	"time"

	"github.com/platfarmai/sdk/go/pform"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type OAuthProviderRow struct {
	ID              string    `gorm:"column:id;primaryKey" json:"id"`
	Driver          string    `gorm:"column:driver;not null" json:"driver"` // google | discord | github | wechat | feishu | oidc | oauth2
	DisplayName     string    `gorm:"column:display_name;not null" json:"displayName"`
	Icon            string    `gorm:"column:icon;not null;default:''" json:"icon"`
	Enabled         bool      `gorm:"column:enabled;not null;default:false" json:"enabled"`
	ClientID        string    `gorm:"column:client_id;not null;default:''" json:"clientId"`
	ClientSecretEnc string    `gorm:"column:client_secret_enc;not null;default:''" json:"-"`
	HasSecret       bool      `gorm:"-" json:"hasSecret"`
	CallbackURL     string    `gorm:"-" json:"callbackUrl"`
	Builtin         bool      `gorm:"-" json:"builtin"`
	Scopes          string    `gorm:"column:scopes;not null;default:''" json:"scopes"`
	AuthURL         string    `gorm:"column:auth_url;not null;default:''" json:"authUrl"`
	TokenURL        string    `gorm:"column:token_url;not null;default:''" json:"tokenUrl"`
	UserInfoURL     string    `gorm:"column:userinfo_url;not null;default:''" json:"userInfoUrl"`
	IssuerURL       string    `gorm:"column:issuer_url;not null;default:''" json:"issuerUrl"`
	IDField         string    `gorm:"column:id_field;not null;default:''" json:"idField"`
	NameField       string    `gorm:"column:name_field;not null;default:''" json:"nameField"`
	EmailField      string    `gorm:"column:email_field;not null;default:''" json:"emailField"`
	UseProxy        string    `gorm:"column:use_proxy;not null;default:'auto'" json:"useProxy"`   // auto | proxy | direct
	AuthStyle       string    `gorm:"column:auth_style;not null;default:'post'" json:"authStyle"` // post | basic
	SortOrder       int       `gorm:"column:sort_order;not null;default:100" json:"sortOrder"`
	UpdatedAt       time.Time `gorm:"column:updated_at;autoUpdateTime" json:"updatedAt"`
}

func (OAuthProviderRow) TableName() string {
	return pform.TableName("oauth_providers")
}

type OAuthTicketRow struct {
	TicketKey string `gorm:"column:ticket_key;primaryKey"`
	Payload   string `gorm:"column:payload;not null"`
	ExpiresAt int64  `gorm:"column:expires_at;not null"`
}

func (OAuthTicketRow) TableName() string {
	return pform.TableName("oauth_tickets")
}

type presetSpec struct {
	ID          string
	Driver      string
	DisplayName string
	Icon        string
	Scopes      string
	UseProxy    string
	AuthStyle   string
	SortOrder   int
	EnvID       string
	EnvSecret   string
}

var builtinPresets = []presetSpec{
	{
		ID: "google", Driver: "google", DisplayName: "Google", Icon: "google",
		Scopes: "openid email profile", UseProxy: "auto", SortOrder: 10,
		EnvID: "GOOGLE_CLIENT_ID", EnvSecret: "GOOGLE_CLIENT_SECRET",
	},
	{
		ID: "discord", Driver: "discord", DisplayName: "Discord", Icon: "discord",
		Scopes: "identify email", UseProxy: "auto", SortOrder: 20,
		EnvID: "DISCORD_CLIENT_ID", EnvSecret: "DISCORD_CLIENT_SECRET",
	},
	{
		ID: "x", Driver: "x", DisplayName: "X (Twitter)", Icon: "x",
		Scopes: "users.read tweet.read", UseProxy: "auto", AuthStyle: "basic", SortOrder: 22,
		EnvID: "X_CLIENT_ID", EnvSecret: "X_CLIENT_SECRET",
	},
	{
		ID: "instagram", Driver: "instagram", DisplayName: "Instagram", Icon: "instagram",
		Scopes: "instagram_business_basic", UseProxy: "auto", SortOrder: 24,
		EnvID: "INSTAGRAM_CLIENT_ID", EnvSecret: "INSTAGRAM_CLIENT_SECRET",
	},
	{
		ID: "facebook", Driver: "facebook", DisplayName: "Facebook", Icon: "facebook",
		Scopes: "public_profile,email", UseProxy: "auto", SortOrder: 25,
		EnvID: "FACEBOOK_CLIENT_ID", EnvSecret: "FACEBOOK_CLIENT_SECRET",
	},
	{
		ID: "twitch", Driver: "twitch", DisplayName: "Twitch", Icon: "twitch",
		Scopes: "openid user:read:email", UseProxy: "auto", SortOrder: 28,
		EnvID: "TWITCH_CLIENT_ID", EnvSecret: "TWITCH_CLIENT_SECRET",
	},
	{
		ID: "github", Driver: "github", DisplayName: "GitHub", Icon: "github",
		Scopes: "read:user user:email", UseProxy: "auto", SortOrder: 30,
		EnvID: "GITHUB_CLIENT_ID", EnvSecret: "GITHUB_CLIENT_SECRET",
	},
	{
		ID: "wechat", Driver: "wechat", DisplayName: "微信开放平台", Icon: "wechat",
		Scopes: "snsapi_login", UseProxy: "direct", SortOrder: 40,
		EnvID: "WECHAT_APPID", EnvSecret: "WECHAT_SECRET",
	},
	{
		ID: "feishu", Driver: "feishu", DisplayName: "飞书 / Lark", Icon: "feishu",
		Scopes: "contact:user.base:readonly", UseProxy: "direct", SortOrder: 50,
		EnvID: "FEISHU_APP_ID", EnvSecret: "FEISHU_APP_SECRET",
	},
}

func isBuiltinPresetID(id string) bool {
	for _, p := range builtinPresets {
		if p.ID == id {
			return true
		}
	}
	return false
}

// seedBuiltinProviders 初始化 5 大主流预设渠道（若数据库尚无记录；同时兼容从环境变量首次导入凭据）。
func seedBuiltinProviders(db *gorm.DB) error {
	for _, p := range builtinPresets {
		cid := strings.TrimSpace(os.Getenv(p.EnvID))
		csec := strings.TrimSpace(os.Getenv(p.EnvSecret))
		encSec := ""
		enabled := false
		if cid != "" && csec != "" {
			var err error
			encSec, err = encryptSecret(db, csec)
			if err != nil {
				return err
			}
			enabled = true
		}
		row := OAuthProviderRow{
			ID:              p.ID,
			Driver:          p.Driver,
			DisplayName:     p.DisplayName,
			Icon:            p.Icon,
			Enabled:         enabled,
			ClientID:        cid,
			ClientSecretEnc: encSec,
			Scopes:          p.Scopes,
			UseProxy:        p.UseProxy,
			AuthStyle:       firstNonEmpty(p.AuthStyle, "post"),
			SortOrder:       p.SortOrder,
		}
		if err := db.Clauses(clause.OnConflict{
			Columns:   []clause.Column{{Name: "id"}},
			DoNothing: true,
		}).Create(&row).Error; err != nil {
			return err
		}
	}
	return nil
}

func decorateProviderRow(r *OAuthProviderRow) {
	r.HasSecret = strings.TrimSpace(r.ClientSecretEnc) != ""
	r.CallbackURL = strings.TrimRight(selfURL(), "/") + "/api/oauth/" + r.ID + "/callback"
	r.Builtin = isBuiltinPresetID(r.ID)
}
