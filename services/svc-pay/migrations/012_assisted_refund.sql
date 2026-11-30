-- svc-pay：平台协助退款（specs/031）。只增列，不改既有数据。
-- source：这笔退款从哪来。api = 商户系统调开放 API；admin = 平台管理员在控制台代商户发起。
-- created_by：admin 来源的操作人用户名；api 来源为空。这一列不进开放 API 的响应。
ALTER TABLE pay_refund ADD COLUMN IF NOT EXISTS source     TEXT NOT NULL DEFAULT 'api';
ALTER TABLE pay_refund ADD COLUMN IF NOT EXISTS created_by TEXT NOT NULL DEFAULT '';
