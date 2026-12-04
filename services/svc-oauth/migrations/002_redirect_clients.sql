-- 002_redirect_clients.sql: allowlisted external OAuth redirect clients with HMAC-SHA256 & AES-256-GCM handshake.

CREATE TABLE IF NOT EXISTS oauth_clients (
    client_id           VARCHAR(64)  PRIMARY KEY,
    name                VARCHAR(128) NOT NULL,
    enabled             BOOLEAN      NOT NULL DEFAULT TRUE,
    signing_secret_enc  TEXT         NOT NULL,
    allowed_redirects   TEXT         NOT NULL DEFAULT '',
    allowed_providers   VARCHAR(512) NOT NULL DEFAULT '',
    encrypt_payload     BOOLEAN      NOT NULL DEFAULT TRUE,
    delivery_mode       VARCHAR(16)  NOT NULL DEFAULT 'payload',
    issue_platform_user BOOLEAN      NOT NULL DEFAULT FALSE,
    updated_at          TIMESTAMPTZ  NOT NULL DEFAULT NOW()
);
