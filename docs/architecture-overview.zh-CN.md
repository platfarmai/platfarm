# PlatFarm 最新架构全景与核心链路逻辑图解

**简体中文** · [返回主页](../README.zh-CN.md) · [技术契约参考手册](technical-reference.zh-CN.md) · [多机扩容与代理指南](scaling-and-proxy-guide.zh-CN.md) · [文档总导航](README.md)

本文档以**架构拓扑图 + 核心状态/时序逻辑图**的形式，完整呈现 PlatFarm 最新生产架构：**单库多 Schema 自动隔离、南北向密文 × 东西向内网明文零损耗通信、全渠道 OAuth2/OIDC 与第三方加密重定向跳板、多渠道收单防超退、两阶段崩溃自愈队列、以及 `<50ms` 零停机插件热插拔体系**。

---

## 1. 平台总体四层拓扑全景图

PlatFarm 严格遵循**「底座极度收敛、业务外置解耦、全组件无状态水平扩展」**原则：对外仅暴露 `:18000` 唯一入口（**默认且优先推荐基于 Cloudflare Pingora 的原生 Rust 网关 `pf-gateway`**，实测 `~6 MiB` RSS / `0.85 ms` P50 延迟 / `140s` 优雅排空，完全兼容 `gateway/kong.yml`，并保留 `PF_GATEWAY_ENGINE=kong` 一键回退 Kong 3.9）；对内核心服务与官方插件运行在无状态容器网络，默认共享单个物理 PostgreSQL 实例并通过**每服务独立 Schema** 实现 100% 表级与迁移隔离。

```mermaid
flowchart TB
    subgraph External["外部公网接入层 (Untrusted North-South Network)"]
        Browser["Web 浏览器 / 管理台 SPA"]
        Mobile["iOS / Android / 小程序客户端"]
        Partner["外部合作方系统 / 第三方业务站点"]
    end

    subgraph Ingress["唯一流量入口与零停机网关层 (:18000 Public / :8001 Hot-Reload)"]
        Kong["Cloudflare Pingora Rust 网关 (默认 · ~6 MiB RSS · <1ms P50 · RS256 验签 · Redis 秒级吊销 · 原子热重载 · Kong 3.9 兼容回退)"]
    end

    subgraph CoreNet["核心无状态微服务内网 (core-net · 东西向高速明文直通)"]
        Auth["auth 身份核 + console 统一管理壳 (同源 Cookie SSO)"]
        Crypto["svc-crypto 全密文防重放隧道 (/api/crypto/tunnel)"]
        OAuth["svc-oauth 全渠道 OIDC/OAuth2 + 第三方 HMAC/AES 跳板"]
        Gov["治理与商业化中台: svc-config · svc-grants · svc-audit · svc-billing · svc-pay"]
        Biz["通用能力与 AI 中台: svc-users · svc-file · svc-notify · svc-jobs · svc-openapi · svc-data · svc-ai"]
    end

    subgraph Storage["数据与状态底座 (Single-DB Multi-Schema 默认 + 按需物理拆库)"]
        PG[("PostgreSQL 主实例 (DATABASE_URL) · public / svc_users / svc_oauth / svc_config / svc_pay ... 独立 Schema")]
        DedicatedPG[("可选独立高负载库 (<SVC>_DATABASE_URL 按需热拆)")]
        RedisS3[("Redis (限流/吊销态) + S3/MinIO (预签名对象存储)")]
    end

    subgraph SideInfra["按需隔离基础设施 (--profile proxy / --profile ai-cli)"]
        Proxy["outbound-proxy 统一跨境出口 (国内直连 × 海外自动走代理)"]
        AICLI["ai-cli-worker 网页真 PTY 沙箱 (Claude / Codex / Antigravity / Grok 持久化免重装)"]
    end

    subgraph Sandbox["第三方插件零信任沙箱与静态市场 (net-plugin-* & market-index)"]
        MarketCDN["静态插件市场 (GitHub Pages CDN + Git Raw 自动容灾)"]
        Plugin["生态与行业插件容器 (svc-sub 订阅 · svc-rag 知识库 · svc-realtime 实时推送 · svc-cms)"]
        SquidPG["专属 plugin-pg 隔离库 + Squid 域名白名单代理"]
    end

    Browser & Mobile & Partner -->|"HTTPS / 全密文信封"| Kong
    Kong --> Auth & Crypto & OAuth & Gov & Biz & Plugin
    Crypto -.->|"边界解密后内网明文转发"| Kong
    Auth & OAuth & Gov & Biz --> PG & RedisS3
    Biz -.->|"超大吞吐服务可选覆盖"| DedicatedPG
    OAuth & Biz -->|"海外域名智能分流"| Proxy
    Biz --> AICLI
    AICLI --> Proxy
    MarketCDN -.->|"pctl market install"| Plugin
    Plugin --> SquidPG
    SquidPG -.->|"白名单核验后级联出网"| Proxy
```

---

## 2. 南北向公网密文 × 东西向内网明文零损耗通信架构

### 2.1 设计动机：安全与吞吐不妥协

- **南北向（North-South，公网客户端 ↔ 网关/服务）**：暴露于公共 Wi-Fi、抓包代理（Charles/Fiddler）、逆向分析与重放攻击风险之下，高敏接口（登录、支付、核心表单）需要 **ECDH P-256 / PSK + AES-256-GCM 双向全密文 + 时间戳/Nonce 防重放**。
- **东西向（East-West，容器隔离内网 `core-net` 微服务互调）**：运行在零公网端口暴露的二层隔离网络内，高频 RPC/HTTP 调用（如 `svc-pay` 扣减 `svc-billing`、写入 `svc-audit`、`svc-jobs` 触发回调）若强制加解密，会产生无谓的缓冲拷贝与 CPU 损耗。
- **架构准则**：**加解密在公网接入边界终结，内网微服务互调默认走原生明文快路径（Zero-Copy & Zero-Crypto Overhead）**。

### 2.2 `pfcrypto.Middleware` 与网关流量判定决策树

```mermaid
flowchart TD
    Req["收到 HTTP 请求进入微服务 / 网关"] --> CheckHdr{"携带 X-PF-Encrypted: 1 ?"}

    CheckHdr -->|"是 (客户端主动发密文)"| VerifyReplay["校验 TS 时钟窗口 (±300s) + Nonce 防重放表"]
    VerifyReplay -->|"重放或超时"| Reject409["拦截返回 401 / 409 Conflict"]
    VerifyReplay -->|"通过"| DecryptBody["AES-256-GCM 解密还原 JSON 请求体 → 执行业务 Handler → 加密 2xx JSON 响应"]

    CheckHdr -->|"否 (明文请求)"| CheckExempt{"命中免密路径? (/healthz, /readyz, /metrics, ExemptPaths)"}
    CheckExempt -->|"是"| PlainFastPath["零损耗明文直通 (不分配缓冲、不执行 AES-GCM)"]

    CheckExempt -->|"否"| CheckInternal{"是否东西向内网调用? (IsInternalEastWestRequest)"}
    CheckInternal -->|"判定条件 A: 无 X-Forwarded-* 网关头 且 RemoteAddr 为 Loopback/RFC1918 私网容器"| PlainFastPath
    CheckInternal -->|"判定条件 B: 携带经 /pf/jwt.pub RS256 验签通过的 tokenType=service 内部令牌"| PlainFastPath

    CheckInternal -->|"否 (来自公网网关的南北向外部调用)"| CheckForce{"开启 RequireExternalEncryption ?"}
    CheckForce -->|"是 且为写请求/带请求体"| Reject400["拒绝明文外部调用: 400 (要求 X-PF-Encrypted: 1)"]
    CheckForce -->|"否 (按需加密模式) 或 外部只读 GET"| RunHandler["执行业务 Handler"]
    RunHandler --> CheckRespEnc{"开启 AlwaysEncryptResponse 或 RequireExternalEncryption 或 Accept-PF-Encrypted: 1 ?"}
    CheckRespEnc -->|"是"| EncryptResp["对外部调用方加密 2xx JSON 响应 (X-PF-Encrypted: 1)"]
    CheckRespEnc -->|"否"| PlainResp["返回普通 JSON 响应"]
```

### 2.3 全密文隧道（`svc-crypto`）端到端时序与内网直通衔接

对于不希望改动任何业务代码的场景（或前端希望连**请求路径 URL 本身也对抓包工具隐藏**），外部客户端统一请求 `POST /api/crypto/tunnel`，在边界完成脱壳后以高速内网明文调用目标微服务：

```mermaid
sequenceDiagram
    autonumber
    participant Client as 外部 Web / App (WebCrypto)
    participant Kong as Kong 网关 (:18000)
    participant Crypto as svc-crypto 加密隧道
    participant Order as 业务服务 (如 svc-pay)
    participant Billing as 内部服务 (如 svc-billing)

    Client->>Kong: GET /api/crypto/public/handshake
    Kong->>Crypto: 路由公开握手请求
    Crypto-->>Client: 返回活跃服务端 P-256 公钥 (kid, pubKey, serverTime)

    Note over Client: 本地生成临时 P-256 密钥对 (EPK) · ECDH + HKDF-SHA256 派生独立 reqKey 与 resKey
    Client->>Kong: POST /api/crypto/tunnel (全密文信封: epk + iv + ct + ts + nonce, 抓包不可见真实路径)
    Kong->>Crypto: 转发密文信封
    Note over Crypto: 1. Nonce 唯一性原子写入防重放 · 2. ECDH 派生解密得内层 {method, path, body} · 3. 校验通道路径白名单

    Crypto->>Order: 内网明文转发 POST /api/pay/orders (保留用户 Authorization JWT)
    Order->>Billing: 东西向内网调用 POST http://svc-billing:8080/api/billing/charge (service JWT, 明文零损耗!)
    Billing-->>Order: 明文 JSON 扣费结果 (<1ms, 零加解密 CPU 开销)
    Order-->>Crypto: 明文业务响应 JSON

    Note over Crypto: 使用同一会话派生的 resKey 执行 AES-256-GCM 响应加密
    Crypto-->>Client: 返回 X-PF-Encrypted: 1 全密文响应信封
    Note over Client: 浏览器 WebCrypto 用本地 resKey 解密还原业务 JSON
```

### 2.4 ECDH 主密钥平滑轮换状态机（零断连）

```mermaid
stateDiagram-v2
    [*] --> active: 首次启动自举或点击轮换生成 P-256 密钥对
    active --> retiring: 管理员触发 rotateKey (新密钥接管 handshake 下发)
    retiring --> revoked: 存量客户端会话平滑过渡完成后手动吊销
    revoked --> [*]

    note right of active
        /public/handshake 仅下发当前 active 公钥
    end note
    note right of retiring
        宽限态：不再下发给新握手，但仍解密在途客户端请求，确保轮换零报错
    end note
```

---

## 3. 单实例单库 + 每服务独立 Schema 自动隔离与扩容逻辑

早期微服务常见的「13 个服务建 13 个物理数据库」会导致新装环境需执行繁琐的初始化脚本、备份碎片化且空闲连接开销成倍膨胀。PlatFarm 采用**「单实例单库默认共享 + PostgreSQL Schema 级强隔离 + 按需无缝拆物理库」**架构：

```mermaid
flowchart LR
    Env[".env 仅需配置单个 DATABASE_URL"] --> Sync["pctl sync 自动为各服务注入 PF_SHARED_DATABASE_URL 与 PF_DB_SCHEMA=svc_<name>"]
    Sync --> Boot["服务启动调用 pform.MustEnvDSN('<SVC>_DATABASE_URL')"]

    Boot --> Override{"显式配置了专属 <SVC>_DATABASE_URL ?"}
    Override -->|"否 (95% 标准场景)"| SharedDSN["自动合成共享库 DSN (?search_path=svc_<name>)"]
    Override -->|"是 (高吞吐核心服务独立拆库)"| DedicatedDSN["直连独立物理库 / 独立 RDS 实例"]

    SharedDSN --> Open["pform.Open 自动执行 CREATE SCHEMA IF NOT EXISTS svc_<name>"]
    DedicatedDSN --> Migrate
    Open --> Migrate["pform.MigrateSQL 获取 (db, schema) 级 pg_advisory_lock 串行执行 migrations/*.sql"]

    Migrate --> Result["各服务表与 schema_migrations 100% 隔离 · 单测 :memory: SQLite 自动适配 BIGSERIAL/TIMESTAMPTZ/JSONB"]
```

---

## 4. `svc-oauth` 全渠道身份联邦、Web3 非托管钱包登录与第三方站点/DApp 加密跳板逻辑

`svc-oauth` 同时承担**「平台内部 Web2 + Web3 统一登录」**与**「外部异构站点 / DApp 免建认证的安全跳板（Identity Broker）」**双重角色：
- 内置 **Google、Discord、GitHub、微信（WeChat）、飞书（Feishu）** 预设，并支持后台**零改代码新增任意标准 OIDC / OAuth2 渠道**；
- 原生内置 **100% 非托管 Web3 钱包免密登录与已有账号绑钱包**（`/api/oauth/web3/challenge` → `verify` / `bind`）：纯 Go 实现 **EVM `EIP-4361 SIWE`（`secp256k1 ecrecover`，兼容 MetaMask / OKX / Rabby）** 与 **Solana `SIWS`（`Ed25519` Base58，兼容 Phantom / Backpack）**，零 Gas 消耗、私钥永不出钱包；
- 认证或钱包验签成功后既可签发平台内部 SSO 会话（分支 A），也可按白名单安全重定向至外部第三方站点或独立 DApp（分支 B，支持 `HMAC-SHA256 + AES-256-GCM` 密文推送或一次性 `ticket` 后台核销）。

```mermaid
sequenceDiagram
    autonumber
    participant User as 终端用户浏览器
    participant ThirdSite as 第三方业务系统 (如独立站/论坛/工单)
    participant OAuth as svc-oauth (/api/oauth)
    participant IdP as 外部身份源 (Google / Discord / 微信 / 自定义 OIDC)
    participant Auth as 平台 auth 核心

    alt 分支 A：平台内部应用默认登录 (client_id 为空)
        User->>OAuth: GET /api/oauth/authorize/google
        OAuth->>IdP: 跳转授权 (海外渠道自动经 outbound-proxy 换取 Token 与身份信息)
        IdP-->>OAuth: 回调 code → 解析标准化 Profile (provider, sub, email, avatar)
        OAuth->>Auth: 内网调用 POST /internal/auth/external-login
        Auth-->>User: 种下同源 pf_access Cookie 并进入平台应用
    else 分支 B：第三方外部 URL 安全重定向跳板 (携带白名单 client_id + redirect_uri)
        ThirdSite->>User: 引导跳转 /api/oauth/authorize/discord?client_id=forum&redirect_uri=https://forum.example.com/cb
        User->>OAuth: 校验 client_id 启用态与 redirect_uri 严格前缀白名单 + 签名防篡改 state
        OAuth->>IdP: 完成 Discord OAuth2 授权并拉取用户身份
        IdP-->>OAuth: 返回外部身份 Profile
        Note over OAuth: 使用该 Client 专属密钥封装 AES-256-GCM 密文载荷 + HMAC-SHA256 防篡改签名 + 60秒一次性 Ticket
        OAuth-->>User: 302 重定向回 https://forum.example.com/cb?pf_payload=...&pf_ts=...&pf_sig=...&ticket=...
        User->>ThirdSite: 携带签名参数落地回调页
        opt 方式 1：本地零网络开销验签解密 或 方式 2：服务端一次性核销
            ThirdSite->>OAuth: POST /api/oauth/external/verify (ticket + client_secret, 阅后即焚防重放)
            OAuth-->>ThirdSite: 返回标准认证用户 JSON
        end
    end
```

---

## 5. 商业化资金安全：`svc-billing` 行锁钱包与 `svc-pay` 两阶段防超退逻辑

平台将「内部额度账本（`svc-billing`）」与「外部真实资金渠道收单/退款/转账（`svc-pay`：Stripe / PayPal / 微信支付 v3 / 支付宝 / 易支付）」清晰解耦，并在两侧均实施数据库事务级防并发穿透保护：

```mermaid
sequenceDiagram
    autonumber
    participant Caller as 业务服务 / 管理台
    participant Pay as svc-pay 统一收单插件
    participant DB as PostgreSQL (svc_pay Schema)
    participant Channel as 外部支付网关 (Stripe / 微信 / 支付宝 / PayPal)

    Caller->>Pay: POST /api/pay/orders/{orderNo}/refund (amount, reason)
    Pay->>DB: Phase 1 开启事务: SELECT ... FOR UPDATE 行级排他锁锁定支付单
    Note over Pay,DB: 校验 status == paid 且 refunded_amount + req_amount <= total_amount · 预占额度防并发双花超退!
    Pay->>DB: 写入 refund 记录 (status=pending) + 累加预占额 → 提交短事务释放连接池

    Pay->>Channel: Phase 2 锁外发起外部网络退款 API (慢网络绝不占用数据库连接锁!)
    alt 渠道退款成功
        Channel-->>Pay: 返回渠道退款单号
        Pay->>DB: 更新 refund status=succeeded
        Pay-->>Caller: 200 OK 退款成功
    else 渠道退款失败 / 拒绝
        Channel-->>Pay: 返回渠道错误原因
        Pay->>DB: 补偿事务回退预占 refunded_amount 并标记 refund status=failed
        Pay-->>Caller: 502 / 400 返回明确失败原因 (账面分毫不差)
    end
```

---

## 6. 异步任务与通知投递：两阶段租约领取与崩溃自愈状态机

`svc-jobs` 与 `svc-notify` 严禁在持有数据库事务锁期间发起外部 HTTP / SMTP 慢调用，采用 `FOR UPDATE SKIP LOCKED` 租约机制支撑多机多副本无锁竞争水平扩容：

```mermaid
stateDiagram-v2
    [*] --> pending: 任务入队 / Cron 到期生成
    pending --> running: Worker 节点短事务抢占 (FOR UPDATE SKIP LOCKED, 写入 lease_until = now + 2m)
    running --> succeeded: 锁外执行回调成功 → 标记完成
    running --> pending: 执行报错且 attempts < max_attempts (指数退避写入 next_run_at)
    running --> pending: 节点断电/OOM 崩溃导致 lease_until 超时 → 存活节点巡检自动回收重跑!
    running --> dead: 达到最大重试次数进入死信态 (支持后台人工一键重放)
    succeeded --> [*]
```

---

## 7. 全栈开发与插件市场 `<50ms` 零停机蓝绿热挂载全流程

从开发者一行命令创建外部全栈工程，到上架静态插件市场，再到生产集群零闪断热安装：

```mermaid
sequenceDiagram
    autonumber
    participant Dev as 开发者 / CI 流水线
    participant Market as 静态插件市场 (market-index CDN + Git Raw)
    participant PCTL as 生产主机 pctl / 管理控制台
    participant Docker as 容器引擎 & PostgreSQL
    participant Kong as Kong 网关 (:8001/config)

    Dev->>Dev: pctl new svc-order --full --out ../my-app/svc-order (自动装配 pfauth + pform + pfinertia + Vue3 + pf-ui)
    Dev->>Dev: go test ./... (:memory: SQLite 毫秒级单测) & 构建含 /.platfarm/plugin.yaml 的自包含 OCI 镜像
    Dev->>Market: 提交索引 PR → 自动校验契约、锁定 GHCR sha256 Digest 并发布静态 JSON

    PCTL->>Market: pctl market install svc-order (优先 GitHub Pages CDN, 不可达自动回退 Git Raw)
    PCTL->>Docker: 1. 自动创建隔离网络 net-plugin-* 与专属库/Schema · 2. 拉起插件容器与 Squid 白名单代理
    PCTL->>Docker: 3. 蓝绿契约闸门探针 (/contract-test): 无 Token 401 + 合法 Token 200 + 篡改 Token 401
    alt 契约测试任一失败
        PCTL->>Docker: 自动销毁隔离容器，拒绝切入线上网关 (生产流量 0 影响)
    else 契约 100% 通过
        PCTL->>Kong: 4. 热挂载网关至隔离网络并推送内存声明式路由 (POST :8001/config, <50ms 生效)
        Kong-->>PCTL: 全程不重启网关进程，不断开任何在途 HTTP 或大模型 SSE 流式连接!
    end
```

---

## 8. SaaS 商业化闭环、知识库 RAG 与实时推送协同逻辑（`svc-sub` × `svc-rag` × `svc-realtime`）

借助统一内网客户端 `sdk/go/pfclient`（自动缓存 `service` 令牌并走东西向明文零损耗快路径），业务插件与平台底座形成完整的 **AI 产品商业化生产闭环**：

```mermaid
sequenceDiagram
    autonumber
    participant Browser as 租户浏览器 (SSE/WS 长连接)
    participant Sub as svc-sub 套餐与卡密中心
    participant Pay as svc-pay 多渠道收单
    participant Bill as svc-billing 行锁额度钱包
    participant RT as svc-realtime 实时推送网关
    participant RAG as svc-rag 知识库混合检索

    Browser->>Sub: 购买 Pro 套餐 或 输入促销卡密 PF-XXXX-XXXX
    opt 在线支付链路
        Sub->>Pay: pfclient.PayCreateOrder 创建微信/Stripe 收银单
        Pay-->>Sub: 支付成功回调 (CAS 幂等跃迁 pending -> paid, 到期顺延)
    end
    Sub->>Bill: pfclient.BillingTopup (Idempotency-Key 防双发, 原子发放 5000 额度)
    Sub->>RT: pfclient.RealtimePush 推送套餐生效与到账事件
    RT-->>Browser: EventSource / WebSocket 毫秒级弹窗通知到账!

    Browser->>RAG: POST /api/rag/query 发起企业知识库问答检索
    Note over RAG: pform.TenantRepo 强租户隔离 · BM25 双语词法分 × 256/1536维余弦分 → RRF 融合排序
    RAG-->>Browser: 返回 Top-K 精准溯源切片与组装好的大模型 Context Prompt
```

---

## 9. 零 Sidecar 智能体网格（Agent Mesh：`svc-mesh` · MCP + Google A2A 双栈架构）

传统多智能体框架常共用单一特权密钥、缺乏跨租户隔离与死循环熔断；若效仿重型 Service Mesh 为每个容器挂载 Sidecar，又会让单机内存翻倍。PlatFarm 采用**「清单驱动自动汇聚（`PF_MCP_CATALOG`）+ 零 Sidecar 协议与护栏中枢（`svc-mesh`）」**设计：

### 9.1 智能体网格总体协同拓扑图

```mermaid
flowchart TB
    ExtIDE["外部 AI 客户端 (Cursor · Claude Desktop · Antigravity · Web 端)"] -->|"MCP JSON-RPC 2.0 / A2A HTTP"| KongGW["Kong :18000 (锚定真实用户身份与 TenantID)"]

    subgraph MeshCore["svc-mesh 零 Sidecar 智能体网格中枢 (/api/mesh)"]
        Catalog["全局工具与专职 Agent 注册表 (pctl sync 自动注入 PF_MCP_CATALOG + 自定义工具)"]
        Supervisor["Supervisor 语义路由器 & Google A2A 委派器"]
        Guardrails["四重企业级护栏: 1. OBO 租户继承与最小 Scope 降权 · 2. X-PF-Mesh-Hop 环路/跳数熔断 · 3. 单任务积分预算上限 · 4. 高危工具 HITL 人工审批闸门"]
    end

    subgraph Compute["异构推理算力层"]
        LLMAgent["毫秒级 API 智能体 (svc-ai)"]
        CLIAgent["重型沙箱智能体 (ai-cli-worker)"]
        RemoteA2A["外部合作方远程 A2A Agent"]
    end

    subgraph GovernedTools["平台全量微服务即受控 MCP Tools (内网明文零损耗调用)"]
        ToolRAG["rag.query / rag.list_collections"]
        ToolSubPay["sub.current_entitlement / pay.create_order / pay.refund (需审批!)"]
        ToolInfra["svc-billing 扣点 · svc-realtime 实时弹窗 · svc-audit 全链路留痕"]
    end

    KongGW --> MeshCore
    Catalog --> Supervisor --> Guardrails
    Guardrails --> LLMAgent & CLIAgent & RemoteA2A
    Guardrails -->|"透传 X-PF-User-Token (OBO) + X-PF-Mesh-Hop"| ToolRAG & ToolSubPay & ToolInfra
```

### 9.2 A2A 专职委派与高危工具人工审批（Human-in-the-Loop）时序逻辑图

```mermaid
sequenceDiagram
    autonumber
    participant User as 业务人员 / 管理员浏览器
    participant Mesh as svc-mesh 智能体网格
    participant FinAgent as finops-specialist 财务智能体
    participant RT as svc-realtime 实时推送
    participant Pay as svc-pay 收付中心

    User->>Mesh: POST /api/mesh/a2a/tasks ("对订单 ORD-1001 发起 99 元原路退款")
    Note over Mesh: 1. 校验 X-PF-Mesh-Hop < maxHops 且无环路 · 2. Supervisor 匹配技能路由至 finops-specialist
    Mesh->>FinAgent: 委派子任务 (hop=1, 锁定最大预算 maxCredits)
    FinAgent->>Mesh: 请求调用工具 pay.refund (orderNo=ORD-1001, amount=9900)
    Note over Mesh: 校验 finops-specialist 具备 svc-pay:pay.refund.write 权限 · 检测到 approval_required=true!

    Mesh->>Mesh: 拦截真实下游调用 → 写入 mesh_approvals(status=pending) 并将任务置为 awaiting_approval
    Mesh->>RT: pfclient.RealtimePush 广播高危操作待审批事件
    RT-->>User: 管理台毫秒级弹出待审批卡片 (#approvalId)
    Mesh-->>User: 返回 { status: "awaiting_approval", approvalId }

    User->>Mesh: 管理员点击「批准放行」 POST /api/mesh/approvals/{id}/decide (approve)
    Mesh->>Pay: 携带原发起人 X-PF-User-Token (OBO) 执行 POST /api/pay/v1/refunds
    Pay-->>Mesh: 两阶段行锁防超退执行成功
    Mesh-->>User: 更新 mesh_runs 状态为 succeeded 并记录完整审计瀑布流!
```

---

## 10. 异步批量导入导出与文件中心协同逻辑（`svc-io` × `svc-file` × `svc-realtime`）

海量数据导入导出绝不能在同步 HTTP 请求内阻塞执行，也绝不能把临时文件堆在无状态业务容器本地磁盘。`svc-io` 通过**两阶段租约后台队列 + 原生零 CGO `.xlsx`/BOM-CSV/JSONL 编解码 + `svc-file` S3/MinIO 预签名直传直下**实现全链路无状态解耦：

```mermaid
sequenceDiagram
    autonumber
    participant Browser as 用户浏览器
    participant FileSvc as svc-file 文件管理中心
    participant S3 as MinIO / S3 对象存储
    participant IO as svc-io 异步导入导出中心
    participant Biz as 目标业务服务 (如 svc-order)
    participant RT as svc-realtime 实时推送

    rect rgb(240, 248, 255)
        Note over Browser,RT: 场景 A：大文件异步批量导入 + 失败行报告归档
        Browser->>FileSvc: 1. POST /api/file/upload-url 申请预签名上传
        Browser->>S3: 2. 浏览器直传 .xlsx / .csv 源文件 (不占网关内存)
        Browser->>IO: 3. POST /api/io/imports (提交 sourceFileId + 模板编码, 立即返回 202 pending)
        IO->>FileSvc: 4. 后台租约 Worker 携带 OBO 身份获取下载链接并流式读取 S3 源文件
        IO->>Biz: 5. 逐行校验必填/类型 → 合法行分批写入目标服务 (非法行收集错误原因)
        opt 存在校验失败行
            IO->>FileSvc: 6. 自动生成「失败行明细 CSV」并经预签名 PUT 归档至 svc-file (errorFileId)
        end
        IO->>RT: 7. 推送实时进度与完成通知 (succeeded / partial_failed)
    end

    rect rgb(245, 255, 245)
        Note over Browser,RT: 场景 B：海量数据异步导出归档
        Browser->>IO: 1. POST /api/io/exports (format=xlsx/csv/jsonl, 立即返回 202 pending)
        IO->>Biz: 2. 后台 Worker 拉取业务数据 → 纯 Go 编码生成原生 OpenXML .xlsx 或防乱码 CSV
        IO->>FileSvc: 3. pfclient.FileUploadBytes 预签名直传归档至 S3 (记录 resultFileId)
        IO->>RT: 4. 毫秒级推送导出就绪弹窗 → 浏览器经 svc-file 预签名直下成品文件!
    end
```

---

## 11. 合规外部情报采集与 AI 正文提纯流水线（`svc-scout` × `svc-rag` × `svc-mesh`）

`svc-scout` 采用**「主控轻量 Go 极速通道（RSS / Sitemap / HTTP Readability）+ 按需外部浏览器渲染沙箱桥接（`SCOUT_BROWSER_URL`）」**双层架构，内置严格的 `robots.txt`、日配额与反爬挑战即停告警机制，将公网公开资讯转化为高纯度 Markdown 沉淀入库：

```mermaid
flowchart LR
    subgraph Sources["公开合规信息源"]
        RSS["RSS 2.0 / Atom / JSON Feed"]
        Map["XML Sitemap"]
        ListPage["公开资讯列表页 / 动态 SPA"]
    end

    subgraph Scout["svc-scout 情报提纯与规则流水线 (/api/scout)"]
        Guard["合规前置护栏: SSRF 拦截 · robots.txt 核验 · 域名日配额 · 遇人机验证挑战立即停机告警"]
        L1["L1 极速 HTTP 通道 (ETag 304 增量缓存 · 占 80% 站点)"]
        L2["L2 可选浏览器渲染桥接 (SCOUT_BROWSER_URL · SPA 动态 DOM 与 API 包捕获)"]
        Prune["Readability 降噪转 Clean Markdown + 八爪鱼式 CSS/正则字段抽取 + 指纹去重"]
    end

    subgraph Sinks["平台 AI 与归档闭环"]
        RAGSink["svc-rag 知识库自动切片入库"]
        IOSink["svc-io 配图异步转存 svc-file"]
        MeshMCP["svc-mesh 暴露 scout.extract_url / list_items MCP 工具"]
    end

    RSS & Map & ListPage --> Guard
    Guard --> L1
    L1 -.->|"SPA 空壳按需降级"| L2
    L1 & L2 --> Prune
    Prune --> RAGSink & IOSink & MeshMCP
```

---

## 12. 100% 非托管 Web3 插件矩阵拓扑（`svc-oauth` × `svc-chain` × `svc-nftmail` × `svc-dex`）

PlatFarm 的区块链扩展严格遵循**「私钥永不触网（100% Non-Custodial），链下做毫秒级索引/隐私信封/订单撮合，链上做所有权验签与原子交割」**原则，底座与三大垂直 Web3 插件各司其职、深度协同：

```mermaid
flowchart TB
    Wallet["用户自有钱包 (MetaMask · Rabby · OKX · Phantom · 硬件钱包)<br/>私钥 100% 留存本地 · 仅签署 SIWE / EIP-712 / 最终上链交易"]

    subgraph BaseAuth["身份底座 (services/svc-oauth)"]
        WLogin["Web3 钱包登录与账号绑定 (/api/oauth/web3/*)<br/>纯 Go EIP-4361 SIWE (secp256k1) & Solana SIWS (Ed25519) 验签<br/>签发标准平台 RS256 JWT + 支持外部 DApp 加密重定向跳板"]
    end

    subgraph Web3Suite["非托管 Web3 业务插件矩阵 (platfarmai/demos)"]
        Chain["svc-chain (/api/chain)<br/>多链 RPC 熔断容灾池 · 纯 Go ABI ownerOf/balanceOf/ENS<br/>Reorg-Safe 防分叉确认块事件索引"]
        NFTMail["svc-nftmail (/api/nftmail)<br/>NFT 资产身份动态路由 (bayc-8888 随 ownerOf 自动移交新主人)<br/>Token-Gated 持仓门禁 + 陌生人质押邮资 + ECDH P-256 E2EE 信封"]
        DEX["svc-dex (/api/dex)<br/>多跳 AMM 最优闪兑路由 + 滑点/冲击熔断护栏<br/>零 Gas EIP-712 链下签名订单簿 (CLOB) -> 输出未签名原子结算 Calldata"]
    end

    subgraph CoreCap["零重复造轮子：复用的底座能力"]
        File["svc-file (S3/MinIO E2EE 密文信封归档)"]
        Billing["svc-billing (陌生人防钓鱼邮资冻结/认可原路退还)"]
        RT["svc-realtime (WebSocket 秒级盘口深度/区块确认/新信弹窗)"]
        Mesh["svc-mesh (DeFAI 交易寻优与 approval_required 人工确认闸门)"]
    end

    Wallet -->|"1. SIWE / SIWS 签名"| WLogin
    Wallet -->|"2. 本地加密发信 / EIP-712 零 Gas 挂单 / 最终广播"| NFTMail & DEX
    NFTMail -->|"实时核验 ownerOf & 持仓"| Chain
    DEX -->|"核验 Maker 持仓 & 追踪链上交割"| Chain
    Chain -->|"海外公链 RPC 按需经 outbound-proxy"| PublicChains[("Ethereum · Base · Arbitrum · BSC · Solana")]
    NFTMail --> File & Billing & RT
    DEX --> RT & Mesh
```
