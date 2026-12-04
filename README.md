<div align="center">

# PlatFarm

**A Container-Native Backend Development Paradigm for the LLM Era**  
*AI produces code at full speed; the platform enforces engineering discipline*

[![CI](https://github.com/platfarmai/platfarm/actions/workflows/ci.yml/badge.svg)](https://github.com/platfarmai/platfarm/actions/workflows/ci.yml)
[![Release Images](https://github.com/platfarmai/platfarm/actions/workflows/release-images.yml/badge.svg)](https://github.com/platfarmai/platfarm/actions/workflows/release-images.yml)
[![Go](https://img.shields.io/badge/Go-1.26-00ADD8?logo=go&logoColor=white)](platform/auth/go.mod)
[![Polyglot](https://img.shields.io/badge/Templates-Go%20%7C%20Rust%20%7C%20Python%20%7C%20PHP-6366F1)](#23-add-a-service-in-30-seconds-api-or-full-stack)
[![Gateway](https://img.shields.io/badge/Gateway-Kong%203.9%20DB--less-003459?logo=kong&logoColor=white)](gateway/kong.yml)
[![UI](https://img.shields.io/badge/UI-pf--ui%20%2B%20Inertia%20Vue3-18181B)](templates/web-inertia-vue/README.md)

**English** · [简体中文](README.zh-CN.md) · [Docs Hub](docs/README.md) · [Architecture (17 ADRs)](docs/architecture-v2.md) · [Compose Quickstart](docs/docker-compose-quickstart.md) · [Add a Service](docs/adding-a-service.md)

</div>

---

## 1. Why PlatFarm?

LLMs can generate a microservice in minutes, but shipping it into production **safely** still takes days: wiring authentication, avoiding route collisions, isolating databases, sandboxing untrusted plugins, and embedding admin UIs with single sign-on.

PlatFarm turns all of that into **automated platform discipline** — one external API gateway, one container per service. Polyglot first-party services (Go / Rust / Python / PHP), sandboxed third-party plugins, and AI-authored code all ship under one unified contract (**RS256 JWT × `service.yaml` manifest × contract-test trio**). A single `pctl` CLI takes a service from "AI output" to "safely live" without hand-editing any platform file:

| Pillar | How PlatFarm Delivers It |
| :--- | :--- |
| **AI-Speed Full-Stack Scaffolding** | `pctl new` scaffolds **Go / Rust / Python / PHP** services (JWT verification, OBO calls, contract tests built in), paired with `pform` + `pfinertia` + `web-inertia-vue` for instant CRUD admin consoles |
| **Files as Single Source of Truth** | Gateway routes (`kong.yml`), container orchestration, service-call allowlists, and role vocabularies are generated from manifests via `pctl sync` and tracked in Git |
| **Tiered Trust & Network Sandbox** | First-party services are trusted by source; third-party plugins are pinned by digest + Cosign and isolated in dedicated internal networks + private `plugin-pg` + Squid egress allowlists |
| **Unified UI & Same-Origin SSO** | The platform console (`/platform/console/`) and service consoles share zero-dependency `pf-ui` Web Components (light/dark/system themes) and HttpOnly Cookie SSO — zero frontend token handling |

### System Architecture

```mermaid
flowchart TB
    Client["Browsers / Mobile Apps / OpenAPI Partners"] -->|":18000 Single External Port"| GW["Kong Gateway (DB-less)<br/>L1 RS256 Auth · Redis Revocation · Rate Limit · AES-GCM Encryption"]

    subgraph Core["core-net Platform Internal Network (Zero Exposed Service Ports)"]
        Auth["auth Razor-Thin Base<br/>Users · Multi-Tenant · RS256/JWKS · Service Tokens"]
        Console["console Unified Shell<br/>pf-ui Delivery · Start/Stop · Logs & Audit"]
        Cap["13 First-Party Core Capability Services (services/svc-*)<br/>Go / Rust / Python / PHP · Self-Described via service.yaml"]
        Infra[("PostgreSQL (Isolated pf_* DB per Service)<br/>Redis · MinIO · Loki / Prometheus / Grafana")]
    end

    subgraph AIProxy["Optional Isolated Profiles (--profile proxy / --profile ai-cli)"]
        Proxy["outbound-proxy (Mihomo :7897)<br/>Unified Outbound Proxy / Shared Clash"]
        CLIWorker["ai-cli-worker (Web Console PTY)<br/>On-Demand claude · codex · agy · grok<br/>Persistent Volume Across Upgrades"]
    end

    subgraph Sandbox["net-plugin-* Third-Party Plugin Sandbox"]
        Plugin["Sandboxed Plugin Container<br/>Pinned by Digest + Cosign"]
        PluginPG[("Dedicated plugin-pg")]
        Egress["Squid Domain-Allowlist Proxy"]
    end

    GW --> Auth & Console & Cap
    GW --> Plugin
    Auth & Cap --> Infra
    Cap -.->|"Smart Split Routing / Isolated Net"| Proxy & CLIWorker
    CLIWorker --> Proxy
    Plugin --> PluginPG & Egress
```

**Three Non-Negotiable Design Tenets**:
1. **A Razor-Thin Base**: The only platform "base" is `auth` (users + multi-tenancy + RS256 JWT issuance/revocation + coarse roles, ≤1,000 lines of Go). File storage, notifications, AI gateway, role grants, etc. are all peer-level capability services with no special privileges.
2. **The Contract Is the Interface**: A service's entire integration burden is verifying one mounted public key (`/pf/jwt.pub`); the platform's entire knowledge of a service is one `service.yaml` manifest.
3. **No Gate, No Go-Live**: Every service and plugin must pass the `pctl check --e2e` contract-test trio (`401` without token / `200` with valid token / `401` with tampered token).

---

## 2. Quickstart

### 2.1 One-Command Bootstrap (Docker Only)

```bash
git clone --recurse-submodules https://github.com/platfarmai/platfarm.git platfarm && cd platfarm
cp .env.example .env                          # defaults to bundled PostgreSQL, Redis, and MinIO
docker compose --profile bundled-db --profile bundled-s3 up -d --build
```

> **Pre-built Images (Path B, no Go toolchain needed)**: Download `pctl` from [pctl Releases](https://github.com/platfarmai/pctl/releases), run `pctl init`, and start `deploy/compose.release.yml`. See [Docker Compose Quickstart](docs/docker-compose-quickstart.md) and [Consuming Images](docs/consuming-images.md). To use external PostgreSQL/RDS or S3/OSS, update `.env` and omit the corresponding `--profile` flags.

Verify the running stack (dev seed accounts: `admin / admin123`, `alice / user123`):

```bash
# 1. Log in and obtain an access (2h) + refresh (30d) token pair
curl -s -X POST http://localhost:18000/auth/login \
  -H "Content-Type: application/json" -d '{"Username":"admin","Password":"admin123"}'

# 2. Call a protected service route (rejected with 401 at L1 gateway without a valid token)
curl -s http://localhost:18000/api/demo/me -H "Authorization: Bearer <accessToken>"

# 3. Public routes pass through without authentication
curl -s http://localhost:18000/api/demo/public/ping
```

### 2.2 Build `pctl` CLI (Once)

```bash
git submodule update --init --recursive   # if cloned without --recurse-submodules
go -C tools/pctl build -o pctl .          # use -o pctl.exe on Windows
```

### 2.3 Add a Service in 30 Seconds (API or Full-Stack)

```bash
# 1. Scaffold a first-party service (Go + Gin by default; or --lang rust | py | php)
./tools/pctl/pctl new svc-hello

# 2. (Optional) Need a CRUD admin UI? Copy the Inertia + Vue 3 + pf-ui scaffold and pair with pform + pfinertia
cp -r templates/web-inertia-vue services/svc-hello/web

# 3. Sync manifests → stages SDKs and generates gateway routes + Compose orchestration
./tools/pctl/pctl sync
docker compose up -d --build svc-hello && docker compose restart gateway

# 4. Run the in-container contract-test trio gate
./tools/pctl/pctl check --e2e
```

Guides: [Adding a Service](docs/adding-a-service.md) · [Inertia + Vue Admin Scaffold](templates/web-inertia-vue/README.md) · [Adding a Service on Path B](docs/adding-a-service-on-path-b.en.md).

### 2.4 Unified Admin Console & Sandboxed Plugins

- **Unified Admin Shell**: Open **`http://localhost:18000/platform/console/`** (or localhost debug port `http://localhost:18001`) and sign in with `admin / admin123` to inspect live service health, toggle services, tail container logs, review audit trails, and switch across embedded service consoles with seamless same-origin Cookie SSO.
- **Try Mock OAuth Login (zero external setup)**:
  ```bash
  curl -sL http://localhost:18000/api/oauth/mock/authorize
  curl -s -X POST http://localhost:18000/api/oauth/exchange \
    -H "Content-Type: application/json" -d '{"code":"<exchangeCode>"}'
  ```
- **Hot-Pluggable Sandboxed Plugins & Federated Marketplace**:
  ```bash
  ./tools/pctl/pctl install ./path/to/plugin/                # install from local dir OR self-contained OCI image (ghcr.io/org/plugin:v1)
  ./tools/pctl/pctl disable|enable|uninstall svc-plugin-x    # zero-downtime hot reload via Kong Admin :8001/config
  ```
  You can also browse federated registries, inspect green/yellow/orange permission tiers, and install plugins in one click from **`/platform/console/` → Plugin Marketplace**. See **[platfarmai/demos](https://github.com/platfarmai/demos)** for incubating vertical plugins and **[platfarmai/platfarm-cms](https://github.com/platfarmai/platfarm-cms)** for graduated standalone suites.

---

## 3. Built-In Capabilities & Full-Stack Ecosystem

### 3.1 Base & 13 Core Capability Services

| Domain | Service ID | Mount Path | Stack / UI | Responsibility |
| :--- | :--- | :--- | :--- | :--- |
| **Identity Base** | `auth` | `/auth` | Go | Authentication, multi-tenancy, RS256 JWT issuance/rotation/Redis revocation, JWKS, service tokens |
| **Identity & Access** | `svc-users` | `/api/users` | Go + Inertia Vue | Self-registration, email verification, password reset, TOTP 2FA, account center & user admin UI |
| | `svc-oauth` | `/api/oauth` | Go | Federated login providers (GitHub / WeChat / local Mock OAuth) |
| | `svc-grants` | `/api/grants` | Go + Inertia Vue | Centralized per-service business role assignment driven by manifest `roles` vocabularies |
| **Governance & Billing** | `svc-config` | `/api/config` | Go + Inertia Vue | Multi-tenant hot config & AES-GCM secret vault with two-way **Nacos / Apollo** interoperability |
| | `svc-audit` | `/api/audit` | Go + Inertia Vue | Multi-tenant cluster-wide append-only compliance audit ledger across console & services |
| | `svc-billing` | `/api/billing` | Go + Inertia Vue | Multi-tenant credit wallet & idempotent atomic metering/charging ledger (`FOR UPDATE`) |
| **Core Capabilities** | `svc-file` | `/api/file` | Go | MinIO/S3 presigned upload/download, ownership checks, leader-locked orphan sweeper, AES-GCM encryption |
| | `svc-notify` | `/api/notify` | Go + Inertia Vue | Unified email / webhook / inbox delivery via two-phase lease outbox with exponential backoff |
| | `svc-jobs` | `/api/jobs` | Go + Inertia Vue | Async job queue & Cron scheduler with two-phase lease delivery and crashed-worker recovery |
| | `svc-openapi` | `/api/openapi` | Go + Inertia Vue | Partner app credentials, scope enforcement, and Loki-backed daily quota metering |
| | `svc-data` | `/api/data` | Go | Zero-code multi-dataset webhook ingestion (HMAC-SHA256) and OpenAPI record distribution |
| | `svc-demo` | `/api/demo` | Python | Reference FastAPI service demonstrating public/protected routes, OpenAPI scopes, and inline UI |
| **AI Foundation** | `svc-ai` | `/api/ai` | Go + Inertia Vue + xterm.js | **Dual-Engine AI Center**: (1) API Gateway (Anthropic ↔ OpenAI conversion + **per-Provider direct/proxy split routing**); (2) CLI Mode (on-demand install for `claude`/`codex`/`agy`/`grok`, embedded **Web Console PTY login terminal**, persistent across container upgrades, serial task queue) |

### 3.2 Shared SDKs & Project Templates

| Module | Path | Description |
| :--- | :--- | :--- |
| **Go Auth SDK** | [`sdk/go/pfauth`](sdk/go/pfauth) | RS256 public-key verification, multi-key rotation, and On-Behalf-Of user extraction |
| **Go ORM SDK** | [`sdk/go/pform`](sdk/go/pform) | GORM wrapper (seamless PostgreSQL + pure-Go in-memory SQLite for tests), dual SQL/AutoMigrate runner, generic `Repo[T]` |
| **Go Inertia SDK** | [`sdk/go/pfinertia`](sdk/go/pfinertia) | Gin + Inertia.js server adapter, Vite manifest asset mounting, partial reloads, and HttpOnly flash messages |
| **Observability & Crypto** | [`sdk/go/metrics`](sdk/go/metrics) · [`otelx`](sdk/go/otelx) · [`sdk/js`](sdk/js) | Prometheus metrics & OTLP tracing helpers; browser WebCrypto transparent decryptor (`pfInstallFetch`) |
| **Polyglot Auth SDKs** | [`sdk/py`](sdk/py) · [`sdk/php`](sdk/php) · [`sdk/rust`](sdk/rust) | Canonical 6-step JWT verification libraries for Python, PHP, and Rust |
| **Scaffolds & UI** | [`templates/`](templates) | `go` / `rust` / `py` / `php` service templates + [`web-inertia-vue`](templates/web-inertia-vue) / [`web-vue`](templates/web-vue) + built-in `pf-ui` kit |

---

## 4. Platform Contract Reference

**Guarantee: Services, plugins, and frontends that depend solely on this contract work across platform versions.**

### 4.1 Identity API (`/auth`)

| Endpoint | Purpose |
| :--- | :--- |
| `POST /auth/login` | Username/password login → `access` (2h) + `refresh` (30d) pair (plus optional `dataKey` and `pf_access` SSO cookie) |
| `POST /auth/refresh` | Refresh rotation (immediately revokes the consumed refresh token) |
| `POST /auth/logout` | Revokes the active token (and optional refresh token) and clears SSO cookies |
| `GET /auth/me` | Returns current authenticated identity |
| `GET /auth/.well-known/jwks.json` | Publishes active and transitional RS256 public keys (JWKS) |
| `POST /auth/service-token` | `client_credentials` → 5-minute service token for inter-service and plugin calls |
| `POST /internal/auth/*` | Internal network only: `external-login`, `bind-external`, `introspect` |

- **JWT Claims**: `tokenId / tokenType(access|refresh|service|app) / userId / username / role(admin|user) / tenantId / svc / scopes / iss="pf-auth"`.
- **Service Verification Convention**: Read `Bearer` → verify RS256 signature against mounted `/pf/jwt.pub` → check `tokenType` → extract identity & `tenantId` → return `401` on any failure → propagate `X-Request-Id`. On-Behalf-Of (OBO) calls: `Authorization: Bearer <service token>` + `X-PF-User-Token: <user JWT>`.

### 4.2 Service Manifest (`service.yaml` / `plugin.yaml`)

Self-describing service contract: `mount.path` (reserved prefixes `/auth /platform /internal /docs` are forbidden), `public_routes`, `admin_routes`, `limits.rate_per_minute`, `auth.accept_service_tokens`, `data.database` (`pf_` prefix enforced), `admin_ui`, `roles / exposes / calls / open_api`, `crypto.encrypt_response`. Third-party plugins add `trust / source.image+digest / permissions.egress / resources`. Full schema: [architecture-v2.md §3](docs/architecture-v2.md).

### 4.3 `pctl` Command Surface

| Command | Purpose |
| :--- | :--- |
| `init [dir]` | Bootstrap Path B (image-only) directory: generates `.keys/` and minimal `gateway/kong.yml` |
| `new <id> [--lang go\|rust\|py\|php]` | Scaffold a first-party service (Go default) and stage its language SDK |
| `sync` | Validate manifests → generate `gateway/kong.yml` (with multi-host `*_UPSTREAMS`), `docker-compose.services.yml`, `docs/index.json` & stage `services/*/sdk/` |
| `reload` | Reload Kong declarative routes in-memory with zero downtime via Admin API `:8001/config` |
| `check [--e2e]` | Validate manifests & SDK drift; with `--e2e`, run contract tests inside live containers |
| `list` | Inspect all services/plugins (trust tier, state, rate limits) |
| `serve` | Run the admin console backend server (inside the `console` container) |
| `install / enable / disable / uninstall [--purge] / upgrade` | Manage sandboxed third-party plugin lifecycle |
| `market search / info / install / audit` | Search plugin marketplace, inspect permission scores, and audit revocations |
| `backup [--schedule] / restore` | Snapshot and restore platform databases, keys, and plugin credentials |
| `rotate-keys` | Rotate RS256 signing keys seamlessly (retains previous public keys in `.keys/jwks-extra`) |
| `release list / deploy / rollback` | Track and roll back first-party service image digests |

---

## 5. Repository Layout & Platform Rules

```text
docker-compose.yml            Base stack (auth / console / postgres / redis / minio / observability)
docker-compose.services.yml   [Generated] gateway + plugin-pg + all services & plugin sandbox networks
gateway/kong.yml              [Generated] Kong declarative routes, JWT auth, rate limits & Lua plugins
platform/auth/                The sole identity base (Go)
platform/ui/                  Unified pf-ui design system (CSS tokens + Web Components + Tailwind utilities)
sdk/                          Shared SDKs (go: pfauth/pform/pfinertia/metrics/otelx · js · py · php · rust)
services/<id>/                First-party services (service.yaml + source + web/ + tests/contract/)
templates/                    Polyglot service scaffolds (go/rust/py/php) & UI scaffolds (web-inertia-vue/web-vue)
tools/pctl/                   Platform CLI & admin console server (Git submodule platfarmai/pctl)
deploy/                       Release compose, Postgres init SQL, Grafana/Prometheus/Loki & K8s manifests
specs/                        Change-proposal workflow (001 ~ 029)
docs/                         Architecture ADRs, tutorials, UI specs & operations guides
```

**Four Hard Engineering Rules**:
1. **Never hand-edit generated files**: Update `service.yaml` and run `pctl sync` (enforced by CI drift checks).
2. **One service, one database**: Each service connects exclusively to its own `pf_*` database; cross-service data flows through APIs.
3. **Contract-test trio is mandatory**: Any service failing no-token `401` / valid `200` / tampered `401` is rejected.
4. **Stateless containers**: Persist state only in the service's own DB, S3, or Redis so any service can `--scale` horizontally.
