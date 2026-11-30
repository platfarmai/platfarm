-- svc-pay：商户单独的返佣费率。只增列，不改既有数据。
-- NULL = 跟随服务商的返佣费率（pay_isv.rebate_rate_bps）；有值 = 这个商户的订单按它记返佣。
-- 用途：参加微信优惠费率活动的商户，价差和服务商统一的返佣不同，需要单独设置。
-- 它是服务商的收入，不对商户展示。约束（应用层，见 rebate_rules.go）：不能高于该商户任何一条真实渠道通道的手续费率。
ALTER TABLE pay_merchant ADD COLUMN IF NOT EXISTS rebate_rate_bps INT
    CHECK (rebate_rate_bps IS NULL OR (rebate_rate_bps >= 0 AND rebate_rate_bps <= 1000));
