# 支付中心框架升级记录（2026-12-04）

## 版本与范围

- 从支付项目 `ffb7cfc` 合并 PlatFarm `origin/main` 的 `2378405`。
- `tools/pctl` 从 `8378ece` 更新至已发布的 `38800fd`，同步所有 `sdk/go/*` 模块到 Go 服务构建目录。
- 新增 `pform`（GORM、PostgreSQL / 纯 Go SQLite、SQL 迁移、泛型仓储）与 `pfinertia`（Gin + Inertia、Vite manifest、局部刷新、Flash）以及 `web-inertia-vue` 模板。
- 同步上游基础服务的 SDK、数据库访问层和后台页面更新。支付服务继续沿用既有 pgx 事务、SQL 迁移及 Vue SPA，支付协议与回调契约不变。
- `E:\work\platfarm` 中尚未提交的文档、Dockerfile 和 CI 改动不属于此次已发布版本，未复制进支付项目。

## 合并兼容处理

- 开放平台管理页迁至 Inertia 后保留按服务分组的 scope 目录、路由说明和已失效授权回收；后端仍消费清单生成的 `PF_SCOPE_CATALOG`。
- 保留支付项目的官网路由、OAuth token 路由、开放接口及既有 JWT 公钥。执行新版 `pctl sync` 后，网关和 Compose 生成文件与升级前相同。
- `svc-data/migrations/001_init.sql` 保持原文件内容，遵循已应用迁移不得改写的约定。
- 同时保留开放平台原有 scope 测试和上游 Inertia / REST 测试。
- 开放平台页面开始包含服务端数据，因此为 HTML、Inertia 局部刷新和深层页面统一补上管理员鉴权，并验证未登录 / 普通用户分别返回 401 / 403。
- CI 增加共享 SDK 与基础服务测试矩阵；支付测试仍单独连接 PostgreSQL。

## 验证

- `pctl check`：14 个服务清单通过。
- 宿主机 `GOMAXPROCS=4`、`go test -p 2 -parallel 2 -count=1 ./...`：pctl、3 个 SDK、13 个服务，共 17 个模块通过；svc-pay 使用专用 `pf_svc_pay_test` PostgreSQL 库。
- 9 个迁移到 pform 的服务：在专用测试库的临时 schema 内执行原 SQL 迁移并重复执行，验证 PostgreSQL 兼容与幂等性，结束后删除临时 schema。
- 9 个前端构建通过：svc-ai、svc-gitpulse、svc-grants、svc-jobs、svc-notify、svc-openapi、svc-users、svc-vision、svc-pay。

## 发布注意

本次为源码升级，尚未部署。部署时需重建包含新前端 manifest 的服务产物，使用新版 pctl 准备 SDK 副本。

生产网关的令牌吊销修复仍由 `deploy/paycenter/kong-revocation-fix.sh` 提供，上游 pctl 此版本尚未修复生成器中的历史问题。若发布流程重新生成或覆盖生产 kong.yml，必须按既有发布流程重新应用修复并验证；详见 `docs/handover-2026-11-30.zh-CN.md` §4.12。
