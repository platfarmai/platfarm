<div align="center">

# PlatFarm

**大模型时代的容器化后端融合开发平台**  
*AI 负责极速生产代码，平台负责强制执行工程纪律*

[![CI](https://github.com/platfarmai/platfarm/actions/workflows/ci.yml/badge.svg)](https://github.com/platfarmai/platfarm/actions/workflows/ci.yml)
[![Release Images](https://github.com/platfarmai/platfarm/actions/workflows/release-images.yml/badge.svg)](https://github.com/platfarmai/platfarm/actions/workflows/release-images.yml)
[![Go](https://img.shields.io/badge/Go-1.26-00ADD8?logo=go&logoColor=white)](platform/auth/go.mod)
[![Polyglot](https://img.shields.io/badge/Templates-Go%20%7C%20Rust%20%7C%20Python%20%7C%20PHP-6366F1)](#23-30-秒新增服务api--全栈后台)
[![Gateway](https://img.shields.io/badge/Gateway-Kong%203.9%20DB--less-003459?logo=kong&logoColor=white)](gateway/kong.yml)
[![UI](https://img.shields.io/badge/UI-pf--ui%20%2B%20Inertia%20Vue3-18181B)](templates/web-inertia-vue/README.md)

[English](README.md) · **简体中文** · [文档总导航](docs/README.md) · [架构设计 (17 ADRs)](docs/architecture-v2.md) · [快速部署](docs/docker-compose-quickstart.zh-CN.md) · [接入教程](docs/adding-a-service.md)

</div>

---

## 1. 为什么需要 PlatFarm？

大模型让“写出一个微服务”缩短到几分钟，但把它**安全、合规地放进生产系统**往往仍需数天：鉴权怎么接？路由会不会冲突？数据库怎么隔离？第三方代码敢不敢跑？管理后台怎么免登嵌入？

PlatFarm 将这些治理成本收敛为**工具自动执行的平台纪律**——对外唯一网关、每服务一容器；Go / Rust / Python / PHP 异构第一方服务、第三方沙箱插件与 AI 生成代码，在同一套契约（**RS256 JWT × `service.yaml` 清单 × 契约测试三件套**）下融合交付。`pctl` 一条命令完成从“AI 产出”到“安全上线”，全程零手改平台文件：

| 核心能力 | 平台如何兑现 |
| :--- | :--- |
| **AI 极速全栈脚手架** | `pctl new` 生成 **Go / Rust / Python / PHP** 服务端骨架（验签、OBO、契约测试内置），搭配 `pform` + `pfinertia` + `web-inertia-vue` 极速交付带 CRUD 后台的全栈服务 |
| **文件即唯一真相源** | 网关路由（`kong.yml`）、容器编排、服务调用白名单与权限词汇全部由 `pctl sync` 从清单自动生成并入 Git，禁止手工篡改运行态 |
| **分级信任与网络沙箱** | 第一方服务信源码；第三方插件只信契约——镜像按 Digest + Cosign 锁定，运行在独立内部网络 + 专属 `plugin-pg` + Squid 域名白名单沙箱中 |
| **统一视觉与免登管理壳** | 平台控制台（`/platform/console/`）与各服务后台共享零依赖 `pf-ui` 设计系统（亮/暗/跟随系统主题联动）与同源 Cookie SSO，前端代码零 Token 管理负担 |

### 架构全景

```mermaid
flowchart TB
    Client["浏览器 / App / 外部合作方"] -->|":18000 唯一对外端口"| GW["Kong Gateway (DB-less)<br/>L1 RS256 验签 · Redis 吊销拦截 · 限流 · 响应 AES-GCM 加密"]

    subgraph Core["core-net 平台核心内网（业务容器零公网端口暴露）"]
        Auth["auth 极薄底座<br/>用户 · 多租户 · RS256/JWKS · 服务凭据"]
        Console["console 统一管理壳<br/>pf-ui 分发 · 服务启停 · 日志与审计"]
        Cap["13 个第一方底座能力服务 (services/svc-*)<br/>Go / Rust / Python / PHP · 每服务一份 service.yaml"]
        Infra[("PostgreSQL (每服务独立 pf_* 库)<br/>Redis · MinIO · Loki / Prometheus / Grafana")]
    end

    subgraph AIProxy["可选隔离扩展层 (--profile proxy / --profile ai-cli)"]
        Proxy["outbound-proxy (Mihomo :7897)<br/>统一出网代理 / 复用外部 Clash"]
        CLIWorker["ai-cli-worker (Web Console PTY)<br/>按需安装 claude · codex · agy · grok<br/>持久化卷升级零丢失"]
    end

    subgraph Sandbox["net-plugin-* 第三方插件隔离沙箱"]
        Plugin["第三方插件容器<br/>镜像 Digest + Cosign 锁定"]
        PluginPG[("专属 plugin-pg")]
        Egress["Squid 域名白名单出网代理"]
    end

    GW --> Auth & Console & Cap
    GW --> Plugin
    Auth & Cap --> Infra
    Cap -.->|"智能分流 / 受控内网"| Proxy & CLIWorker
    CLIWorker --> Proxy
    Plugin --> PluginPG & Egress
```

**三条不可妥协的设计信条**：
1. **底座极薄**：平台唯一的“底座”只有 `auth`（用户 + 多租户 + RS256 JWT 签发/吊销 + 粗角色，Go ≤1000 行），任何业务概念不得进入；文件、通知、AI 网关、权限分配等全部是平级无特权的能力服务。
2. **契约即接口**：服务接入平台的唯一负担是验一个 `/pf/jwt.pub` 公钥；平台纳管服务的唯一依据是一份 `service.yaml` 清单，清单之外无口头约定。
3. **不过闸门不上线**：任何服务或插件必须通过 `pctl check --e2e` 契约三件套（无 Token `401` / 有效 Token `200` / 篡改 Token `401`）。

---

## 2. 快速上手

### 2.1 一键开箱（只需 Docker 的干净机器）

```bash
git clone --recurse-submodules https://github.com/platfarmai/platfarm.git platfarm && cd platfarm
cp .env.example .env                          # 默认连接捆绑 PostgreSQL / Redis / MinIO
docker compose --profile bundled-db --profile bundled-s3 up -d --build
```

> **无源码镜像部署（Path B，无需安装 Go）**：从 [pctl Releases](https://github.com/platfarmai/pctl/releases) 下载二进制 → 执行 `pctl init` → 配合 `deploy/compose.release.yml` 启动。详见 [Compose 快速指南](docs/docker-compose-quickstart.zh-CN.md) 与 [使用预构建镜像](docs/consuming-images.zh-CN.md)。已有外部 PostgreSQL / RDS 或外部 S3/OSS 时，修改 `.env` 对应地址并去掉 `--profile` 即可。

验证平台入口（开发种子账号 `admin / admin123`、`alice / user123`）：

```bash
# 1. 登录换取 access (2h) + refresh (30d) Token 对
curl -s -X POST http://localhost:18000/auth/login \
  -H "Content-Type: application/json" -d '{"Username":"admin","Password":"admin123"}'

# 2. 携带 Token 调用受保护路由（不带 Token 在网关 L1 直接返回 401）
curl -s http://localhost:18000/api/demo/me -H "Authorization: Bearer <accessToken>"

# 3. 公开路由免登录直通
curl -s http://localhost:18000/api/demo/public/ping
```

### 2.2 构建平台 CLI `pctl`（首次一次）

```bash
git submodule update --init --recursive   # 若克隆时未加 --recurse-submodules
go -C tools/pctl build -o pctl.exe .      # Linux / macOS 输出为 -o pctl
```

### 2.3 30 秒新增服务（API / 全栈后台）

```bash
# 1. 生成第一方服务骨架（默认 Go + Gin；可选 --lang rust | py | php）
./tools/pctl/pctl.exe new svc-hello

# 2.（可选）需要 CRUD 管理后台？拷贝 Inertia + Vue 3 + pf-ui 脚手架并在 Go 端配对 pform + pfinertia
cp -r templates/web-inertia-vue services/svc-hello/web

# 3. 清单同步 → 自动注入平台 SDK、生成网关路由与 Compose 编排
./tools/pctl/pctl.exe sync
docker compose up -d --build svc-hello && docker compose restart gateway

# 4. 执行容器内契约测试三件套闸门
./tools/pctl/pctl.exe check --e2e
```

详细教程：[五步接入服务](docs/adding-a-service.md) · [Inertia + Vue 全栈后台脚手架](templates/web-inertia-vue/README.md) · [Path B 挂载服务](docs/adding-a-service-on-path-b.md)。

### 2.4 统一管理控制台与沙箱插件体验

- **统一管理壳**：浏览器打开 **`http://localhost:18000/platform/console/`**（本机直连调试端口 `http://localhost:18001`），使用 `admin / admin123` 登录即可在同一左侧栏壳内查看服务状态、启停容器、检索日志审计，并以同源 SSO 免二次登录嵌入各服务的管理后台。
- **第三方登录试玩（无需外部账号）**：
  ```bash
  curl -sL http://localhost:18000/api/oauth/mock/authorize
  curl -s -X POST http://localhost:18000/api/oauth/exchange \
    -H "Content-Type: application/json" -d '{"code":"<exchangeCode>"}'
  ```
- **沙箱插件热插拔与联邦插件商店**：
  ```bash
  ./tools/pctl/pctl.exe install ./path/to/plugin/                # 本地目录或 OCI 自包含镜像（ghcr.io/org/plugin:v1）一键直装
  ./tools/pctl/pctl.exe disable|enable|uninstall svc-plugin-x    # Kong Admin :8001/config 内存级零停机热切换
  ```
  也可直接在平台管理壳 **`/platform/console/` →「插件商店」** 可视化检索多源索引、审阅绿/黄/橙三级权限评分并一键安装。业务垂直孵化示例与独立毕业套件见 **[platfarmai/demos](https://github.com/platfarmai/demos)** 与 **[platfarmai/platfarm-cms](https://github.com/platfarmai/platfarm-cms)**。

---

## 3. 内置能力与全栈生态矩阵

### 3.1 底座与 13 个核心能力服务

| 领域 | 服务 ID | 网关挂载 | 语言 / UI | 核心职责 |
| :--- | :--- | :--- | :--- | :--- |
| **身份底座** | `auth` | `/auth` | Go | 用户认证、多租户身份、RS256 JWT 签发/轮换/Redis 吊销、JWKS、服务凭据 |
| **用户与授权** | `svc-users` | `/api/users` | Go + Inertia Vue | 自助注册、邮箱验证、找回密码、TOTP 双因素、账号中心与用户管理台 |
| | `svc-oauth` | `/api/oauth` | Go | 外部身份联合登录（GitHub / 微信 / 本地 Mock Provider） |
| | `svc-grants` | `/api/grants` | Go + Inertia Vue | 跨服务业务角色集中分配与成员查询（驱动清单 `roles` 词汇表） |
| **治理与商业化** | `svc-config` | `/api/config` | Go + Inertia Vue | 多租户动态热配置与 AES-GCM 密钥保管（支持上游桥接与下游兼容 **Nacos / Apollo**） |
| | `svc-audit` | `/api/audit` | Go + Inertia Vue | 多租户全集群只追加（Append-Only）合规审计账本，汇总管理壳与各服务敏感操作 |
| | `svc-billing` | `/api/billing` | Go + Inertia Vue | 多租户额度钱包与幂等原子计量扣费账本（`FOR UPDATE` 防并发超扣，赋能插件商业化） |
| **通用平台能力** | `svc-file` | `/api/file` | Go | MinIO/S3 预签名直传直下、归属判定、分布式锁孤儿清理、AES-GCM 响应加密 |
| | `svc-notify` | `/api/notify` | Go + Inertia Vue | 邮件 / Webhook / 站内信统一出口（两阶段租约投递 + 指数退避重试） |
| | `svc-jobs` | `/api/jobs` | Go + Inertia Vue | 异步任务队列与 Cron 定时调度（两阶段租约防长连接占锁 + 崩溃任务自动回收） |
| | `svc-openapi` | `/api/openapi` | Go + Inertia Vue | 外部合作方 App 凭据管理、Scope 放行与基于 Loki 的日配额限流 |
| | `svc-data` | `/api/data` | Go | 零代码多数据集 Webhook 采集（HMAC-SHA256 验签）与开放 API 标准分发 |
| | `svc-demo` | `/api/demo` | Python | FastAPI 参考示范服务（公开/受保护路由、开放 API Scope、原生内嵌控制台） |
| **AI 底座能力** | `svc-ai` | `/api/ai` | Go + Inertia Vue + xterm.js | **双模 AI 中心**：① API 模式（Anthropic ↔ OpenAI 互转 + **按 Provider 智能直连/代理分流**）；② CLI 模式（后台点选按需安装 `claude`/`codex`/`agy`/`grok`、内嵌 **Web Console 真 PTY 交互登录终端**、持久化卷升级免重装免重登、异步串行任务调度） |

### 3.2 官方共享 SDK 与脚手架

| 模块 | 路径 | 用途说明 |
| :--- | :--- | :--- |
| **Go 认证 SDK** | [`sdk/go/pfauth`](sdk/go/pfauth) | RS256 公钥验签、多密钥平滑轮换、服务间 OBO 代用户身份提取 |
| **Go ORM SDK** | [`sdk/go/pform`](sdk/go/pform) | GORM 封装（PostgreSQL 与纯 Go SQLite 内存单测无缝切换）、SQL + AutoMigrate 双轨迁移、`Repo[T]` 泛型仓储 |
| **Go Inertia SDK** | [`sdk/go/pfinertia`](sdk/go/pfinertia) | Gin + Inertia.js 服务端适配器、Vite Manifest 哈希资源挂载、局部重载与 HttpOnly Flash |
| **可观测与前端解密** | [`sdk/go/metrics`](sdk/go/metrics) · [`otelx`](sdk/go/otelx) · [`sdk/js`](sdk/js) | Prometheus 指标与 OTLP 追踪；浏览器端 WebCrypto 透明解密 `X-PF-Encrypted` 响应（`pfInstallFetch`） |
| **多语言验签 SDK** | [`sdk/py`](sdk/py) · [`sdk/php`](sdk/php) · [`sdk/rust`](sdk/rust) | Python / PHP / Rust 标准六步验签实现 |
| **服务与后台模板** | [`templates/`](templates) | `go` / `rust` / `py` / `php` 服务骨架 + [`web-inertia-vue`](templates/web-inertia-vue)（首推全栈后台）/ [`web-vue`](templates/web-vue) + 平台内置 `pf-ui` 组件库 |

---

## 4. 平台稳定契约速查

**承诺：服务、插件与前端只要依赖本节契约，即可与平台任意演进版本无缝协作。**

### 4.1 身份接口（`/auth`）

| 端点 | 说明 |
| :--- | :--- |
| `POST /auth/login` | 用户名密码登录 → 返回 `access` (2h) + `refresh` (30d) 对（可选下发会话 `dataKey` 与同源 `pf_access` Cookie） |
| `POST /auth/refresh` | Refresh Token 轮换（旧 refresh 立即作废） |
| `POST /auth/logout` | 吊销当前 Token（可连带吊销 refreshToken）并清理 Cookie |
| `GET /auth/me` | 获取当前登录身份详情 |
| `GET /auth/.well-known/jwks.json` | 暴露当前与轮换过渡期 RS256 公钥集（JWKS） |
| `POST /auth/service-token` | `client_credentials` 换取 5 分钟短期服务 Token（供服务间与插件调用） |
| `POST /internal/auth/*` | 仅核心内网可达：`external-login`、`bind-external`、`introspect` |

- **JWT Claims**：`tokenId / tokenType(access|refresh|service|app) / userId / username / role(admin|user) / tenantId / svc / scopes / iss="pf-auth"`。
- **服务侧六步验签**：读 `Bearer` → 用平台挂载的 `/pf/jwt.pub` 验 RS256 签名 → 校验 `tokenType` → 提取身份与 `tenantId` → 失败一律 `401` → 透传 `X-Request-Id`。服务间代用户调用（OBO）：`Authorization: Bearer <service token>` + `X-PF-User-Token: <用户 JWT>`。

### 4.2 服务清单（`service.yaml` / `plugin.yaml`）

每个服务唯一自描述契约：`mount.path`（禁止占用保留段 `/auth /platform /internal /docs`）、`public_routes`、`admin_routes`、`limits.rate_per_minute`、`auth.accept_service_tokens`、`data.database`（强制 `pf_` 前缀独立库）、`admin_ui`（管理壳嵌入声明）、`roles / exposes / calls / open_api`、`crypto.encrypt_response`。第三方插件额外声明 `trust / source.image+digest / permissions.egress / resources`。完整字段定义见 [architecture-v2.md §3](docs/architecture-v2.md)。

### 4.3 `pctl` CLI 命令全景

| 命令 | 作用 |
| :--- | :--- |
| `init [dir]` | 无源码部署（Path B）初始化：生成 `.keys/` 密钥对与最小 `gateway/kong.yml` |
| `new <id> [--lang go\|rust\|py\|php]` | 从模板生成第一方服务骨架（默认 Go）并同步对应 SDK |
| `sync` | 校验全部清单 → 生成 `gateway/kong.yml`（含多机 `*_UPSTREAMS` 上游池）、`docker-compose.services.yml`、`docs/index.json` 并分发 `services/*/sdk/` |
| `reload` | 通过 Kong Admin `:8001/config` 执行网关声明式路由零停机内存热重载 |
| `check [--e2e]` | 静态校验清单与 SDK 漂移；加 `--e2e` 在运行容器中执行契约测试三件套 |
| `list` | 查看全部服务与插件的信任级别、运行状态与限流配置 |
| `serve` | 启动 Web 管理控制台后端（运行于 `console` 容器内） |
| `install / enable / disable / uninstall [--purge] / upgrade` | 第三方沙箱插件完整生命周期管理 |
| `market search / info / install / audit` | 插件市场检索、权限评级查看与供应链吊销审计 |
| `backup [--schedule] / restore` | 平台数据库、密钥与插件凭据快照备份与恢复 |
| `rotate-keys` | 平滑轮换 RS256 签名密钥对（旧公钥保留至 `.keys/jwks-extra`） |
| `release list / deploy / rollback` | 第一方服务镜像 Digest 版本记录与回滚锚点 |

---

## 5. 目录结构与平台纪律

```text
docker-compose.yml            平台基座编排（auth / console / postgres / redis / minio / observability）
docker-compose.services.yml   [生成物] gateway + plugin-pg + 全部业务服务与插件沙箱网络
gateway/kong.yml              [生成物] Kong 声明式路由、验签、限流与 Lua 插件配置
platform/auth/                唯一身份底座（Go）
platform/ui/                  统一设计系统 pf-ui（CSS 设计令牌 + Web Components + Tailwind 工具层）
sdk/                          官方共享 SDK（go: pfauth/pform/pfinertia/metrics/otelx · js · py · php · rust）
services/<id>/                第一方服务目录（service.yaml + 源码 + web/ + tests/contract/）
templates/                    多语言服务模板（go/rust/py/php）与前端后台模板（web-inertia-vue/web-vue）
tools/pctl/                   平台编排 CLI 与管理台服务端（Git 子模块 platfarmai/pctl）
deploy/                       无源码发布编排、Postgres 初始化脚本、Grafana/Prometheus/Loki 与 K8s 基座
specs/                        平台契约变更提案流（001 ~ 029）
docs/                         架构设计、接入指南、UI 规范与运维手册
```

**四条工程红线**：
1. **生成文件严禁手改**：`gateway/kong.yml` 与 `docker-compose.services.yml` 只允许通过修改清单 + `pctl sync` 更新（CI 自动校验防漂移）。
2. **一服务一库强隔离**：每个服务只连自己的 `pf_*` 数据库，跨服务数据交互一律走 API。
3. **契约不过不上线**：未通过契约测试三件套（无 Token `401` / 有效 `200` / 篡改 `401`）视为未接入。
4. **运行态无状态化**：容器本地不持久化业务状态，状态统一落自有库、S3 或 Redis，确保随时支持 `--scale` 多副本扩容。
