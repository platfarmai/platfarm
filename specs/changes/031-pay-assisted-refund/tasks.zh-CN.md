# 031 tasks

[English](tasks.md) | [简体中文](tasks.zh-CN.md)

按提案分阶段，上一阶段全绿才开始下一阶段。迁移只增不改。Go 构建与测试一律在宿主机跑（`GOMAXPROCS=4`、`-p 2`、`-parallel 2`，用 `paytest.ps1`），不在 Docker 容器里编译。提交按批次，消息写临时文件后 `git commit -F`；推送用 `HEAD:develop`，两个远端（`origin`、`cnb.cool`）都推。

> 进度（2026-11-30）：阶段 0–4 完成，阶段 5 已发布（`r202611301535`）；**生产验收还差一步：用真钱通过控制台页面退一笔**（见下）。M2 延后。

## 阶段 0 — 决策（实施前，下列均已给出默认值）

- [x] 确认 M1 范围：仅平台管理员单步退款（用户于 2026-11-30 同意）；M2（运营员申请 + 审核员批准）延后
- [x] 确认通知：默认用原订单 `notify_url` 通知商户（用户于 2026-11-30 同意）
- [x] 确认停用的商户／应用／门户仍允许协助退款（用户于 2026-11-30 同意）

## 阶段 1 — 抽出共用退款核心（零行为变化）

- [x] `api.go`：抽出 `submitRefund(ctx, mch, order, refund)`，错误带 HTTP 状态；`handleCreateRefund` 改成「验签 → 查订单 → 调 `submitRefund`」
- [x] `services/svc-pay` 全量测试不改任何既有用例就通过（退款、沙箱零台账、代理商冲回、门户启停）
- [ ] 单独成一个提交（未提交：目前所有改动都还没有提交到 git）

## 阶段 2 — 后端

- [x] 迁移 `012_assisted_refund.sql`：`pay_refund.source`、`pay_refund.created_by`；生产已执行
- [x] `store.go`：`Refund` 加 `Source`（`json:"source"`）、`CreatedBy`（`json:"-"`）；`refundCols`、`scanRefund`、`createRefund` 的 INSERT 同步加列
- [x] `roles.go`：`requirePlatformAdmin`；`portal.go` 的 `requirePortalAdmin` 改为复用
- [x] `admin_refund.go`：`handleAdminCreateRefund` 与 `handleAdminListRefunds`
- [x] `main.go`：注册 `GET /orders/:payOrderId/refunds`、`POST /orders/:payOrderId/refund`
- [x] `admin_refund_test.go`：11 个用例，覆盖提案「验收标准」第 1 条
- [x] 回归用例：开放 API `GET /v1/refunds/:no` 响应不含 `createdBy`

## 阶段 3 — 控制台

- [x] `Orders.vue`：退款按钮、行内面板（金额、原因、通知提示、输入金额确认、`pfConfirm`）、5 秒轮询与终态展示、`ABNORMAL` 文案、停用商户／应用提示标签
- [x] 订单行展开退款明细（来源、操作人、原因、状态、渠道反馈）
- [x] 构建通过；没有新增 tw 工具类，`tw.css` 不用重新生成；没有局部 `<style>`
- [ ] 本地用沙箱渠道在页面上走通（未做：没有浏览器环境，只验证了构建和接口）

## 阶段 4 — 文档

- [x] `docs/pay-isv-guide.zh-CN.md` 新增 4.4「协助退款」，并同步站点副本（两份一致）
- [x] `docs/pay-open-api.zh-CN.md` 退款通知补充 `ADM` 退款单号说明，并同步站点副本
- [x] 更新交接文档（§4.6）

## 阶段 5 — 发布与生产验收

- [x] 备份；宿主机交叉编译，Docker 只 COPY 产物；本地 smoke
- [x] `service.yaml` 未改
- [x] 发布 svc-pay 与 svc-site；健康检查；回滚镜像 `rollback-20261130-153728` 已备好
- [x] 生产探测（不动钱）：对已全额退款的订单发起协助退款被 409 拒绝，请求格式错误 400，退款记录不变
- [ ] 生产验收（真钱）：用新的 1 分钱真实调试单付款 → 控制台「订单」页点退款 → 退款单 `source=admin` 且 `success`，订单 `refundState=full`，当日账单有退款行，用户确认到账
- [x] 更新交接文档的「本次验证」

## M2 — 运营员申请 + 审核员批准（延后；触发条件：出现第二个处理退款的人）

- [ ] 迁移：`pay_refund_request` 与状态机（`pending / approved / rejected / executed / failed`）
- [ ] `operator` 提交、`reviewer` 批准；申请人不能批准自己（平台管理员除外）；批准才调用 `submitRefund`
- [ ] 租户隔离；可选阈值 `PAY_ASSIST_REFUND_REVIEW_OVER`
- [ ] 控制台申请队列与审批页
