<div align="center">

# PlatFarm

**大模型时代的生产级容器应用底座与插件生态平台**  
*让 AI 极速生产的代码、异构微服务与第三方插件，生来具备企业级的安全、稳定与弹性扩展能力*

[![CI](https://github.com/platfarmai/platfarm/actions/workflows/ci.yml/badge.svg)](https://github.com/platfarmai/platfarm/actions/workflows/ci.yml)
[![Release Images](https://github.com/platfarmai/platfarm/actions/workflows/release-images.yml/badge.svg)](https://github.com/platfarmai/platfarm/actions/workflows/release-images.yml)
[![Polyglot](https://img.shields.io/badge/Services-Go%20%7C%20Rust%20%7C%20Python%20%7C%20PHP-6366F1)](#51-通道一30-秒扩展自研多语言服务)
[![AI Engine](https://img.shields.io/badge/AI%20Center-API%20Gateway%20%2B%20Web%20CLI%20PTY-10B981)](#1-platfarm-好在哪里)
[![Scale](https://img.shields.io/badge/Deploy-Single%20Node%20→%20Multi--Host%20→%20K8s-0EA5E9)](#4-多机怎么用零改代码平滑扩容)

[English](README.md) · **简体中文** · [文档总导航](docs/README.md) · [多机扩容与代理指南](docs/scaling-and-proxy-guide.zh-CN.md) · [技术契约参考手册](docs/technical-reference.zh-CN.md) · [**插件生态市场**](https://platfarmai.github.io/market-index/) · [插件孵化器 (Demos)](https://github.com/platfarmai/demos)

</div>

---

## 1. PlatFarm 好在哪里？

今天用 AI 写一个业务服务只需几十分钟，但要把十几个服务变成一套**能抗并发、能商业化收费、能跨机部署、敢跑外部插件**的生产系统，团队往往还要花几个月重造网关、登录、权限、配置中心、审计、计费和运维后台。

**PlatFarm 直接把这 80% 的底座工程一次性做到位，让团队从第一天就站在完整企业级平台上只写核心业务：**

| 核心亮点 | 你直接获得的能力 |
| :--- | :--- |
| **🏢 开箱即齐 13 大底座服务** | 内置统一身份与多租户、2FA 用户中心、OAuth 联合登录、跨服务角色授权、**动态配置与密钥中心（双向互通 Nacos / Apollo）**、**全集群合规审计**、**多租户额度钱包与计费账本**、S3 文件直传、事务通知、定时/异步任务队列、开放平台配额与通用数据网关。 |
| **🤖 API + CLI 双引擎 AI 中心** | 既提供多协议互转的 **LLM API 网关**（支持国内模型直连 × 海外模型自动走代理智能分流），又独创 **官方 CLI 沙箱工作台**——后台点选按需安装 `Claude Code` / `Codex` / `Antigravity` / `Grok`，浏览器内嵌真终端（Web Console）直接完成扫码/设备码授权，升级容器免重装免重登。 |
| **🌐 内置统一出网代理基础设施** | 原生集成跨境/受限网络出口模块（支持内置 Mihomo/Clash 容器、复用宿主机已有代理或多机共享出口网关），自动合成全平台内网直连白名单，绝不误伤内部微服务通信。 |
| **🛡️ 零信任沙箱 + 统一免登管理壳** | 对外仅开放唯一网关端口，内部容器零公网暴露；第三方插件运行在独立隔离网络 + 专属数据库 + 域名白名单沙箱中；所有服务后台共享统一亮暗主题与同源单点登录（SSO），点开即用。 |

### 全新平台架构全景

```mermaid
flowchart TB
    User["浏览器 / App / 外部合作方"] -->|":18000 唯一对外入口"| GW["Kong 高性能无库网关<br/>RS256 验签 · Redis 秒级吊销 · 分布式限流 · 零停机热推"]

    subgraph Core["平台核心内网（无状态设计，支持单机 → 多机集群无缝切换）"]
        Auth["auth 极薄身份核 & console 统一管理壳<br/>多租户 SSO · 可视化插件商店 · 状态监控"]
        Suite["13 大生产级底座能力服务<br/>用户/OAuth/权限 · 配置(通Nacos/Apollo)/审计/计费 · 文件/通知/队列/开放API/AI中心"]
        Data[("PostgreSQL (一服务一库强隔离)<br/>Redis · S3/MinIO · Prometheus/Loki/Grafana")]
    end

    subgraph AIAndProxy["可选隔离基础设施 (--profile proxy / --profile ai-cli)"]
        CLI["ai-cli-worker 沙箱<br/>后台按需安装 CLI + 网页真终端登录<br/>独立持久化卷升级零丢失"]
        Proxy["outbound-proxy 代理网络<br/>国内模型直连 × 海外自动分流"]
    end

    subgraph Market["热插拔第三方插件沙箱 (net-plugin-*)"]
        Plugin["业务/商城插件容器<br/>(如 platfarm-cms / 第三方应用)"]
        SandboxInfra[("专属 plugin-pg + Squid 域名白名单")]
    end

    GW --> Auth & Suite & Plugin
    Suite --> Data
    Suite -.->|"受控调度 / 智能分流"| CLI & Proxy
    CLI --> Proxy
    Plugin --> SandboxInfra
    SandboxInfra -.->|"白名单校验后级联出网"| Proxy
```

---

## 2. 为什么足够稳定？（六重生产级护城河）

PlatFarm 的每一个底座组件都按**高并发、多副本、防雪崩、防误操作**标准打磨，拒绝“玩具级 Demo”隐患：

1. **装卸插件全程零闪断（Zero-Downtime Hot-Plug）**：安装、启停或升级插件通过热挂载隔离网络与网关内存级配置热推（`<50ms`）完成，**不重启网关进程、不断开任何在途 HTTP 或大模型流式连接**。
2. **蓝绿契约闸门兜底**：任何新服务或插件接入时，先在隔离环境自动跑通契约测试（无凭证拦截、合法凭证放行、篡改凭证拦截），100% 达标才切入线上流量，失败自动回退隔离。
3. **无惧进程崩溃与慢连接拖死**：异步任务与消息投递采用**「两阶段租约领取 + 锁外执行 + 超时自动自愈回收」**机制——慢接口不会占死数据库连接，任何节点断电崩溃后在途任务 2 分钟内自动由存活节点接管重跑。
4. **账本级防超扣与幂等安全**：计费中心内置数据库行级排他锁与强制幂等键校验，多机高并发扣费或网络超时重试**绝不出现重复扣款或余额穿仓**；多实例并发启动自动加数据库咨询锁串行迁移，杜绝建表冲突。
5. **外部中间件故障自动降级**：动态配置中心在对接企业外部 Nacos / Apollo 集群时，自动在本地维护高可用镜像缓存——即便外部配置中心短暂宕机，平台内所有服务依然毫秒级正常读取。
6. **一服务一库爆炸半径锁死**：核心服务各自拥有独立 `pf_*` 数据库，第三方插件物理隔绝在独立数据库实例与内网之外；单个插件故障、内存溢出（受 Cgroup 硬限额约束）绝不波及主站。

---

## 3. 单机怎么用？（3 分钟开箱即用）

在一台装有 Docker 的机器上（2C4G 即可起步，推荐 4C8G），无需安装 Go / Node / Python 等任何开发语言环境。

### 3.1 标准一键启动（自带数据库与对象存储）

```bash
git clone --recurse-submodules https://github.com/platfarmai/platfarm.git platfarm && cd platfarm
cp .env.example .env
docker compose --profile bundled-db --profile bundled-s3 up -d --build
```

启动完成后直接打开浏览器访问统一管理控制台：
- **管理后台地址**：**`http://localhost:18000/platform/console/`**（初始管理员账号：`admin / admin123`）
- 在同一个后台左侧栏内，即可免二次登录无缝切换 **用户管理、权限分配、动态配置、合规审计、额度账本、任务调度、开放平台、AI 中心与插件商店**。

### 3.2 国内环境一键开启「出网代理 + AI CLI 网页工作台」（按需选配）

如果服务器位于国内，需要调用海外大模型或在网页里直接安装登录 `Claude Code` / `Codex` / `Antigravity` / `Grok`：

```bash
# 方式 A：启用内置 Mihomo 代理容器（或直接在 .env 将 PF_OUTBOUND_PROXY 指向宿主机已有代理）
cp deploy/proxy/config.example.yaml deploy/proxy/config.yaml   # 填入你的订阅地址

# 连同出网代理与 AI CLI 沙箱一起启动
docker compose --profile bundled-db --profile bundled-s3 --profile proxy --profile ai-cli up -d --build
```

进入 **`AI 中心 → CLI 工作台 & Web 终端`**：
1. 点选你需要的官方 CLI 点击 **「一键安装」**（仅首次下载，落盘独立数据卷，今后升级容器永不丢失）；
2. 点击 **「🔑 Web 终端交互登录」**，在网页内嵌终端完成官方授权（页面自动提取授权链接与设备码供一键打开）。

> **纯镜像极轻部署（免克隆源码）**：也可只下载单个 [`pctl` 二进制](https://github.com/platfarmai/pctl/releases) 执行 `pctl init` 搭配 `deploy/compose.release.yml` 运行，详见 [Compose 快速部署指南](docs/docker-compose-quickstart.zh-CN.md)。

---

## 4. 多机怎么用？（零改代码平滑扩容）

当业务流量增长时，PlatFarm **不需要推倒重来，也不需要在业务代码里塞入复杂的注册中心 SDK**，按压力分三步平滑演进：

| 业务阶段 | 扩容操作 | 承载特点 |
| :--- | :--- | :--- |
| **① 单机多副本扩容**<br/>（压榨单台大规格服务器） | `docker compose up -d --scale svc-ai=4 --scale svc-jobs=3` | 自动共享 Redis 限流与吊销态、自动约束单实例连接池上限，吞吐立翻数倍。 |
| **② 多台服务器集群**<br/>（最实用的高性价比方案，**无需上 K8s**） | 1. 数据库与 Redis 指向云 RDS 或独立存储机；<br/>2. 在多台业务机拉起无状态服务容器；<br/>3. 在网关机 `.env` 填入节点 IP（如 `SVC_AI_UPSTREAMS=10.0.1.11:8080,10.0.1.12:8080`），执行 **`pctl sync && pctl reload`**。 | 网关自动生成跨机器负载均衡池与**被动健康熔断**——单台机器宕机秒级自动摘除，新增机器零停机热挂载；还可跨机部署多个 `ai-cli-worker` 节点线性扩展 AI 任务吞吐。 |
| **③ Kubernetes 云原生集群**<br/>（超大规模弹性伸缩） | 直接应用 [`deploy/k8s/`](deploy/k8s/README.md) 编排清单 | 业务镜像与 `service.yaml` 零改动迁移，配合 `/readyz` 25 秒优雅排空探针实现无损滚动发布与自动扩缩容。 |

> 完整多机拓扑配置与代理网关共享方案请查阅：**[《多机分布式部署、代理网络与 AI CLI 实战指南》](docs/scaling-and-proxy-guide.zh-CN.md)**。

---

## 5. 怎么扩展业务与生态？

PlatFarm 把底座做得足够厚实的同时，把业务扩展设计得极其轻盈——无论是内部团队快速交付新业务，还是引入外部生态插件，都有标准高速通道：

### 5.1 通道一：30 秒扩展自研多语言服务（Go / Rust / Python / PHP）

一条命令生成带完整平台鉴权与自动化契约测试的服务骨架，搭配官方 `web-inertia-vue` 模板极速产出与平台视觉完全统一的 CRUD 后台：

```bash
./tools/pctl/pctl new svc-order                    # 默认 Go；可加 --lang rust | py | php
cp -r templates/web-inertia-vue services/svc-order/web
./tools/pctl/pctl sync && docker compose up -d --build svc-order && ./tools/pctl/pctl reload
```

### 5.2 通道二：可视化插件商店热插拔 & 自由流通

- **网页一键热装**：在控制台 **`/platform/console/` →「插件商店」** 直接浏览插件目录、查看绿/黄/橙三级安全权限透明评分，点击即可在运行中零停机热安装、热启停或卸载。
- **任意镜像直装与私有源联邦**：
  - 团队内部交付无需公开上架：直接 `pctl install ghcr.io/your-org/svc-erp:1.0.0` 一键拉起 OCI 自包含插件镜像；
  - 支持配置 `PF_MARKET_REGISTRIES` 同时挂载**官方公共插件市场 + 企业内网私有插件源**。
- **内置商业化变现闭环**：插件只需在清单声明调用 `svc-billing:charge`，即可直接按次/按量扣减租户钱包额度，快速构建可收费的 SaaS 插件生态。

### 5.3 通道三：「孵化仓 → 独立产品仓 → 插件市场」演进样板

为保持核心底座永远纯净稳定，所有垂直行业应用均以独立插件形态演进：
- 🧪 **[platfarmai/demos](https://github.com/platfarmai/demos)（官方插件孵化器与样板仓）**：存放孵化期垂直插件与完整全栈示例（如智能视觉 NVR `svc-vision`、研发效能分析 `svc-gitpulse`），供开发者直接参考复刻。
- 🚀 **[platfarmai/platfarm-cms](https://github.com/platfarmai/platfarm-cms)（毕业独立产品级插件）**：孵化成熟后独立建仓、独立发版，并通过 **[platfarmai/market-index](https://github.com/platfarmai/market-index)** 向全生态自由分发。

---

## 6. Built-in 13 大底座服务速览与延伸文档

<details>
<summary><b>点击展开：平台内置全部 13 个核心服务与职责清单</b></summary>

<br/>

| 领域 | 服务 | 路由前缀 | 能力简介 |
| :--- | :--- | :--- | :--- |
| **身份与组织** | `auth` (底座核) | `/auth` | 多租户身份认证、RS256 JWT 签发/轮换/秒级吊销、JWKS、服务间凭据 |
| | `svc-users` | `/api/users` | 自助注册、邮箱验证、找回密码、TOTP 双因素认证、个人中心与用户管理台 |
| | `svc-oauth` | `/api/oauth` | GitHub / 微信等外部身份联合登录及免配置本地模拟授权 |
| | `svc-grants` | `/api/grants` | 跨服务业务角色集中分配与成员关系查询 |
| **治理与商业化** | `svc-config` | `/api/config` | 多租户动态热配置与 AES-GCM 密钥保险箱（**上下游双向兼容 Nacos / Apollo**） |
| | `svc-audit` | `/api/audit` | 全集群只追加（Append-Only）多租户合规操作审计账本 |
| | `svc-billing` | `/api/billing` | 多租户额度钱包、充值授信与幂等原子消费扣费流水 |
| **通用业务中台** | `svc-file` | `/api/file` | S3/MinIO 预签名直传直下、归属鉴权、分布式孤儿文件清理、响应体加密 |
| | `svc-notify` | `/api/notify` | 邮件 / Webhook / 站内信统一可靠投递（两阶段租约重试） |
| | `svc-jobs` | `/api/jobs` | 异步任务队列与 Cron 定时调度（防慢回调占锁 + 崩溃自动恢复） |
| | `svc-openapi` | `/api/openapi` | 外部合作方 AppKey 凭据签发、Scope 授权与日调用配额治理 |
| | `svc-data` | `/api/data` | 多数据集 Webhook 验签采集与标准开放 API 分发 |
| | `svc-demo` | `/api/demo` | Python FastAPI 最小接入参考样板 |
| **AI 原生底座** | `svc-ai` | `/api/ai` | **API 网关（多协议转换 + 国内外智能代理分流） + 官方 CLI 按需安装与 Web 终端任务中心** |

</details>

### 深入阅读（独立技术专题）

- 📘 **[技术契约与内部机制参考手册](docs/technical-reference.zh-CN.md)**：`/auth` 接口细节、JWT 验签规范、`service.yaml` 完整字段、`pctl` 全命令表、Nacos/Apollo 协议细节与多语言 SDK。
- 📗 **[多机分布式部署、代理网络与 AI CLI 实战指南](docs/scaling-and-proxy-guide.zh-CN.md)**：单机多副本、多机 `*_UPSTREAMS` 集群、Kubernetes、三种代理模式与 AI CLI 网页授权完整配置。
- 📙 **[五步开发接入新服务教程](docs/adding-a-service.md)** · **[Inertia + Vue 3 全栈后台脚手架](templates/web-inertia-vue/README.md)** · **[总体架构设计 (17 ADRs)](docs/architecture-v2.md)** · **[文档总导航](docs/README.md)**。
