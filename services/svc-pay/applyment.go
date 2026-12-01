// 进件与审核（specs/030 M2）。
// 操作员录入归一资料（图片经 svc-file 上传后在此拉取留存）→ 提交审核 → 审核员通过/驳回
// → 通过后提交渠道（图片先传渠道换 media_id）→ 轮询渠道状态直到 finished，回填 sub_mchid。
// 所有状态流转 CAS；驳回可改资料重提，business_code 沿用。
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5"

	"platfarm/svc-pay/channel"
)

// ApplymentRow pay_applyment 一行。Payload 对外输出前已脱敏。
type ApplymentRow struct {
	ApplymentID        string          `json:"applymentId"`
	IsvNo              string          `json:"isvNo"`
	MchNo              string          `json:"mchNo"`
	IfCode             string          `json:"ifCode"`
	BusinessCode       string          `json:"businessCode"`
	Payload            json.RawMessage `json:"payload"`
	State              string          `json:"state"`
	RejectReason       string          `json:"rejectReason"`
	Reviewer           string          `json:"reviewer"`
	ReviewedAt         *time.Time      `json:"reviewedAt"`
	ChannelApplymentID string          `json:"channelApplymentId"`
	ChannelState       string          `json:"channelState"`
	ChannelMsg         string          `json:"channelMsg"`
	SignURL            string          `json:"signUrl"`
	SubMchID           string          `json:"subMchid"`
	Unexpressed        string          `json:"unexpressed"`
	PollCount          int             `json:"pollCount"`
	NextPollAt         *time.Time      `json:"nextPollAt"`
	CreatedBy          string          `json:"createdBy"`
	EditedBy           string          `json:"editedBy"`
	TenantID           int             `json:"tenantId"`
	CreatedAt          time.Time       `json:"createdAt"`
	UpdatedAt          time.Time       `json:"updatedAt"`
	// Source 谁录入的：operator（运营在控制台）| merchant（商户在商户中心自助填写，specs/032）。
	Source string `json:"source"`
}

// 申请单来源。
const (
	applymentSourceOperator = "operator"
	applymentSourceMerchant = "merchant"
)

const applymentCols = `applyment_id, isv_no, mch_no, if_code, business_code, payload, state, reject_reason, reviewer,
	reviewed_at, channel_applyment_id, channel_state, channel_msg, sign_url, sub_mchid, unexpressed, poll_count,
	next_poll_at, created_by, edited_by, tenant_id, created_at, updated_at, source`

func scanApplyment(row pgx.Row) (ApplymentRow, error) {
	var a ApplymentRow
	err := row.Scan(&a.ApplymentID, &a.IsvNo, &a.MchNo, &a.IfCode, &a.BusinessCode, &a.Payload, &a.State,
		&a.RejectReason, &a.Reviewer, &a.ReviewedAt, &a.ChannelApplymentID, &a.ChannelState, &a.ChannelMsg,
		&a.SignURL, &a.SubMchID, &a.Unexpressed, &a.PollCount, &a.NextPollAt, &a.CreatedBy, &a.EditedBy, &a.TenantID,
		&a.CreatedAt, &a.UpdatedAt, &a.Source)
	return a, err
}

func findApplyment(ctx context.Context, id string) (ApplymentRow, error) {
	return scanApplyment(db.QueryRow(ctx, `SELECT `+applymentCols+` FROM pay_applyment WHERE applyment_id=$1`, id))
}

// 轮询的状态集合：已交渠道、渠道未出终态。
var pollingStates = []string{channel.ApplymentSubmitted, channel.ApplymentChannelAuditing,
	channel.ApplymentNeedSign, channel.ApplymentNeedVerify}

// ── 密封 / 脱敏 ──────────────────────────────────────────────

// extraContactIDNo Extra 里唯一的证件号（微信经办人身份证号），与 IDNo 同等密封/脱敏。
const extraContactIDNo = "wx_contact_id_no"

// mapExtraSecret 对 Extra 里的证件号做 f 变换。Extra 是 map，先拷贝再改，不动调用方手里的那份。
func mapExtraSecret(a channel.Applyment, f func(string) (string, error)) (channel.Applyment, error) {
	v := a.Extra[extraContactIDNo]
	if v == "" {
		return a, nil
	}
	out, err := f(v)
	if err != nil {
		return a, err
	}
	a.Extra = maps.Clone(a.Extra)
	a.Extra[extraContactIDNo] = out
	return a, nil
}

// sealPayload 落库前密封证件号与银行账号。
func sealPayload(a channel.Applyment) (channel.Applyment, error) {
	var err error
	if a.LegalPerson.IDNo, err = seal(strings.TrimSpace(a.LegalPerson.IDNo)); err != nil {
		return a, err
	}
	if a.SettlementAccount.AccountNo, err = seal(strings.TrimSpace(a.SettlementAccount.AccountNo)); err != nil {
		return a, err
	}
	return mapExtraSecret(a, func(v string) (string, error) { return seal(strings.TrimSpace(v)) })
}

// keepSecret 修改资料时，脱敏字段留空或原样回传当前掩码则沿用已存明文；填了新值则采用新值。
func keepSecret(next, prevSealed string) string {
	v := strings.TrimSpace(next)
	if prevSealed == "" {
		return v
	}
	if v == "" {
		if prevPlain, err := open(prevSealed); err == nil {
			return prevPlain
		}
		return ""
	}
	if strings.Contains(v, "*") {
		if prevPlain, err := open(prevSealed); err == nil && v == channel.MaskID(prevPlain) {
			return prevPlain
		}
	}
	return v
}

// mergePrevSecrets 修改资料时回填未改动的敏感字段（法人证件号、结算账号、经办人身份证号）。
func mergePrevSecrets(next channel.Applyment, prevRaw json.RawMessage) channel.Applyment {
	var prev channel.Applyment
	if json.Unmarshal(prevRaw, &prev) != nil {
		return next
	}
	next.LegalPerson.IDNo = keepSecret(next.LegalPerson.IDNo, prev.LegalPerson.IDNo)
	next.SettlementAccount.AccountNo = keepSecret(next.SettlementAccount.AccountNo, prev.SettlementAccount.AccountNo)
	nextContact := strings.TrimSpace(next.Extra[extraContactIDNo])
	if next.Extra["wx_contact_type"] == "SUPER" {
		if kept := keepSecret(nextContact, prev.Extra[extraContactIDNo]); kept != next.Extra[extraContactIDNo] {
			next.Extra = maps.Clone(next.Extra)
			if next.Extra == nil {
				next.Extra = map[string]string{}
			}
			next.Extra[extraContactIDNo] = kept
		}
	} else if strings.Contains(nextContact, "*") {
		next.Extra = maps.Clone(next.Extra)
		delete(next.Extra, extraContactIDNo)
	}
	return next
}

// openPayload 解封（提交渠道前）。
func openPayload(a channel.Applyment) (channel.Applyment, error) {
	var err error
	if a.LegalPerson.IDNo, err = open(a.LegalPerson.IDNo); err != nil {
		return a, err
	}
	if a.SettlementAccount.AccountNo, err = open(a.SettlementAccount.AccountNo); err != nil {
		return a, err
	}
	return mapExtraSecret(a, open)
}

// applymentProblems 归一校验 + 所选渠道的专属必填项。
func applymentProblems(ifCode string, a channel.Applyment) []string {
	return append(a.Problems(), channel.ChannelProblems(ifCode, a)...)
}

// maskedPayload 对外输出：证件号与账号脱敏，解密失败则整体打码。
func maskedPayload(raw json.RawMessage) json.RawMessage {
	var a channel.Applyment
	if json.Unmarshal(raw, &a) != nil {
		return raw
	}
	if plain, err := open(a.LegalPerson.IDNo); err == nil {
		a.LegalPerson.IDNo = channel.MaskID(plain)
	} else {
		a.LegalPerson.IDNo = "******"
	}
	if plain, err := open(a.SettlementAccount.AccountNo); err == nil {
		a.SettlementAccount.AccountNo = channel.MaskID(plain)
	} else {
		a.SettlementAccount.AccountNo = "******"
	}
	a, err := mapExtraSecret(a, func(v string) (string, error) {
		plain, err := open(v)
		return channel.MaskID(plain), err
	})
	if err != nil {
		a.Extra[extraContactIDNo] = "******"
	}
	out, _ := json.Marshal(a)
	return out
}

func (a ApplymentRow) masked() ApplymentRow {
	a.Payload = maskedPayload(a.Payload)
	return a
}

// ── 图片留存 ─────────────────────────────────────────────────

type mediaRow struct {
	Kind     string `json:"kind"`
	FileID   string `json:"fileId"`
	Filename string `json:"filename"`
	Mime     string `json:"mime"`
	Size     int    `json:"size"`
	MediaID  string `json:"mediaId"`
	Content  []byte `json:"-"`
}

// mediaPlan 一次保存图片要做的事：先在库外把文件取回来并加密（planMedia），再在调用方的事务里落库（applyMediaPlan）。
// 拆成两步，是为了让「状态 CAS 与证照写入」落在同一个事务里：原先先写证照、后做状态 CAS，并发提交时会出现
// 「返回 409，证照却已被替换」，审核中的申请单被偷偷换了证照。事务里也不能一边占着连接、一边去取文件
// （连接池只有几条，几个请求会互相等死），所以取文件必须在开事务之前。
type mediaPlan struct {
	kinds  []string          // images 里的全部 kind；不在其中的留存图片要删掉
	same   map[string]string // kind → file_id：规划时库里已是这张图，不用重新取；落库时再核对一次
	upsert []mediaUpsert
}

type mediaUpsert struct {
	kind, fileID string
	file         fetchedFile
	sealed       []byte
}

// errMediaChanged 规划之后、落库之前，库里的图片被别处改了：这次保存作废，让调用方刷新后重来。
var errMediaChanged = errors.New("图片正被另一处修改")

// planMedia 按 images 拉取每张新图并加密；不写库。同一 file_id 不重复拉取。
func planMedia(ctx context.Context, bearer, applymentID string, images map[string]string) (mediaPlan, error) {
	if len(images) > 12 {
		return mediaPlan{}, fmt.Errorf("images 最多 12 张")
	}
	existing := map[string]string{} // kind → file_id
	rows, err := db.Query(ctx, `SELECT kind, file_id FROM pay_applyment_media WHERE applyment_id=$1`, applymentID)
	if err != nil {
		return mediaPlan{}, err
	}
	for rows.Next() {
		var k, f string
		if rows.Scan(&k, &f) == nil {
			existing[k] = f
		}
	}
	rows.Close()
	p := mediaPlan{same: map[string]string{}}
	for kind, fileID := range images {
		if !channel.IsFileID(fileID) {
			return mediaPlan{}, fmt.Errorf("images.%s 必须是上传返回的文件编号", kind)
		}
		p.kinds = append(p.kinds, kind)
		if existing[kind] == fileID {
			p.same[kind] = fileID
			continue
		}
		f, err := fetchFile(ctx, bearer, fileID)
		if err != nil {
			return mediaPlan{}, fmt.Errorf("images.%s: %w", kind, err)
		}
		// 身份证、营业执照等证件照片与证件号同等敏感：落库加密。
		sealed, err := sealBytes(f.Content)
		if err != nil {
			return mediaPlan{}, err
		}
		p.upsert = append(p.upsert, mediaUpsert{kind: kind, fileID: fileID, file: f, sealed: sealed})
	}
	return p, nil
}

// applyMediaPlan 在 tx 里按规划写库：先核对「不用重新取」的图片没被别处换过，再删掉不再引用的，最后写入新图。
func applyMediaPlan(ctx context.Context, tx pgx.Tx, applymentID string, p mediaPlan) error {
	for kind, fileID := range p.same {
		var cur string
		err := tx.QueryRow(ctx, `SELECT file_id FROM pay_applyment_media WHERE applyment_id=$1 AND kind=$2`, applymentID, kind).Scan(&cur)
		if errors.Is(err, pgx.ErrNoRows) || (err == nil && cur != fileID) {
			return errMediaChanged
		}
		if err != nil {
			return err
		}
	}
	kinds := p.kinds
	if kinds == nil {
		kinds = []string{}
	}
	if _, err := tx.Exec(ctx, `DELETE FROM pay_applyment_media WHERE applyment_id=$1 AND NOT (kind = ANY($2))`, applymentID, kinds); err != nil {
		return err
	}
	for _, u := range p.upsert {
		if _, err := tx.Exec(ctx, `INSERT INTO pay_applyment_media
			(applyment_id, kind, file_id, filename, mime, size, sha256, content, content_sealed)
			VALUES ($1,$2,$3,$4,$5,$6,'',$7,true)
			ON CONFLICT (applyment_id, kind) DO UPDATE SET file_id=$3, filename=$4, mime=$5, size=$6,
				content=$7, content_sealed=true, media_id='', uploaded_at=NULL`,
			applymentID, u.kind, u.fileID, u.file.Filename, u.file.Mime, u.file.Size, u.sealed); err != nil {
			return err
		}
	}
	return nil
}

// storeMedia 新建申请单时用：规划后在自己的事务里落库（新单还没有别人能推动它的状态，不需要和状态 CAS 绑在一起）。
func storeMedia(ctx context.Context, bearer, applymentID string, images map[string]string) error {
	plan, err := planMedia(ctx, bearer, applymentID, images)
	if err != nil {
		return err
	}
	tx, err := db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	if err := applyMediaPlan(ctx, tx, applymentID, plan); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// saveApplymentEdit 改资料的写入：updateSQL（带状态条件的 UPDATE，$1 是申请单号）与证照写入在同一个事务里，
// 状态已被别处推走（没匹配到行）就整体回滚、什么都不写，返回 moved=false。
func saveApplymentEdit(ctx context.Context, applymentID string, plan mediaPlan, updateSQL string, args ...any) (bool, error) {
	tx, err := db.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	tag, err := tx.Exec(ctx, updateSQL, args...)
	if err != nil {
		return false, err
	}
	if tag.RowsAffected() == 0 {
		return false, nil
	}
	if err := applyMediaPlan(ctx, tx, applymentID, plan); err != nil {
		return false, err
	}
	return true, tx.Commit(ctx)
}

func listMedia(ctx context.Context, applymentID string, withContent bool) ([]mediaRow, error) {
	cols := `kind, file_id, filename, mime, size, media_id`
	if withContent {
		cols += `, content, content_sealed`
	}
	rows, err := db.Query(ctx, `SELECT `+cols+` FROM pay_applyment_media WHERE applyment_id=$1 ORDER BY kind`, applymentID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []mediaRow
	for rows.Next() {
		var m mediaRow
		var serr error
		if withContent {
			var sealed bool
			serr = rows.Scan(&m.Kind, &m.FileID, &m.Filename, &m.Mime, &m.Size, &m.MediaID, &m.Content, &sealed)
			if serr == nil && sealed {
				if m.Content, serr = openBytes(m.Content); serr != nil {
					return nil, fmt.Errorf("解密图片 %s: %w", m.Kind, serr)
				}
			}
		} else {
			serr = rows.Scan(&m.Kind, &m.FileID, &m.Filename, &m.Mime, &m.Size, &m.MediaID)
		}
		if serr == nil {
			out = append(out, m)
		}
	}
	return out, rows.Err()
}

// ── 状态流转（CAS） ──────────────────────────────────────────

func casApplyment(ctx context.Context, id string, from []string, to string) (bool, error) {
	tag, err := db.Exec(ctx, `UPDATE pay_applyment SET state=$3, updated_at=now()
		WHERE applyment_id=$1 AND state = ANY($2)`, id, from, to)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() == 1, nil
}

func reviewApplyment(ctx context.Context, id, to, reviewer, reason string) (bool, error) {
	return reviewApplymentAt(ctx, id, to, reviewer, reason, nil)
}

// reviewApplymentAt 与 reviewApplyment 相同；seen 不为空时，还要求申请单自审核员打开以来没有再变过（updated_at 一致）。
// 防止商户趁审核员看页面的时候「撤回 → 改资料 → 重新提交」：状态又回到 reviewing，只比状态发现不了，
// 审核员点通过就批了没看过的内容。
func reviewApplymentAt(ctx context.Context, id, to, reviewer, reason string, seen *time.Time) (bool, error) {
	tag, err := db.Exec(ctx, `UPDATE pay_applyment SET state=$2, reviewer=$3, reject_reason=$4,
		reviewed_at=now(), updated_at=now() WHERE applyment_id=$1 AND state='reviewing'
		AND ($5::timestamptz IS NULL OR updated_at=$5::timestamptz)`, id, to, reviewer, reason, seen)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() == 1, nil
}

func logTransition(id, from, to, note string) {
	log.Printf(`{"event":"applyment","applymentId":%q,"from":%q,"to":%q,"note":%q}`, id, from, to, note)
}

// submitToChannel approved → submitted：上传缺 media_id 的图片，提交申请单。
// 渠道报错时保持 approved 并记录 channel_msg，可重试。
func submitToChannel(ctx context.Context, a ApplymentRow) (ApplymentRow, error) {
	ch, err := channel.Onboarding(a.IfCode)
	if err != nil {
		return a, err
	}
	provider, err := loadChannelParams(ctx, "isv", a.IsvNo, a.IfCode)
	if err != nil {
		return a, fmt.Errorf("服务商 %s 渠道参数未配置", a.IsvNo)
	}
	var payload channel.Applyment
	if err := json.Unmarshal(a.Payload, &payload); err != nil {
		return a, err
	}
	payload, err = openPayload(payload)
	if err != nil {
		return a, fmt.Errorf("解封资料失败: %w", err)
	}
	media, err := listMedia(ctx, a.ApplymentID, true)
	if err != nil {
		return a, err
	}
	mediaIDs := map[string]string{}
	for _, m := range media {
		if m.MediaID == "" {
			id, uerr := ch.UploadMedia(ctx, m.Filename, m.Content, provider)
			if uerr != nil {
				_ = noteSubmitError(ctx, a.ApplymentID, "上传图片 "+m.Kind+": "+uerr.Error())
				return a, uerr
			}
			if _, err := db.Exec(ctx, `UPDATE pay_applyment_media SET media_id=$3, uploaded_at=now()
				WHERE applyment_id=$1 AND kind=$2`, a.ApplymentID, m.Kind, id); err != nil {
				return a, err
			}
			m.MediaID = id
		}
		mediaIDs[m.Kind] = m.MediaID
	}
	res, err := ch.SubmitApplyment(ctx, channel.ApplymentIn{
		BusinessCode: a.BusinessCode, Payload: payload, Media: mediaIDs, Provider: provider,
	})
	if err != nil {
		_ = noteSubmitError(ctx, a.ApplymentID, err.Error())
		return a, err
	}
	tag, err := db.Exec(ctx, `UPDATE pay_applyment SET state='submitted', channel_applyment_id=$2, unexpressed=$3,
		channel_msg='', poll_count=0, next_poll_at=now()+interval '1 minute', updated_at=now()
		WHERE applyment_id=$1 AND state='approved'`, a.ApplymentID, res.ChannelApplymentID, strings.Join(res.Unexpressed, ","))
	if err != nil {
		return a, err
	}
	if tag.RowsAffected() == 1 {
		logTransition(a.ApplymentID, channel.ApplymentApproved, channel.ApplymentSubmitted, res.ChannelApplymentID)
	}
	return findApplyment(ctx, a.ApplymentID)
}

// platformMsgPrefix 标记 channel_msg 里是平台自己产生的错误（提交或轮询渠道失败时适配器的原始报错，可能带服务商侧的细节）。
// 运营台照常显示；商户视图一律不给（portalViewOf）。渠道审核给申请人的说明没有这个前缀。
const platformMsgPrefix = "[平台] "

func noteSubmitError(ctx context.Context, id, msg string) error {
	_, err := db.Exec(ctx, `UPDATE pay_applyment SET channel_msg=$2, updated_at=now() WHERE applyment_id=$1`, id, trunc(platformMsgPrefix+msg, 500))
	return err
}

// syncFromChannel 查一次渠道并按返回推进状态。渠道未知状态只更新轮询计划，不动 state。
func syncFromChannel(ctx context.Context, a ApplymentRow) (ApplymentRow, error) {
	ch, err := channel.Onboarding(a.IfCode)
	if err != nil {
		return a, err
	}
	provider, err := loadChannelParams(ctx, "isv", a.IsvNo, a.IfCode)
	if err != nil {
		return a, fmt.Errorf("服务商 %s 渠道参数未配置", a.IsvNo)
	}
	view, err := ch.QueryApplyment(ctx, a.BusinessCode, provider)
	if err != nil {
		_, _ = db.Exec(ctx, `UPDATE pay_applyment SET channel_msg=$2, poll_count=poll_count+1,
			next_poll_at=now()+$3::interval, updated_at=now() WHERE applyment_id=$1`,
			a.ApplymentID, trunc(platformMsgPrefix+err.Error(), 500), pollBackoff(a.PollCount+1).String())
		return a, err
	}
	return applyChannelView(ctx, a, view)
}

func applyChannelView(ctx context.Context, a ApplymentRow, view channel.ApplymentView) (ApplymentRow, error) {
	to := view.State
	if to == "" || to == a.State {
		// 未变化：只刷新渠道字段与下一次轮询时间。
		_, err := db.Exec(ctx, `UPDATE pay_applyment SET channel_state=$2, channel_msg=$3, sign_url=$4,
			channel_applyment_id=COALESCE(NULLIF($5,''), channel_applyment_id), poll_count=poll_count+1,
			next_poll_at=now()+$6::interval, updated_at=now() WHERE applyment_id=$1`,
			a.ApplymentID, view.RawState, trunc(view.Message, 500), view.SignURL, view.ChannelApplymentID,
			pollBackoff(a.PollCount+1).String())
		if err != nil {
			return a, err
		}
		return findApplyment(ctx, a.ApplymentID)
	}
	nextPoll := any(nil)
	if !channel.IsTerminalApplyment(to) && to != channel.ApplymentRejected {
		nextPoll = time.Now().Add(pollBackoff(0))
	}
	tag, err := db.Exec(ctx, `UPDATE pay_applyment SET state=$3, channel_state=$4, channel_msg=$5, sign_url=$6,
		sub_mchid=COALESCE(NULLIF($7,''), sub_mchid), channel_applyment_id=COALESCE(NULLIF($8,''), channel_applyment_id),
		reject_reason=CASE WHEN $3='rejected' THEN $5 ELSE reject_reason END,
		poll_count=0, next_poll_at=$9, updated_at=now()
		WHERE applyment_id=$1 AND state=$2`,
		a.ApplymentID, a.State, to, view.RawState, trunc(view.Message, 500), view.SignURL, view.SubMchID,
		view.ChannelApplymentID, nextPoll)
	if err != nil {
		return a, err
	}
	if tag.RowsAffected() == 1 {
		logTransition(a.ApplymentID, a.State, to, view.RawState)
		if to == channel.ApplymentFinished && view.SubMchID != "" {
			if err := onApplymentFinished(ctx, a, view.SubMchID); err != nil {
				log.Printf("applyment %s finished but sub_mchid write-back failed: %v", a.ApplymentID, err)
			}
		}
	}
	return findApplyment(ctx, a.ApplymentID)
}

// pollBackoff 1m, 2m, 4m … 封顶 1h。
func pollBackoff(n int) time.Duration {
	d := time.Minute
	for i := 0; i < n && d < time.Hour; i++ {
		d *= 2
	}
	if d > time.Hour {
		d = time.Hour
	}
	return d
}

// onApplymentFinished 把 sub_mchid 并进商户的渠道参数（保留已有键），并确保商户挂到该服务商。
func onApplymentFinished(ctx context.Context, a ApplymentRow, subMchID string) error {
	params, err := loadChannelParams(ctx, "merchant", a.MchNo, a.IfCode)
	if err != nil {
		if !notFound(err) {
			return err
		}
		params = map[string]string{}
	}
	params["sub_mchid"] = subMchID
	sealed, err := mustSealParams(params)
	if err != nil {
		return err
	}
	if _, err := db.Exec(ctx, `INSERT INTO pay_channel_config (owner_type, owner_id, if_code, if_params, tenant_id)
		VALUES ('merchant',$1,$2,$3,$4)
		ON CONFLICT (owner_type, owner_id, if_code) DO UPDATE SET if_params=$3, state='active', updated_at=now()`,
		a.MchNo, a.IfCode, sealed, a.TenantID); err != nil {
		return err
	}
	// 只补服务商归属，不动商户状态：被停用的商户不会因为进件完成而重新启用。
	_, err = db.Exec(ctx, `UPDATE pay_merchant SET isv_no=CASE WHEN isv_no='' THEN $2 ELSE isv_no END,
		updated_at=now() WHERE mch_no=$1`, a.MchNo, a.IsvNo)
	return err
}

// applymentWorker 每分钟轮询渠道未出终态的申请单（渠道不一定推送）。
func applymentWorker(ctx context.Context) {
	everyLeased(ctx, "applyments", 60*time.Second, pollApplyments)
}

func pollApplyments(ctx context.Context) error {
	rows, err := db.Query(ctx, `SELECT `+applymentCols+` FROM pay_applyment
		WHERE state = ANY($1) AND (next_poll_at IS NULL OR next_poll_at <= now())
		ORDER BY next_poll_at NULLS FIRST LIMIT 20`, pollingStates)
	if err != nil {
		return err
	}
	var batch []ApplymentRow
	for rows.Next() {
		if a, serr := scanApplyment(rows); serr == nil {
			batch = append(batch, a)
		}
	}
	rows.Close()
	for _, a := range batch {
		if _, err := syncFromChannel(ctx, a); err != nil {
			log.Printf("applyment %s sync: %v", a.ApplymentID, err)
		}
	}
	return nil
}

// ── 管理接口 ─────────────────────────────────────────────────

type applymentIn struct {
	MchNo   string            `json:"mchNo"`
	IfCode  string            `json:"ifCode"`
	Payload channel.Applyment `json:"payload"`
}

// handleCreateApplyment POST /admin/applyments：operator 建草稿。
func handleCreateApplyment(c *gin.Context) {
	claims, ok := requireRole(c, roleOperator)
	if !ok {
		return
	}
	var in applymentIn
	if c.ShouldBindJSON(&in) != nil || in.MchNo == "" || in.IfCode == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "mchNo、ifCode、payload 必填"})
		return
	}
	ctx := c.Request.Context()
	if _, err := channel.Onboarding(in.IfCode); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	mch, err := loadMerchant(ctx, in.MchNo)
	if notFound(err) {
		c.JSON(http.StatusNotFound, gin.H{"error": "商户不存在"})
		return
	}
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "查询商户失败"})
		return
	}
	if mch.IsvNo == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "商户未挂服务商（isvNo 为空），无法进件"})
		return
	}
	if denyOtherTenant(c, claims, mch.TenantID, "商户") {
		return
	}
	if problems := applymentProblems(in.IfCode, in.Payload); len(problems) > 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "资料不完整", "problems": problems})
		return
	}
	sealed, err := sealPayload(in.Payload)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "密封资料失败"})
		return
	}
	raw, _ := json.Marshal(sealed)
	id := newOrderID("AP")
	if _, err := db.Exec(ctx, `INSERT INTO pay_applyment
		(applyment_id, isv_no, mch_no, if_code, business_code, payload, created_by, edited_by, tenant_id)
		VALUES ($1,$2,$3,$4,$1,$5,$6,$6,$7)`, id, mch.IsvNo, mch.MchNo, in.IfCode, raw, claims.Username, mch.TenantID); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "创建失败"})
		return
	}
	if err := storeMedia(ctx, c.GetHeader("Authorization"), id, in.Payload.Images); err != nil {
		_, _ = db.Exec(ctx, `DELETE FROM pay_applyment WHERE applyment_id=$1`, id)
		c.JSON(http.StatusBadGateway, gin.H{"error": "拉取图片失败: " + err.Error()})
		return
	}
	logTransition(id, "", channel.ApplymentDraft, claims.Username)
	a, _ := findApplyment(ctx, id)
	c.JSON(http.StatusOK, gin.H{"applyment": a.masked()})
}

// handleUpdateApplyment PUT /admin/applyments/:id：draft|rejected（或提交渠道失败、尚无渠道单号的 approved）改资料 → draft。
func handleUpdateApplyment(c *gin.Context) {
	claims, ok := requireRole(c, roleOperator)
	if !ok {
		return
	}
	a, ok := loadApplymentFor(c, claims)
	if !ok {
		return
	}
	canEdit := a.State == channel.ApplymentDraft || a.State == channel.ApplymentRejected ||
		(a.State == channel.ApplymentApproved && a.ChannelApplymentID == "")
	if !canEdit {
		c.JSON(http.StatusConflict, gin.H{"error": "状态 " + a.State + " 不可修改资料"})
		return
	}
	var in struct {
		Payload channel.Applyment `json:"payload"`
	}
	if c.ShouldBindJSON(&in) != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "payload 必填"})
		return
	}
	in.Payload = mergePrevSecrets(in.Payload, a.Payload)
	if problems := applymentProblems(a.IfCode, in.Payload); len(problems) > 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "资料不完整", "problems": problems})
		return
	}
	sealed, err := sealPayload(in.Payload)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "密封资料失败"})
		return
	}
	raw, _ := json.Marshal(sealed)
	ctx := c.Request.Context()
	plan, err := planMedia(ctx, c.GetHeader("Authorization"), a.ApplymentID, in.Payload.Images)
	if err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": "拉取图片失败: " + err.Error()})
		return
	}
	// 状态 CAS 与证照写入同一个事务：状态被别处推走就整体作废，不会出现「409 但证照已被替换」。
	moved, err := saveApplymentEdit(ctx, a.ApplymentID, plan, `UPDATE pay_applyment SET payload=$3, state='draft', reject_reason='', channel_msg='',
		edited_by=$4, updated_at=now() WHERE applyment_id=$1 AND state=$2 AND (state <> 'approved' OR channel_applyment_id = '')`,
		a.ApplymentID, a.State, raw, claims.Username)
	if errors.Is(err, errMediaChanged) {
		c.JSON(http.StatusConflict, gin.H{"error": "图片正被另一处修改，请刷新后再试"})
		return
	}
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "保存失败"})
		return
	}
	if !moved {
		c.JSON(http.StatusConflict, gin.H{"error": "状态已变化，请刷新"})
		return
	}
	logTransition(a.ApplymentID, a.State, channel.ApplymentDraft, "payload updated by "+claims.Username)
	a, _ = findApplyment(ctx, a.ApplymentID)
	c.JSON(http.StatusOK, gin.H{"applyment": a.masked()})
}

// handleSubmitReview POST /admin/applyments/:id/submit-review：draft → reviewing。
func handleSubmitReview(c *gin.Context) {
	claims, ok := requireRole(c, roleOperator)
	if !ok {
		return
	}
	a, ok := loadApplymentFor(c, claims)
	if !ok {
		return
	}
	moved, err := casApplyment(c.Request.Context(), a.ApplymentID, []string{channel.ApplymentDraft}, channel.ApplymentReviewing)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "更新失败"})
		return
	}
	if !moved {
		c.JSON(http.StatusConflict, gin.H{"error": "只有草稿可提交审核（当前 " + a.State + "）"})
		return
	}
	logTransition(a.ApplymentID, channel.ApplymentDraft, channel.ApplymentReviewing, claims.Username)
	a, _ = findApplyment(c.Request.Context(), a.ApplymentID)
	c.JSON(http.StatusOK, gin.H{"applyment": a.masked()})
}

// handleApproveApplyment POST /admin/applyments/:id/approve：reviewer；通过后立刻尝试提交渠道。
func handleApproveApplyment(c *gin.Context) {
	claims, ok := requireRole(c, roleReviewer)
	if !ok {
		return
	}
	a, ok := loadApplymentFor(c, claims)
	if !ok {
		return
	}
	// 双人复核：录入或改过资料的人不能自己审核通过（同时持有 operator 与 reviewer 也不行）。
	if !isPlatformAdmin(claims) && (a.CreatedBy == claims.Username || a.EditedBy == claims.Username) {
		c.JSON(http.StatusForbidden, gin.H{"error": "不能审核自己录入或修改的进件资料"})
		return
	}
	// 微信费率与批准绑定同一资料版本；商户自助单也必须带版本令牌。
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 4<<10)
	var in struct {
		UpdatedAt  string               `json:"updatedAt"`
		RateReview *applymentRateReview `json:"rateReview"`
	}
	if err := c.ShouldBindJSON(&in); err != nil && !(errors.Is(err, io.EOF) && a.IfCode != "wxpay_partner" && a.Source != applymentSourceMerchant) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "审核参数格式错误，请重新确认费率后提交"})
		return
	}
	var seen *time.Time
	if in.UpdatedAt != "" {
		t, perr := time.Parse(time.RFC3339Nano, in.UpdatedAt)
		if perr != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "updatedAt 格式不对"})
			return
		}
		seen = &t
	}
	if seen == nil && (a.Source == applymentSourceMerchant || a.IfCode == "wxpay_partner") {
		c.JSON(http.StatusBadRequest, gin.H{"error": "申请单需要带上你打开时看到的 updatedAt，请刷新页面后再通过"})
		return
	}
	ctx := c.Request.Context()
	var moved bool
	var err error
	if a.IfCode == "wxpay_partner" {
		payload, rateErr := reviewedRatePayload(a, in.RateReview)
		if rateErr != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": rateErr.Error()})
			return
		}
		moved, err = approveWithRateReview(ctx, a, claims.Username, *seen, payload)
	} else {
		moved, err = reviewApplymentAt(ctx, a.ApplymentID, channel.ApplymentApproved, claims.Username, "", seen)
	}
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "更新失败"})
		return
	}
	if !moved {
		if a.State == channel.ApplymentReviewing {
			c.JSON(http.StatusConflict, gin.H{"error": "这份资料在你打开之后被改过或状态变了，请刷新后重新核对再通过"})
		} else {
			c.JSON(http.StatusConflict, gin.H{"error": "只有审核中的申请可通过（当前 " + a.State + "）"})
		}
		return
	}
	logTransition(a.ApplymentID, channel.ApplymentReviewing, channel.ApplymentApproved, claims.Username)
	a, _ = findApplyment(ctx, a.ApplymentID)
	a, serr := submitToChannel(ctx, a)
	if serr != nil {
		a, _ = findApplyment(ctx, a.ApplymentID)
		c.JSON(http.StatusOK, gin.H{"applyment": a.masked(), "channelError": serr.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"applyment": a.masked()})
}

// handleRejectApplyment POST /admin/applyments/:id/reject {reason}：reviewer；reviewing → rejected。
func handleRejectApplyment(c *gin.Context) {
	claims, ok := requireRole(c, roleReviewer)
	if !ok {
		return
	}
	a, ok := loadApplymentFor(c, claims)
	if !ok {
		return
	}
	var in struct {
		Reason string `json:"reason"`
	}
	if c.ShouldBindJSON(&in) != nil || strings.TrimSpace(in.Reason) == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "reason 必填"})
		return
	}
	moved, err := reviewApplyment(c.Request.Context(), a.ApplymentID, channel.ApplymentRejected, claims.Username, in.Reason)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "更新失败"})
		return
	}
	if !moved {
		c.JSON(http.StatusConflict, gin.H{"error": "只有审核中的申请可驳回（当前 " + a.State + "）"})
		return
	}
	logTransition(a.ApplymentID, channel.ApplymentReviewing, channel.ApplymentRejected, in.Reason)
	a, _ = findApplyment(c.Request.Context(), a.ApplymentID)
	c.JSON(http.StatusOK, gin.H{"applyment": a.masked()})
}

// handleSubmitApplyment POST /admin/applyments/:id/submit：approved 状态重试提交渠道。
func handleSubmitApplyment(c *gin.Context) {
	claims, ok := requireRole(c, roleOperator)
	if !ok {
		return
	}
	a, ok := loadApplymentFor(c, claims)
	if !ok {
		return
	}
	if a.State != channel.ApplymentApproved {
		c.JSON(http.StatusConflict, gin.H{"error": "只有已通过审核的申请可提交渠道（当前 " + a.State + "）"})
		return
	}
	a, err := submitToChannel(c.Request.Context(), a)
	if err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"applyment": a.masked()})
}

// handleSyncApplyment POST /admin/applyments/:id/sync：立即查一次渠道。
func handleSyncApplyment(c *gin.Context) {
	claims, ok := requireRole(c, roleOperator)
	if !ok {
		return
	}
	a, ok := loadApplymentFor(c, claims)
	if !ok {
		return
	}
	if a.ChannelApplymentID == "" && a.State != channel.ApplymentSubmitted {
		c.JSON(http.StatusConflict, gin.H{"error": "尚未提交渠道"})
		return
	}
	a, err := syncFromChannel(c.Request.Context(), a)
	if err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"applyment": a.masked()})
}

// handleCancelApplyment POST /admin/applyments/:id/cancel：提交渠道前可取消（渠道侧无撤回接口）。
func handleCancelApplyment(c *gin.Context) {
	claims, ok := requireRole(c, roleOperator)
	if !ok {
		return
	}
	a, ok := loadApplymentFor(c, claims)
	if !ok {
		return
	}
	moved, err := casApplyment(c.Request.Context(), a.ApplymentID,
		[]string{channel.ApplymentDraft, channel.ApplymentReviewing, channel.ApplymentApproved, channel.ApplymentRejected},
		channel.ApplymentCanceled)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "更新失败"})
		return
	}
	if !moved {
		c.JSON(http.StatusConflict, gin.H{"error": "状态 " + a.State + " 不可取消"})
		return
	}
	logTransition(a.ApplymentID, a.State, channel.ApplymentCanceled, claims.Username)
	a, _ = findApplyment(c.Request.Context(), a.ApplymentID)
	c.JSON(http.StatusOK, gin.H{"applyment": a.masked()})
}

// handleListApplyments GET /admin/applyments?state=&mchNo=
func handleListApplyments(c *gin.Context) {
	claims, ok := requireRole(c, roleOperator)
	if !ok {
		return
	}
	scope, args := tenantScope(claims)
	sql := `SELECT ` + applymentCols + ` FROM pay_applyment WHERE ` + scope
	if s := c.Query("state"); s != "" {
		args = append(args, s)
		sql += fmt.Sprintf(` AND state=$%d`, len(args))
	}
	if m := c.Query("mchNo"); m != "" {
		args = append(args, m)
		sql += fmt.Sprintf(` AND mch_no=$%d`, len(args))
	}
	sql += ` ORDER BY created_at DESC LIMIT 200`
	rows, err := db.Query(c.Request.Context(), sql, args...)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "查询失败"})
		return
	}
	defer rows.Close()
	items := []ApplymentRow{}
	for rows.Next() {
		if a, serr := scanApplyment(rows); serr == nil {
			items = append(items, a.masked())
		}
	}
	c.JSON(http.StatusOK, gin.H{"items": items})
}

// handleGetApplyment GET /admin/applyments/:id：详情 + 图片清单（不含字节）。
func handleGetApplyment(c *gin.Context) {
	claims, ok := requireRole(c, roleOperator)
	if !ok {
		return
	}
	a, ok := loadApplymentFor(c, claims)
	if !ok {
		return
	}
	media, _ := listMedia(c.Request.Context(), a.ApplymentID, false)
	if media == nil {
		media = []mediaRow{}
	}
	c.JSON(http.StatusOK, gin.H{"applyment": a.masked(), "media": media})
}

// loadApplymentFor 取路径参数指向的申请单并做租户隔离；失败已写响应。
func loadApplymentFor(c *gin.Context, claims *Claims) (ApplymentRow, bool) {
	a, err := findApplyment(c.Request.Context(), c.Param("id"))
	if errors.Is(err, pgx.ErrNoRows) {
		c.JSON(http.StatusNotFound, gin.H{"error": "申请单不存在"})
		return a, false
	}
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "查询失败"})
		return a, false
	}
	if denyOtherTenant(c, claims, a.TenantID, "申请单") {
		return a, false
	}
	return a, true
}

// handleApplymentUploadURL POST /admin/applyments/upload-url {filename, mime, size}：
// 转发给 svc-file，返回 {fileId, uploadUrl}；浏览器随后把文件 PUT 到 uploadUrl。
func handleApplymentUploadURL(c *gin.Context) {
	if _, ok := requireRole(c, roleOperator); !ok {
		return
	}
	proxyApplymentUpload(c)
}

// proxyApplymentUpload 控制台与商户中心共用：用调用者自己的 token 向 svc-file 申请上传链接（文件归属调用者）。
func proxyApplymentUpload(c *gin.Context) {
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 8<<10) // 只有文件名、类型、大小，不需要更大
	var in struct {
		Filename string `json:"filename"`
		Mime     string `json:"mime"`
		Size     int64  `json:"size"`
	}
	if c.ShouldBindJSON(&in) != nil || in.Filename == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "filename 必填"})
		return
	}
	if in.Size > maxMediaBytes {
		c.JSON(http.StatusBadRequest, gin.H{"error": "图片不能超过 2MB"})
		return
	}
	body, _ := json.Marshal(map[string]any{"filename": in.Filename, "mime": in.Mime, "size": in.Size, "visibility": "private"})
	code, raw, err := proxyUploadURL(c.Request.Context(), c.GetHeader("Authorization"), body)
	if err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": "svc-file 不可用: " + err.Error()})
		return
	}
	c.Data(code, "application/json", raw)
}

func writeSafeImage(c *gin.Context, declaredMime string, data []byte) {
	c.Header("X-Content-Type-Options", "nosniff")
	c.Header("Cache-Control", "private, no-store")
	c.Header("Content-Security-Policy", "default-src 'none'; img-src 'self' data:; style-src 'unsafe-inline'")
	ct := http.DetectContentType(data)
	if ct != "image/jpeg" && ct != "image/png" {
		if declaredMime == "image/jpeg" || declaredMime == "image/png" {
			ct = declaredMime
		} else {
			ct = "application/octet-stream"
			c.Header("Content-Disposition", "attachment")
		}
	}
	c.Data(http.StatusOK, ct, data)
}

// handleGetApplymentMedia GET /admin/applyments/:id/media/:kind：回显已落库（自动解封）的证照原图。
func handleGetApplymentMedia(c *gin.Context) {
	claims, ok := requireRole(c, roleOperator)
	if !ok {
		return
	}
	a, ok := loadApplymentFor(c, claims)
	if !ok {
		return
	}
	writeApplymentMedia(c, a.ApplymentID)
}

// writeApplymentMedia 回显申请单里已落库的证照原图（自动解封）。调用方已确认调用者有权看这张申请单。
func writeApplymentMedia(c *gin.Context, applymentID string) {
	var mime string
	var content []byte
	var sealed bool
	err := db.QueryRow(c.Request.Context(),
		`SELECT mime, content, content_sealed FROM pay_applyment_media WHERE applyment_id=$1 AND kind=$2`,
		applymentID, c.Param("kind")).Scan(&mime, &content, &sealed)
	if errors.Is(err, pgx.ErrNoRows) {
		c.JSON(http.StatusNotFound, gin.H{"error": "图片不存在"})
		return
	}
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "读取图片失败"})
		return
	}
	if sealed {
		if content, err = openBytes(content); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "解密图片失败"})
			return
		}
	}
	writeSafeImage(c, mime, content)
}

// handleGetApplymentFile GET /admin/applyment-files/:fileId：草稿保存前按操作员自身身份从 svc-file 预览图片。
func handleGetApplymentFile(c *gin.Context) {
	if _, ok := requireRole(c, roleOperator); !ok {
		return
	}
	previewUploadedFile(c)
}

// previewUploadedFile 保存前预览刚上传的图片：用调用者自己的 token 从 svc-file 取，归属判定在 svc-file。
func previewUploadedFile(c *gin.Context) {
	fileID := c.Param("fileId")
	if !channel.IsFileID(fileID) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "无效的文件编号"})
		return
	}
	f, err := fetchFile(c.Request.Context(), c.GetHeader("Authorization"), fileID)
	if err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": "读取上传文件失败: " + err.Error()})
		return
	}
	writeSafeImage(c, f.Mime, f.Content)
}

func registerApplymentRoutes(g *gin.RouterGroup) {
	g.POST("/applyments/upload-url", handleApplymentUploadURL)
	g.GET("/applyment-files/:fileId", handleGetApplymentFile)
	g.POST("/applyments", handleCreateApplyment)
	g.GET("/applyments", handleListApplyments)
	g.GET("/applyments/:id", handleGetApplyment)
	g.GET("/applyments/:id/media/:kind", handleGetApplymentMedia)
	g.PUT("/applyments/:id", handleUpdateApplyment)
	g.POST("/applyments/:id/submit-review", handleSubmitReview)
	g.POST("/applyments/:id/approve", handleApproveApplyment)
	g.POST("/applyments/:id/reject", handleRejectApplyment)
	g.POST("/applyments/:id/submit", handleSubmitApplyment)
	g.POST("/applyments/:id/sync", handleSyncApplyment)
	g.POST("/applyments/:id/cancel", handleCancelApplyment)
}
