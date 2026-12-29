package main

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"time"
	_ "time/tzdata" // Embed IANA timezone DB so Asia/Shanghai etc. work in minimal Alpine/scratch containers.
	"unicode/utf8"

	"github.com/platfarmai/sdk/go/pform"
	"github.com/robfig/cron/v3"
)

const (
	defaultChannelName   = "default"
	defaultPriority      = 50
	minPriority          = 0
	maxPriority          = 100
	defaultTimeoutSec    = 15
	minTimeoutSec        = 1
	maxTimeoutSec        = 300
	defaultMaxAttempts   = 5
	maxAllowedAttempts   = 20
	defaultBaseBackoff   = 60
	maxBackoffDuration   = 24 * time.Hour
	maxDelaySeconds      = 365 * 86400
	defaultChannelMaxCon = 8
	maxChannelMaxCon     = 256
)

var channelNameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,47}$`)

// Job 对应 jobs 异步任务队列表（pform GORM 模型）。
// 注意：Priority 不加 GORM default:50 标签，避免显式传入 0 优先级被 GORM 零值回填为 50。
type Job struct {
	ID                 int64      `gorm:"column:id;primaryKey;autoIncrement" json:"id"`
	Type               string     `gorm:"column:type;not null" json:"type"`
	Channel            string     `gorm:"column:channel;not null;default:'default'" json:"channel"`
	Priority           int        `gorm:"column:priority;not null" json:"priority"`
	Payload            string     `gorm:"column:payload;not null;default:''" json:"payload"`
	Webhook            string     `gorm:"column:webhook;not null" json:"webhook"`
	Status             string     `gorm:"column:status;not null;default:'pending'" json:"status"`
	Attempts           int        `gorm:"column:attempts;not null;default:0" json:"attempts"`
	MaxAttempts        int        `gorm:"column:max_attempts;not null;default:5" json:"maxAttempts"`
	RunAt              time.Time  `gorm:"column:run_at;not null" json:"-"`
	LastError          string     `gorm:"column:last_error;not null;default:''" json:"lastError"`
	CreatedBy          string     `gorm:"column:created_by;not null;default:''" json:"createdBy"`
	TenantID           int        `gorm:"column:tenant_id;not null;default:0" json:"-"`
	DedupeKey          string     `gorm:"column:dedupe_key;not null;default:''" json:"dedupeKey"`
	ConcurrencyKey     string     `gorm:"column:concurrency_key;not null;default:''" json:"concurrencyKey"`
	TimeoutSec         int        `gorm:"column:timeout_sec;not null;default:15" json:"timeoutSec"`
	BackoffStrategy    string     `gorm:"column:backoff_strategy;not null;default:'exponential'" json:"backoffStrategy"`
	BaseBackoffSec     int        `gorm:"column:base_backoff_sec;not null;default:60" json:"baseBackoffSec"`
	LeaseOwner         string     `gorm:"column:lease_owner;not null;default:''" json:"leaseOwner"`
	LeaseToken         string     `gorm:"column:lease_token;not null;default:''" json:"-"`
	LeaseUntil         *time.Time `gorm:"column:lease_until" json:"-"`
	StartedAt          *time.Time `gorm:"column:started_at" json:"-"`
	Preemptible        bool       `gorm:"column:preemptible;not null;default:false" json:"preemptible"`
	PreemptRequestedAt *time.Time `gorm:"column:preempt_requested_at" json:"-"`
	CallbackMode       bool       `gorm:"column:callback_mode;not null;default:false" json:"callbackMode"`
	HeadersJSON        string     `gorm:"column:headers_json;not null;default:'{}'" json:"-"`
	ScheduleID         int64      `gorm:"column:schedule_id;not null;default:0" json:"scheduleId"`
	ActiveRunID        int64      `gorm:"column:active_run_id;not null;default:0" json:"-"`
	CreatedAt          time.Time  `gorm:"column:created_at;autoCreateTime" json:"-"`
	DoneAt             *time.Time `gorm:"column:done_at" json:"-"`
}

func (Job) TableName() string {
	return pform.TableName("jobs")
}

// Schedule 对应 schedules 定时调度计划表（pform GORM 模型）。
type Schedule struct {
	ID              int64      `gorm:"column:id;primaryKey;autoIncrement" json:"id"`
	Name            string     `gorm:"column:name;not null;uniqueIndex" json:"name"`
	Cron            string     `gorm:"column:cron;not null" json:"cron"`
	Type            string     `gorm:"column:type;not null" json:"type"`
	Channel         string     `gorm:"column:channel;not null;default:'default'" json:"channel"`
	Priority        int        `gorm:"column:priority;not null" json:"priority"`
	Timezone        string     `gorm:"column:timezone;not null;default:'UTC'" json:"timezone"`
	MisfirePolicy   string     `gorm:"column:misfire_policy;not null;default:'fire_once'" json:"misfirePolicy"`
	OverlapPolicy   string     `gorm:"column:overlap_policy;not null;default:'skip'" json:"overlapPolicy"`
	MaxAttempts     int        `gorm:"column:max_attempts;not null;default:5" json:"maxAttempts"`
	TimeoutSec      int        `gorm:"column:timeout_sec;not null;default:15" json:"timeoutSec"`
	BackoffStrategy string     `gorm:"column:backoff_strategy;not null;default:'exponential'" json:"backoffStrategy"`
	BaseBackoffSec  int        `gorm:"column:base_backoff_sec;not null;default:60" json:"baseBackoffSec"`
	Payload         string     `gorm:"column:payload;not null;default:''" json:"payload"`
	Webhook         string     `gorm:"column:webhook;not null" json:"webhook"`
	Enabled         bool       `gorm:"column:enabled;not null;default:true" json:"enabled"`
	LastRunAt       *time.Time `gorm:"column:last_run_at" json:"-"`
	NextRunAt       *time.Time `gorm:"column:next_run_at" json:"-"`
	PausedUntil     *time.Time `gorm:"column:paused_until" json:"-"`
	TenantID        int        `gorm:"column:tenant_id;not null;default:0" json:"-"`
	CreatedAt       time.Time  `gorm:"column:created_at;autoCreateTime" json:"-"`
}

func (Schedule) TableName() string {
	return pform.TableName("schedules")
}

// JobChannel 对应 job_channels 多频道隔离与并发限流配置表。
type JobChannel struct {
	Name               string    `gorm:"column:name;primaryKey" json:"name"`
	Description        string    `gorm:"column:description;not null;default:''" json:"description"`
	MaxConcurrency     int       `gorm:"column:max_concurrency;not null;default:8" json:"maxConcurrency"`
	RateLimitPerMin    int       `gorm:"column:rate_limit_per_min;not null;default:0" json:"rateLimitPerMin"`
	DefaultTimeoutSec  int       `gorm:"column:default_timeout_sec;not null;default:15" json:"defaultTimeoutSec"`
	DefaultMaxAttempts int       `gorm:"column:default_max_attempts;not null;default:5" json:"defaultMaxAttempts"`
	BackoffStrategy    string    `gorm:"column:backoff_strategy;not null;default:'exponential'" json:"backoffStrategy"`
	BaseBackoffSec     int       `gorm:"column:base_backoff_sec;not null;default:60" json:"baseBackoffSec"`
	Paused             bool      `gorm:"column:paused;not null;default:false" json:"paused"`
	TenantID           int       `gorm:"column:tenant_id;not null;default:0" json:"tenantId"`
	CreatedAt          time.Time `gorm:"column:created_at;autoCreateTime" json:"-"`
	UpdatedAt          time.Time `gorm:"column:updated_at;autoUpdateTime" json:"-"`
}

func (JobChannel) TableName() string {
	return pform.TableName("job_channels")
}

// JobRun 记录单条任务每次尝试的执行历史与可观测信息。
type JobRun struct {
	ID              int64      `gorm:"column:id;primaryKey;autoIncrement" json:"id"`
	JobID           int64      `gorm:"column:job_id;not null" json:"jobId"`
	TenantID        int        `gorm:"column:tenant_id;not null;default:0" json:"tenantId"`
	Channel         string     `gorm:"column:channel;not null;default:'default'" json:"channel"`
	Attempt         int        `gorm:"column:attempt;not null;default:1" json:"attempt"`
	WorkerID        string     `gorm:"column:worker_id;not null;default:''" json:"workerId"`
	Status          string     `gorm:"column:status;not null;default:'running'" json:"status"`
	HTTPStatus      int        `gorm:"column:http_status;not null;default:0" json:"httpStatus"`
	DurationMs      int64      `gorm:"column:duration_ms;not null;default:0" json:"durationMs"`
	ResponseSnippet string     `gorm:"column:response_snippet;not null;default:''" json:"responseSnippet"`
	Error           string     `gorm:"column:error;not null;default:''" json:"error"`
	StartedAt       time.Time  `gorm:"column:started_at;autoCreateTime" json:"-"`
	FinishedAt      *time.Time `gorm:"column:finished_at" json:"-"`
}

func (JobRun) TableName() string {
	return pform.TableName("job_runs")
}

// WorkerNode 记录多容器 Worker 实例的在线状态与心跳。
type WorkerNode struct {
	WorkerID        string    `gorm:"column:worker_id;primaryKey" json:"workerId"`
	Hostname        string    `gorm:"column:hostname;not null;default:''" json:"hostname"`
	Channels        string    `gorm:"column:channels;not null;default:'*'" json:"channels"`
	MaxWorkers      int       `gorm:"column:max_workers;not null;default:8" json:"maxWorkers"`
	ActiveJobs      int       `gorm:"column:active_jobs;not null;default:0" json:"activeJobs"`
	Status          string    `gorm:"column:status;not null;default:'online'" json:"status"`
	LastHeartbeatAt time.Time `gorm:"column:last_heartbeat_at;not null" json:"-"`
	StartedAt       time.Time `gorm:"column:started_at;not null" json:"-"`
}

func (WorkerNode) TableName() string {
	return pform.TableName("worker_nodes")
}

// ── DTOs ─────────────────────────────────────────────────────

type jobDetailDTO struct {
	ID                 int64  `json:"id"`
	Type               string `json:"type"`
	Channel            string `json:"channel"`
	Priority           int    `json:"priority"`
	Payload            string `json:"payload"`
	Webhook            string `json:"webhook"`
	Status             string `json:"status"`
	Attempts           int    `json:"attempts"`
	MaxAttempts        int    `json:"maxAttempts"`
	RunAt              string `json:"runAt"`
	LastError          string `json:"lastError"`
	CreatedBy          string `json:"createdBy"`
	TenantID           int    `json:"tenantId"`
	DedupeKey          string `json:"dedupeKey,omitempty"`
	ConcurrencyKey     string `json:"concurrencyKey,omitempty"`
	TimeoutSec         int    `json:"timeoutSec"`
	BackoffStrategy    string `json:"backoffStrategy"`
	BaseBackoffSec     int    `json:"baseBackoffSec"`
	LeaseOwner         string `json:"leaseOwner,omitempty"`
	LeaseUntil         string `json:"leaseUntil,omitempty"`
	StartedAt          string `json:"startedAt,omitempty"`
	DoneAt             string `json:"doneAt,omitempty"`
	Preemptible        bool   `json:"preemptible"`
	PreemptRequestedAt string `json:"preemptRequestedAt,omitempty"`
	CallbackMode       bool   `json:"callbackMode"`
	ScheduleID         int64  `json:"scheduleId,omitempty"`
	CreatedAt          string `json:"createdAt"`
}

type jobListRowDTO struct {
	ID             int64  `json:"id"`
	Type           string `json:"type"`
	Channel        string `json:"channel"`
	Priority       int    `json:"priority"`
	Webhook        string `json:"webhook"`
	Status         string `json:"status"`
	Attempts       int    `json:"attempts"`
	MaxAttempts    int    `json:"maxAttempts"`
	TimeoutSec     int    `json:"timeoutSec"`
	DedupeKey      string `json:"dedupeKey,omitempty"`
	ConcurrencyKey string `json:"concurrencyKey,omitempty"`
	LeaseOwner     string `json:"leaseOwner,omitempty"`
	Preemptible    bool   `json:"preemptible"`
	CallbackMode   bool   `json:"callbackMode"`
	LastError      string `json:"lastError"`
	CreatedBy      string `json:"createdBy"`
	RunAt          string `json:"runAt"`
	CreatedAt      string `json:"createdAt"`
}

type scheduleRowDTO struct {
	ID              int64  `json:"id"`
	Name            string `json:"name"`
	Cron            string `json:"cron"`
	Type            string `json:"type"`
	Channel         string `json:"channel"`
	Priority        int    `json:"priority"`
	Timezone        string `json:"timezone"`
	MisfirePolicy   string `json:"misfirePolicy"`
	OverlapPolicy   string `json:"overlapPolicy"`
	MaxAttempts     int    `json:"maxAttempts"`
	TimeoutSec      int    `json:"timeoutSec"`
	BackoffStrategy string `json:"backoffStrategy"`
	BaseBackoffSec  int    `json:"baseBackoffSec"`
	Payload         string `json:"payload"`
	Webhook         string `json:"webhook"`
	Enabled         bool   `json:"enabled"`
	LastRunAt       string `json:"lastRunAt"`
	NextRunAt       string `json:"nextRunAt"`
	PausedUntil     string `json:"pausedUntil,omitempty"`
	CreatedAt       string `json:"createdAt"`
}

type channelRowDTO struct {
	Name               string `json:"name"`
	Description        string `json:"description"`
	MaxConcurrency     int    `json:"maxConcurrency"`
	RateLimitPerMin    int    `json:"rateLimitPerMin"`
	DefaultTimeoutSec  int    `json:"defaultTimeoutSec"`
	DefaultMaxAttempts int    `json:"defaultMaxAttempts"`
	BackoffStrategy    string `json:"backoffStrategy"`
	BaseBackoffSec     int    `json:"baseBackoffSec"`
	Paused             bool   `json:"paused"`
	TenantID           int    `json:"tenantId"`
	PendingCount       int64  `json:"pendingCount"`
	RunningCount       int64  `json:"runningCount"`
	DeadCount          int64  `json:"deadCount"`
	UpdatedAt          string `json:"updatedAt"`
}

type jobRunDTO struct {
	ID              int64  `json:"id"`
	JobID           int64  `json:"jobId"`
	Channel         string `json:"channel"`
	Attempt         int    `json:"attempt"`
	WorkerID        string `json:"workerId"`
	Status          string `json:"status"`
	HTTPStatus      int    `json:"httpStatus"`
	DurationMs      int64  `json:"durationMs"`
	ResponseSnippet string `json:"responseSnippet"`
	Error           string `json:"error"`
	StartedAt       string `json:"startedAt"`
	FinishedAt      string `json:"finishedAt"`
}

type workerNodeDTO struct {
	WorkerID        string `json:"workerId"`
	Hostname        string `json:"hostname"`
	Channels        string `json:"channels"`
	MaxWorkers      int    `json:"maxWorkers"`
	ActiveJobs      int    `json:"activeJobs"`
	Status          string `json:"status"`
	Online          bool   `json:"online"`
	LastHeartbeatAt string `json:"lastHeartbeatAt"`
	StartedAt       string `json:"startedAt"`
}

func formatTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

func formatTimePtr(t *time.Time) string {
	if t == nil || t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

func (j Job) effectiveChannel() string {
	if ch := strings.TrimSpace(j.Channel); ch != "" {
		return ch
	}
	return defaultChannelName
}

func (j Job) toDetailDTO() jobDetailDTO {
	return jobDetailDTO{
		ID:                 j.ID,
		Type:               j.Type,
		Channel:            j.effectiveChannel(),
		Priority:           j.Priority,
		Payload:            j.Payload,
		Webhook:            j.Webhook,
		Status:             j.Status,
		Attempts:           j.Attempts,
		MaxAttempts:        j.MaxAttempts,
		RunAt:              formatTime(j.RunAt),
		LastError:          j.LastError,
		CreatedBy:          j.CreatedBy,
		TenantID:           j.TenantID,
		DedupeKey:          j.DedupeKey,
		ConcurrencyKey:     j.ConcurrencyKey,
		TimeoutSec:         j.TimeoutSec,
		BackoffStrategy:    j.BackoffStrategy,
		BaseBackoffSec:     j.BaseBackoffSec,
		LeaseOwner:         j.LeaseOwner,
		LeaseUntil:         formatTimePtr(j.LeaseUntil),
		StartedAt:          formatTimePtr(j.StartedAt),
		DoneAt:             formatTimePtr(j.DoneAt),
		Preemptible:        j.Preemptible,
		PreemptRequestedAt: formatTimePtr(j.PreemptRequestedAt),
		CallbackMode:       j.CallbackMode,
		ScheduleID:         j.ScheduleID,
		CreatedAt:          formatTime(j.CreatedAt),
	}
}

func (j Job) toListRowDTO() jobListRowDTO {
	return jobListRowDTO{
		ID:             j.ID,
		Type:           j.Type,
		Channel:        j.effectiveChannel(),
		Priority:       j.Priority,
		Webhook:        j.Webhook,
		Status:         j.Status,
		Attempts:       j.Attempts,
		MaxAttempts:    j.MaxAttempts,
		TimeoutSec:     j.TimeoutSec,
		DedupeKey:      j.DedupeKey,
		ConcurrencyKey: j.ConcurrencyKey,
		LeaseOwner:     j.LeaseOwner,
		Preemptible:    j.Preemptible,
		CallbackMode:   j.CallbackMode,
		LastError:      j.LastError,
		CreatedBy:      j.CreatedBy,
		RunAt:          formatTime(j.RunAt),
		CreatedAt:      formatTime(j.CreatedAt),
	}
}

func (s Schedule) toRowDTO() scheduleRowDTO {
	nextStr := formatTimePtr(s.NextRunAt)
	if nextStr == "" && s.Enabled {
		if nr, err := computeScheduleNextRun(s.Cron, s.Timezone, s.CreatedAt, s.LastRunAt); err == nil {
			nextStr = formatTime(nr)
		}
	}
	ch := strings.TrimSpace(s.Channel)
	if ch == "" {
		ch = defaultChannelName
	}
	tz := strings.TrimSpace(s.Timezone)
	if tz == "" {
		tz = "UTC"
	}
	mf := strings.TrimSpace(s.MisfirePolicy)
	if mf == "" {
		mf = "fire_once"
	}
	ov := strings.TrimSpace(s.OverlapPolicy)
	if ov == "" {
		ov = "skip"
	}
	bs := strings.TrimSpace(s.BackoffStrategy)
	if bs == "" {
		bs = "exponential"
	}
	return scheduleRowDTO{
		ID:              s.ID,
		Name:            s.Name,
		Cron:            s.Cron,
		Type:            s.Type,
		Channel:         ch,
		Priority:        s.Priority,
		Timezone:        tz,
		MisfirePolicy:   mf,
		OverlapPolicy:   ov,
		MaxAttempts:     s.MaxAttempts,
		TimeoutSec:      s.TimeoutSec,
		BackoffStrategy: bs,
		BaseBackoffSec:  s.BaseBackoffSec,
		Payload:         s.Payload,
		Webhook:         s.Webhook,
		Enabled:         s.Enabled,
		LastRunAt:       formatTimePtr(s.LastRunAt),
		NextRunAt:       nextStr,
		PausedUntil:     formatTimePtr(s.PausedUntil),
		CreatedAt:       formatTime(s.CreatedAt),
	}
}

func (r JobRun) toDTO() jobRunDTO {
	return jobRunDTO{
		ID:              r.ID,
		JobID:           r.JobID,
		Channel:         r.Channel,
		Attempt:         r.Attempt,
		WorkerID:        r.WorkerID,
		Status:          r.Status,
		HTTPStatus:      r.HTTPStatus,
		DurationMs:      r.DurationMs,
		ResponseSnippet: r.ResponseSnippet,
		Error:           r.Error,
		StartedAt:       formatTime(r.StartedAt),
		FinishedAt:      formatTimePtr(r.FinishedAt),
	}
}

func (w WorkerNode) toDTO(now time.Time) workerNodeDTO {
	online := w.Status == "online" && now.Sub(w.LastHeartbeatAt) <= 45*time.Second
	return workerNodeDTO{
		WorkerID:        w.WorkerID,
		Hostname:        w.Hostname,
		Channels:        w.Channels,
		MaxWorkers:      w.MaxWorkers,
		ActiveJobs:      w.ActiveJobs,
		Status:          w.Status,
		Online:          online,
		LastHeartbeatAt: formatTime(w.LastHeartbeatAt),
		StartedAt:       formatTime(w.StartedAt),
	}
}

// ── Validation & Helpers ─────────────────────────────────────

func normalizeChannelName(raw string) (string, error) {
	ch := strings.ToLower(strings.TrimSpace(raw))
	if ch == "" {
		return defaultChannelName, nil
	}
	if !channelNameRe.MatchString(ch) {
		return "", fmt.Errorf("channel must match [a-z0-9][a-z0-9_-]{0,47}")
	}
	return ch, nil
}

func normalizePriority(p *int, fallback int) (int, error) {
	if p == nil {
		return fallback, nil
	}
	if *p < minPriority || *p > maxPriority {
		return 0, fmt.Errorf("priority must be between %d and %d", minPriority, maxPriority)
	}
	return *p, nil
}

func normalizeTimeoutSec(v int, fallback int) (int, error) {
	if v == 0 {
		if fallback > 0 {
			return fallback, nil
		}
		return defaultTimeoutSec, nil
	}
	if v < minTimeoutSec || v > maxTimeoutSec {
		return 0, fmt.Errorf("timeoutSec must be between %d and %d", minTimeoutSec, maxTimeoutSec)
	}
	return v, nil
}

func normalizeMaxAttempts(v int, fallback int) (int, error) {
	if v == 0 {
		if fallback > 0 {
			return fallback, nil
		}
		return defaultMaxAttempts, nil
	}
	if v < 1 || v > maxAllowedAttempts {
		return 0, fmt.Errorf("maxAttempts must be between 1 and %d", maxAllowedAttempts)
	}
	return v, nil
}

func normalizeBackoffStrategy(raw string, fallback string) (string, error) {
	s := strings.ToLower(strings.TrimSpace(raw))
	if s == "" {
		if fallback != "" {
			return fallback, nil
		}
		return "exponential", nil
	}
	switch s {
	case "exponential", "linear", "fixed":
		return s, nil
	default:
		return "", fmt.Errorf("backoffStrategy must be exponential, linear, or fixed")
	}
}

func normalizeBaseBackoffSec(v int, fallback int) (int, error) {
	if v == 0 {
		if fallback > 0 {
			return fallback, nil
		}
		return defaultBaseBackoff, nil
	}
	if v < 5 || v > 86400 {
		return 0, fmt.Errorf("baseBackoffSec must be between 5 and 86400")
	}
	return v, nil
}

func normalizeMisfirePolicy(raw string) (string, error) {
	s := strings.ToLower(strings.TrimSpace(raw))
	if s == "" {
		return "fire_once", nil
	}
	switch s {
	case "fire_once", "skip":
		return s, nil
	default:
		return "", fmt.Errorf("misfirePolicy must be fire_once or skip")
	}
}

func normalizeOverlapPolicy(raw string) (string, error) {
	s := strings.ToLower(strings.TrimSpace(raw))
	if s == "" {
		return "skip", nil
	}
	switch s {
	case "allow", "skip", "replace":
		return s, nil
	default:
		return "", fmt.Errorf("overlapPolicy must be allow, skip, or replace")
	}
}

func validateTimezone(raw string) (string, *time.Location, error) {
	tz := strings.TrimSpace(raw)
	if tz == "" {
		return "UTC", time.UTC, nil
	}
	loc, err := time.LoadLocation(tz)
	if err != nil {
		return "", nil, fmt.Errorf("invalid timezone %q", tz)
	}
	return tz, loc, nil
}

func computeScheduleNextRun(cronExpr, timezone string, createdAt time.Time, lastRunAt *time.Time) (time.Time, error) {
	sched, err := cron.ParseStandard(cronExpr)
	if err != nil {
		return time.Time{}, err
	}
	_, loc, err := validateTimezone(timezone)
	if err != nil {
		loc = time.UTC
	}
	base := createdAt
	if lastRunAt != nil && !lastRunAt.IsZero() {
		base = *lastRunAt
	}
	if base.IsZero() {
		base = time.Now()
	}
	next := sched.Next(base.In(loc))
	if next.IsZero() {
		return time.Time{}, fmt.Errorf("cron expression %q has no upcoming trigger time", cronExpr)
	}
	return next, nil
}

func computeBackoff(strategy string, baseSec int, attempt int) time.Duration {
	if baseSec <= 0 {
		baseSec = defaultBaseBackoff
	}
	if attempt < 1 {
		attempt = 1
	}
	var sec int64
	switch strings.ToLower(strings.TrimSpace(strategy)) {
	case "fixed":
		sec = int64(baseSec)
	case "linear":
		sec = int64(baseSec) * int64(attempt)
	default: // exponential: base * 2^(attempt-1) (for base=60: 60s, 120s, 240s, 480s...)
		shift := attempt - 1
		if shift > 16 {
			shift = 16
		}
		sec = int64(baseSec) * (1 << uint(shift))
	}
	d := time.Duration(sec) * time.Second
	if d > maxBackoffDuration {
		d = maxBackoffDuration
	}
	if d < 5*time.Second {
		d = 5 * time.Second
	}
	return d
}

func isReservedHeaderName(lowerName string) bool {
	if strings.HasPrefix(lowerName, "x-pf-") || strings.HasPrefix(lowerName, "x-forwarded-") {
		return true
	}
	switch lowerName {
	case "authorization", "host", "cookie", "proxy-authorization",
		"content-length", "transfer-encoding", "connection",
		"x-real-ip", "forwarded", "upgrade", "te", "trailer", "keep-alive":
		return true
	default:
		return false
	}
}

// sanitizeCustomHeaders 过滤禁止覆写的鉴权、代理转发与协议头，返回规范 JSON 字符串。
func sanitizeCustomHeaders(headers map[string]string) (string, error) {
	if len(headers) == 0 {
		return "{}", nil
	}
	if len(headers) > 16 {
		return "", fmt.Errorf("too many custom headers (max 16)")
	}
	clean := make(map[string]string, len(headers))
	for rawK, rawV := range headers {
		k := http.CanonicalHeaderKey(strings.TrimSpace(rawK))
		v := strings.TrimSpace(rawV)
		if k == "" || len(k) > 64 || len(v) > 512 || strings.ContainsAny(k+v, "\r\n") {
			return "", fmt.Errorf("invalid custom header %q", rawK)
		}
		if isReservedHeaderName(strings.ToLower(k)) {
			return "", fmt.Errorf("header %q is reserved", rawK)
		}
		clean[k] = v
	}
	b, err := json.Marshal(clean)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

// sanitizeUTF8Clip 去除 PostgreSQL 禁止的 NUL 字节、修复非法 UTF-8 并按字符边界截断。
func sanitizeUTF8Clip(s string, maxBytes int) string {
	if s == "" || maxBytes <= 0 {
		return ""
	}
	s = strings.ReplaceAll(s, "\x00", "")
	s = strings.ToValidUTF8(s, "")
	if len(s) <= maxBytes {
		return s
	}
	// 按 UTF-8 rune 边界向前回退，绝不切半多字节字符
	n := maxBytes
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

func randomHex(nBytes int) string {
	b := make([]byte, nBytes)
	if _, err := rand.Read(b); err != nil {
		return fmt.Sprintf("%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(b)
}
