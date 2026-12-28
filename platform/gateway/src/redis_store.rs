use crate::auth::{GateRejection, JwtClaims};
use crate::config::{non_empty_env, LimitBy, RateLimitRule, RedisConfig};
use dashmap::DashMap;
use redis::aio::MultiplexedConnection;
use redis::AsyncCommands;
use std::sync::atomic::{AtomicU64, Ordering};
use std::sync::Arc;
use std::time::{Duration, SystemTime, UNIX_EPOCH};
use tokio::sync::RwLock;

const REDIS_OP_TIMEOUT: Duration = Duration::from_millis(200);
const RL_FAIL_BACKOFF_MS: u64 = 2_000;

/// Atomic fixed-window counter script: guarantees TTL is always set even on crash/timeout.
const RATE_LIMIT_LUA: &str = r#"
local c = redis.call('INCR', KEYS[1])
if c == 1 then
  redis.call('EXPIRE', KEYS[1], tonumber(ARGV[1]))
end
return c
"#;

#[derive(Clone)]
pub struct RedisStore {
    /// Dedicated connection for revocation checks (never shares rate-limit backoff window)
    revoke_conn: Arc<RwLock<Option<(String, MultiplexedConnection)>>>,
    /// Dedicated connection + backoff for rate limiting (falls back to local counters on blip)
    rl_conn: Arc<RwLock<Option<(String, MultiplexedConnection)>>>,
    rl_backoff_until_ms: Arc<AtomicU64>,
    local_limits: Arc<DashMap<(String, u64), u64>>,
    revoke_fail_closed: bool,
}

impl RedisStore {
    pub fn new() -> Self {
        let revoke_fail_closed = non_empty_env(&["PF_REVOKE_FAIL_CLOSED"])
            .map(|v| matches!(v.to_ascii_lowercase().as_str(), "1" | "true" | "yes" | "on"))
            .unwrap_or(false);
        Self::with_policy(revoke_fail_closed)
    }

    pub fn with_policy(revoke_fail_closed: bool) -> Self {
        Self {
            revoke_conn: Arc::new(RwLock::new(None)),
            rl_conn: Arc::new(RwLock::new(None)),
            rl_backoff_until_ms: Arc::new(AtomicU64::new(0)),
            local_limits: Arc::new(DashMap::new()),
            revoke_fail_closed,
        }
    }

    fn now_ms() -> u64 {
        SystemTime::now()
            .duration_since(UNIX_EPOCH)
            .unwrap_or_default()
            .as_millis() as u64
    }

    async fn dial_connection(cfg: &RedisConfig) -> Option<MultiplexedConnection> {
        let conn_info = cfg.to_connection_info().ok()?;
        let client = redis::Client::open(conn_info).ok()?;
        tokio::time::timeout(REDIS_OP_TIMEOUT, client.get_multiplexed_async_connection())
            .await
            .ok()?
            .ok()
    }

    async fn get_revoke_connection(&self, cfg: &RedisConfig) -> Option<MultiplexedConnection> {
        let key = cfg.cache_key();
        {
            let guard = self.revoke_conn.read().await;
            if let Some((cached_key, c)) = guard.as_ref() {
                if cached_key == &key {
                    return Some(c.clone());
                }
            }
        }
        // Revocation never skips checks for a multi-second backoff window; always attempt live dial
        let dialed = Self::dial_connection(cfg).await?;
        let mut guard = self.revoke_conn.write().await;
        *guard = Some((key, dialed.clone()));
        Some(dialed)
    }

    async fn reset_revoke_connection(&self) {
        let mut guard = self.revoke_conn.write().await;
        *guard = None;
    }

    async fn get_rl_connection(&self, cfg: &RedisConfig) -> Option<MultiplexedConnection> {
        let key = cfg.cache_key();
        {
            let guard = self.rl_conn.read().await;
            if let Some((cached_key, c)) = guard.as_ref() {
                if cached_key == &key {
                    return Some(c.clone());
                }
            }
        }
        let now = Self::now_ms();
        if now < self.rl_backoff_until_ms.load(Ordering::Relaxed) {
            return None;
        }
        let Some(dialed) = Self::dial_connection(cfg).await else {
            self.rl_backoff_until_ms
                .store(Self::now_ms() + RL_FAIL_BACKOFF_MS, Ordering::Relaxed);
            return None;
        };
        let mut guard = self.rl_conn.write().await;
        *guard = Some((key, dialed.clone()));
        Some(dialed)
    }

    async fn trip_rl_failure(&self) {
        self.rl_backoff_until_ms
            .store(Self::now_ms() + RL_FAIL_BACKOFF_MS, Ordering::Relaxed);
        let mut guard = self.rl_conn.write().await;
        *guard = None;
    }

    fn on_revoke_redis_error(&self, reason: &str) -> Result<(), GateRejection> {
        log::warn!("revocation redis check failed ({reason}); fail_closed={}", self.revoke_fail_closed);
        if self.revoke_fail_closed {
            Err(GateRejection::new(
                503,
                "revocation store temporarily unavailable",
            ))
        } else {
            Ok(())
        }
    }

    /// Check `pf:revoke:<tokenId|jti>` and `pf:userkill:<userId>` against Redis.
    /// Uses cryptographically verified `claims` (and verified `obo_claims` when delegated via `X-PF-User-Token`).
    /// Completely isolated from rate-limit Redis failures and backoff timers.
    pub async fn check_revocation(
        &self,
        redis_cfg: Option<&RedisConfig>,
        claims: &JwtClaims,
        obo_claims: Option<&JwtClaims>,
    ) -> Result<(), GateRejection> {
        let mut targets: Vec<&JwtClaims> = Vec::new();
        match claims.token_type.as_deref() {
            Some("access") => targets.push(claims),
            Some("service") => {
                if let Some(uc) = obo_claims {
                    targets.push(uc);
                }
            }
            _ => {}
        }

        if targets.is_empty() {
            return Ok(());
        }

        let Some(cfg) = redis_cfg else {
            return self.on_revoke_redis_error("redis config missing");
        };

        let Some(mut conn) = self.get_revoke_connection(cfg).await else {
            return self.on_revoke_redis_error("connect timeout/error");
        };

        for tc in &targets {
            if let Some(tid) = tc.effective_token_id() {
                let key = format!("pf:revoke:{tid}");
                match tokio::time::timeout(REDIS_OP_TIMEOUT, conn.exists::<_, bool>(&key)).await {
                    Ok(Ok(true)) => return Err(GateRejection::new(401, "token revoked")),
                    Ok(Ok(false)) => {}
                    _ => {
                        self.reset_revoke_connection().await;
                        return self.on_revoke_redis_error("EXISTS timeout/error");
                    }
                }
            }

            if let (Some(uid), Some(iat)) = (tc.effective_user_id(), tc.iat) {
                let key = format!("pf:userkill:{uid}");
                match tokio::time::timeout(REDIS_OP_TIMEOUT, conn.get::<_, Option<String>>(&key))
                    .await
                {
                    Ok(Ok(Some(cut_str))) => {
                        if let Ok(cut) = cut_str.parse::<u64>() {
                            if iat < cut {
                                return Err(GateRejection::new(401, "token revoked"));
                            }
                        }
                    }
                    Ok(Ok(None)) => {}
                    _ => {
                        self.reset_revoke_connection().await;
                        return self.on_revoke_redis_error("GET userkill timeout/error");
                    }
                }
            }
        }

        Ok(())
    }

    /// Fixed-minute window rate limiting matching Kong's `rate-limiting` plugin.
    /// Uses an atomic Redis Lua `INCR+EXPIRE` script with automatic local fallback.
    pub async fn check_rate_limit(
        &self,
        route_name: &str,
        rule: &RateLimitRule,
        client_ip: &str,
        header_val: Option<&str>,
    ) -> (bool, u64, u64) {
        let subject = match &rule.limit_by {
            LimitBy::Ip => client_ip.to_string(),
            LimitBy::Header(_) => match header_val {
                Some(v) if !v.is_empty() => v.to_string(),
                _ => client_ip.to_string(),
            },
        };

        let minute_bucket = SystemTime::now()
            .duration_since(UNIX_EPOCH)
            .unwrap_or_default()
            .as_secs()
            / 60;

        if rule.use_redis {
            if let Some(cfg) = &rule.redis {
                if let Some(mut conn) = self.get_rl_connection(cfg).await {
                    let key = format!("pf:rl:{route_name}:{subject}:{minute_bucket}");
                    let res = tokio::time::timeout(
                        REDIS_OP_TIMEOUT,
                        redis::cmd("EVAL")
                            .arg(RATE_LIMIT_LUA)
                            .arg(1)
                            .arg(&key)
                            .arg(65u64)
                            .query_async::<u64>(&mut conn),
                    )
                    .await;

                    match res {
                        Ok(Ok(count)) => {
                            let remaining = rule.minute.saturating_sub(count);
                            return (count <= rule.minute, rule.minute, remaining);
                        }
                        Ok(Err(e)) if !e.is_io_error() && !e.is_connection_dropped() => {
                            log::warn!("redis rate-limit command error (falling back to local): {e}");
                        }
                        _ => {
                            self.trip_rl_failure().await;
                        }
                    }
                }
            }
        }

        if self.local_limits.len() > 10_000 {
            self.local_limits.retain(|(_, b), _| *b >= minute_bucket);
        }
        let map_key = (format!("{route_name}:{subject}"), minute_bucket);
        let mut entry = self.local_limits.entry(map_key).or_insert(0);
        *entry += 1;
        let count = *entry;
        let remaining = rule.minute.saturating_sub(count);
        (count <= rule.minute, rule.minute, remaining)
    }
}
