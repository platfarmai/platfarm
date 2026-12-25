use crate::auth::{check_global_ingress, enforce_route_gates, GateRejection, JwtClaims};
use crate::config::{CompiledConfig, CompiledRoute, LimitBy};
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
use std::net::IpAddr;
use std::sync::Arc;
use std::time::{Duration, Instant};

/// CIDR entry for explicit `PF_TRUSTED_PROXIES` parsing (default: empty = trust no client-supplied XFF/X-Real-IP).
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
        match (self.addr, ip) {
            (IpAddr::V4(net), IpAddr::V4(cand)) => {
                if self.prefix_len == 0 {
                    return true;
                }
                let mask = u32::MAX.checked_shl(32 - self.prefix_len as u32).unwrap_or(0);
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
    pub trusted_app_key: Option<String>,
    pub request_id: String,
    pub peer_ip: String,
    pub client_ip: String,
    pub from_trusted_proxy: bool,
    pub rate_limit_headers: Option<(u64, u64)>,
    pub upstream_target_key: Option<String>,
    pub connect_retries: u32,
    pub encrypt_response: bool,
    pub encrypt_token_id: Option<String>,
    pub encrypt_secret: Option<String>,
    pub encrypt_buf: Vec<u8>,
    pub short_circuit_status: Option<u16>,
}

impl PlatfarmGateway {
    pub fn new(config: Arc<ArcSwap<CompiledConfig>>) -> Self {
        let trusted_raw = std::env::var("PF_TRUSTED_PROXIES")
            .or_else(|_| std::env::var("KONG_TRUSTED_IPS"))
            .unwrap_or_default();
        let trusted_proxies: Vec<TrustedCidr> = trusted_raw
            .split(',')
            .filter_map(TrustedCidr::parse)
            .collect();
        let real_ip_header = std::env::var("PF_REAL_IP_HEADER")
            .or_else(|_| std::env::var("KONG_REAL_IP_HEADER"))
            .ok()
            .map(|s| s.trim().to_ascii_lowercase())
            .filter(|s| !s.is_empty());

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

    fn resolve_client_ip(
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
            trusted_app_key: None,
            request_id: String::new(),
            peer_ip: String::new(),
            client_ip: String::new(),
            from_trusted_proxy: false,
            rate_limit_headers: None,
            upstream_target_key: None,
            connect_retries: 0,
            encrypt_response: false,
            encrypt_token_id: None,
            encrypt_secret: None,
            encrypt_buf: Vec::new(),
            short_circuit_status: None,
        }
    }

    async fn request_filter(&self, session: &mut Session, ctx: &mut Self::CTX) -> Result<bool> {
        let req = session.req_header();
        let method = req.method.as_str().to_string();

        // Reject absolute-form URIs that don't start with '/' to prevent authority/path confusion
        if req.uri.scheme().is_some() || req.uri.authority().is_some() {
            return Self::send_json_rejection(
                session,
                ctx,
                GateRejection::new(400, "absolute-form URI forbidden"),
            )
            .await;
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

        let peer_ip_opt = session
            .client_addr()
            .and_then(|a| a.as_inet())
            .map(|s| s.ip());
        ctx.peer_ip = peer_ip_opt
            .map(|ip| ip.to_string())
            .unwrap_or_else(|| "127.0.0.1".to_string());
        let (client_ip, from_trusted_proxy) = self.resolve_client_ip(peer_ip_opt, &headers_map);
        ctx.client_ip = client_ip;
        ctx.from_trusted_proxy = from_trusted_proxy;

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

        // 3. RS256 JWT + open_scope / service_call / admin_role gates
        let auth_hdr = headers_map.get("authorization").map(|s| s.as_str());
        match enforce_route_gates(
            &matched.route,
            &method,
            auth_hdr,
            &ctx.config_snap.jwt_keys,
        ) {
            Ok(outcome) => {
                ctx.claims = outcome.claims;
                ctx.trusted_app_key = outcome.trusted_app_key;
            }
            Err(rej) => return Self::send_json_rejection(session, ctx, rej).await,
        }

        // 4. Redis revocation check (access token + service OBO X-PF-User-Token)
        if matched.route.check_revocation {
            if let Some(claims) = &ctx.claims {
                let obo_hdr = headers_map.get("x-pf-user-token").map(|s| s.as_str());
                if let Err(rej) = self
                    .redis
                    .check_revocation(ctx.config_snap.redis.as_ref(), claims, obo_hdr)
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
            .select_peer(&ctx.config_snap, route)
            .await
            .map_err(|e| Error::explain(ErrorType::ConnectError, e))?;

        ctx.upstream_target_key = Some(target_key);
        let mut peer = Box::new(HttpPeer::new(addr, use_tls, sni));
        peer.options.connection_timeout = Some(Duration::from_secs(2));
        peer.options.total_connection_timeout = Some(Duration::from_secs(3));
        peer.options.read_timeout = Some(Duration::from_secs(120));
        peer.options.write_timeout = Some(Duration::from_secs(60));
        Ok(peer)
    }

    async fn upstream_request_filter(
        &self,
        session: &mut Session,
        upstream_request: &mut RequestHeader,
        ctx: &mut Self::CTX,
    ) -> Result<()> {
        let Some(route) = ctx.matched_route.as_ref() else {
            return Ok(());
        };

        // 1. Forward the exact normalized path (with `strip_path` & `base_path` applied) so upstream sees the same path
        let new_uri_str = rewrite_upstream_uri(
            &ctx.normalized_path,
            ctx.raw_query.as_deref(),
            ctx.matched_prefix_len,
            route.strip_path,
            &route.upstream_base_path,
        );
        let parsed = new_uri_str
            .parse::<http::Uri>()
            .map_err(|e| Error::explain(ErrorType::InvalidHTTPHeader, format!("invalid rewritten uri: {e}")))?;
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

        // 4. Append actual TCP peer IP to X-Forwarded-For and set validated X-Real-IP
        if !ctx.peer_ip.is_empty() {
            let xff = match session.req_header().headers.get("x-forwarded-for") {
                Some(existing) => match existing.to_str() {
                    Ok(s) if !s.is_empty() => format!("{s}, {}", ctx.peer_ip),
                    _ => ctx.peer_ip.clone(),
                },
                None => ctx.peer_ip.clone(),
            };
            upstream_request.insert_header("X-Forwarded-For", xff)?;
            upstream_request.insert_header("X-Real-IP", &ctx.client_ip)?;
        }
        if !ctx.from_trusted_proxy || upstream_request.headers.get("x-forwarded-proto").is_none() {
            upstream_request.insert_header("X-Forwarded-Proto", "http")?;
        }
        if !ctx.from_trusted_proxy || upstream_request.headers.get("x-forwarded-host").is_none() {
            if let Some(host) = session.req_header().headers.get("host") {
                if let Ok(h) = host.to_str() {
                    upstream_request.insert_header("X-Forwarded-Host", h)?;
                }
            } else if !ctx.from_trusted_proxy {
                upstream_request.remove_header("X-Forwarded-Host");
            }
        }

        // 5. If response encryption is configured on this route, request uncompressed upstream JSON
        if route.response_crypto.is_some() {
            upstream_request.remove_header("Accept-Encoding");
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
        let Some(crypto_policy) = &route.response_crypto else {
            return Ok(());
        };

        // Never encrypt HEAD responses (no body) or already-compressed responses
        if session.req_header().method == http::Method::HEAD {
            return Ok(());
        }
        if let Some(ce) = upstream_response
            .headers
            .get("content-encoding")
            .and_then(|v| v.to_str().ok())
        {
            if !ce.trim().is_empty() && !ce.trim().eq_ignore_ascii_case("identity") {
                return Ok(());
            }
        }

        let status = upstream_response.status.as_u16();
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
                    ctx.encrypt_response = true;
                    ctx.encrypt_token_id = Some(kid.to_string());
                    ctx.encrypt_secret = Some(crypto_policy.secret.clone());
                    upstream_response.insert_header("X-PF-Encrypted", "1")?;
                    upstream_response.remove_header("Content-Length");
                    // Explicitly restore chunked framing for HTTP/1.1 keep-alive clients when Content-Length is removed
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
                // Fail closed: never emit unencrypted plaintext after setting `X-PF-Encrypted: 1`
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

    /// Passive failover on TCP connect failure/timeout: mark dead target unhealthy & retry next healthy peer.
    fn fail_to_connect(
        &self,
        _session: &mut Session,
        _peer: &HttpPeer,
        ctx: &mut Self::CTX,
        mut e: Box<Error>,
    ) -> Box<Error> {
        if let Some(key) = &ctx.upstream_target_key {
            self.resolver.mark_unhealthy(key);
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
        // Only mark upstream target unhealthy on upstream-sourced failures (never on client aborts)
        if e.esource == ErrorSource::Upstream {
            if let Some(key) = &ctx.upstream_target_key {
                self.resolver.mark_unhealthy(key);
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

        let log_line = serde_json::json!({
            "pf_app_key": ctx.trusted_app_key.as_deref().unwrap_or(""),
            "pf_request_id": ctx.request_id,
            "route": { "name": route_name },
            "service": { "name": service_name },
            "request": {
                "method": session.req_header().method.as_str(),
                "uri": ctx.normalized_path,
            },
            "response": { "status": status },
            "client_ip": ctx.client_ip,
            "latencies": {
                "request": ctx.started_at.elapsed().as_millis() as u64
            },
            "error": e.map(|err| err.to_string()),
        });
        let mut out = std::io::stdout().lock();
        let _ = writeln!(out, "{log_line}");
    }
}
