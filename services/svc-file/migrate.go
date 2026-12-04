// specs/015 迁移规范实现：基于 sdk/go/pform 的 MigrateSQL 按序应用 migrations/NNN_*.sql。
package main

import (
	"bytes"
	"context"
	"embed"
	"io"
	"io/fs"
	"regexp"
	"strings"
	"time"

	"github.com/platfarmai/sdk/go/pform"
	"gorm.io/gorm"
)

//go:embed migrations/*.sql
var migrationsFS embed.FS

func runMigrations(ctx context.Context, ormDB *gorm.DB) error {
	targetFS := fs.FS(migrationsFS)
	if ormDB != nil && ormDB.Dialector.Name() == "sqlite" {
		targetFS = &sqliteCompatFS{base: migrationsFS, db: ormDB}
	}
	return pform.MigrateSQLContext(ctx, ormDB, targetFS, "migrations")
}

var (
	reBigSerialPK   = regexp.MustCompile(`(?i)\bBIGSERIAL\s+PRIMARY\s+KEY\b`)
	reTimestamptz   = regexp.MustCompile(`(?i)\bTIMESTAMPTZ\b`)
	reDefaultNow    = regexp.MustCompile(`(?i)\bDEFAULT\s+now\(\)`)
	reAddColIfNotEx = regexp.MustCompile(`(?im)^\s*ALTER\s+TABLE\s+([a-zA-Z0-9_]+)\s+ADD\s+COLUMN\s+IF\s+NOT\s+EXISTS\s+([a-zA-Z0-9_]+)\s+([^;]+);?`)
)

// sqliteCompatFS 在纯 Go SQLite (:memory: / 文件) 模式下透明适配 PostgreSQL DDL，
// 保持 migrations/*.sql 原文件 append-only 不被修改（PostgreSQL 原样执行）。
type sqliteCompatFS struct {
	base fs.FS
	db   *gorm.DB
}

func (s *sqliteCompatFS) ReadDir(name string) ([]fs.DirEntry, error) {
	return fs.ReadDir(s.base, name)
}

func (s *sqliteCompatFS) Open(name string) (fs.File, error) {
	f, err := s.base.Open(name)
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err != nil || info.IsDir() || !strings.HasSuffix(strings.ToLower(name), ".sql") {
		return f, nil
	}
	defer f.Close()
	raw, err := io.ReadAll(f)
	if err != nil {
		return nil, err
	}
	adapted := adaptPostgresSQLForSQLite(s.db, string(raw))
	return &memSQLFile{
		Reader:  bytes.NewReader([]byte(adapted)),
		name:    info.Name(),
		size:    int64(len(adapted)),
		modTime: info.ModTime(),
	}, nil
}

func adaptPostgresSQLForSQLite(db *gorm.DB, sqlText string) string {
	out := reBigSerialPK.ReplaceAllString(sqlText, "INTEGER PRIMARY KEY AUTOINCREMENT")
	out = reTimestamptz.ReplaceAllString(out, "DATETIME")
	out = reDefaultNow.ReplaceAllString(out, "DEFAULT CURRENT_TIMESTAMP")
	out = reAddColIfNotEx.ReplaceAllStringFunc(out, func(match string) string {
		sub := reAddColIfNotEx.FindStringSubmatch(match)
		if len(sub) < 4 {
			return match
		}
		tbl, col, rest := sub[1], sub[2], strings.TrimSpace(sub[3])
		if sqliteHasColumn(db, tbl, col) {
			return "SELECT 1;"
		}
		return "ALTER TABLE " + tbl + " ADD COLUMN " + col + " " + rest + ";"
	})
	return out
}

func sqliteHasColumn(db *gorm.DB, table, column string) bool {
	if db == nil {
		return false
	}
	var cnt int64
	query := "SELECT COUNT(1) FROM pragma_table_info('" + table + "') WHERE LOWER(name) = LOWER(?)"
	if err := db.Raw(query, column).Scan(&cnt).Error; err != nil {
		return false
	}
	return cnt > 0
}

type memSQLFile struct {
	*bytes.Reader
	name    string
	size    int64
	modTime time.Time
}

func (m *memSQLFile) Stat() (fs.FileInfo, error) { return m, nil }
func (m *memSQLFile) Close() error               { return nil }
func (m *memSQLFile) Name() string               { return m.name }
func (m *memSQLFile) Size() int64                { return m.size }
func (m *memSQLFile) Mode() fs.FileMode          { return 0o444 }
func (m *memSQLFile) ModTime() time.Time         { return m.modTime }
func (m *memSQLFile) IsDir() bool                { return false }
func (m *memSQLFile) Sys() any                   { return nil }
