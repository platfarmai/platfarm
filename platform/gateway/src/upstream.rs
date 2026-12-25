use crate::config::{CompiledConfig, CompiledRoute};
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

#[derive(Clone)]
pub struct UpstreamResolver {
    dns_cache: Arc<DashMap<(String, u16), CachedDns>>,
    rr_counters: Arc<DashMap<String, Arc<AtomicUsize>>>,
    unhealthy_until: Arc<DashMap<String, Instant>>,
}

impl UpstreamResolver {
    pub fn new() -> Self {
        Self {
            dns_cache: Arc::new(DashMap::new()),
            rr_counters: Arc::new(DashMap::new()),
            unhealthy_until: Arc::new(DashMap::new()),
        }
    }

    /// Resolve a route's upstream target `(SocketAddr, sni_host, use_tls, target_key)`.
    /// Supports both single-host Docker DNS (5s TTL matching `KONG_DNS_VALID_TTL=5`)
    /// and multi-target weighted round-robin `upstreams[]` with passive failure cooldown.
    pub async fn select_peer(
        &self,
        cfg: &CompiledConfig,
        route: &CompiledRoute,
    ) -> Result<(SocketAddr, String, bool, String), String> {
        let use_tls = route.upstream_scheme == "https";
        let (target_host, target_port, sni) =
            if let Some(up) = cfg.upstreams.get(&route.upstream_host) {
                let now = Instant::now();
                let mut healthy_indices: Vec<(usize, u32)> = Vec::with_capacity(up.targets.len());
                for (i, t) in up.targets.iter().enumerate() {
                    let key = format!("{}:{}", t.host, t.port);
                    let is_down = self
                        .unhealthy_until
                        .get(&key)
                        .map(|exp| *exp > now)
                        .unwrap_or(false);
                    if !is_down {
                        healthy_indices.push((i, t.weight.max(1)));
                    }
                }

                // If every target is cooling down, fall back to full list so we can probe recovery
                let pool: Vec<(usize, u32)> = if healthy_indices.is_empty() {
                    up.targets
                        .iter()
                        .enumerate()
                        .map(|(i, t)| (i, t.weight.max(1)))
                        .collect()
                } else {
                    healthy_indices
                };

                let total_weight: u64 = pool.iter().map(|(_, w)| *w as u64).sum::<u64>().max(1);
                let counter = self
                    .rr_counters
                    .entry(up.name.clone())
                    .or_insert_with(|| Arc::new(AtomicUsize::new(0)))
                    .clone();
                let ticket = (counter.fetch_add(1, Ordering::Relaxed) as u64) % total_weight;
                let mut acc = 0u64;
                let mut chosen_idx = pool[0].0;
                for (idx, w) in &pool {
                    acc += *w as u64;
                    if ticket < acc {
                        chosen_idx = *idx;
                        break;
                    }
                }
                let chosen = &up.targets[chosen_idx];
                (chosen.host.clone(), chosen.port, route.upstream_host.clone())
            } else {
                (
                    route.upstream_host.clone(),
                    route.upstream_port,
                    route.upstream_host.clone(),
                )
            };

        let target_key = format!("{target_host}:{target_port}");
        let addr = self.resolve_addr(&target_host, target_port).await?;
        Ok((addr, sni, use_tls, target_key))
    }

    pub fn mark_unhealthy(&self, target_key: &str) {
        self.unhealthy_until
            .insert(target_key.to_string(), Instant::now() + UNHEALTHY_COOLDOWN);
    }

    async fn resolve_addr(&self, host: &str, port: u16) -> Result<SocketAddr, String> {
        if let Ok(ip) = host.parse::<std::net::IpAddr>() {
            return Ok(SocketAddr::new(ip, port));
        }

        let cache_key = (host.to_string(), port);
        let now = Instant::now();
        if let Some(entry) = self.dns_cache.get(&cache_key) {
            if entry.expires_at > now && !entry.addrs.is_empty() {
                let idx = self
                    .rr_counters
                    .entry(format!("dns:{host}:{port}"))
                    .or_insert_with(|| Arc::new(AtomicUsize::new(0)))
                    .fetch_add(1, Ordering::Relaxed);
                return Ok(entry.addrs[idx % entry.addrs.len()]);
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

        // Prefer IPv4 addresses first inside Docker bridge networks
        let mut sorted = resolved;
        sorted.sort_by_key(|a| if a.is_ipv4() { 0 } else { 1 });

        let idx = self
            .rr_counters
            .entry(format!("dns:{host}:{port}"))
            .or_insert_with(|| Arc::new(AtomicUsize::new(0)))
            .fetch_add(1, Ordering::Relaxed);
        let chosen = sorted[idx % sorted.len()];
        self.dns_cache.insert(
            cache_key,
            CachedDns {
                addrs: sorted,
                expires_at: now + DNS_TTL,
            },
        );
        Ok(chosen)
    }
}
