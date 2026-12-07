package main

import (
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"golang.org/x/crypto/bcrypt"
)

// 平台用户管理（specs/011）：内网 admin 接口 + 用户自助改密码。
// 严格区分平台超管（Role=="admin" && TenantId==0）与租户管理员（Role=="admin" && TenantId>0）。

type userRow struct {
	ID        int    `json:"id"`
	Username  string `json:"username"`
	Role      string `json:"role"`
	Status    int    `json:"status"`
	TenantId  int    `json:"tenantId"`
	CreatedAt string `json:"createdAt"`
}

func randomPassword() string { return "pw_" + newTokenID() }

// handleUsersList GET /internal/auth/users?limit=&offset=&q= —— 分页列表（specs/014，不含 password_hash）。
// 若 actor.TenantId > 0，强制 WHERE tenant_id = $1 严格隔离本租户用户。
func (s *server) handleUsersList(w http.ResponseWriter, r *http.Request) {
	actor := s.actorClaims(w, r)
	if actor == nil {
		return
	}
	limit := clampInt(r.URL.Query().Get("limit"), 20, 1, 100)
	offset := clampInt(r.URL.Query().Get("offset"), 0, 0, 1<<31)
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	like := "%" + q + "%"

	var total int
	var rows pgx.Rows
	var err error
	if actor.TenantId > 0 {
		if err = s.db.QueryRow(r.Context(),
			`SELECT count(*) FROM users WHERE tenant_id = $1 AND ($2='' OR username ILIKE $3)`,
			actor.TenantId, q, like).Scan(&total); err != nil {
			writeErr(w, 500, err.Error())
			return
		}
		rows, err = s.db.Query(r.Context(),
			`SELECT id, username, role, status, tenant_id, created_at FROM users
			 WHERE tenant_id = $1 AND ($2='' OR username ILIKE $3) ORDER BY id LIMIT $4 OFFSET $5`,
			actor.TenantId, q, like, limit, offset)
	} else {
		if err = s.db.QueryRow(r.Context(),
			`SELECT count(*) FROM users WHERE ($1='' OR username ILIKE $2)`, q, like).Scan(&total); err != nil {
			writeErr(w, 500, err.Error())
			return
		}
		rows, err = s.db.Query(r.Context(),
			`SELECT id, username, role, status, tenant_id, created_at FROM users
			 WHERE ($1='' OR username ILIKE $2) ORDER BY id LIMIT $3 OFFSET $4`,
			q, like, limit, offset)
	}
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	defer rows.Close()
	items := []userRow{}
	for rows.Next() {
		var u userRow
		var ts time.Time
		if err := rows.Scan(&u.ID, &u.Username, &u.Role, &u.Status, &u.TenantId, &ts); err != nil {
			writeErr(w, 500, err.Error())
			return
		}
		u.CreatedAt = ts.Format(time.RFC3339)
		items = append(items, u)
	}
	writeJSON(w, 200, map[string]any{"items": items, "total": total, "limit": limit, "offset": offset})
}

// clampInt 解析查询参数并夹在 [min,max]，非法用 def。
func clampInt(s string, def, min, max int) int {
	n, err := strconv.Atoi(s)
	if err != nil {
		return def
	}
	if n < min {
		return min
	}
	if n > max {
		return max
	}
	return n
}

// handleUsersCreate POST /internal/auth/users {username, role, tenantId?} → 初始密码只返回一次。
// 若 actor.TenantId > 0，忽略请求体中的 tenantId，强制写入 actor.TenantId 防止提权为超管。
func (s *server) handleUsersCreate(w http.ResponseWriter, r *http.Request) {
	actor := s.actorClaims(w, r)
	if actor == nil {
		return
	}
	var in struct {
		Username string `json:"username"`
		Role     string `json:"role"`
		TenantId int    `json:"tenantId"`
	}
	if json.NewDecoder(r.Body).Decode(&in) != nil || in.Username == "" {
		writeErr(w, 400, "username required")
		return
	}
	if err := validateUsername(in.Username, true); err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	if in.Role != "admin" {
		in.Role = "user"
	}
	tenantID := in.TenantId
	if tenantID < 0 {
		writeErr(w, 400, "invalid tenantId")
		return
	}
	if actor.TenantId > 0 {
		tenantID = actor.TenantId
	}
	pw := randomPassword()
	hash, err := bcrypt.GenerateFromPassword([]byte(pw), bcrypt.DefaultCost)
	if err != nil {
		writeErr(w, 500, "hash failed")
		return
	}
	var id int
	err = s.db.QueryRow(r.Context(),
		`INSERT INTO users (username, password_hash, role, tenant_id) VALUES ($1,$2,$3,$4) RETURNING id`,
		in.Username, string(hash), in.Role, tenantID).Scan(&id)
	if err != nil {
		writeErr(w, 409, "username exists")
		return
	}
	writeJSON(w, 201, map[string]any{
		"id": id, "username": in.Username, "tenantId": tenantID, "password": pw, "note": "password shown once",
	})
}

// handleUsersUpdate PATCH /internal/auth/users/{id} {role?, status?, tenantId?} —— 防跨租户与防锁死。
func (s *server) handleUsersUpdate(w http.ResponseWriter, r *http.Request) {
	actor := s.actorClaims(w, r)
	if actor == nil {
		return
	}
	id, _ := strconv.Atoi(r.PathValue("id"))
	var in struct {
		Role     *string `json:"role"`
		Status   *int    `json:"status"`
		TenantId *int    `json:"tenantId"` // 多租户归属调整（仅平台超管允许）
	}
	if json.NewDecoder(r.Body).Decode(&in) != nil {
		writeErr(w, 400, "invalid body")
		return
	}
	// 目标当前状态与租户归属
	var curRole string
	var curStatus, curTenantID int
	if err := s.db.QueryRow(r.Context(),
		`SELECT role, status, tenant_id FROM users WHERE id=$1`, id).Scan(&curRole, &curStatus, &curTenantID); err != nil {
		writeErr(w, 404, "user not found")
		return
	}
	if actor.TenantId > 0 {
		if curTenantID != actor.TenantId {
			writeErr(w, 403, "forbidden: cannot modify user outside your tenant")
			return
		}
		if in.TenantId != nil {
			writeErr(w, 403, "forbidden: tenant admin cannot change tenantId")
			return
		}
	}
	if in.TenantId != nil && *in.TenantId < 0 {
		writeErr(w, 400, "invalid tenantId")
		return
	}

	demoting := in.Role != nil && *in.Role != "admin" && curRole == "admin"
	disabling := in.Status != nil && *in.Status != 1 && curStatus == 1
	movingTenant := in.TenantId != nil && *in.TenantId != curTenantID
	if (demoting || disabling || movingTenant) && id == actor.UserId {
		writeErr(w, 400, "cannot disable, demote, or move yourself")
		return
	}
	if curTenantID == 0 && (demoting || disabling || movingTenant) && curRole == "admin" {
		var admins int
		_ = s.db.QueryRow(r.Context(),
			`SELECT count(*) FROM users WHERE role='admin' AND status=1 AND tenant_id=0`).Scan(&admins)
		if admins <= 1 {
			writeErr(w, 400, "cannot demote/disable the last active admin")
			return
		}
	}
	role := "user"
	if in.Role == nil {
		role = curRole
	} else if *in.Role == "admin" {
		role = "admin"
	}
	status := curStatus
	if in.Status != nil {
		status = *in.Status
	}
	if _, err := s.db.Exec(r.Context(),
		`UPDATE users SET role=$2, status=$3 WHERE id=$1`, id, role, status); err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	if actor.TenantId == 0 && in.TenantId != nil && *in.TenantId != curTenantID { // 换租户即吊销旧 token（其 tenantId claim 已过期）
		if _, err := s.db.Exec(r.Context(),
			`UPDATE users SET tenant_id=$2 WHERE id=$1`, id, *in.TenantId); err != nil {
			writeErr(w, 500, err.Error())
			return
		}
		s.revokeUserTokens(id)
	}
	if status != 1 || role != curRole {
		s.revokeUserTokens(id) // 禁用或改角色：旧 token 里的 role 立即作废
	}
	writeJSON(w, 200, map[string]bool{"ok": true})
}

// handleUsersReset POST /internal/auth/users/{id}/reset-password → 新密码只返回一次。
func (s *server) handleUsersReset(w http.ResponseWriter, r *http.Request) {
	actor := s.actorClaims(w, r)
	if actor == nil {
		return
	}
	id, _ := strconv.Atoi(r.PathValue("id"))
	var targetTenantID int
	if err := s.db.QueryRow(r.Context(),
		`SELECT tenant_id FROM users WHERE id=$1`, id).Scan(&targetTenantID); err != nil {
		writeErr(w, 404, "user not found")
		return
	}
	if actor.TenantId > 0 && targetTenantID != actor.TenantId {
		writeErr(w, 403, "forbidden: cannot reset password outside your tenant")
		return
	}
	pw := randomPassword()
	hash, err := bcrypt.GenerateFromPassword([]byte(pw), bcrypt.DefaultCost)
	if err != nil {
		writeErr(w, 500, "hash failed")
		return
	}
	ct, err := s.db.Exec(r.Context(),
		`UPDATE users SET password_hash=$2 WHERE id=$1`, id, string(hash))
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	if ct.RowsAffected() == 0 {
		writeErr(w, 404, "user not found")
		return
	}
	s.revokeUserTokens(id)
	writeJSON(w, 200, map[string]any{"id": id, "password": pw, "note": "password shown once"})
}

// handleChangePassword POST /auth/change-password & POST /auth/password {oldPassword,newPassword} —— 用户本人。
func (s *server) handleChangePassword(w http.ResponseWriter, r *http.Request) {
	c, err := s.bearer(r)
	if err != nil {
		writeErr(w, 401, err.Error())
		return
	}
	var in struct{ OldPassword, NewPassword string }
	if json.NewDecoder(r.Body).Decode(&in) != nil || in.NewPassword == "" {
		writeErr(w, 400, "oldPassword and newPassword required")
		return
	}
	if len(in.NewPassword) < 8 {
		writeErr(w, 400, "newPassword (≥8) required")
		return
	}
	u, err := s.loadUser(r.Context(), "id", c.UserId)
	if err != nil ||
		bcrypt.CompareHashAndPassword([]byte(u.PasswordHash), []byte(in.OldPassword)) != nil {
		writeErr(w, 401, "old password incorrect")
		return
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(in.NewPassword), bcrypt.DefaultCost)
	if err != nil {
		writeErr(w, 500, "hash failed")
		return
	}
	if _, err := s.db.Exec(r.Context(),
		`UPDATE users SET password_hash=$2 WHERE id=$1`, c.UserId, string(hash)); err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	s.revoke(c)                  // 当前 token 立即进黑名单
	s.revokeUserTokens(c.UserId) // 用户级吊销：作废全部存量 refresh token 与其他会话
	clearSessionCookie(w)
	writeJSON(w, 200, map[string]bool{"ok": true})
}

// actorClaims 校验内网 service token + 代持用户须 admin（平台超管 TenantId==0 或租户管理员 TenantId>0）。
func (s *server) actorClaims(w http.ResponseWriter, r *http.Request) *Claims {
	if _, err := s.bearerService(r, s.loginServices); err != nil {
		writeErr(w, 401, err.Error())
		return nil
	}
	uc, err := s.parse(r.Header.Get("X-PF-User-Token"))
	if err != nil || uc.TokenType != "access" || uc.Role != "admin" {
		writeErr(w, 403, "platform admin required")
		return nil
	}
	return uc
}
