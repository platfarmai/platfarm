package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
)

// githubHTTP 可被测试直接替换（非 nil 时优先使用）。
var githubHTTP *http.Client

type githubProvider struct {
	id           string
	clientID     string
	clientSecret string
	scopes       string
	useProxy     string
}

func newGitHubProvider() *githubProvider {
	return &githubProvider{
		id:           "github",
		clientID:     envOrEmpty("GITHUB_CLIENT_ID"),
		clientSecret: envOrEmpty("GITHUB_CLIENT_SECRET"),
		scopes:       "read:user user:email",
		useProxy:     "auto",
	}
}

func (p *githubProvider) ID() string {
	if p.id != "" {
		return p.id
	}
	return "github"
}

func (p *githubProvider) httpClient(target string) *http.Client {
	if githubHTTP != nil {
		return githubHTTP
	}
	return oauthHTTPClient(target, p.useProxy)
}

func (p *githubProvider) Start(state string) (string, error) {
	if p.clientID == "" || p.clientSecret == "" {
		return "", misconfig(p.ID())
	}
	q := url.Values{
		"client_id":    {p.clientID},
		"redirect_uri": {callbackURLFor(p.ID())},
		"state":        {state},
	}
	if strings.TrimSpace(p.scopes) != "" {
		q.Set("scope", strings.TrimSpace(p.scopes))
	}
	return "https://github.com/login/oauth/authorize?" + q.Encode(), nil
}

func (p *githubProvider) Callback(code string) (*ExternalProfile, error) {
	if p.clientID == "" || p.clientSecret == "" {
		return nil, misconfig(p.ID())
	}
	tokEndpoint := "https://github.com/login/oauth/access_token"
	form := url.Values{
		"client_id":     {p.clientID},
		"client_secret": {p.clientSecret},
		"code":          {code},
		"redirect_uri":  {callbackURLFor(p.ID())},
	}
	req, err := http.NewRequest(http.MethodPost, tokEndpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, fmt.Errorf("github token: %w", sanitizeOutboundErr(err))
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	resp, err := p.httpClient(tokEndpoint).Do(req)
	if err != nil {
		return nil, fmt.Errorf("github token: %w", sanitizeOutboundErr(err))
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, fmt.Errorf("github token read: %w", err)
	}
	var tok struct {
		AccessToken string `json:"access_token"`
		Error       string `json:"error"`
		ErrorDesc   string `json:"error_description"`
	}
	if err := json.Unmarshal(body, &tok); err != nil {
		return nil, fmt.Errorf("github token decode: %w", err)
	}
	if tok.Error != "" {
		return nil, fmt.Errorf("github token: %s: %s", tok.Error, tok.ErrorDesc)
	}
	if tok.AccessToken == "" {
		return nil, fmt.Errorf("github token: empty access_token")
	}

	userEndpoint := "https://api.github.com/user"
	ureq, err := http.NewRequest(http.MethodGet, userEndpoint, nil)
	if err != nil {
		return nil, fmt.Errorf("github user: %w", sanitizeOutboundErr(err))
	}
	ureq.Header.Set("Authorization", "Bearer "+tok.AccessToken)
	ureq.Header.Set("Accept", "application/json")
	uresp, err := p.httpClient(userEndpoint).Do(ureq)
	if err != nil {
		return nil, fmt.Errorf("github user: %w", sanitizeOutboundErr(err))
	}
	defer uresp.Body.Close()
	if uresp.StatusCode >= 300 {
		rawErr, _ := io.ReadAll(io.LimitReader(uresp.Body, 1<<20))
		return nil, fmt.Errorf("github user HTTP %d: %s", uresp.StatusCode, truncateOAuthErr(string(rawErr)))
	}
	var u struct {
		ID        json.Number `json:"id"`
		Login     string      `json:"login"`
		Name      string      `json:"name"`
		Email     string      `json:"email"`
		AvatarURL string      `json:"avatar_url"`
	}
	dec := json.NewDecoder(io.LimitReader(uresp.Body, 1<<20))
	dec.UseNumber()
	if err := dec.Decode(&u); err != nil {
		return nil, fmt.Errorf("github user decode: %w", err)
	}
	sub := strings.TrimSpace(u.ID.String())
	if sub == "" || sub == "0" {
		return nil, fmt.Errorf("github user: missing id")
	}
	email := ""
	emailVerified := false
	if strings.Contains(p.scopes, "email") {
		if verifiedEmail := p.fetchVerifiedPrimaryEmail(tok.AccessToken); verifiedEmail != "" {
			email = verifiedEmail
			emailVerified = true
		}
	}
	if email == "" {
		// /user email without verified /user/emails confirmation is not marked emailVerified.
		email = strings.TrimSpace(u.Email)
	}
	display := u.Login
	if display == "" {
		display = u.Name
	}
	return &ExternalProfile{
		Provider:      p.ID(),
		Subject:       sub,
		DisplayName:   display,
		Username:      u.Login,
		Email:         email,
		EmailVerified: emailVerified,
		Avatar:        u.AvatarURL,
	}, nil
}

func (p *githubProvider) fetchVerifiedPrimaryEmail(accessToken string) string {
	emailsEndpoint := "https://api.github.com/user/emails"
	req, err := http.NewRequest(http.MethodGet, emailsEndpoint, nil)
	if err != nil {
		return ""
	}
	req.Header.Set("Authorization", "Bearer "+accessToken)
	req.Header.Set("Accept", "application/json")
	resp, err := p.httpClient(emailsEndpoint).Do(req)
	if err != nil {
		return ""
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return ""
	}
	var items []struct {
		Email    string `json:"email"`
		Primary  bool   `json:"primary"`
		Verified bool   `json:"verified"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&items); err != nil {
		return ""
	}
	for _, it := range items {
		if it.Verified && it.Primary && strings.TrimSpace(it.Email) != "" {
			return strings.TrimSpace(it.Email)
		}
	}
	for _, it := range items {
		if it.Verified && strings.TrimSpace(it.Email) != "" {
			return strings.TrimSpace(it.Email)
		}
	}
	return ""
}
