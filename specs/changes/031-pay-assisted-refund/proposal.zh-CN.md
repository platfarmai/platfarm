# 031: svc-pay — 平台协助退款

[English](proposal.md) | [简体中文](proposal.zh-CN.md)

> 状态：**M1 已实施并发布（2026-11-30，`r202611301535`）；M2 延后。** 2026-11-30 用户同意 M1 范围（仅平台管理员）、默认通知商户、停用商户仍可协助退款。
> 与方案的差异：退款原因的上限按**字节**算（至少 2 个字、最长 80 字节，约 26 个汉字），因为渠道的上限是 80 而不确定它按字符还是字节数；`GET /admin/orders` 另返回 `canRefund`，控制台据此显示按钮；运营员（非平台管理员）可以看退款记录，不能发起。**还没用真钱通过控制台页面验收**（见交接文档 §4.6）。

## 动机

2026-11-30 真实微信 Native 支付打通后，要把那笔 1 分钱调试单退回，才发现：**线上没有运营侧退款入口。**

- 真实订单只能由商户自己的业务系统调开放 API 退款：`POST /api/pay/v1/refunds`，要 app token（scope `pay.refund.create`）加 appSecret 签名。
- 管理端（`/api/pay/admin/*`）没有任何退款接口，控制台「订单」页只显示退款状态。
- 控制台「接口调试」能退款，但服务端限定只能退商户订单号以 `DBG` 开头的调试单（`playground.go`：这个工具凭登录密码就能用，不能让它成为绕过 appSecret 给真实订单退款的后门）；调试单在真实渠道单笔最多 100 分。

于是下面这些真实场景，平台帮不上忙，只能让商户自己想办法，或者运维连生产写脚本：

1. 商户没有开发能力或系统故障，顾客要求退款；
2. 商户已被停用（停用后它的 appKey 全部被拒，包括退款），但已付款订单仍要处理纠纷；
3. 商户丢了 appSecret、换了开发商，一时调不了接口；
4. 平台自己要退的钱：上线验收的测试单、对账发现的重复收款、客诉赔付。

## 现状（2026-11-30 已核对）

- **退款核心已经完整，且不关心请求从哪来。** `createRefund`（`store.go`）在一个事务里 `FOR UPDATE` 锁订单，校验订单 `success`、不在确认结算中、`已占额度 + 本次 ≤ 订单金额`，占额度并落退款单；渠道调用后由 `applyRefundResult` → `finishRefund` 原子完成终态：回写订单退款状态（失败则退回额度）、记手续费冲回／返佣冲回／代理商分润冲回台账、入下游通知。`refundWorker`（`recovery.go`）每分钟重提 `created`、轮询 `processing`，**不依赖应用或门户状态**。
- 退款单 `(mch_no, mch_refund_no)` 唯一；同一商户退款单号重复请求直接返回已有退款单（`idempotent: true`）。发给渠道的是平台退款单号（`R…`），`mch_refund_no` 只在本系统内使用。
- 下游通知只在退款单带 `notify_url` 时入队（`refundTerminalEffects`）。开放 API 的退款由商户在请求里给；调试退款没有。
- 角色：平台管理员（`role=admin`）直通；其他人靠 svc-grants 的 `operator` / `reviewer`。进件审核已有「双人复核」先例（录入的人不能自己审核通过，平台管理员除外）。`requirePortalAdmin` 是现成的「只有平台管理员」闸门写法。
- 没有数据库审计表；先例是各表的 `created_by` 列和 JSON 日志行。
- 实测：真实渠道退款不即时终态。2026-11-30 那笔 1 分钱退款，13:44:21 提交 → 13:46:06 成功，约 1 分 45 秒，由 worker 轮询推进。

## 方案

### 原则

1. **不新增资金逻辑。** 协助退款只是开放 API 退款的另一个入口：抽出同一个核心函数，两边共用；额度、幂等、手续费／返佣／代理商冲回、worker 恢复一概复用。
2. **默认最小权限，先做最小可用的一版（M1），流程以后再加（M2）。**
3. **留痕可追责。** 每笔协助退款记录是谁、为什么退。
4. **商户系统要知道。** 平台替商户退了钱，商户的订单系统必须收到通知，否则账对不上。

### M1：平台管理员单步退款（本方案要做的）

#### 谁能用

仅平台管理员（`role=admin`）。把 `requirePortalAdmin` 里的写法抽成通用的 `requirePlatformAdmin`。管理员本来就能改渠道参数、决定钱进谁的账户，直接退款没有放大信任范围。租户运营员（`operator`）暂不开放，等 M2。

#### 接口（管理端，JWT）

```
GET  /api/pay/admin/orders/:payOrderId/refunds
     → { items: [adminRefund…], refundable: <分>, notifyUrlSet: <bool>,
         merchantState, appState }
POST /api/pay/admin/orders/:payOrderId/refund
     { requestId, amount, reason }
     → 200 { refund, idempotent, pending, merchantNotify: "queued" | "none" }
```

- `requestId`：控制台每次打开退款面板生成的 UUID，**必填**。服务端派生 `mch_refund_no = "ADM" + requestId 去连字符`。重复点击、超时重试、刷新后重发都落到同一个退款单号，由已有的幂等逻辑返回原退款单，不会多退。
- `amount`：分，正整数，≤ `refundable`（= 订单金额 − 订单已占额度）。允许部分退款。
- `reason`：必填，去空白后 2–80 个字符（微信退款原因上限 80）。
- 错误：400 参数；403 非平台管理员；404 订单不存在；409 订单非 `success`／确认结算中／超额／渠道参数缺失；502 渠道在发出请求前就拒绝（退款单置 `failed`、额度退回，与开放 API 行为一致）。
- 结果未知（渠道超时等）：退款单保持 `created`／`processing`，返回 `pending: true`，由 `refundWorker` 用同一退款单号重提并推进；控制台自动轮询，不需要人再点一次。

#### 放行规则

| 项 | 规则 | 说明 |
|---|---|---|
| 订单 | 必须 `success`；不在确认结算中；有可退额度 | 复用 `createRefund`，已有 |
| 租户 | 平台管理员跨租户可退 | 与其他管理端一致 |
| 商户／应用／门户已停用 | **允许**，控制台只提示 | 这正是需要协助退款的典型场景 |
| 沙箱订单 | 允许，同一路径，不记台账 | `channel.Simulated` 已处理 |
| 渠道参数缺失 | 409 并指出缺哪项 | 复用 `resolveParams` |

#### 通知商户

协助退款的退款单 `notify_url` 默认取**原订单的 `notify_url`**，退款到终态时按现有机制向商户推送 `orderType: "refund"` 通知，签名用原应用的密钥。原订单没有 `notify_url` 时不通知，响应里 `merchantNotify: "none"`，控制台醒目提示「商户系统不会收到退款通知，请线下告知商户」。

商户系统会收到一个**自己没发起过**的退款单号（`ADM…`）。通知里 `payOrderId` 可关联原订单；文档必须写明：商户的退款通知处理要能接受未知退款单号，并按 `payOrderId` 回写原订单。

#### 留痕

迁移 `012_assisted_refund.sql`，只增不改：

```sql
ALTER TABLE pay_refund ADD COLUMN IF NOT EXISTS source     TEXT NOT NULL DEFAULT 'api';  -- api | admin
ALTER TABLE pay_refund ADD COLUMN IF NOT EXISTS created_by TEXT NOT NULL DEFAULT '';     -- 平台操作人用户名；api 来源为空
```

- `Refund.Source` 带 `json:"source"`（商户能看到这笔是平台代退，合理）；`CreatedBy` 为 `json:"-"`，**不出现在开放 API 响应里**，管理端用 `adminRefund` 包装另行带出（与 `adminOrder` 带出代理商分润的做法一致）。`refundCols`／`scanRefund` 同步加列，既有调用点都走同一常量。
- 同时写一行 JSON 日志：`{"event":"assisted_refund","payOrderId","refundOrderId","mchNo","amount","by"}`（原因全文只在库里，不进日志）。
- 控制台订单的退款明细显示「平台代退 · 操作人 · 原因」。

#### 代码结构

- 抽出 `submitRefund(ctx, mch, order, refund) (Refund, pending bool, err error)`：`channel.Get` → `resolveParams` → `createRefund` → `ch.Refund` → `applyRefundResult`，错误用带 HTTP 状态的类型返回。`handleCreateRefund` 改成「验签 → 查订单 → 调 `submitRefund`」，**行为不变**，由既有测试兜底。
- 新增 `admin_refund.go`：`handleAdminCreateRefund`、`handleAdminListRefunds`，在 `registerAdminRoutes` 注册。
- `requirePlatformAdmin` 放进 `roles.go`，`requirePortalAdmin` 复用它。

#### 控制台（`Orders.vue`，仅 pf-ui + tw，不加局部 `<style>`）

- 订单行 `state==="success"` 且可退额度 > 0 时出现「退款」按钮，展开行内面板（沿用 `Apps.vue`「配通道」的展开行写法，不引入新组件）。
- 面板：订单摘要（商户、金额、已退、可退）、退款金额（元，默认全额）、原因（必填）、通知提示、**输入退款金额确认**、「确认退款」危险按钮并再过一道 `pfConfirm`。
- 提交后每 5 秒轮询 `GET …/refunds` 直到终态（最长约 3 分钟），展示「处理中 → 成功／失败」和渠道错误文案；超时仍未终态则提示「仍在处理中，稍后在订单行查看」。`ABNORMAL`（退到卡失败，需在微信商户平台人工处理）显示为「需人工处理」。
- 商户／应用停用只显示提示标签，不拦截。

#### 文档

- `docs/pay-isv-guide.zh-CN.md`（及站点副本 `services/svc-site/content/pay-isv-guide.zh-CN.md`，两份必须一致）：新增「协助退款」一节，写清谁能用、怎么用、什么情况下商户收不到通知。
- `docs/pay-open-api.zh-CN.md`（及站点副本）：在退款通知一节补一句：平台协助退款同样会推送退款通知，退款单号以 `ADM` 开头，请按 `payOrderId` 关联原订单。
- 开放 API 的请求／响应形状不变；`service.yaml` 的 `open_api` 与 `exposes.scopes` 不变，管理端路由由 `mount` 覆盖，**manifest 无需修改**。

### M2：运营员申请 + 审核员批准（暂不做）

触发条件：平台出现**第二个**需要处理退款的人（租户运营员、客服）。沿用进件的「双人复核」：

- 新表 `pay_refund_request`（申请人、原因、金额、状态 `pending／approved／rejected／executed／failed`、审核人、审核时间）；
- `operator` 提交申请，`reviewer` 批准，**申请人不能批准自己的申请**（平台管理员除外，与进件一致）；批准时才调用同一个 `submitRefund`；
- 租户隔离：非平台管理员只能处理本租户订单；
- 可选阈值 `PAY_ASSIST_REFUND_REVIEW_OVER`（分）：平台管理员小额直退，超过阈值也要走批准。

M1 的接口、列、`submitRefund` 与 M2 完全兼容，M2 只是在前面加一道申请／批准。

### 不做什么

- 不做商户自助「申请退款」（商户门户目前只读订单；以后要做，在 M2 的申请表上加一种申请人身份即可）。
- 不改开放 API、不改签名、不改 `service.yaml`。
- 不做按日累计限额、自动退款、批量退款；需要时再加。

## 影响面

| 路径 | 变更 |
|---|---|
| `services/svc-pay/migrations/012_assisted_refund.sql` | 新增，只增列 |
| `services/svc-pay/store.go` | `Refund` 加 `Source`／`CreatedBy`；`refundCols`、`scanRefund`、`createRefund` 的 INSERT 加列 |
| `services/svc-pay/api.go` | 抽出 `submitRefund`，`handleCreateRefund` 改用它 |
| `services/svc-pay/admin_refund.go` | 新增：两个管理端处理函数 |
| `services/svc-pay/roles.go`、`portal.go` | 抽出 `requirePlatformAdmin` |
| `services/svc-pay/main.go` | `registerAdminRoutes` 注册两条路由 |
| `services/svc-pay/web/src/views/Orders.vue` | 退款按钮与面板 |
| `docs/pay-isv-guide.zh-CN.md`、`docs/pay-open-api.zh-CN.md` 及 `services/svc-site/content/` 同名副本 | 文档 |
| 测试 | 新增 `admin_refund_test.go`；既有退款／沙箱／代理商／门户测试作回归 |

## 风险

| 风险 | 处理 |
|---|---|
| 退款动真钱，误点 | 输入金额确认 + `pfConfirm`；`requestId` 幂等；原因必填并留痕 |
| 重复提交／超时重试多退 | 退款单号固定由 `requestId` 派生 + `createRefund` 行锁占额度；并发测试覆盖 |
| 直清模式下商户微信余额不足（`NOT_ENOUGH` 等） | 渠道错误原样展示，额度已退回，订单仍可再退 |
| 微信退到银行卡失败（`ABNORMAL`） | 现有逻辑视为处理中、不退额度；控制台提示需在微信商户平台人工处理 |
| 商户系统不认识 `ADM` 退款单号 | 文档要求按 `payOrderId` 关联；没有 `notify_url` 时控制台明示商户收不到通知 |
| 抽取核心函数引入回归 | 抽取与新增分两个提交；既有退款／沙箱／代理商／台账测试必须不改动地全绿 |
| 管理员账号被盗 | 与现有「改渠道参数改变收款去向」同一信任级别；M2 的双人复核可进一步收紧 |

## 验收标准

Go 构建与测试一律在宿主机跑，`GOMAXPROCS=4`，`-p 2 -parallel 2`（用 `paytest.ps1`）；不在 Docker 容器里编译。

1. `go vet ./...` 与 `go test -p 2 -parallel 2 ./...`（`services/svc-pay`）全绿，其中新增用例：
   - 管理员对 `success` 订单全额／部分退款：`source=admin`、`created_by` 为操作人，台账冲回与开放 API 路径逐项一致，退款通知按原订单 `notify_url` 入队；
   - 同一 `requestId` 重复提交：只有一笔退款、渠道只被调用一次、第二次 `idempotent: true`；
   - 并发两笔各占全部余额：恰好一笔成功；
   - 非 `success` 订单、确认结算中、超额、`amount ≤ 0`、原因为空或超长：全部被拒，且不占额度；
   - 非平台管理员（包括只有 `operator` 的用户）：403；
   - 商户、应用、门户均停用：仍可退款；
   - 渠道在发出请求前拒绝：退款单 `failed`、额度退回、502；
   - 渠道返回未知：退款单留在 `created`，`pending: true`，`sweepRefunds` 用同一单号重提；
   - 沙箱订单：可退、不记台账；
   - 开放 API `GET /v1/refunds/:no` 的响应不含 `createdBy`。
2. 既有测试（退款、沙箱零台账、代理商冲回、门户启停）不改动地通过。
3. 前端：`services/svc-pay/web` 构建通过；如用到新 tw 工具类，重新生成并提交 `platform/ui/v1/tw.css`；不出现局部 `<style>`。
4. 迁移：`012` 在已有数据的库上重复执行无副作用，旧数据 `source='api'`。
5. 生产验收（按发布流程：备份 → 构建 → 本地 smoke → 发布 → 健康检查，失败回滚）：用一笔新的 1 分钱真实调试单付款，在控制台「订单」页点退款，核对：退款单 `source=admin` 且状态走到 `success`、订单 `refundState=full`、当日账单有对应退款行、退款到账。
