CREATE TABLE IF NOT EXISTS config_items (
    id          BIGSERIAL PRIMARY KEY,
    tenant_id   INTEGER     NOT NULL DEFAULT 0,
    namespace   TEXT        NOT NULL DEFAULT 'default',
    cfg_key     TEXT        NOT NULL,
    cfg_value   TEXT        NOT NULL DEFAULT '',
    val_type    TEXT        NOT NULL DEFAULT 'text',
    encrypted   BOOLEAN     NOT NULL DEFAULT FALSE,
    version     BIGINT      NOT NULL DEFAULT 1,
    updated_by  TEXT        NOT NULL DEFAULT '',
    updated_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (tenant_id, namespace, cfg_key)
);

CREATE INDEX IF NOT EXISTS idx_config_ns_ver ON config_items (tenant_id, namespace, version DESC);

CREATE TABLE IF NOT EXISTS _pf_cluster_kv (
    k          TEXT PRIMARY KEY,
    v          TEXT NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
