# 032: svc-pay — merchant self-service onboarding

[English](proposal.md) | [简体中文](proposal.zh-CN.md)

> Status: **implemented and released (2026-11-30 16:29, `r202611301627`).** The user asked for "self-service onboarding" on 2026-11-30 and then said to go live. The backend, the console page and the tests are done, the full suite passes and 22 production probes passed; **it has not been acceptance-tested with a real merchant and real data, and no self-service application has been submitted to real WeChat yet**. The code is committed as `4c9ea71`. Open items are in `tasks.md`.

## Motivation

On 2026-11-30 a merchant asked "after logging in, how do I add my own onboarding data?" The answer was: **you can't.** The merchant portal (`/portal/*`) is read-only; only operators can enter onboarding data: operator enters → reviewer approves → submitted to WeChat → the contact signs → the sub-merchant id is written back automatically.

Two problems:

1. The business licence, legal person's ID and bank card are in the merchant's hands, yet they have to be sent to an operator and retyped. A typo costs a WeChat rejection and rounds of back-and-forth.
2. Every additional merchant adds pure data-entry work for the operator, while the only part that really needs the platform is checking that the data matches the original documents.

## Current state (verified 2026-11-30)

- The onboarding backend is generic: create, edit, submit for review, approve-and-submit-to-channel, reject, sync, cancel. The state machine, CAS transitions, sealing of ID numbers and bank accounts, image upload through svc-file with encrypted retention, uploading images to the channel for a `media_id` at submission, and polling to write back the sub-merchant id all exist (`applyment.go`).
- The portal authorization model exists: an account with an active row in `pay_merchant_portal` is that merchant's portal user, scoped to exactly one `mch_no`; an operator can pass `?mchNo=` for "view as merchant" (`portalCaller`). Portal users have no `operator` / `reviewer` role, so `/admin/*` returns 403 for them.
- The console form (`Applyments.vue`, ~1300 lines) already covers subject, legal person, contact, business, settlement account and documents, with validation, WeChat province/city/district linkage, and settlement-rule/industry tables.
- The form only supports the WeChat ordinary service provider (`wxpay_partner`); Alipay Zhifutong needs different fields.
- Pricing is not the merchant's call: the standard WeChat rate follows the settlement rule, and a preferential-rate activity rate is filled in by the ISV within a range (see `docs/pay-isv-guide.zh-CN.md` 3.4).

## Plan

### Principles

1. **No second workflow.** A self-service application is just a row in `pay_applyment`; the state machine, review, channel submission, polling and write-back are reused unchanged. The merchant side adds only its own entry point and a clear boundary.
2. **The boundary is enforced in the backend, not hidden in the UI.** A merchant can only touch applications that are its own and self-service; pricing is not trusted; responses carry no platform-internal information.
3. **Platform review stays.** What a merchant types must be checked by a platform reviewer before it is sent to WeChat (this also protects the ISV: false data gets rejected by WeChat and can affect the ISV's standing).

### M1: self-service entry of WeChat onboarding (what this change does)

#### Data

Migration `014_applyment_source.sql`: `pay_applyment.source TEXT NOT NULL DEFAULT 'operator' CHECK (source IN ('operator','merchant'))`. Additive only; existing rows are all `operator`.

- `merchant`: entered by the merchant in the portal (an operator acting in "view as merchant" counts too; `created_by` records the operator).
- The portal only sees and edits `source='merchant'` rows; the console handles both and has a "source" column.

#### API (merchant portal, `/api/pay/portal/*`, JWT)

Scope is decided by `portalCaller`: the merchant by its account binding; an operator by `?mchNo=` (needs the `operator` role and a tenant check).

| Endpoint | Purpose |
|---|---|
| `GET /applyments` | This merchant's self-service applications (latest 50) plus, per channel, whether a new one can be started and why not; `canWrite` says whether the merchant may write |
| `POST /applyments` `{ifCode, payload}` | Create a draft; the data must be complete and valid (same checks as operator entry), problems are listed one by one |
| `GET /applyments/:id` | Detail + saved document list (no bytes, no channel `media_id`) |
| `PUT /applyments/:id` `{payload}` | Edit a draft or rejected application → draft; ID number / account number left blank or sent back masked = keep the stored value |
| `POST /applyments/:id/submit-review` | draft → platform review |
| `POST /applyments/:id/withdraw` | platform review → draft (the merchant wants to change something) |
| `POST /applyments/:id/cancel` | draft, in review, rejected → canceled; not once it has gone to WeChat |
| `POST /applyments/upload-url` | Proxy to svc-file for an upload URL; the file belongs to the merchant |
| `GET /applyments/:id/media/:kind` | Look at a saved document image |
| `GET /applyment-files/:fileId` | Preview a just-uploaded image before saving (ownership is decided by svc-file) |

Review, approve-and-submit, reject and sync stay operator endpoints; a merchant gets 403.

#### Boundary (enforced in the backend)

1. **Scope**: `portalApplymentOf` loads the application and requires the same `mch_no` and `source='merchant'`; anything else is 404 (it does not reveal whether it exists). Operator-entered applications are neither visible nor editable by the merchant.
2. **Pricing is not trusted** (`normalizePortalPayload`): the merchant's `rates`, `activity` (preferential-rate activity) and `activity_add*` supplementary documents are dropped. A new application gets the standard rate for its settlement rule (`716/719/725` → 0.6%, `711/746` → 1%, anything else 0.6%). If the application already carries an activity (an operator added one) its rates, activity and supplementary documents are kept, and a later merchant edit cannot wipe them.
3. **Field whitelists**: `extra` keeps only the 7 keys WeChat onboarding uses; only the 13 document kinds on the form are accepted and an unknown kind is a 400, not a silent drop; a request is at most 256 KB.
4. **One open application per merchant and channel**: creation first runs the checks that do not need the applications table (merchant state, the ISV's channel config, an existing sub-merchant id) **outside** the transaction, then inside the transaction takes `pg_try_advisory_xact_lock(merchant+channel)`, checks and writes; if the lock is taken it answers 409 `busy` immediately and **does not queue**. So concurrent creates yield one, a request never sits on a pooled connection waiting, and nothing inside the transaction borrows a second connection (with a pool of only a few connections that makes concurrent creates wait on each other and stalls the whole service — the first version of this had that flaw, now fixed). "Open" = any application of that merchant and channel whose state is not `canceled` (including operator-entered ones, rejected ones waiting to be resubmitted, and finished ones).
5. **Reasons for not starting are told to the merchant**, and the backend refuses the same way (409 `cannot_start`): merchant disabled, no ISV, the ISV has no config for the channel, a channel sub-merchant id already exists (including one set by hand), an open or finished application exists, 10 self-service applications already (counting canceled ones, so it cannot be used to stuff the database).
6. **A disabled merchant** cannot create, edit, submit or upload; existing applications only offer "cancel".
7. **No platform-internal information**: the merchant view (`portalApplymentView`) has no ISV, tenant, reviewer, creator account or business code; `rejectReason` is only given when rejected; the sign link only while waiting for verification or signature; when the platform's own channel submission fails (state stays `approved`), `channel_msg` is the adapter's raw error and is **hidden from the merchant**.
8. **Two-person review unchanged**: `created_by` is the account that actually acted (the merchant account, or the operator's when acting in "view as merchant"), and the existing rule "whoever entered or edited the data cannot approve it" applies as is (platform admin excepted).

#### Console

- A new "Open collection" tab in the merchant portal (`PortalApplyments.vue`, which is `Applyments.vue` in `merchant` mode — the form is not copied): channel cards (with the reason when one cannot be started), the application list, detail with next-step text written for merchants, and the form. In merchant mode these are hidden: merchant and channel pickers, the whole "6. Rates and preferential-rate activity" section, JSON editing, review/sync buttons, and the channel `media_id` column.
- On "Overview · credentials", when "channel sub-merchant id" is empty, it points to "Open collection".
- Operator console: the onboarding list gets a "source" column and the detail marks "filled in by the merchant"; the reject prompt tells the reviewer the merchant will read the reason; the "Onboarding review" tab shows the number waiting for review (`Onboarding review (N)`), so a merchant's submission does not go unnoticed.
- Only pf-ui and existing tw classes; no new utility class, so `tw.css` is not regenerated.

#### Docs

`docs/pay-isv-guide.zh-CN.md` gets 3.5 "merchant self-service onboarding"; the merchant integration guide's section 7 tab table gets "Open collection"; site copies are synced.

### Not doing

- **Alipay Zhifutong self-service**: different fields, and the console form is not done either; M1 only opens WeChat. `portalOnboardingChannels` is the list to extend once the form exists.
- **Saving incomplete drafts on the server**: as with operator entry, data must be complete and valid to save; unfinished input only lives in the current browser page (`sessionStorage`) and is lost when the page is closed. Cross-device resume would need relaxed validation and re-validation in `submit-review`; later.
- **Merchant-chosen preferential-rate activity**: an activity rate is the ISV's commercial decision and needs supplementary documents. In M1 the reviewer rejects, an operator edits to add the activity and resubmits (documented in 3.5). A later review-page action "operator sets the rate directly" could replace that.
- **Notifications**: after submission there is only a number on the operator console tab; no SMS, in-app message or Lark message.
- **The merchant pressing "sync channel state"**: a worker polls every minute; the merchant can only "refresh" the stored state and never triggers a call to WeChat.
- **Already-onboarded merchants joining a preferential-rate activity**: done in WeChat's service-provider platform, not here.

## Impact

- Database: one new column with a default; existing behavior unchanged; the migration runs automatically and is additive.
- API: 10 new portal endpoints; existing operator responses gain a `source` field.
- Code: new `portal_applyment.go`; `applyment.go` splits three handlers into shared parts (upload proxy, document echo, upload preview) with operator behavior unchanged.
- Console: `Applyments.vue` gains a `merchant` mode (operator rendering and calls unchanged); new `PortalApplyments.vue`; `App.vue` gains the tab and the pending count; `PortalHome.vue` gets one hint.
- No change to `service.yaml`, gateway routes or other services.

## Risks

| Risk | Mitigation |
|---|---|
| A merchant's false data goes straight to WeChat, gets rejected, or affects the ISV | A platform reviewer must check before channel submission; the review notes and docs stress checking against the document images |
| A merchant reads or edits another's application | Scope is decided in one place, `portalApplymentOf`; others get 404; tests cover another merchant, an unbound account, and operator-entered applications |
| A merchant prices itself through the payload | Pricing fields are never trusted server-side; a test shows an activity an operator added survives a merchant edit |
| Concurrent creates leave several open applications | Try-advisory-lock + in-transaction check; a **deterministic test holds the same lock and checks creation is refused** (a concurrency-outcome test alone cannot tell "no lock but it did not collide this time"; removing the lock was confirmed to turn it red); another test shrinks the pool to 4 connections and runs 8 concurrent creates so that borrowing connections inside the transaction or queueing on the lock cannot exhaust the pool (it caught a real flaw in the first version) |
| Resubmitting after a WeChat rejection with the same business code | The official development guide says it is allowed: "if the application was rejected, fill in the same business application code to overwrite the original application"; a new code is only needed once WeChat has **voided** the application (FAQ). This has been the behavior since spec 030, and operator entry uses it too. **Not yet exercised in a real environment**: check the result the first time a real rejection is resubmitted; if WeChat errors, use a new code per resubmission (change point: `submitToChannel`). Sources: [development guide](https://pay.weixin.qq.com/doc/v3/partner/4012062379), [FAQ](https://pay.weixin.qq.com/doc/v3/partner/4016058480) |
| Document images bloat the database | At most 12 per application, each ≤ 2 MB; at most 10 self-service applications per merchant; images are sealed at rest, same as operator entry |
| Plaintext ID numbers in browser `sessionStorage` | Same as the operator console today; current tab only, cleared when the page closes; unchanged in M1 |
| Nobody looks after a merchant submits | A number on the operator tab plus a docs note to check regularly; notifications are left for later |

## Acceptance

1. A merchant account can create, save, edit, submit for review, withdraw and cancel its own applications; another merchant, an unbound account, and a portal user passing someone else's `mchNo` cannot reach them (404 or 403).
2. A merchant's `rates`, `activity`, `activity_add*` and unknown `extra` keys are not stored; an unknown document kind is a 400; an oversized request is a 400.
3. Concurrent creates for one merchant and channel yield exactly one; creation is refused immediately (409 `busy`) instead of queueing while another transaction holds the advisory lock; 8 concurrent creates against a pool of 4 connections do not stall.
4. Already having a sub-merchant id, an operator application in progress, a missing ISV channel config and a disabled merchant each produce a clear reason, and the backend refuses the same way.
5. Reviewer approves → channel submission → signature → finished: the merchant sees what it should at each step (sign link, sub-merchant id) and nothing platform-internal or raw channel errors.
6. After an operator adds a preferential-rate activity to an application, a later merchant edit does not wipe the activity, rates or supplementary documents and does not try to fetch files the merchant does not own.
7. The operator list has the "source" column and the pending count; operator-entered onboarding and its existing tests behave as before.
8. The full test suite passes; `go vet` is clean; the console builds.
9. **Production acceptance (needs a real merchant and real data, after release)**: a merchant completes a real onboarding in "Open collection" with its own account, through platform review, WeChat review and signature, and the sub-merchant id is bound automatically.
