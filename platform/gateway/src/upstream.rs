use crate::config::{CompiledConfig, CompiledRoute, PassiveHealthPolicy};
use dashmap::DashMap;
use std::net::SocketAddr;
use std::sync::atomic::{AtomicUsize, Ordering};
use std::sync::Arc;
use std::time::{Duration, Instant};

const DNS_TTL: Duration = Duration::from_secs(5);
const UNHEALTHY_COOLDOWN: Duration = Duration::from_secs(15);

#[derive(Clone)]
struct CachedDns {
    addrs: Vec<SocketAddr>,
    expires_at: Instant,
}

#[derive(Clone, Copy)]
enum FailureKind {
    Tcp,
    Timeout,
    Http,
}

#[derive(Clone, Default)]
struct HealthState {
    tcp_failures: u32,
    http_failures: u32,
    timeout_failures: u32,
    unhealthy_until: Option<Instant>,
}

#[derive(Clone)]
pub struct UpstreamResolver {
    dns_cache: Arc<DashMap<(String, u16), CachedDns>>,
    rr_counters: Arc<DashMap<String, Arc<AtomicUsize>>>,
    /// Address-level AND target-level passive health state
    health: Arc<DashMap<String, HealthState>>,
}

impl UpstreamResolver {
    pub fn new() -> Self {
        Self {
            dns_cache: Arc::new(DashMap::new()),
            rr_counters: Arc::new(DashMap::new()),
            health: Arc::new(DashMap::new()),
        }
    }

    fn is_unhealthy(&self, key: &str, now: Instant) -> bool {
        self.health
            .get(key)
            .and_then(|st| st.unhealthy_until)
            .map(|exp| exp > now)
            .unwrap_or(false)
    }

    /// Resolve a route's upstream peer `(SocketAddr, sni_host, use_tls, target_key)` with:
    /// - `weight == 0` targets excluded
    /// - per-request `tried_addrs` avoidance during retries
    /// - address-level passive health tracking (supports both multi-target `upstreams[]` and single-host multi-A Docker DNS)
    /// - bounded alternate-target fallback when a target fails DNS resolution
    pub async fn select_peer(
        &self,
        cfg: &CompiledConfig,
        route: &CompiledRoute,
        tried_addrs: &[SocketAddr],
    ) -> Result<(SocketAddr, String, bool, String), String> {
        let use_tls = route.upstream_scheme == "https";
        let now = Instant::now();

        if let Some(up) = cfg.upstreams.get(&route.upstream_host) {
            let active: Vec<(usize, u32)> = up
                .targets
                .iter()
                .enumerate()
                .filter(|(_, t)| t.weight > 0)
                .map(|(i, t)| (i, t.weight))
                .collect();
            if active.is_empty() {
                return Err(format!("upstream '{}' has no active targets", up.name));
            }

            // Build an ordered list of candidate target indices starting from weighted-RR choice,
            // prioritizing healthy targets first, then cooling-down targets for recovery probing.
            let mut healthy: Vec<(usize, u32)> = Vec::with_capacity(active.len());
            let mut cooling: Vec<(usize, u32)> = Vec::with_capacity(active.len());
            for (idx, w) in active {
                let t = &up.targets[idx];
                let key = format!("{}:{}", t.host, t.port);
                if self.is_unhealthy(&key, now) {
                    cooling.push((idx, w));
                } else {
                    healthy.push((idx, w));
                }
            }

            let ordered_indices = self.weighted_order(&up.name, &healthy, &cooling);
            let mut last_err = String::new();
            let mut fallback_cooling: Option<(SocketAddr, String)> = None;
            let mut fallback_tried: Option<(SocketAddr, String)> = None;

            for idx in ordered_indices {
                let target = &up.targets[idx];
                let target_key = format!("{}:{}", target.host, target.port);
                match self.resolve_all_addrs(&target.host, target.port).await {
                    Ok(addrs) => {
                        // Strict Pass 1 across ALL targets: only pick strictly healthy & untried addresses
                        if let Some(addr) =
                            self.pick_addr(&target_key, &addrs, tried_addrs, now, false)
                        {
                            return Ok((addr, route.upstream_host.clone(), use_tls, target_key));
                        }
                        if fallback_cooling.is_none() {
                            if let Some(addr) =
                                self.pick_cooling_untried(&target_key, &addrs, tried_addrs)
                            {
                                fallback_cooling = Some((addr, target_key.clone()));
                            }
                        }
                        if fallback_tried.is_none() {
                            if let Some(addr) =
                                self.pick_addr(&target_key, &addrs, &[], now, true)
                            {
                                fallback_tried = Some((addr, target_key));
                            }
                        }
                    }
                    Err(e) => {
                        // DNS failure on one target: mark target unhealthy and try alternate peers
                        self.record_dns_failure(&target_key, &up.passive);
                        last_err = e;
                    }
                }
            }

            if let Some((addr, key)) = fallback_cooling.or(fallback_tried) {
                return Ok((addr, route.upstream_host.clone(), use_tls, key));
            }
            return Err(if last_err.is_empty() {
                format!("upstream '{}': no reachable addresses", up.name)
            } else {
                last_err
            });
        }

        // Single-host mode (e.g. Docker Compose DNS with 1..N A-records during blue-green)
        let target_key = format!("{}:{}", route.upstream_host, route.upstream_port);
        let addrs = self
            .resolve_all_addrs(&route.upstream_host, route.upstream_port)
            .await?;
        let addr = self
            .pick_addr(&target_key, &addrs, tried_addrs, now, false)
            .or_else(|| self.pick_cooling_untried(&target_key, &addrs, tried_addrs))
            .or_else(|| self.pick_addr(&target_key, &addrs, &[], now, true))
            .ok_or_else(|| format!("no addresses resolved for {target_key}"))?;
        Ok((addr, route.upstream_host.clone(), use_tls, target_key))
    }

    fn weighted_order(
        &self,
        upstream_name: &str,
        healthy: &[(usize, u32)],
        cooling: &[(usize, u32)],
    ) -> Vec<usize> {
        let mut out = Vec::with_capacity(healthy.len() + cooling.len());
        if !healthy.is_empty() {
            let total_weight: u64 = healthy.iter().map(|(_, w)| *w as u64).sum::<u64>().max(1);
            let counter = self
                .rr_counters
                .entry(upstream_name.to_string())
                .or_insert_with(|| Arc::new(AtomicUsize::new(0)))
                .clone();
            let ticket = (counter.fetch_add(1, Ordering::Relaxed) as u64) % total_weight;
            let mut acc = 0u64;
            let mut start_pos = 0usize;
            for (pos, (_, w)) in healthy.iter().enumerate() {
                acc += *w as u64;
                if ticket < acc {
                    start_pos = pos;
                    break;
                }
            }
            for offset in 0..healthy.len() {
                out.push(healthy[(start_pos + offset) % healthy.len()].0);
            }
        }
        for (idx, _) in cooling {
            out.push(*idx);
        }
        out
    }

    fn pick_addr(
        &self,
        scope_key: &str,
        addrs: &[SocketAddr],
        tried_addrs: &[SocketAddr],
        now: Instant,
        allow_unhealthy: bool,
    ) -> Option<SocketAddr> {
        if addrs.is_empty() {
            return None;
        }
        let start = self
            .rr_counters
            .entry(format!("dns:{scope_key}"))
            .or_insert_with(|| Arc::new(AtomicUsize::new(0)))
            .fetch_add(1, Ordering::Relaxed)
            % addrs.len();

        // Strictly healthy & not yet tried on this request
        for offset in 0..addrs.len() {
            let a = addrs[(start + offset) % addrs.len()];
            if tried_addrs.contains(&a) {
                continue;
            }
            if !self.is_unhealthy(&a.to_string(), now) {
                return Some(a);
            }
        }
        if allow_unhealthy {
            return Some(addrs[start]);
        }
        None
    }

    fn pick_cooling_untried(
        &self,
        scope_key: &str,
        addrs: &[SocketAddr],
        tried_addrs: &[SocketAddr],
    ) -> Option<SocketAddr> {
        if addrs.is_empty() {
            return None;
        }
        let start = self
            .rr_counters
            .entry(format!("dns:{scope_key}"))
            .or_insert_with(|| Arc::new(AtomicUsize::new(0)))
            .fetch_add(1, Ordering::Relaxed)
            % addrs.len();
        for offset in 0..addrs.len() {
            let a = addrs[(start + offset) % addrs.len()];
            if !tried_addrs.contains(&a) {
                return Some(a);
            }
        }
        None
    }

    pub fn record_dns_failure(&self, target_key: &str, policy: &PassiveHealthPolicy) {
        self.bump_failure(target_key, FailureKind::Tcp, policy.tcp_failures.max(1));
    }

    /// Track connect/timeout/HTTP failures strictly at resolved `SocketAddr` level when available
    /// so one unhealthy A-record never poisons healthy sibling IPs of a multi-A hostname or double-counts literal IPs.
    pub fn record_tcp_failure(
        &self,
        target_key: &str,
        addr: Option<SocketAddr>,
        policy: &PassiveHealthPolicy,
    ) {
        let key = addr.map(|a| a.to_string()).unwrap_or_else(|| target_key.to_string());
        self.bump_failure(&key, FailureKind::Tcp, policy.tcp_failures.max(1));
    }

    pub fn record_timeout_failure(
        &self,
        target_key: &str,
        addr: Option<SocketAddr>,
        policy: &PassiveHealthPolicy,
    ) {
        let key = addr.map(|a| a.to_string()).unwrap_or_else(|| target_key.to_string());
        self.bump_failure(&key, FailureKind::Timeout, policy.timeouts.max(1));
    }

    pub fn record_http_failure(
        &self,
        target_key: &str,
        addr: Option<SocketAddr>,
        policy: &PassiveHealthPolicy,
    ) {
        let key = addr.map(|a| a.to_string()).unwrap_or_else(|| target_key.to_string());
        self.bump_failure(&key, FailureKind::Http, policy.http_failures.max(1));
    }

    pub fn record_success(&self, target_key: &str, addr: Option<SocketAddr>) {
        self.health.remove(target_key);
        if let Some(a) = addr {
            self.health.remove(&a.to_string());
        }
    }

    fn bump_failure(&self, key: &str, kind: FailureKind, threshold: u32) {
        let mut entry = self.health.entry(key.to_string()).or_default();
        match kind {
            FailureKind::Tcp => {
                entry.tcp_failures = entry.tcp_failures.saturating_add(1);
                if entry.tcp_failures >= threshold {
                    entry.unhealthy_until = Some(Instant::now() + UNHEALTHY_COOLDOWN);
                    entry.tcp_failures = 0;
                }
            }
            FailureKind::Timeout => {
                entry.timeout_failures = entry.timeout_failures.saturating_add(1);
                if entry.timeout_failures >= threshold {
                    entry.unhealthy_until = Some(Instant::now() + UNHEALTHY_COOLDOWN);
                    entry.timeout_failures = 0;
                }
            }
            FailureKind::Http => {
                entry.http_failures = entry.http_failures.saturating_add(1);
                if entry.http_failures >= threshold {
                    entry.unhealthy_until = Some(Instant::now() + UNHEALTHY_COOLDOWN);
                    entry.http_failures = 0;
                }
            }
        }
    }

    async fn resolve_all_addrs(&self, host: &str, port: u16) -> Result<Vec<SocketAddr>, String> {
        if let Ok(ip) = host.parse::<std::net::IpAddr>() {
            return Ok(vec![SocketAddr::new(ip, port)]);
        }

        let cache_key = (host.to_string(), port);
        let now = Instant::now();
        if let Some(entry) = self.dns_cache.get(&cache_key) {
            if entry.expires_at > now && !entry.addrs.is_empty() {
                return Ok(entry.addrs.clone());
            }
        }

        if self.dns_cache.len() > 2_048 {
            self.dns_cache.retain(|_, v| v.expires_at > now);
        }

        let resolved: Vec<SocketAddr> = tokio::net::lookup_host((host, port))
            .await
            .map_err(|e| format!("dns lookup {host}:{port}: {e}"))?
            .collect();

        if resolved.is_empty() {
            return Err(format!("dns lookup {host}:{port}: no addresses"));
        }

        let mut sorted = resolved;
        sorted.sort_by_key(|a| if a.is_ipv4() { 0 } else { 1 });

        self.dns_cache.insert(
            cache_key,
            CachedDns {
                addrs: sorted.clone(),
                expires_at: now + DNS_TTL,
            },
        );
        Ok(sorted)
    }
}
