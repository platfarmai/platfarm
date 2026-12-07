// specs/015 迁移规范：migrations/NNN_name.sql，启动时经 pform.MigrateSQL 按序自应用（append-only）。
package main

import (
	"embed"
	"io/fs"
	"strings"
	"time"

	"github.com/platfarmai/sdk/go/pform"
	"gorm.io/gorm"
)

//go:embed migrations/*.sql
var migrationsFS embed.FS

type Wallet struct {
	TenantID    int       `gorm:"column:tenant_id;primaryKey;autoIncrement:false" json:"tenantId"`
	Balance     int64     `gorm:"column:balance;not null;default:0" json:"balance"`
	HeldBalance int64     `gorm:"column:held_balance;not null;default:0" json:"heldBalance"`
	UpdatedAt   time.Time `gorm:"column:updated_at;autoUpdateTime" json:"updatedAt"`
}

func (Wallet) TableName() string { return pform.TableName("wallets") }

type WalletHold struct {
	ID                  int64      `gorm:"column:id;primaryKey;autoIncrement" json:"id"`
	HoldNo              string     `gorm:"column:hold_no;not null;uniqueIndex" json:"holdNo"`
	TenantID            int        `gorm:"column:tenant_id;not null" json:"tenantId"`
	IdempotencyKey      string     `gorm:"column:idempotency_key;not null" json:"idempotencyKey"`
	Amount              int64      `gorm:"column:amount;not null" json:"amount"`
	CapturedAmount      int64      `gorm:"column:captured_amount;not null;default:0" json:"capturedAmount"`
	ReleasedAmount      int64      `gorm:"column:released_amount;not null;default:0" json:"releasedAmount"`
	Status              string     `gorm:"column:status;not null;default:'held'" json:"status"`
	OnExpire            string     `gorm:"column:on_expire;not null;default:'release'" json:"onExpire"`
	AllowPartialCapture bool       `gorm:"column:allow_partial_capture;not null" json:"allowPartialCapture"`
	TargetTenantID      int        `gorm:"column:target_tenant_id;not null;default:0" json:"targetTenantId"`
	ExpiresAt           *time.Time `gorm:"column:expires_at" json:"expiresAt"`
	Reason              string     `gorm:"column:reason;not null;default:''" json:"reason"`
	Metadata            string     `gorm:"column:metadata;not null;default:'{}'" json:"metadata"`
	CreatedAt           time.Time  `gorm:"column:created_at;autoCreateTime" json:"createdAt"`
	UpdatedAt           time.Time  `gorm:"column:updated_at;autoUpdateTime" json:"updatedAt"`
}

func (WalletHold) TableName() string { return pform.TableName("wallet_holds") }

type LedgerEntry struct {
	ID             int64     `gorm:"column:id;primaryKey;autoIncrement" json:"id"`
	TenantID       int       `gorm:"column:tenant_id;not null;default:0;uniqueIndex:uq_ledger_tenant_idem" json:"tenantId"`
	Kind           string    `gorm:"column:kind;not null" json:"kind"` // topup | charge | refund
	Amount         int64     `gorm:"column:amount;not null" json:"amount"`
	BalanceAfter   int64     `gorm:"column:balance_after;not null" json:"balanceAfter"`
	Service        string    `gorm:"column:service;not null;default:''" json:"service"`
	Subject        string    `gorm:"column:subject;not null;default:''" json:"subject"`
	IdempotencyKey string    `gorm:"column:idempotency_key;not null;uniqueIndex:uq_ledger_tenant_idem" json:"idempotencyKey"`
	RefEntryID     *int64    `gorm:"column:ref_entry_id" json:"refEntryId,omitempty"`
	Actor          string    `gorm:"column:actor;not null;default:''" json:"actor"`
	CreatedAt      time.Time `gorm:"column:created_at;autoCreateTime" json:"createdAt"`
}

func (LedgerEntry) TableName() string { return pform.TableName("ledger_entries") }

func runMigrations(ormDB *gorm.DB) error {
	return pform.MigrateSQL(ormDB, migrationSource(ormDB, migrationsFS), "migrations")
}

type sqliteCompatFS struct {
	base fs.FS
}

func migrationSource(db *gorm.DB, src fs.FS) fs.FS {
	if db != nil && db.Dialector != nil && db.Dialector.Name() == "sqlite" {
		return &sqliteCompatFS{base: src}
	}
	return src
}

func (s *sqliteCompatFS) Open(name string) (fs.File, error)          { return s.base.Open(name) }
func (s *sqliteCompatFS) ReadDir(name string) ([]fs.DirEntry, error) { return fs.ReadDir(s.base, name) }
func (s *sqliteCompatFS) ReadFile(name string) ([]byte, error) {
	if strings.HasSuffix(name, "003_tenant_idem.sql") {
		return []byte(`
CREATE TABLE IF NOT EXISTS ledger_entries_v3 (
    id               INTEGER PRIMARY KEY AUTOINCREMENT,
    tenant_id        INTEGER  NOT NULL DEFAULT 0,
    kind             TEXT     NOT NULL,
    amount           BIGINT   NOT NULL,
    balance_after    BIGINT   NOT NULL,
    service          TEXT     NOT NULL DEFAULT '',
    subject          TEXT     NOT NULL DEFAULT '',
    idempotency_key  TEXT     NOT NULL,
    ref_entry_id     BIGINT   NULL,
    actor            TEXT     NOT NULL DEFAULT '',
    created_at       DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    UNIQUE (tenant_id, idempotency_key)
);
INSERT INTO ledger_entries_v3 (id, tenant_id, kind, amount, balance_after, service, subject, idempotency_key, actor, created_at)
SELECT id, tenant_id, kind, amount, balance_after, service, subject, idempotency_key, actor, created_at FROM ledger_entries;
DROP TABLE ledger_entries;
ALTER TABLE ledger_entries_v3 RENAME TO ledger_entries;
CREATE INDEX IF NOT EXISTS idx_ledger_tenant_id ON ledger_entries (tenant_id, id DESC);
CREATE INDEX IF NOT EXISTS idx_ledger_ref_entry ON ledger_entries (tenant_id, kind, ref_entry_id);
`), nil
	}
	raw, err := fs.ReadFile(s.base, name)
	if err != nil {
		return nil, err
	}
	sql := string(raw)
	sql = strings.ReplaceAll(sql, "BIGSERIAL PRIMARY KEY", "INTEGER PRIMARY KEY AUTOINCREMENT")
	sql = strings.ReplaceAll(sql, "TIMESTAMPTZ", "DATETIME")
	sql = strings.ReplaceAll(sql, "DEFAULT now()", "DEFAULT CURRENT_TIMESTAMP")
	sql = strings.ReplaceAll(sql, "DEFAULT NOW()", "DEFAULT CURRENT_TIMESTAMP")
	return []byte(sql), nil
}
