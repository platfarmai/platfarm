package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/crypto/bcrypt"
)

// 第三方登录与外部身份绑定（specs/changes/001，附录 G）：外部身份的验证是登录服务（svc-oauth）的
// 责任，auth 只做兑换、绑定与已验证身份查询。

func migrateExternal(db *pgxpool.Pool) error {
	ctx := context.Background()
	_, err := db.Exec(ctx, `
		CREATE TABLE IF NOT EXISTS external_identities (
			id          BIGSERIAL,
			provider    TEXT NOT NULL,
			external_id TEXT NOT NULL,
			user_id     INT  NOT NULL REFERENCES users(id),
			email       TEXT NOT NULL DEFAULT '',
			created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
			PRIMARY KEY (provider, external_id)
		)`)
	if err != nil {
		return err
	}
	for _, stmt := range []string{
		`ALTER TABLE external_identities ADD COLUMN IF NOT EXISTS id BIGSERIAL`,
		`ALTER TABLE external_identities ADD COLUMN IF NOT EXISTS email TEXT NOT NULL DEFAULT ''`,
		`CREATE INDEX IF NOT EXISTS idx_external_identities_user_id ON external_identities (user_id)`,
	} {
		if _, err := db.Exec(ctx, stmt); err != nil {
			return err
		}
	}
	return nil
}

// loginServiceWhitelist 允许调用内网 auth 接口的服务（env 覆盖，默认 svc-oauth,svc-openapi,svc-users）。
func loginServiceWhitelist() map[string]bool {
	raw := os.Getenv("AUTH_LOGIN_SERVICES")
	if raw == "" {
		raw = "svc-oauth,svc-openapi,svc-users"
	}
	out := map[string]bool{}
	for _, s := range strings.Split(raw, ",") {
		if s = strings.TrimSpace(s); s != "" {
			out[s] = true
		}
	}
	return out
}

type externalIdentity struct {
	Provider    string
	ExternalId  string
	DisplayName string
	Email       string
}

type boundIdentityRow struct {
	Provider   string `json:"provider"`
	ExternalID string `json:"externalId"`
	Email      string `json:"email"`
	CreatedAt  string `json:"createdAt"`
}

// handleExternalLogin 仅内网路由（/internal 不经网关）+ service token 白名单。
func (s *server) handleExternalLogin(w http.ResponseWriter, r *http.Request) {
	if _, err := s.bearerService(r, s.loginServices); err != nil {
		writeErr(w, 401, err.Error())
		return
	}
	var in externalIdentity
	if json.NewDecoder(r.Body).Decode(&in) != nil || in.Provider == "" || in.ExternalId == "" {
		writeErr(w, 400, "provider and externalId required")
		return
	}
	ctx := r.Context()

	var userID int
	err := s.db.QueryRow(ctx,
		`SELECT user_id FROM external_identities WHERE provider=$1 AND external_id=$2`,
		in.Provider, in.ExternalId).Scan(&userID)
	if err != nil { // 未绑定 → 自动建号并绑定
		userID, err = s.provisionExternalUser(ctx, in)
		if err != nil {
			writeErr(w, 500, fmt.Sprintf("provision failed: %v", err))
			return
		}
	}
	u, err := s.loadUser(ctx, "id", userID)
	if err != nil || u.Status != 1 {
		writeErr(w, 401, "user unavailable")
		return
	}
	if u.TenantID > 0 && !s.isTenantActive(ctx, u.TenantID) {
		writeErr(w, 403, "tenant is disabled")
		return
	}
	s.issuePair(w, u)
}

func (s *server) provisionExternalUser(ctx context.Context, in externalIdentity) (int, error) {
	// 不可登录的随机密码占位：外部用户没有本地口令
	hash, err := bcrypt.GenerateFromPassword([]byte(newTokenID()+newTokenID()), bcrypt.DefaultCost)
	if err != nil {
		return 0, err
	}
	username := in.Provider + "_" + in.ExternalId
	if len(username) > 60 {
		sum := sha256.Sum256([]byte(in.Provider + "\x00" + in.ExternalId))
		username = username[:47] + "_" + hex.EncodeToString(sum[:6])
	}
	email := strings.ToLower(strings.TrimSpace(in.Email))
	var userID int
	err = s.db.QueryRow(ctx,
		`INSERT INTO users (username, password_hash, role) VALUES ($1,$2,'user')
		 ON CONFLICT (username) DO UPDATE SET username = users.username
		 RETURNING id`, username, string(hash)).Scan(&userID)
	if err != nil {
		return 0, err
	}
	_, err = s.db.Exec(ctx,
		`INSERT INTO external_identities (provider, external_id, user_id, email) VALUES ($1,$2,$3,$4)
		 ON CONFLICT DO NOTHING`, in.Provider, in.ExternalId, userID, email)
	return userID, err
}

// handleBindExternal OBO：service token（谁验证的）+ X-PF-User-Token（绑给谁）。
func (s *server) handleBindExternal(w http.ResponseWriter, r *http.Request) {
	if _, err := s.bearerService(r, s.loginServices); err != nil {
		writeErr(w, 401, err.Error())
		return
	}
	userTok := r.Header.Get("X-PF-User-Token")
	uc, err := s.parse(userTok)
	if err != nil || uc.TokenType != "access" {
		writeErr(w, 401, "valid X-PF-User-Token required")
		return
	}
	var in externalIdentity
	if json.NewDecoder(r.Body).Decode(&in) != nil || in.Provider == "" || in.ExternalId == "" {
		writeErr(w, 400, "provider and externalId required")
		return
	}
	email := strings.ToLower(strings.TrimSpace(in.Email))
	_, err = s.db.Exec(r.Context(),
		`INSERT INTO external_identities (provider, external_id, user_id, email) VALUES ($1,$2,$3,$4)`,
		in.Provider, in.ExternalId, uc.UserId, email)
	if err != nil {
		writeErr(w, 409, "identity already bound")
		return
	}
	writeJSON(w, 200, map[string]bool{"ok": true})
}

// handleIdentities GET /auth/identities —— 查询已登录用户的外部绑定身份（Web3 钱包 / OAuth）。
// 支持前端直连（Bearer access token / pf_access Cookie）与内网服务 OBO（Bearer service token + X-PF-User-Token）。
func (s *server) handleIdentities(w http.ResponseWriter, r *http.Request) {
	c, err := s.bearerRaw(r)
	if err != nil {
		writeErr(w, 401, err.Error())
		return
	}
	var uc *Claims
	switch c.TokenType {
	case "access":
		uc = c
	case "service":
		if c.Svc == "" {
			writeErr(w, 401, "invalid service token")
			return
		}
		rawUserTok := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(r.Header.Get("X-PF-User-Token")), "Bearer "))
		if rawUserTok == "" {
			writeErr(w, 401, "X-PF-User-Token required")
			return
		}
		parsed, uerr := s.parse(rawUserTok)
		if uerr != nil || parsed.TokenType != "access" {
			writeErr(w, 401, "valid X-PF-User-Token access token required")
			return
		}
		uc = parsed
	default:
		writeErr(w, 401, "access or service token required")
		return
	}

	rows, err := s.db.Query(r.Context(),
		`SELECT provider, external_id, COALESCE(email, ''), created_at FROM external_identities WHERE user_id = $1 ORDER BY id ASC`,
		uc.UserId)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	defer rows.Close()

	identities := []boundIdentityRow{}
	for rows.Next() {
		var item boundIdentityRow
		var ts time.Time
		if err := rows.Scan(&item.Provider, &item.ExternalID, &item.Email, &ts); err != nil {
			writeErr(w, 500, err.Error())
			return
		}
		item.CreatedAt = ts.Format(time.RFC3339)
		identities = append(identities, item)
	}
	writeJSON(w, 200, map[string]any{
		"userId":     uc.UserId,
		"tenantId":   uc.TenantId,
		"identities": identities,
	})
}
