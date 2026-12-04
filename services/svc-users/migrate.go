// specs/015 迁移规范：migrations/NNN_name.sql，启动时经 pform.MigrateSQL 按序自应用（append-only）。
package main

import (
	"embed"
	"io/fs"
	"regexp"
	"strings"
	"time"

	"github.com/platfarmai/sdk/go/pform"
	"gorm.io/gorm"
)

//go:embed migrations/*.sql
var migrationsFS embed.FS

// ResetCode stores hashed verification codes for password reset (specs/018) and email verification (specs/021).
type ResetCode struct {
	ID        int64     `gorm:"column:id;primaryKey;autoIncrement" json:"id"`
	UserID    int       `gorm:"column:user_id;not null;index:reset_codes_purpose_idx,priority:1" json:"userId"`
	Email     string    `gorm:"column:email;not null;index:reset_codes_email_idx,priority:1" json:"email"`
	CodeHash  string    `gorm:"column:code_hash;not null" json:"-"`
	Attempts  int       `gorm:"column:attempts;not null;default:0" json:"attempts"`
	Used      bool      `gorm:"column:used;not null;default:false" json:"used"`
	Purpose   string    `gorm:"column:purpose;not null;default:'reset';index:reset_codes_purpose_idx,priority:2" json:"purpose"`
	ExpiresAt time.Time `gorm:"column:expires_at;not null" json:"expiresAt"`
	CreatedAt time.Time `gorm:"column:created_at;autoCreateTime;index:reset_codes_email_idx,priority:2" json:"createdAt"`
}

func (ResetCode) TableName() string { return pform.TableName("reset_codes") }

func runMigrations(ormDB *gorm.DB) error {
	return pform.MigrateSQL(ormDB, migrationSource(ormDB, migrationsFS), "migrations")
}

var addColumnIfNotExistsRe = regexp.MustCompile(`(?i)ALTER\s+TABLE\s+(\w+)\s+ADD\s+COLUMN\s+IF\s+NOT\s+EXISTS\s+(\w+)([^;]*);`)

type sqliteCompatFS struct {
	base fs.FS
	db   *gorm.DB
}

func migrationSource(db *gorm.DB, src fs.FS) fs.FS {
	if db != nil && db.Dialector != nil && db.Dialector.Name() == "sqlite" {
		return &sqliteCompatFS{base: src, db: db}
	}
	return src
}

func (s *sqliteCompatFS) Open(name string) (fs.File, error) {
	return s.base.Open(name)
}

func (s *sqliteCompatFS) ReadDir(name string) ([]fs.DirEntry, error) {
	return fs.ReadDir(s.base, name)
}

func (s *sqliteCompatFS) ReadFile(name string) ([]byte, error) {
	raw, err := fs.ReadFile(s.base, name)
	if err != nil {
		return nil, err
	}
	sql := string(raw)
	sql = strings.ReplaceAll(sql, "BIGSERIAL PRIMARY KEY", "INTEGER PRIMARY KEY AUTOINCREMENT")
	sql = strings.ReplaceAll(sql, "TIMESTAMPTZ", "DATETIME")
	sql = strings.ReplaceAll(sql, "DEFAULT now()", "DEFAULT CURRENT_TIMESTAMP")
	sql = addColumnIfNotExistsRe.ReplaceAllStringFunc(sql, func(m string) string {
		sub := addColumnIfNotExistsRe.FindStringSubmatch(m)
		if len(sub) == 4 {
			table, col, rest := sub[1], sub[2], sub[3]
			if s.db.Migrator().HasColumn(table, col) {
				return "-- column " + col + " already exists;"
			}
			return "ALTER TABLE " + table + " ADD COLUMN " + col + rest + ";"
		}
		return m
	})
	return []byte(sql), nil
}
