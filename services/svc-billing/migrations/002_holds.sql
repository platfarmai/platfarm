ALTER TABLE wallets ADD COLUMN held_balance BIGINT NOT NULL DEFAULT 0;

CREATE TABLE IF NOT EXISTS wallet_holds (
    id                    BIGSERIAL    PRIMARY KEY,
    hold_no               VARCHAR(64)  NOT NULL UNIQUE,
    tenant_id             INTEGER      NOT NULL,
    idempotency_key       VARCHAR(128) NOT NULL,
    amount                BIGINT       NOT NULL,
    captured_amount       BIGINT       NOT NULL DEFAULT 0,
    released_amount       BIGINT       NOT NULL DEFAULT 0,
    status                VARCHAR(24)  NOT NULL DEFAULT 'held',
    on_expire             VARCHAR(16)  NOT NULL DEFAULT 'release',
    allow_partial_capture BOOLEAN      NOT NULL DEFAULT TRUE,
    target_tenant_id      INTEGER      NOT NULL DEFAULT 0,
    expires_at            TIMESTAMPTZ  NULL,
    reason                TEXT         NOT NULL DEFAULT '',
    metadata              TEXT         NOT NULL DEFAULT '{}',
    created_at            TIMESTAMPTZ  NOT NULL DEFAULT NOW(),
    updated_at            TIMESTAMPTZ  NOT NULL DEFAULT NOW(),
    UNIQUE (tenant_id, idempotency_key)
);

CREATE INDEX IF NOT EXISTS idx_wallet_holds_tenant_status ON wallet_holds (tenant_id, status, id DESC);
CREATE INDEX IF NOT EXISTS idx_wallet_holds_expire_sweep ON wallet_holds (status, on_expire, expires_at);
