# PlatFarm 文档导航中心（Docs Hub）

欢迎查阅 PlatFarm 文档中心。主仓库首页（[简体中文](../README.zh-CN.md) · [English](../README.md)）聚焦平台价值、稳定性与快速方案；底层协议、多机部署与开发规范请按需查阅下方专题：

---

## 1. 核心技术参考与多机部署（Core Reference & Scaling）

| 文档 | 说明 |
| :--- | :--- |
| **[最新架构全景与核心链路逻辑图解](architecture-overview.zh-CN.md)** | **推荐首读**：四层总体拓扑、南北向加密 × 东西向明文判定树、单库多 Schema 隔离、OAuth 跳板、防超退与热插拔时序图 |
| **[技术契约与内部机制参考手册](technical-reference.zh-CN.md)** · [EN](technical-reference.md) | `/auth` 完整接口、JWT 验签、`service.yaml` 全部字段、`pctl` 全命令集、Nacos/Apollo 双向互通协议与多语言 SDK |
| **[多机分布式部署、代理网络与 AI CLI 实战指南](scaling-and-proxy-guide.zh-CN.md)** · [EN](scaling-and-proxy-guide.md) | 单机 `--scale`、多台裸机 `*_UPSTREAMS` 集群、Kubernetes、三种出网代理模式与 AI CLI 网页终端授权 |
| [Docker Compose 快速使用说明](docker-compose-quickstart.zh-CN.md) · [EN](docker-compose-quickstart.md) | **Path A（源码构建）** 与 **Path B（拉取预构建镜像 + `pctl init`）** 一页式启动与排错指南 |
| [使用已发布的 GHCR 镜像](consuming-images.zh-CN.md) · [EN](consuming-images.md) | 平台镜像（`auth` / `console` / `ai-cli-worker` / 业务服务）与 `pctl` Release 二进制消费方式 |
| [路径 B（镜像部署）挂载业务服务](adding-a-service-on-path-b.md) · [EN](adding-a-service-on-path-b.en.md) | 在无源码生产运行目录挂载第一方服务的实战手册 |
| [Kubernetes 基础编排](../deploy/k8s/README.md) | `deploy/k8s/base/` 命名空间、底座、Kong 网关与服务模板说明 |

---

## 2. 服务开发与全栈脚手架（Service & Full-Stack Development）

| 文档 | 说明 |
| :--- | :--- |
| [五步接入第一方服务](adding-a-service.md) | 从 `pctl new` 生成骨架、声明 `service.yaml`、`pctl sync` 同步到 `pctl check --e2e` 契约测试上线全流程 |
| [Inertia + Vue 3 全栈后台脚手架](../templates/web-inertia-vue/README.md) | **官方首推 CRUD 管理台方案**：Go `pform`（GORM + 双轨迁移）+ `pfinertia` + Vue 3 + `pf-ui` 极速开发指南 |
| [Vue 3 纯 SPA 后台脚手架](../templates/web-vue/README.md) | 无需 Inertia 时的轻量静态 SPA 模板（已预置网关开发代理与 `pf-ui` 自定义元素配置） |

---

## 3. UI 设计系统与前端规范（UI & Design System）

| 文档 | 说明 |
| :--- | :--- |
| [PlatFarm UI 规范 (`pf-ui`)](ui-spec.md) | 统一设计令牌（shadcn-zinc 亮/暗双色）、零依赖 Web Components 组件清单、Tailwind 工具层与 `<pf-theme-toggle>` |
| [服务后台前端框架约定](ui-frameworks.md) | 同源分发、构建期编译、禁止引入第二套组件库等硬约束，以及 Inertia Vue / React ≥19 适配说明 |
| [UI 演进与浏览器验收记录](ui-work.md) | 管理壳左侧栏改版、`tw.css` 级联策略与多端亮暗主题实测细节 |

---

## 4. 平台安全与架构专题（Architecture & Features）

| 文档 | 说明 |
| :--- | :--- |
| [总体架构设计 v2（含 17 条 ADR）](architecture-v2.md) | 平台核心设计哲学、四层权限边界、`service.yaml` 完整契约、沙箱隔离模型与架构决策记录（旧版对照：[v1](architecture.md)） |
| [统一管理壳与同源 SSO](features/admin-shell.zh-CN.md) · [EN](features/admin-shell.md) | `/platform/console/` 同源 `pf_access` Cookie 单点登录与子服务后台 iframe 免登嵌入机制 |
| [网关响应体加密协议](features/response-encryption.md) | 基于会话 HKDF 派生密钥的网关 AES-256-GCM 响应加密与前端 `pfInstallFetch` 透明解密规范 |
| [第三方插件市场设计](features/plugin-marketplace.md) | 基于 OCI 镜像仓库 + Git 索引 + Cosign 签名与沙箱自动审查的插件分发体系 |

---

## 5. 演进动态与缺陷追踪（Changelog & Known Issues）

| 文档 | 说明 |
| :--- | :--- |
| [近期功能与改进汇总](recent-work.md) | 能力服务、SDK 收敛、全栈迁移、多租户、可观测与备份机制的阶段性落地总览 |
| [已知问题追踪 (`known-issues.md`)](known-issues.md) | 已复现缺陷的状态、规避手段与后续修复方向 |
| [契约变更提案库 (`specs/`)](../specs/README.zh-CN.md) | `001` ~ `029` 历次平台契约变更提案与验收任务单 |
