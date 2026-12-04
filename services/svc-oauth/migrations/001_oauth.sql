-- 001_oauth.sql: multi-provider OAuth2 / OIDC configuration & stateless CSRF/exchange ticket store.

CREATE TABLE IF NOT EXISTS _pf_cluster_kv (
    k          VARCHAR(128) PRIMARY KEY,
    v          TEXT         NOT NULL,
    created_at TIMESTAMPTZ  NOT NULL DEFAULT NOW()
);

CREATE TABLE IF NOT EXISTS oauth_providers (
    id                VARCHAR(64)   PRIMARY KEY,
    driver            VARCHAR(32)   NOT NULL,
    display_name      VARCHAR(128)  NOT NULL,
    icon              VARCHAR(64)   NOT NULL DEFAULT '',
    enabled           BOOLEAN       NOT NULL DEFAULT FALSE,
    client_id         VARCHAR(512)  NOT NULL DEFAULT '',
    client_secret_enc TEXT          NOT NULL DEFAULT '',
    scopes            VARCHAR(512)  NOT NULL DEFAULT '',
    auth_url          VARCHAR(1024) NOT NULL DEFAULT '',
    token_url         VARCHAR(1024) NOT NULL DEFAULT '',
    userinfo_url      VARCHAR(1024) NOT NULL DEFAULT '',
    issuer_url        VARCHAR(1024) NOT NULL DEFAULT '',
    id_field          VARCHAR(128)  NOT NULL DEFAULT '',
    name_field        VARCHAR(128)  NOT NULL DEFAULT '',
    email_field       VARCHAR(128)  NOT NULL DEFAULT '',
    use_proxy         VARCHAR(16)   NOT NULL DEFAULT 'auto',
    auth_style        VARCHAR(16)   NOT NULL DEFAULT 'post',
    sort_order        INTEGER       NOT NULL DEFAULT 100,
    updated_at        TIMESTAMPTZ   NOT NULL DEFAULT NOW()
);

CREATE TABLE IF NOT EXISTS oauth_tickets (
    ticket_key  VARCHAR(160) PRIMARY KEY,
    payload     TEXT         NOT NULL,
    expires_at  BIGINT       NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_oauth_tickets_exp ON oauth_tickets (expires_at);
