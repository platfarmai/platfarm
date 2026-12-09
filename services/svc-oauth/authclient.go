package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sync"
	"time"
)

// authHTTP 可被测试替换。
var authHTTP = &http.Client{Timeout: 10 * time.Second}

var (
	svcTokMu   sync.Mutex
	svcTokVal  string
	svcTokKey  string
	svcTokExp  time.Time
)

func authURL() string {
	if v := envOrEmpty("AUTH_URL"); v != "" {
		return v
	}
	return "http://auth:8080"
}

func svcTokenCacheKey() string {
	return authURL() + "|" + envOrEmpty("PF_CLIENT_ID")
}

func invalidateServiceToken() {
	svcTokMu.Lock()
	svcTokVal = ""
	svcTokKey = ""
	svcTokExp = time.Time{}
	svcTokMu.Unlock()
}

func serviceToken() (string, error) {
	key := svcTokenCacheKey()
	svcTokMu.Lock()
	if svcTokVal != "" && svcTokKey == key && time.Now().Before(svcTokExp) {
		tok := svcTokVal
		svcTokMu.Unlock()
		return tok, nil
	}
	svcTokMu.Unlock()

	svcTokMu.Lock()
	defer svcTokMu.Unlock()
	if svcTokVal != "" && svcTokKey == key && time.Now().Before(svcTokExp) {
		return svcTokVal, nil
	}

	body, _ := json.Marshal(map[string]string{
		"ClientId":     envOrEmpty("PF_CLIENT_ID"),
		"ClientSecret": envOrEmpty("PF_CLIENT_SECRET"),
	})
	resp, err := authHTTP.Post(authURL()+"/auth/service-token", "application/json", bytes.NewReader(body))
	if err != nil {
		return "", fmt.Errorf("service-token: %w", sanitizeOutboundErr(err))
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if err != nil {
		return "", fmt.Errorf("service-token read: %w", err)
	}
	if resp.StatusCode >= 300 {
		return "", fmt.Errorf("service-token: status %d: %s", resp.StatusCode, truncateOAuthErr(string(raw)))
	}
	var out struct {
		AccessToken string `json:"accessToken"`
		ExpiresIn   int    `json:"expiresIn"`
	}
	if err := json.Unmarshal(raw, &out); err != nil || out.AccessToken == "" {
		return "", fmt.Errorf("service-token decode: %w", err)
	}
	ttl := time.Duration(out.ExpiresIn) * time.Second
	if ttl <= 0 {
		ttl = 5 * time.Minute
	}
	lead := 30 * time.Second
	if ttl <= 30*time.Second {
		lead = ttl / 2
	}
	svcTokVal = out.AccessToken
	svcTokKey = key
	svcTokExp = time.Now().Add(ttl - lead)
	return svcTokVal, nil
}

// exchangeExternal 已验证的外部身份 → 平台 token 对（auth 内网端点，支持 401 自动刷新重试）。
func exchangeExternal(profile *ExternalProfile) (map[string]any, error) {
	body, _ := json.Marshal(map[string]string{
		"Provider":    profile.Provider,
		"ExternalId":  profile.Subject,
		"DisplayName": profile.DisplayName,
	})
	for attempt := 0; attempt < 2; attempt++ {
		tok, err := serviceToken()
		if err != nil {
			return nil, err
		}
		req, err := http.NewRequest(http.MethodPost, authURL()+"/internal/auth/external-login", bytes.NewReader(body))
		if err != nil {
			return nil, fmt.Errorf("external-login: %w", sanitizeOutboundErr(err))
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+tok)
		resp, err := authHTTP.Do(req)
		if err != nil {
			return nil, fmt.Errorf("external-login: %w", sanitizeOutboundErr(err))
		}
		raw, rerr := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		resp.Body.Close()
		if rerr != nil {
			return nil, fmt.Errorf("external-login read: %w", rerr)
		}
		if resp.StatusCode == http.StatusUnauthorized && attempt == 0 {
			invalidateServiceToken()
			continue
		}
		if resp.StatusCode >= 300 {
			return nil, fmt.Errorf("external-login: status %d: %s", resp.StatusCode, truncateOAuthErr(string(raw)))
		}
		var tokens map[string]any
		if err := json.Unmarshal(raw, &tokens); err != nil {
			return nil, fmt.Errorf("external-login decode: %w", err)
		}
		return tokens, nil
	}
	return nil, fmt.Errorf("external-login: unauthorized after token refresh")
}

// bindExternal 将已验签的外部身份（如 EVM 0x 地址 / Solana 地址）绑定到当前已登录用户名下。
func bindExternal(userAccessJWT string, profile *ExternalProfile) error {
	body, _ := json.Marshal(map[string]string{
		"Provider":    profile.Provider,
		"ExternalId":  profile.Subject,
		"DisplayName": profile.DisplayName,
	})
	for attempt := 0; attempt < 2; attempt++ {
		tok, err := serviceToken()
		if err != nil {
			return err
		}
		req, err := http.NewRequest(http.MethodPost, authURL()+"/internal/auth/bind-external", bytes.NewReader(body))
		if err != nil {
			return fmt.Errorf("bind-external: %w", sanitizeOutboundErr(err))
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("X-PF-User-Token", userAccessJWT)
		resp, err := authHTTP.Do(req)
		if err != nil {
			return fmt.Errorf("bind-external: %w", sanitizeOutboundErr(err))
		}
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		resp.Body.Close()
		if resp.StatusCode == http.StatusUnauthorized && attempt == 0 {
			invalidateServiceToken()
			continue
		}
		if resp.StatusCode == http.StatusConflict {
			return fmt.Errorf("wallet address already bound to an account")
		}
		if resp.StatusCode >= 300 {
			return fmt.Errorf("bind-external: status %d: %s", resp.StatusCode, truncateOAuthErr(string(raw)))
		}
		return nil
	}
	return fmt.Errorf("bind-external: unauthorized after token refresh")
}
