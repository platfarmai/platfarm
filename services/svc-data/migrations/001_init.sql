-- 001_init.sql — svc-data schema (specs/015 append-only migration)
CREATE TABLE IF NOT EXISTS dataset (
	id             text NOT NULL PRIMARY KEY,
	name           text NOT NULL DEFAULT '',
	source         text NOT NULL DEFAULT '',
	webhook_secret text NOT NULL,
	pk_field       text NOT NULL DEFAULT 'id',
	index_rules    jsonb NOT NULL DEFAULT '[]',
	enabled        boolean NOT NULL DEFAULT true,
	created_at     timestamptz NOT NULL DEFAULT now(),
	updated_at     timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS record (
	dataset    text NOT NULL,
	pk         text NOT NULL,
	payload    jsonb NOT NULL,
	updated_at timestamptz NOT NULL DEFAULT now(),
	PRIMARY KEY (dataset, pk)
);

CREATE TABLE IF NOT EXISTS record_index (
	dataset text NOT NULL,
	pk      text NOT NULL,
	field   text NOT NULL,
	k       text NOT NULL DEFAULT '',
	num     numeric NULL,
	txt     text NULL,
	PRIMARY KEY (dataset, pk, field, k)
);
CREATE INDEX IF NOT EXISTS idx_ri_num ON record_index (dataset, field, k, num);
CREATE INDEX IF NOT EXISTS idx_ri_txt ON record_index (dataset, field, txt);

-- 投递去重（X-MMOM-Delivery）：重复投递返回首次结果，不重复写入
CREATE TABLE IF NOT EXISTS delivery (
	dataset    text NOT NULL,
	delivery   text NOT NULL,
	result     jsonb NOT NULL,
	created_at timestamptz NOT NULL DEFAULT now(),
	PRIMARY KEY (dataset, delivery)
);

-- 管理操作审计
CREATE TABLE IF NOT EXISTS dataset_audit (
	id         bigserial PRIMARY KEY,
	dataset    text NOT NULL,
	actor      text NOT NULL,
	action     text NOT NULL,
	detail     jsonb NOT NULL DEFAULT '{}',
	created_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS idx_audit_ds ON dataset_audit (dataset, created_at DESC);

-- 留存策略 + 出站变更通知（P1）
ALTER TABLE dataset ADD COLUMN IF NOT EXISTS retention_days int NOT NULL DEFAULT 0;
ALTER TABLE dataset ADD COLUMN IF NOT EXISTS notify_url text NOT NULL DEFAULT '';
ALTER TABLE dataset ADD COLUMN IF NOT EXISTS notify_secret text NOT NULL DEFAULT '';
