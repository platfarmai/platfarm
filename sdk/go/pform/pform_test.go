package pform

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"testing/fstest"
	"time"

	"gorm.io/gorm"
)

type testProduct struct {
	ID        string    `gorm:"primaryKey;size:36" json:"id"`
	Name      string    `gorm:"size:128;not null" json:"name"`
	Category  string    `gorm:"size:32;not null" json:"category"`
	Status    string    `gorm:"size:24;not null;default:DRAFT" json:"status"`
	MinAmount int64     `gorm:"not null;default:0" json:"min_amount"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

type testAuditLog struct {
	ID     uint   `gorm:"primaryKey;autoIncrement"`
	Actor  string `gorm:"size:64;not null"`
	Action string `gorm:"size:64;not null"`
}

func TestOpen_InMemoryAndFileSQLitePragmas(t *testing.T) {
	// 1. Empty / :memory: fallback
	memDB, err := Open("")
	if err != nil {
		t.Fatalf("Open empty DSN failed: %v", err)
	}
	var busyTimeout int
	if err := memDB.Raw("PRAGMA busy_timeout;").Scan(&busyTimeout).Error; err != nil {
		t.Fatalf("query busy_timeout: %v", err)
	}
	if busyTimeout != 5000 {
		t.Fatalf("want busy_timeout=5000, got %d", busyTimeout)
	}

	// 2. sqlite:// nested path auto-creates parent directories + enables WAL mode
	nestedPath := filepath.Join(t.TempDir(), "deep", "nested", "wealth.db")
	fileDB, err := Open("sqlite://" + filepath.ToSlash(nestedPath))
	if err != nil {
		t.Fatalf("Open sqlite:// file DSN failed: %v", err)
	}
	sqlDB, err := fileDB.DB()
	if err != nil {
		t.Fatalf("get sql.DB: %v", err)
	}
	defer sqlDB.Close()

	if _, statErr := os.Stat(nestedPath); statErr != nil {
		t.Fatalf("expected sqlite file at %s: %v", nestedPath, statErr)
	}

	var journalMode string
	if err := fileDB.Raw("PRAGMA journal_mode;").Scan(&journalMode).Error; err != nil {
		t.Fatalf("query journal_mode: %v", err)
	}
	if journalMode != "wal" {
		t.Fatalf("want journal_mode=wal, got %q", journalMode)
	}

	var fileBusy int
	if err := fileDB.Raw("PRAGMA busy_timeout;").Scan(&fileBusy).Error; err != nil {
		t.Fatalf("query file busy_timeout: %v", err)
	}
	if fileBusy != 5000 {
		t.Fatalf("want file busy_timeout=5000, got %d", fileBusy)
	}
}

func TestAutoMigrate_AndTablePrefix(t *testing.T) {
	t.Setenv("PF_TABLE_PREFIX", "wc_")

	db, err := Open(":memory:")
	if err != nil {
		t.Fatalf("Open(:memory:): %v", err)
	}
	if err := AutoMigrate(db, &testProduct{}, &testAuditLog{}); err != nil {
		t.Fatalf("AutoMigrate: %v", err)
	}

	if !db.Migrator().HasTable("wc_test_products") {
		t.Fatalf("expected prefixed table wc_test_products to exist")
	}
	if !db.Migrator().HasTable("wc_test_audit_logs") {
		t.Fatalf("expected prefixed table wc_test_audit_logs to exist")
	}
	if got := TableName("custom"); got != "wc_custom" {
		t.Fatalf("TableName: want wc_custom, got %q", got)
	}

	ctx := context.Background()
	repo := NewRepo[testProduct](db)
	if err := repo.Create(ctx, &testProduct{
		ID:       "prod-001",
		Name:     "个人养老金储蓄A",
		Category: "DEPOSIT",
		Status:   "ONLINE",
	}); err != nil {
		t.Fatalf("Create with prefixed table: %v", err)
	}

	var rawCount int64
	if err := db.Raw("SELECT COUNT(1) FROM wc_test_products WHERE id = ?", "prod-001").Scan(&rawCount).Error; err != nil {
		t.Fatalf("verify row in wc_test_products: %v", err)
	}
	if rawCount != 1 {
		t.Fatalf("want 1 row in wc_test_products, got %d", rawCount)
	}
}

func TestMigrateSQL_LexicalOrderIdempotencyAndMultiStatements(t *testing.T) {
	db, err := Open(":memory:")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	sqlFS := fstest.MapFS{
		"migrations/002_seed_notes.sql": &fstest.MapFile{
			Data: []byte(`
				-- Second migration with semicolons inside string literals!
				INSERT INTO release_notes (code, summary) VALUES ('v1', 'Initial; stable; ready');
				INSERT INTO release_notes (code, summary) VALUES ('v2', 'Added O''Reilly & friends; fast');
			`),
		},
		"migrations/001_create_notes.sql": &fstest.MapFile{
			Data: []byte(`
				/* Create table + index in one migration file */
				CREATE TABLE release_notes (
					id INTEGER PRIMARY KEY AUTOINCREMENT,
					code TEXT NOT NULL UNIQUE,
					summary TEXT NOT NULL
				);
				CREATE INDEX idx_release_notes_code ON release_notes (code);
			`),
		},
	}

	// First run: executes 001 then 002
	if err := MigrateSQL(db, sqlFS, "migrations"); err != nil {
		t.Fatalf("first MigrateSQL failed: %v", err)
	}

	// Second run: idempotent, skips already applied versions
	if err := MigrateSQL(db, sqlFS, "migrations"); err != nil {
		t.Fatalf("second MigrateSQL failed: %v", err)
	}

	type migRow struct {
		Version int
		Name    string
	}
	var applied []migRow
	if err := db.Raw("SELECT version, name FROM schema_migrations ORDER BY version ASC").Scan(&applied).Error; err != nil {
		t.Fatalf("query schema_migrations: %v", err)
	}
	if len(applied) != 2 {
		t.Fatalf("want 2 applied migrations, got %d: %+v", len(applied), applied)
	}
	if applied[0].Version != 1 || applied[0].Name != "001_create_notes.sql" {
		t.Fatalf("unexpected first migration record: %+v", applied[0])
	}
	if applied[1].Version != 2 || applied[1].Name != "002_seed_notes.sql" {
		t.Fatalf("unexpected second migration record: %+v", applied[1])
	}

	var summary string
	if err := db.Raw("SELECT summary FROM release_notes WHERE code = ?", "v1").Scan(&summary).Error; err != nil {
		t.Fatalf("query seeded note: %v", err)
	}
	if summary != "Initial; stable; ready" {
		t.Fatalf("semicolon string literal corrupted: %q", summary)
	}
}

func TestRepo_CRUD_Paginate_AndTransaction(t *testing.T) {
	db, err := Open(":memory:")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if err := AutoMigrate(db, &testProduct{}, &testAuditLog{}); err != nil {
		t.Fatalf("AutoMigrate: %v", err)
	}

	ctx := context.Background()
	prodRepo := NewRepo[testProduct](db)
	logRepo := NewRepo[testAuditLog](db)

	// Empty pagination returns non-nil empty slice and LastPage = 1
	emptyPage, err := prodRepo.Paginate(ctx, 1, 10)
	if err != nil {
		t.Fatalf("empty Paginate: %v", err)
	}
	if emptyPage.Data == nil || len(emptyPage.Data) != 0 || emptyPage.Total != 0 || emptyPage.LastPage != 1 {
		t.Fatalf("unexpected emptyPage: %+v", emptyPage)
	}

	// Create 23 products
	for i := 1; i <= 23; i++ {
		cat := "FUND"
		if i%2 == 0 {
			cat = "INSURANCE"
		}
		p := &testProduct{
			ID:        "prod-" + string(rune('A'+(i-1)%26)) + "-" + time.Duration(i).String(),
			Name:      "Product",
			Category:  cat,
			Status:    "ONLINE",
			MinAmount: int64(i * 100),
		}
		if err := prodRepo.Create(ctx, p); err != nil {
			t.Fatalf("Create #%d: %v", i, err)
		}
	}

	// Create a deterministic target record
	target := &testProduct{
		ID:        "prod-target-99",
		Name:      "Target Wealth Fund",
		Category:  "FUND",
		Status:    "DRAFT",
		MinAmount: 1000,
	}
	if err := prodRepo.Create(ctx, target); err != nil {
		t.Fatalf("Create target: %v", err)
	}

	// Find by string primary key (verifies non-numeric PK safety!)
	found, err := prodRepo.Find(ctx, "prod-target-99")
	if err != nil {
		t.Fatalf("Find string PK: %v", err)
	}
	if found.Name != "Target Wealth Fund" {
		t.Fatalf("Find mismatch: %+v", found)
	}

	// FirstWhere
	byStatus, err := prodRepo.FirstWhere(ctx, "status = ? AND category = ?", "DRAFT", "FUND")
	if err != nil {
		t.Fatalf("FirstWhere: %v", err)
	}
	if byStatus.ID != "prod-target-99" {
		t.Fatalf("FirstWhere got %q", byStatus.ID)
	}

	// Updates
	if err := prodRepo.Updates(ctx, "prod-target-99", map[string]any{
		"status":     "ONLINE",
		"min_amount": 5000,
	}); err != nil {
		t.Fatalf("Updates: %v", err)
	}
	updated, err := prodRepo.Find(ctx, "prod-target-99")
	if err != nil || updated.Status != "ONLINE" || updated.MinAmount != 5000 {
		t.Fatalf("after Updates: err=%v entity=%+v", err, updated)
	}

	// Save
	updated.Name = "Target Wealth Fund V2"
	if err := prodRepo.Save(ctx, updated); err != nil {
		t.Fatalf("Save: %v", err)
	}

	// All with scope
	funds, err := prodRepo.All(ctx, func(q *gorm.DB) *gorm.DB {
		return q.Where("category = ?", "FUND").Order("min_amount ASC")
	})
	if err != nil {
		t.Fatalf("All: %v", err)
	}
	if len(funds) != 13 { // 12 odd (1..23) + 1 target = 13
		t.Fatalf("want 13 FUND items, got %d", len(funds))
	}

	// Paginate DESC regression: stripping ORDER BY during COUNT(*) must NOT mutate Find's ORDER BY
	page1Desc, err := prodRepo.Paginate(ctx, 1, 5, func(q *gorm.DB) *gorm.DB {
		return q.Order("min_amount DESC")
	})
	if err != nil {
		t.Fatalf("Paginate page 1 DESC: %v", err)
	}
	if len(page1Desc.Data) != 5 || page1Desc.Data[0].MinAmount != 5000 || page1Desc.Data[1].MinAmount != 2300 {
		t.Fatalf("Paginate DESC order lost after countStripped: got %+v", page1Desc.Data)
	}

	// Multi-column Distinct Count & Exists short-circuit
	distCnt, err := prodRepo.Count(ctx, func(q *gorm.DB) *gorm.DB {
		return q.Distinct("category", "status").Order("category DESC")
	})
	if err != nil || distCnt != 2 {
		t.Fatalf("expected multi-column Distinct Count=2, got %d err=%v", distCnt, err)
	}
	existsHit, err := prodRepo.Exists(ctx, "id = ?", "prod-target-99")
	if err != nil || !existsHit {
		t.Fatalf("expected Exists=true for prod-target-99, got %v err=%v", existsHit, err)
	}
	existsMiss, err := prodRepo.Exists(ctx, "id = ?", "non-existent")
	if err != nil || existsMiss {
		t.Fatalf("expected Exists=false for non-existent, got %v err=%v", existsMiss, err)
	}

	// Paginate (total 24 items, perPage 10 -> LastPage 3, page 3 has 4 items)
	page3, err := prodRepo.Paginate(ctx, 3, 10, func(q *gorm.DB) *gorm.DB {
		return q.Order("min_amount ASC")
	})
	if err != nil {
		t.Fatalf("Paginate page 3: %v", err)
	}
	if page3.Total != 24 || page3.CurrentPage != 3 || page3.PerPage != 10 || page3.LastPage != 3 || len(page3.Data) != 4 {
		t.Fatalf("unexpected page3 metadata: total=%d cur=%d per=%d last=%d len=%d",
			page3.Total, page3.CurrentPage, page3.PerPage, page3.LastPage, len(page3.Data))
	}

	// Paginate default perPage (<= 0 -> 20) and max cap (> 500 -> 500)
	defPage, err := prodRepo.Paginate(ctx, 1, 0)
	if err != nil || defPage.PerPage != 20 {
		t.Fatalf("expected default PerPage=20 when <=0, got %+v err=%v", defPage, err)
	}
	capPage, err := prodRepo.Paginate(ctx, 1, 9999)
	if err != nil || capPage.PerPage != 500 {
		t.Fatalf("expected capped PerPage=500 when >500, got %+v err=%v", capPage, err)
	}

	// Delete & IsNotFound
	if err := prodRepo.Delete(ctx, "prod-target-99"); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	_, err = prodRepo.Find(ctx, "prod-target-99")
	if !IsNotFound(err) {
		t.Fatalf("expected ErrNotFound after Delete, got %v", err)
	}

	// Transaction commit
	err = Transaction(ctx, db, func(tx *gorm.DB) error {
		return logRepo.WithTx(tx).Create(ctx, &testAuditLog{Actor: "admin", Action: "APPROVE"})
	})
	if err != nil {
		t.Fatalf("Transaction commit failed: %v", err)
	}

	// Transaction rollback on error
	boom := errors.New("simulated failure")
	err = Transaction(ctx, db, func(tx *gorm.DB) error {
		if cErr := logRepo.WithTx(tx).Create(ctx, &testAuditLog{Actor: "admin", Action: "SHOULD_ROLLBACK"}); cErr != nil {
			return cErr
		}
		return boom
	})
	if !errors.Is(err, boom) {
		t.Fatalf("expected boom error, got %v", err)
	}

	logs, err := logRepo.All(ctx)
	if err != nil {
		t.Fatalf("logRepo.All: %v", err)
	}
	if len(logs) != 1 || logs[0].Action != "APPROVE" {
		t.Fatalf("rollback failed, got logs: %+v", logs)
	}
}

func TestOpenFileSQLiteRespectsPoolEnvDefaults(t *testing.T) {
	t.Setenv("PF_DB_MAX_OPEN_CONNS", "12")
	t.Setenv("PF_DB_MAX_IDLE_CONNS", "4")

	dbPath := filepath.Join(t.TempDir(), "pool.db")
	db, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open(%q): %v", dbPath, err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatalf("db.DB(): %v", err)
	}
	defer sqlDB.Close()

	if got := sqlDB.Stats().MaxOpenConnections; got != 12 {
		t.Fatalf("expected MaxOpenConnections=12 from PF_DB_MAX_OPEN_CONNS, got %d", got)
	}
}

func TestMigrateSQL_PostgresDDLAutoAdaptsOnSQLiteAndEnvDSN(t *testing.T) {
	t.Setenv("CUSTOM_SVC_DB_URL", "")
	t.Setenv("PF_SHARED_DATABASE_URL", "")
	t.Setenv("PF_DB_SCHEMA", "")
	t.Setenv("DATABASE_URL", "postgres://u:p@db:5432/pf_test")
	if got := EnvDSN("CUSTOM_SVC_DB_URL"); got != "postgres://u:p@db:5432/pf_test" {
		t.Fatalf("expected fallback to DATABASE_URL, got %q", got)
	}

	// Single-DB multi-schema derivation via PF_SHARED_DATABASE_URL + PF_DB_SCHEMA
	t.Setenv("PF_SHARED_DATABASE_URL", "postgres://platfarm:pwd@postgres:5432/platfarm?sslmode=disable")
	t.Setenv("PF_DB_SCHEMA", "svc_oauth")
	gotSchemaDSN := EnvDSN("CUSTOM_SVC_DB_URL")
	if gotSchemaDSN != "postgres://platfarm:pwd@postgres:5432/platfarm?search_path=svc_oauth&sslmode=disable" {
		t.Fatalf("unexpected schema DSN: %q", gotSchemaDSN)
	}
	sp, boot := extractPostgresSearchPath(gotSchemaDSN)
	if sp != "svc_oauth" || boot != "postgres://platfarm:pwd@postgres:5432/platfarm?sslmode=disable" {
		t.Fatalf("unexpected extractPostgresSearchPath: sp=%q boot=%q", sp, boot)
	}

	kwDSN := AppendSearchPath("host=postgres user=platfarm dbname=platfarm sslmode=disable", "svc_billing")
	kwSP, kwBoot := extractPostgresSearchPath(kwDSN)
	if kwSP != "svc_billing" || kwBoot != "host=postgres user=platfarm dbname=platfarm sslmode=disable" {
		t.Fatalf("unexpected keyword DSN extractPostgresSearchPath: sp=%q boot=%q", kwSP, kwBoot)
	}

	// Explicit dedicated DB override MUST win without forcing PF_DB_SCHEMA onto the dedicated DB
	t.Setenv("CUSTOM_SVC_DB_URL", "postgres://platfarm:pwd@dedicated:5432/pf_dedicated")
	if gotOverride := EnvDSN("CUSTOM_SVC_DB_URL"); gotOverride != "postgres://platfarm:pwd@dedicated:5432/pf_dedicated" {
		t.Fatalf("explicit override should win untouched, got %q", gotOverride)
	}

	db, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	pgMigrations := fstest.MapFS{
		"migrations/001_init.sql": &fstest.MapFile{
			Data: []byte(`
				CREATE TABLE orders (
					id BIGSERIAL PRIMARY KEY,
					meta JSONB NOT NULL DEFAULT '{}',
					created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
				);
			`),
		},
	}
	if err := MigrateSQL(db, pgMigrations, "migrations"); err != nil {
		t.Fatalf("MigrateSQL with PostgreSQL DDL on SQLite failed: %v", err)
	}
	if err := db.Exec(`INSERT INTO orders (meta) VALUES ('{"ok":true}')`).Error; err != nil {
		t.Fatalf("insert into adapted table failed: %v", err)
	}
	var id int64
	if err := db.Raw(`SELECT id FROM orders LIMIT 1`).Scan(&id).Error; err != nil || id != 1 {
		t.Fatalf("expected auto-increment id=1, got id=%d err=%v", id, err)
	}
}
