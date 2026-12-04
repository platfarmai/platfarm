<div align="center">

# PlatFarm

**Production-Grade Container Application Foundation & Plugin Ecosystem for the AI Era**  
*Turn AI-generated code, polyglot microservices, and third-party plugins into a secure, rock-solid, horizontally scalable system from Day 1*

[![CI](https://github.com/platfarmai/platfarm/actions/workflows/ci.yml/badge.svg)](https://github.com/platfarmai/platfarm/actions/workflows/ci.yml)
[![Release Images](https://github.com/platfarmai/platfarm/actions/workflows/release-images.yml/badge.svg)](https://github.com/platfarmai/platfarm/actions/workflows/release-images.yml)
[![Polyglot](https://img.shields.io/badge/Services-Go%20%7C%20Rust%20%7C%20Python%20%7C%20PHP-6366F1)](#51-track-1-scaffold-polyglot-full-stack-services-in-30-seconds)
[![AI Engine](https://img.shields.io/badge/AI%20Center-API%20Gateway%20%2B%20Web%20CLI%20PTY-10B981)](#1-why-platfarm)
[![Scale](https://img.shields.io/badge/Deploy-Single%20Node%20→%20Multi--Host%20→%20K8s-0EA5E9)](#4-multi-machine-deployment-zero-code-change-scaling)

**English** · [简体中文](README.zh-CN.md) · [Docs Hub](docs/README.md) · [Scaling & Proxy Guide](docs/scaling-and-proxy-guide.md) · [Technical Reference](docs/technical-reference.md) · [**Plugin Marketplace**](https://platfarmai.github.io/market-index/) · [Plugin Incubator (Demos)](https://github.com/platfarmai/demos)

</div>

---

## 1. Why PlatFarm?

LLMs can write a microservice in minutes, yet turning a dozen services into a **production-ready, monetizable, multi-machine platform** still takes months of rebuilding gateways, auth, RBAC, config servers, audit trails, billing ledgers, and admin dashboards.

**PlatFarm ships that entire 80% enterprise foundation out of the box so your team focuses purely on product logic:**

| Core Advantage | What You Get Out of the Box |
| :--- | :--- |
| **🏢 13 Production Capability Services** | Multi-tenant identity, 2FA user center, OAuth login, cross-service role grants, **hot config & secret vault (two-way Nacos / Apollo compatible)**, **cluster-wide compliance audit**, **multi-tenant credit wallet & metering ledger**, S3 presigned files, reliable notifications, Cron/async jobs, partner OpenAPI quotas, and webhook data hub. |
| **🤖 API + CLI Dual-Engine AI Center** | Combines a protocol-translating **LLM API Gateway** (smart direct/proxy split-routing per provider) with an **on-demand AI CLI Sandbox** — click to install `Claude Code`, `Codex`, `Antigravity`, or `Grok` in the dashboard, sign in via an embedded browser `xterm.js` PTY terminal, and keep everything intact across container upgrades. |
| **🌐 Built-In Outbound Proxy Infrastructure** | First-class egress proxy module supporting bundled Mihomo/Clash (`--profile proxy`), host/shared Clash reuse, or dedicated cluster egress gateways — with automatic `NO_PROXY` synthesis so internal traffic never misfires. |
| **🛡️ Zero-Trust Sandbox & Unified SSO Shell** | Single external gateway port (`:18000`) with zero exposed internal ports; third-party plugins run in isolated L2 networks + dedicated DB + domain-allowlisted Squid proxies; all admin UIs share light/dark theming and seamless same-origin Cookie SSO. |

### Platform Architecture Overview

```mermaid
flowchart TB
    User["Browsers / Mobile Apps / OpenAPI Partners"] -->|":18000 Single External Entry"| GW["Kong DB-less Gateway<br/>RS256 Auth · Redis Revocation · Rate Limit · Zero-Downtime Reload"]

    subgraph Core["Stateless Core Network (Seamless Single-Host → Multi-Host → K8s)"]
        Auth["auth Identity Core & console Unified Shell<br/>Multi-Tenant SSO · Visual Plugin Store · Health & Logs"]
        Suite["13 Built-In Capability Services<br/>Users/OAuth/Grants · Config(Nacos/Apollo)/Audit/Billing · File/Notify/Jobs/OpenAPI/AI"]
        Data[("PostgreSQL (Isolated pf_* DB per Service)<br/>Redis · S3/MinIO · Prometheus/Loki/Grafana")]
    end

    subgraph AIAndProxy["Optional Isolated Profiles (--profile proxy / --profile ai-cli)"]
        CLI["ai-cli-worker Sandbox<br/>On-Demand CLI Install + Browser PTY Login<br/>Persistent Volume Across Upgrades"]
        Proxy["outbound-proxy Network<br/>Smart Direct × Overseas Split Routing"]
    end

    subgraph Market["Hot-Pluggable Plugin Sandbox (net-plugin-*)"]
        Plugin["Business / Marketplace Plugins<br/>(e.g., platfarm-cms / 3rd-Party Apps)"]
        SandboxInfra[("Dedicated plugin-pg + Squid Domain Allowlist")]
    end

    GW --> Auth & Suite & Plugin
    Suite --> Data
    Suite -.->|"Isolated Dispatch / Smart Split"| CLI & Proxy
    CLI --> Proxy
    Plugin --> SandboxInfra
    SandboxInfra -.->|"Allowlist-Checked Chaining"| Proxy
```

---

## 2. Built for Production Stability (6 Reliability Guarantees)

Every PlatFarm component is engineered for multi-replica concurrency, fault isolation, and zero-downtime operations:

1. **Zero-Downtime Hot-Plugging (`<50ms`)**: Installing, toggling, or removing plugins attaches isolated networks dynamically and pushes routes to Kong in-memory (`:8001/config`) — **zero gateway restarts and zero dropped HTTP or streaming LLM connections**.
2. **Mandatory Blue-Green Contract Gate**: Every service or plugin must pass automated contract verification (unauthenticated `401` / valid `200` / tampered `401`) inside its live container before traffic is routed to it; failures are automatically isolated.
3. **Crash-Healing Async Queues**: Job and notification workers use **two-phase lease claiming** (network I/O runs strictly outside DB transactions to protect connection pools) and automatically reclaim tasks from crashed workers within 2 minutes.
4. **Row-Locked Idempotent Billing & Safe Migrations**: Credit deductions execute under database row locks (`FOR UPDATE`) with mandatory `Idempotency-Key` deduplication — preventing double charges or negative balances under concurrency. Startup migrations coordinate via PostgreSQL `pg_advisory_lock`.
5. **High-Availability Config Fallback**: When `svc-config` bridges to external Nacos or Apollo clusters, it maintains a local PostgreSQL mirror cache so services keep running smoothly even during upstream outages.
6. **Strict Blast-Radius Containment**: Every service owns an isolated `pf_*` database, while untrusted plugins are physically separated from core databases and capped by container memory/CPU limits.

---

## 3. Single-Machine Usage (Up and Running in 3 Minutes)

All you need is a Linux/macOS/Windows machine with Docker (2 vCPU / 4 GB RAM minimum; no Go, Node, or Python required on the host).

### 3.1 Standard All-in-One Startup

```bash
git clone --recurse-submodules https://github.com/platfarmai/platfarm.git platfarm && cd platfarm
cp .env.example .env
docker compose --profile bundled-db --profile bundled-s3 up -d --build
```

Open the unified admin console in your browser:
- **Console URL**: **`http://localhost:18000/platform/console/`** (default seed admin: `admin / admin123`)
- Switch across **Users, Role Grants, Dynamic Config, Compliance Audit, Billing Wallet, Jobs, OpenAPI, AI Center, and Plugin Marketplace** from one sidebar with automatic single sign-on.

### 3.2 Enable Outbound Proxy + AI CLI Browser Workbench (Optional)

Need outbound proxy routing or interactive CLI agents (`Claude Code`, `Codex`, `Antigravity`, `Grok`)?

```bash
# Optional: configure bundled Mihomo proxy (or point PF_OUTBOUND_PROXY in .env to an existing proxy)
cp deploy/proxy/config.example.yaml deploy/proxy/config.yaml

docker compose --profile bundled-db --profile bundled-s3 --profile proxy --profile ai-cli up -d --build
```

Navigate to **`AI Center → CLI Workbench & Web Console`**:
1. Click **Install** on only the official CLIs you want (persisted in `pf-ai-cli-data` — **never lost when upgrading containers**);
2. Click **`🔑 Web Terminal Login`** to complete OAuth / Device-Code login directly in the browser (auth links and device codes are automatically extracted into one-click buttons).

> **Image-Only Mode (No Source Clone)**: Download the standalone [`pctl` binary](https://github.com/platfarmai/pctl/releases), run `pctl init`, and launch `deploy/compose.release.yml`. See [Docker Compose Quickstart](docs/docker-compose-quickstart.md).

---

## 4. Multi-Machine Deployment (Zero-Code-Change Scaling)

As traffic grows, PlatFarm scales across cores and servers **without rewriting code or embedding service-discovery SDKs**:

| Stage | How to Scale | What Happens Under the Hood |
| :--- | :--- | :--- |
| **① Multi-Replica on One Host** | `docker compose up -d --scale svc-ai=4 --scale svc-jobs=3` | Shares Redis rate-limits/revocations and caps per-replica DB pools automatically. |
| **② Multi-Server Cluster**<br/>*(No Kubernetes Needed)* | 1. Point DB/Redis/S3 in `.env` to RDS or dedicated storage hosts;<br/>2. Run stateless service containers across worker VMs;<br/>3. Declare node IPs on the gateway host (e.g. `SVC_AI_UPSTREAMS=10.0.1.11:8080,10.0.1.12:8080`) and run **`pctl sync && pctl reload`**. | Generates Kong upstream load-balancing pools with **passive circuit-breaking healthchecks** — dead hosts are ejected in seconds and new hosts join with zero downtime. Add extra `ai-cli-worker` hosts to scale CLI throughput linearly. |
| **③ Kubernetes Cluster** | Apply [`deploy/k8s/`](deploy/k8s/README.md) manifests | Same images and `service.yaml` manifests run unchanged on K8s with 25-second graceful `SIGTERM` connection draining. |

> Full step-by-step cluster & proxy setup: **[Multi-Host Scaling, Outbound Proxy & AI CLI Guide](docs/scaling-and-proxy-guide.md)**.

---

## 5. Extending Services & Plugin Ecosystem

### 5.1 Track 1: Scaffold Polyglot Full-Stack Services in 30 Seconds

Generate a Go, Rust, Python, or PHP service pre-wired with JWT verification and contract tests, and pair it with `web-inertia-vue` for an instant theme-synced admin UI:

```bash
./tools/pctl/pctl new svc-order                    # Go default; or --lang rust | py | php
cp -r templates/web-inertia-vue services/svc-order/web
./tools/pctl/pctl sync && docker compose up -d --build svc-order && ./tools/pctl/pctl reload
```

### 5.2 Track 2: Visual Plugin Marketplace & Free Circulation

- **1-Click Hot Install in Console**: Browse **`/platform/console/` → Plugin Marketplace**, inspect green/yellow/orange permission scores, and hot-install or toggle plugins live.
- **Direct OCI Image Install & Federated Registries**:
  - Ship private plugins without public listing via self-contained OCI images: `pctl install ghcr.io/your-org/svc-erp:1.0.0`;
  - Combine official and private enterprise registries via `PF_MARKET_REGISTRIES`.
- **Built-In Monetization**: Plugins declare `svc-billing:charge` to meter and deduct tenant credits atomically.

### 5.3 Track 3: Incubator → Standalone Suite → Marketplace Lifecycle

Vertical business applications live cleanly outside the platform core:
- 🧪 **[platfarmai/demos](https://github.com/platfarmai/demos) (Official Incubator & Reference Apps)**: Houses incubating vertical plugins and full-stack showcases (such as AI NVR `svc-vision` and engineering analytics `svc-gitpulse`).
- 🚀 **[platfarmai/platfarm-cms](https://github.com/platfarmai/platfarm-cms) (Graduated Standalone Suite)**: Matured plugins graduate into dedicated repositories and distribute through **[platfarmai/market-index](https://github.com/platfarmai/market-index)**.

---

## 6. All 13 Built-In Services & Deep-Dive Documentation

<details>
<summary><b>Click to expand: Full list of 13 built-in capability services</b></summary>

<br/>

| Domain | Service | Mount | Capabilities |
| :--- | :--- | :--- | :--- |
| **Identity & Access** | `auth` (Core) | `/auth` | Multi-tenant auth, RS256 JWT issuance/rotation/revocation, JWKS, service credentials |
| | `svc-users` | `/api/users` | Self-registration, email verification, password reset, TOTP 2FA, user admin UI |
| | `svc-oauth` | `/api/oauth` | GitHub / WeChat federated OAuth login & zero-config local mock provider |
| | `svc-grants` | `/api/grants` | Centralized cross-service business role assignment |
| **Governance & Billing** | `svc-config` | `/api/config` | Multi-tenant hot config & AES-GCM secret vault (**two-way Nacos / Apollo interop**) |
| | `svc-audit` | `/api/audit` | Cluster-wide append-only compliance audit ledger |
| | `svc-billing` | `/api/billing` | Multi-tenant credit wallet, top-ups, and idempotent atomic usage charging |
| **Shared Platform** | `svc-file` | `/api/file` | S3/MinIO presigned upload/download, leader-locked orphan sweeper, encrypted responses |
| | `svc-notify` | `/api/notify` | Reliable email / webhook / inbox delivery via two-phase lease outbox |
| | `svc-jobs` | `/api/jobs` | Async job queue & Cron scheduler with crashed-worker lease recovery |
| | `svc-openapi` | `/api/openapi` | Partner app credentials, scope gates, and daily quota metering |
| | `svc-data` | `/api/data` | Multi-dataset HMAC webhook ingestion and OpenAPI distribution |
| | `svc-demo` | `/api/demo` | Reference Python FastAPI service |
| **AI Foundation** | `svc-ai` | `/api/ai` | **API Gateway (Anthropic ↔ OpenAI + smart proxy split) + On-Demand CLI Worker & Web PTY** |

</details>

### Deep-Dive Technical Documentation

- 📘 **[Technical Contract & Internals Reference](docs/technical-reference.md)**: `/auth` wire protocol, JWT verification, full `service.yaml` schema, `pctl` CLI reference, Nacos/Apollo compatibility endpoints, and shared SDKs.
- 📗 **[Multi-Host Scaling, Outbound Proxy & AI CLI Guide](docs/scaling-and-proxy-guide.md)**: Multi-replica `--scale`, multi-server `*_UPSTREAMS` clusters, Kubernetes, outbound proxy modes, and Web Console CLI setup.
- 📙 **[Adding a Service in 5 Steps](docs/adding-a-service.md)** · **[Inertia + Vue 3 Admin Scaffold](templates/web-inertia-vue/README.md)** · **[Architecture & 17 ADRs](docs/architecture-v2.md)** · **[Docs Hub](docs/README.md)**.
