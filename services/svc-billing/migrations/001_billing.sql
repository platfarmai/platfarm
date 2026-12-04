CREATE TABLE IF NOT EXISTS wallets (
    tenant_id   INTEGER     PRIMARY KEY,
    balance     BIGINT      NOT NULL DEFAULT 0,
    updated_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS ledger_entries (
    id               BIGSERIAL PRIMARY KEY,
    tenant_id        INTEGER     NOT NULL DEFAULT 0,
    kind             TEXT        NOT NULL,
    amount           BIGINT      NOT NULL,
    balance_after    BIGINT      NOT NULL,
    service          TEXT        NOT NULL DEFAULT '',
    subject          TEXT        NOT NULL DEFAULT '',
    idempotency_key  TEXT        NOT NULL UNIQUE,
    actor            TEXT        NOT NULL DEFAULT '',
    created_at       TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS idx_ledger_tenant_id ON ledger_entries (tenant_id, id DESC);
