# PlatFarm — AI Agent & Developer Reference Blueprint (`AGENTS.md`)

> Canonical architecture, capability catalog, ORM (`pform`), and Admin UI (`pfinertia` + Vue 3 + `pf-ui`) guide for building services and standalone plugins on **PlatFarm**.

---

## 1. Core Architecture & Boundaries

- **Single Public Ingress (Rust Pingora Default)**: Hardened **Cloudflare Pingora Rust gateway (`pf-gateway`)** is the default and recommended engine (`:18000` public HTTP, `:8001/config` atomic `ArcSwap` zero-downtime hot-reload, `~6 MiB` RSS, `<1ms` P50 latency, 140s graceful drain, native compiled RS256 JWT / Redis revocation / rate-limit / HKDF+AES-256-GCM response encryption). Fully drop-in compatible with `gateway/kong.yml`; set `PF_GATEWAY_ENGINE=kong` only when explicitly falling back to `kong:3.9`. Every service runs on internal `:8080` behind gateway JWT verification.
- **Keep the Base Clean**:
  - `E:\work\platfarm` (`platfarmai/platfarm`) holds ONLY universal, domain-agnostic foundation services (`services/svc-*`).
  - **Vertical business apps & domain plugins** MUST live in **standalone project directories/repositories** (or `E:\work\demos\incubating\*` during incubation) and mount onto PlatFarm via `pctl install <dir|oci-image>`, `pctl market install <id>`, or `.env` `PF_SERVICES_DIR=services:../my-project`.

---

## 2. Do Not Rebuild: Built-In Foundation Services & Official Plugins

### 2.1 13 Built-In Foundation Services (`E:\work\platfarm`)

| Capability | Service | Mount | Key Notes |
| :--- | :--- | :--- | :--- |
| Identity / Tenants / SSO / RS256 JWT | `auth` | `/auth`, `/oauth` | Issues 2h `access` tokens, internal `service` tokens (`client_credentials`), and partner `app` tokens |
| User Profile / TOTP 2FA | `svc-users` | `/api/users` | User directory, password reset, MFA |
| Social, Custom OIDC & Web3 Wallet Auth Broker | `svc-oauth` | `/api/oauth` | Built-in **Google, Discord, Facebook, GitHub, WeChat, Feishu** + zero-code custom OAuth2/OIDC + **non-custodial Web3 Wallet Login (EVM EIP-4361 SIWE `secp256k1` & Solana `Ed25519` SIWS + account binding)** + allowlisted external URL/DApp redirect broker (HMAC-SHA256 + AES-256-GCM) |
| Cross-Service RBAC Grants | `svc-grants` | `/api/grants` | Assigns `roles.vocabulary` declared in each service manifest |
| Dynamic Config & Secret Vault | `svc-config` | `/api/config` | PostgreSQL + AES-256-GCM vault; two-way Nacos (`/v1/cs/configs`) & Apollo (`/configs/...`) interop |
| Compliance Audit Trail | `svc-audit` | `/api/audit` | Cluster-wide append-only audit log (`exposes.scopes: [read, write]`) |
| Multi-Tenant Wallet & Metering | `svc-billing` | `/api/billing` | Row-locked (`FOR UPDATE`) credit ledger, idempotent charging, & opt-in policy-driven two-phase holds (`Hold / Capture / Release`, `BILLING_HOLDS_ENABLED`, `exposes.scopes: [read, charge, hold]`) |
| Presigned S3 / MinIO Storage | `svc-file` | `/api/file` | Presigned upload/download; never store uploaded files on container local disk |
| Transactional Notifications | `svc-notify` | `/api/notify` | Email, Webhook, and in-app notifications |
| Cron & Lease-Based Async Jobs | `svc-jobs` | `/api/jobs` | Distributed lease-based scheduler (`FOR UPDATE SKIP LOCKED`), safe across multi-host replicas |
| Partner OpenAPI Quota Gateway | `svc-openapi` | `/api/openapi` | AppKey management & rate-limiting alongside `open-gateway` |
| Webhook & Event Ingestion | `svc-data` | `/api/data` | High-throughput external webhook/event receiver |
| Dual-Engine AI Center (API + CLI) | `svc-ai` + `ai-cli-worker` | `/api/ai` | Multi-provider LLM gateway (domestic direct × overseas proxy split-routing) + persistent Web PTY CLI sandbox (`--profile ai-cli`) |

### 2.2 Ready-to-Install Official Plugins (`platfarmai/market-index` & `platfarmai/demos`)

- **`svc-mesh`** (`E:\work\demos\incubating\svc-mesh`, `/api/mesh`): Zero-sidecar **Agent Mesh** control plane & runtime — auto-discovers cluster `mcp_tools` (`PF_MCP_CATALOG`), exposes **MCP JSON-RPC 2.0 Streamable HTTP** (`/api/mesh/mcp`) + **Google A2A Agent Cards & Delegation** (`/api/mesh/a2a/tasks`), and enforces 4-layer guardrails (OBO tenant + least-privilege scope, `X-PF-Mesh-Hop` loop breaker, per-run credit budget cap, and Human-in-the-Loop high-risk tool approval).
- **`svc-pay`** (`E:\work\demos\incubating\svc-pay`, `/api/pay`): Unified Collect, Refund (anti-over-refund two-phase lock), Transfer/Payout, and Active Query across **Stripe, PayPal, WeChat Pay v3, Alipay, EPay, and Sandbox**.
- **`svc-sub`** (`E:\work\demos\incubating\svc-sub`, `/api/sub`): SaaS subscription plans (`free / pro / team`), tenant entitlement periods, batch coupon / redeem code (`PF-XXXX-XXXX`) generator & atomic redemption, bridging `svc-pay` ↔ `svc-billing`.
- **`svc-rag`** (`E:\work\demos\incubating\svc-rag`, `/api/rag`): Multi-tenant knowledge base chunking, dual embeddings (`svc-ai`/OpenAI + local 256-dim hash fallback), and BM25 × Cosine Vector RRF hybrid retrieval.
- **`svc-scout`** (`E:\work\demos\incubating\svc-scout`, `/api/scout` v0.2): Compliant web & news intelligence engine — Clean Markdown Readability extractor, RSS/Atom/Sitemap + Octoparse-style `list_detail` pipelines, `sinceId` incremental cursors, source tags/lang/keyword matching, cross-source content-hash dedup, `scout.item.created` realtime item events, multi-replica built-in scheduler, write RBAC, `robots.txt` & daily quota guardrails (halts immediately on anti-bot challenges without bypass), optional `SCOUT_BROWSER_URL` SPA render bridge, and auto-sync into `svc-rag` / `svc-mesh` MCP tools.
- **`svc-realtime`** (`E:\work\demos\incubating\svc-realtime`, `/api/realtime`): Unified multi-protocol connection & push gateway — SSE (`Last-Event-ID`), full-duplex WebSocket, native TCP (NDJSON + 4-byte length-prefixed), gRPC streaming/RPC, and QUIC streams sharing one multi-tenant Hub, Presence/Rooms, upstream HTTP RPC dispatch, Redis Pub/Sub fanout, and zero-dep `pf-realtime.js` browser client.
- **`svc-edge`** (`E:\work\demos\incubating\svc-edge`, `/api/edge`): Zero-VPN Konnectivity-style outbound HTTPS/WSS 443 reverse application connector & capability load-balancer (`--agent --expose ollama=http://127.0.0.1:11434`, zero UDP hole-punching, zero L3 TUN lateral movement; complements `pctl backbone` + `deploy/backbone/` L3/L4 WireGuard/relay mesh for self-owned global cloud nodes).
- **`svc-io`** (`E:\work\demos\incubating\svc-io`, `/api/io`): Crash-healing async batch Import & Export center (native zero-CGO `.xlsx` / BOM-CSV / JSONL) tightly integrated with `svc-file` presigned S3/MinIO storage, downloadable failed-row error reports, and `svc-realtime` progress push.
- **`svc-crypto`** (`E:\work\demos\incubating\svc-crypto`, `/api/crypto`) + `sdk/go/pfcrypto`: Bi-directional API payload encryption (ECDH P-256 / PSK + HKDF-SHA256 + AES-256-GCM), zero-code full-ciphertext gateway tunnel (`POST /api/crypto/tunnel`), anti-replay nonce guard, smooth key rotation, and **North-South encrypted × East-West internal plaintext zero-overhead fast path**.
- **`svc-chain`** (`E:\work\demos\incubating\svc-chain`, `/api/chain`): 100% non-custodial multi-chain RPC failover pool (`Ethereum / Base / Arbitrum / Optimism / Polygon / BSC / Solana`), pure-Go ABI `ownerOf`/`balanceOf`/ENS resolver, and Reorg-safe block checkpoint & event log indexer.
- **`svc-nftmail`** (`E:\work\demos\incubating\svc-nftmail`, `/api/nftmail`): Ownership-routed NFT & Web3 E2EE mailbox — messages addressed to NFT handles (`bayc-8888@...`) dynamically follow live `ownerOf` holders via `svc-chain`, with Token-Gated allowlists, `svc-billing` micro-postage staking (refund on accept / slash on spam), and `svc-file` ECDH P-256 + AES-256-GCM ciphertext storage.
- **`svc-dex`** (`E:\work\demos\incubating\svc-dex`, `/api/dex`): 100% non-custodial multi-chain AMM/aggregator swap router + zero-gas EIP-712 (`secp256k1`) & Solana (`Ed25519`) off-chain signed orderbook (CLOB) outputting unsigned atomic settlement calldata with `svc-mesh` HITL approval gates.
- **`svc-domains`** (`E:\work\demos\incubating\svc-domains`, `/api/domains`): Multi-tenant custom domains + Cloudflare for SaaS automated TLS lifecycle + Theme/SEO host resolver (loads CF credentials dynamically from `svc-config` with zero plaintext secrets in DB).
- **`svc-seo`** (`E:\work\demos\incubating\svc-seo`, `/api/seo`): 3-in-1 SEO indexing push (`IndexNow` + hosted `<key>.txt`, `Google Indexing API v3` / Sitemap Ping, `Facebook Graph OG Scrape`), multi-platform server-side conversion CAPI (`GA4 MP`, `Google Ads Data Manager`, `Bing UET CAPI`, `Meta CAPI`), and per-customer step-by-step foreground `dwell_ms` timeline + `svc-ai` CRO diagnosis — zero-PII SHA-256 hashing, AdBlock-immune `/api/seo/public/init.js`, `Hub / Relay` dual-mode, and smart `svc-ads` mirror.
- **`svc-lottery`** (`E:\work\demos\incubating\svc-lottery`, `/api/lottery`): Daily free lucky draw & weighted prize wheel engine — atomic anti-oversell stock locks, idempotent cross-plugin ticket grants (`POST /api/lottery/tickets/grant`), and zero-duplicate-wallet coin fulfillment via `svc-billing`.
- **`svc-affiliate`** (`E:\work\demos\incubating\svc-affiliate`, `/api/affiliate`): Affiliate & referral commission hub — `?ref=` attribution, self-referral & salted-IP 24h velocity anti-fraud, signup/first-order/bps commissions, refund cooldown `clawed_back` guard, crediting `svc-billing` coins & `svc-lottery` draw tickets.
- **`svc-bounty`** (`E:\work\demos\incubating\svc-bounty`, `/api/bounty`): Creator UGC video bounty hub — `#PF-XXXXXX` anti-spoof claim tags, multi-platform canonical video deduplication (`YouTube / TikTok / X / FB / IG`), compliant public JSON-LD/oEmbed metrics inspection (halting cleanly on anti-bot walls for manual proof review), and cumulative like/share tier differential coin & draw payouts.
- **`svc-reviews`** (`E:\work\demos\incubating\svc-reviews`, `/api/reviews`): Trustpilot reputation & verified review reward hub — zero-iframe cached storefront widget with Schema.org `AggregateRating` JSON-LD, zero-PII post-order AFS/Invitation API links, constant-time webhook/API sync, and verified order review coin & draw payouts.
- **`svc-catalog`** (`E:\work\demos\incubating\svc-catalog`, `/api/catalog`): Domain-agnostic SKU catalog + zero-float micros integer pricing + tiered discounts + HMAC-SHA256 signed time-limited quotes + oversell-safe atomic stock reservation/release + `svc-scout` ingest + `svc-io`/`svc-file` batch import/export & media archival + `svc-pay` checkout handoff.
- **`svc-connect`** (`E:\work\demos\incubating\svc-connect`, `/api/connect`): Unified 3rd-party platform connector & shared token/webhook hub for **WeChat MP, WeCom / WeChat KF, Feishu / Lark, and Discord** — zero-secret DB (`svc-config` on-demand resolution), single-flight distributed `access_token` sharing, unified single-URL webhook verification/AES-CBC/Ed25519 decryption & event-type fan-out router, authenticated proxy with auto-retry on `40001`/`401`, and common actions (WeChat custom menus, template pushes, Feishu cards/messages, Discord messages).
- **`svc-relay`** (`E:\work\demos\incubating\svc-relay`, `/api/relay`): Omnichannel message relay unifying **WeChat KF** (`sync_msg` cursor + `send_msg`), **Feishu Bot** (including group-thread bidirectional bridge & interactive card callbacks), **Discord Bot**, embeddable **Web LiveChat** (`widget.js` + HMAC visitor sessions + `svc-realtime`), and webhooks via `svc-connect`, `svc-realtime`, `svc-file`, and `svc-config`, with configurable downstream forward rules.
- **`svc-desk`** (`E:\work\demos\incubating\svc-desk`, `/api/desk`): Omnichannel support agent & SLA fulfillment workbench — agent presence/skills/least-loaded auto-routing/claim pool, unified inbox replying through `svc-relay`, AI Copilot reply drafts via `svc-rag` + `svc-ai`, SLA fulfillment tickets with mandatory `svc-file` proof gate, guest capability-token tracking, and `svc-pay` proportional refund (`approval_required: true` in `mcp_tools`).
- **`svc-cms`** (`E:\work\platfarm-cms`, `/api/cms`): Editorial CMS with `admin / editor / author` roles & publish workflow.
- **`svc-ads`** (`E:\work\platfarm-ads`, `/api/ads`): Multi-site first-party telemetry, funnel/purchase attribution & paid-search command center — multi-site Portfolio Overview (`/api/ads/portfolio` + multi-currency normalization), session aggregation + interactive animated replay (auto-classifying AdBlock / Cloudflare Zaraz blocks as non-errors), live Google Ads spend/search-terms/quality-score/impression-share/bidding/keyword/negative controls with hard `daily_budget_cap` guardrails, automatic & 1-click Google Ads `IP_BLOCK` click-fraud shield (14d paid-IP tracking, `engaged_human` signal, first-click bot guard & whitelist), 6h/daily/weekly/monthly HMAC-signed Feishu Interactive Card scheduled reports with **3-layer anti-hallucination SEM AI guardrails** (per-site business context, 24h vs all-time IP split, small-sample guard & deterministic output validator), AGY `agent-worker` ROAS/CRO diagnosis, server TTL cache, and `pfads_` read-only API keys.
- **`svc-gitpulse`** (`/api/gitpulse`), **`svc-vision`** (`/api/vision`): Available via `pctl market search` or [https://platfarmai.github.io/market-index/](https://platfarmai.github.io/market-index/).

---

## 3. Scaffolding a New Service or Standalone Project

### Full-Stack Go + ORM (`pform`) + Inertia Vue 3 (`pfinertia` + `pf-ui`) — Recommended Default

```bash
# Generate into an external project repo (keeps E:\work\platfarm clean, stages ./sdk/* automatically):
E:\work\platfarm\tools\pctl\pctl.exe new svc-<name> --full --out E:\work\<my-project>\svc-<name>

# Or minimal API-only service (Go / Rust / Python / PHP):
E:\work\platfarm\tools\pctl\pctl.exe new svc-<name> --lang go --out E:\work\<my-project>\svc-<name>

# Strangler-Fig migration parity check (strict-type JSON diff between legacy & PlatFarm Go):
go run ./tools/pf-diff --legacy http://127.0.0.1:3000 --platfarm http://127.0.0.1:18000 --paths "/api/items"
```

---

## 4. Standard Go ORM Integration (`github.com/platfarmai/sdk/go/pform`)

Located at `sdk/go/pform` (auto-staged into `./sdk/pform` by `pctl new` / `pctl sync`):

1. **Zero-CGO Dual Driver + Single-DB Multi-Schema Auto-Isolation**:
   - `dsn := pform.MustEnvDSN("<SVC>_DATABASE_URL")` (or `pform.EnvDSN(...)`):
     - By default, all services in a PlatFarm instance share the single root `DATABASE_URL`, and `pctl` injects `PF_SHARED_DATABASE_URL` + `PF_DB_SCHEMA=svc_<name>` (`?search_path=svc_<name>`).
     - `pform.Open(dsn)` automatically executes `CREATE SCHEMA IF NOT EXISTS "svc_<name>"` on startup — **zero manual `CREATE DATABASE` required**, while keeping `schema_migrations` and tables 100% isolated per service!
     - If `<SVC>_DATABASE_URL` is explicitly set in `.env`, that dedicated database overrides the shared DB seamlessly.
2. **Multi-Host Safe Append-Only Migrations (`specs/015`)**:
   - Place `001_init.sql`, `002_xxx.sql` in `migrations/` and embed via `//go:embed migrations/*.sql`.
   - Call `pform.MigrateSQL(db, migrationsFS, "migrations")` on startup:
     - On PostgreSQL: acquires a dedicated connection `pg_advisory_lock` so multi-replica / multi-host startups never race on DDL.
     - On SQLite (`:memory:` unit tests): automatically adapts PostgreSQL `BIGSERIAL PRIMARY KEY`, `TIMESTAMPTZ`, `JSONB`, and `NOW()` so unit tests run with `CGO_ENABLED=0 go test ./...` in milliseconds without Docker!
3. **Generic Eloquent-Style Repository (`pform.Repo[T]` & Fail-Closed Multi-Tenant `pform.TenantRepo[T]`)**:
   - `repo := pform.NewRepo[Order](db)` provides `Find(ctx, id)`, `FirstWhere`, `All`, `Create`, `Save`, `Updates`, `Delete`, `Exists`, `Count`, `Paginate(ctx, page, perPage, scopes...)`, and transactional `repo.WithTx(tx)` inside `pform.Transaction(ctx, db, fn)`.
   - For multi-tenant tables (`tenant_id`), prefer `trepo := pform.NewTenantRepo[Order](db)` paired with `ctx = pform.WithTenantID(ctx, claims.TenantId)` to enforce fail-closed tenant isolation across all queries, updates, and deletes.
   - **Portable PostgreSQL × SQLite Helpers**: use `pform.RawJSON` for `JSONB`/`TEXT` columns, `pform.LockForUpdate(tx)` for dialect-safe `SELECT ... FOR UPDATE`, `pform.IsUniqueViolation(err, substr...)` / `IsForeignKeyViolation` / `IsCheckViolation` for constraint mapping, and `pform.QualifyColumn("tbl", "col")` inside `ON CONFLICT DO UPDATE` expressions (avoids PostgreSQL `SQLSTATE 42702` ambiguous column errors that SQLite silently accepts).
4. **Inter-Service Client SDK (`sdk/go/pfclient`)**:
   - `cli := pfclient.FromEnv()` automatically caches and refreshes `client_credentials` `service` tokens (`/auth/service-token`), exposes `InvalidateToken()` for custom raw-HTTP 401 retries, propagates `X-Request-Id`, `X-PF-User-Token` (OBO), & `X-PF-Mesh-Hop` / `X-PF-Mesh-Trace`, and provides typed helpers (`ConfigNamespace`, `ConfigList`, `ConfigWatch`, `ConfigUpsert`, `ConfigDelete`, `BillingWallet`, `BillingCharge`, `BillingTopup`, `AuditRecord`, `NotifySend`, `JobsEnqueue`, `PayCreateOrder`, `RealtimePush`, `MeshDelegate`, `MeshCallTool`, `FileUploadBytes`, `FileDownloadBytes`).

---

## 5. Standard Vue 3 Admin UI Integration (`pfinertia` + `@inertiajs/vue3` + `pf-ui`)

Located at `sdk/go/pfinertia` + `templates/web-inertia-vue` (auto-wired by `pctl new --full`):

1. **Manifest Declaration (`service.yaml` / `plugin.yaml`)**:
   ```yaml
   admin_ui:
     path: /console
     embed: true       # Embedded inside PlatFarm Console via same-origin Cookie SSO (never pass JWT in URL)
     title: "业务管理"
   ```
2. **Go Server Side (`sdk/go/pfinertia`)**:
   ```go
   //go:embed all:web/dist
   var distFS embed.FS

   subFS, _ := fs.Sub(distFS, "web/dist")
   inertia := pfinertia.New(pfinertia.Config{
       RootTitle: "业务管理台",
       BasePath:  "/api/<name>/console",
       DistFS:    subFS,
       EntryName: "src/main.js",
       HeadHTML:  pfinertia.DefaultPFUIHead, // Loads /platform/ui/v1/{pf-ui.css,tw.css,pf-ui.js}
   })
   inertia.MountConsole(r, func(c *gin.Context) { // Mounts /assets/* + GET /console & /console/
       inertia.Render(c, "Console/Index", pfinertia.Props{
           "items": pfinertia.LazyOnVisit(func(ctx *gin.Context) (any, error) {
               return repo.All(ctx.Request.Context())
           }),
       })
   })
   ```
   - For multi-route consoles (`/console/items/:id`, etc.), use `grp := inertia.ConsoleGroup(r)` (mounts static Vite assets + `Middleware()`) and register sub-routes on `grp`. When `GET /console/*` is listed in `mount.public_routes`, verify either `Authorization` Bearer or the same-origin `pf_access` cookie via `pfauth.Verify` inside `ShareFunc`.
   - Mutations (`POST`/`PATCH`/`DELETE`) use `inertia.SetFlash(c, "success", "...")` or `inertia.SetValidationErrors(c, map[string]string{...})` followed by `inertia.Redirect(c, "/api/<name>/console")` (`303 See Other`).
3. **Frontend Side (`web/vite.config.js` & Vue 3)**:
   - `base: "/api/<name>/console/"`, `build: { outDir: "dist", manifest: true, rollupOptions: { input: "src/main.js" } }`.
   - Configure Vue compiler `isCustomElement: (tag) => tag.startsWith("pf-")`.
   - **UI Rule**: Always use `pf-ui` Web Components (`<pf-topbar>`, `<pf-button>`, `<pf-badge>`, `<pf-alert>`, `.pf-card`, `.pf-table`, `.pf-form`) + platform `pf-ui.css` / `tw.css`. Do NOT bundle heavy third-party UI frameworks (Element Plus / Ant Design Vue) so admin bundles stay ~50–80 KB.
   - Use `router.reload({ only: ["items"] })` for partial reloads paired with `pfinertia.LazyOnVisit`.
4. **Admin Console Unified UI Golden Rules (5 Mandatory Rules for All Consoles)**:
   - **Rule 1 — Tab-First Navigation**: Group distinct workflows (list vs. create/edit form vs. settings vs. docs/sandbox) under `.pf-tabs` / `.pf-tab` (and `.pf-subtabs` / `.pf-subtab` for multi-provider/channel selectors such as `svc-oauth`). Never stack multiple heavy forms and tables in one long vertical scroll.
   - **Rule 2 — Consistent Card Spacing**: Always wrap page content in `.pf-container` (16px vertical flex gap) and rely on `.pf-card + .pf-card` (16px) spacing. Never use hardcoded light-only wrappers like `bg-slate-50 text-slate-900` or `bg-white` that break dark mode (`<pf-theme-toggle>`).
   - **Rule 3 — Viewport-Bounded Pages (≤ 1 Screen Target)**: Whenever a page exceeds ~1 viewport height, split sections into tabs and wrap **every** `<table class="pf-table">` inside `<div class="pf-table-scroll">` (bounded height with sticky `thead`).
   - **Rule 4 — Uniform Native Form Controls**: All `input`, `select`, `textarea`, and `checkbox`/`radio` elements inherit unified design tokens from `platform/ui/v1/pf-ui.css` regardless of whether they sit inside `.pf-field` or inline toolbars. Do NOT mix custom Tailwind border overrides (`border-slate-300`) with raw unstyled controls; checkboxes/radios must stay compact (`16px × 16px`).
   - **Rule 5 — Multi-Column KPI Cards (Never 1-per-Row)**: Render metric summaries using `.pf-kpi-grid` (`repeat(auto-fit, minmax(185px, 1fr))`) with `.pf-kpi` / `.pf-kpi-label` / `.pf-kpi-value` — never stack single-metric cards full-width one per row. Whenever `platform/ui/v1/pf-ui.css` changes, bump the `?v=` query parameter in `pfinertia.DefaultPFUIHead` to bust CDN/browser immutable caches.

---

## 6. Hard Production & Multi-Host Rules

1. **Single Database, Per-Service Schema Isolation**: A PlatFarm instance needs ONLY ONE PostgreSQL database (`DATABASE_URL`). Each service declares `data.database: pf_svc_<name>` (or `data.schema: svc_<name>`) and automatically isolates its tables inside its own PostgreSQL `Schema` (`?search_path=svc_<name>`), while allowing optional `<SVC>_DATABASE_URL` dedicated DB overrides at any time. Never query across another service's schema.
2. **Stateless Containers**: Never persist business files or encryption keys on local container filesystem (`/data/*.key`). Store files in `svc-file` (S3/MinIO) and cluster secrets in `svc-config` or DB-backed AES-256-GCM (`_pf_cluster_kv`).
3. **Zero-Downtime Operations, Default Pingora Gateway & Mandatory Blue-Green Cutover**: Default gateway engine is **Cloudflare Pingora (`pf-gateway`, `PF_GATEWAY_ENGINE=pingora`, prebuilt `ghcr.io/platfarmai/gateway:latest`; set `PF_GATEWAY_ENGINE=kong` only for legacy Kong 3.9 fallback)**. Use `pctl install <dir|image>`, `pctl enable|disable <id>`, and `pctl reload` (dry-runs via `:8001/config?check_only=true` then atomically swaps gateway memory without restarting containers). For production service binary/image upgrades, **NEVER** overwrite `:latest` in place or run bare `docker compose up -d --force-recreate` directly (causes 2–5s gateway `502` outages or exposes untested builds). Always deploy through [`deploy/deploy-blue-green.sh`](deploy/deploy-blue-green.sh): verify SHA-256 → build `:candidate-<ts>` → boot isolated GREEN container (no DNS alias yet) → pass strict `/healthz` + route HTTP 200 smoke checks → attach GREEN to Docker DNS alias (`--alias <service>`) & wait > gateway DNS TTL (6s) → recreate Compose BLUE container with 0ms 502 → drain & retire GREEN while keeping `:prev-<ts>` for instant rollback.
4. **Outbound Proxy**: Overseas APIs (`Stripe`, `OpenAI`, `GitHub`, etc.) use `runtime.outbound_proxy: optional` (first-party) or `permissions.egress: [...]` (third-party Squid allowlist auto-chained to `PF_OUTBOUND_PROXY`), while domestic endpoints (`*.cn`, WeChat Pay, Alipay) connect directly.
5. **Self-Contained OCI Image**: Always include `COPY service.yaml /.platfarm/plugin.yaml` (or `plugin.yaml`) and `/contract-test` in `Dockerfile` (and whitelist `!service.yaml` / `!plugin.yaml` in `.dockerignore` when ignoring `*`) so the image can be installed anywhere via `pctl install ghcr.io/<org>/<svc>:<tag>`.
6. **North-South Public Ciphertext × East-West Internal Plaintext**: Enforce API payload encryption (`svc-crypto` or `pfcrypto.Config{RequireExternalEncryption: true}`) ONLY on external public traffic arriving through Kong (`:18000`). Internal `core-net` microservice-to-microservice calls (direct private peers or RS256-verified `tokenType="service"` JWTs) automatically bypass encryption and response buffering to eliminate CPU and serialization overhead. See [`docs/architecture-overview.zh-CN.md`](docs/architecture-overview.zh-CN.md) for visual topology & logic diagrams.
7. **Inter-Service `client_credentials` Provisioning & Enum Contracts**: Any plugin calling sibling services via `pfclient` (`svc-billing`, `svc-lottery`, `svc-config`, `svc-notify`, etc.) MUST have its `service_clients` row registered in `auth`, `SVC_<NAME>_PF_CLIENT_ID` / `SECRET` + `GATEWAY_URL=http://gateway:8000` injected into runtime env, and strict contract enum alignment (e.g., `svc-lottery` `/tickets/grant` requires `source` ∈ `affiliate|bounty|reviews|admin|prize_extra_draw` plus `source_ref` and `idempotency_key`).
8. **Strict Default-Deny Public Edge + Internal Branded 404**: Public storefront Nginx edges MUST keep `location /` strictly default-deny (`error_page 404 =404 /__404; return 404;`) rather than proxying arbitrary paths to Kong, so newly added non-`/api/` gateway routes can never leak. Inside the `internal` `location = /__404` block, NEVER add `proxy_set_header` (which breaks Nginx inheritance of server-level `Host` / `X-Forwarded-Host`), and resolve site metadata on `"/"` in the storefront's `/__404` handler.
9. **Geo-Split Consent Mode v2, Hub-and-Spoke SEO/GEO & Read-Only CI Audits**: Every public HTML layout (home, product, guides, trust pages, 404) must emit Consent Mode v2 before `gtag('js')` / tracking snippets — default-`denied` + consent banner for EEA+UK+CH (`CF-IPCountry` 32-country set) and silent `granted` outside EEA, always sending `Vary: ..., CF-IPCountry` and `Cache-Control: private, no-cache` so CDN/proxies never leak consent states across regions. Multi-subsite networks under one parent brand should share a single `Organization @id` + `brand[]`, use `ItemList` on multi-SKU category pages vs `Product` on single-SKU pages, omit third-party aggregated ratings inside `Organization`/`Product` JSON-LD, link in a Hub-and-Spoke topology (parent site ↔ sub-sites, never full-mesh cross-subsite footer link farms), and keep automated audit scripts read-only by default (opt-in `--with-track` only).
10. **Clean-Worktree Production Builds & Strict Test Exit-Code Gate**: Never cross-compile or deploy a production binary directly from a dirty multi-agent working tree (uncommitted WIP template/code changes from parallel sessions can break embedded templates at runtime). Always commit only the targeted change, build & run `CGO_ENABLED=0 go test -count=1 ./...` inside a clean detached `git worktree`, and explicitly assert `$LASTEXITCODE -eq 0` on PowerShell (native command failures do not trigger PowerShell `$ErrorActionPreference = "Stop"` unless checked explicitly).
11. **PostgreSQL Query/Lock Safety & 3-Vendor Pre-Release Audit Gate**:
    - Never cast untrusted JSONB text (`(props->>'status')::int`) inside `WHERE` / `FILTER` clauses where PostgreSQL's planner can reorder predicates and abort on oversized integers; match fixed-width status codes as pure text regex (`~ '^5[0-9]{2}$'`) and wrap any `::int` projection in `CASE WHEN ... ~ '^5[0-9]{2}$' THEN ...::int ELSE 0 END`.
    - When holding a PostgreSQL session advisory lock on an acquired `*pgxpool.Conn` (`pg_try_advisory_lock`), execute ALL locked reads/writes through that same `lockConn` (never acquire a second pool connection while holding the lock, which deadlocks under `pool_max_conns=1` or high concurrency), and release the lock before non-locked follow-up writes.
    - Never slice multi-byte strings by byte index (`s[:n]`) before PostgreSQL UTF-8 writes; use `pfnet.ClipUTF8(s, maxBytes)`.
    - Always check `pfnet.IsTrustedIngressPeer(r.RemoteAddr)` before trusting `CF-Connecting-IP` / `X-Forwarded-For` / `CF-IPCountry`, and fail closed on bridge shared secrets (`X-PF-Bridge-Secret`) when configured.
    - Any production release requires unanimous **3-Vendor Pre-Release Audit Gate (`AGY × Codex × Claude`)** sign-off before Blue-Green cutover.
