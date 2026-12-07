package main

import (
	"crypto/rand"
	"crypto/rsa"
	"encoding/hex"
	"errors"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

const (
	issuer     = "pf-auth"
	accessTTL  = 2 * time.Hour
	refreshTTL = 30 * 24 * time.Hour
	serviceTTL = 5 * time.Minute
)

// Claims 契约：docs/architecture-v2.md §2.1 + 附录 H.5（service token 的 svc/scopes）。
type Claims struct {
	TokenId         string   `json:"tokenId"`
	TokenType       string   `json:"tokenType"` // access | refresh | service
	ClientType      string   `json:"clientType,omitempty"`
	UserId          int      `json:"userId,omitempty"`
	Username        string   `json:"username,omitempty"`
	Role            string   `json:"role,omitempty"` // admin | user
	TenantId        int      `json:"tenantId"`
	IsImpersonation bool     `json:"isImpersonation,omitempty"`
	ActingUserId    int      `json:"actingUserId,omitempty"`
	Svc             string   `json:"svc,omitempty"`    // service token：调用方服务 id
	AppKey          string   `json:"appKey,omitempty"` // app token：开放平台 app（specs/009）
	Scopes          []string `json:"scopes,omitempty"` // service/app token：授权范围
	jwt.RegisteredClaims
}

func newTokenID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func baseClaims(tokenType string, ttl time.Duration) Claims {
	return baseClaimsAt(time.Now(), tokenType, ttl)
}

func baseClaimsAt(now time.Time, tokenType string, ttl time.Duration) Claims {
	return Claims{
		TokenId:   newTokenID(),
		TokenType: tokenType,
		RegisteredClaims: jwt.RegisteredClaims{
			Issuer:    issuer,
			ExpiresAt: jwt.NewNumericDate(now.Add(ttl)),
			IssuedAt:  jwt.NewNumericDate(now),
		},
	}
}

// signUser 签发用户 token（RS256，kid 进 header 供 JWKS 轮换）。
func (s *server) signUser(u user, tokenType string, ttl time.Duration) (string, *Claims, error) {
	now := time.Now()
	if u.ID != 0 {
		if cutoff := s.userKilledBefore(u.ID); !cutoff.IsZero() && now.Before(cutoff) {
			now = cutoff
		}
	}
	c := baseClaimsAt(now, tokenType, ttl)
	c.ClientType = "web"
	c.UserId = u.ID
	c.Username = u.Username
	c.Role = u.Role
	c.TenantId = u.TenantID // 多租户激活（specs/022）：0 = 未分配/单租户
	tok := jwt.NewWithClaims(jwt.SigningMethodRS256, &c)
	if s.key != nil {
		tok.Header["kid"] = keyIDOf(&s.key.PublicKey)
	}
	signed, err := tok.SignedString(s.key)
	return signed, &c, err
}

// signService 签发服务 token（client_credentials 兑换，短时效）。
func (s *server) signService(svc string, scopes []string) (string, error) {
	c := baseClaims("service", serviceTTL)
	c.Svc = svc
	c.Scopes = scopes
	tok := jwt.NewWithClaims(jwt.SigningMethodRS256, &c)
	if s.key != nil {
		tok.Header["kid"] = keyIDOf(&s.key.PublicKey)
	}
	return tok.SignedString(s.key)
}

// signApp 签发开放平台 app token（specs/009）：带 appKey 与授权 scopes。
func (s *server) signApp(appKey string, scopes []string) (string, error) {
	c := baseClaims("app", appTokenTTL)
	c.AppKey = appKey
	c.Scopes = scopes
	tok := jwt.NewWithClaims(jwt.SigningMethodRS256, &c)
	if s.key != nil {
		tok.Header["kid"] = keyIDOf(&s.key.PublicKey)
	}
	return tok.SignedString(s.key)
}

func verifyTokenWithKey(tokenString string, pub *rsa.PublicKey) (*Claims, string, bool) {
	if pub == nil {
		return nil, "", false
	}
	claims := &Claims{}
	var tokenKID string
	tok, err := jwt.ParseWithClaims(tokenString, claims, func(t *jwt.Token) (any, error) {
		if _, ok := t.Method.(*jwt.SigningMethodRSA); !ok {
			return nil, errors.New("unexpected signing method")
		}
		if kid, ok := t.Header["kid"].(string); ok {
			tokenKID = kid
		}
		return pub, nil
	}, jwt.WithIssuer(issuer))
	if err != nil || !tok.Valid {
		return nil, tokenKID, false
	}
	return claims, tokenKID, true
}

func (s *server) fallbackPublicKeys() []*rsa.PublicKey {
	seen := map[string]bool{}
	if s.key != nil {
		seen[keyIDOf(&s.key.PublicKey)] = true
	}
	var out []*rsa.PublicKey
	add := func(list []*rsa.PublicKey) {
		for _, pk := range list {
			if pk == nil {
				continue
			}
			kid := keyIDOf(pk)
			if !seen[kid] {
				seen[kid] = true
				out = append(out, pk)
			}
		}
	}
	add(s.extraPubs)
	add(loadExtraPubKeys(extraPubDir()))
	return out
}

func (s *server) parse(tokenString string) (*Claims, error) {
	var claims *Claims
	var tokenKID string
	var ok bool
	if s.key != nil {
		claims, tokenKID, ok = verifyTokenWithKey(tokenString, &s.key.PublicKey)
	}
	if !ok {
		extras := s.fallbackPublicKeys()
		if tokenKID != "" {
			for _, pk := range extras {
				if keyIDOf(pk) == tokenKID {
					if c, _, matched := verifyTokenWithKey(tokenString, pk); matched {
						claims = c
						ok = true
						break
					}
				}
			}
		}
		if !ok {
			for _, pk := range extras {
				if c, _, matched := verifyTokenWithKey(tokenString, pk); matched {
					claims = c
					ok = true
					break
				}
			}
		}
	}
	if !ok || claims == nil {
		return nil, errors.New("invalid token")
	}
	if s.isRevoked(claims.TokenId) {
		return nil, errors.New("token revoked")
	}
	// 用户级吊销（specs/011）：禁用/改密后，截止时间之前签发的用户 token 作废。
	if claims.UserId != 0 && claims.IssuedAt != nil {
		if cutoff := s.userKilledBefore(claims.UserId); !cutoff.IsZero() &&
			claims.IssuedAt.Time.Before(cutoff) {
			return nil, errors.New("token revoked (user)")
		}
	}
	return claims, nil
}

// bearer 从请求头取用户 access token。
func (s *server) bearer(r *http.Request) (*Claims, error) {
	c, err := s.bearerRaw(r)
	if err != nil {
		return nil, err
	}
	if c.TokenType != "access" {
		return nil, errors.New("access token required")
	}
	return c, nil
}

// bearerService 从请求头取 service token，并校验调用方在白名单内。
func (s *server) bearerService(r *http.Request, allowed map[string]bool) (*Claims, error) {
	c, err := s.bearerRaw(r)
	if err != nil {
		return nil, err
	}
	if c.TokenType != "service" || !allowed[c.Svc] {
		return nil, errors.New("whitelisted service token required")
	}
	return c, nil
}

func (s *server) bearerRaw(r *http.Request) (*Claims, error) {
	if h := r.Header.Get("Authorization"); strings.HasPrefix(h, "Bearer ") {
		return s.parse(strings.TrimPrefix(h, "Bearer "))
	}
	// SSO 会话 Cookie 回退（specs/006）：浏览器直接调 /auth/me、/auth/logout 用。
	if ck, err := r.Cookie(sessionCookie); err == nil && ck.Value != "" {
		return s.parse(ck.Value)
	}
	return nil, errors.New("missing bearer token")
}

type tokenPair struct {
	AccessToken  string `json:"accessToken"`
	RefreshToken string `json:"refreshToken"`
	ExpiresIn    int    `json:"expiresIn"`
	DataKey      string `json:"dataKey,omitempty"` // 响应加密会话密钥（附录 F）；未启用时缺省
}

func (s *server) issuePair(w http.ResponseWriter, u user) {
	access, accessClaims, err := s.signUser(u, "access", accessTTL)
	if err != nil {
		writeErr(w, 500, "sign failed")
		return
	}
	refresh, _, err := s.signUser(u, "refresh", refreshTTL)
	if err != nil {
		writeErr(w, 500, "sign failed")
		return
	}
	// SSO 会话 Cookie（specs/006）：同源浏览器免二次登录；Bearer 仍照常返回给 API/curl。
	setSessionCookie(w, access)
	writeJSON(w, 200, tokenPair{access, refresh, int(accessTTL.Seconds()), dataKey(accessClaims.TokenId)})
}

const sessionCookie = "pf_access"

// cookieSecure 由 PF_COOKIE_SECURE 控制（TLS 后端置 true）；默认 false 便于本机 http 调试。
func cookieSecure() bool {
	return strings.EqualFold(os.Getenv("PF_COOKIE_SECURE"), "true")
}

func setSessionCookie(w http.ResponseWriter, access string) {
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookie,
		Value:    access,
		Path:     "/",
		HttpOnly: true,
		Secure:   cookieSecure(),
		SameSite: http.SameSiteLaxMode,
		MaxAge:   int(accessTTL.Seconds()),
	})
}

func clearSessionCookie(w http.ResponseWriter) {
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookie,
		Value:    "",
		Path:     "/",
		HttpOnly: true,
		Secure:   cookieSecure(),
		SameSite: http.SameSiteLaxMode,
		MaxAge:   -1,
	})
}
