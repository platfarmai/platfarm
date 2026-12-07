package pform

import (
	"context"
	"errors"
	"testing"
)

type tenantOrderFixture struct {
	ID       int64  `gorm:"column:id;primaryKey;autoIncrement"`
	TenantID int    `gorm:"column:tenant_id;not null;index"`
	Title    string `gorm:"column:title;not null"`
}

func (tenantOrderFixture) TableName() string { return "tenant_order_fixtures" }

func TestTenantRepoFailClosedIsolation(t *testing.T) {
	db, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	if err := db.AutoMigrate(&tenantOrderFixture{}); err != nil {
		t.Fatal(err)
	}

	repo := NewTenantRepo[tenantOrderFixture](db)

	// 1. Missing tenant in context MUST fail closed
	if _, err := repo.All(context.Background()); !errors.Is(err, ErrMissingTenantContext) {
		t.Fatalf("expected ErrMissingTenantContext, got %v", err)
	}

	ctxT1 := WithTenantID(context.Background(), 101)
	ctxT2 := WithTenantID(context.Background(), 202)

	row1 := &tenantOrderFixture{Title: "Tenant-101 Secret Doc"}
	if err := repo.Create(ctxT1, row1); err != nil {
		t.Fatalf("create t1: %v", err)
	}
	if row1.TenantID != 101 {
		t.Fatalf("expected auto-stamped TenantID=101, got %d", row1.TenantID)
	}

	// 2. Spoofing another tenant's ID during Create MUST fail
	spoof := &tenantOrderFixture{TenantID: 999, Title: "Spoof"}
	if err := repo.Create(ctxT1, spoof); !errors.Is(err, ErrTenantMismatch) {
		t.Fatalf("expected ErrTenantMismatch, got %v", err)
	}

	// 3. Tenant 202 CANNOT read, update, or delete Tenant 101's record!
	if _, err := repo.Find(ctxT2, row1.ID); !IsNotFound(err) {
		t.Fatalf("expected ErrNotFound on cross-tenant Find, got %v", err)
	}
	if err := repo.Updates(ctxT2, row1.ID, map[string]any{"title": "Hacked", "tenant_id": 202}); !IsNotFound(err) {
		t.Fatalf("expected ErrNotFound on cross-tenant Updates, got %v", err)
	}
	if err := repo.Delete(ctxT2, row1.ID); !IsNotFound(err) {
		t.Fatalf("expected ErrNotFound on cross-tenant Delete, got %v", err)
	}

	// 4. Tenant 101 record remains completely intact even if Updates tries case-variant TENANT_ID override
	if err := repo.Updates(ctxT1, row1.ID, map[string]any{"title": "Tenant-101 Updated", "TENANT_ID": 999, "tenantid": 999}); err != nil {
		t.Fatalf("tenant 101 update failed: %v", err)
	}
	got, err := repo.Find(ctxT1, row1.ID)
	if err != nil || got.Title != "Tenant-101 Updated" || got.TenantID != 101 {
		t.Fatalf("expected intact tenant_id=101 for tenant 101, got %+v err=%v", got, err)
	}

	// 5. Uint TenantID struct field binding & mismatch guard
	type uintTenantModel struct {
		ID       uint   `gorm:"primaryKey;autoIncrement"`
		TenantID uint64 `gorm:"column:tenant_id;not null"`
		Name     string `gorm:"column:name;not null"`
	}
	if err := db.AutoMigrate(&uintTenantModel{}); err != nil {
		t.Fatal(err)
	}
	uRepo := NewTenantRepo[uintTenantModel](db)
	uRow := &uintTenantModel{Name: "uint-ok"}
	if err := uRepo.Create(ctxT1, uRow); err != nil || uRow.TenantID != 101 {
		t.Fatalf("expected uint64 TenantID=101, got %+v err=%v", uRow, err)
	}
	if err := uRepo.Create(ctxT1, &uintTenantModel{TenantID: 202, Name: "bad"}); !errors.Is(err, ErrTenantMismatch) {
		t.Fatalf("expected ErrTenantMismatch for uint64 TenantID, got %v", err)
	}
}
