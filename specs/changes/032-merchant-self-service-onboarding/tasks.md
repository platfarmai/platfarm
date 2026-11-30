# 032 tasks

[English](tasks.md) | [简体中文](tasks.zh-CN.md)

Phased per the proposal. Migrations are additive only. Go builds and tests run on the host only (`GOMAXPROCS=4`, `-p 2`, `-parallel 2`, via `paytest.ps1`); never compile inside a Docker container. Commit in batches, write the message to a temp file and `git commit -F`; push `HEAD:develop` to both remotes (`origin`, `cnb.cool`).

> Progress (2026-11-30): phases 0–3 done; phase 4 released `r202611301627` at 16:29 and passed the production probes; the code is committed as `4c9ea71` and pushed; **the real acceptance (a real merchant with real data) has not been done**.

## Phase 0 — decisions (defaults; the user said nothing else)

- [x] M1 opens only the WeChat ordinary service provider; the Alipay Zhifutong form does not exist, operators keep entering those
- [x] Pricing is not the merchant's call: self-service applications go out at the standard rate, with no preferential-rate activity
- [x] A self-service application must be approved by a platform reviewer before channel submission (the two-person review rule applies)
- [x] The portal only sees and edits self-service applications; operator-entered ones are invisible to it

## Phase 1 — backend

- [x] Migration `014_applyment_source.sql`: `pay_applyment.source` (`operator` | `merchant`, default `operator`)
- [x] `applyment.go`: `ApplymentRow.Source`, `applymentCols`, `scanApplyment` gain the column; the upload proxy, document echo and upload preview are split into shared functions (`proxyApplymentUpload`, `writeApplymentMedia`, `previewUploadedFile`) with operator behavior unchanged
- [x] `portal_applyment.go`: 10 portal endpoints, scope check `portalApplymentOf`, untrusted pricing and field whitelists `normalizePortalPayload`, can-it-start `portalCannotStart`, the creation advisory lock, the merchant view `portalApplymentView`
- [x] `portal.go`: route registration, header comment
- [x] `portal_applyment_test.go`: 14 cases (create and untrusted pricing, scope, concurrency and cap, the advisory lock, concurrent creates not stalling a small connection pool, reasons for not starting, disabled merchant, full lifecycle, rejection and raw channel errors not leaking, operator-added activity surviving, validation, secrets kept on edit, operator view-as and two-person review, documents and upload)
- [x] Mutation checks: removing the `source` test turns `scope` red; removing "refuse when the lock is taken" turns `createRefusedWhileTheLockIsHeld` red; the first version (borrowing a connection inside the transaction + a blocking lock) stalled against a 4-connection pool, so it now checks outside the transaction first and uses a try-lock, with a regression test
- [x] All existing tests pass; `go vet ./...` is clean

## Phase 2 — console

- [x] `Applyments.vue` gains a `merchant` mode: API prefix and image URLs switch by mode, the local draft key is separated per scenario, operator-only content is hidden for merchants, merchant-facing text, channel cards, a double-click guard on save; operator mode gains the "source" column and a reject-prompt hint
- [x] New `PortalApplyments.vue`; `App.vue` gains the "Open collection" tab and the operator pending count; `PortalHome.vue` gains a pointer
- [x] The build passes; no new tw utility class, so `tw.css` is not regenerated; no scoped `<style>`
- [ ] Click through the merchant and operator views in a browser (not done: no browser environment; only the build and the API were verified)

## Phase 3 — docs

- [x] `docs/pay-isv-guide.zh-CN.md` gets 3.5 "merchant self-service onboarding" and a sentence in 4.3; `docs/pay-open-api.zh-CN.md` section 7 tab table gets "Open collection"; site copies synced (identical)
- [x] This proposal (both languages) and the task list
- [x] Update the handover document (new section, file list; commit status updated)

## Phase 4 — release and acceptance

- [x] The user confirms the release (said to go live on 2026-11-30)
- [x] Back up; cross-compile on the host, Docker only COPYs the artifacts; local smoke; deploy svc-pay and svc-site; health check; rollback image ready (`rollback-20261130-162857`, backup `/opt/paycenter-backups/20261130-162857`)
- [x] Production probes (no data written, 22 passed): as the operator view, `GET /portal/applyments?mchNo=…` returns the channel state; creating with an empty payload returns 400 and leaves no row; someone else's application is 404; the console bundle has "Open collection"; the operator detail, document echo and upload checks are unharmed
- [ ] Production acceptance (real data): a merchant submits a real onboarding with its own account → platform approval → WeChat review → the contact signs → the sub-merchant id is bound automatically
- [ ] The first time a real "rejected by WeChat, then resubmitted" case happens, check that WeChat accepts it (the official docs say reusing the business code is allowed, but it has not been exercised for real); if it errors, use a new business code per resubmission
- [x] Commit and push (the user agreed on 2026-11-30; `4c9ea71`, pushed to `origin/develop` and `cnb.cool/develop`)

## M2 — later (triggers in brackets)

- [ ] A review-page action "operator sets the rate and activity directly", replacing reject → edit → resubmit (trigger: giving activity rates to several self-service merchants)
- [ ] Notify operators after a submission (Lark / email) (trigger: an operator misses one)
- [ ] Alipay Zhifutong self-service (trigger: the Zhifutong form is built)
- [ ] Server-side incomplete drafts and cross-device resume (trigger: merchants say they cannot finish in one go)
