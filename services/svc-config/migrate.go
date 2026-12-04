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

// ConfigItem 动态配置与密钥条目。
type ConfigItem struct {
	ID        int64     `gorm:"column:id;primaryKey;autoIncrement" json:"id"`
	TenantID  int       `gorm:"column:tenant_id;not null;default:0;uniqueIndex:idx_cfg_uniq,priority:1" json:"tenantId"`
	Namespace string    `gorm:"column:namespace;not null;default:'default';uniqueIndex:idx_cfg_uniq,priority:2" json:"namespace"`
	CfgKey    string    `gorm:"column:cfg_key;not null;uniqueIndex:idx_cfg_uniq,priority:3" json:"key"`
	CfgValue  string    `gorm:"column:cfg_value;not null;default:''" json:"value"`
	ValType   string    `gorm:"column:val_type;not null;default:'text'" json:"valType"`
	Encrypted bool      `gorm:"column:encrypted;not null;default:false" json:"encrypted"`
	Version   int64     `gorm:"column:version;not null;default:1" json:"version"`
	UpdatedBy string    `gorm:"column:updated_by;not null;default:''" json:"updatedBy"`
	UpdatedAt time.Time `gorm:"column:updated_at;autoUpdateTime" json:"updatedAt"`
}

func (ConfigItem) TableName() string { return pform.TableName("config_items") }

type clusterKV struct {
	K string `gorm:"column:k;primaryKey"`
	V string `gorm:"column:v;not null"`
}

func (clusterKV) TableName() string { return "_pf_cluster_kv" }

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
