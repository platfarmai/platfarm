use crate::auth::{decode_unverified_claims, GateRejection, JwtClaims};
use crate::config::{LimitBy, RateLimitRule, RedisConfig};
use dashmap::DashMap;
use redis::aio::MultiplexedConnection;
use redis::AsyncCommands;
use std::sync::atomic::{AtomicU64, Ordering};
use std::sync::Arc;
use std::time::{Duration, SystemTime, UNIX_EPOCH};
use tokio::sync::RwLock;

const REDIS_OP_TIMEOUT: Duration = Duration::from_millis(200);
const REDIS_FAIL_BACKOFF_MS: u64 = 2_000;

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
    /// Cached connection per config key (lock-free read path; network dial runs outside write lock)
    conn: Arc<RwLock<Option<(String, MultiplexedConnection)>>>,
    /// Circuit-breaker epoch (ms) until which reconnect attempts are skipped after a failure
    backoff_until_ms: Arc<AtomicU64>,
    local_limits: Arc<DashMap<(String, u64), u64>>,
}

impl RedisStore {
    pub fn new() -> Self {
        Self {
            conn: Arc::new(RwLock::new(None)),
            backoff_until_ms: Arc::new(AtomicU64::new(0)),
            local_limits: Arc::new(DashMap::new()),
        }
    }

    fn now_ms() -> u64 {
        SystemTime::now()
            .duration_since(UNIX_EPOCH)
            .unwrap_or_default()
            .as_millis() as u64
    }

    async fn get_connection(&self, cfg: &RedisConfig) -> Option<MultiplexedConnection> {
        let key = cfg.cache_key();

        // Fast path: read lock only (no serialization across concurrent Pingora workers)
        {
            let guard = self.conn.read().await;
            if let Some((cached_key, c)) = guard.as_ref() {
                if cached_key == &key {
                    return Some(c.clone());
                }
            }
        }

        // Circuit-breaker backoff: avoid stampeding 200ms connect timeouts when Redis is down
        let now = Self::now_ms();
        if now < self.backoff_until_ms.load(Ordering::Relaxed) {
            return None;
        }

        // Dial outside any lock so workers are never serialized during connect timeout
        let conn_info = cfg.to_connection_info().ok()?;
        let client = redis::Client::open(conn_info).ok()?;
        let dialed = match tokio::time::timeout(
            REDIS_OP_TIMEOUT,
            client.get_multiplexed_async_connection(),
        )
        .await
        {
            Ok(Ok(c)) => c,
            _ => {
                self.backoff_until_ms
                    .store(Self::now_ms() + REDIS_FAIL_BACKOFF_MS, Ordering::Relaxed);
                return None;
            }
        };

        let mut guard = self.conn.write().await;
        *guard = Some((key, dialed.clone()));
        Some(dialed)
    }

    async fn trip_failure(&self) {
        self.backoff_until_ms
            .store(Self::now_ms() + REDIS_FAIL_BACKOFF_MS, Ordering::Relaxed);
        let mut guard = self.conn.write().await;
        *guard = None;
    }

    /// Check `pf:revoke:<tokenId|jti>` and `pf:userkill:<userId>` against Redis.
    /// Matches Kong `revocationGateLua()`: covers both direct `access` tokens and `service` OBO `X-PF-User-Token`,
    /// failing open if Redis is temporarily unreachable within 200ms.
    pub async fn check_revocation(
        &self,
        redis_cfg: Option<&RedisConfig>,
        claims: &JwtClaims,
        obo_user_token: Option<&str>,
    ) -> Result<(), GateRejection> {
        let Some(cfg) = redis_cfg else {
            return Ok(());
        };

        let mut targets: Vec<JwtClaims> = Vec::new();
        match claims.token_type.as_deref() {
            Some("access") => targets.push(claims.clone()),
            Some("service") => {
                if let Some(raw) = obo_user_token {
                    if let Some(uclaims) = decode_unverified_claims(raw) {
                        targets.push(uclaims);
                    }
                }
            }
            _ => {}
        }

        if targets.is_empty() {
            return Ok(());
        }

        let Some(mut conn) = self.get_connection(cfg).await else {
            return Ok(());
        };

        for tc in &targets {
            if let Some(tid) = tc.effective_token_id() {
                let key = format!("pf:revoke:{tid}");
                match tokio::time::timeout(REDIS_OP_TIMEOUT, conn.exists::<_, bool>(&key)).await {
                    Ok(Ok(true)) => return Err(GateRejection::new(401, "token revoked")),
                    Ok(Ok(false)) => {}
                    _ => {
                        self.trip_failure().await;
                        return Ok(());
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
                        self.trip_failure().await;
                        return Ok(());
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
                if let Some(mut conn) = self.get_connection(cfg).await {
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
                            // Command-level error (e.g. NOPERM on EVAL): fall back to local limit without tripping shared revocation breaker
                            log::warn!("redis rate-limit command error (falling back to local): {e}");
                        }
                        _ => {
                            self.trip_failure().await;
                        }
                    }
                }
            }
        }

        // Local in-memory fallback (with periodic eviction of stale minute buckets)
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
