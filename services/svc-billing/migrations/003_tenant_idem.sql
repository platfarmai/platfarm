ALTER TABLE ledger_entries ADD COLUMN IF NOT EXISTS ref_entry_id BIGINT NULL;
ALTER TABLE ledger_entries DROP CONSTRAINT IF EXISTS ledger_entries_idempotency_key_key;
DROP INDEX IF EXISTS idx_ledger_entries_idempotency_key;
CREATE UNIQUE INDEX IF NOT EXISTS uq_ledger_tenant_idem ON ledger_entries (tenant_id, idempotency_key);
CREATE INDEX IF NOT EXISTS idx_ledger_ref_entry ON ledger_entries (tenant_id, kind, ref_entry_id);
