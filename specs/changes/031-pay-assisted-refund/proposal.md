# 031: svc-pay — platform-assisted refund

[English](proposal.md) | [简体中文](proposal.zh-CN.md)

> Status: **M1 implemented and released (2026-11-30, `r202611301535`); M2 deferred.** On 2026-11-30 the user approved the M1 scope (platform admin only), notifying the merchant by default, and allowing refunds for a disabled merchant.
> Differences from this proposal: the refund reason limit is measured in **bytes** (at least 2 characters, at most 80 bytes, about 26 Chinese characters) because it is unclear whether the channel counts characters or bytes against its 80 limit; `GET /admin/orders` also returns `canRefund`, which the console uses to show the button; non-admin operators can view refund history but cannot start a refund. **Not yet acceptance-tested with real money through the console page** (see handover §4.6).

## Motivation

When real WeChat Native payment first worked on 2026-11-30, the 1-cent debug order had to be refunded — and it turned out **production has no operator-side refund entry point.**

- A real order can only be refunded by the merchant's own system through the open API: `POST /api/pay/v1/refunds`, which needs an app token (scope `pay.refund.create`) plus an appSecret signature.
- The admin API (`/api/pay/admin/*`) has no refund endpoint, and the console "Orders" page only displays the refund state.
- The console "API playground" can refund, but the server restricts it to debug orders whose merchant order number starts with `DBG` (`playground.go`: the tool works with a login password, so it must not become a back door around appSecret for real orders); a debug order on a real channel is capped at 100 fen.

So in these real situations the platform cannot help; the merchant has to figure it out, or an engineer scripts against production:

1. The merchant has no developers, or its system is down, and a customer asks for a refund.
2. The merchant is disabled (which rejects every call from its appKey, refunds included), yet paid orders still need dispute handling.
3. The merchant lost its appSecret or changed vendors and cannot call the API for now.
4. Money the platform itself must return: acceptance-test orders, duplicate charges found in reconciliation, complaint compensation.

## Current state (checked 2026-11-30)

- **The refund core is complete and does not care where a request comes from.** `createRefund` (`store.go`) locks the order row `FOR UPDATE` in one transaction, checks the order is `success`, not mid-settlement-confirmation, and `reserved + this ≤ order amount`, reserves the quota and inserts the refund. After the channel call, `applyRefundResult` → `finishRefund` completes the terminal state atomically: write back the order's refund state (a failure returns the quota), post fee/rebate/agent-share reversal ledger rows, enqueue the downstream notification. `refundWorker` (`recovery.go`) resubmits `created` and polls `processing` every minute, **independent of app or portal state**.
- A refund is unique on `(mch_no, mch_refund_no)`; repeating a merchant refund number returns the existing refund (`idempotent: true`). The channel receives the platform refund id (`R…`); `mch_refund_no` is internal.
- The downstream notification is enqueued only when the refund has a `notify_url` (`refundTerminalEffects`). Open-API refunds get it from the request; debug refunds have none.
- Roles: platform admin (`role=admin`) passes everything; others need svc-grants `operator` / `reviewer`. Applyment review already has a two-person precedent (whoever entered the data cannot approve it; platform admin excepted). `requirePortalAdmin` is the existing "platform admin only" gate.
- There is no database audit table; the precedent is per-table `created_by` columns plus JSON log lines.
- Measured: real-channel refunds are not instantly final. The 1-cent refund on 2026-11-30 was submitted 13:44:21 and succeeded 13:46:06 (about 1 min 45 s), advanced by the worker's polling.

## Proposal

### Principles

1. **No new money logic.** Assisted refund is just another entry point into the open-API refund: extract one core function and share it; quota, idempotency, fee/rebate/agent reversal and worker recovery are all reused.
2. **Least privilege by default; ship the smallest useful version (M1) first, add workflow later (M2).**
3. **Accountable.** Every assisted refund records who did it and why.
4. **The merchant's system must find out.** If the platform refunds on a merchant's behalf, the merchant's order system has to be told, or the books diverge.

### M1: single-step refund by the platform admin (this proposal)

#### Who can use it

Platform admin only (`role=admin`). Extract the check in `requirePortalAdmin` into a general `requirePlatformAdmin`. The admin can already change channel parameters and thereby decide whose account receives the money, so a direct refund widens no trust boundary. Tenant operators (`operator`) are not enabled until M2.

#### API (admin, JWT)

```
GET  /api/pay/admin/orders/:payOrderId/refunds
     → { items: [adminRefund…], refundable: <fen>, notifyUrlSet: <bool>,
         merchantState, appState }
POST /api/pay/admin/orders/:payOrderId/refund
     { requestId, amount, reason }
     → 200 { refund, idempotent, pending, merchantNotify: "queued" | "none" }
```

- `requestId`: a UUID the console generates each time the refund panel opens; **required**. The server derives `mch_refund_no = "ADM" + requestId without hyphens`. Double clicks, timeout retries and resubmits after a page refresh all land on the same refund number, and the existing idempotency returns the original refund — no double refund.
- `amount`: fen, positive integer, ≤ `refundable` (= order amount − quota already reserved on the order). Partial refunds are allowed.
- `reason`: required, 2–80 characters after trimming (WeChat caps the refund reason at 80).
- Errors: 400 bad parameters; 403 not platform admin; 404 order not found; 409 order not `success` / settlement confirmation in progress / over-refund / channel parameters missing; 502 the channel rejected before sending (refund marked `failed`, quota returned — same as the open API).
- Unknown result (channel timeout etc.): the refund stays `created` / `processing` and the response has `pending: true`; `refundWorker` resubmits with the same refund number and advances it. The console polls automatically; nobody has to click again.

#### Rules

| Item | Rule | Note |
|---|---|---|
| Order | must be `success`; not mid settlement confirmation; refundable quota left | reuses `createRefund` |
| Tenant | platform admin crosses tenants | consistent with the rest of the admin API |
| Merchant / app / portal disabled | **allowed**; the console only shows a notice | this is the typical reason for assisted refund |
| Sandbox order | allowed, same path, no ledger rows | `channel.Simulated` already handles it |
| Channel parameters missing | 409 naming what is missing | reuses `resolveParams` |

#### Notifying the merchant

The assisted refund's `notify_url` defaults to the **original order's `notify_url`**. When the refund reaches a terminal state the existing mechanism pushes an `orderType: "refund"` notification, signed with the original app's secret. If the order has no `notify_url`, nothing is sent: the response says `merchantNotify: "none"` and the console warns prominently, "the merchant's system will not be told — inform them offline".

The merchant's system will receive a refund number it **did not create** (`ADM…`). `payOrderId` in the payload ties it to the original order. The docs must say that the merchant's refund-notification handler has to accept unknown refund numbers and write back to the original order by `payOrderId`.

#### Audit trail

Migration `012_assisted_refund.sql`, additive only:

```sql
ALTER TABLE pay_refund ADD COLUMN IF NOT EXISTS source     TEXT NOT NULL DEFAULT 'api';  -- api | admin
ALTER TABLE pay_refund ADD COLUMN IF NOT EXISTS created_by TEXT NOT NULL DEFAULT '';     -- platform operator username; empty for api
```

- `Refund.Source` gets `json:"source"` (it is fine for the merchant to see that the platform refunded); `CreatedBy` is `json:"-"` so it **never appears in open-API responses**; the admin API exposes it through an `adminRefund` wrapper (the same way `adminOrder` exposes agent shares). `refundCols` / `scanRefund` gain the columns; every existing call site goes through those.
- A JSON log line is written too: `{"event":"assisted_refund","payOrderId","refundOrderId","mchNo","amount","by"}` (the reason text stays in the database, not in logs).
- The console's refund details show "refunded by platform · operator · reason".

#### Code structure

- Extract `submitRefund(ctx, mch, order, refund) (Refund, pending bool, err error)`: `channel.Get` → `resolveParams` → `createRefund` → `ch.Refund` → `applyRefundResult`, returning errors that carry an HTTP status. `handleCreateRefund` becomes "verify signature → find order → call `submitRefund`" with **unchanged behavior**, guarded by the existing tests.
- New `admin_refund.go`: `handleAdminCreateRefund`, `handleAdminListRefunds`, registered in `registerAdminRoutes`.
- `requirePlatformAdmin` lives in `roles.go`; `requirePortalAdmin` reuses it.

#### Console (`Orders.vue`, pf-ui + tw only, no scoped `<style>`)

- A "Refund" button appears on rows with `state==="success"` and refundable quota > 0 and expands an inline panel (same expanding-row pattern as the "configure passages" row in `Apps.vue`; no new component).
- The panel shows: order summary (merchant, amount, refunded, refundable), refund amount (yuan, default full), reason (required), the notification notice, **type the refund amount to confirm**, and a danger "Confirm refund" button that goes through one more `pfConfirm`.
- After submit it polls `GET …/refunds` every 5 s until a terminal state (about 3 minutes max) and shows "processing → success / failed" with the channel's error text; if still unfinished it says "still processing, check the order row later". `ABNORMAL` (refund to card failed, needs manual handling in the WeChat merchant platform) is shown as "needs manual handling".
- A disabled merchant/app only shows a notice tag; it does not block.

#### Docs

- `docs/pay-isv-guide.zh-CN.md` (and its site copy `services/svc-site/content/pay-isv-guide.zh-CN.md`; the two must stay identical): add an "assisted refund" section — who can use it, how, and when the merchant is not notified.
- `docs/pay-open-api.zh-CN.md` (and the site copy): in the refund-notification section add that platform-assisted refunds also push a refund notification, the refund number starts with `ADM`, and the original order is found via `payOrderId`.
- Open-API request/response shapes are unchanged; `service.yaml` `open_api` and `exposes.scopes` are unchanged and admin routes are covered by `mount`, so **no manifest change is needed**.

### M2: operator requests, reviewer approves (not now)

Trigger: a **second** person who handles refunds appears (tenant operator, support staff). Reuse the applyment two-person review:

- New table `pay_refund_request` (requester, reason, amount, state `pending / approved / rejected / executed / failed`, reviewer, reviewed-at);
- an `operator` submits, a `reviewer` approves, and **the requester cannot approve their own request** (platform admin excepted, as in applyments); only approval calls the same `submitRefund`;
- tenant isolation: non-platform-admins only handle their own tenant's orders;
- optional threshold `PAY_ASSIST_REFUND_REVIEW_OVER` (fen): the platform admin refunds small amounts directly, larger ones also go through approval.

M1's API, columns and `submitRefund` are fully compatible with M2; M2 only adds a request/approve step in front.

### Out of scope

- A merchant self-service "request a refund" flow (the merchant portal is read-only for orders today; if wanted later, add a requester type to M2's request table).
- Any change to the open API, signing or `service.yaml`.
- Daily cumulative caps, automatic refunds, batch refunds; add when needed.

## Impact

| Path | Change |
|---|---|
| `services/svc-pay/migrations/012_assisted_refund.sql` | new, additive columns |
| `services/svc-pay/store.go` | `Refund` gains `Source` / `CreatedBy`; `refundCols`, `scanRefund` and the INSERT in `createRefund` gain the columns |
| `services/svc-pay/api.go` | extract `submitRefund`; `handleCreateRefund` uses it |
| `services/svc-pay/admin_refund.go` | new: two admin handlers |
| `services/svc-pay/roles.go`, `portal.go` | extract `requirePlatformAdmin` |
| `services/svc-pay/main.go` | register two routes in `registerAdminRoutes` |
| `services/svc-pay/web/src/views/Orders.vue` | refund button and panel |
| `docs/pay-isv-guide.zh-CN.md`, `docs/pay-open-api.zh-CN.md` and the same-named copies under `services/svc-site/content/` | docs |
| Tests | new `admin_refund_test.go`; existing refund / sandbox / agent / portal tests as regression |

## Risks

| Risk | Mitigation |
|---|---|
| Refunds move real money; mis-clicks | type-the-amount confirmation + `pfConfirm`; `requestId` idempotency; reason required and recorded |
| Double submit / timeout retry refunds twice | refund number always derived from `requestId` + `createRefund` row-lock quota; covered by a concurrency test |
| Direct mode: merchant's WeChat balance insufficient (`NOT_ENOUGH` etc.) | channel error shown verbatim, quota already returned, the order can be refunded again |
| WeChat refund to bank card fails (`ABNORMAL`) | existing logic treats it as processing and keeps the quota; console says manual handling is needed in the WeChat merchant platform |
| Merchant system does not recognise the `ADM` refund number | docs require matching by `payOrderId`; the console states plainly when there is no `notify_url` |
| Regression from extracting the core | extraction and the new feature are separate commits; existing refund / sandbox / agent / ledger tests must pass unmodified |
| Admin account compromised | same trust level as today's "change channel parameters to redirect money"; M2's two-person review can tighten it |

## Acceptance

Go builds and tests run on the host only, with `GOMAXPROCS=4` and `-p 2 -parallel 2` (via `paytest.ps1`); never compile inside a Docker container.

1. `go vet ./...` and `go test -p 2 -parallel 2 ./...` in `services/svc-pay` are green, including the new cases:
   - admin full / partial refund of a `success` order: `source=admin`, `created_by` is the operator, ledger reversals match the open-API path row for row, the refund notification is enqueued with the original order's `notify_url`;
   - the same `requestId` submitted twice: one refund, the channel called once, the second response `idempotent: true`;
   - two concurrent refunds each taking the whole remainder: exactly one succeeds;
   - non-`success` order, settlement confirmation in progress, over-refund, `amount ≤ 0`, empty or over-long reason: all rejected and no quota reserved;
   - a non-platform-admin (including a user with only `operator`): 403;
   - merchant, app and portal all disabled: still refundable;
   - channel rejects before sending: refund `failed`, quota returned, 502;
   - channel result unknown: refund stays `created`, `pending: true`, `sweepRefunds` resubmits with the same number;
   - sandbox order: refundable, no ledger rows;
   - the open-API `GET /v1/refunds/:no` response does not contain `createdBy`.
2. Existing tests (refund, sandbox zero-ledger, agent reversal, portal enable/disable) pass unmodified.
3. Frontend: `services/svc-pay/web` builds; if new tw utility classes are used, regenerate and commit `platform/ui/v1/tw.css`; no scoped `<style>`.
4. Migration: `012` is a no-op when re-run on a populated database and existing rows read `source='api'`.
5. Production acceptance (release flow: backup → build → local smoke → deploy → health check, roll back on failure): pay a fresh real 1-cent debug order, click Refund on the console "Orders" page, and verify the refund has `source=admin` and reaches `success`, the order shows `refundState=full`, the day's bill has the matching refund row, and the money arrives.
