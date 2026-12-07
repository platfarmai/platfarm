package pform

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type testJSONRecord struct {
	ID      int64   `gorm:"primaryKey;autoIncrement"`
	Code    string  `gorm:"uniqueIndex;not null"`
	Counter int     `gorm:"not null;default:1"`
	Meta    RawJSON `gorm:"type:jsonb;not null;default:'{}'"`
}

func (testJSONRecord) TableName() string { return TableName("test_json_records") }

func TestCompat_RawJSON_LockForUpdate_AndConstraintHelpers(t *testing.T) {
	db, err := Open(":memory:")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if !IsSQLite(db) || IsPostgres(db) {
		t.Fatalf("expected SQLite dialector detection")
	}
	if err := AutoMigrate(db, &testJSONRecord{}); err != nil {
		t.Fatalf("AutoMigrate: %v", err)
	}

	ctx := context.Background()
	rec := testJSONRecord{
		Code: "alpha",
		Meta: RawJSON(`{"tags":["fc","coins"],"nested":{"ok":true}}`),
	}
	if err := db.WithContext(ctx).Create(&rec).Error; err != nil {
		t.Fatalf("Create: %v", err)
	}

	// LockForUpdate is a safe no-op on SQLite
	var loaded testJSONRecord
	if err := Transaction(ctx, db, func(tx *gorm.DB) error {
		return LockForUpdate(tx).Where("code = ?", "alpha").First(&loaded).Error
	}); err != nil {
		t.Fatalf("LockForUpdate query: %v", err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(loaded.Meta, &decoded); err != nil || decoded["nested"] == nil {
		t.Fatalf("RawJSON round-trip failed: %s err=%v", string(loaded.Meta), err)
	}

	// Duplicate key detection on SQLite
	dupErr := db.WithContext(ctx).Create(&testJSONRecord{Code: "alpha", Meta: RawJSON(`{}`)}).Error
	if !IsUniqueViolation(dupErr, "code") {
		t.Fatalf("expected IsUniqueViolation(err, \"code\") = true, got false (err=%v)", dupErr)
	}
	if IsUniqueViolation(dupErr, "nonexistent_col") {
		t.Fatalf("expected IsUniqueViolation with unrelated substr to be false")
	}

	// Table-qualified ON CONFLICT DO UPDATE (Postgres + SQLite safe)
	upsert := testJSONRecord{Code: "alpha", Counter: 1, Meta: RawJSON(`{}`)}
	if err := db.WithContext(ctx).Clauses(clause.OnConflict{
		Columns: []clause.Column{{Name: "code"}},
		DoUpdates: clause.Assignments(map[string]any{
			"counter": gorm.Expr(QualifyColumn("test_json_records", "counter") + " + 1"),
		}),
	}).Create(&upsert).Error; err != nil {
		t.Fatalf("OnConflict upsert: %v", err)
	}
	var after testJSONRecord
	if err := db.WithContext(ctx).Where("code = ?", "alpha").First(&after).Error; err != nil {
		t.Fatalf("reload after upsert: %v", err)
	}
	if after.Counter != 2 {
		t.Fatalf("want counter=2 after qualified upsert, got %d", after.Counter)
	}

	// PostgreSQL PgError code matching
	pgUniq := &pgconn.PgError{Code: "23505", ConstraintName: "orders_quote_id_key"}
	if !IsUniqueViolation(pgUniq, "quote_id") || IsUniqueViolation(pgUniq, "other") {
		t.Fatalf("PgError 23505 matching failed")
	}
	if !IsForeignKeyViolation(&pgconn.PgError{Code: "23503"}) || !IsForeignKeyViolation(errors.New("FOREIGN KEY constraint failed")) {
		t.Fatalf("IsForeignKeyViolation failed")
	}
	if !IsCheckViolation(&pgconn.PgError{Code: "23514"}) || !IsCheckViolation(errors.New("CHECK constraint failed: status")) {
		t.Fatalf("IsCheckViolation failed")
	}
}
