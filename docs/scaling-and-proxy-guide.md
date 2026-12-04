# PlatFarm Multi-Host Scaling, Outbound Proxy & AI CLI Guide

**English** · [简体中文](scaling-and-proxy-guide.zh-CN.md) · [Back to Home](../README.md) · [Technical Reference](technical-reference.md)

This guide walks through scaling PlatFarm from a single VM to multi-host bare-metal clusters or Kubernetes, configuring the unified outbound proxy layer, and operating the on-demand AI CLI Web Console.

---

## 1. Four-Stage Horizontal Scaling (Zero Code Changes)

All PlatFarm core services are stateless and concurrency-hardened (bounded DB connection pools, PostgreSQL `pg_advisory_lock` migrations, atomic Redis rate limits, shared-DB secret bootstrap, two-phase job/notification leases with crashed-worker recovery, and leader-locked S3 sweeping).

### Stage 1: Single-Host All-in-One
```bash
cp .env.example .env
docker compose --profile bundled-db --profile bundled-s3 up -d --build
```

### Stage 2: Single-Host Multi-Replica (`--scale`)
```bash
docker compose up -d --scale auth=2 --scale svc-ai=4 --scale svc-jobs=3 --scale svc-notify=2
```

### Stage 3: Multi-Host Bare-Metal / Multi-VM Cluster (No Kubernetes Required)
1. Point `DATABASE_URL` / `*_DATABASE_URL` to managed RDS or a dedicated PostgreSQL server, `PF_REDIS_URL` to shared Redis, and `S3_ENDPOINT` to shared S3/MinIO.
2. On the gateway host, declare upstream node pools in `.env` for services running across worker machines:
   ```ini
   AUTH_UPSTREAMS=10.0.1.11:8080,10.0.1.12:8080
   SVC_AI_UPSTREAMS=10.0.1.11:8080,10.0.1.12:8080
   SVC_JOBS_UPSTREAMS=10.0.1.11:8080,10.0.1.12:8080
   ```
3. Apply with zero downtime:
   ```bash
   ./tools/pctl/pctl sync && ./tools/pctl/pctl reload
   ```
   `pctl sync` generates Kong `upstreams` with passive circuit-breaking healthchecks — unhealthy nodes are ejected automatically without adding any service-discovery SDK to business code.

### Stage 4: Kubernetes Cluster
Deploy [`deploy/k8s/`](../deploy/k8s/README.md) directly using CoreDNS + `Service` VIPs and `/readyz` probes (`SIGTERM` triggers a 25-second graceful drain).

---

## 2. Unified Outbound Proxy Infrastructure (`PF_OUTBOUND_PROXY`)

- **Mode A — Bundled Mihomo (Clash Meta) Container (`--profile proxy`)**:
  ```bash
  cp deploy/proxy/config.example.yaml deploy/proxy/config.yaml
  # Set PF_OUTBOUND_PROXY=http://outbound-proxy:7897 in .env
  docker compose --profile proxy up -d
  ```
- **Mode B — Reuse Host Proxy or Existing Clash Container (e.g. `magpie-clash`)**:
  Set `PF_OUTBOUND_PROXY=http://host.docker.internal:7897`, or attach an external Docker network via `-f deploy/compose.external-proxy.yml`.
- **Mode C — Dedicated Egress Gateway for Multi-Host Clusters**:
  Point all nodes to `PF_OUTBOUND_PROXY=http://10.0.0.254:7897`. `pctl sync` automatically populates `NO_PROXY` with all internal services, while `svc-ai` supports **per-Provider split routing** (`auto` sends domestic LLM APIs direct and overseas APIs through the proxy).

---

## 3. On-Demand AI CLI Worker & Web Console (`--profile ai-cli`)

1. Start the isolated worker: `docker compose --profile ai-cli up -d --build`.
2. Open `/platform/console/` → **AI Center** → **CLI Workbench & Web Console**, install only the CLIs you need (`Claude Code`, `Codex`, `Antigravity`, `Grok`) in one click, and authenticate directly inside the browser `xterm.js` PTY terminal (with automatic OAuth URL and Device Code extraction).
3. All installed CLI binaries and subscription credentials live on the persistent `pf-ai-cli-data (/data/cli)` volume — **container upgrades and rebuilds never require reinstalling or re-authenticating**.
