// Platfarm auth 底座：用户 + JWT(RS256) 签发/刷新/吊销 + 粗角色 + 外部身份兑换。
// 契约见 docs/architecture-v2.md §2/§4/附录 G/H。刻意保持极薄：业务概念不得进入。
package main

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"flag"
	"log"
	"math/big"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"
	"golang.org/x/crypto/bcrypt"
)

type authDB interface {
	Exec(ctx context.Context, sql string, arguments ...any) (pgconn.CommandTag, error)
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
	Ping(ctx context.Context) error
}

type user struct {
	ID            int
	Username      string
	PasswordHash  string
	Role          string
	Status        int
	Email         string
	TotpSecret    string
	TotpEnabled   bool
	EmailVerified bool
	TenantID      int
}

type server struct {
	db            authDB
	key           *rsa.PrivateKey
	extraPubs     []*rsa.PublicKey
	loginServices map[string]bool
	rdb           *redis.Client
	mu            sync.Mutex
	revoked       map[string]time.Time
	userKill      map[int]time.Time    // 用户级吊销 iat 截止（specs/011）
	totpUsed      map[string]time.Time // TOTP 防重放：(userId, secretFP, step) → 过期时间（90s）
	regLimit      *registerLimiter
}

func main() {
	registerClient := flag.String("register-client", "", "注册服务/插件凭据后退出（打印明文 secret）")
	registerApp := flag.String("register-app", "", "注册开放平台 app 凭据后退出（specs/009）")
	appName := flag.String("name", "", "register-app 的显示名")
	scopes := flag.String("scopes", "", "授权范围（逗号分隔）")
	flag.Parse()

	db := mustConnect(requireEnv("DATABASE_URL"))
	if *registerClient != "" {
		if err := migrateClients(db); err != nil {
			log.Fatal(err)
		}
		if err := registerClientCLI(db, *registerClient, *scopes); err != nil {
			log.Fatal(err)
		}
		return
	}
	if *registerApp != "" {
		if err := migrateApps(db); err != nil {
			log.Fatal(err)
		}
		if err := registerAppCLI(db, *registerApp, *appName, *scopes); err != nil {
			log.Fatal(err)
		}
		return
	}

	key, err := loadOrCreateKeys(envOr("JWT_PRIVATE_KEY_FILE", "/keys/pf-auth.pem"))
	if err != nil {
		log.Fatalf("keys: %v", err)
	}
	if err := migrate(db); err != nil {
		log.Fatalf("migrate: %v", err)
	}

	s := &server{
		db:            db,
		key:           key,
		extraPubs:     loadExtraPubKeys(extraPubDir()),
		loginServices: loginServiceWhitelist(),
		rdb:           openRedis(),
		revoked:       map[string]time.Time{},
		userKill:      map[int]time.Time{},
		totpUsed:      map[string]time.Time{},
		regLimit:      newRegisterLimiter(),
	}
	go s.janitor()

	mux := s.routes()
	log.Println("pf-auth (RS256) listening on :8080")
	serveHTTP(mux)
}

func (s *server) routes() *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /auth/login", s.handleLogin)
	mux.HandleFunc("POST /auth/refresh", s.handleRefresh)
	mux.HandleFunc("POST /auth/logout", s.handleLogout)
	mux.HandleFunc("GET /auth/me", s.handleMe)
	mux.HandleFunc("GET /auth/identities", s.handleIdentities)
	mux.HandleFunc("POST /auth/change-password", s.handleChangePassword) // 用户自助（specs/011）
	mux.HandleFunc("POST /auth/password", s.handleChangePassword)        // 兼容别名
	mux.HandleFunc("POST /auth/register", s.handleRegister)              // 自助注册（specs/018，PF_SELF_REGISTER 门控）
	mux.HandleFunc("POST /auth/totp/setup", s.handleTOTPSetup)           // TOTP 二次验证（specs/018）
	mux.HandleFunc("POST /auth/totp/enable", s.handleTOTPEnable)
	mux.HandleFunc("POST /auth/totp/disable", s.handleTOTPDisable)
	mux.HandleFunc("POST /auth/totp/verify", s.handleTOTPVerify)
	mux.HandleFunc("GET /internal/auth/users/lookup", s.handleUserLookup)                         // 找回密码流（specs/018）
	mux.HandleFunc("POST /internal/auth/users/{id}/set-password", s.handleSetPassword)            // 同上
	mux.HandleFunc("POST /internal/auth/users/{id}/reset-totp", s.handleTOTPReset)                // admin 解锁
	mux.HandleFunc("POST /internal/auth/users/{id}/set-email-verified", s.handleSetEmailVerified) // 邮箱验证（specs/021）
	mux.HandleFunc("GET /internal/auth/tenants", s.handleTenantsList)                             // 多租户（specs/022）
	mux.HandleFunc("POST /internal/auth/tenants", s.handleTenantsCreate)
	mux.HandleFunc("PATCH /internal/auth/tenants/{id}", s.handleTenantsUpdate)
	mux.HandleFunc("GET /internal/auth/users", s.handleUsersList)
	mux.HandleFunc("POST /internal/auth/users", s.handleUsersCreate)
	mux.HandleFunc("PATCH /internal/auth/users/{id}", s.handleUsersUpdate)
	mux.HandleFunc("POST /internal/auth/users/{id}/reset-password", s.handleUsersReset)
	mux.HandleFunc("GET /auth/.well-known/jwks.json", s.handleJWKS)
	mux.HandleFunc("POST /auth/service-token", s.handleServiceToken)
	mux.HandleFunc("POST /oauth/token", s.handleOAuthToken)     // 开放平台 app token（specs/009）
	mux.HandleFunc("GET /internal/auth/apps", s.handleAppsList) // 开放平台后台（specs/010）
	mux.HandleFunc("POST /internal/auth/apps", s.handleAppsCreate)
	mux.HandleFunc("PATCH /internal/auth/apps/{key}", s.handleAppsUpdate)
	mux.HandleFunc("POST /internal/auth/apps/{key}/rotate", s.handleAppsRotate)
	mux.HandleFunc("POST /internal/auth/external-login", s.handleExternalLogin)
	mux.HandleFunc("POST /internal/auth/bind-external", s.handleBindExternal)
	mux.HandleFunc("POST /internal/auth/introspect", s.handleIntrospect)
	mux.HandleFunc("GET /healthz", s.handleHealthz)
	mux.HandleFunc("GET /docs", handleDocsIndex)
	mux.HandleFunc("GET /readyz", s.handleReadyz)
	mux.HandleFunc("GET /{$}", handlePlatformInfo)
	mux.HandleFunc("/", handleNotFound) // 网关兜底路由指向 auth：未匹配路径返回平台风格 JSON 404
	return mux
}

func requireEnv(name string) string {
	v := os.Getenv(name)
	if v == "" {
		log.Fatalf("%s is required", name)
	}
	return v
}

func envOr(name, fallback string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return fallback
}

func mustConnect(url string) *pgxpool.Pool {
	cfg, cfgErr := pgxpool.ParseConfig(url)
	if cfgErr != nil {
		log.Fatalf("invalid DATABASE_URL: %v", cfgErr)
	}
	maxConns := int32(25)
	if v, err := strconv.Atoi(os.Getenv("PF_DB_MAX_OPEN_CONNS")); err == nil && v > 0 {
		maxConns = int32(v)
	}
	cfg.MaxConns = maxConns
	cfg.MinConns = 2
	cfg.MaxConnLifetime = 30 * time.Minute
	cfg.MaxConnIdleTime = 5 * time.Minute

	var db *pgxpool.Pool
	var err error
	for i := 0; i < 30; i++ {
		db, err = pgxpool.NewWithConfig(context.Background(), cfg)
		if err == nil {
			if err = db.Ping(context.Background()); err == nil {
				return db
			}
			db.Close()
		}
		log.Printf("waiting for database (%d/30): %v", i+1, err)
		time.Sleep(2 * time.Second)
	}
	log.Fatalf("database unreachable: %v", err)
	return nil
}

func migrate(db *pgxpool.Pool) error {
	ctx := context.Background()
	// 多机多副本并发启动时串行化 DDL 与种子写入，避免 catalog 唯一约束竞争。
	lockConn, err := db.Acquire(ctx)
	if err != nil {
		return err
	}
	if _, err := lockConn.Exec(ctx, `SELECT pg_advisory_lock(hashtext('pf_auth_migrate'))`); err != nil {
		lockConn.Release()
		return err
	}
	defer func() {
		_, _ = lockConn.Exec(context.Background(), `SELECT pg_advisory_unlock(hashtext('pf_auth_migrate'))`)
		lockConn.Release()
	}()

	_, err = db.Exec(ctx, `
		CREATE TABLE IF NOT EXISTS users (
			id            SERIAL PRIMARY KEY,
			username      TEXT UNIQUE NOT NULL,
			password_hash TEXT NOT NULL,
			role          TEXT NOT NULL DEFAULT 'user',
			status        INT  NOT NULL DEFAULT 1,
			created_at    TIMESTAMPTZ NOT NULL DEFAULT now()
		)`)
	if err != nil {
		return err
	}
	// 账号自助流程（specs/018）：email + TOTP 列（幂等）
	for _, stmt := range []string{
		`ALTER TABLE users ADD COLUMN IF NOT EXISTS email TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE users ADD COLUMN IF NOT EXISTS email_verified BOOL NOT NULL DEFAULT false`,
		`ALTER TABLE users ADD COLUMN IF NOT EXISTS tenant_id INT NOT NULL DEFAULT 0`,
		`CREATE TABLE IF NOT EXISTS tenants (
			id         SERIAL PRIMARY KEY,
			name       TEXT UNIQUE NOT NULL,
			status     INT  NOT NULL DEFAULT 1,
			created_at TIMESTAMPTZ NOT NULL DEFAULT now()
		)`,
		`ALTER TABLE users ADD COLUMN IF NOT EXISTS totp_secret TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE users ADD COLUMN IF NOT EXISTS totp_enabled BOOL NOT NULL DEFAULT false`,
		`UPDATE users SET email = lower(email) WHERE email <> lower(email)`,
		`CREATE UNIQUE INDEX IF NOT EXISTS users_email_uniq ON users (email) WHERE email <> ''`,
	} {
		if _, err = db.Exec(ctx, stmt); err != nil {
			return err
		}
	}
	if err := migrateExternal(db); err != nil {
		return err
	}
	if err := migrateClients(db); err != nil {
		return err
	}
	if err := migrateApps(db); err != nil {
		return err
	}
	return seedInitialUsers(ctx, db)
}

const initialPassAlphabet = "abcdefghijkmnopqrstuvwxyzABCDEFGHJKLMNPQRSTUVWXYZ23456789"

func randomInitialPassword(length int) string {
	if length <= 0 {
		length = 20
	}
	out := make([]byte, length)
	max := big.NewInt(int64(len(initialPassAlphabet)))
	for i := 0; i < length; i++ {
		n, err := rand.Int(rand.Reader, max)
		if err != nil {
			out[i] = 'X'
			continue
		}
		out[i] = initialPassAlphabet[n.Int64()]
	}
	return string(out)
}

func seedInitialUsers(ctx context.Context, db authDB) error {
	isProd := strings.EqualFold(strings.TrimSpace(os.Getenv("PF_ENV")), "production")
	seedDemo := !isProd && !strings.EqualFold(strings.TrimSpace(os.Getenv("PF_SEED_DEMO_USERS")), "off")

	adminPass := os.Getenv("PF_ADMIN_INITIAL_PASSWORD")
	generatedProdPass := false
	if adminPass == "" {
		if isProd {
			adminPass = randomInitialPassword(20)
			generatedProdPass = true
		} else {
			adminPass = "admin123"
		}
	}

	adminHash, err := bcrypt.GenerateFromPassword([]byte(adminPass), bcrypt.DefaultCost)
	if err != nil {
		return err
	}
	ct, err := db.Exec(ctx,
		`INSERT INTO users (username, password_hash, role) VALUES ($1,$2,$3) ON CONFLICT (username) DO NOTHING`,
		"admin", string(adminHash), "admin")
	if err != nil {
		return err
	}
	if generatedProdPass && ct.RowsAffected() > 0 {
		log.Printf("[BOOTSTRAP] Initialized superadmin 'admin' with random initial password: %s (change immediately)", adminPass)
	}

	if seedDemo {
		demoHash, herr := bcrypt.GenerateFromPassword([]byte("user123"), bcrypt.DefaultCost)
		if herr != nil {
			return herr
		}
		if _, err = db.Exec(ctx,
			`INSERT INTO users (username, password_hash, role) VALUES ($1,$2,$3) ON CONFLICT (username) DO NOTHING`,
			"alice", string(demoHash), "user"); err != nil {
			return err
		}
	}
	return nil
}

// ── handlers ─────────────────────────────────────────────────

func (s *server) loadUser(ctx context.Context, by string, val any) (user, error) {
	var u user
	row := s.db.QueryRow(ctx,
		`SELECT id, username, password_hash, role, status, email, totp_secret, totp_enabled,
		        email_verified, tenant_id
		 FROM users WHERE `+by+` = $1`, val)
	err := row.Scan(&u.ID, &u.Username, &u.PasswordHash, &u.Role, &u.Status,
		&u.Email, &u.TotpSecret, &u.TotpEnabled, &u.EmailVerified, &u.TenantID)
	return u, err
}

func (s *server) isTenantActive(ctx context.Context, tenantID int) bool {
	if tenantID <= 0 {
		return true
	}
	var active bool
	err := s.db.QueryRow(ctx,
		`SELECT EXISTS (SELECT 1 FROM tenants WHERE id = $1 AND status = 1)`, tenantID).Scan(&active)
	return err == nil && active
}

func (s *server) handleLogin(w http.ResponseWriter, r *http.Request) {
	var in struct{ Username, Password, Totp string }
	if json.NewDecoder(r.Body).Decode(&in) != nil || in.Username == "" {
		writeErr(w, 400, "username and password required")
		return
	}
	u, err := s.loadUser(r.Context(), "username", in.Username)
	if err != nil || u.Status != 1 ||
		bcrypt.CompareHashAndPassword([]byte(u.PasswordHash), []byte(in.Password)) != nil {
		writeErr(w, 401, "invalid credentials")
		return
	}
	if u.TenantID > 0 && !s.isTenantActive(r.Context(), u.TenantID) {
		writeErr(w, 403, "tenant is disabled")
		return
	}
	// TOTP 二次验证（specs/018）：开启后密码正确仍须验证码（带 90s 步长防重放）
	if u.TotpEnabled {
		if in.Totp == "" {
			writeJSON(w, 401, map[string]any{"error": "totp required", "mfaRequired": true})
			return
		}
		if !s.verifyAndConsumeTOTP(u.ID, u.TotpSecret, in.Totp) {
			writeErr(w, 401, "invalid totp code")
			return
		}
	}
	s.issuePair(w, u)
}

func (s *server) handleRefresh(w http.ResponseWriter, r *http.Request) {
	var in struct{ RefreshToken string }
	if json.NewDecoder(r.Body).Decode(&in) != nil || in.RefreshToken == "" {
		writeErr(w, 400, "refreshToken required")
		return
	}
	c, err := s.parse(in.RefreshToken)
	if err != nil || c.TokenType != "refresh" {
		writeErr(w, 401, "invalid refresh token")
		return
	}
	u, err := s.loadUser(r.Context(), "id", c.UserId)
	if err != nil || u.Status != 1 {
		writeErr(w, 401, "user unavailable")
		return
	}
	if u.TenantID > 0 && !s.isTenantActive(r.Context(), u.TenantID) {
		writeErr(w, 403, "tenant is disabled")
		return
	}
	s.revoke(c) // refresh 轮换
	s.issuePair(w, u)
}

func (s *server) handleLogout(w http.ResponseWriter, r *http.Request) {
	c, err := s.bearer(r)
	if err != nil {
		writeErr(w, 401, err.Error())
		return
	}
	s.revoke(c)
	var in struct{ RefreshToken string }
	if json.NewDecoder(r.Body).Decode(&in) == nil && in.RefreshToken != "" {
		if rc, rerr := s.parse(in.RefreshToken); rerr == nil && rc.UserId == c.UserId {
			s.revoke(rc)
		}
	}
	clearSessionCookie(w) // SSO：清除会话 Cookie（specs/006）
	writeJSON(w, 200, map[string]bool{"ok": true})
}

func (s *server) handleMe(w http.ResponseWriter, r *http.Request) {
	c, err := s.bearer(r)
	if err != nil {
		writeErr(w, 401, err.Error())
		return
	}
	out := map[string]any{
		"userId": c.UserId, "username": c.Username, "role": c.Role,
		"tenantId": c.TenantId, "tokenId": c.TokenId, "isImpersonation": c.IsImpersonation,
	}
	// 邮箱状态（specs/021）：查库补充，前端账号页用
	if u, uerr := s.loadUser(r.Context(), "id", c.UserId); uerr == nil {
		out["email"] = u.Email
		out["emailVerified"] = u.EmailVerified
		out["totpEnabled"] = u.TotpEnabled
	}
	writeJSON(w, 200, out)
}

func (s *server) handleIntrospect(w http.ResponseWriter, r *http.Request) {
	var in struct{ TokenId string }
	if json.NewDecoder(r.Body).Decode(&in) != nil || in.TokenId == "" {
		writeErr(w, 400, "tokenId required")
		return
	}
	writeJSON(w, 200, map[string]bool{"active": !s.isRevoked(in.TokenId)})
}

func (s *server) handleHealthz(w http.ResponseWriter, r *http.Request) {
	if err := s.db.Ping(r.Context()); err != nil {
		writeErr(w, 500, "db unreachable")
		return
	}
	writeJSON(w, 200, map[string]bool{"ok": true})
}

func handlePlatformInfo(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, 200, map[string]any{
		"platform": "Platfarm",
		"docs":     "https://github.com/platfarmai/platfarm",
		"login":    "POST /auth/login",
		"jwks":     "GET /auth/.well-known/jwks.json",
		"services": "业务服务挂载于 /api/*（清单见仓库 services/*/service.yaml）",
	})
}

func handleNotFound(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, 404, map[string]string{"error": "not found", "path": r.URL.Path, "hint": "GET / 查看平台入口"})
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]string{"error": msg})
}
