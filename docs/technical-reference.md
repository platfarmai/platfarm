# PlatFarm Technical Contract & Internals Reference

**English** · [简体中文](technical-reference.zh-CN.md) · [Back to Home](../README.md) · [Docs Hub](README.md)

This document consolidates PlatFarm's wire contracts, manifest specification, `pctl` CLI surface, Nacos/Apollo interoperability endpoints, shared SDKs, and repository engineering rules. **Any service, plugin, or UI built against this contract remains forward-compatible across platform releases.**

---

## 1. Identity API & Verification Contract (`/auth`)

| Endpoint | Purpose |
| :--- | :--- |
| `POST /auth/login` | Username/password login → `access` (2h) + `refresh` (30d) token pair (plus optional `dataKey` and same-origin `pf_access` SSO cookie) |
| `POST /auth/refresh` | Refresh token rotation (immediately revokes the consumed refresh token) |
| `POST /auth/logout` | Revokes the active token (and optional refresh token) and clears SSO cookies |
| `GET /auth/me` | Returns current authenticated identity |
| `GET /auth/.well-known/jwks.json` | Publishes active and transitional RS256 public keys (JWKS) |
| `POST /auth/service-token` | `client_credentials` → 5-minute service token for inter-service and plugin calls |
| `POST /internal/auth/*` | Internal `core-net` only: `external-login`, `bind-external`, `introspect` |

- **JWT Claims**: `tokenId` / `tokenType` (`access|refresh|service|app`) / `userId` / `username` / `role` (`admin|user`) / `tenantId` / `svc` / `scopes` / `iss="pf-auth"`.
- **6-Step Verification Convention**: Read `Bearer` → verify RS256 signature against `/pf/jwt.pub` (and `/pf/jwt-extra/*.pub`) → check `tokenType` (and `PF_ACCEPT_SERVICE_TOKENS` allowlist or `"*"` wildcard) → extract identity & `tenantId` → return `401` on any failure → propagate `X-Request-Id`.
- **On-Behalf-Of (OBO)**: `Authorization: Bearer <service token>` + `X-PF-User-Token: <user access JWT>`.

---

## 2. Manifest Specification (`service.yaml` / `plugin.yaml`)

| Group | Key Fields | Purpose & Constraints |
| :--- | :--- | :--- |
| **Metadata** | `manifest: v1`, `id`, `version`, `lang`, `trust` | `id` must match directory name; third-party plugins set `trust: third-party` |
| **Routing** | `mount.path`, `strip_path`, `public_routes`, `admin_routes`, `website` | Reserved prefixes `/auth`, `/platform`, `/internal`, `/docs` are forbidden |
| **Access Control & Agent Mesh** | `auth.required`, `accept_service_tokens`, `roles`, `exposes.scopes`, `open_api`, `mcp_tools` | Enforces L1 JWT, L2 gateway scope/admin gates, L3 service semantics, and auto-compiles `mcp_tools` / `open_api` into `PF_MCP_CATALOG` for `svc-mesh` |
| **Runtime & Proxy** | `runtime.port`, `health`, `healthcheck`, `drain_seconds`, `outbound_proxy`, `extra_networks`, `env` | `outbound_proxy: optional\|required` attaches `proxy-net` and injects auto-synthesized `NO_PROXY` (first-party only) |
| **Data Isolation** | `data.database`, `data.schema`, `data.table_prefix` | Shares single root `DATABASE_URL` by default with automatic per-service PostgreSQL schema isolation (`?search_path=svc_<name>`); supports optional `<SVC>_DATABASE_URL` dedicated DB overrides |
| **Sandbox** | `source.image`, `source.digest`, `permissions.needs_identity`, `permissions.calls`, `permissions.egress`, `resources` | Digest + Cosign pinned; outbound traffic restricted to Squid domain allowlists |
| **Embedded Console** | `admin_ui.path`, `embed`, `title`, `icon` | Registers in `/platform/console/` sidebar with same-origin Cookie SSO |

---

## 3. `svc-config` Two-Way Nacos & Apollo Interoperability

- **Upstream Pluggable Driver (`CONFIG_BACKEND`)**:
  - `postgres` (default): zero external middleware; backed by `pf_svc_config` + cluster-wide AES-256-GCM secret encryption.
  - `nacos`: bridges reads/writes to external Nacos (`/nacos/v1/cs/configs`) via `NACOS_ADDR`, `NACOS_NAMESPACE`, `NACOS_USERNAME`, `NACOS_PASSWORD` while keeping a local PostgreSQL HA fallback cache.
  - `apollo`: bridges to external Apollo Config/Portal via `APOLLO_CONFIG_URL`, `APOLLO_PORTAL_URL`, `APOLLO_APP_ID`, `APOLLO_CLUSTER`, `APOLLO_TOKEN` with local cache fallback.
- **Downstream Client Compatibility Facades**:
  - **Nacos v1**: `GET / POST / DELETE /api/config/compat/nacos/v1/cs/configs`
  - **Apollo**: `GET /api/config/compat/apollo/configs/:appId/:cluster/:namespace` (supports `releaseKey` `304 Not Modified`)
  - **Native Hot Watch**: `GET /api/config/watch?namespace=default&sinceVersion=0`

---

## 4. `pctl` Command Reference

| Command | Purpose |
| :--- | :--- |
| `pctl init [dir]` | Bootstrap Path B (image-only) directory with `.keys/` and minimal `gateway/kong.yml` |
| `pctl new <id> [--full] [--lang go\|rust\|py\|php] [--out <dir>]` | Scaffold a polyglot API service or `--full` Go + `pform` + `pfinertia` + Vue 3 project (supports `--out` into standalone external repos) |
| `pctl sync` | Validate manifests → generate `gateway/kong.yml` (including multi-host `*_UPSTREAMS`), `docker-compose.services.yml`, Squid egress configs, `docs/index.json`, and stage SDKs |
| `pctl reload` | Push updated declarative routes to Kong `:8001/config` in-memory with zero connection drops |
| `pctl check [--e2e]` | Static manifest & SDK drift check; `--e2e` runs contract tests inside live containers |
| `pctl install <dir\|image>` | Zero-downtime install from local folder or **self-contained OCI image** (`io.platfarm.manifest` label / `/.platfarm/plugin.yaml`) |
| `pctl enable / disable / uninstall [--purge] / upgrade` | Hot-toggle, graceful drain & uninstall, or blue-green upgrade plugins |
| `pctl market search / info / install / audit` | Federated plugin marketplace (`PF_MARKET_REGISTRIES`), permission tier scoring & revocation audit |
| `pctl backup [--schedule] / restore` | Snapshot and restore databases, keys, and plugin credentials |
| `pctl rotate-keys` | Seamless RS256 key rotation keeping transitional public keys in `.keys/jwks-extra` |
| `pctl release list / deploy / rollback` | First-party image digest tracking and rollback anchors |

---

## 5. Shared SDKs & Engineering Rules

- **Go SDKs**: [`sdk/go/pfauth`](../sdk/go/pfauth) · [`sdk/go/pfclient`](../sdk/go/pfclient) (auto-cached `service` tokens + OBO propagation + typed `Billing`/`Audit`/`Notify`/`Jobs`/`Pay`/`Realtime` helpers) · [`sdk/go/pform`](../sdk/go/pform) (single-DB multi-schema auto-isolation + fail-closed `TenantRepo[T]` + `:memory:` SQLite DDL parity) · [`sdk/go/pfinertia`](../sdk/go/pfinertia) · [`sdk/go/pfcrypto`](../sdk/go/pfcrypto) (ECDH P-256 / PSK + AES-256-GCM + anti-replay middleware with **automatic East-West internal plaintext fast path**) · [`sdk/go/metrics`](../sdk/go/metrics) · [`sdk/go/otelx`](../sdk/go/otelx)
- **Polyglot & Browser SDKs**: [`sdk/js`](../sdk/js) · [`sdk/py`](../sdk/py) · [`sdk/php`](../sdk/php) · [`sdk/rust`](../sdk/rust)
- **Engineering Hard Rules**: (1) Never hand-edit `gateway/kong.yml` or `docker-compose.services.yml`; (2) Strict per-service schema/DB isolation (never query across another service's schema); (3) North-South public encryption vs East-West internal plaintext fast path; (4) Mandatory `401 / 200 / 401` contract gate and stateless containers for multi-host scaling.
