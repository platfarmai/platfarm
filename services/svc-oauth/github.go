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
		return nil, fmt.Errorf("github token: %w", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	resp, err := p.httpClient(tokEndpoint).Do(req)
	if err != nil {
		return nil, fmt.Errorf("github token: %w", err)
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
		return nil, fmt.Errorf("github user: %w", err)
	}
	ureq.Header.Set("Authorization", "Bearer "+tok.AccessToken)
	ureq.Header.Set("Accept", "application/json")
	uresp, err := p.httpClient(userEndpoint).Do(ureq)
	if err != nil {
		return nil, fmt.Errorf("github user: %w", err)
	}
	defer uresp.Body.Close()
	var u struct {
		ID        int64  `json:"id"`
		Login     string `json:"login"`
		Name      string `json:"name"`
		Email     string `json:"email"`
		AvatarURL string `json:"avatar_url"`
	}
	if err := json.NewDecoder(uresp.Body).Decode(&u); err != nil {
		return nil, fmt.Errorf("github user decode: %w", err)
	}
	if u.ID == 0 {
		return nil, fmt.Errorf("github user: missing id")
	}
	display := u.Login
	if display == "" {
		display = u.Name
	}
	return &ExternalProfile{
		Provider:    p.ID(),
		Subject:     fmt.Sprintf("%d", u.ID),
		DisplayName: display,
		Username:    u.Login,
		Email:       u.Email,
		Avatar:      u.AvatarURL,
	}, nil
}
