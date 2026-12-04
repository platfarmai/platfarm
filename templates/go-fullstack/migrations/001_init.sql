-- 001_init.sql: append-only schema migration (specs/015).
-- Executed automatically on startup via pform.MigrateSQL (PostgreSQL advisory-locked;
-- also auto-adapted to pure-Go SQLite :memory: in unit tests).

CREATE TABLE IF NOT EXISTS items (
    id         BIGSERIAL PRIMARY KEY,
    title      VARCHAR(255) NOT NULL,
    created_by VARCHAR(128) NOT NULL DEFAULT '',
    created_at TIMESTAMPTZ  NOT NULL DEFAULT NOW()
);
