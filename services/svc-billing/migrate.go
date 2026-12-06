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
	TenantID       int       `gorm:"column:tenant_id;not null;default:0" json:"tenantId"`
	Kind           string    `gorm:"column:kind;not null" json:"kind"` // topup | charge | refund
	Amount         int64     `gorm:"column:amount;not null" json:"amount"`
	BalanceAfter   int64     `gorm:"column:balance_after;not null" json:"balanceAfter"`
	Service        string    `gorm:"column:service;not null;default:''" json:"service"`
	Subject        string    `gorm:"column:subject;not null;default:''" json:"subject"`
	IdempotencyKey string    `gorm:"column:idempotency_key;not null;uniqueIndex" json:"idempotencyKey"`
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
