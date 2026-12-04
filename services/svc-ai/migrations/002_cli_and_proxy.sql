-- svc-ai 双模升级：Provider 粒度代理分流策略 + CLI 异步任务持久化表
ALTER TABLE providers ADD COLUMN IF NOT EXISTS proxy_mode TEXT NOT NULL DEFAULT 'auto';
ALTER TABLE providers ADD COLUMN IF NOT EXISTS proxy_url TEXT NOT NULL DEFAULT '';

CREATE TABLE IF NOT EXISTS cli_tasks (
    id              TEXT        PRIMARY KEY,
    tenant_id       INTEGER     NOT NULL DEFAULT 0,
    caller          TEXT        NOT NULL DEFAULT '',
    runner          TEXT        NOT NULL,
    model           TEXT        NOT NULL DEFAULT '',
    prompt          TEXT        NOT NULL,
    input_json      TEXT        NOT NULL DEFAULT '{}',
    status          TEXT        NOT NULL DEFAULT 'queued',
    output_text     TEXT        NOT NULL DEFAULT '',
    output_json     TEXT        NOT NULL DEFAULT '',
    error_msg       TEXT        NOT NULL DEFAULT '',
    duration_ms     BIGINT      NOT NULL DEFAULT 0,
    webhook_url     TEXT        NOT NULL DEFAULT '',
    idempotency_key TEXT        UNIQUE,
    created_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    started_at      TIMESTAMPTZ,
    completed_at    TIMESTAMPTZ
);

CREATE INDEX IF NOT EXISTS idx_cli_tasks_created ON cli_tasks (created_at DESC);
