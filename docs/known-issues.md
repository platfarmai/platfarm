# 已知问题与历史修复归档

记录已复现、有明确证据的平台缺陷及其修复归档状态。当前主干暂无未修复的阻塞型已知缺陷。

---

## PF-001：同一路由叠加多个 pre-function 时，Kong 拒绝加载配置（已修复）

**状态**：已修复（`tools/pctl/sync.go` 用 `mergeAccessLua` / `preFunctionPhases` 把同路由多段 access 合并成单个 `pre-function`）。当前 `gateway/kong.yml` 每条 protected/admin/open 路由只有一个 `pre-function`。

---

## PF-002：Path B 镜像运行目录下 `pctl install` 强依赖 `plugin-pg`（已修复）

**状态**：已修复（`tools/pctl/install.go`）
- `pctl install` 同时兼容 `plugin.yaml`（第三方插件）与 `service.yaml`（第一方独立目录工程）；
- 当处于 Path B 纯镜像模式（`PF_COMPOSE_SERVICES_ONLY`）或显式配置了 `PLUGIN_DATABASE_URL` 时，自动复用外部数据库连接串并追加 `?search_path=<schema>` + `PF_DB_SCHEMA` 实现单库多 Schema 隔离，不再阻塞等待 `plugin-pg` 容器。

---

## PF-003：单服务容器重建换 IP 后网关偶发 502（已修复）

**状态**：已修复（`tools/pctl/compose.go` & `deploy/compose.release.yml`）
- 已在网关容器默认注入 `KONG_DNS_ORDER=A,CNAME`（移除粘滞缓存旧 IP 的 `LAST` 优先级）与 `KONG_DNS_VALID_TTL=5`，业务服务执行 `docker compose up -d --build <svc>` 重建后 5 秒内自动重解析新容器 IP，无需手动重启网关。
