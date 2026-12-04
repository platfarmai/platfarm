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

// AuditEvent 只追加（append-only）合规审计事件。
type AuditEvent struct {
	ID        int64     `gorm:"column:id;primaryKey;autoIncrement" json:"id"`
	TenantID  int       `gorm:"column:tenant_id;not null;default:0" json:"tenantId"`
	Service   string    `gorm:"column:service;not null;default:''" json:"service"`
	Actor     string    `gorm:"column:actor;not null;default:''" json:"actor"`
	Action    string    `gorm:"column:action;not null" json:"action"`
	Target    string    `gorm:"column:target;not null;default:''" json:"target"`
	Detail    string    `gorm:"column:detail;not null;default:''" json:"detail"`
	IP        string    `gorm:"column:ip;not null;default:''" json:"ip"`
	RequestID string    `gorm:"column:request_id;not null;default:''" json:"requestId"`
	CreatedAt time.Time `gorm:"column:created_at;autoCreateTime" json:"createdAt"`
}

func (AuditEvent) TableName() string { return pform.TableName("audit_events") }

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
	return []byte(sql), nil
}
