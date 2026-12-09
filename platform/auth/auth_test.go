package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"golang.org/x/crypto/bcrypt"
)

// ── In-memory mock implementation of authDB for zero-CGO unit testing ────────

type mockTenant struct {
	ID        int
	Name      string
	Status    int
	CreatedAt time.Time
}

type mockExtIdentity struct {
	ID         int64
	Provider   string
	ExternalID string
	UserID     int
	Email      string
	CreatedAt  time.Time
}

type mockAuthDB struct {
	mu         sync.Mutex
	nextUserID int
	nextTenID  int
	nextExtID  int64
	users      map[int]*user
	userCreated map[int]time.Time
	tenants    map[int]*mockTenant
	identities []*mockExtIdentity
}

func newMockAuthDB() *mockAuthDB {
	return &mockAuthDB{
		nextUserID:  1,
		nextTenID:   1,
		nextExtID:   1,
		users:       map[int]*user{},
		userCreated: map[int]time.Time{},
		tenants:     map[int]*mockTenant{},
	}
}

func (db *mockAuthDB) addUser(u user) user {
	db.mu.Lock()
	defer db.mu.Unlock()
	if u.ID == 0 {
		u.ID = db.nextUserID
		db.nextUserID++
	} else if u.ID >= db.nextUserID {
		db.nextUserID = u.ID + 1
	}
	if u.Status == 0 {
		u.Status = 1
	}
	cp := u
	db.users[u.ID] = &cp
	db.userCreated[u.ID] = time.Now().UTC().Truncate(time.Second)
	return cp
}

func (db *mockAuthDB) addTenant(id int, name string, status int) {
	db.mu.Lock()
	defer db.mu.Unlock()
	if id >= db.nextTenID {
		db.nextTenID = id + 1
	}
	db.tenants[id] = &mockTenant{
		ID:        id,
		Name:      name,
		Status:    status,
		CreatedAt: time.Now().UTC().Truncate(time.Second),
	}
}

func (db *mockAuthDB) setTenantStatus(id, status int) {
	db.mu.Lock()
	defer db.mu.Unlock()
	if t, ok := db.tenants[id]; ok {
		t.Status = status
	}
}

func (db *mockAuthDB) Ping(_ context.Context) error { return nil }

func normalizeSQL(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

type mockRow struct {
	vals []any
	err  error
}

func (r *mockRow) Scan(dest ...any) error {
	if r.err != nil {
		return r.err
	}
	if len(dest) != len(r.vals) {
		return fmt.Errorf("scan dest count %d != vals count %d", len(dest), len(r.vals))
	}
	for i := range dest {
		dv := reflect.ValueOf(dest[i])
		if dv.Kind() != reflect.Ptr || dv.IsNil() {
			return fmt.Errorf("dest[%d] is not a non-nil pointer", i)
		}
		dv.Elem().Set(reflect.ValueOf(r.vals[i]))
	}
	return nil
}

type mockRows struct {
	data [][]any
	idx  int
	err  error
}

func (r *mockRows) Close()                                       {}
func (r *mockRows) Err() error                                   { return r.err }
func (r *mockRows) CommandTag() pgconn.CommandTag                { return pgconn.NewCommandTag("SELECT") }
func (r *mockRows) FieldDescriptions() []pgconn.FieldDescription { return nil }
func (r *mockRows) Next() bool {
	if r.idx >= len(r.data) {
		return false
	}
	r.idx++
	return true
}
func (r *mockRows) Scan(dest ...any) error {
	if r.idx == 0 || r.idx > len(r.data) {
		return errors.New("Scan called out of bounds")
	}
	row := r.data[r.idx-1]
	return (&mockRow{vals: row}).Scan(dest...)
}
func (r *mockRows) Values() ([]any, error) {
	if r.idx == 0 || r.idx > len(r.data) {
		return nil, errors.New("Values called out of bounds")
	}
	return r.data[r.idx-1], nil
}
func (r *mockRows) RawValues() [][]byte { return nil }
func (r *mockRows) Conn() *pgx.Conn     { return nil }

func (db *mockAuthDB) Exec(_ context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	q := normalizeSQL(sql)
	db.mu.Lock()
	defer db.mu.Unlock()

	switch {
	case strings.HasPrefix(q, "INSERT INTO users (username, password_hash, role) VALUES ($1,$2,$3) ON CONFLICT (username) DO NOTHING"):
		uname := args[0].(string)
		for _, u := range db.users {
			if u.Username == uname {
				return pgconn.NewCommandTag("INSERT 0 0"), nil
			}
		}
		id := db.nextUserID
		db.nextUserID++
		db.users[id] = &user{
			ID:           id,
			Username:     uname,
			PasswordHash: args[1].(string),
			Role:         args[2].(string),
			Status:       1,
		}
		db.userCreated[id] = time.Now().UTC().Truncate(time.Second)
		return pgconn.NewCommandTag("INSERT 0 1"), nil

	case strings.HasPrefix(q, "UPDATE users SET totp_secret=$2, totp_enabled=false WHERE id=$1"):
		id := args[0].(int)
		u, ok := db.users[id]
		if !ok {
			return pgconn.NewCommandTag("UPDATE 0"), nil
		}
		u.TotpSecret = args[1].(string)
		u.TotpEnabled = false
		return pgconn.NewCommandTag("UPDATE 1"), nil

	case strings.HasPrefix(q, "UPDATE users SET totp_enabled=true WHERE id=$1"):
		id := args[0].(int)
		u, ok := db.users[id]
		if !ok {
			return pgconn.NewCommandTag("UPDATE 0"), nil
		}
		u.TotpEnabled = true
		return pgconn.NewCommandTag("UPDATE 1"), nil

	case strings.HasPrefix(q, "UPDATE users SET totp_enabled=false, totp_secret='' WHERE id=$1"):
		id := args[0].(int)
		u, ok := db.users[id]
		if !ok {
			return pgconn.NewCommandTag("UPDATE 0"), nil
		}
		u.TotpEnabled = false
		u.TotpSecret = ""
		return pgconn.NewCommandTag("UPDATE 1"), nil

	case strings.HasPrefix(q, "UPDATE users SET role=$2, status=$3 WHERE id=$1"):
		id := args[0].(int)
		u, ok := db.users[id]
		if !ok {
			return pgconn.NewCommandTag("UPDATE 0"), nil
		}
		u.Role = args[1].(string)
		u.Status = args[2].(int)
		return pgconn.NewCommandTag("UPDATE 1"), nil

	case strings.HasPrefix(q, "UPDATE users SET tenant_id=$2 WHERE id=$1"):
		id := args[0].(int)
		u, ok := db.users[id]
		if !ok {
			return pgconn.NewCommandTag("UPDATE 0"), nil
		}
		u.TenantID = args[1].(int)
		return pgconn.NewCommandTag("UPDATE 1"), nil

	case strings.HasPrefix(q, "UPDATE users SET password_hash=$2 WHERE id=$1"):
		id := args[0].(int)
		u, ok := db.users[id]
		if !ok {
			return pgconn.NewCommandTag("UPDATE 0"), nil
		}
		u.PasswordHash = args[1].(string)
		return pgconn.NewCommandTag("UPDATE 1"), nil

	case strings.HasPrefix(q, "INSERT INTO external_identities (provider, external_id, user_id, email) VALUES ($1,$2,$3,$4) ON CONFLICT DO NOTHING"):
		prov := args[0].(string)
		extID := args[1].(string)
		for _, it := range db.identities {
			if it.Provider == prov && it.ExternalID == extID {
				return pgconn.NewCommandTag("INSERT 0 0"), nil
			}
		}
		db.identities = append(db.identities, &mockExtIdentity{
			ID:         db.nextExtID,
			Provider:   prov,
			ExternalID: extID,
			UserID:     args[2].(int),
			Email:      args[3].(string),
			CreatedAt:  time.Now().UTC().Truncate(time.Second),
		})
		db.nextExtID++
		return pgconn.NewCommandTag("INSERT 0 1"), nil

	case strings.HasPrefix(q, "INSERT INTO external_identities (provider, external_id, user_id, email) VALUES ($1,$2,$3,$4)"):
		prov := args[0].(string)
		extID := args[1].(string)
		for _, it := range db.identities {
			if it.Provider == prov && it.ExternalID == extID {
				return pgconn.NewCommandTag("INSERT 0 0"), errors.New("duplicate key value violates unique constraint")
			}
		}
		db.identities = append(db.identities, &mockExtIdentity{
			ID:         db.nextExtID,
			Provider:   prov,
			ExternalID: extID,
			UserID:     args[2].(int),
			Email:      args[3].(string),
			CreatedAt:  time.Now().UTC().Truncate(time.Second),
		})
		db.nextExtID++
		return pgconn.NewCommandTag("INSERT 0 1"), nil
	}
	return pgconn.NewCommandTag(""), fmt.Errorf("unexpected Exec SQL: %s", q)
}

func (db *mockAuthDB) QueryRow(_ context.Context, sql string, args ...any) pgx.Row {
	q := normalizeSQL(sql)
	db.mu.Lock()
	defer db.mu.Unlock()

	switch {
	case strings.HasPrefix(q, "SELECT id, username, password_hash, role, status, email, totp_secret, totp_enabled, email_verified, tenant_id FROM users WHERE "):
		var found *user
		switch {
		case strings.Contains(q, "WHERE id = $1"):
			id := args[0].(int)
			found = db.users[id]
		case strings.Contains(q, "WHERE username = $1"):
			uname := args[0].(string)
			for _, u := range db.users {
				if u.Username == uname {
					found = u
					break
				}
			}
		case strings.Contains(q, "WHERE email = $1"):
			em := args[0].(string)
			for _, u := range db.users {
				if u.Email != "" && strings.EqualFold(u.Email, em) {
					found = u
					break
				}
			}
		}
		if found == nil {
			return &mockRow{err: pgx.ErrNoRows}
		}
		return &mockRow{vals: []any{
			found.ID, found.Username, found.PasswordHash, found.Role, found.Status,
			found.Email, found.TotpSecret, found.TotpEnabled, found.EmailVerified, found.TenantID,
		}}

	case q == "SELECT EXISTS (SELECT 1 FROM tenants WHERE id = $1 AND status = 1)":
		tid := args[0].(int)
		t, ok := db.tenants[tid]
		return &mockRow{vals: []any{ok && t.Status == 1}}

	case q == "SELECT count(*) FROM users WHERE tenant_id = $1 AND ($2='' OR username ILIKE $3)":
		tid := args[0].(int)
		qstr := strings.ToLower(args[1].(string))
		cnt := 0
		for _, u := range db.users {
			if u.TenantID == tid && (qstr == "" || strings.Contains(strings.ToLower(u.Username), qstr)) {
				cnt++
			}
		}
		return &mockRow{vals: []any{cnt}}

	case q == "SELECT count(*) FROM users WHERE ($1='' OR username ILIKE $2)":
		qstr := strings.ToLower(args[0].(string))
		cnt := 0
		for _, u := range db.users {
			if qstr == "" || strings.Contains(strings.ToLower(u.Username), qstr) {
				cnt++
			}
		}
		return &mockRow{vals: []any{cnt}}

	case q == "SELECT count(*) FROM users WHERE role='admin' AND status=1 AND tenant_id=0":
		cnt := 0
		for _, u := range db.users {
			if u.Role == "admin" && u.Status == 1 && u.TenantID == 0 {
				cnt++
			}
		}
		return &mockRow{vals: []any{cnt}}

	case q == "INSERT INTO users (username, password_hash, role, tenant_id) VALUES ($1,$2,$3,$4) RETURNING id":
		uname := args[0].(string)
		for _, u := range db.users {
			if u.Username == uname {
				return &mockRow{err: errors.New("duplicate username")}
			}
		}
		id := db.nextUserID
		db.nextUserID++
		db.users[id] = &user{
			ID:           id,
			Username:     uname,
			PasswordHash: args[1].(string),
			Role:         args[2].(string),
			Status:       1,
			TenantID:     args[3].(int),
		}
		db.userCreated[id] = time.Now().UTC().Truncate(time.Second)
		return &mockRow{vals: []any{id}}

	case q == "INSERT INTO users (username, password_hash, role, email) VALUES ($1,$2,'user',$3) RETURNING id":
		uname := args[0].(string)
		email := args[2].(string)
		for _, u := range db.users {
			if u.Username == uname || (email != "" && strings.EqualFold(u.Email, email)) {
				return &mockRow{err: errors.New("duplicate username or email")}
			}
		}
		id := db.nextUserID
		db.nextUserID++
		db.users[id] = &user{
			ID:           id,
			Username:     uname,
			PasswordHash: args[1].(string),
			Role:         "user",
			Status:       1,
			Email:        email,
		}
		db.userCreated[id] = time.Now().UTC().Truncate(time.Second)
		return &mockRow{vals: []any{id}}

	case strings.HasPrefix(q, "INSERT INTO users (username, password_hash, role) VALUES ($1,$2,'user') ON CONFLICT (username) DO UPDATE"):
		uname := args[0].(string)
		for _, u := range db.users {
			if u.Username == uname {
				return &mockRow{vals: []any{u.ID}}
			}
		}
		id := db.nextUserID
		db.nextUserID++
		db.users[id] = &user{
			ID:           id,
			Username:     uname,
			PasswordHash: args[1].(string),
			Role:         "user",
			Status:       1,
		}
		db.userCreated[id] = time.Now().UTC().Truncate(time.Second)
		return &mockRow{vals: []any{id}}

	case q == "SELECT role, status, tenant_id FROM users WHERE id=$1":
		id := args[0].(int)
		u, ok := db.users[id]
		if !ok {
			return &mockRow{err: pgx.ErrNoRows}
		}
		return &mockRow{vals: []any{u.Role, u.Status, u.TenantID}}

	case q == "SELECT tenant_id FROM users WHERE id=$1":
		id := args[0].(int)
		u, ok := db.users[id]
		if !ok {
			return &mockRow{err: pgx.ErrNoRows}
		}
		return &mockRow{vals: []any{u.TenantID}}

	case q == "SELECT user_id FROM external_identities WHERE provider=$1 AND external_id=$2":
		prov := args[0].(string)
		extID := args[1].(string)
		for _, it := range db.identities {
			if it.Provider == prov && it.ExternalID == extID {
				return &mockRow{vals: []any{it.UserID}}
			}
		}
		return &mockRow{err: pgx.ErrNoRows}
	}
	return &mockRow{err: fmt.Errorf("unexpected QueryRow SQL: %s", q)}
}

func (db *mockAuthDB) Query(_ context.Context, sql string, args ...any) (pgx.Rows, error) {
	q := normalizeSQL(sql)
	db.mu.Lock()
	defer db.mu.Unlock()

	switch {
	case strings.HasPrefix(q, "SELECT id, username, role, status, tenant_id, created_at FROM users WHERE tenant_id = $1"):
		tid := args[0].(int)
		qstr := strings.ToLower(args[1].(string))
		limit := args[3].(int)
		offset := args[4].(int)
		ids := db.sortedUserIDsLocked()
		var out [][]any
		matched := 0
		for _, id := range ids {
			u := db.users[id]
			if u.TenantID != tid || (qstr != "" && !strings.Contains(strings.ToLower(u.Username), qstr)) {
				continue
			}
			if matched >= offset && len(out) < limit {
				out = append(out, []any{u.ID, u.Username, u.Role, u.Status, u.TenantID, db.userCreated[id]})
			}
			matched++
		}
		return &mockRows{data: out}, nil

	case strings.HasPrefix(q, "SELECT id, username, role, status, tenant_id, created_at FROM users WHERE ($1=''"):
		qstr := strings.ToLower(args[0].(string))
		limit := args[2].(int)
		offset := args[3].(int)
		ids := db.sortedUserIDsLocked()
		var out [][]any
		matched := 0
		for _, id := range ids {
			u := db.users[id]
			if qstr != "" && !strings.Contains(strings.ToLower(u.Username), qstr) {
				continue
			}
			if matched >= offset && len(out) < limit {
				out = append(out, []any{u.ID, u.Username, u.Role, u.Status, u.TenantID, db.userCreated[id]})
			}
			matched++
		}
		return &mockRows{data: out}, nil

	case q == "SELECT id, name, status, created_at FROM tenants ORDER BY id":
		var ids []int
		for id := range db.tenants {
			ids = append(ids, id)
		}
		sort.Ints(ids)
		var out [][]any
		for _, id := range ids {
			t := db.tenants[id]
			out = append(out, []any{t.ID, t.Name, t.Status, t.CreatedAt})
		}
		return &mockRows{data: out}, nil

	case strings.HasPrefix(q, "SELECT app_key, name, scopes, rate_per_min, quota_per_day, status, created_at FROM oauth_apps"):
		return &mockRows{data: nil}, nil

	case q == "SELECT provider, external_id, COALESCE(email, ''), created_at FROM external_identities WHERE user_id = $1 ORDER BY id ASC":
		uid := args[0].(int)
		var matched []*mockExtIdentity
		for _, it := range db.identities {
			if it.UserID == uid {
				matched = append(matched, it)
			}
		}
		sort.Slice(matched, func(i, j int) bool { return matched[i].ID < matched[j].ID })
		var out [][]any
		for _, it := range matched {
			out = append(out, []any{it.Provider, it.ExternalID, it.Email, it.CreatedAt})
		}
		return &mockRows{data: out}, nil
	}
	return nil, fmt.Errorf("unexpected Query SQL: %s", q)
}

func (db *mockAuthDB) sortedUserIDsLocked() []int {
	ids := make([]int, 0, len(db.users))
	for id := range db.users {
		ids = append(ids, id)
	}
	sort.Ints(ids)
	return ids
}

// ── Test Fixture Helpers ─────────────────────────────────────────────────────

func mustGenRSAKey(t *testing.T) *rsa.PrivateKey {
	t.Helper()
	k, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate rsa key: %v", err)
	}
	return k
}

func mustHashPassword(t *testing.T, pw string) string {
	t.Helper()
	h, err := bcrypt.GenerateFromPassword([]byte(pw), bcrypt.MinCost)
	if err != nil {
		t.Fatalf("bcrypt: %v", err)
	}
	return string(h)
}

func newTestServer(t *testing.T) (*server, *mockAuthDB, *http.ServeMux) {
	t.Helper()
	db := newMockAuthDB()
	key := mustGenRSAKey(t)
	s := &server{
		db:            db,
		key:           key,
		loginServices: map[string]bool{"svc-oauth": true, "svc-openapi": true, "svc-users": true},
		revoked:       map[string]time.Time{},
		userKill:      map[int]time.Time{},
		totpUsed:      map[string]time.Time{},
		regLimit:      newRegisterLimiter(),
	}
	return s, db, s.routes()
}

func doJSONReq(t *testing.T, mux http.Handler, method, path string, body any, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		if err := json.NewEncoder(&buf).Encode(body); err != nil {
			t.Fatalf("encode body: %v", err)
		}
	}
	req := httptest.NewRequest(method, path, &buf)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	return rec
}

// ── 1. TOTP Setup 409 Lock & 90s Replay Protection ───────────────────────────

func TestTOTPSetupBlockedWhenEnabledAndReplayGuard(t *testing.T) {
	t.Parallel()
	s, db, mux := newTestServer(t)
	u := db.addUser(user{
		Username:     "alice",
		PasswordHash: mustHashPassword(t, "password123"),
		Role:         "user",
		Status:       1,
	})
	accessTok, _, err := s.signUser(u, "access", accessTTL)
	if err != nil {
		t.Fatalf("signUser: %v", err)
	}
	authHdr := map[string]string{"Authorization": "Bearer " + accessTok}

	// Step 1: initial /auth/totp/setup succeeds (200)
	setupRec := doJSONReq(t, mux, http.MethodPost, "/auth/totp/setup", map[string]any{}, authHdr)
	if setupRec.Code != http.StatusOK {
		t.Fatalf("expected 200 on initial totp/setup, got %d: %s", setupRec.Code, setupRec.Body.String())
	}
	var setupOut struct {
		Secret string `json:"secret"`
	}
	if err := json.Unmarshal(setupRec.Body.Bytes(), &setupOut); err != nil || setupOut.Secret == "" {
		t.Fatalf("invalid setup response: %s", setupRec.Body.String())
	}

	rawKey, err := b32.DecodeString(setupOut.Secret)
	if err != nil {
		t.Fatalf("decode secret: %v", err)
	}
	nowCounter := uint64(time.Now().Unix() / 30)
	enableCode := hotp(rawKey, nowCounter)

	// Step 2: /auth/totp/enable succeeds (200)
	enableRec := doJSONReq(t, mux, http.MethodPost, "/auth/totp/enable", map[string]string{"code": enableCode}, authHdr)
	if enableRec.Code != http.StatusOK {
		t.Fatalf("expected 200 on totp/enable, got %d: %s", enableRec.Code, enableRec.Body.String())
	}

	// Step 3: calling /auth/totp/setup while 2FA is ALREADY enabled must return 409 Conflict!
	reSetupRec := doJSONReq(t, mux, http.MethodPost, "/auth/totp/setup", map[string]any{}, authHdr)
	if reSetupRec.Code != http.StatusConflict {
		t.Fatalf("expected 409 Conflict when 2FA already enabled, got %d: %s", reSetupRec.Code, reSetupRec.Body.String())
	}
	if !strings.Contains(reSetupRec.Body.String(), "2FA is already enabled") {
		t.Fatalf("unexpected 409 message: %s", reSetupRec.Body.String())
	}

	// Step 4: replaying the already-used `enableCode` on /auth/login within 90s must fail (401)!
	replayLogin := doJSONReq(t, mux, http.MethodPost, "/auth/login", map[string]string{
		"username": "alice",
		"password": "password123",
		"totp":     enableCode,
	}, nil)
	if replayLogin.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 on replayed TOTP code, got %d: %s", replayLogin.Code, replayLogin.Body.String())
	}

	// Step 5: a distinct unconsumed step (nowCounter + 1) succeeds on /auth/login, and replaying IT fails!
	freshLoginCode := hotp(rawKey, nowCounter+1)
	okLogin := doJSONReq(t, mux, http.MethodPost, "/auth/login", map[string]string{
		"username": "alice",
		"password": "password123",
		"totp":     freshLoginCode,
	}, nil)
	if okLogin.Code != http.StatusOK {
		t.Fatalf("expected 200 on fresh TOTP step login, got %d: %s", okLogin.Code, okLogin.Body.String())
	}
	replayLogin2 := doJSONReq(t, mux, http.MethodPost, "/auth/login", map[string]string{
		"username": "alice",
		"password": "password123",
		"totp":     freshLoginCode,
	}, nil)
	if replayLogin2.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 on second use of login TOTP code, got %d", replayLogin2.Code)
	}

	// Step 6: disable 2FA with remaining step (nowCounter - 1), then /auth/totp/setup works again!
	disableCode := hotp(rawKey, nowCounter-1)
	disRec := doJSONReq(t, mux, http.MethodPost, "/auth/totp/disable", map[string]string{"code": disableCode}, authHdr)
	if disRec.Code != http.StatusOK {
		t.Fatalf("expected 200 on totp/disable, got %d: %s", disRec.Code, disRec.Body.String())
	}
	setupAgain := doJSONReq(t, mux, http.MethodPost, "/auth/totp/setup", map[string]any{}, authHdr)
	if setupAgain.Code != http.StatusOK {
		t.Fatalf("expected 200 on totp/setup after disable, got %d: %s", setupAgain.Code, setupAgain.Body.String())
	}
}

// ── 2. Tenant Admin vs Platform Superadmin Isolation ─────────────────────────

func TestTenantAdminIsolationVsSuperadmin(t *testing.T) {
	t.Parallel()
	s, db, mux := newTestServer(t)

	superAdmin := db.addUser(user{ID: 1, Username: "superadmin", PasswordHash: "x", Role: "admin", Status: 1, TenantID: 0})
	platUser := db.addUser(user{ID: 2, Username: "platuser", PasswordHash: "x", Role: "user", Status: 1, TenantID: 0})
	t10Admin := db.addUser(user{ID: 3, Username: "t10_admin", PasswordHash: "x", Role: "admin", Status: 1, TenantID: 10})
	t10User := db.addUser(user{ID: 4, Username: "t10_user", PasswordHash: "x", Role: "user", Status: 1, TenantID: 10, TotpEnabled: true, TotpSecret: "JBSWY3DPEHPK3PXP"})
	t20User := db.addUser(user{ID: 5, Username: "t20_user", PasswordHash: "x", Role: "user", Status: 1, TenantID: 20, TotpEnabled: true, TotpSecret: "JBSWY3DPEHPK3PXP"})

	svcTok, err := s.signService("svc-users", nil)
	if err != nil {
		t.Fatalf("signService: %v", err)
	}
	t10AdminTok, _, _ := s.signUser(t10Admin, "access", accessTTL)
	superAdminTok, _, _ := s.signUser(superAdmin, "access", accessTTL)

	t10Hdr := map[string]string{
		"Authorization":   "Bearer " + svcTok,
		"X-PF-User-Token": t10AdminTok,
	}
	superHdr := map[string]string{
		"Authorization":   "Bearer " + svcTok,
		"X-PF-User-Token": superAdminTok,
	}

	// A. GET /internal/auth/users: Tenant 10 admin sees ONLY tenantId=10 users (never tenantId=0 or 20)
	listRec := doJSONReq(t, mux, http.MethodGet, "/internal/auth/users", nil, t10Hdr)
	if listRec.Code != http.StatusOK {
		t.Fatalf("expected 200 on tenant admin list users, got %d: %s", listRec.Code, listRec.Body.String())
	}
	var listOut struct {
		Items []userRow `json:"items"`
		Total int       `json:"total"`
	}
	if err := json.Unmarshal(listRec.Body.Bytes(), &listOut); err != nil {
		t.Fatalf("decode list: %v", err)
	}
	if listOut.Total != 2 || len(listOut.Items) != 2 {
		t.Fatalf("expected exactly 2 tenant-10 users, got total=%d items=%+v", listOut.Total, listOut.Items)
	}
	for _, item := range listOut.Items {
		if item.TenantId != 10 {
			t.Fatalf("tenant-10 admin leaked user from tenant %d: %+v", item.TenantId, item)
		}
	}

	// B. POST /internal/auth/users: Tenant 10 admin attempting tenantId=0 escalation is forced to tenantId=10
	createRec := doJSONReq(t, mux, http.MethodPost, "/internal/auth/users", map[string]any{
		"username": "escalate_attempt",
		"role":     "admin",
		"tenantId": 0,
	}, t10Hdr)
	if createRec.Code != http.StatusCreated {
		t.Fatalf("expected 201 on create user, got %d: %s", createRec.Code, createRec.Body.String())
	}
	var created struct {
		ID       int `json:"id"`
		TenantId int `json:"tenantId"`
	}
	_ = json.Unmarshal(createRec.Body.Bytes(), &created)
	if created.TenantId != 10 {
		t.Fatalf("expected forced tenantId=10, got %d", created.TenantId)
	}
	loadedCreated, _ := s.loadUser(context.Background(), "id", created.ID)
	if loadedCreated.TenantID != 10 {
		t.Fatalf("stored user tenant_id must be 10, got %d", loadedCreated.TenantID)
	}

	// C. PATCH /internal/auth/users/{id}: Tenant 10 admin blocked (403) on tenantId=0 & tenantId=20 & changing tenantId
	for _, targetID := range []int{superAdmin.ID, platUser.ID, t20User.ID} {
		rec := doJSONReq(t, mux, http.MethodPatch, "/internal/auth/users/"+strconv.Itoa(targetID), map[string]any{"status": 0}, t10Hdr)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("expected 403 mutating user %d from tenant 10 admin, got %d: %s", targetID, rec.Code, rec.Body.String())
		}
	}
	changeTenantRec := doJSONReq(t, mux, http.MethodPatch, "/internal/auth/users/"+strconv.Itoa(t10User.ID), map[string]any{"tenantId": 0}, t10Hdr)
	if changeTenantRec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 when tenant admin tries changing tenantId, got %d: %s", changeTenantRec.Code, changeTenantRec.Body.String())
	}
	sameTenantPatch := doJSONReq(t, mux, http.MethodPatch, "/internal/auth/users/"+strconv.Itoa(t10User.ID), map[string]any{"role": "admin"}, t10Hdr)
	if sameTenantPatch.Code != http.StatusOK {
		t.Fatalf("expected 200 updating own-tenant user role, got %d: %s", sameTenantPatch.Code, sameTenantPatch.Body.String())
	}

	// D. reset-password & reset-totp: Tenant 10 admin blocked (403) on tenantId=0 and tenantId=20, allowed on tenantId=10
	for _, targetID := range []int{platUser.ID, t20User.ID} {
		rp := doJSONReq(t, mux, http.MethodPost, fmt.Sprintf("/internal/auth/users/%d/reset-password", targetID), nil, t10Hdr)
		if rp.Code != http.StatusForbidden {
			t.Fatalf("expected 403 on cross-tenant reset-password (target=%d), got %d", targetID, rp.Code)
		}
		rt := doJSONReq(t, mux, http.MethodPost, fmt.Sprintf("/internal/auth/users/%d/reset-totp", targetID), nil, t10Hdr)
		if rt.Code != http.StatusForbidden {
			t.Fatalf("expected 403 on cross-tenant reset-totp (target=%d), got %d", targetID, rt.Code)
		}
	}
	if rpOwn := doJSONReq(t, mux, http.MethodPost, fmt.Sprintf("/internal/auth/users/%d/reset-password", t10User.ID), nil, t10Hdr); rpOwn.Code != http.StatusOK {
		t.Fatalf("expected 200 on own-tenant reset-password, got %d", rpOwn.Code)
	}
	if rtOwn := doJSONReq(t, mux, http.MethodPost, fmt.Sprintf("/internal/auth/users/%d/reset-totp", t10User.ID), nil, t10Hdr); rtOwn.Code != http.StatusOK {
		t.Fatalf("expected 200 on own-tenant reset-totp, got %d", rtOwn.Code)
	}

	// E. Cluster-wide /internal/auth/tenants & /internal/auth/apps require TenantId==0 superadmin (403 for tenant admin)
	for _, ep := range []struct{ method, path string }{
		{http.MethodGet, "/internal/auth/tenants"},
		{http.MethodPost, "/internal/auth/tenants"},
		{http.MethodPatch, "/internal/auth/tenants/10"},
		{http.MethodGet, "/internal/auth/apps"},
		{http.MethodPost, "/internal/auth/apps"},
		{http.MethodPatch, "/internal/auth/apps/demo"},
		{http.MethodPost, "/internal/auth/apps/demo/rotate"},
	} {
		rec := doJSONReq(t, mux, ep.method, ep.path, map[string]any{"name": "x", "appKey": "demo"}, t10Hdr)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("expected 403 for tenant admin on %s %s, got %d", ep.method, ep.path, rec.Code)
		}
	}

	// F. Platform Superadmin (tenantId=0) retains full cluster access
	if supTen := doJSONReq(t, mux, http.MethodGet, "/internal/auth/tenants", nil, superHdr); supTen.Code != http.StatusOK {
		t.Fatalf("expected 200 for superadmin on /internal/auth/tenants, got %d", supTen.Code)
	}
	if supApps := doJSONReq(t, mux, http.MethodGet, "/internal/auth/apps", nil, superHdr); supApps.Code != http.StatusOK {
		t.Fatalf("expected 200 for superadmin on /internal/auth/apps, got %d", supApps.Code)
	}
	supUsers := doJSONReq(t, mux, http.MethodGet, "/internal/auth/users", nil, superHdr)
	if supUsers.Code != http.StatusOK {
		t.Fatalf("expected 200 for superadmin on /internal/auth/users, got %d", supUsers.Code)
	}
	var supList struct {
		Total int `json:"total"`
	}
	_ = json.Unmarshal(supUsers.Body.Bytes(), &supList)
	if supList.Total != 6 {
		t.Fatalf("expected superadmin to see all 6 users, got %d", supList.Total)
	}
}

// ── 3. Disabled Tenant Enforcement ───────────────────────────────────────────

func TestDisabledTenantEnforcement(t *testing.T) {
	t.Parallel()
	s, db, mux := newTestServer(t)
	db.addTenant(10, "Acme Corp", 1)

	pwHash := mustHashPassword(t, "secret123")
	totpSec := newTOTPSecret()
	u := db.addUser(user{
		ID:           10,
		Username:     "acme_bob",
		PasswordHash: pwHash,
		Role:         "user",
		Status:       1,
		TenantID:     10,
		TotpSecret:   totpSec,
		TotpEnabled:  true,
	})
	_, _ = db.Exec(context.Background(),
		`INSERT INTO external_identities (provider, external_id, user_id, email) VALUES ($1,$2,$3,$4)`,
		"github", "gh_bob", u.ID, "bob@acme.test")

	rawTOTPKey, _ := b32.DecodeString(totpSec)
	step := uint64(time.Now().Unix() / 30)

	// While tenant 10 is active (status=1), login succeeds
	loginOK := doJSONReq(t, mux, http.MethodPost, "/auth/login", map[string]string{
		"username": "acme_bob",
		"password": "secret123",
		"totp":     hotp(rawTOTPKey, step-1),
	}, nil)
	if loginOK.Code != http.StatusOK {
		t.Fatalf("expected 200 login for active tenant, got %d: %s", loginOK.Code, loginOK.Body.String())
	}
	var pair tokenPair
	_ = json.Unmarshal(loginOK.Body.Bytes(), &pair)

	// Disable tenant 10 (status=0)
	db.setTenantStatus(10, 0)

	// 1) /auth/login rejected with 403 {"error": "tenant is disabled"}
	loginBlocked := doJSONReq(t, mux, http.MethodPost, "/auth/login", map[string]string{
		"username": "acme_bob",
		"password": "secret123",
		"totp":     hotp(rawTOTPKey, step),
	}, nil)
	if loginBlocked.Code != http.StatusForbidden || !strings.Contains(loginBlocked.Body.String(), "tenant is disabled") {
		t.Fatalf("expected 403 tenant is disabled on login, got %d: %s", loginBlocked.Code, loginBlocked.Body.String())
	}

	// 2) /auth/refresh rejected with 403 {"error": "tenant is disabled"}
	refreshBlocked := doJSONReq(t, mux, http.MethodPost, "/auth/refresh", map[string]string{
		"refreshToken": pair.RefreshToken,
	}, nil)
	if refreshBlocked.Code != http.StatusForbidden || !strings.Contains(refreshBlocked.Body.String(), "tenant is disabled") {
		t.Fatalf("expected 403 tenant is disabled on refresh, got %d: %s", refreshBlocked.Code, refreshBlocked.Body.String())
	}

	// 3) /auth/totp/verify rejected with 403 {"error": "tenant is disabled"}
	verifyBlocked := doJSONReq(t, mux, http.MethodPost, "/auth/totp/verify", map[string]string{
		"code": hotp(rawTOTPKey, step+1),
	}, map[string]string{"Authorization": "Bearer " + pair.AccessToken})
	if verifyBlocked.Code != http.StatusForbidden || !strings.Contains(verifyBlocked.Body.String(), "tenant is disabled") {
		t.Fatalf("expected 403 tenant is disabled on totp/verify, got %d: %s", verifyBlocked.Code, verifyBlocked.Body.String())
	}

	// 4) /internal/auth/external-login rejected with 403 {"error": "tenant is disabled"}
	svcTok, _ := s.signService("svc-oauth", nil)
	extBlocked := doJSONReq(t, mux, http.MethodPost, "/internal/auth/external-login", map[string]string{
		"Provider":   "github",
		"ExternalId": "gh_bob",
	}, map[string]string{"Authorization": "Bearer " + svcTok})
	if extBlocked.Code != http.StatusForbidden || !strings.Contains(extBlocked.Body.String(), "tenant is disabled") {
		t.Fatalf("expected 403 tenant is disabled on external-login, got %d: %s", extBlocked.Code, extBlocked.Body.String())
	}
}

// ── 4. Password Change Length, User-Wide Revocation & Same-Second Boundary ───

func TestPasswordChangeAndSameSecondRevocation(t *testing.T) {
	t.Parallel()
	s, db, mux := newTestServer(t)
	db.addUser(user{
		ID:           7,
		Username:     "charlie",
		PasswordHash: mustHashPassword(t, "oldPass123"),
		Role:         "user",
		Status:       1,
	})

	// Login to obtain initial access + refresh tokens
	login1 := doJSONReq(t, mux, http.MethodPost, "/auth/login", map[string]string{
		"username": "charlie",
		"password": "oldPass123",
	}, nil)
	if login1.Code != http.StatusOK {
		t.Fatalf("login1 failed: %d", login1.Code)
	}
	var pair1 tokenPair
	_ = json.Unmarshal(login1.Body.Bytes(), &pair1)

	// Also mint a second concurrent session token in the exact same Unix second
	uLoaded, _ := s.loadUser(context.Background(), "id", 7)
	otherAccess, _, _ := s.signUser(uLoaded, "access", accessTTL)

	// Short password (<8) rejected with 400 on POST /auth/password
	shortRec := doJSONReq(t, mux, http.MethodPost, "/auth/password", map[string]string{
		"oldPassword": "oldPass123",
		"newPassword": "short",
	}, map[string]string{"Authorization": "Bearer " + pair1.AccessToken})
	if shortRec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for short newPassword, got %d: %s", shortRec.Code, shortRec.Body.String())
	}

	// Valid password change in the SAME Unix second (no sleep!)
	chgRec := doJSONReq(t, mux, http.MethodPost, "/auth/password", map[string]string{
		"oldPassword": "oldPass123",
		"newPassword": "newSecurePass456",
	}, map[string]string{"Authorization": "Bearer " + pair1.AccessToken})
	if chgRec.Code != http.StatusOK {
		t.Fatalf("expected 200 on POST /auth/password, got %d: %s", chgRec.Code, chgRec.Body.String())
	}

	// Old access token, other session access token, AND 30-day refresh token MUST all be immediately invalid!
	if _, err := s.parse(pair1.AccessToken); err == nil {
		t.Fatal("expected pair1.AccessToken to be revoked after password change")
	}
	if _, err := s.parse(otherAccess); err == nil {
		t.Fatal("expected concurrent session access token (same-second) to be revoked after password change")
	}
	refRec := doJSONReq(t, mux, http.MethodPost, "/auth/refresh", map[string]string{
		"refreshToken": pair1.RefreshToken,
	}, nil)
	if refRec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 refreshing old refresh token after password change, got %d", refRec.Code)
	}

	// Immediately logging in with the new password in the SAME Unix second must issue valid tokens!
	login2 := doJSONReq(t, mux, http.MethodPost, "/auth/login", map[string]string{
		"username": "charlie",
		"password": "newSecurePass456",
	}, nil)
	if login2.Code != http.StatusOK {
		t.Fatalf("login2 failed: %d: %s", login2.Code, login2.Body.String())
	}
	var pair2 tokenPair
	_ = json.Unmarshal(login2.Body.Bytes(), &pair2)

	meRec := doJSONReq(t, mux, http.MethodGet, "/auth/me", nil, map[string]string{
		"Authorization": "Bearer " + pair2.AccessToken,
	})
	if meRec.Code != http.StatusOK {
		t.Fatalf("expected freshly minted post-revocation token to pass /auth/me in same second, got %d: %s", meRec.Code, meRec.Body.String())
	}
}

// ── 5. Username Validation & Seed Hardening ──────────────────────────────────

func TestUsernameValidationAndSeedAccounts(t *testing.T) {
	// Not parallel because we mutate process env vars via t.Setenv
	_, db, mux := newTestServer(t)
	t.Setenv("PF_SELF_REGISTER", "on")

	for _, bad := range []string{"ab", "svc-billing", "SVC-fake", "system:root", "bad space", "invalid@name", strings.Repeat("a", 33)} {
		rec := doJSONReq(t, mux, http.MethodPost, "/auth/register", map[string]string{
			"Username": bad,
			"Password": "validPassword123",
		}, map[string]string{"X-Forwarded-For": "198.51.100.10"})
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("expected 400 for invalid username %q, got %d: %s", bad, rec.Code, rec.Body.String())
		}
	}

	goodRec := doJSONReq(t, mux, http.MethodPost, "/auth/register", map[string]string{
		"Username": "valid.user_01-ok",
		"Password": "validPassword123",
	}, map[string]string{"X-Forwarded-For": "198.51.100.10"})
	if goodRec.Code != http.StatusOK {
		t.Fatalf("expected 200 for valid username, got %d: %s", goodRec.Code, goodRec.Body.String())
	}

	// Seed accounts: production mode skips alice & uses random 20-char password when PF_ADMIN_INITIAL_PASSWORD is empty
	prodDB := newMockAuthDB()
	t.Setenv("PF_ENV", "production")
	t.Setenv("PF_ADMIN_INITIAL_PASSWORD", "")
	if err := seedInitialUsers(context.Background(), prodDB); err != nil {
		t.Fatalf("seedInitialUsers prod: %v", err)
	}
	if len(prodDB.users) != 1 {
		t.Fatalf("expected only admin seeded in production, got %d users", len(prodDB.users))
	}
	adminProd := prodDB.users[1]
	if bcrypt.CompareHashAndPassword([]byte(adminProd.PasswordHash), []byte("admin123")) == nil {
		t.Fatal("production admin must NOT use default admin123 password")
	}
	_ = db

	// Seed accounts: PF_ADMIN_INITIAL_PASSWORD override + PF_SEED_DEMO_USERS=off
	customDB := newMockAuthDB()
	t.Setenv("PF_ENV", "")
	t.Setenv("PF_SEED_DEMO_USERS", "off")
	t.Setenv("PF_ADMIN_INITIAL_PASSWORD", "MyOverrideAdminPass99!")
	if err := seedInitialUsers(context.Background(), customDB); err != nil {
		t.Fatalf("seedInitialUsers custom: %v", err)
	}
	if len(customDB.users) != 1 {
		t.Fatalf("expected demo user skipped when PF_SEED_DEMO_USERS=off, got %d users", len(customDB.users))
	}
	if bcrypt.CompareHashAndPassword([]byte(customDB.users[1].PasswordHash), []byte("MyOverrideAdminPass99!")) != nil {
		t.Fatal("expected PF_ADMIN_INITIAL_PASSWORD override to be set on admin")
	}
}

// ── 6. Anti-Spoofing Rate Limit Client IP ────────────────────────────────────

func TestClientIPTakesLastXFFHop(t *testing.T) {
	t.Parallel()

	r1 := httptest.NewRequest(http.MethodPost, "/auth/register", nil)
	r1.RemoteAddr = "172.18.0.5:54321"
	r1.Header.Set("X-Forwarded-For", "1.2.3.4, 10.9.8.7, 203.0.113.88")
	if got := clientIP(r1); got != "203.0.113.88" {
		t.Fatalf("expected last XFF hop 203.0.113.88, got %q", got)
	}

	// Multiple X-Forwarded-For headers + trailing comma/spaces
	r2 := httptest.NewRequest(http.MethodPost, "/auth/register", nil)
	r2.RemoteAddr = "172.18.0.5:54321"
	r2.Header.Add("X-Forwarded-For", "6.6.6.6")
	r2.Header.Add("X-Forwarded-For", "9.9.9.9, 198.51.100.77, ")
	if got := clientIP(r2); got != "198.51.100.77" {
		t.Fatalf("expected last non-empty XFF hop 198.51.100.77, got %q", got)
	}

	// Fallback to X-Real-IP and RemoteAddr
	r3 := httptest.NewRequest(http.MethodPost, "/auth/register", nil)
	r3.RemoteAddr = "172.18.0.5:54321"
	r3.Header.Set("X-Real-IP", "192.0.2.55")
	if got := clientIP(r3); got != "192.0.2.55" {
		t.Fatalf("expected X-Real-IP 192.0.2.55, got %q", got)
	}

	r4 := httptest.NewRequest(http.MethodPost, "/auth/register", nil)
	r4.RemoteAddr = "192.0.2.99:12345"
	if got := clientIP(r4); got != "192.0.2.99" {
		t.Fatalf("expected RemoteAddr host 192.0.2.99, got %q", got)
	}
}

// ── 7. Key Rotation Fallback in s.parse() & /auth/refresh ────────────────────

func TestParseAndRefreshFallbackToRotatedJWKSExtraKey(t *testing.T) {
	// Uses t.Setenv("JWT_EXTRA_PUB_DIR", ...) -> non-parallel
	oldKey := mustGenRSAKey(t)
	newKey := mustGenRSAKey(t)
	rogueKey := mustGenRSAKey(t)

	extraDir := t.TempDir()
	t.Setenv("JWT_EXTRA_PUB_DIR", extraDir)

	db := newMockAuthDB()
	u := db.addUser(user{
		ID:       42,
		Username: "rot_user",
		Role:     "user",
		Status:   1,
	})

	// Server initially signs 30-day refresh token with oldKey
	sOld := &server{
		db:      db,
		key:     oldKey,
		revoked: map[string]time.Time{},
	}
	oldRefreshTok, _, err := sOld.signUser(u, "refresh", refreshTTL)
	if err != nil {
		t.Fatalf("signUser with oldKey: %v", err)
	}

	// Write oldKey public PEM into jwks-extra/<kid>.pub (as `pctl rotate-keys` does)
	pubDER, err := x509.MarshalPKIXPublicKey(&oldKey.PublicKey)
	if err != nil {
		t.Fatalf("marshal pubkey: %v", err)
	}
	pubPEM := pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: pubDER})
	oldKID := keyIDOf(&oldKey.PublicKey)
	if err := os.WriteFile(filepath.Join(extraDir, oldKID+".pub"), pubPEM, 0o644); err != nil {
		t.Fatalf("write rotated pub: %v", err)
	}

	// Rotated server runs with newKey
	sNew := &server{
		db:        db,
		key:       newKey,
		extraPubs: loadExtraPubKeys(extraDir),
		revoked:   map[string]time.Time{},
		userKill:  map[int]time.Time{},
	}

	// 1) sNew.parse() verifies oldRefreshTok via jwks-extra/*.pub fallback
	claims, err := sNew.parse(oldRefreshTok)
	if err != nil {
		t.Fatalf("expected sNew.parse() to verify token signed by rotated key, got err: %v", err)
	}
	if claims.UserId != 42 || claims.TokenType != "refresh" {
		t.Fatalf("unexpected claims: %+v", claims)
	}

	// 2) Token signed by unknown rogueKey is still rejected
	sRogue := &server{key: rogueKey}
	rogueTok, _, _ := sRogue.signUser(u, "refresh", refreshTTL)
	if _, err := sNew.parse(rogueTok); err == nil {
		t.Fatal("expected token signed by untrusted rogueKey to fail sNew.parse()")
	}

	// 3) End-to-end POST /auth/refresh rotates oldRefreshTok into newKey-signed pair
	mux := sNew.routes()
	refRec := doJSONReq(t, mux, http.MethodPost, "/auth/refresh", map[string]string{
		"refreshToken": oldRefreshTok,
	}, nil)
	if refRec.Code != http.StatusOK {
		t.Fatalf("expected 200 refreshing rotated-key token, got %d: %s", refRec.Code, refRec.Body.String())
	}
	// Replay of rotated oldRefreshTok must fail because sNew.revoke(c) marked it revoked
	refReplay := doJSONReq(t, mux, http.MethodPost, "/auth/refresh", map[string]string{
		"refreshToken": oldRefreshTok,
	}, nil)
	if refReplay.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 replaying consumed rotated refresh token, got %d", refReplay.Code)
	}
}

// ── 8. GET /auth/identities Direct Access & Service OBO Verification ─────────

func TestGetIdentitiesDirectAndOBO(t *testing.T) {
	t.Parallel()
	s, db, mux := newTestServer(t)

	uEmpty := db.addUser(user{ID: 100, Username: "no_wallets", Role: "user", Status: 1, TenantID: 5})
	uBound := db.addUser(user{ID: 101, Username: "web3_alice", Role: "user", Status: 1, TenantID: 10})

	svcOAuthTok, _ := s.signService("svc-oauth", nil)
	boundAccessTok, _, _ := s.signUser(uBound, "access", accessTTL)
	boundRefreshTok, _, _ := s.signUser(uBound, "refresh", refreshTTL)
	emptyAccessTok, _, _ := s.signUser(uEmpty, "access", accessTTL)

	// Bind two external identities (EVM wallet + GitHub OAuth) to uBound
	for _, b := range []map[string]string{
		{"Provider": "evm", "ExternalId": "0x71c7656ec7ab88b098defb751b7401b5f6d8976f", "Email": ""},
		{"Provider": "github", "ExternalId": "gh_998877", "Email": "Alice@Example.com"},
	} {
		rec := doJSONReq(t, mux, http.MethodPost, "/internal/auth/bind-external", b, map[string]string{
			"Authorization":   "Bearer " + svcOAuthTok,
			"X-PF-User-Token": boundAccessTok,
		})
		if rec.Code != http.StatusOK {
			t.Fatalf("bind-external failed: %d: %s", rec.Code, rec.Body.String())
		}
	}

	// 1) Unauthenticated & refresh token rejected (401)
	if r := doJSONReq(t, mux, http.MethodGet, "/auth/identities", nil, nil); r.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 without token, got %d", r.Code)
	}
	if r := doJSONReq(t, mux, http.MethodGet, "/auth/identities", nil, map[string]string{
		"Authorization": "Bearer " + boundRefreshTok,
	}); r.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 with refresh token, got %d", r.Code)
	}

	// 2) User with zero external identities returns `"identities": []`
	emptyRec := doJSONReq(t, mux, http.MethodGet, "/auth/identities", nil, map[string]string{
		"Authorization": "Bearer " + emptyAccessTok,
	})
	if emptyRec.Code != http.StatusOK {
		t.Fatalf("expected 200 for empty identities, got %d: %s", emptyRec.Code, emptyRec.Body.String())
	}
	if !strings.Contains(emptyRec.Body.String(), `"identities":[]`) {
		t.Fatalf("expected non-null empty array [], got: %s", emptyRec.Body.String())
	}

	// 3) Direct user access Bearer token returns verified identities
	directRec := doJSONReq(t, mux, http.MethodGet, "/auth/identities", nil, map[string]string{
		"Authorization": "Bearer " + boundAccessTok,
	})
	if directRec.Code != http.StatusOK {
		t.Fatalf("expected 200 for direct access token, got %d: %s", directRec.Code, directRec.Body.String())
	}
	var outDirect struct {
		UserID     int                `json:"userId"`
		TenantID   int                `json:"tenantId"`
		Identities []boundIdentityRow `json:"identities"`
	}
	if err := json.Unmarshal(directRec.Body.Bytes(), &outDirect); err != nil {
		t.Fatalf("decode direct identities: %v", err)
	}
	if outDirect.UserID != 101 || outDirect.TenantID != 10 || len(outDirect.Identities) != 2 {
		t.Fatalf("unexpected direct response: %+v", outDirect)
	}
	if outDirect.Identities[0].Provider != "evm" || outDirect.Identities[0].ExternalID != "0x71c7656ec7ab88b098defb751b7401b5f6d8976f" {
		t.Fatalf("unexpected first identity: %+v", outDirect.Identities[0])
	}
	if outDirect.Identities[1].Provider != "github" || outDirect.Identities[1].Email != "alice@example.com" {
		t.Fatalf("unexpected second identity: %+v", outDirect.Identities[1])
	}

	// 4) Internal plugin (svc-nftmail / svc-dex) service Bearer token + X-PF-User-Token OBO
	pluginSvcTok, err := s.signService("svc-nftmail", []string{"svc-chain:read"})
	if err != nil {
		t.Fatalf("signService svc-nftmail: %v", err)
	}
	// Missing X-PF-User-Token -> 401
	if noOBO := doJSONReq(t, mux, http.MethodGet, "/auth/identities", nil, map[string]string{
		"Authorization": "Bearer " + pluginSvcTok,
	}); noOBO.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for service token without X-PF-User-Token, got %d", noOBO.Code)
	}
	// Non-access (refresh) token in X-PF-User-Token -> 401
	if badOBO := doJSONReq(t, mux, http.MethodGet, "/auth/identities", nil, map[string]string{
		"Authorization":   "Bearer " + pluginSvcTok,
		"X-PF-User-Token": boundRefreshTok,
	}); badOBO.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for refresh token in X-PF-User-Token, got %d", badOBO.Code)
	}
	// Valid service token + valid user access token in X-PF-User-Token -> 200 OK!
	oboRec := doJSONReq(t, mux, http.MethodGet, "/auth/identities", nil, map[string]string{
		"Authorization":   "Bearer " + pluginSvcTok,
		"X-PF-User-Token": boundAccessTok,
	})
	if oboRec.Code != http.StatusOK {
		t.Fatalf("expected 200 for svc-nftmail OBO /auth/identities, got %d: %s", oboRec.Code, oboRec.Body.String())
	}
	var outOBO struct {
		UserID     int                `json:"userId"`
		TenantID   int                `json:"tenantId"`
		Identities []boundIdentityRow `json:"identities"`
	}
	_ = json.Unmarshal(oboRec.Body.Bytes(), &outOBO)
	if outOBO.UserID != 101 || outOBO.TenantID != 10 || len(outOBO.Identities) != 2 {
		t.Fatalf("unexpected OBO response: %+v", outOBO)
	}
}

func TestExternalUserLongUsernameDeterministicCollisionFree(t *testing.T) {
	t.Parallel()
	s, db, mux := newTestServer(t)
	svcTok, err := s.signService("svc-oauth", nil)
	if err != nil {
		t.Fatalf("signService: %v", err)
	}
	hdr := map[string]string{"Authorization": "Bearer " + svcTok}

	sharedPrefix := strings.Repeat("org-saml-subject-", 4) // 68 chars > 60
	extA := sharedPrefix + "alice"
	extB := sharedPrefix + "bob"

	recA := doJSONReq(t, mux, http.MethodPost, "/internal/auth/external-login", map[string]string{
		"Provider":   "oidc",
		"ExternalId": extA,
	}, hdr)
	if recA.Code != http.StatusOK {
		t.Fatalf("external-login A failed: %d %s", recA.Code, recA.Body.String())
	}
	recB := doJSONReq(t, mux, http.MethodPost, "/internal/auth/external-login", map[string]string{
		"Provider":   "oidc",
		"ExternalId": extB,
	}, hdr)
	if recB.Code != http.StatusOK {
		t.Fatalf("external-login B failed: %d %s", recB.Code, recB.Body.String())
	}

	if len(db.users) != 2 {
		t.Fatalf("expected 2 distinct provisioned users for >60-char colliding prefixes, got %d", len(db.users))
	}
	u1, u2 := db.users[1], db.users[2]
	if len(u1.Username) != 60 || len(u2.Username) != 60 || u1.Username == u2.Username {
		t.Fatalf("expected distinct 60-char deterministic usernames, got %q (%d) and %q (%d)",
			u1.Username, len(u1.Username), u2.Username, len(u2.Username))
	}
}
