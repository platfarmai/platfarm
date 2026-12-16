package main

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/platfarmai/sdk/go/pform"
)

type OAuthClientRow struct {
	ClientID          string    `gorm:"column:client_id;primaryKey" json:"clientId"`
	Name              string    `gorm:"column:name;not null" json:"name"`
	Enabled           bool      `gorm:"column:enabled;not null;default:true" json:"enabled"`
	SigningSecretEnc  string    `gorm:"column:signing_secret_enc;not null" json:"-"`
	HasSecret         bool      `gorm:"-" json:"hasSecret"`
	AllowedRedirects  string    `gorm:"column:allowed_redirects;not null;default:''" json:"allowedRedirects"`
	AllowedProviders  string    `gorm:"column:allowed_providers;not null;default:''" json:"allowedProviders"`
	EncryptPayload    bool      `gorm:"column:encrypt_payload;not null;default:true" json:"encryptPayload"`
	DeliveryMode      string    `gorm:"column:delivery_mode;not null;default:'payload'" json:"deliveryMode"` // payload | ticket
	IssuePlatformUser bool      `gorm:"column:issue_platform_user;not null;default:false" json:"issuePlatformUser"`
	UpdatedAt         time.Time `gorm:"column:updated_at;autoUpdateTime" json:"updatedAt"`
}

func (OAuthClientRow) TableName() string {
	return pform.TableName("oauth_clients")
}

// ExternalAssertion 传递给第三方回调站点的已认证身份载荷。
type ExternalAssertion struct {
	ClientID      string         `json:"clientId"`
	Provider      string         `json:"provider"`
	Subject       string         `json:"subject"`
	DisplayName   string         `json:"displayName"`
	Username      string         `json:"username,omitempty"`
	Email         string         `json:"email,omitempty"`
	EmailVerified bool           `json:"emailVerified,omitempty"`
	Avatar        string         `json:"avatar,omitempty"`
	Extra         map[string]any `json:"extra,omitempty"`
	State         string         `json:"state,omitempty"`
	ExchangeCode  string         `json:"exchangeCode,omitempty"`
	IssuedAt      int64          `json:"iat"`
	ExpiresAt     int64          `json:"exp"`
}

func generateSigningSecretHex() (string, error) {
	b := make([]byte, 32)
	if _, err := io.ReadFull(rand.Reader, b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

func randomNonceHex(nBytes int) string {
	b := make([]byte, nBytes)
	_, _ = io.ReadFull(rand.Reader, b)
	return hex.EncodeToString(b)
}

func providerAllowedForClient(providerID, allowedCSV string) bool {
	if strings.TrimSpace(allowedCSV) == "" {
		return true
	}
	for _, item := range strings.Split(allowedCSV, ",") {
		if strings.EqualFold(strings.TrimSpace(item), providerID) {
			return true
		}
	}
	return false
}

// matchRedirectAllowlist 严格校验外部 redirect_uri 是否命中客户端配置的白名单规则：
//   - 仅允许 http:// 或 https://；
//   - 支持精确匹配或路径边界前缀匹配（如 https://shop.com/sso 匹配 https://shop.com/sso 及 https://shop.com/sso/cb，绝不匹配 https://shop.com.evil.com）；
//   - 支持单级/多级泛域名白名单（如 https://*.example.com/auth/cb）。
func matchRedirectAllowlist(rawTarget, rawAllowlist string) bool {
	targetURL, err := url.Parse(strings.TrimSpace(rawTarget))
	if err != nil || targetURL.Host == "" {
		return false
	}
	scheme := strings.ToLower(targetURL.Scheme)
	if scheme != "https" && scheme != "http" {
		return false
	}
	if targetURL.User != nil {
		return false
	}
	targetHost := strings.ToLower(targetURL.Hostname())
	targetPort := targetURL.Port()
	targetPath := targetURL.Path
	if targetPath == "" {
		targetPath = "/"
	}

	splitter := func(r rune) bool {
		return r == '\n' || r == '\r' || r == ',' || r == ';'
	}
	for _, pat := range strings.FieldsFunc(rawAllowlist, splitter) {
		pat = strings.TrimSpace(pat)
		if pat == "" {
			continue
		}
		pu, perr := url.Parse(pat)
		if perr != nil || pu.Host == "" {
			continue
		}
		if strings.ToLower(pu.Scheme) != scheme {
			continue
		}
		if pu.Port() != targetPort {
			continue
		}
		patHost := strings.ToLower(pu.Hostname())
		if strings.HasPrefix(patHost, "*.") {
			suffix := patHost[1:] // ".example.com"
			if !strings.HasSuffix(targetHost, suffix) || len(targetHost) <= len(suffix) {
				continue
			}
		} else if targetHost != patHost {
			continue
		}

		patPath := pu.Path
		if patPath == "" || patPath == "/" {
			return true
		}
		patClean := strings.TrimRight(patPath, "/")
		if targetPath == patClean || strings.HasPrefix(targetPath, patClean+"/") {
			return true
		}
	}
	return false
}

func computeRedirectHMAC(secret, clientID, ts, nonce, encMode, payloadB64 string) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(clientID + "." + ts + "." + nonce + "." + encMode + "." + payloadB64))
	return hex.EncodeToString(mac.Sum(nil))
}

func computeTicketVerifyHMAC(secret, clientID, ticket, ts, nonce string) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(clientID + "." + ticket + "." + ts + "." + nonce))
	return hex.EncodeToString(mac.Sum(nil))
}

func encryptAssertionAESGCM(secret string, plainJSON []byte) (string, error) {
	key := sha256.Sum256([]byte(secret))
	block, err := aes.NewCipher(key[:])
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	iv := make([]byte, gcm.NonceSize()) // 12 bytes
	if _, err := io.ReadFull(rand.Reader, iv); err != nil {
		return "", err
	}
	sealed := gcm.Seal(iv, iv, plainJSON, nil)
	return base64.RawURLEncoding.EncodeToString(sealed), nil
}

func decryptAssertionAESGCM(secret, payloadB64 string) ([]byte, error) {
	raw, err := base64.RawURLEncoding.DecodeString(payloadB64)
	if err != nil {
		return nil, err
	}
	key := sha256.Sum256([]byte(secret))
	block, err := aes.NewCipher(key[:])
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	ns := gcm.NonceSize()
	if len(raw) < ns {
		return nil, errors.New("encrypted payload too short")
	}
	return gcm.Open(nil, raw[:ns], raw[ns:], nil)
}

func buildSignedPayloadRedirectURL(targetURL string, client OAuthClientRow, secret string, assertion ExternalAssertion) (string, error) {
	u, err := url.Parse(targetURL)
	if err != nil {
		return "", err
	}
	rawJSON, err := json.Marshal(assertion)
	if err != nil {
		return "", err
	}

	encMode := "none"
	var payloadB64 string
	if client.EncryptPayload {
		encMode = "aes-256-gcm"
		payloadB64, err = encryptAssertionAESGCM(secret, rawJSON)
		if err != nil {
			return "", err
		}
	} else {
		payloadB64 = base64.RawURLEncoding.EncodeToString(rawJSON)
	}

	ts := strconv.FormatInt(time.Now().Unix(), 10)
	nonce := randomNonceHex(12)
	sig := computeRedirectHMAC(secret, client.ClientID, ts, nonce, encMode, payloadB64)

	q := u.Query()
	q.Set("pf_client", client.ClientID)
	q.Set("pf_ts", ts)
	q.Set("pf_nonce", nonce)
	q.Set("pf_enc", encMode)
	q.Set("pf_payload", payloadB64)
	q.Set("pf_sig", sig)
	if assertion.State != "" {
		q.Set("state", assertion.State)
	}
	u.RawQuery = q.Encode()
	return u.String(), nil
}

func buildSignedTicketRedirectURL(targetURL, clientID, secret, ticket, extState string) (string, error) {
	u, err := url.Parse(targetURL)
	if err != nil {
		return "", err
	}
	ts := strconv.FormatInt(time.Now().Unix(), 10)
	nonce := randomNonceHex(12)
	sig := computeTicketVerifyHMAC(secret, clientID, ticket, ts, nonce)

	q := u.Query()
	q.Set("pf_client", clientID)
	q.Set("pf_ticket", ticket)
	q.Set("pf_ts", ts)
	q.Set("pf_nonce", nonce)
	q.Set("pf_sig", sig)
	if extState != "" {
		q.Set("state", extState)
	}
	u.RawQuery = q.Encode()
	return u.String(), nil
}

// verifyAndDecodeAssertion 验签并解密回调参数（供单测与自检接口复用）。
func verifyAndDecodeAssertion(secret, clientID, ts, nonce, encMode, payloadB64, sig string, maxSkewSec float64) (*ExternalAssertion, error) {
	tsInt, err := strconv.ParseInt(strings.TrimSpace(ts), 10, 64)
	if err != nil {
		return nil, fmt.Errorf("invalid timestamp")
	}
	if maxSkewSec > 0 && math.Abs(float64(time.Now().Unix()-tsInt)) > maxSkewSec {
		return nil, fmt.Errorf("signature timestamp expired")
	}
	expected := computeRedirectHMAC(secret, clientID, ts, nonce, encMode, payloadB64)
	if !hmac.Equal([]byte(strings.ToLower(strings.TrimSpace(sig))), []byte(expected)) {
		return nil, fmt.Errorf("hmac signature mismatch")
	}

	var plain []byte
	switch encMode {
	case "aes-256-gcm":
		plain, err = decryptAssertionAESGCM(secret, payloadB64)
	case "none":
		plain, err = base64.RawURLEncoding.DecodeString(payloadB64)
	default:
		return nil, fmt.Errorf("unsupported pf_enc %q", encMode)
	}
	if err != nil {
		return nil, fmt.Errorf("decode payload: %w", err)
	}
	var out ExternalAssertion
	if err := json.Unmarshal(plain, &out); err != nil {
		return nil, err
	}
	return &out, nil
}
