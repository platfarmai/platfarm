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

// Provider represents an upstream LLM gateway provider (Anthropic / OpenAI).
type Provider struct {
	ID        int64     `gorm:"column:id;primaryKey;autoIncrement" json:"id"`
	Name      string    `gorm:"column:name;not null;uniqueIndex" json:"name"`
	Kind      string    `gorm:"column:kind;not null;default:'anthropic'" json:"kind"`
	BaseURL   string    `gorm:"column:base_url;not null;default:'https://api.anthropic.com'" json:"baseUrl"`
	APIKey    string    `gorm:"column:api_key;not null" json:"-"`
	ProxyMode string    `gorm:"column:proxy_mode;not null;default:'auto'" json:"proxyMode"` // auto | direct | proxy | custom
	ProxyURL  string    `gorm:"column:proxy_url;not null;default:''" json:"proxyUrl"`
	Enabled   bool      `gorm:"column:enabled;not null;default:true" json:"enabled"`
	CreatedAt time.Time `gorm:"column:created_at;autoCreateTime" json:"createdAt"`
}

func (Provider) TableName() string { return pform.TableName("providers") }

// ModelAlias maps a logical model alias to a specific Provider and upstream model name.
type ModelAlias struct {
	ID         int64     `gorm:"column:id;primaryKey;autoIncrement" json:"id"`
	Alias      string    `gorm:"column:alias;not null;uniqueIndex" json:"alias"`
	ProviderID int64     `gorm:"column:provider_id;not null;index" json:"providerId"`
	Model      string    `gorm:"column:model;not null" json:"model"`
	Enabled    bool      `gorm:"column:enabled;not null;default:true" json:"enabled"`
	CreatedAt  time.Time `gorm:"column:created_at;autoCreateTime" json:"createdAt"`
}

func (ModelAlias) TableName() string { return pform.TableName("model_aliases") }

// VirtualKey represents a pfk-* virtual API key stored in the ai_keys table.
type VirtualKey struct {
	ID         int64      `gorm:"column:id;primaryKey;autoIncrement" json:"id"`
	Name       string     `gorm:"column:name;not null;uniqueIndex" json:"name"`
	KeyHash    string     `gorm:"column:key_hash;not null;uniqueIndex" json:"-"`
	Enabled    bool       `gorm:"column:enabled;not null;default:true" json:"enabled"`
	CreatedAt  time.Time  `gorm:"column:created_at;autoCreateTime" json:"createdAt"`
	LastUsedAt *time.Time `gorm:"column:last_used_at" json:"lastUsedAt"`
}

func (VirtualKey) TableName() string { return pform.TableName("ai_keys") }

// UsageLog records per-call token consumption, status code, and latency in the usage table.
type UsageLog struct {
	ID           int64     `gorm:"column:id;primaryKey;autoIncrement" json:"id"`
	KeyName      string    `gorm:"column:key_name;not null;index:idx_usage_key,priority:1" json:"keyName"`
	Alias        string    `gorm:"column:alias;not null;default:''" json:"alias"`
	Provider     string    `gorm:"column:provider;not null" json:"provider"`
	Model        string    `gorm:"column:model;not null" json:"model"`
	InputTokens  int       `gorm:"column:input_tokens;not null;default:0" json:"inputTokens"`
	OutputTokens int       `gorm:"column:output_tokens;not null;default:0" json:"outputTokens"`
	Status       int       `gorm:"column:status;not null" json:"status"`
	LatencyMs    int       `gorm:"column:latency_ms;not null;default:0" json:"latencyMs"`
	CreatedAt    time.Time `gorm:"column:created_at;autoCreateTime;index:idx_usage_time;index:idx_usage_key,priority:2" json:"createdAt"`
}

func (UsageLog) TableName() string { return pform.TableName("usage") }

// CliTask represents an asynchronous task executed via ai-cli-worker (claude/codex/agy/grok).
type CliTask struct {
	ID             string     `gorm:"column:id;primaryKey" json:"id"`
	TenantID       int        `gorm:"column:tenant_id;not null;default:0" json:"tenantId"`
	Caller         string     `gorm:"column:caller;not null;default:''" json:"caller"`
	Runner         string     `gorm:"column:runner;not null" json:"runner"`
	Model          string     `gorm:"column:model;not null;default:''" json:"model"`
	Prompt         string     `gorm:"column:prompt;not null" json:"prompt"`
	InputJSON      string     `gorm:"column:input_json;not null;default:'{}'" json:"inputJson"`
	Status         string     `gorm:"column:status;not null;default:'queued'" json:"status"`
	OutputText     string     `gorm:"column:output_text;not null;default:''" json:"outputText"`
	OutputJSON     string     `gorm:"column:output_json;not null;default:''" json:"outputJson"`
	ErrorMsg       string     `gorm:"column:error_msg;not null;default:''" json:"errorMsg"`
	DurationMs     int64      `gorm:"column:duration_ms;not null;default:0" json:"durationMs"`
	WebhookURL     string     `gorm:"column:webhook_url;not null;default:''" json:"webhookUrl"`
	IdempotencyKey *string    `gorm:"column:idempotency_key;uniqueIndex" json:"idempotencyKey,omitempty"`
	CreatedAt      time.Time  `gorm:"column:created_at;autoCreateTime" json:"createdAt"`
	StartedAt      *time.Time `gorm:"column:started_at" json:"startedAt,omitempty"`
	CompletedAt    *time.Time `gorm:"column:completed_at" json:"completedAt,omitempty"`
}

func (CliTask) TableName() string { return pform.TableName("cli_tasks") }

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
