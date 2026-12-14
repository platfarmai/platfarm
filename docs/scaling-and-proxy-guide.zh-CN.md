# PlatFarm 多机分布式部署、代理网络与 AI CLI 实战指南

[English](scaling-and-proxy-guide.md) · **简体中文** · [返回主页](../README.zh-CN.md) · [技术参考手册](technical-reference.zh-CN.md)

本文档详解如何将 PlatFarm 从单台云主机平滑扩展至多机集群或 Kubernetes，以及如何在受限网络环境下配置统一出网代理与 AI CLI 网页终端。

---

## 1. 从单机到多机集群：四阶平滑扩容

PlatFarm 全部核心服务已完成无状态与并发安全加固（默认连接池上限约束、迁移 `pg_advisory_lock`、Redis 分布式限流、集群共享密钥自举、队列两段式租约与崩溃恢复、Leader 孤儿清理锁），**切换部署规模无需修改任何业务代码**。

### 阶段一：单机开箱（开发 / 轻量生产）
```bash
cp .env.example .env
docker compose --profile bundled-db --profile bundled-s3 up -d --build
```

### 阶段二：单机多核多副本压榨（`--scale`）
当单容器遇到 CPU 或外部 I/O 并发瓶颈时，直接在同机扩容多实例（Docker 内置 DNS 自动轮询，Redis 自动同步限流与吊销态）：
```bash
# 建议在 .env 开启 KONG_NGINX_WORKER_PROCESSES=auto
docker compose up -d --scale auth=2 --scale svc-ai=4 --scale svc-jobs=3 --scale svc-notify=2
```

### 阶段三：多台云主机 / 裸金属分布式部署（无需额外部署 K8s）
当单台机器内存/算力见顶，可将有状态存储与计算节点拆到多台服务器：
1. **数据层外置**：在 `.env` 将 `DATABASE_URL` / `*_DATABASE_URL` 指向云 RDS 或独立 PostgreSQL 主机，`PF_REDIS_URL` 指向共享 Redis，`S3_ENDPOINT` 指向共享对象存储（去掉 `--profile bundled-db` 与 `--profile bundled-s3`）。
2. **多机无 SDK 服务发现（`*_UPSTREAMS`）**：
   假设机器 B（`10.0.1.11`）和机器 C（`10.0.1.12`）分别运行了 `svc-ai` 和 `svc-jobs`，只需在入口网关机 `.env` 声明：
   ```ini
   AUTH_UPSTREAMS=10.0.1.11:8080,10.0.1.12:8080
   SVC_AI_UPSTREAMS=10.0.1.11:8080,10.0.1.12:8080
   SVC_JOBS_UPSTREAMS=10.0.1.11:8080,10.0.1.12:8080
   ```
3. **零停机热推生效**：
   ```bash
   ./tools/pctl/pctl sync && ./tools/pctl/pctl reload
   ```
   `pctl sync` 会自动在 `gateway/kong.yml` 生成带**被动健康检查熔断**的 Kong `upstreams` 实例池（某台业务机宕机时自动秒级摘除，恢复后平滑重入），全程无需引入任何服务注册心跳 SDK。

### 阶段四：Kubernetes 集群部署
直接使用 [`deploy/k8s/`](../deploy/k8s/README.md) 基础编排，依托 K8s CoreDNS + `Service` VIP 与 `/readyz` 就绪探针（收到 `SIGTERM` 时自动返回 `503 draining` 优雅排空 25 秒）实现滚动更新与 HPA 自动弹性伸缩。

---

## 2. 基础设施：统一出网代理网络（3 种接入模式）

国内服务器调用海外大模型（OpenAI / Anthropic / Google / xAI）、GitHub OAuth 登录或在线安装 AI CLI 时，可通过 `.env` 的 `PF_OUTBOUND_PROXY` 一键启用代理网络，**`pctl sync` 会自动把全平台所有内网服务写入 `NO_PROXY`，绝不误伤内网通信**：

### 模式 A：启动平台内置 Mihomo (Clash Meta) 容器（`--profile proxy`）
```bash
cp deploy/proxy/config.example.yaml deploy/proxy/config.yaml
# 编辑 deploy/proxy/config.yaml 填入你的订阅链接（已被 .gitignore 保护，不会误提交）
# 在 .env 设置：PF_OUTBOUND_PROXY=http://outbound-proxy:7897
docker compose --profile proxy up -d
```
> 安全机制：`outbound-proxy:7897` 仅在隔离内网 `proxy-net` 暴露，绝不映射宿主机公网端口，杜绝开放代理风险。

### 模式 B：复用宿主机代理或同机已有 Clash 容器（如 `magpie-clash`）
- **复用宿主机本机代理**：在 `.env` 设 `PF_OUTBOUND_PROXY=http://host.docker.internal:7897`，无需开启 `--profile proxy`。
- **复用同机其他 Compose 网络中的 Clash 容器**：
  ```bash
  PF_OUTBOUND_PROXY=http://magpie-clash:7897 EXTERNAL_PROXY_NETWORK=magpie-local_default \
    docker compose -f docker-compose.yml -f deploy/compose.external-proxy.yml up -d
  ```

### 模式 C：多机集群共享一台出口代理网关
在独立出口服务器运行代理（如 `10.0.0.254:7897`），所有业务机 `.env` 统一设 `PF_OUTBOUND_PROXY=http://10.0.0.254:7897`。同时在 `svc-ai` 后台可为每个 Provider 单独指定 `auto`（国内 DeepSeek/通义/百炼自动直连，海外模型自动走代理）或 `direct` / `proxy`，实现国内外模型极速并存。

---

## 3. AI 中心 CLI 工作台与 Web Console 使用指南

1. **按需启用沙箱容器**：
   ```bash
   docker compose --profile ai-cli up -d --build
   ```
2. **后台点选安装（零预装臃肿镜像）**：
   打开 `/platform/console/` → **「AI 中心」** → **「CLI 工作台 & Web 终端」**，按需点击 `Claude Code`、`Codex CLI`、`Antigravity CLI` 或 `Grok CLI` 的 **「一键安装」**，实时查看流式安装日志。
3. **网页内嵌真终端交互授权**：
   安装完成后点击 **`🔑 Web 终端交互登录`**，在浏览器内嵌的 `xterm.js` 终端中直接完成授权；终端上方会自动提取 OAuth 授权链接与 8 位设备码供一键打开或粘贴回车。
4. **容器升级零丢失保障**：
   所有安装的二进制与订阅凭证均存储在独立命名卷 `pf-ai-cli-data (/data/cli)`。后续执行 `docker compose pull && docker compose up -d --build` 升级守护进程镜像时，**无需重新安装任何 CLI，也无需重新扫码登录**。


---

## 4. 全球分布式与异构网络双层互联体系（`pctl backbone` × `svc-edge`）

针对跨境电商、全球多云混合部署以及受限内网算力接入，PlatFarm 提供**双层互补网络架构**（单机部署无需开启，零额外开销）：

1. **层级一：自营全球多云高速骨干网（[`deploy/backbone/`](../deploy/backbone/README.md) + `pctl backbone`）**
   - **定位**：连接自营的多地域云服务器（如「阿里云深圳 ↔ 香港/新加坡 CN2 中继跳板 ↔ AWS 美西/法兰克福」），满足跨境电商高并发下单、库存锁价与实时总线对吞吐和低抖动的硬性要求。
   - **高速机制**：通过 `./tools/pctl/pctl backbone init && ./tools/pctl/pctl backbone render` 纯 Go 一键签发 X25519 + PSK 密钥对，同时输出：
     - **内核态线速 WireGuard 配置（`wg0.conf`）**：`MTU=1380` 防跨云分片黑洞、支持 `via: hk-relay` 跨境中继跳板加速（仅路由 `10.200.0.0/24` 内部 VIP，绝不劫持 `0.0.0.0/0` 公网出口），彻底消除跨洋 TCP-over-TCP 队头阻塞；
     - **抗运营商 UDP QoS 多协议专线（`compose.backbone.yml --profile multiprotocol`）**：当跨境直连遭遇严厉 UDP 限速时，一键切换带 KCP 弱网丢包补偿的 `TCP / WebSocket` 确定性专线（默认 `--disable-p2p` 禁用随机打洞扫描，零云安全中心告警）；
     - **自动生成 `upstreams.env`**：粘贴至网关 `.env` 执行 `pctl sync && pctl reload`，Kong 即刻通过加密骨干 VIP 跨洋负载均衡微服务。
2. **层级二：非自营/受限环境零 VPN 应用层连接器（官方插件 `svc-edge`，`/api/edge`）**
   - **定位**：接入校园网实验室 GPU、家庭宽带、合作门店等**无公网 IP、封锁 UDP、不便开启 `NET_ADMIN` 特权或严禁暴露局域网**的边缘节点。
   - **安全机制**：采用 Kubernetes Konnectivity 架构，边缘端通过单一标准 `HTTPS/WSS 443` 长连接主动连回自有网关，**不建虚拟网卡、零打洞扫描、仅允许调用边缘显式绑定的本机单服务端口（如 `--expose ollama=http://127.0.0.1:11434`）**，杜绝局域网横向渗透风险。

---

## 五、生产服务零停机蓝绿发布与秒级回滚（`deploy/deploy-blue-green.sh`）

在单机或多机 Docker Compose + Kong 网关架构下，**严禁**直接覆盖 `:latest` 或直接执行 `docker compose up -d --force-recreate`（会导致 2–5 秒 Kong `502` 闪断，且一旦新版本模板或启动崩溃就会直接暴露给线上用户）。

请统一通过仓库内置的通用零停机蓝绿脚本 [`deploy/deploy-blue-green.sh`](../deploy/deploy-blue-green.sh) 执行发布：

```bash
# 1. 在干净的 detached git worktree 中执行测试与交叉编译（严禁从脏工作区编生产包）
#    Windows PowerShell 务必显式校验 $LASTEXITCODE -eq 0！
CGO_ENABLED=0 go test -count=1 ./...
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags="-s -w" -o /tmp/server .
sha256sum /tmp/server

# 2. 上传二进制后在生产机执行蓝绿切换（自动从运行中的 BLUE 容器读取 project / compose 目录 / 网络 / 环境变量）
bash deploy/deploy-blue-green.sh <service> /tmp/server <expected_sha256> "[smoke_specs_csv]"

# 示例：纯 API 服务（仅校验 /healthz 与 /readyz）
bash deploy/deploy-blue-green.sh svc-billing /tmp/server <sha256> "/readyz"

# 示例：多域名 Storefront（支持 host:/path 语法同时校验多站点首页与关键路由）
bash deploy/deploy-blue-green.sh svc-storefront /tmp/server <sha256> "app.example.com:/,app.example.com:/guides"
```

### 六步零 502 状态机与回滚保障
1. **SHA-256 校验**：核对上传二进制摘要，不匹配立即中止。
2. **候选镜像构建**：构建 `<image>:candidate-<ts>`，**不覆盖**当前 `:latest`。
3. **隔离绿容器启动**：复制蓝容器的网络与环境变量，以独立名称启动绿容器（**不挂载**服务 DNS 别名，不承接任何生产流量）。
4. **严格冒烟验收**：直连绿容器 IP 校验 `/healthz` 及所有 `smoke_specs_csv` 路由（须全量返回 `200` 且不含错误兜底页）；任何一项失败立即删除绿容器与候选镜像，线上蓝容器零影响。
5. **零 502 DNS 切流与蓝容器重建**：备份旧 `:latest` 为 `:prev-<ts>` → 提升候选镜像为 `:latest` → 给绿容器挂载 `--alias <service>` 并等待 6 秒（大于 Kong 5 秒 DNS TTL）让绿容器接管流量 → 重建 Compose 蓝容器并等待新蓝容器通过 `/healthz` + 6 秒 DNS 切回。
6. **优雅下线绿容器与秒级回滚**：优雅停止绿容器（`docker stop -t 10`）；若发布后业务异常，直接用保留的 `:prev-<ts>` 镜像标签执行一次回滚即可恢复。
