<div align="center">

# PlatFarm

**大模型时代的生产级容器应用底座与插件生态平台**  
*让 AI 极速生产的代码、异构微服务与第三方插件，生来具备企业级的安全、稳定与弹性扩展能力*

[![CI](https://github.com/platfarmai/platfarm/actions/workflows/ci.yml/badge.svg)](https://github.com/platfarmai/platfarm/actions/workflows/ci.yml)
[![Release Images](https://github.com/platfarmai/platfarm/actions/workflows/release-images.yml/badge.svg)](https://github.com/platfarmai/platfarm/actions/workflows/release-images.yml)
[![Polyglot](https://img.shields.io/badge/Services-Go%20%7C%20Rust%20%7C%20Python%20%7C%20PHP-6366F1)](#61-通道一30-秒扩展自研全栈或多语言服务)
[![AI Engine](https://img.shields.io/badge/AI%20Center-API%20Gateway%20%2B%20Web%20CLI%20PTY-10B981)](#1-platfarm-好在哪里)
[![Scale](https://img.shields.io/badge/Deploy-Single%20Node%20→%20Multi--Host%20→%20K8s-0EA5E9)](#5-多机怎么用零改代码平滑扩容)

[English](README.md) · **简体中文** · [**架构全景与逻辑图解**](docs/architecture-overview.zh-CN.md) · [多机扩容与代理指南](docs/scaling-and-proxy-guide.zh-CN.md) · [技术契约参考手册](docs/technical-reference.zh-CN.md) · [**插件生态市场**](https://platfarmai.github.io/market-index/) · [插件孵化器 (Demos)](https://github.com/platfarmai/demos)

</div>

---

## 1. PlatFarm 好在哪里？

今天用 AI 写一个业务服务只需几十分钟，但要把十几个服务变成一套**能抗并发、能商业化收费、能跨机部署、敢跑外部插件**的生产系统，团队往往还要花几个月重造网关、登录、权限、配置中心、审计、计费、支付、接口防抓包加密和运维后台。

**PlatFarm 直接把这 80% 的底座工程一次性做到位，让团队从第一天就站在完整企业级平台上只写核心业务：**

| 核心亮点 | 你直接获得的能力 |
| :--- | :--- |
| **⚡ 默认 Cloudflare Pingora Rust 网关** | 默认启用基于 **Cloudflare Pingora** 的原生 Rust 网关（`pf-gateway`），生产实测 **`~6 MiB` 常驻内存（较 Kong 255 MiB 降 97.6%）**、**`0.85 ms` P50 转发延迟**、原子 `ArcSwap` 热重载与 `140s` 优雅排空；原生编译执行 RS256 验签 / Redis 秒级吊销 / 限流 / HKDF+AES-256-GCM 响应加密，100% 兼容 `gateway/kong.yml`（随时可设 `PF_GATEWAY_ENGINE=kong` 一键回退 Kong 3.9）。 |
| **🏢 开箱即齐 13 大底座服务** | 内置统一身份与多租户、2FA 用户中心、**全渠道 OAuth2/OIDC + 非托管 Web3 钱包登录（Google / Discord / GitHub / 微信 / 飞书 + EVM `EIP-4361 SIWE` & Solana `SIWS` 钱包验签 + 第三方站点/DApp 加密跳板）**、跨服务角色授权、**动态配置与密钥中心（双向互通 Nacos / Apollo）**、合规审计、多租户额度钱包、S3 文件直传、事务通知、崩溃自愈任务队列、开放平台配额与通用数据网关。 |
| **🔐 南北向全密文 × 东西向零损耗** | 提供全密文防重放隧道插件 `svc-crypto` 与原生中间件 `sdk/go/pfcrypto`（ECDH P-256 / PSK + AES-256-GCM + 时间戳/Nonce 防重放）；**对外公网接口防抓包防篡改，对内 `core-net` 微服务互调默认明文直通零 CPU 损耗**。 |
| **🗄️ 单库多 Schema 零运维隔离** | 整套实例仅需配置**单个 PostgreSQL 数据库**（`DATABASE_URL`），启动时自动为每个服务创建并隔离专属 Schema（`?search_path=svc_<name>`），告别繁琐手工建库；高吞吐核心服务随时可通过 `<SVC>_DATABASE_URL` 零改代码热拆独立物理库。 |
| **🤖 API + CLI 双引擎 AI 与 Agent Mesh** | 既提供多协议互转的 **LLM API 网关**与 **官方 CLI 沙箱工作台**（`Claude Code` / `Codex` / `Antigravity` / `Grok` 网页真终端免重装登录），又提供**零 Sidecar 智能体网格 `svc-mesh`**（自动将微服务清单汇聚为受控 **MCP 工具**，支持 **Google A2A** 专职委派、跳数/预算硬熔断与高危操作人工审批）。 |
| **🛡️ 零信任沙箱 + 静态插件市场** | 对外仅开放 `:18000` 唯一网关端口；第三方插件运行在独立隔离网络 + 专属数据库 + Squid 域名白名单沙箱中；官方静态插件市场支持 **CDN + Git Raw 双源自动容灾**，已内置统一支付 `svc-pay`、加密隧道 `svc-crypto`、内容管理 `svc-cms` 等生产级套件。 |

---

## 2. 最新架构全景与核心链路逻辑图

> 更多完整状态机、支付防超退与蓝绿热挂载时序图请查阅：**[《PlatFarm 最新架构全景与核心链路逻辑图解》](docs/architecture-overview.zh-CN.md)**。

### 2.1 平台总体拓扑图

```mermaid
flowchart TB
    User["浏览器 / 移动 App / 外部合作方"] -->|":18000 唯一对外入口 (HTTPS / 密文信封)"| GW["Cloudflare Pingora Rust 网关 (默认 · ~6 MiB 内存 · <1ms P50 · RS256 验签 · Redis 吊销 · 原子热推 · 支持一键回退 Kong 3.9)"]

    subgraph Core["平台核心内网 core-net (全无状态 · 东西向高速明文直通)"]
        Auth["auth 极薄身份核 & console 统一管理壳 (多租户同源 Cookie SSO · 插件商店)"]
        Suite["13 大底座服务: 用户 · 全渠道OAuth跳板 · 权限 · 配置(通Nacos/Apollo) · 审计 · 计费 · 文件 · 通知 · 队列 · 开放API · AI中心"]
        Data[("PostgreSQL 单实例多 Schema 自动隔离 (svc_*) + 可选独立拆库 · Redis · S3/MinIO")]
    end

    subgraph AIAndProxy["按需隔离基础设施 (--profile proxy / --profile ai-cli)"]
        CLI["ai-cli-worker 沙箱 (后台点选安装 CLI + 网页真终端登录 · 独立卷升级零丢失)"]
        Proxy["outbound-proxy 统一代理网络 (国内直连 × 海外自动分流)"]
    end

    subgraph Market["热插拔插件沙箱与官方生态 (net-plugin-* & market-index)"]
        Plugin["生态插件容器 (svc-pay 支付 · svc-crypto 加密隧道 · svc-cms · 第三方应用)"]
        SandboxInfra[("专属 plugin-pg 隔离库 + Squid 域名白名单代理")]
    end

    GW --> Auth & Suite & Plugin
    Suite --> Data
    Suite -.->|"受控调度 / 智能分流"| CLI & Proxy
    CLI --> Proxy
    Plugin --> SandboxInfra
    SandboxInfra -.->|"白名单校验后级联出网"| Proxy
```

### 2.2 通信安全边界：南北向公网加密 × 东西向内网明文直通逻辑

对外接口需要抵御公网抓包、篡改与重放，而内网微服务互调（如订单调计费、写审计）频次极高——PlatFarm 在网关/边界层终结加解密，**内网流量自动跳过加解密与缓冲拷贝，兼顾金融级安全与极致吞吐**：

```mermaid
flowchart LR
    subgraph PublicNet["外部不可信网络 (North-South 南北向)"]
        ExtClient["Web / App / 外部合作方"]
    end

    subgraph Boundary["接入网关与安全脱壳边界"]
        KongGW["Pingora / Kong 网关 :18000 (携带 X-Forwarded-* 头)"]
        Tunnel["svc-crypto 全密文隧道 或 pfcrypto.Middleware"]
    end

    subgraph InternalNet["隔离容器内网 core-net (East-West 东西向)"]
        SvcA["业务服务 A (如 svc-pay / svc-order)"]
        SvcB["内部服务 B (如 svc-billing / svc-audit)"]
    end

    ExtClient -->|"ECDH P-256 / PSK + AES-256-GCM + Nonce 防重放"| KongGW
    KongGW -->|"外部流量强制校验或按需解密"| Tunnel
    Tunnel -->|"还原业务 JSON"| SvcA
    SvcA -->|"内网私网直连 或 RS256 service JWT → 自动走明文零损耗快路径!"| SvcB
    SvcB -->|"原生 JSON 极速响应 (0 缓冲拷贝 / 0 加解密 CPU)"| SvcA
```

### 2.3 数据层架构：单实例单库多 Schema 自动隔离与按需拆库演进

```mermaid
flowchart LR
    Env["单条 DATABASE_URL 配置"] --> PCTL["pctl sync 自动注入 PF_SHARED_DATABASE_URL + PF_DB_SCHEMA=svc_<name>"]
    PCTL --> DSN{"设置专属 <SVC>_DATABASE_URL ?"}
    DSN -->|"默认未设 (零建库负担)"| Shared["共享主库 ?search_path=svc_<name> · pform.Open 自动建 Schema"]
    DSN -->|"高负载按需配置"| Split["零改代码直连独立物理库 / 独立 RDS"]
    Shared & Split --> Lock["(db, schema) 级 pg_advisory_lock 并发安全迁移 · 表与流水 100% 隔离"]
```

### 2.4 全渠道 OAuth2/OIDC 与第三方 URL 安全跳板逻辑

```mermaid
sequenceDiagram
    autonumber
    participant User as 用户浏览器
    participant ExtApp as 第三方业务系统 (可选)
    participant OAuth as svc-oauth (/api/oauth)
    participant IdP as Google / Discord / GitHub / 微信 / 飞书 / 自定义 OIDC
    participant Auth as 平台 auth 核心

    User->>OAuth: 发起登录 (默认系统内登录，或携带白名单 client_id + redirect_uri)
    OAuth->>IdP: 智能路由换取身份 (国内渠道直连 × 海外渠道自动走代理)
    IdP-->>OAuth: 返回标准化外部身份 Profile
    alt 默认模式：登录系统内应用
        OAuth->>Auth: POST /internal/auth/external-login
        Auth-->>User: 签发平台同源 SSO 会话
    else 跳板模式：安全回调第三方站点 (免建 OAuth)
        OAuth-->>ExtApp: 302 回调 redirect_uri (附带 AES-256-GCM 密文 + HMAC-SHA256 签名 + 一次性 ticket)
        ExtApp->>OAuth: 本地验签解密 或 POST /api/oauth/external/verify 阅后即焚核销
    end
```

---

## 3. 为什么足够稳定？（六重生产级护城河）

PlatFarm 的每一个底座组件都按**高并发、多副本、防雪崩、防误操作**标准打磨，拒绝“玩具级 Demo”隐患：

1. **装卸插件全程零闪断（Zero-Downtime Hot-Plug）**：安装、启停或升级插件通过热挂载隔离网络与网关内存级配置热推（`<50ms`）完成，**不重启网关进程、不断开任何在途 HTTP 或大模型流式连接**。
2. **蓝绿契约闸门兜底**：任何新服务或插件接入时，先在隔离环境自动跑通契约测试三件套（无凭证 `401`、合法凭证 `200`、篡改凭证 `401`），100% 达标才切入线上流量，失败自动销毁隔离。
3. **无惧进程崩溃与慢连接拖死**：异步任务与消息投递采用**「两阶段租约领取 + 锁外执行 + 超时自动自愈回收」**机制——慢接口不会占死数据库连接，任何节点断电崩溃后在途任务 2 分钟内自动由存活节点接管重跑。
4. **账本级防超扣与收单级防超退**：`svc-billing` 内置数据库行级排他锁与强制幂等键；`svc-pay` 退款采用「行锁预占额度 + 锁外调渠道 API + 失败自动回滚补偿」两阶段锁，多机高并发重试**绝不出现重复扣款或超额退款**。
5. **外部中间件与市场源双重容灾**：`svc-config` 对接外部 Nacos / Apollo 时自动维护本地 PostgreSQL 镜像缓存；`pctl market` 拉取插件市场时支持 **GitHub Pages CDN 优先 + Git Raw 自动无感切换**。
6. **Schema 与沙箱双重爆炸半径锁死**：核心服务各自隔离在独立 PostgreSQL Schema（且随时可拆独立库），第三方插件物理隔绝在独立 `plugin-pg` 实例与专属子网中，受 Cgroup 内存/CPU 硬限额约束，单点故障绝不波及主站。

---

## 4. 单机怎么用？（3 分钟开箱即用）

在一台装有 Docker 的机器上（2C4G 即可起步，推荐 4C8G），无需安装 Go / Node / Python 等任何开发语言环境。

### 4.1 标准一键启动（仅需单个 PostgreSQL 实例，全自动初始化）

```bash
git clone --recurse-submodules https://github.com/platfarmai/platfarm.git platfarm && cd platfarm
cp .env.example .env
docker compose --profile bundled-db --profile bundled-s3 up -d --build
```

启动完成后直接打开浏览器访问统一管理控制台：
- **管理后台地址**：**`http://localhost:18000/platform/console/`**（初始管理员账号：`admin / admin123`）
- 在同一个后台左侧栏内，即可免二次登录无缝切换 **用户管理、OAuth 渠道与外部跳板、权限分配、动态配置、合规审计、额度账本、任务调度、开放平台、AI 中心与插件商店**。

### 4.2 国内环境一键开启「出网代理 + AI CLI 网页工作台」（按需选配）

如果服务器位于国内，需要调用海外大模型/Google/Discord，或在网页里直接安装登录 `Claude Code` / `Codex` / `Antigravity` / `Grok`：

```bash
cp deploy/proxy/config.example.yaml deploy/proxy/config.yaml   # 填入你的订阅地址（或 .env 指向宿主机已有代理）
docker compose --profile bundled-db --profile bundled-s3 --profile proxy --profile ai-cli up -d --build
```

> **纯镜像极轻部署（免克隆源码）**：也可只下载单个 [`pctl` 二进制](https://github.com/platfarmai/pctl/releases) 执行 `pctl init` 搭配 `deploy/compose.release.yml` 运行，详见 [Compose 快速部署指南](docs/docker-compose-quickstart.zh-CN.md)。

---

## 5. 多机怎么用？（零改代码平滑扩容）

| 业务阶段 | 扩容操作 | 承载特点 |
| :--- | :--- | :--- |
| **① 单机多副本扩容**<br/>（压榨单台大规格服务器） | `docker compose up -d --scale svc-ai=4 --scale svc-jobs=3` | 自动共享 Redis 限流与吊销态、自动约束单实例连接池上限，Schema 级咨询锁保障并发启动零冲突。 |
| **② 多台服务器集群**<br/>（高性价比方案，**无需上 K8s**） | 1. `DATABASE_URL` 与 `PF_REDIS_URL` 指向云 RDS 或独立存储机（高负载单服务可单独设 `<SVC>_DATABASE_URL`）；<br/>2. 在多台业务机拉起无状态服务容器；<br/>3. 网关机 `.env` 填入节点 IP（如 `SVC_AI_UPSTREAMS=10.0.1.11:8080,10.0.1.12:8080`），执行 **`pctl sync && pctl reload`**。 | 网关自动生成跨机器负载均衡池与**被动健康熔断**——单机宕机秒级摘除，新增机器零停机热挂载；支持跨机部署多个 `ai-cli-worker` 线性扩展任务吞吐。 |
| **③ Kubernetes 云原生集群** | 直接应用 [`deploy/k8s/`](deploy/k8s/README.md) 编排清单 | 业务镜像与 `service.yaml` 零改动迁移，配合 `/readyz` 25 秒优雅排空探针实现无损滚动发布与 HPA 自动扩缩容。 |

---

## 6. 怎么扩展业务与生态？

### 6.1 通道一：30 秒脚手架生成全栈业务工程（保持核心底座干净）

一条命令即可在**独立项目目录**生成集成好 `pfauth`（鉴权）+ `pform`（GORM 多 Schema 自动隔离 + 内存 SQLite 毫秒级单测）+ `pfinertia` + Vue 3 + `pf-ui` 主题自适应管理台的完整工程：

```bash
# 推荐：直接生成到外部独立业务仓库（自带完整全栈后台与自包含 Dockerfile）
./tools/pctl/pctl new svc-order --full --out ../my-app/svc-order

# 或生成纯 API 多语言微服务（支持 go | rust | py | php）
./tools/pctl/pctl new svc-worker --lang rust --out ../my-app/svc-worker

# 零停机热安装接入平台
./tools/pctl/pctl install ../my-app/svc-order
```

### 6.2 通道二：可视化插件商店 & 官方精品插件即装即用

在控制台 **`/platform/console/` →「插件商店」** 或通过 `pctl market install <id>` 一键零停机热装官方与社区插件：
- 🕸️ **`svc-mesh`（零 Sidecar 智能体网格 · MCP & A2A）**：`pctl sync` 自动将各服务清单汇聚为全局受控 MCP 工具，支持专职智能体语义委派（Google A2A）、OBO 租户防越权、跳数/预算硬熔断与高危操作人工审批挂起。
- 💳 **`svc-pay`（统一多渠道收单插件）**：打通 **Stripe、PayPal、微信支付 v3、支付宝、易支付与沙箱** 的收款、两阶段防超退退款、企业付款与主动查单。
- 🎫 **`svc-sub`（SaaS 套餐订阅与卡密兑换）**：内置多档套餐权益、周期续订顺延、批量生成促销兑换码（`PF-XXXX-XXXX`），通过 `sdk/go/pfclient` 自动串联 `svc-pay` 收钱与 `svc-billing` 发点。
- 🧠 **`svc-rag`（企业知识库与混合检索）**：零额外向量库运维，基于智能文档切片 + 双模 Embedding + **BM25 × Vector RRF 混合召回**构建多租户知识库。
- 🧭 **`svc-scout`（外部情报侦察与正文提纯）**：融合 RSS/Atom/Sitemap、八爪鱼式列表→详情流水线、双层自适应渲染（极速 HTTP Readability × 可选浏览器沙箱）与 `robots.txt` 合规护栏，一键输出 Clean Markdown 直通 `svc-rag` 与 `svc-mesh`。
- ⚡ **`svc-realtime`（多协议实时网关）**：统一承载 SSE（`Last-Event-ID` 回放）、全双工 WebSocket、原生 TCP、gRPC 与 QUIC，支持房间在线态与 Redis 跨机广播。
- 🌐 **`svc-edge`（零 VPN 异地边缘算力连接器）**：单一标准 HTTPS/WSS 443 出站多路复用连接安全纳管校内/家宽/异地 GPU 与边缘服务（免虚拟网卡、零打洞告警、零内网横向暴露；配合自营多云 `pctl backbone` 内核 WireGuard/跨境中继高速骨干）。
- 🛍️ **`svc-catalog`（微元阶梯锁价与库存预占）** · 🔌 **`svc-connect`（微信/企微/飞书/Discord 统一连接器）** · 💬 **`svc-relay`（全渠道消息中转与网页客服挂件）** · 🎧 **`svc-desk`（智能客服与 SLA 履约工单台）** · 🌍 **`svc-domains`（白标自定义域名与自动 TLS）**。
- 📥 **`svc-io`（异步批量导入导出中心）**：后台租约队列异步处理原生 `.xlsx` / 防乱码 `CSV` / `JSONL`，深度联动 `svc-file` 直传归档结果与失败行明细报告，并通过 `svc-realtime` 实时推送进度。
- 🔐 **`svc-crypto`（全密文通信与防重放隧道）**：零改业务代码为前端/App 提供 ECDH P-256 / PSK 全密文网关隧道、在线 WebCrypto 联调沙箱与平滑密钥轮换。
- ⛓️ **`svc-chain`（多链 RPC 容灾与区块索引底座）**：100% 非托管多链只读 RPC 熔断容灾池、纯 Go ABI `ownerOf`/`balanceOf`/ENS 解析与防分叉回滚（Reorg-Safe）合约事件监听。
- ✉️ **`svc-nftmail`（NFT 身份动态路由加密邮箱）**：发往 `bayc-8888` 等 NFT 身份的端到端加密信件通过实时 `ownerOf` 自动追随最新持有人，内置持仓白名单与陌生人质押邮资（认可退还 / 垃圾罚没）防钓鱼门禁。
- 💱 **`svc-dex`（非托管 DEX 聚合路由与 EIP-712 链下订单簿）**：零私钥触网多跳最优闪兑路由 + 零 Gas 费 EIP-712/Ed25519 链下签名限价单与 NFT 盘口，输出未签名原子交割 Calldata 并联动 `svc-mesh` 人工确认闸门。
- 📝 **`svc-cms`（企业内容管理套件）** · 📊 **`svc-gitpulse`（研发效能分析）** · 🎥 **`svc-vision`（智能视觉 NVR）** · 📢 **`svc-ads`（广告投放管理）**。

---

## 7. Built-in 13 大底座服务速览与延伸文档

<details>
<summary><b>点击展开：平台内置全部 13 个核心底座服务与职责清单</b></summary>

<br/>

| 领域 | 服务 | 路由前缀 | 能力简介 |
| :--- | :--- | :--- | :--- |
| **身份与组织** | `auth` (底座核) | `/auth` | 多租户身份认证、RS256 JWT 签发/轮换/秒级吊销、JWKS、服务间 `service` 凭据 |
| | `svc-users` | `/api/users` | 自助注册、邮箱验证、找回密码、TOTP 双因素认证、个人中心与用户管理台 |
| | `svc-oauth` | `/api/oauth` | **Google / Discord / GitHub / 微信 / 飞书 + 零代码自定义 OIDC/OAuth2 + 非托管 Web3 钱包登录（EVM SIWE & Solana）+ 第三方白名单 URL/DApp 加密跳板** |
| | `svc-grants` | `/api/grants` | 跨服务业务角色集中分配与成员关系查询 |
| **治理与商业化** | `svc-config` | `/api/config` | 多租户动态热配置与 AES-GCM 密钥保险箱（**上下游双向兼容 Nacos / Apollo**） |
| | `svc-audit` | `/api/audit` | 全集群只追加（Append-Only）多租户合规操作审计账本 |
| | `svc-billing` | `/api/billing` | 多租户额度钱包、充值授信与行锁幂等原子消费扣费流水 |
| **通用业务中台** | `svc-file` | `/api/file` | S3/MinIO 预签名直传直下、归属鉴权、分布式孤儿文件清理 |
| | `svc-notify` | `/api/notify` | 邮件 / Webhook / 站内信统一可靠投递（两阶段租约重试） |
| | `svc-jobs` | `/api/jobs` | 异步任务队列与 Cron 定时调度（防慢回调占锁 + 崩溃自动恢复） |
| | `svc-openapi` | `/api/openapi` | 外部合作方 AppKey 凭据签发、Scope 授权与日调用配额治理 |
| | `svc-data` | `/api/data` | 多数据集 Webhook 验签采集与标准开放 API 分发 |
| | `svc-demo` | `/api/demo` | Python FastAPI 最小接入参考样板 |
| **AI 原生底座** | `svc-ai` | `/api/ai` | **API 网关（多协议转换 + 国内外智能代理分流） + 官方 CLI 按需安装与 Web 终端任务中心** |

</details>

### 深入阅读（独立技术专题）

- 🗺️ **[最新架构全景与核心链路逻辑图解](docs/architecture-overview.zh-CN.md)**：总体四层拓扑、南北向加密 × 东西向明文判定树、单库多 Schema 隔离、OAuth 跳板、支付防超退与热插拔时序图。
- 📘 **[技术契约与内部机制参考手册](docs/technical-reference.zh-CN.md)**：`/auth` 接口细节、JWT 验签规范、`service.yaml` 完整字段、`pctl` 全命令表、Nacos/Apollo 协议细节与共享 SDK（`pfauth` / `pform` / `pfinertia` / `pfcrypto`）。
- 📗 **[多机分布式部署、代理网络与 AI CLI 实战指南](docs/scaling-and-proxy-guide.zh-CN.md)**：单机多副本、多机 `*_UPSTREAMS` 集群、Kubernetes、三种代理模式与 AI CLI 网页授权完整配置。
- 📙 **[AI Agent 与开发者参考蓝图 (`AGENTS.md`)](AGENTS.md)** · **[五步开发接入新服务](docs/adding-a-service.md)** · **[总体架构设计 (17 ADRs)](docs/architecture-v2.md)** · **[文档总导航](docs/README.md)**。
