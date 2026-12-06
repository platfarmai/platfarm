# PlatFarm 技术契约与内部机制参考手册

[English](technical-reference.md) · **简体中文** · [返回主页](../README.zh-CN.md) · [文档总导航](README.md)

本文档集中收录 PlatFarm 的稳定接口契约、清单声明规范、`pctl` 命令集、Nacos/Apollo 互通协议、官方多语言 SDK 以及目录工程红线。**服务、插件与前端只要遵循本契约，即可跨平台演进版本无缝兼容。**

---

## 1. 身份底座接口与验签契约（`/auth`）

### 1.1 核心身份端点

| 端点 | 说明 |
| :--- | :--- |
| `POST /auth/login` | 用户名密码登录 → 返回 `access` (2h) + `refresh` (30d) 对（可选下发会话 `dataKey` 与同源 `pf_access` HttpOnly Cookie） |
| `POST /auth/refresh` | Refresh Token 轮换（旧 refresh 立即吊销作废） |
| `POST /auth/logout` | 吊销当前 Token（可连带吊销 refreshToken）并清理同源 SSO Cookie |
| `GET /auth/me` | 获取当前登录身份详情 |
| `GET /auth/.well-known/jwks.json` | 暴露当前与轮换过渡期 RS256 公钥集（JWKS） |
| `POST /auth/service-token` | `client_credentials` 换取 5 分钟短期服务 Token（供服务间与沙箱插件调用） |
| `POST /internal/auth/*` | 仅 `core-net` 内网可达：`external-login`、`bind-external`、`introspect` |

### 1.2 JWT Claims 与服务侧六步验签

- **标准 Claims 结构**：`tokenId` / `tokenType` (`access|refresh|service|app`) / `userId` / `username` / `role` (`admin|user`) / `tenantId` / `svc` / `scopes` / `iss="pf-auth"`。
- **服务侧验签六步约定**：
  1. 提取 `Authorization: Bearer <token>`（管理台页面同源请求已由网关自动将 `pf_access` Cookie 转为 Bearer 头）；
  2. 使用平台挂载的只读公钥 `/pf/jwt.pub`（及轮换目录 `/pf/jwt-extra/*.pub`）验证 RS256 签名与 `iss="pf-auth"`；
  3. 校验 `tokenType`（`service` Token 须命中 `PF_ACCEPT_SERVICE_TOKENS` 白名单或通配 `"*"`）；
  4. 提取用户/服务身份与多租户隔离标识 `tenantId`；
  5. 任何验签失败统一返回 `401 Unauthorized`；
  6. 向下游透传 `X-Request-Id`。
- **服务间代用户调用（OBO）**：`Authorization: Bearer <service token>` + `X-PF-User-Token: <用户 access JWT>`。

---

## 2. 服务与插件清单规范（`service.yaml` / `plugin.yaml`）

每个服务或插件通过根目录下的唯一清单向平台自描述契约：

| 字段组 | 关键字段 | 作用与约束 |
| :--- | :--- | :--- |
| **基础元数据** | `manifest: v1`, `id`, `version`, `lang`, `trust` | `id` 必须与目录名一致；第三方插件设 `trust: third-party` |
| **网关挂载** | `mount.path`, `strip_path`, `public_routes`, `admin_routes`, `website` | 禁止占用保留前缀 `/auth`、`/platform`、`/internal`、`/docs`；`website: true` 独占根路径 `/` |
| **认证与授权** | `auth.required`, `accept_service_tokens`, `roles`, `exposes.scopes`, `open_api`, `mcp_tools` | L1 网关验签、L2 网关 Scope/Admin 拦截、L3 业务语义；`mcp_tools`（及 `open_api` 自动映射）由 `pctl sync` 汇聚为 `PF_MCP_CATALOG` 供智能体网格受控调用 |
| **运行与代理** | `runtime.port`, `health`, `healthcheck`, `drain_seconds`, `outbound_proxy`, `extra_networks`, `env` | `outbound_proxy: optional\|required` 自动接入 `proxy-net` 并合成防误伤 `NO_PROXY`（仅限第一方） |
| **数据隔离** | `data.database`, `data.schema`, `data.table_prefix` | 默认共享单实例 `DATABASE_URL` 并按服务自动隔离独立 PostgreSQL Schema（`?search_path=svc_<name>`）；支持显式 `<SVC>_DATABASE_URL` 无缝覆盖独立物理库 |
| **第三方沙箱** | `source.image`, `source.digest`, `permissions.needs_identity`, `permissions.calls`, `permissions.egress`, `resources` | 镜像 Digest + Cosign 锁定；出网仅允许走 Squid 域名白名单代理 |
| **内嵌管理台** | `admin_ui.path`, `embed`, `title`, `icon` | 自动注册进 `/platform/console/` 左侧栏，享受同源免二次登录 |

---

## 3. `svc-config` 与 Nacos / Apollo 双向互通协议

- **上游驱动切换（`CONFIG_BACKEND`）**：
  - `postgres`（默认）：基于 `pf_svc_config` + 集群共享 AES-256-GCM 主密钥自包含运行；
  - `nacos`：通过 `NACOS_ADDR`、`NACOS_NAMESPACE`、`NACOS_USERNAME`、`NACOS_PASSWORD` 对接外部 Nacos `/nacos/v1/cs/configs`，并在本地 PostgreSQL 自动维护高可用镜像缓存；
  - `apollo`：通过 `APOLLO_CONFIG_URL`、`APOLLO_PORTAL_URL`、`APOLLO_APP_ID`、`APOLLO_CLUSTER`、`APOLLO_TOKEN` 对接外部 Apollo Config/Portal，同样具备本地缓存降级保护。
- **下游客户端协议兼容层（零改代码直连 `svc-config`）**：
  - **Nacos v1 兼容端点**：`GET / POST / DELETE /api/config/compat/nacos/v1/cs/configs`（支持 `dataId`、`group`、`tenant`、`content`、`type`）；
  - **Apollo 兼容端点**：`GET /api/config/compat/apollo/configs/:appId/:cluster/:namespace`（支持 `releaseKey` 比对返回 `304 Not Modified`）；
  - **原生轻量监听**：`GET /api/config/watch?namespace=default&sinceVersion=0`。

---

## 4. `pctl` 平台编排 CLI 全命令表

| 命令 | 说明 |
| :--- | :--- |
| `pctl init [dir]` | 无源码部署（Path B）初始化：生成 `.keys/` 密钥对与最小 `gateway/kong.yml` |
| `pctl new <id> [--full] [--lang go\|rust\|py\|php] [--out <dir>]` | 生成多语言服务或 `--full` 全栈工程（`pfauth` + `pform` + `pfinertia` + Vue 3 + `pf-ui`），支持 `--out` 输出到外部独立业务仓并自动挂载 SDK |
| `pctl sync` | 校验全部清单 → 生成 `gateway/kong.yml`（含 `*_UPSTREAMS` 上游池）、`docker-compose.services.yml`、`gateway/egress-*.conf`、`docs/index.json` 并分发 `services/*/sdk/` |
| `pctl reload` | 调用 Kong Admin `:8001/config` 执行声明式路由内存级零停机热重载 |
| `pctl check [--e2e]` | 静态校验清单与 SDK 漂移；`--e2e` 在运行容器内执行契约测试三件套 |
| `pctl list` | 查看全部服务与插件的信任等级、容器状态与限流配置 |
| `pctl install <dir\|image>` | 安装本地插件目录或 **OCI 自包含镜像**（自动读取 `io.platfarm.manifest` Label 或 `/.platfarm/plugin.yaml`，热挂网 + 蓝绿契约检测 + 网关热推） |
| `pctl enable / disable / uninstall [--purge] / upgrade` | 插件热启停、热卸载（先摘除路由排空再停容器）与热升级 |
| `pctl market search / info / install / audit` | 联邦多源插件市场（`PF_MARKET_REGISTRIES`）检索、三级权限评分审查与吊销审计 |
| `pctl backup [--schedule] / restore` | 平台数据库、密钥与插件凭据快照备份与恢复 |
| `pctl rotate-keys` | 平滑轮换 RS256 签名密钥对（旧公钥保留于 `.keys/jwks-extra`） |
| `pctl release list / deploy / rollback` | 第一方服务镜像 Digest 发布记录与回滚锚点 |

---

## 5. 官方共享 SDK 与仓库工程红线

### 5.1 共享 SDK 矩阵

| 模块 | 路径 | 核心能力 |
| :--- | :--- | :--- |
| **Go 认证 SDK** | [`sdk/go/pfauth`](../sdk/go/pfauth) | RS256 公钥验签、多密钥轮换、通配服务白名单与 OBO 身份提取 |
| **Go 服务间调用 SDK** | [`sdk/go/pfclient`](../sdk/go/pfclient) | 零依赖内网客户端：自动缓存续期 `/auth/service-token`、透传 `X-Request-Id` / `X-PF-User-Token`（OBO），内置 `Billing` / `Audit` / `Notify` / `Jobs` / `Pay` / `Realtime` 强类型调用 |
| **Go ORM SDK** | [`sdk/go/pform`](../sdk/go/pform) | GORM 封装（单库多 Schema 自动创建与隔离 + 纯 Go `:memory:` SQLite 毫秒级单测自动适配 Postgres DDL）、`(db, schema)` 级 `pg_advisory_lock`、`Repo[T]` 与防跨租户越权 `TenantRepo[T]` |
| **Go Inertia SDK** | [`sdk/go/pfinertia`](../sdk/go/pfinertia) | Gin + Inertia.js 服务端渲染适配、`DefaultPFUIHead`、`MountConsole`、局部重载与 Flash Cookie |
| **Go 接口加解密 SDK** | [`sdk/go/pfcrypto`](../sdk/go/pfcrypto) | ECDH P-256 + HKDF-SHA256 + AES-256-GCM 双向报文加解密与 Nonce 防重放中间件；**默认南北向公网按需/强制密文，东西向内网（私网直连或验签 `service` JWT）明文零损耗直通** |
| **可观测与前端加解密** | [`sdk/go/metrics`](../sdk/go/metrics) · [`otelx`](../sdk/go/otelx) · [`sdk/js`](../sdk/js) | Prometheus 指标、OTLP 追踪、浏览器 WebCrypto 透明解密（`pfInstallFetch`） |
| **多语言验签 SDK** | [`sdk/py`](../sdk/py) · [`sdk/php`](../sdk/php) · [`sdk/rust`](../sdk/rust) | Python / PHP / Rust 标准六步验签实现 |
| **服务与全栈模板** | [`templates/`](../templates) | `go` / `rust` / `py` / `php` 后端模板 + [`web-inertia-vue`](../templates/web-inertia-vue) 全栈管理台脚手架 |

### 5.2 目录结构与四条红线

```text
docker-compose.yml            平台基座编排（auth / console / postgres / redis / minio / outbound-proxy / ai-cli-worker）
docker-compose.services.yml   [pctl sync 生成] gateway + plugin-pg + 13 个底座能力服务 + 插件沙箱网络
gateway/kong.yml              [pctl sync 生成] Kong 声明式路由、验签、限流、Lua 闸门与多机 upstreams
platform/auth/                唯一极薄身份底座（Go）
platform/ai-cli-worker/       按需安装官方 CLI 与 Web Console 真 PTY 沙箱守护进程（Go + Node 22）
platform/ui/                  零依赖统一设计系统 pf-ui（CSS 令牌 + Web Components + Tailwind）
sdk/                          Go / JS / Python / PHP / Rust 官方共享 SDK
services/svc-*/               13 个第一方能力服务（默认共享单库独立 Schema svc_* + migrations/ + tests/contract/）
tools/pctl/                   平台编排 CLI 与管理控制台服务端（子模块 platfarmai/pctl）
deploy/                       镜像发布编排、出网代理配置模板、Postgres 初始化脚本与 K8s 清单
```

1. **生成文件严禁手改**：`gateway/kong.yml` 与 `docker-compose.services.yml` 只能由清单变更 + `pctl sync` 生成（CI 自动防漂移校验）。
2. **一服务一 Schema/库强隔离**：每个服务默认隔离在专属 PostgreSQL Schema（或显式独立库）内，严禁跨服务直查数据库表，跨服务协作一律走内网明文高速 API。
3. **南北向加密 × 东西向内网明文**：报文加解密仅针对经过公网网关的南北向外部调用开启，内网微服务互调（`core-net` 直连或 `service` Token）保持原生明文避免无谓 CPU 损耗。
4. **契约不过不上线 & 容器无状态化**：未通过 `401 / 200 / 401` 契约三件套的服务自动拦截；业务状态统一落数据库、S3 或 Redis，支撑多机多副本水平扩展。
