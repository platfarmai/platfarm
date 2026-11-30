# 031 tasks

[English](tasks.md) | [简体中文](tasks.zh-CN.md)

Phasing per proposal; a phase starts only when the previous one is green. Migrations are additive only. Go builds and tests run on the host only (`GOMAXPROCS=4`, `-p 2`, `-parallel 2`, via `paytest.ps1`); never compile inside a Docker container. Commit in batches, write the message to a temp file and `git commit -F`; push `HEAD:develop` to both remotes (`origin`, `cnb.cool`).

> Progress (2026-11-30): phases 0–4 done, phase 5 released (`r202611301535`); **one production acceptance step is still open: a real-money refund through the console page** (see below). M2 deferred.

## Phase 0 — decisions (before implementing; defaults given)

- [x] Confirm M1 scope: single-step refund by the platform admin only (approved by the user on 2026-11-30); M2 (operator requests + reviewer approves) deferred
- [x] Confirm notification: notify the merchant via the original order's `notify_url` by default (approved by the user on 2026-11-30)
- [x] Confirm assisted refund stays allowed for a disabled merchant / app / portal (approved by the user on 2026-11-30)

## Phase 1 — extract the shared refund core (zero behavior change)

- [x] `api.go`: extract `submitRefund(ctx, mch, order, refund)` returning errors that carry an HTTP status; `handleCreateRefund` becomes "verify signature → find order → call `submitRefund`"
- [x] The full `services/svc-pay` suite passes without touching any existing case (refund, sandbox zero-ledger, agent reversal, portal enable/disable)
- [ ] Land it as its own commit (not done: nothing has been committed to git yet)

## Phase 2 — backend

- [x] Migration `012_assisted_refund.sql`: `pay_refund.source`, `pay_refund.created_by`; applied in production
- [x] `store.go`: `Refund` gains `Source` (`json:"source"`) and `CreatedBy` (`json:"-"`); `refundCols`, `scanRefund` and the INSERT in `createRefund` gain the columns
- [x] `roles.go`: `requirePlatformAdmin`; `requirePortalAdmin` in `portal.go` reuses it
- [x] `admin_refund.go`: `handleAdminCreateRefund` and `handleAdminListRefunds`
- [x] `main.go`: register `GET /orders/:payOrderId/refunds` and `POST /orders/:payOrderId/refund` in `registerAdminRoutes`
- [x] `admin_refund_test.go`: 11 cases covering proposal Acceptance 1
- [x] Regression case: the open-API `GET /v1/refunds/:no` response has no `createdBy`

## Phase 3 — console

- [x] `Orders.vue`: refund button, inline panel (amount, reason, notification notice, type-the-amount confirmation, `pfConfirm`), 5 s polling with terminal-state display, `ABNORMAL` wording, disabled merchant/app notice tag
- [x] Expandable refund details on the order row (source, operator, reason, state, channel feedback)
- [x] Build passes; no new tw utility classes, so `tw.css` is not regenerated; no scoped `<style>`
- [ ] Local run with the sandbox channel through the page (not done: no browser environment; only the build and the API were verified)

## Phase 4 — docs

- [x] `docs/pay-isv-guide.zh-CN.md`: new section 4.4 "assisted refund", with the site copy synced (identical copies)
- [x] `docs/pay-open-api.zh-CN.md`: add the `ADM` refund-number note to refund notifications, with the site copy synced
- [x] Update the handover document (§4.6)

## Phase 5 — release and production acceptance

- [x] Back up; cross-compile on the host, Docker only COPYs the artifacts; local smoke
- [x] `service.yaml` not changed
- [x] Deploy svc-pay and svc-site; health check; rollback image `rollback-20261130-153728` is ready
- [x] Production probes (no money moves): an assisted refund against an already fully refunded order is refused with 409, a malformed request with 400, and the refund history is unchanged
- [ ] Production acceptance (real money): pay a fresh real 1-cent debug order → Refund on the console "Orders" page → refund has `source=admin` and reaches `success`, order `refundState=full`, the day's bill has the refund row, the user confirms receipt
- [x] Update the handover's "this verification" date and result

## M2 — operator requests, reviewer approves (deferred; trigger: a second person handling refunds appears)

- [ ] Migration: `pay_refund_request` and its state machine (`pending / approved / rejected / executed / failed`)
- [ ] `operator` submits, `reviewer` approves; the requester cannot approve their own request (platform admin excepted); only approval calls `submitRefund`
- [ ] Tenant isolation; optional threshold `PAY_ASSIST_REFUND_REVIEW_OVER`
- [ ] Console request queue and approval page
