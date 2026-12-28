<div align="center">

# PlatFarm

**Production-Grade Container Application Foundation & Plugin Ecosystem for the AI Era**  
*Turn AI-generated code, polyglot microservices, and third-party plugins into a secure, rock-solid, horizontally scalable system from Day 1*

[![CI](https://github.com/platfarmai/platfarm/actions/workflows/ci.yml/badge.svg)](https://github.com/platfarmai/platfarm/actions/workflows/ci.yml)
[![Release Images](https://github.com/platfarmai/platfarm/actions/workflows/release-images.yml/badge.svg)](https://github.com/platfarmai/platfarm/actions/workflows/release-images.yml)
[![Polyglot](https://img.shields.io/badge/Services-Go%20%7C%20Rust%20%7C%20Python%20%7C%20PHP-6366F1)](#61-track-1-scaffold-full-stack-or-polyglot-services-in-30-seconds)
[![AI Engine](https://img.shields.io/badge/AI%20Center-API%20Gateway%20%2B%20Web%20CLI%20PTY-10B981)](#1-why-platfarm)
[![Scale](https://img.shields.io/badge/Deploy-Single%20Node%20→%20Multi--Host%20→%20K8s-0EA5E9)](#5-multi-machine-deployment-zero-code-change-scaling)

**English** · [简体中文](README.zh-CN.md) · [**Visual Architecture & Logic Diagrams (ZH)**](docs/architecture-overview.zh-CN.md) · [Scaling & Proxy Guide](docs/scaling-and-proxy-guide.md) · [Technical Reference](docs/technical-reference.md) · [**Plugin Marketplace**](https://platfarmai.github.io/market-index/) · [Plugin Incubator (Demos)](https://github.com/platfarmai/demos)

</div>

---

## 1. Why PlatFarm?

LLMs can write a microservice in minutes, yet turning a dozen services into a **production-ready, monetizable, multi-machine platform** still takes months of rebuilding gateways, auth, OAuth brokers, RBAC, config servers, audit trails, billing ledgers, payment rails, anti-tamper API encryption, and admin dashboards.

**PlatFarm ships that entire 80% enterprise foundation out of the box so your team focuses purely on product logic:**

| Core Advantage | What You Get Out of the Box |
| :--- | :--- |
| **⚡ Cloudflare Pingora Rust Gateway (Default)** | Native Rust data plane (`pf-gateway`, default engine) delivering **`~6 MiB` RSS (-97.6% vs Kong's 255 MiB)**, **`0.85 ms` P50 single-hop latency**, atomic `ArcSwap` `<50ms` hot-reload, `140s` graceful drain, compiled RS256 JWT / Redis revocation / rate-limit / HKDF+AES-256-GCM response encryption — 100% drop-in compatible with `gateway/kong.yml` (`PF_GATEWAY_ENGINE=kong` instant fallback). |
| **🏢 13 Production Capability Services** | Multi-tenant identity, 2FA user center, **universal OAuth2/OIDC + non-custodial Web3 Wallet Login (Google / Discord / GitHub / WeChat / Feishu + EVM `EIP-4361 SIWE` & Solana `SIWS` + external URL/DApp HMAC/AES redirect broker)**, cross-service role grants, **hot config & secret vault (two-way Nacos / Apollo interop)**, compliance audit, credit wallet, S3 presigned files, notifications, crash-healing jobs, partner OpenAPI quotas, and webhook hub. |
| **🔐 North-South Ciphertext × East-West Plaintext** | Full-ciphertext anti-replay tunnel (`svc-crypto`) + native Go middleware (`sdk/go/pfcrypto` using ECDH P-256 / PSK + AES-256-GCM + Timestamp/Nonce replay guard). **External public traffic is encrypted against sniffing/replay, while internal `core-net` microservice calls automatically take a zero-overhead plaintext fast path.** |
| **🗄️ Single-DB Multi-Schema Auto-Isolation** | Requires only **one PostgreSQL database** (`DATABASE_URL`) per instance — `pform` automatically creates and isolates a dedicated schema (`?search_path=svc_<name>`) per service on startup, while still allowing seamless `<SVC>_DATABASE_URL` physical DB overrides for hot services. |
| **🤖 Dual-Engine AI & Zero-Sidecar Agent Mesh** | Combines an **LLM API Gateway** + **on-demand AI CLI Sandbox** (`Claude Code`, `Codex`, `Antigravity`, `Grok` via browser PTY) with **`svc-mesh` Agent Mesh** — auto-compiling microservice manifests into governed **MCP tools**, supporting **Google A2A** delegation, hop/budget circuit breakers, and Human-in-the-Loop approvals. |
| **🛡️ Zero-Trust Sandbox & Static Marketplace** | Single external gateway port (`:18000`); third-party plugins run in isolated L2 networks + dedicated DB + domain-allowlisted Squid proxies; static marketplace supports **CDN + Git Raw automatic failover** with ready-to-install `svc-pay`, `svc-crypto`, `svc-cms`, and more. |

---

## 2. Architecture Topology & Core Logic Diagrams

### 2.1 Overall Platform & Ecosystem Topology

```mermaid
flowchart TB
    User["Browsers / Mobile Apps / External Partners"] -->|":18000 Single Ingress (HTTPS / Encrypted Envelope)"| GW["Cloudflare Pingora Rust Gateway (Default · ~6 MiB RSS · <1ms P50 · RS256 Auth · Redis Revocation · Atomic Hot-Reload · Kong 3.9 Fallback)"]

    subgraph Core["Stateless Core Network core-net (East-West Plaintext Fast Path)"]
        Auth["auth Identity Core & console Unified Shell (Multi-Tenant Cookie SSO · Plugin Store)"]
        Suite["13 Built-In Services: Users · Universal OAuth Broker · Grants · Config(Nacos/Apollo) · Audit · Billing · File · Notify · Jobs · OpenAPI · AI"]
        Data[("Single PostgreSQL with Auto Per-Service Schemas (svc_*) + Optional Dedicated DB · Redis · S3/MinIO")]
    end

    subgraph AIAndProxy["Optional Isolated Profiles (--profile proxy / --profile ai-cli)"]
        CLI["ai-cli-worker Sandbox (On-Demand CLI Install + Browser PTY Login · Persistent Volume)"]
        Proxy["outbound-proxy Network (Domestic Direct × Overseas Proxy Split Routing)"]
    end

    subgraph Market["Hot-Pluggable Plugin Sandbox & Ecosystem (net-plugin-* & market-index)"]
        Plugin["Official & 3rd-Party Plugins (svc-pay · svc-crypto · svc-cms · Custom Apps)"]
        SandboxInfra[("Dedicated plugin-pg + Squid Domain Allowlist")]
    end

    GW --> Auth & Suite & Plugin
    Suite --> Data
    Suite -.->|"Isolated Dispatch / Smart Split"| CLI & Proxy
    CLI --> Proxy
    Plugin --> SandboxInfra
    SandboxInfra -.->|"Allowlist-Checked Chaining"| Proxy
```

### 2.2 Traffic Security Boundary: North-South Encrypted × East-West Zero-Overhead Plaintext

Public internet traffic faces packet capture and replay attacks, whereas internal `core-net` calls execute thousands of times per second inside an isolated container network. PlatFarm terminates payload encryption at the boundary so **internal service-to-service traffic incurs zero buffering and zero AES-GCM CPU cost**:

```mermaid
flowchart LR
    subgraph PublicNet["Untrusted External Network (North-South)"]
        ExtClient["Browser / Mobile App / Partner"]
    end

    subgraph Boundary["Ingress & Crypto Termination Boundary"]
        KongGW["Pingora / Kong Gateway :18000 (Injects X-Forwarded-*)"]
        Tunnel["svc-crypto Tunnel or pfcrypto.Middleware"]
    end

    subgraph InternalNet["Isolated Container Network core-net (East-West)"]
        SvcA["Service A (e.g. svc-pay / svc-order)"]
        SvcB["Service B (e.g. svc-billing / svc-audit)"]
    end

    ExtClient -->|"ECDH P-256 / PSK + AES-256-GCM + Nonce Replay Guard"| KongGW
    KongGW -->|"Enforces or Decrypts External Envelope"| Tunnel
    Tunnel -->|"Decrypted JSON"| SvcA
    SvcA -->|"Direct Private Peer or Verified RS256 service JWT → Plaintext Fast Path!"| SvcB
    SvcB -->|"Native JSON Response (Zero Buffer Copy / Zero Crypto CPU)"| SvcA
```

### 2.3 Data Isolation: Single-DB Multi-Schema Default + On-Demand Dedicated DB Split

```mermaid
flowchart LR
    Env["Single Root DATABASE_URL"] --> PCTL["pctl sync Injects PF_SHARED_DATABASE_URL + PF_DB_SCHEMA=svc_<name>"]
    PCTL --> DSN{"Explicit <SVC>_DATABASE_URL Set?"}
    DSN -->|"No (Zero-Ops Default)"| Shared["Shared DB ?search_path=svc_<name> · pform.Open Auto-Creates Schema"]
    DSN -->|"Yes (High-Throughput Split)"| Split["Zero-Code Override to Dedicated DB / RDS"]
    Shared & Split --> Lock["Per-(DB, Schema) pg_advisory_lock Safe Migrations · 100% Table Isolation"]
```

### 2.4 Universal OAuth2/OIDC & Allowlisted External URL Redirect Broker

```mermaid
sequenceDiagram
    autonumber
    participant User as Browser
    participant ExtApp as 3rd-Party External App (Optional)
    participant OAuth as svc-oauth (/api/oauth)
    participant IdP as Google / Discord / GitHub / WeChat / Feishu / Custom OIDC
    participant Auth as Platform auth Core

    User->>OAuth: Start Login (Default Internal SSO, or Allowlisted client_id + redirect_uri)
    OAuth->>IdP: Smart Egress Routing (Domestic Direct × Overseas via Outbound Proxy)
    IdP-->>OAuth: Standardized External Identity Profile
    alt Default Mode: In-System Application SSO
        OAuth->>Auth: POST /internal/auth/external-login
        Auth-->>User: Issue Same-Origin SSO Session
    else Broker Mode: External Allowlisted URL Redirect
        OAuth-->>ExtApp: 302 Redirect with AES-256-GCM Payload + HMAC-SHA256 Sig + One-Time Ticket
        ExtApp->>OAuth: Verify Locally or Exchange via POST /api/oauth/external/verify
    end
```

---

## 3. Built for Production Stability (6 Reliability Guarantees)

1. **Zero-Downtime Hot-Plugging (`<50ms`)**: Installing, toggling, or removing plugins attaches isolated networks dynamically and pushes routes to Kong in-memory (`:8001/config`) — **zero gateway restarts and zero dropped HTTP or streaming LLM connections**.
2. **Mandatory Blue-Green Contract Gate**: Every service or plugin must pass automated contract verification (unauthenticated `401` / valid `200` / tampered `401`) inside its live container before traffic cutover.
3. **Crash-Healing Async Queues**: Job and notification workers use **two-phase lease claiming** (`FOR UPDATE SKIP LOCKED`, network I/O strictly outside DB transactions) and reclaim tasks from crashed nodes within 2 minutes.
4. **Row-Locked Wallet & Anti-Over-Refund Payments**: `svc-billing` enforces `FOR UPDATE` row locks + mandatory `Idempotency-Key`; `svc-pay` uses two-phase refund reservation locks so concurrent retries never double-charge or over-refund.
5. **Dual High-Availability Fallbacks**: `svc-config` mirrors external Nacos / Apollo configs in local PostgreSQL; `pctl market` fetches plugin indexes from **GitHub Pages CDN first with automatic Git Raw failover**.
6. **Schema & Sandbox Blast-Radius Containment**: Core services isolate inside dedicated PostgreSQL schemas (splittable into dedicated DBs anytime), while third-party plugins are physically separated onto `plugin-pg` and capped by Cgroup limits.

---

## 4. Single-Machine Usage (Up and Running in 3 Minutes)

```bash
git clone --recurse-submodules https://github.com/platfarmai/platfarm.git platfarm && cd platfarm
cp .env.example .env
docker compose --profile bundled-db --profile bundled-s3 up -d --build
```

- **Unified Admin Console**: **`http://localhost:18000/platform/console/`** (seed admin: `admin / admin123`)
- Optional outbound proxy + browser AI CLI workbench (`Claude Code`, `Codex`, `Antigravity`, `Grok`):
  ```bash
  cp deploy/proxy/config.example.yaml deploy/proxy/config.yaml
  docker compose --profile bundled-db --profile bundled-s3 --profile proxy --profile ai-cli up -d --build
  ```

---

## 5. Multi-Machine Deployment (Zero-Code-Change Scaling)

| Stage | How to Scale | What Happens Under the Hood |
| :--- | :--- | :--- |
| **① Multi-Replica on One Host** | `docker compose up -d --scale svc-ai=4 --scale svc-jobs=3` | Shares Redis rate-limits/revocations, caps per-replica DB pools, and serializes schema migrations via `pg_advisory_lock`. |
| **② Multi-Server Cluster**<br/>*(No Kubernetes Needed)* | 1. Point `DATABASE_URL` / `PF_REDIS_URL` in `.env` to RDS or storage hosts;<br/>2. Run stateless service containers across worker VMs;<br/>3. Declare node IPs on the gateway host (e.g. `SVC_AI_UPSTREAMS=10.0.1.11:8080,10.0.1.12:8080`) and run **`pctl sync && pctl reload`**. | Generates Kong upstream load-balancing pools with **passive circuit-breaking healthchecks** — dead hosts are ejected in seconds and new hosts join with zero downtime. |
| **③ Kubernetes Cluster** | Apply [`deploy/k8s/`](deploy/k8s/README.md) manifests | Same images and `service.yaml` manifests run unchanged on K8s with 25-second graceful `SIGTERM` draining. |

---

## 6. Extending Services & Plugin Ecosystem

### 6.1 Track 1: Scaffold Full-Stack or Polyglot Services in 30 Seconds

Generate a standalone full-stack project pre-wired with `pfauth` + `pform` (multi-schema Postgres + `:memory:` SQLite unit tests) + `pfinertia` + Vue 3 + `pf-ui` while keeping the core repository clean:

```bash
# Recommended: full-stack Go + ORM + Inertia Vue 3 admin UI in an external repo
./tools/pctl/pctl new svc-order --full --out ../my-app/svc-order

# Or minimal polyglot API service (go | rust | py | php)
./tools/pctl/pctl new svc-worker --lang rust --out ../my-app/svc-worker

# Hot-install onto a running PlatFarm instance with zero downtime
./tools/pctl/pctl install ../my-app/svc-order
```

### 6.2 Track 2: Official Marketplace Plugins Ready to Install

Install from **`/platform/console/` → Plugin Marketplace** or via `pctl market install <id>`:
- 🕸️ **`svc-mesh`**: Zero-sidecar **Agent Mesh** (`MCP` Streamable HTTP + `Google A2A` task delegation) with auto-discovered `PF_MCP_CATALOG` tools, OBO tenant/scope isolation, hop/budget breakers, and Human-in-the-Loop approval gates.
- 💳 **`svc-pay`**: Unified Collect, two-phase Refund, Transfer/Payout, and Active Query across **Stripe, PayPal, WeChat Pay v3, Alipay, EPay, and Sandbox**.
- 🎫 **`svc-sub`**: SaaS subscription tiers (`free / pro / team`), period stacking, batch coupon/redeem codes (`PF-XXXX-XXXX`), bridging `svc-pay` ↔ `svc-billing` via `sdk/go/pfclient`.
- 🧠 **`svc-rag`**: Multi-tenant enterprise knowledge base with smart chunking, dual embeddings, and **BM25 × Cosine Vector RRF hybrid retrieval** (zero extra vector DB required).
- 🧭 **`svc-scout`**: Compliant web & news intelligence center — Clean Markdown Readability extractor, RSS/Atom/Sitemap & list-to-detail pipelines, `robots.txt`/quota guards, optional SPA browser render bridge, and automatic `svc-rag` / `svc-mesh` integration.
- ⚡ **`svc-realtime`**: Multi-protocol connection & push gateway (SSE `Last-Event-ID`, full-duplex WebSocket, TCP, gRPC, QUIC) with Presence/Rooms and Redis Pub/Sub multi-host fanout.
- 🌐 **`svc-edge`**: Zero-VPN Konnectivity-style outbound HTTPS/WSS 443 reverse application connector & capability pool (`--agent --expose ollama=http://127.0.0.1:11434`, zero UDP hole-punching, zero LAN lateral exposure; complements `pctl backbone` WireGuard/relay mesh for self-owned global cloud clusters).
- 🛍️ **`svc-catalog`** (SKU micros pricing, signed quotes & stock reservation) · 🔌 **`svc-connect`** (WeChat/WeCom/Feishu/Discord token & webhook hub) · 💬 **`svc-relay`** (omnichannel inbox & Web LiveChat `widget.js`) · 🎧 **`svc-desk`** (SLA helpdesk & AI Copilot) · 🌍 **`svc-domains`** (custom domains & Cloudflare for SaaS TLS).
- 📥 **`svc-io`**: Crash-healing async batch Import & Export center (native `.xlsx` / BOM-CSV / JSONL) tightly linked with `svc-file` presigned S3 storage, failed-row CSV reports, and `svc-realtime` progress push.
- 🔐 **`svc-crypto`**: Zero-code full-ciphertext gateway tunnel (`/api/crypto/tunnel`), ECDH P-256 key rotation, PSK channels, and live browser WebCrypto sandbox.
- ⛓️ **`svc-chain`**: 100% non-custodial multi-chain RPC failover pool (`EVM` & `Solana`), pure-Go ABI `ownerOf`/`balanceOf`/ENS queries, and Reorg-safe contract event indexer.
- ✉️ **`svc-nftmail`**: Ownership-routed Web3 & NFT E2EE mailbox — mail sent to NFT identities (`bayc-8888@...`) dynamically follows live `ownerOf` holders, backed by Token-Gated allowlists and `svc-billing` refundable micro-postage staking.
- 💱 **`svc-dex`**: Non-custodial multi-hop Swap router & zero-gas EIP-712 / Solana off-chain signed orderbook (CLOB) generating unsigned atomic settlement calldata with `svc-mesh` HITL wallet approval gates.
- 📝 **`svc-cms`** · 📊 **`svc-gitpulse`** · 🎥 **`svc-vision`** · 📢 **`svc-ads`**.

---

## 7. All 13 Built-In Services & Deep-Dive Documentation

<details>
<summary><b>Click to expand: Full list of 13 built-in capability services</b></summary>

<br/>

| Domain | Service | Mount | Capabilities |
| :--- | :--- | :--- | :--- |
| **Identity & Access** | `auth` (Core) | `/auth` | Multi-tenant auth, RS256 JWT issuance/rotation/revocation, JWKS, `service` credentials |
| | `svc-users` | `/api/users` | Self-registration, email verification, password reset, TOTP 2FA, user admin UI |
| | `svc-oauth` | `/api/oauth` | **Google / Discord / GitHub / WeChat / Feishu + zero-code custom OIDC/OAuth2 + non-custodial Web3 Wallet Login (EVM SIWE & Solana SIWS) + external URL/DApp HMAC/AES redirect broker** |
| | `svc-grants` | `/api/grants` | Centralized cross-service business role assignment |
| **Governance & Billing** | `svc-config` | `/api/config` | Multi-tenant hot config & AES-GCM secret vault (**two-way Nacos / Apollo interop**) |
| | `svc-audit` | `/api/audit` | Cluster-wide append-only compliance audit ledger |
| | `svc-billing` | `/api/billing` | Multi-tenant credit wallet, top-ups, and row-locked idempotent usage charging |
| **Shared Platform** | `svc-file` | `/api/file` | S3/MinIO presigned upload/download & leader-locked orphan sweeper |
| | `svc-notify` | `/api/notify` | Reliable email / webhook / inbox delivery via two-phase lease outbox |
| | `svc-jobs` | `/api/jobs` | Async job queue & Cron scheduler with crashed-worker lease recovery |
| | `svc-openapi` | `/api/openapi` | Partner app credentials, scope gates, and daily quota metering |
| | `svc-data` | `/api/data` | Multi-dataset HMAC webhook ingestion and OpenAPI distribution |
| | `svc-demo` | `/api/demo` | Reference Python FastAPI service |
| **AI Foundation** | `svc-ai` | `/api/ai` | **API Gateway (Anthropic ↔ OpenAI + smart proxy split) + On-Demand CLI Worker & Web PTY** |

</details>

### Deep-Dive Technical Documentation

- 🗺️ **[Visual Architecture & Core Logic Blueprint (ZH)](docs/architecture-overview.zh-CN.md)**: Full 4-layer topology, North-South crypto vs East-West plaintext decision tree, Single-DB Multi-Schema flow, OAuth broker, anti-over-refund sequences, and `<50ms` hot-plug lifecycle.
- 📘 **[Technical Contract & Internals Reference](docs/technical-reference.md)**: `/auth` wire protocol, JWT verification, `service.yaml` schema, `pctl` CLI reference, Nacos/Apollo compatibility, and shared SDKs (`pfauth`, `pform`, `pfinertia`, `pfcrypto`).
- 📗 **[Multi-Host Scaling, Outbound Proxy & AI CLI Guide](docs/scaling-and-proxy-guide.md)** · **[AI Agent & Developer Blueprint (`AGENTS.md`)](AGENTS.md)** · **[Docs Hub](docs/README.md)**.
