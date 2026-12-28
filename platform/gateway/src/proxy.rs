use crate::auth::{check_global_ingress, enforce_route_gates, GateRejection, JwtClaims};
use crate::config::{non_empty_env, CompiledConfig, CompiledRoute, LimitBy, PassiveHealthPolicy};
use crate::crypto::{encrypt_response_body, should_exempt_path};
use crate::redis_store::RedisStore;
use crate::router::{match_route, rewrite_upstream_uri};
use crate::upstream::UpstreamResolver;
use arc_swap::ArcSwap;
use async_trait::async_trait;
use bytes::Bytes;
use pingora_core::upstreams::peer::HttpPeer;
use pingora_core::{Error, ErrorSource, ErrorType, Result};
use pingora_http::{RequestHeader, ResponseHeader};
use pingora_proxy::{ProxyHttp, Session};
use std::collections::HashMap;
use std::io::Write;
use std::net::{IpAddr, SocketAddr};
use std::sync::Arc;
use std::time::{Duration, Instant};

const INTERNAL_READY_PATH: &str = "/__pf_ready";

/// Path prefixes whose following segment may carry guest order tokens / checkout sessions / secrets.
const SENSITIVE_PATH_PREFIXES: &[&str] = &[
    "orders",
    "order",
    "track",
    "checkout",
    "pay",
    "payment",
    "session",
    "sessions",
    "reset",
    "verify",
    "invite",
    "invitations",
    "token",
    "tokens",
    "callback",
    "receipt",
    "guest",
];

/// CIDR entry for explicit `PF_TRUSTED_PROXIES` / `KONG_TRUSTED_IPS` parsing.
#[derive(Debug, Clone)]
pub struct TrustedCidr {
    addr: IpAddr,
    prefix_len: u8,
}

impl TrustedCidr {
    pub fn parse(raw: &str) -> Option<Self> {
        let trimmed = raw.trim();
        if trimmed.is_empty() {
            return None;
        }
        if let Some((ip_s, len_s)) = trimmed.split_once('/') {
            let addr: IpAddr = ip_s.trim().parse().ok()?;
            let max_bits = match addr {
                IpAddr::V4(_) => 32,
                IpAddr::V6(_) => 128,
            };
            let prefix_len: u8 = len_s.trim().parse().ok()?;
            if prefix_len > max_bits {
                return None;
            }
            Some(Self { addr, prefix_len })
        } else {
            let addr: IpAddr = trimmed.parse().ok()?;
            let prefix_len = match addr {
                IpAddr::V4(_) => 32,
                IpAddr::V6(_) => 128,
            };
            Some(Self { addr, prefix_len })
        }
    }

    pub fn contains(&self, ip: IpAddr) -> bool {
        let net_canon = self.addr.to_canonical();
        let cand_canon = ip.to_canonical();
        match (net_canon, cand_canon) {
            (IpAddr::V4(net), IpAddr::V4(cand)) => {
                // Adjust prefix_len if original CIDR was IPv4-mapped IPv6 (`::ffff:a.b.c.d/120`)
                let v4_prefix = if matches!(self.addr, IpAddr::V6(_)) {
                    self.prefix_len.saturating_sub(96)
                } else {
                    self.prefix_len
                };
                if v4_prefix == 0 {
                    return true;
                }
                let mask = u32::MAX.checked_shl(32 - v4_prefix as u32).unwrap_or(0);
                (u32::from(net) & mask) == (u32::from(cand) & mask)
            }
            (IpAddr::V6(net), IpAddr::V6(cand)) => {
                if self.prefix_len == 0 {
                    return true;
                }
                let mask = u128::MAX
                    .checked_shl(128 - self.prefix_len as u32)
                    .unwrap_or(0);
                (u128::from(net) & mask) == (u128::from(cand) & mask)
            }
            _ => false,
        }
    }
}

/// Redact sensitive capability tokens, guest order IDs, checkout sessions, and query strings
/// before emitting any access log or framework error summary.
pub fn redact_uri_for_log(normalized_path: &str) -> String {
    let path_only = normalized_path.split('?').next().unwrap_or("/");
    let mut out = String::with_capacity(path_only.len());
    let mut redact_next = false;

    for seg in path_only.split('/') {
        if seg.is_empty() {
            continue;
        }
        out.push('/');
        let low = seg.to_ascii_lowercase();
        if redact_next || looks_like_capability_token(seg) {
            out.push_str("<redacted>");
            redact_next = false;
        } else {
            out.push_str(seg);
            redact_next = SENSITIVE_PATH_PREFIXES.contains(&low.as_str());
        }
    }

    if out.is_empty() {
        out.push('/');
    }
    out
}

fn looks_like_capability_token(seg: &str) -> bool {
    let len = seg.len();
    // Long opaque tokens (base64url, signed guest tokens, JWTs)
    if len >= 24 && seg.chars().all(|c| c.is_ascii_alphanumeric() || matches!(c, '-' | '_' | '.')) {
        let has_digit = seg.bytes().any(|b| b.is_ascii_digit());
        let has_alpha = seg.bytes().any(|b| b.is_ascii_alphabetic());
        if has_digit && has_alpha {
            return true;
        }
    }
    // Pure hex >= 16 chars (e.g. session/order hashes)
    if len >= 16 && seg.bytes().all(|b| b.is_ascii_hexdigit()) {
        return true;
    }
    // UUID format 8-4-4-4-12
    if len == 36
        && seg.as_bytes()[8] == b'-'
        && seg.as_bytes()[13] == b'-'
        && seg.as_bytes()[18] == b'-'
        && seg.as_bytes()[23] == b'-'
    {
        return true;
    }
    false
}

/// Validate the raw HTTP request-target bytes (Pingora 0.9.1 preserves raw request targets
/// separately from `req.uri`, so checking both prevents absolute-form / authority smuggling).
pub fn validate_raw_request_target(req: &RequestHeader) -> Result<(), GateRejection> {
    if req.uri.scheme().is_some() || req.uri.authority().is_some() {
        return Err(GateRejection::new(400, "absolute-form URI forbidden"));
    }
    let raw = req.raw_path();
    if raw.is_empty() || raw[0] != b'/' {
        return Err(GateRejection::new(400, "origin-form request target required"));
    }
    if raw.iter().any(|&b| b <= 0x20 || b == 0x7f) {
        return Err(GateRejection::new(400, "invalid request target"));
    }
    // Reject scheme-like targets even if Pingora parsed a slash suffix
    if let Ok(raw_str) = std::str::from_utf8(raw) {
        let path_part = raw_str.split('?').next().unwrap_or(raw_str);
        if path_part.contains("://") {
            return Err(GateRejection::new(400, "absolute-form URI forbidden"));
        }
    }
    Ok(())
}

pub struct PlatfarmGateway {
    pub config: Arc<ArcSwap<CompiledConfig>>,
    pub redis: RedisStore,
    pub resolver: UpstreamResolver,
    pub trusted_proxies: Arc<Vec<TrustedCidr>>,
    pub real_ip_header: Option<String>,
}

pub struct RequestCtx {
    pub started_at: Instant,
    pub config_snap: Arc<CompiledConfig>,
    pub normalized_path: String,
    pub raw_query: Option<String>,
    pub matched_route: Option<Arc<CompiledRoute>>,
    pub matched_prefix_len: usize,
    pub cookie_bearer: Option<String>,
    pub claims: Option<JwtClaims>,
    pub obo_claims: Option<JwtClaims>,
    pub trusted_app_key: Option<String>,
    pub request_id: String,
    pub peer_ip: String,
    pub client_ip: String,
    pub from_trusted_proxy: bool,
    pub forwarded_proto: String,
    pub forwarded_host: Option<String>,
    pub rate_limit_headers: Option<(u64, u64)>,
    pub upstream_target_key: Option<String>,
    pub current_addr: Option<SocketAddr>,
    pub tried_addrs: Vec<SocketAddr>,
    pub connect_retries: u32,
    pub encrypt_response: bool,
    pub encrypt_token_id: Option<String>,
    pub encrypt_secret: Option<String>,
    pub encrypt_buf: Vec<u8>,
    pub short_circuit_status: Option<u16>,
    pub suppress_access_log: bool,
}

impl PlatfarmGateway {
    pub fn new(config: Arc<ArcSwap<CompiledConfig>>) -> Self {
        // Treat empty `PF_*` variables as unset so `KONG_*` fallbacks work behind Nginx/Compose
        let trusted_raw = non_empty_env(&["PF_TRUSTED_PROXIES", "KONG_TRUSTED_IPS"])
            .unwrap_or_default();
        let trusted_proxies: Vec<TrustedCidr> = trusted_raw
            .split(',')
            .filter_map(TrustedCidr::parse)
            .collect();
        let real_ip_header = non_empty_env(&["PF_REAL_IP_HEADER", "KONG_REAL_IP_HEADER"])
            .map(|s| s.to_ascii_lowercase());

        log::info!(
            "pf-gateway proxy config: trusted_proxies={}, real_ip_header={:?}",
            trusted_proxies.len(),
            real_ip_header
        );

        Self {
            config,
            redis: RedisStore::new(),
            resolver: UpstreamResolver::new(),
            trusted_proxies: Arc::new(trusted_proxies),
            real_ip_header,
        }
    }

    fn is_trusted_proxy(&self, ip: IpAddr) -> bool {
        self.trusted_proxies.iter().any(|cidr| cidr.contains(ip))
    }

    pub fn resolve_client_ip(
        &self,
        peer_ip: Option<IpAddr>,
        headers: &HashMap<String, String>,
    ) -> (String, bool) {
        let Some(peer) = peer_ip else {
            return ("127.0.0.1".to_string(), false);
        };
        if !self.is_trusted_proxy(peer) {
            return (peer.to_string(), false);
        }

        // 1. Explicit real-IP header (e.g. `X-Real-IP` set by Nginx edge)
        if let Some(hdr_name) = &self.real_ip_header {
            if hdr_name != "x-forwarded-for" {
                if let Some(val) = headers.get(hdr_name) {
                    if let Ok(ip) = val.trim().parse::<IpAddr>() {
                        return (ip.to_string(), true);
                    }
                }
            }
        }

        // 2. Walk X-Forwarded-For from right to left, skipping configured trusted proxies
        if let Some(xff) = headers.get("x-forwarded-for") {
            let mut candidate: Option<IpAddr> = None;
            for part in xff.rsplit(',') {
                let Ok(ip) = part.trim().parse::<IpAddr>() else {
                    break;
                };
                candidate = Some(ip);
                if !self.is_trusted_proxy(ip) {
                    return (ip.to_string(), true);
                }
            }
            if let Some(ip) = candidate {
                return (ip.to_string(), true);
            }
        }

        (peer.to_string(), true)
    }

    fn passive_policy<'a>(&self, cfg: &'a CompiledConfig, route: &CompiledRoute) -> PassiveHealthPolicy {
        cfg.upstreams
            .get(&route.upstream_host)
            .map(|u| u.passive.clone())
            .unwrap_or_default()
    }

    async fn send_json_rejection(
        session: &mut Session,
        ctx: &mut RequestCtx,
        rej: GateRejection,
    ) -> Result<bool> {
        let body = rej.json_body();
        let mut resp = ResponseHeader::build(rej.status, Some(4))?;
        resp.insert_header("Content-Type", "application/json; charset=utf-8")?;
        resp.insert_header("Content-Length", body.len().to_string())?;
        if let Some((limit, remaining)) = ctx.rate_limit_headers {
            resp.insert_header("X-RateLimit-Limit-Minute", limit.to_string())?;
            resp.insert_header("X-RateLimit-Remaining-Minute", remaining.to_string())?;
        }
        ctx.short_circuit_status = Some(rej.status);
        session.write_response_header(Box::new(resp), false).await?;
        session
            .write_response_body(Some(Bytes::from(body)), true)
            .await?;
        Ok(true)
    }
}

#[async_trait]
impl ProxyHttp for PlatfarmGateway {
    type CTX = RequestCtx;

    fn new_ctx(&self) -> Self::CTX {
        RequestCtx {
            started_at: Instant::now(),
            config_snap: self.config.load_full(),
            normalized_path: "/".to_string(),
            raw_query: None,
            matched_route: None,
            matched_prefix_len: 0,
            cookie_bearer: None,
            claims: None,
            obo_claims: None,
            trusted_app_key: None,
            request_id: String::new(),
            peer_ip: String::new(),
            client_ip: String::new(),
            from_trusted_proxy: false,
            forwarded_proto: "http".to_string(),
            forwarded_host: None,
            rate_limit_headers: None,
            upstream_target_key: None,
            current_addr: None,
            tried_addrs: Vec::new(),
            connect_retries: 0,
            encrypt_response: false,
            encrypt_token_id: None,
            encrypt_secret: None,
            encrypt_buf: Vec::new(),
            short_circuit_status: None,
            suppress_access_log: false,
        }
    }

    fn request_summary(&self, session: &Session, ctx: &Self::CTX) -> String {
        let method = session.req_header().method.as_str();
        let route_name = ctx
            .matched_route
            .as_ref()
            .map(|r| r.name.as_str())
            .unwrap_or("-");
        let safe_uri = redact_uri_for_log(&ctx.normalized_path);
        format!("method={method} route={route_name} uri={safe_uri}")
    }

    async fn request_filter(&self, session: &mut Session, ctx: &mut Self::CTX) -> Result<bool> {
        let req = session.req_header();
        let method = req.method.as_str().to_string();

        // Loopback-only data-plane readiness probe for Docker healthcheck (`pf-gateway health`)
        let peer_ip_opt = session
            .client_addr()
            .and_then(|a| a.as_inet())
            .map(|s| s.ip());
        if method == "GET"
            && req.uri.path() == INTERNAL_READY_PATH
            && peer_ip_opt.map(|ip| ip.is_loopback()).unwrap_or(false)
        {
            ctx.suppress_access_log = true;
            let body = serde_json::json!({
                "status": "ready",
                "routes": ctx.config_snap.routes.len(),
            })
            .to_string()
            .into_bytes();
            let mut resp = ResponseHeader::build(200, Some(3))?;
            resp.insert_header("Content-Type", "application/json; charset=utf-8")?;
            resp.insert_header("Content-Length", body.len().to_string())?;
            ctx.short_circuit_status = Some(200);
            session.write_response_header(Box::new(resp), false).await?;
            session
                .write_response_body(Some(Bytes::from(body)), true)
                .await?;
            return Ok(true);
        }

        // Strict raw request-target validation (prevents Pingora 0.9.1 absolute-form target smuggling)
        if let Err(rej) = validate_raw_request_target(req) {
            return Self::send_json_rejection(session, ctx, rej).await;
        }
        let raw_path = req.uri.path().to_string();
        ctx.raw_query = req.uri.query().map(|q| q.to_string());

        // Collect lowercase headers; reject duplicate security-sensitive auth/OBO headers
        let mut headers_map: HashMap<String, String> = HashMap::new();
        for (name, val) in req.headers.iter() {
            if let Ok(s) = val.to_str() {
                let key = name.as_str().to_ascii_lowercase();
                if matches!(key.as_str(), "authorization" | "x-pf-user-token")
                    && headers_map.contains_key(&key)
                {
                    return Self::send_json_rejection(
                        session,
                        ctx,
                        GateRejection::new(400, "duplicate auth header"),
                    )
                    .await;
                }
                headers_map
                    .entry(key.clone())
                    .and_modify(|existing| {
                        if key == "cookie" {
                            existing.push_str("; ");
                        } else {
                            existing.push_str(", ");
                        }
                        existing.push_str(s);
                    })
                    .or_insert_with(|| s.to_string());
            }
        }

        ctx.request_id = headers_map
            .get("x-request-id")
            .cloned()
            .unwrap_or_default();

        ctx.peer_ip = peer_ip_opt
            .map(|ip| ip.to_string())
            .unwrap_or_else(|| "127.0.0.1".to_string());
        let (client_ip, from_trusted_proxy) = self.resolve_client_ip(peer_ip_opt, &headers_map);
        ctx.client_ip = client_ip;
        ctx.from_trusted_proxy = from_trusted_proxy;

        // Compute validated forwarded proto & host from rightmost trusted proxy hop
        ctx.forwarded_proto = if from_trusted_proxy {
            headers_map
                .get("x-forwarded-proto")
                .and_then(|s| s.rsplit(',').next())
                .map(|s| s.trim().to_ascii_lowercase())
                .filter(|s| s == "http" || s == "https")
                .unwrap_or_else(|| "http".to_string())
        } else {
            "http".to_string()
        };
        ctx.forwarded_host = if from_trusted_proxy {
            headers_map
                .get("x-forwarded-host")
                .and_then(|s| s.rsplit(',').next())
                .map(|s| s.trim().to_string())
                .filter(|s| !s.is_empty())
                .or_else(|| headers_map.get("host").cloned())
        } else {
            headers_map.get("host").cloned()
        };

        // 1. Global ingress guard: path validation + normalization + Cookie `pf_access` -> Bearer + CSRF
        let normalized_path =
            match check_global_ingress(&raw_path, &method, &headers_map, from_trusted_proxy) {
                Ok((norm, cookie_bearer)) => {
                    if let Some(bearer) = cookie_bearer {
                        headers_map.insert("authorization".to_string(), bearer.clone());
                        ctx.cookie_bearer = Some(bearer);
                    }
                    norm
                }
                Err(rej) => return Self::send_json_rejection(session, ctx, rej).await,
            };
        ctx.normalized_path = normalized_path.clone();

        // 2. Match route using Kong 3.x precedence on the normalized path
        let Some(matched) = match_route(
            &ctx.config_snap.routes,
            &method,
            &normalized_path,
            &headers_map,
        ) else {
            return Self::send_json_rejection(
                session,
                ctx,
                GateRejection::new(404, "no Route matched with those values"),
            )
            .await;
        };

        ctx.matched_route = Some(Arc::clone(&matched.route));
        ctx.matched_prefix_len = matched.matched_prefix_len;

        // 3. RS256 JWT + strict tokenType allowlist + open_scope / service_call / admin_role / OBO gates
        let auth_hdr = headers_map.get("authorization").map(|s| s.as_str());
        let obo_hdr = headers_map.get("x-pf-user-token").map(|s| s.as_str());
        match enforce_route_gates(
            &matched.route,
            &method,
            auth_hdr,
            obo_hdr,
            &ctx.config_snap.jwt_keys,
        ) {
            Ok(outcome) => {
                ctx.claims = outcome.claims;
                ctx.obo_claims = outcome.obo_claims;
                ctx.trusted_app_key = outcome.trusted_app_key;
            }
            Err(rej) => return Self::send_json_rejection(session, ctx, rej).await,
        }

        // 4. Redis revocation check (verified access token + verified service OBO `X-PF-User-Token`)
        if matched.route.check_revocation {
            if let Some(claims) = &ctx.claims {
                if let Err(rej) = self
                    .redis
                    .check_revocation(
                        ctx.config_snap.redis.as_ref(),
                        claims,
                        ctx.obo_claims.as_ref(),
                    )
                    .await
                {
                    return Self::send_json_rejection(session, ctx, rej).await;
                }
            }
        }

        // 5. Rate limiting (Redis atomic Lua or local fallback; IP or trusted X-PF-App-Key header)
        if let Some(rl) = &matched.route.rate_limit {
            let header_val = match &rl.limit_by {
                LimitBy::Ip => None,
                LimitBy::Header(h) => {
                    if h == "x-pf-app-key" {
                        ctx.trusted_app_key.as_deref()
                    } else {
                        headers_map.get(h).map(|s| s.as_str())
                    }
                }
            };
            let (allowed, limit, remaining) = self
                .redis
                .check_rate_limit(&matched.route.name, rl, &ctx.client_ip, header_val)
                .await;
            ctx.rate_limit_headers = Some((limit, remaining));
            if !allowed {
                return Self::send_json_rejection(
                    session,
                    ctx,
                    GateRejection::new(429, "API rate limit exceeded"),
                )
                .await;
            }
        }

        Ok(false)
    }

    async fn upstream_peer(
        &self,
        _session: &mut Session,
        ctx: &mut Self::CTX,
    ) -> Result<Box<HttpPeer>> {
        let route = ctx.matched_route.as_ref().ok_or_else(|| {
            Error::explain(
                ErrorType::InternalError,
                "upstream_peer called without matched route",
            )
        })?;

        let (addr, sni, use_tls, target_key) = self
            .resolver
            .select_peer(&ctx.config_snap, route, &ctx.tried_addrs)
            .await
            .map_err(|e| Error::explain(ErrorType::ConnectError, e))?;

        ctx.upstream_target_key = Some(target_key);
        ctx.current_addr = Some(addr);
        ctx.tried_addrs.push(addr);

        let mut peer = Box::new(HttpPeer::new(addr, use_tls, sni));
        peer.options.connection_timeout = Some(Duration::from_secs(2));
        peer.options.total_connection_timeout = Some(Duration::from_secs(3));
        peer.options.read_timeout = Some(Duration::from_secs(120));
        peer.options.write_timeout = Some(Duration::from_secs(60));
        Ok(peer)
    }

    async fn upstream_request_filter(
        &self,
        _session: &mut Session,
        upstream_request: &mut RequestHeader,
        ctx: &mut Self::CTX,
    ) -> Result<()> {
        let Some(route) = ctx.matched_route.as_ref() else {
            return Ok(());
        };

        // 1. Forward normalized path with `strip_path` & `base_path` applied
        let new_uri_str = rewrite_upstream_uri(
            &ctx.normalized_path,
            ctx.raw_query.as_deref(),
            ctx.matched_prefix_len,
            route.strip_path,
            &route.upstream_base_path,
        );
        let parsed = new_uri_str.parse::<http::Uri>().map_err(|e| {
            Error::explain(
                ErrorType::InvalidHTTPHeader,
                format!("invalid rewritten uri: {e}"),
            )
        })?;
        upstream_request.set_uri(parsed);

        // 2. Always strip client-forged X-PF-App-Key, then inject trusted value if present
        upstream_request.remove_header("X-PF-App-Key");
        if let Some(ak) = &ctx.trusted_app_key {
            if !ak.is_empty() {
                upstream_request.insert_header("X-PF-App-Key", ak)?;
            }
        }

        // 3. Propagate Cookie-converted Authorization header to upstream
        if let Some(bearer) = &ctx.cookie_bearer {
            upstream_request.insert_header("Authorization", bearer)?;
        }

        // 4. Reconstruct forwarding headers cleanly as the SINGLE validated `client_ip` so BOTH
        //    leftmost XFF readers (gameSites auth) AND rightmost XFF readers (platfarm auth) agree!
        //    Always strip unvalidated `True-Client-IP` & `Forwarded`; strip `CF-Connecting-IP` unless trusted.
        upstream_request.remove_header("True-Client-IP");
        upstream_request.remove_header("Forwarded");
        if !ctx.from_trusted_proxy {
            upstream_request.remove_header("CF-Connecting-IP");
        }
        upstream_request.insert_header("X-Forwarded-For", &ctx.client_ip)?;
        upstream_request.insert_header("X-Real-IP", &ctx.client_ip)?;
        upstream_request.insert_header("X-Forwarded-Proto", &ctx.forwarded_proto)?;

        if let Some(xfh) = &ctx.forwarded_host {
            upstream_request.insert_header("X-Forwarded-Host", xfh)?;
        } else {
            upstream_request.remove_header("X-Forwarded-Host");
        }

        // 5. Match Kong 3.9 `preserve_host: false` upstream Host header semantics
        if !route.preserve_host {
            let default_port = if route.upstream_scheme == "https" { 443 } else { 80 };
            let upstream_host_hdr = if route.upstream_port == default_port {
                route.upstream_host.clone()
            } else {
                format!("{}:{}", route.upstream_host, route.upstream_port)
            };
            upstream_request.insert_header("Host", upstream_host_hdr)?;
        }

        // 6. If response encryption is configured, force uncompressed upstream JSON
        if route.response_crypto.is_some() {
            upstream_request.insert_header("Accept-Encoding", "identity")?;
        }

        Ok(())
    }

    async fn response_filter(
        &self,
        session: &mut Session,
        upstream_response: &mut ResponseHeader,
        ctx: &mut Self::CTX,
    ) -> Result<()> {
        if let Some((limit, remaining)) = ctx.rate_limit_headers {
            upstream_response.insert_header("X-RateLimit-Limit-Minute", limit.to_string())?;
            upstream_response.insert_header("X-RateLimit-Remaining-Minute", remaining.to_string())?;
        }

        let Some(route) = ctx.matched_route.as_ref() else {
            return Ok(());
        };

        // Update passive HTTP health tracking based on upstream response status
        let status = upstream_response.status.as_u16();
        if let Some(key) = &ctx.upstream_target_key {
            let passive = self.passive_policy(&ctx.config_snap, route);
            if passive.http_statuses.contains(&status) {
                self.resolver
                    .record_http_failure(key, ctx.current_addr, &passive);
            } else {
                self.resolver.record_success(key, ctx.current_addr);
            }
        }

        let Some(crypto_policy) = &route.response_crypto else {
            return Ok(());
        };

        // Never encrypt HEAD responses (no body) or non-2xx / non-JSON / exempt responses
        if session.req_header().method == http::Method::HEAD {
            return Ok(());
        }
        if !(200..300).contains(&status) {
            return Ok(());
        }
        let ct = upstream_response
            .headers
            .get("content-type")
            .and_then(|v| v.to_str().ok())
            .unwrap_or("");
        if !ct.to_ascii_lowercase().contains("json") {
            return Ok(());
        }
        if should_exempt_path(&ctx.normalized_path, &crypto_policy.exempt_paths) {
            return Ok(());
        }

        if let Some(claims) = &ctx.claims {
            if claims.token_type.as_deref() == Some("access") {
                if let Some(kid) = claims.effective_token_id() {
                    // Fail closed if upstream still returned compressed encoding on an encrypted route
                    if let Some(ce) = upstream_response
                        .headers
                        .get("content-encoding")
                        .and_then(|v| v.to_str().ok())
                    {
                        let ce_trimmed = ce.trim();
                        if !ce_trimmed.is_empty() && !ce_trimmed.eq_ignore_ascii_case("identity") {
                            return Err(Error::explain(
                                ErrorType::InternalError,
                                format!(
                                    "refusing plaintext bypass: upstream returned Content-Encoding '{ce_trimmed}' on encrypted route '{}'",
                                    route.name
                                ),
                            ));
                        }
                    }

                    ctx.encrypt_response = true;
                    ctx.encrypt_token_id = Some(kid.to_string());
                    ctx.encrypt_secret = Some(crypto_policy.secret.clone());
                    upstream_response.insert_header("X-PF-Encrypted", "1")?;
                    upstream_response.remove_header("Content-Length");
                    if session.req_header().version == http::Version::HTTP_11 {
                        upstream_response.insert_header("Transfer-Encoding", "chunked")?;
                    }
                }
            }
        }

        Ok(())
    }

    fn response_body_filter(
        &self,
        _session: &mut Session,
        body: &mut Option<Bytes>,
        end_of_stream: bool,
        ctx: &mut Self::CTX,
    ) -> Result<Option<Duration>> {
        if !ctx.encrypt_response {
            return Ok(None);
        }

        if let Some(chunk) = body.take() {
            const MAX_ENCRYPT_BODY: usize = 16 * 1024 * 1024;
            if ctx.encrypt_buf.len().saturating_add(chunk.len()) > MAX_ENCRYPT_BODY {
                return Err(Error::explain(
                    ErrorType::InternalError,
                    "encrypted response body exceeds 16 MiB cap",
                ));
            }
            ctx.encrypt_buf.extend_from_slice(&chunk);
        }

        if !end_of_stream {
            return Ok(None);
        }

        let plain = std::mem::take(&mut ctx.encrypt_buf);
        let (Some(secret), Some(kid)) = (&ctx.encrypt_secret, &ctx.encrypt_token_id) else {
            return Err(Error::explain(
                ErrorType::InternalError,
                "missing encryption context",
            ));
        };
        let enc = encrypt_response_body(secret, kid, &plain)
            .map_err(|e| Error::explain(ErrorType::InternalError, e))?;
        *body = Some(Bytes::from(enc));
        Ok(None)
    }

    /// Passive failover on TCP connect failure/timeout: distinguish timeouts vs TCP failures & retry.
    fn fail_to_connect(
        &self,
        _session: &mut Session,
        _peer: &HttpPeer,
        ctx: &mut Self::CTX,
        mut e: Box<Error>,
    ) -> Box<Error> {
        if let (Some(key), Some(route)) = (&ctx.upstream_target_key, &ctx.matched_route) {
            let passive = self.passive_policy(&ctx.config_snap, route);
            if matches!(
                e.etype,
                ErrorType::ConnectTimedout | ErrorType::ReadTimedout | ErrorType::WriteTimedout
            ) {
                self.resolver
                    .record_timeout_failure(key, ctx.current_addr, &passive);
            } else {
                self.resolver
                    .record_tcp_failure(key, ctx.current_addr, &passive);
            }
        }
        let max_retries = ctx.matched_route.as_ref().map(|r| r.retries).unwrap_or(0);
        ctx.connect_retries = ctx.connect_retries.saturating_add(1);
        if ctx.connect_retries <= max_retries {
            e.set_retry(true);
        }
        e
    }

    fn error_while_proxy(
        &self,
        peer: &HttpPeer,
        session: &mut Session,
        e: Box<Error>,
        ctx: &mut Self::CTX,
        client_reused: bool,
    ) -> Box<Error> {
        if e.esource == ErrorSource::Upstream {
            if let (Some(key), Some(route)) = (&ctx.upstream_target_key, &ctx.matched_route) {
                let passive = self.passive_policy(&ctx.config_snap, route);
                if matches!(
                    e.etype,
                    ErrorType::ConnectTimedout | ErrorType::ReadTimedout | ErrorType::WriteTimedout
                ) {
                    self.resolver
                        .record_timeout_failure(key, ctx.current_addr, &passive);
                } else {
                    self.resolver
                        .record_tcp_failure(key, ctx.current_addr, &passive);
                }
            }
        }
        let mut e = e.more_context(format!("Peer: {peer}"));
        if !session.req_header().method.is_idempotent()
            || session.as_ref().retry_buffer_truncated()
        {
            e.set_retry(false);
        } else {
            e.retry.decide_reuse(client_reused);
        }
        e
    }

    async fn logging(&self, session: &mut Session, e: Option<&Error>, ctx: &mut Self::CTX) {
        if ctx.suppress_access_log {
            return;
        }
        let status = ctx
            .short_circuit_status
            .or_else(|| session.response_written().map(|r| r.status.as_u16()))
            .unwrap_or(502);

        let route_name = ctx
            .matched_route
            .as_ref()
            .map(|r| r.name.as_str())
            .unwrap_or("");
        let service_name = ctx
            .matched_route
            .as_ref()
            .map(|r| r.service_name.as_str())
            .unwrap_or("");

        // Redact guest order tokens / checkout sessions and omit query strings
        let redacted_uri = redact_uri_for_log(&ctx.normalized_path);

        let log_line = serde_json::json!({
            "pf_app_key": ctx.trusted_app_key.as_deref().unwrap_or(""),
            "pf_request_id": ctx.request_id,
            "route": { "name": route_name },
            "service": { "name": service_name },
            "request": {
                "method": session.req_header().method.as_str(),
                "uri": redacted_uri,
            },
            "response": { "status": status },
            "client_ip": ctx.client_ip,
            "latencies": {
                "request": ctx.started_at.elapsed().as_millis() as u64
            },
            "error": e.map(|err| err.etype.as_str()),
        });
        let mut out = std::io::stdout().lock();
        let _ = writeln!(out, "{log_line}");
    }
}
