# PlatFarm 双层异地网络体系：自营全球高速骨干 (`pctl backbone`) vs 受限边缘零信任连接器 (`svc-edge`)

作为企业级与跨境商业底座，PlatFarm 将异地互联严格区分为**两个互补层级**，兼顾**跨境高吞吐低延迟**与**受限环境零安全通报风险**：

| 维度 | 层级一：自营全球多云高速骨干 (`deploy/backbone` + `pctl backbone`) | 层级二：零 VPN 应用层边缘连接器 (`svc-edge`, `/api/edge`) |
| :--- | :--- | :--- |
| **适用场景** | **自营多地域云服务器**（如跨境电商：阿里云深圳 ↔ 香港/新加坡 CN2 中继 ↔ AWS 美西/欧洲） | **非自营/受限内网边缘算力**（校园网实验室 4090、家庭 NAS、合作门店视觉盒子） |
| **核心诉求** | **多 Gbps 线速吞吐、消除跨洋 TCP 队头阻塞、数据库/Redis/微服务低延迟内网互通** | **穿透严苛防火墙/NAT4、零 UDP 扫描告警、物理级杜绝局域网横向渗透** |
| **传输机制** | 内核级 **WireGuard (`UDP` + BBR + 香港/新加坡确定性中继跳板)**，可选受运营商 UDP QoS 时切 **TCP/WS/KCP 多协议专线（强制 `--disable-p2p` 禁用随机打洞）** | 单一标准 **HTTPS/WSS 443 出站多路复用流**（同 GitHub Runner / K8s Konnectivity），免 `NET_ADMIN` 特权 |
| **路由边界** | 仅路由 `10.200.0.0/24` 集群骨干 VIP（无缝喂给 Kong `*_UPSTREAMS`），绝不劫持 `0.0.0.0/0` | 无虚拟网卡，仅代理显式绑定的本机单端口（如 `127.0.0.1:11434`） |

---

## 快速上手：30 秒编排「国内 ↔ 香港中继 ↔ 欧美」跨境高速内网

```bash
# 1. 生成拓扑模板（私钥与拓扑文件已自动受 .gitignore 保护）
./tools/pctl/pctl backbone init

# 2. 编辑 deploy/backbone/topology.yaml 填入自营机器公网 IP（支持 via: hk-relay 跨境中继加速）
# 3. 一键生成全节点 X25519+PSK 配置、抗 QoS 编排与 Kong 上游池变量
./tools/pctl/pctl backbone render

# 查看生成的 Kong 跨区上游配置（粘贴至网关 .env 后执行 pctl sync && pctl reload 即可秒级生效）：
cat deploy/backbone/out/upstreams.env
```

### 跨境电商自营云主机调优建议
1. **开启宿主机 `fq + bbr`**：在所有自营节点与香港/新加坡中继机执行 `sysctl -w net.core.default_qdisc=fq net.ipv4.tcp_congestion_control=bbr`，在 150ms+ 跨太平洋链路、1%~3% 丢包下吞吐可提升 **3~8 倍**。
2. **中继跳板选路（`via: hk-relay`）**：中国大陆直连欧美公网晚高峰易遇国际出口拥塞与 UDP 限速；将 `hk-relay` 部署在香港 CN2 GIA / 精品网或新加坡 BGP 轻量节点上，两段高质量短跳比单段跨洋公网直连稳定得多。
3. **自营模式务必保留 `--disable-p2p`**：在已知固定公网 IP 的自营云主机间，使用确定性 `endpoint` / `peers` 连接并关闭随机 STUN/UDP 打洞，既消除了云安全中心异常扫描告警，也避免了路径抖动。
