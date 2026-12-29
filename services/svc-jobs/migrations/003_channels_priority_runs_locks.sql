-- 003_channels_priority_runs_locks.sql
-- svc-jobs v0.2: Multi-channel isolated queues, priority & cooperative preemption,
-- dedupe/concurrency locks, explicit lease fencing & active_run_id binding,
-- per-channel concurrency & rate limits, Cron timezone/misfire/overlap policies,
-- execution run history, and multi-container worker heartbeats.

CREATE TABLE IF NOT EXISTS job_channels (
    name                 TEXT PRIMARY KEY,
    description          TEXT NOT NULL DEFAULT '',
    max_concurrency      INT NOT NULL DEFAULT 8,
    rate_limit_per_min   INT NOT NULL DEFAULT 0,
    default_timeout_sec  INT NOT NULL DEFAULT 15,
    default_max_attempts INT NOT NULL DEFAULT 5,
    backoff_strategy     TEXT NOT NULL DEFAULT 'exponential',
    base_backoff_sec     INT NOT NULL DEFAULT 60,
    paused               BOOL NOT NULL DEFAULT false,
    tenant_id            INT NOT NULL DEFAULT 0,
    created_at           TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at           TIMESTAMPTZ NOT NULL DEFAULT now()
);

INSERT INTO job_channels (name, description, max_concurrency, rate_limit_per_min, default_timeout_sec, default_max_attempts, backoff_strategy, base_backoff_sec, paused, tenant_id)
VALUES ('default', 'Default shared task channel', 8, 0, 15, 5, 'exponential', 60, false, 0)
ON CONFLICT (name) DO NOTHING;

ALTER TABLE jobs ADD COLUMN channel TEXT NOT NULL DEFAULT 'default';
ALTER TABLE jobs ADD COLUMN priority INT NOT NULL DEFAULT 50;
ALTER TABLE jobs ADD COLUMN dedupe_key TEXT NOT NULL DEFAULT '';
ALTER TABLE jobs ADD COLUMN concurrency_key TEXT NOT NULL DEFAULT '';
ALTER TABLE jobs ADD COLUMN timeout_sec INT NOT NULL DEFAULT 15;
ALTER TABLE jobs ADD COLUMN backoff_strategy TEXT NOT NULL DEFAULT 'exponential';
ALTER TABLE jobs ADD COLUMN base_backoff_sec INT NOT NULL DEFAULT 60;
ALTER TABLE jobs ADD COLUMN lease_owner TEXT NOT NULL DEFAULT '';
ALTER TABLE jobs ADD COLUMN lease_token TEXT NOT NULL DEFAULT '';
ALTER TABLE jobs ADD COLUMN lease_until TIMESTAMPTZ;
ALTER TABLE jobs ADD COLUMN started_at TIMESTAMPTZ;
ALTER TABLE jobs ADD COLUMN preemptible BOOL NOT NULL DEFAULT false;
ALTER TABLE jobs ADD COLUMN preempt_requested_at TIMESTAMPTZ;
ALTER TABLE jobs ADD COLUMN callback_mode BOOL NOT NULL DEFAULT false;
ALTER TABLE jobs ADD COLUMN headers_json TEXT NOT NULL DEFAULT '{}';
ALTER TABLE jobs ADD COLUMN schedule_id BIGINT NOT NULL DEFAULT 0;
ALTER TABLE jobs ADD COLUMN active_run_id BIGINT NOT NULL DEFAULT 0;

CREATE INDEX IF NOT EXISTS jobs_channel_priority_run_idx
    ON jobs (channel, priority DESC, run_at ASC, id ASC)
    WHERE status = 'pending';

CREATE INDEX IF NOT EXISTS jobs_running_lease_idx
    ON jobs (lease_until)
    WHERE status = 'running';

CREATE UNIQUE INDEX IF NOT EXISTS jobs_dedupe_active_uniq
    ON jobs (tenant_id, dedupe_key)
    WHERE dedupe_key <> '' AND status IN ('pending', 'running');

CREATE UNIQUE INDEX IF NOT EXISTS jobs_concurrency_running_uniq
    ON jobs (tenant_id, concurrency_key)
    WHERE concurrency_key <> '' AND status = 'running';

ALTER TABLE schedules ADD COLUMN channel TEXT NOT NULL DEFAULT 'default';
ALTER TABLE schedules ADD COLUMN priority INT NOT NULL DEFAULT 50;
ALTER TABLE schedules ADD COLUMN timezone TEXT NOT NULL DEFAULT 'UTC';
ALTER TABLE schedules ADD COLUMN misfire_policy TEXT NOT NULL DEFAULT 'fire_once';
ALTER TABLE schedules ADD COLUMN overlap_policy TEXT NOT NULL DEFAULT 'skip';
ALTER TABLE schedules ADD COLUMN max_attempts INT NOT NULL DEFAULT 5;
ALTER TABLE schedules ADD COLUMN timeout_sec INT NOT NULL DEFAULT 15;
ALTER TABLE schedules ADD COLUMN backoff_strategy TEXT NOT NULL DEFAULT 'exponential';
ALTER TABLE schedules ADD COLUMN base_backoff_sec INT NOT NULL DEFAULT 60;
ALTER TABLE schedules ADD COLUMN next_run_at TIMESTAMPTZ;
ALTER TABLE schedules ADD COLUMN paused_until TIMESTAMPTZ;

CREATE TABLE IF NOT EXISTS job_runs (
    id               BIGSERIAL PRIMARY KEY,
    job_id           BIGINT NOT NULL,
    tenant_id        INT NOT NULL DEFAULT 0,
    channel          TEXT NOT NULL DEFAULT 'default',
    attempt          INT NOT NULL DEFAULT 1,
    worker_id        TEXT NOT NULL DEFAULT '',
    status           TEXT NOT NULL DEFAULT 'running',
    http_status      INT NOT NULL DEFAULT 0,
    duration_ms      BIGINT NOT NULL DEFAULT 0,
    response_snippet TEXT NOT NULL DEFAULT '',
    error            TEXT NOT NULL DEFAULT '',
    started_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
    finished_at      TIMESTAMPTZ
);

CREATE INDEX IF NOT EXISTS job_runs_job_idx ON job_runs (job_id, id DESC);
CREATE INDEX IF NOT EXISTS job_runs_channel_started_idx ON job_runs (channel, started_at DESC);

CREATE TABLE IF NOT EXISTS worker_nodes (
    worker_id         TEXT PRIMARY KEY,
    hostname          TEXT NOT NULL DEFAULT '',
    channels          TEXT NOT NULL DEFAULT '*',
    max_workers       INT NOT NULL DEFAULT 8,
    active_jobs       INT NOT NULL DEFAULT 0,
    status            TEXT NOT NULL DEFAULT 'online',
    last_heartbeat_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    started_at        TIMESTAMPTZ NOT NULL DEFAULT now()
);
