package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"

	"github.com/platfarmai/sdk/go/pfnet"
)

const maxOAuthErrBytes = 512

func truncateOAuthErr(s string) string {
	s = strings.TrimSpace(s)
	if len(s) > maxOAuthErrBytes {
		return s[:maxOAuthErrBytes] + "..."
	}
	return s
}

func validateOAuthEndpoints(providerID string, urls ...string) error {
	for _, u := range urls {
		if strings.TrimSpace(u) == "" {
			continue
		}
		if err := pfnet.ValidateExternalURL(u); err != nil {
			return fmt.Errorf("%s invalid endpoint URL: %w", providerID, err)
		}
	}
	return nil
}

var oidcDiscoveryCache sync.Map // issuerURL -> oidcDiscoveryDoc

type oidcDiscoveryDoc struct {
	AuthorizationEndpoint string `json:"authorization_endpoint"`
	TokenEndpoint         string `json:"token_endpoint"`
	UserinfoEndpoint      string `json:"userinfo_endpoint"`
}

func buildDriverFromRow(row OAuthProviderRow, secret string) (Provider, error) {
	switch strings.ToLower(strings.TrimSpace(row.Driver)) {
	case "wechat":
		return &wechatProvider{
			appID:  strings.TrimSpace(row.ClientID),
			secret: strings.TrimSpace(secret),
		}, nil
	case "github":
		scopes := strings.TrimSpace(row.Scopes)
		if scopes == "" {
			scopes = "read:user user:email"
		}
		return &githubProvider{
			id:           row.ID,
			clientID:     strings.TrimSpace(row.ClientID),
			clientSecret: strings.TrimSpace(secret),
			scopes:       scopes,
			useProxy:     row.UseProxy,
		}, nil
	case "google":
		scopes := strings.TrimSpace(row.Scopes)
		if scopes == "" {
			scopes = "openid email profile"
		}
		return &standardOAuth2Provider{
			id:             row.ID,
			driver:         "google",
			clientID:       strings.TrimSpace(row.ClientID),
			secret:         strings.TrimSpace(secret),
			scopes:         scopes,
			authURL:        firstNonEmpty(row.AuthURL, "https://accounts.google.com/o/oauth2/v2/auth"),
			tokenURL:       firstNonEmpty(row.TokenURL, "https://oauth2.googleapis.com/token"),
			userInfoURL:    firstNonEmpty(row.UserInfoURL, "https://openidconnect.googleapis.com/v1/userinfo"),
			idFields:       splitCSVOrDefault(row.IDField, "sub", "id"),
			nameFields:     splitCSVOrDefault(row.NameField, "name", "email", "given_name"),
			usernameFields: []string{"email", "name"},
			emailFields:    splitCSVOrDefault(row.EmailField, "email"),
			avatarFields:   []string{"picture", "avatar", "avatar_url"},
			useProxy:       firstNonEmpty(row.UseProxy, "auto"),
			authStyle:      firstNonEmpty(row.AuthStyle, "post"),
			extraAuth:      map[string]string{"access_type": "online", "prompt": "select_account"},
		}, nil
	case "discord":
		scopes := strings.TrimSpace(row.Scopes)
		if scopes == "" {
			scopes = "identify email"
		}
		return &standardOAuth2Provider{
			id:             row.ID,
			driver:         "discord",
			clientID:       strings.TrimSpace(row.ClientID),
			secret:         strings.TrimSpace(secret),
			scopes:         scopes,
			authURL:        firstNonEmpty(row.AuthURL, "https://discord.com/api/oauth2/authorize"),
			tokenURL:       firstNonEmpty(row.TokenURL, "https://discord.com/api/oauth2/token"),
			userInfoURL:    firstNonEmpty(row.UserInfoURL, "https://discord.com/api/users/@me"),
			idFields:       splitCSVOrDefault(row.IDField, "id"),
			nameFields:     splitCSVOrDefault(row.NameField, "global_name", "username"),
			usernameFields: []string{"username"},
			emailFields:    splitCSVOrDefault(row.EmailField, "email"),
			avatarFields:   []string{"avatar"},
			useProxy:       firstNonEmpty(row.UseProxy, "auto"),
			authStyle:      firstNonEmpty(row.AuthStyle, "post"),
			extraAuth:      map[string]string{"prompt": "none"},
		}, nil
	case "facebook":
		scopes := strings.TrimSpace(row.Scopes)
		if scopes == "" {
			scopes = "public_profile,email"
		}
		return &standardOAuth2Provider{
			id:             row.ID,
			driver:         "facebook",
			clientID:       strings.TrimSpace(row.ClientID),
			secret:         strings.TrimSpace(secret),
			scopes:         scopes,
			authURL:        firstNonEmpty(row.AuthURL, "https://www.facebook.com/v20.0/dialog/oauth"),
			tokenURL:       firstNonEmpty(row.TokenURL, "https://graph.facebook.com/v20.0/oauth/access_token"),
			userInfoURL:    firstNonEmpty(row.UserInfoURL, "https://graph.facebook.com/v20.0/me?fields=id,name,email,picture.type(large)"),
			idFields:       splitCSVOrDefault(row.IDField, "id"),
			nameFields:     splitCSVOrDefault(row.NameField, "name", "email"),
			usernameFields: []string{"email", "name"},
			emailFields:    splitCSVOrDefault(row.EmailField, "email"),
			avatarFields:   []string{"picture.data.url", "picture"},
			useProxy:       firstNonEmpty(row.UseProxy, "auto"),
			authStyle:      firstNonEmpty(row.AuthStyle, "post"),
		}, nil
	case "x":
		scopes := strings.TrimSpace(row.Scopes)
		if scopes == "" {
			scopes = "users.read tweet.read"
		}
		return &standardOAuth2Provider{
			id:             row.ID,
			driver:         "x",
			clientID:       strings.TrimSpace(row.ClientID),
			secret:         strings.TrimSpace(secret),
			scopes:         scopes,
			authURL:        firstNonEmpty(row.AuthURL, "https://x.com/i/oauth2/authorize"),
			tokenURL:       firstNonEmpty(row.TokenURL, "https://api.x.com/2/oauth2/token"),
			userInfoURL:    firstNonEmpty(row.UserInfoURL, "https://api.x.com/2/users/me?user.fields=profile_image_url,username,name"),
			idFields:       splitCSVOrDefault(row.IDField, "data.id", "id"),
			nameFields:     splitCSVOrDefault(row.NameField, "data.name", "data.username", "name", "username"),
			usernameFields: []string{"data.username", "username"},
			emailFields:    splitCSVOrDefault(row.EmailField, "data.confirmed_email", "data.email", "confirmed_email", "email"),
			avatarFields:   []string{"data.profile_image_url", "profile_image_url"},
			useProxy:       firstNonEmpty(row.UseProxy, "auto"),
			authStyle:      firstNonEmpty(row.AuthStyle, "basic"),
			usePKCE:        true,
		}, nil
	case "instagram":
		scopes := strings.TrimSpace(row.Scopes)
		if scopes == "" {
			scopes = "instagram_business_basic"
		}
		return &standardOAuth2Provider{
			id:             row.ID,
			driver:         "instagram",
			clientID:       strings.TrimSpace(row.ClientID),
			secret:         strings.TrimSpace(secret),
			scopes:         scopes,
			authURL:        firstNonEmpty(row.AuthURL, "https://www.instagram.com/oauth/authorize"),
			tokenURL:       firstNonEmpty(row.TokenURL, "https://api.instagram.com/oauth/access_token"),
			userInfoURL:    firstNonEmpty(row.UserInfoURL, "https://graph.instagram.com/me?fields=user_id,id,username,name,profile_picture_url"),
			idFields:       splitCSVOrDefault(row.IDField, "user_id", "id"),
			nameFields:     splitCSVOrDefault(row.NameField, "name", "username"),
			usernameFields: []string{"username"},
			emailFields:    splitCSVOrDefault(row.EmailField, "email"),
			avatarFields:   []string{"profile_picture_url"},
			useProxy:       firstNonEmpty(row.UseProxy, "auto"),
			authStyle:      firstNonEmpty(row.AuthStyle, "post"),
		}, nil
	case "twitch":
		scopes := strings.TrimSpace(row.Scopes)
		if scopes == "" {
			scopes = "openid user:read:email"
		}
		return &standardOAuth2Provider{
			id:             row.ID,
			driver:         "twitch",
			clientID:       strings.TrimSpace(row.ClientID),
			secret:         strings.TrimSpace(secret),
			scopes:         scopes,
			authURL:        firstNonEmpty(row.AuthURL, "https://id.twitch.tv/oauth2/authorize"),
			tokenURL:       firstNonEmpty(row.TokenURL, "https://id.twitch.tv/oauth2/token"),
			userInfoURL:    firstNonEmpty(row.UserInfoURL, "https://id.twitch.tv/oauth2/userinfo"),
			idFields:       splitCSVOrDefault(row.IDField, "sub", "id"),
			nameFields:     splitCSVOrDefault(row.NameField, "preferred_username", "name"),
			usernameFields: []string{"preferred_username", "name"},
			emailFields:    splitCSVOrDefault(row.EmailField, "email"),
			avatarFields:   []string{"picture"},
			useProxy:       firstNonEmpty(row.UseProxy, "auto"),
			authStyle:      firstNonEmpty(row.AuthStyle, "post"),
			extraAuth: map[string]string{
				"claims": `{"userinfo":{"email":null,"email_verified":null,"preferred_username":null,"picture":null}}`,
			},
		}, nil
	case "feishu":
		return &feishuProvider{
			id:        row.ID,
			appID:     strings.TrimSpace(row.ClientID),
			appSecret: strings.TrimSpace(secret),
			scopes:    strings.TrimSpace(row.Scopes),
			authURL:   firstNonEmpty(row.AuthURL, "https://open.feishu.cn/open-apis/authen/v1/authorize"),
			tokenURL:  firstNonEmpty(row.TokenURL, "https://open.feishu.cn/open-apis/authen/v2/oauth/token"),
			userURL:   firstNonEmpty(row.UserInfoURL, "https://open.feishu.cn/open-apis/authen/v1/user_info"),
			useProxy:  firstNonEmpty(row.UseProxy, "direct"),
		}, nil
	case "oidc", "oauth2":
		return &standardOAuth2Provider{
			id:             row.ID,
			driver:         strings.ToLower(strings.TrimSpace(row.Driver)),
			isOIDC:         strings.EqualFold(row.Driver, "oidc"),
			issuerURL:      strings.TrimRight(strings.TrimSpace(row.IssuerURL), "/"),
			clientID:       strings.TrimSpace(row.ClientID),
			secret:         strings.TrimSpace(secret),
			scopes:         firstNonEmpty(row.Scopes, "openid profile email"),
			authURL:        strings.TrimSpace(row.AuthURL),
			tokenURL:       strings.TrimSpace(row.TokenURL),
			userInfoURL:    strings.TrimSpace(row.UserInfoURL),
			idFields:       splitCSVOrDefault(row.IDField, "sub", "id", "user_id", "uid", "data.sub", "data.id", "data.user_id"),
			nameFields:     splitCSVOrDefault(row.NameField, "name", "preferred_username", "global_name", "username", "login", "nickname", "email", "data.name", "data.username", "data.nickname"),
			usernameFields: []string{"preferred_username", "username", "login", "nickname", "data.username", "data.nickname"},
			emailFields:    splitCSVOrDefault(row.EmailField, "email", "data.email"),
			avatarFields:   []string{"picture", "avatar", "avatar_url", "data.picture", "data.avatar", "data.avatar_url"},
			useProxy:       firstNonEmpty(row.UseProxy, "auto"),
			authStyle:      firstNonEmpty(row.AuthStyle, "post"),
		}, nil
	default:
		return nil, fmt.Errorf("unsupported oauth driver %q", row.Driver)
	}
}

// standardOAuth2Provider 同时支撑 Google、Discord 以及任意零代码自定义 OAuth2 / OIDC 平台（如 LinuxDo、Twitch、GitLab、Keycloak、Okta）。
type standardOAuth2Provider struct {
	id             string
	driver         string
	isOIDC         bool
	issuerURL      string
	clientID       string
	secret         string
	scopes         string
	authURL        string
	tokenURL       string
	userInfoURL    string
	idFields       []string
	nameFields     []string
	usernameFields []string
	emailFields    []string
	avatarFields   []string
	useProxy       string
	authStyle      string // post | basic | json
	extraAuth      map[string]string
	usePKCE        bool
}

type pkceProvider interface {
	NeedsPKCE() bool
	StartWithPKCE(state, codeChallenge string) (string, error)
	CallbackWithPKCE(code, codeVerifier string) (*ExternalProfile, error)
}

func (p *standardOAuth2Provider) NeedsPKCE() bool { return p.usePKCE }

func (p *standardOAuth2Provider) ID() string { return p.id }

func (p *standardOAuth2Provider) ensureEndpoints() error {
	if p.authURL != "" && p.tokenURL != "" && p.userInfoURL != "" {
		return validateOAuthEndpoints(p.id, p.authURL, p.tokenURL, p.userInfoURL)
	}
	if !p.isOIDC || p.issuerURL == "" {
		return fmt.Errorf("%s: missing authUrl/tokenUrl/userInfoUrl", p.id)
	}
	if err := validateOAuthEndpoints(p.id, p.issuerURL); err != nil {
		return err
	}
	if cached, ok := oidcDiscoveryCache.Load(p.issuerURL); ok {
		doc := cached.(oidcDiscoveryDoc)
		p.authURL = firstNonEmpty(p.authURL, doc.AuthorizationEndpoint)
		p.tokenURL = firstNonEmpty(p.tokenURL, doc.TokenEndpoint)
		p.userInfoURL = firstNonEmpty(p.userInfoURL, doc.UserinfoEndpoint)
		return validateOAuthEndpoints(p.id, p.authURL, p.tokenURL, p.userInfoURL)
	}
	discURL := p.issuerURL + "/.well-known/openid-configuration"
	if err := validateOAuthEndpoints(p.id, discURL); err != nil {
		return err
	}
	resp, err := oauthHTTPClient(discURL, p.useProxy).Get(discURL)
	if err != nil {
		return fmt.Errorf("%s oidc discovery: %w", p.id, sanitizeOutboundErr(err))
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return fmt.Errorf("%s oidc discovery HTTP %d", p.id, resp.StatusCode)
	}
	var doc oidcDiscoveryDoc
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&doc); err != nil {
		return fmt.Errorf("%s oidc discovery decode: %w", p.id, err)
	}
	p.authURL = firstNonEmpty(p.authURL, doc.AuthorizationEndpoint)
	p.tokenURL = firstNonEmpty(p.tokenURL, doc.TokenEndpoint)
	p.userInfoURL = firstNonEmpty(p.userInfoURL, doc.UserinfoEndpoint)
	if p.authURL == "" || p.tokenURL == "" || p.userInfoURL == "" {
		return fmt.Errorf("%s: incomplete oidc discovery document", p.id)
	}
	if err := validateOAuthEndpoints(p.id, p.authURL, p.tokenURL, p.userInfoURL); err != nil {
		return err
	}
	oidcDiscoveryCache.Store(p.issuerURL, doc)
	return nil
}

func (p *standardOAuth2Provider) Start(state string) (string, error) {
	return p.StartWithPKCE(state, "")
}

func (p *standardOAuth2Provider) StartWithPKCE(state, codeChallenge string) (string, error) {
	if p.clientID == "" || p.secret == "" {
		return "", misconfig(p.id)
	}
	if err := p.ensureEndpoints(); err != nil {
		return "", err
	}
	q := url.Values{
		"client_id":     {p.clientID},
		"redirect_uri":  {callbackURLFor(p.id)},
		"response_type": {"code"},
		"state":         {state},
	}
	if strings.TrimSpace(p.scopes) != "" {
		q.Set("scope", strings.TrimSpace(p.scopes))
	}
	if strings.TrimSpace(codeChallenge) != "" {
		q.Set("code_challenge", strings.TrimSpace(codeChallenge))
		q.Set("code_challenge_method", "S256")
	}
	for k, v := range p.extraAuth {
		q.Set(k, v)
	}
	sep := "?"
	if strings.Contains(p.authURL, "?") {
		sep = "&"
	}
	return p.authURL + sep + q.Encode(), nil
}

func (p *standardOAuth2Provider) Callback(code string) (*ExternalProfile, error) {
	return p.CallbackWithPKCE(code, "")
}

func (p *standardOAuth2Provider) CallbackWithPKCE(code, codeVerifier string) (*ExternalProfile, error) {
	if p.clientID == "" || p.secret == "" {
		return nil, misconfig(p.id)
	}
	if p.driver == "instagram" {
		code = strings.TrimSuffix(strings.TrimSpace(code), "#_")
	}
	if err := p.ensureEndpoints(); err != nil {
		return nil, err
	}
	var req *http.Request
	var err error
	if strings.EqualFold(p.authStyle, "json") {
		payload := map[string]string{
			"grant_type":    "authorization_code",
			"code":          code,
			"redirect_uri":  callbackURLFor(p.id),
			"client_id":     p.clientID,
			"client_secret": p.secret,
		}
		if strings.TrimSpace(codeVerifier) != "" {
			payload["code_verifier"] = strings.TrimSpace(codeVerifier)
		}
		bodyJSON, _ := json.Marshal(payload)
		req, err = http.NewRequest(http.MethodPost, p.tokenURL, bytes.NewReader(bodyJSON))
		if err != nil {
			return nil, fmt.Errorf("%s token req: %w", p.id, sanitizeOutboundErr(err))
		}
		req.Header.Set("Content-Type", "application/json")
	} else {
		form := url.Values{
			"grant_type":   {"authorization_code"},
			"code":         {code},
			"redirect_uri": {callbackURLFor(p.id)},
		}
		if strings.TrimSpace(codeVerifier) != "" {
			form.Set("code_verifier", strings.TrimSpace(codeVerifier))
		}
		if !strings.EqualFold(p.authStyle, "basic") {
			form.Set("client_id", p.clientID)
			form.Set("client_secret", p.secret)
		}
		req, err = http.NewRequest(http.MethodPost, p.tokenURL, strings.NewReader(form.Encode()))
		if err != nil {
			return nil, fmt.Errorf("%s token req: %w", p.id, sanitizeOutboundErr(err))
		}
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		if strings.EqualFold(p.authStyle, "basic") {
			req.SetBasicAuth(p.clientID, p.secret)
		}
	}
	req.Header.Set("Accept", "application/json")
	resp, err := oauthHTTPClient(p.tokenURL, p.useProxy).Do(req)
	if err != nil {
		return nil, fmt.Errorf("%s token exchange: %w", p.id, sanitizeOutboundErr(err))
	}
	defer resp.Body.Close()
	rawTok, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, fmt.Errorf("%s token read: %w", p.id, err)
	}
	accessToken, tokErrMsg, err := parseOAuthTokenResponse(rawTok)
	if err != nil {
		return nil, fmt.Errorf("%s token decode (HTTP %d): %w", p.id, resp.StatusCode, err)
	}
	if tokErrMsg != "" {
		return nil, fmt.Errorf("%s token error: %s", p.id, tokErrMsg)
	}
	if accessToken == "" {
		return nil, fmt.Errorf("%s token: empty access_token (HTTP %d)", p.id, resp.StatusCode)
	}

	ureq, err := http.NewRequest(http.MethodGet, p.userInfoURL, nil)
	if err != nil {
		return nil, fmt.Errorf("%s userinfo req: %w", p.id, sanitizeOutboundErr(err))
	}
	ureq.Header.Set("Authorization", "Bearer "+accessToken)
	ureq.Header.Set("Accept", "application/json")
	uresp, err := oauthHTTPClient(p.userInfoURL, p.useProxy).Do(ureq)
	if err != nil {
		return nil, fmt.Errorf("%s userinfo: %w", p.id, sanitizeOutboundErr(err))
	}
	defer uresp.Body.Close()
	rawUser, err := io.ReadAll(io.LimitReader(uresp.Body, 1<<20))
	if err != nil {
		return nil, fmt.Errorf("%s userinfo read: %w", p.id, err)
	}
	if uresp.StatusCode >= 300 {
		return nil, fmt.Errorf("%s userinfo HTTP %d: %s", p.id, uresp.StatusCode, truncateOAuthErr(string(rawUser)))
	}
	var doc map[string]any
	dec := json.NewDecoder(bytes.NewReader(rawUser))
	dec.UseNumber()
	if err := dec.Decode(&doc); err != nil {
		return nil, fmt.Errorf("%s userinfo decode: %w", p.id, err)
	}

	sub := extractJSONPathFirst(doc, p.idFields...)
	if sub == "" {
		return nil, fmt.Errorf("%s userinfo: could not extract user id from fields %v", p.id, p.idFields)
	}
	name := extractJSONPathFirst(doc, p.nameFields...)
	if name == "" {
		name = p.id + "_" + sub
	}
	username := extractJSONPathFirst(doc, p.usernameFields...)
	email := extractJSONPathFirst(doc, p.emailFields...)
	emailVerified := false
	if email != "" {
		if isProviderEmailVerified(p.driver, doc) {
			emailVerified = true
		} else {
			email = ""
		}
	}
	avatar := extractJSONPathFirst(doc, p.avatarFields...)

	extra := map[string]any{}
	if p.driver == "discord" {
		if avatar != "" && !strings.HasPrefix(avatar, "http://") && !strings.HasPrefix(avatar, "https://") {
			extra["avatarHash"] = avatar
			avatar = fmt.Sprintf("https://cdn.discordapp.com/avatars/%s/%s.png", sub, avatar)
		}
		if disc := extractJSONPathFirst(doc, "discriminator"); disc != "" {
			extra["discriminator"] = disc
		}
	}
	for _, key := range []string{"wallet_address", "wallet_type", "locale"} {
		if v := extractJSONPathFirst(doc, key, "data."+key); v != "" {
			extra[key] = v
		}
	}
	if len(extra) == 0 {
		extra = nil
	}

	return &ExternalProfile{
		Provider:      p.id,
		Subject:       sub,
		DisplayName:   name,
		Username:      username,
		Email:         email,
		EmailVerified: emailVerified,
		Avatar:        avatar,
		Extra:         extra,
	}, nil
}

// feishuProvider 飞书 / Lark 开放平台网页登录驱动（v2 token + v1 user_info，优先取 union_id）。
type feishuProvider struct {
	id        string
	appID     string
	appSecret string
	scopes    string
	authURL   string
	tokenURL  string
	userURL   string
	useProxy  string
}

func (p *feishuProvider) ID() string { return p.id }

func (p *feishuProvider) Start(state string) (string, error) {
	if p.appID == "" || p.appSecret == "" {
		return "", misconfig(p.id)
	}
	if err := validateOAuthEndpoints(p.id, p.authURL, p.tokenURL, p.userURL); err != nil {
		return "", err
	}
	q := url.Values{
		"client_id":     {p.appID},
		"app_id":        {p.appID},
		"redirect_uri":  {callbackURLFor(p.id)},
		"response_type": {"code"},
		"state":         {state},
	}
	if p.scopes != "" {
		q.Set("scope", p.scopes)
	}
	return p.authURL + "?" + q.Encode(), nil
}

func (p *feishuProvider) Callback(code string) (*ExternalProfile, error) {
	if p.appID == "" || p.appSecret == "" {
		return nil, misconfig(p.id)
	}
	if err := validateOAuthEndpoints(p.id, p.authURL, p.tokenURL, p.userURL); err != nil {
		return nil, err
	}
	payload, _ := json.Marshal(map[string]string{
		"grant_type":    "authorization_code",
		"client_id":     p.appID,
		"client_secret": p.appSecret,
		"code":          code,
		"redirect_uri":  callbackURLFor(p.id),
	})
	req, err := http.NewRequest(http.MethodPost, p.tokenURL, bytes.NewReader(payload))
	if err != nil {
		return nil, sanitizeOutboundErr(err)
	}
	req.Header.Set("Content-Type", "application/json; charset=utf-8")
	resp, err := oauthHTTPClient(p.tokenURL, p.useProxy).Do(req)
	if err != nil {
		return nil, fmt.Errorf("feishu token: %w", sanitizeOutboundErr(err))
	}
	defer resp.Body.Close()
	var tok struct {
		Code        int    `json:"code"`
		AccessToken string `json:"access_token"`
		ErrDesc     string `json:"error_description"`
		Msg         string `json:"msg"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&tok); err != nil {
		return nil, fmt.Errorf("feishu token decode: %w", err)
	}
	if tok.Code != 0 || tok.AccessToken == "" {
		return nil, fmt.Errorf("feishu token error code=%d msg=%s %s", tok.Code, truncateOAuthErr(tok.Msg), truncateOAuthErr(tok.ErrDesc))
	}

	ureq, err := http.NewRequest(http.MethodGet, p.userURL, nil)
	if err != nil {
		return nil, fmt.Errorf("feishu userinfo req: %w", sanitizeOutboundErr(err))
	}
	ureq.Header.Set("Authorization", "Bearer "+tok.AccessToken)
	uresp, err := oauthHTTPClient(p.userURL, p.useProxy).Do(ureq)
	if err != nil {
		return nil, fmt.Errorf("feishu userinfo: %w", sanitizeOutboundErr(err))
	}
	defer uresp.Body.Close()
	var u struct {
		Code int    `json:"code"`
		Msg  string `json:"msg"`
		Data struct {
			UnionID   string `json:"union_id"`
			OpenID    string `json:"open_id"`
			Name      string `json:"name"`
			Email     string `json:"email"`
			AvatarURL string `json:"avatar_url"`
		} `json:"data"`
	}
	if err := json.NewDecoder(io.LimitReader(uresp.Body, 1<<20)).Decode(&u); err != nil {
		return nil, fmt.Errorf("feishu userinfo decode: %w", err)
	}
	sub := firstNonEmpty(u.Data.UnionID, u.Data.OpenID)
	if u.Code != 0 || sub == "" {
		return nil, fmt.Errorf("feishu userinfo code=%d msg=%s", u.Code, truncateOAuthErr(u.Msg))
	}
	return &ExternalProfile{
		Provider:    p.id,
		Subject:     sub,
		DisplayName: firstNonEmpty(u.Data.Name, "feishu_"+sub),
		Email:       u.Data.Email,
		Avatar:      u.Data.AvatarURL,
	}, nil
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}

func splitCSVOrDefault(raw string, defaults ...string) []string {
	if strings.TrimSpace(raw) == "" {
		return defaults
	}
	var out []string
	for _, part := range strings.Split(raw, ",") {
		if s := strings.TrimSpace(part); s != "" {
			out = append(out, s)
		}
	}
	if len(out) == 0 {
		return defaults
	}
	return out
}

// extractJSONPathFirst 支持按点号路径（如 "sub"、"id"、"data.user.id"）依次尝试提取非空字符串值。
func extractJSONPathFirst(doc map[string]any, paths ...string) string {
	for _, p := range paths {
		cur := any(doc)
		ok := true
		for _, seg := range strings.Split(strings.TrimSpace(p), ".") {
			m, isMap := cur.(map[string]any)
			if !isMap {
				ok = false
				break
			}
			next, exists := m[seg]
			if !exists || next == nil {
				ok = false
				break
			}
			cur = next
		}
		if !ok || cur == nil {
			continue
		}
		switch v := cur.(type) {
		case string:
			if strings.TrimSpace(v) != "" {
				return strings.TrimSpace(v)
			}
		case float64:
			if v == float64(int64(v)) {
				return fmt.Sprintf("%d", int64(v))
			}
			return fmt.Sprintf("%v", v)
		case json.Number:
			if s := strings.TrimSpace(v.String()); s != "" {
				return s
			}
		default:
			s := strings.TrimSpace(fmt.Sprint(v))
			if s != "" && s != "<nil>" {
				return s
			}
		}
	}
	return ""
}

func parseOAuthTokenResponse(rawTok []byte) (accessToken string, errMsg string, err error) {
	var tok struct {
		AccessToken  string          `json:"access_token"`
		Data         json.RawMessage `json:"data"`
		Error        json.RawMessage `json:"error"`
		ErrorDesc    string          `json:"error_description"`
		ErrorMessage string          `json:"error_message"`
	}
	if err := json.Unmarshal(rawTok, &tok); err != nil {
		return "", "", err
	}
	rawErr := bytes.TrimSpace(tok.Error)
	if len(rawErr) > 0 && string(rawErr) != "null" && string(rawErr) != `""` && string(rawErr) != "false" && string(rawErr) != "0" {
		var errStr string
		if json.Unmarshal(rawErr, &errStr) == nil {
			errStr = strings.TrimSpace(errStr)
			if errStr != "" {
				if desc := firstNonEmpty(tok.ErrorDesc, tok.ErrorMessage); desc != "" {
					return "", fmt.Sprintf("%s (%s)", truncateOAuthErr(errStr), truncateOAuthErr(desc)), nil
				}
				return "", truncateOAuthErr(errStr), nil
			}
		} else {
			var errObj struct {
				Message string `json:"message"`
				Type    string `json:"type"`
			}
			if json.Unmarshal(rawErr, &errObj) == nil {
				msg := strings.TrimSpace(errObj.Message)
				typ := strings.TrimSpace(errObj.Type)
				switch {
				case typ != "" && msg != "":
					return "", truncateOAuthErr(typ + ": " + msg), nil
				case msg != "":
					return "", truncateOAuthErr(msg), nil
				case typ != "":
					return "", truncateOAuthErr(typ), nil
				}
			}
			return "", truncateOAuthErr(firstNonEmpty(tok.ErrorDesc, tok.ErrorMessage, string(rawErr))), nil
		}
	}
	if strings.TrimSpace(tok.ErrorMessage) != "" {
		return "", truncateOAuthErr(tok.ErrorMessage), nil
	}

	accessToken = strings.TrimSpace(tok.AccessToken)
	if accessToken == "" {
		rawData := bytes.TrimSpace(tok.Data)
		if len(rawData) > 0 && string(rawData) != "null" {
			if rawData[0] == '{' {
				var dObj struct {
					AccessToken string `json:"access_token"`
				}
				if json.Unmarshal(rawData, &dObj) == nil {
					accessToken = strings.TrimSpace(dObj.AccessToken)
				}
			} else if rawData[0] == '[' {
				var dArr []struct {
					AccessToken string `json:"access_token"`
				}
				if json.Unmarshal(rawData, &dArr) == nil && len(dArr) > 0 {
					accessToken = strings.TrimSpace(dArr[0].AccessToken)
				}
			}
		}
	}
	return accessToken, "", nil
}

func isExplicitTrue(v any) bool {
	switch val := v.(type) {
	case bool:
		return val
	case string:
		return strings.EqualFold(strings.TrimSpace(val), "true")
	default:
		return false
	}
}

func isExplicitFalse(v any) bool {
	switch val := v.(type) {
	case bool:
		return !val
	case string:
		s := strings.TrimSpace(val)
		return strings.EqualFold(s, "false") || s == "0"
	case json.Number:
		return val.String() == "0"
	case float64:
		return val == 0
	default:
		return false
	}
}

func isProviderEmailVerified(driver string, doc map[string]any) bool {
	switch strings.ToLower(strings.TrimSpace(driver)) {
	case "discord":
		return isExplicitTrue(doc["verified"])
	case "google", "twitch":
		return isExplicitTrue(doc["email_verified"])
	default:
		for _, key := range []string{"email_verified", "verified"} {
			if v, ok := doc[key]; ok && v != nil && isExplicitFalse(v) {
				return false
			}
		}
		if nested, ok := doc["data"].(map[string]any); ok {
			for _, key := range []string{"email_verified", "verified"} {
				if v, ok := nested[key]; ok && v != nil && isExplicitFalse(v) {
					return false
				}
			}
		}
		return true
	}
}
