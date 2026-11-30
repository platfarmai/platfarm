-- svc-pay：进件申请单的来源（specs/032 商户自助进件）。只增列，既有数据全部是运营录入。
-- operator = 运营在控制台录入；merchant = 商户在商户中心自己填写。
-- 商户中心只看得到、改得动 source='merchant' 的申请单；运营台两种都能处理，列表里标出来源。
ALTER TABLE pay_applyment ADD COLUMN IF NOT EXISTS source TEXT NOT NULL DEFAULT 'operator'
    CHECK (source IN ('operator', 'merchant'));
