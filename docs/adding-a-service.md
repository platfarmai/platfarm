# 服务接入教程

平台可插拔的核心承诺：**新增服务 = 一个目录 + 一次 sync，不改任何平台文件与已有服务。**

本文默认 **路径 A**（完整 git 仓库 + `docker-compose.yml` include 生成片段）。若生产是 **路径 B**（`deploy/compose.release.yml` → `platfarm-run/compose.yml`，没有 `services/`），`pctl sync` 扫不到插件，`docker compose up svc-xxx` 会报 `no such service`。接法见 [adding-a-service-on-path-b.md](adding-a-service-on-path-b.md)。

## 五步接入

### 1. 生成骨架

```bash
# 默认生成 Go (Gin + pfauth SDK) 骨架；可选 --lang rust | py | php
./tools/pctl/pctl.exe new svc-<name>
```

以默认 Go 骨架为例，产出 `services/svc-<name>/`：

| 文件 | 作用 |
|---|---|
| `service.yaml` | 服务清单：挂载点、公开路由、限流、数据库与环境变量声明（平台唯一读取的契约） |
| `main.go` + `go.mod` | Gin 骨架，内置 `sdk/go/pfauth` RS256 六步验签中间件、OBO 提取与 `/me` `/public/ping` 路由 |
| `Dockerfile` | 多阶段构建（Go 静态编译 + Alpine 运行镜像，内置契约测试二进制） |
| `tests/contract/main.go` | 契约测试三件套，`pctl check --e2e` 在容器内执行 |

> **需要带 CRUD 管理后台的全栈服务？** 直接将 [`templates/web-inertia-vue/`](../templates/web-inertia-vue/README.md) 拷贝到 `services/svc-<name>/web/`，并在 Go 服务端引入 `github.com/platfarmai/sdk/go/pform`（GORM + 双轨迁移 + 泛型仓储）与 `github.com/platfarmai/sdk/go/pfinertia`（Gin + Inertia.js 适配器），即可零重复状态管理交付统一 `pf-ui` 风格的后台。

### 2. 写业务

- 身份：调用骨架里的 `identity(authorization)` 拿 `userId / tenantId / role`，资源归属自己判（403 自己发）
- 数据：需要存储时在 `service.yaml` 声明 `data.database: pf_<name>`，连自己的库；**禁止**连其它服务的库
  - 可选表前缀（specs/007）：一服务一库已隔离表名，通常不需要前缀；接**遗留/共享库**或强制风格时可加 `data.table_prefix: "cms_"`（小写、以 `_` 结尾），pctl 会注入 `PF_TABLE_PREFIX`，用模板的 `tableName()`/`table()` 拼表名——平台不改业务 SQL
- 服务间调用：内网直连 `http://svc-xxx:8080`，转发用户 JWT；参见 [architecture-v2.md](architecture-v2.md) 附录 E（gRPC）

### 3. 调整清单（按需）

```yaml
mount:
  path: /api/<name>        # 不可占用保留段 /auth /platform /internal /docs
  public_routes:
    - GET /public/*        # 免登录路由
limits:
  rate_per_minute: 60      # 网关限流
```

### 4. 同步与启动

```bash
./tools/pctl/pctl.exe sync          # 校验清单 → 生成 kong.yml + compose 片段
docker compose up -d --build
docker compose restart gateway        # 网关加载新路由
```

sync 会拒绝：路由冲突、占用保留段、id 与目录不一致、数据库命名不带 `pf_` 前缀。

### 5. 验证

```bash
./tools/pctl/pctl.exe check --e2e   # 契约三件套：无 token 401 / 有效 200 / 篡改 401
```

三件套全绿 = 接入完成。业务自身的测试放 `tests/`，由服务自己维护。

### 6.5（可选）开放平台 API（specs/009）

把某些数据通过 API 下发给外部合作方：清单声明 `exposes.scopes` + `open_api`，网关按 scope 强制、按 app 限流，无用户身份。

```yaml
exposes:
  scopes:
    - { name: data.orders.read, desc: 读取订单（开放 API） }
open_api:
  - { route: "GET /api/<name>/data", scope: data.orders.read }
```

- `pctl check` 校验 `open_api.scope` 已在 `exposes.scopes` 声明、路径在 mount 下。
- 网关对开放路由:要求 `tokenType=app` 且路由 scope ∈ token.scopes,否则 403;并注入 `X-PF-App-Key`(按 app 限流/计量)。
- 合作方拿 token:`POST /oauth/token {appKey, appSecret}` → app token。凭据由 `docker compose exec auth /auth -register-app <key> -scopes a,b` 开出。
- 服务侧:app token 无用户身份,行级过滤用 `appKey`(从 claims 读)。不支持 app token 代持用户。

### 6.（可选）嵌入平台管理壳（specs/006）

清单声明 `admin_ui`，你的后台就会出现在 `/platform/console` 的应用切换里，且**免二次登录**（同源 Cookie SSO）：

```yaml
admin_ui:
  path: /console       # 相对 mount.path → /api/<name>/console
  embed: true          # 允许被平台壳 iframe 嵌入（页面勿设 X-Frame-Options: DENY）
  title: 我的后台
```

要点：后台 HTML 用 `fetch(..., { credentials: 'same-origin' })` 调本服务 API；浏览器带 `pf_access` Cookie，Kong 自动补 `Authorization: Bearer`。**不要**把 token 拼进 iframe URL。`embed: false` 则以新标签打开（仍免登）。

## 常见问题

- **网关返回 401 但我带了 token**：检查 token 是否 `tokenType: access`（refresh token 不能调业务接口）、是否过期（access 2h）、`.keys/` 公钥是否与签发方一致（删过 .keys 需重新 sync + 重建全部服务）
- **改了 service.yaml 没生效**：忘了 `sync` + `restart gateway`
- **`no such service: svc-xxx`**：你在路径 B 运行目录操作。那里没有生成的 `svc-*` 服务。见 [adding-a-service-on-path-b.md](adding-a-service-on-path-b.md)
- **id 必须与目录名一致**：`services/platfarm-ads/plugin.yaml` 里 `id: svc-ads` 会被 sync 拒绝；目录必须叫 `svc-ads`
- **把 `.env` 的 `DATABASE_URL` 改成业务库**：auth 会连错库。业务 URL 写在该服务自己的 compose 片段
- **生成健康检查 `wget /readyz`**：精简 Alpine 镜像通常没有 wget、也没有 `/readyz`，容器会一直 unhealthy
- **`curl -I` 公开路由 404**：HEAD；用 GET
- **语言选型**（ADR #17，优先级 Go > Rust > Python）：

| 服务特征 | 模板 |
|---|---|
| 高 QPS、低延迟、CPU 敏感、长期稳定的基础能力 | `--lang go`（**默认**，gin） |
| 同上且需要极致内存/安全性 | `--lang rust`（axum，已 E2E 验证） |
| 调 LLM、IO 密集、快速迭代、AI 高频改动 | `--lang py`（FastAPI） |
| 简单 CRUD/胶水接口、PHP 团队存量集成 | `--lang php`（内建 server + 零 composer 依赖，最简） |
| 两可 | go 起步；py 服务成瓶颈时按容器粒度换 go/rust，契约不变平台无感 |
