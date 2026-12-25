use regex::Regex;
use rsa::pkcs1::DecodeRsaPublicKey;
use rsa::pkcs8::DecodePublicKey;
use rsa::RsaPublicKey;
use serde::Deserialize;
use std::collections::HashMap;
use std::sync::{Arc, OnceLock};

#[derive(Debug, Deserialize)]
pub struct RawKongConfig {
    #[serde(default)]
    pub services: Vec<RawService>,
    #[serde(default)]
    #[allow(dead_code)]
    pub plugins: Vec<RawPlugin>,
    #[serde(default)]
    pub consumers: Vec<RawConsumer>,
    #[serde(default)]
    pub upstreams: Vec<RawUpstream>,
}

#[derive(Debug, Deserialize)]
pub struct RawService {
    pub name: String,
    pub url: String,
    #[serde(default = "default_retries")]
    pub retries: u32,
    #[serde(default)]
    pub routes: Vec<RawRoute>,
}

fn default_retries() -> u32 {
    2
}

#[derive(Debug, Deserialize)]
pub struct RawRoute {
    pub name: String,
    #[serde(default)]
    pub paths: Vec<String>,
    #[serde(default)]
    pub methods: Vec<String>,
    #[serde(default)]
    pub headers: HashMap<String, Vec<String>>,
    #[serde(default)]
    pub strip_path: bool,
    #[serde(default)]
    pub regex_priority: i32,
    #[serde(default)]
    pub plugins: Vec<RawPlugin>,
}

#[derive(Debug, Deserialize)]
pub struct RawPlugin {
    pub name: String,
    #[serde(default)]
    pub config: serde_yaml::Value,
}

#[derive(Debug, Deserialize)]
pub struct RawConsumer {
    #[allow(dead_code)]
    pub username: String,
    #[serde(default)]
    pub jwt_secrets: Vec<RawJwtSecret>,
}

#[derive(Debug, Deserialize)]
pub struct RawJwtSecret {
    pub key: String,
    pub algorithm: String,
    pub rsa_public_key: String,
}

#[derive(Debug, Deserialize)]
pub struct RawUpstream {
    pub name: String,
    #[serde(default)]
    pub targets: Vec<RawTarget>,
}

#[derive(Debug, Deserialize)]
pub struct RawTarget {
    pub target: String,
    #[serde(default = "default_weight")]
    pub weight: u32,
}

fn default_weight() -> u32 {
    100
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct RedisConfig {
    pub host: String,
    pub port: u16,
    pub database: i64,
    pub username: Option<String>,
    pub password: Option<String>,
    pub ssl: bool,
}

impl RedisConfig {
    /// Build a `redis::ConnectionInfo` directly without string-interpolating raw credentials.
    pub fn to_connection_info(&self) -> Result<redis::ConnectionInfo, String> {
        if self.ssl {
            return Err(
                "rediss:// / ssl: true is configured, but this pf-gateway build does not enable Redis TLS; refusing plaintext downgrade"
                    .to_string(),
            );
        }
        Ok(redis::ConnectionInfo {
            addr: redis::ConnectionAddr::Tcp(self.host.clone(), self.port),
            redis: redis::RedisConnectionInfo {
                db: self.database,
                username: self.username.clone().filter(|s| !s.is_empty()),
                password: self.password.clone().filter(|s| !s.is_empty()),
                protocol: redis::ProtocolVersion::RESP2,
            },
        })
    }

    pub fn cache_key(&self) -> String {
        format!(
            "{}:{}/{}:{}:{}:{}",
            self.host,
            self.port,
            self.database,
            self.username.as_deref().unwrap_or(""),
            self.password.as_deref().unwrap_or(""),
            self.ssl
        )
    }
}

#[derive(Debug, Clone)]
pub enum LimitBy {
    Ip,
    Header(String),
}

#[derive(Debug, Clone)]
pub struct RateLimitRule {
    pub minute: u64,
    pub use_redis: bool,
    pub redis: Option<RedisConfig>,
    pub limit_by: LimitBy,
}

#[derive(Debug, Clone)]
pub struct JwtPolicy {
    pub key_claim_name: String,
    pub verify_exp: bool,
    pub run_on_preflight: bool,
}

#[derive(Debug, Clone)]
pub struct OpenScopePolicy {
    pub service_id: String,
    pub scope: String,
}

#[derive(Debug, Clone)]
pub struct ResponseCryptoPolicy {
    pub secret: String,
    pub exempt_paths: Vec<String>,
}

#[derive(Debug, Clone)]
pub enum PathMatcher {
    Prefix(String),
    Regex { raw: String, regex: Regex },
}

#[derive(Debug, Clone)]
pub struct HeaderMatcher {
    pub name: String,
    pub patterns: Vec<HeaderPattern>,
}

#[derive(Debug, Clone)]
pub enum HeaderPattern {
    Exact(String),
    Regex(Regex),
}

#[derive(Debug, Clone)]
pub struct CompiledRoute {
    pub name: String,
    pub service_name: String,
    pub upstream_scheme: String,
    pub upstream_host: String,
    pub upstream_port: u16,
    pub upstream_base_path: String,
    pub retries: u32,
    pub paths: Vec<PathMatcher>,
    pub methods: Vec<String>,
    pub headers: Vec<HeaderMatcher>,
    pub strip_path: bool,
    pub regex_priority: i32,
    pub jwt: Option<JwtPolicy>,
    pub rate_limit: Option<RateLimitRule>,
    pub open_scope: Option<OpenScopePolicy>,
    pub admin_role_required: bool,
    pub service_call_gate: Option<String>,
    pub check_revocation: bool,
    pub response_crypto: Option<ResponseCryptoPolicy>,
}

#[derive(Debug, Clone)]
pub struct CompiledUpstream {
    pub name: String,
    pub targets: Vec<UpstreamTarget>,
}

#[derive(Debug, Clone)]
pub struct UpstreamTarget {
    pub host: String,
    pub port: u16,
    pub weight: u32,
}

#[derive(Debug, Clone)]
pub struct CompiledConfig {
    pub routes: Vec<Arc<CompiledRoute>>,
    pub jwt_keys: HashMap<String, Arc<RsaPublicKey>>,
    pub upstreams: HashMap<String, Arc<CompiledUpstream>>,
    pub redis: Option<RedisConfig>,
}

impl CompiledConfig {
    pub fn from_yaml(yaml: &str) -> Result<Self, String> {
        let raw: RawKongConfig =
            serde_yaml::from_str(yaml).map_err(|e| format!("parse kong.yml: {e}"))?;

        let mut jwt_keys: HashMap<String, Arc<RsaPublicKey>> = HashMap::new();
        for c in &raw.consumers {
            for s in &c.jwt_secrets {
                if !s.algorithm.eq_ignore_ascii_case("RS256") {
                    continue;
                }
                let pem = s.rsa_public_key.trim();
                let key = RsaPublicKey::from_public_key_pem(pem)
                    .or_else(|_| RsaPublicKey::from_pkcs1_pem(pem))
                    .map_err(|e| format!("parse RSA public key '{}': {e}", s.key))?;
                jwt_keys.insert(s.key.clone(), Arc::new(key));
            }
        }

        let mut upstreams: HashMap<String, Arc<CompiledUpstream>> = HashMap::new();
        for u in &raw.upstreams {
            let mut targets = Vec::new();
            for t in &u.targets {
                let (h, p) = split_host_port(&t.target, 8080);
                targets.push(UpstreamTarget {
                    host: h,
                    port: p,
                    weight: t.weight.max(1),
                });
            }
            if !targets.is_empty() {
                upstreams.insert(
                    u.name.clone(),
                    Arc::new(CompiledUpstream {
                        name: u.name.clone(),
                        targets,
                    }),
                );
            }
        }

        // Priority for Redis revocation config:
        // 1. Explicit Lua revocation `red:connect(...)` / `red:auth(...)` / `red:select(...)`
        // 2. Explicit `PF_REDIS_URL` env var
        // 3. Explicit rate-limiting `redis: { ... }` config
        let env_redis = match std::env::var("PF_REDIS_URL") {
            Ok(raw_url) if !raw_url.trim().is_empty() && raw_url.trim() != "0" && !raw_url.trim().eq_ignore_ascii_case("false") => {
                let parsed = parse_redis_url(&raw_url)?;
                parsed.to_connection_info()?; // validate TLS support up front
                Some(parsed)
            }
            _ => None,
        };
        let mut lua_redis: Option<RedisConfig> = None;
        let mut rl_redis: Option<RedisConfig> = None;
        let mut routes: Vec<Arc<CompiledRoute>> = Vec::new();

        for svc in &raw.services {
            let (scheme, host, port, base_path) = parse_service_url(&svc.url)?;
            #[cfg(not(feature = "tls"))]
            if scheme == "https" {
                return Err(format!(
                    "service '{}' uses https:// upstream, but pf-gateway was built without the `tls` feature",
                    svc.name
                ));
            }
            for r in &svc.routes {
                let mut paths = Vec::with_capacity(r.paths.len());
                for p in &r.paths {
                    if let Some(pat) = p.strip_prefix('~') {
                        // Kong 3.x auto-anchors `~` path regexes at the beginning of the path.
                        // Anchor unconditionally with `^(?:...)` so suffix-spoofed paths cannot bypass JWT!
                        let anchored = if pat.starts_with('^') {
                            pat.to_string()
                        } else {
                            format!("^(?:{pat})")
                        };
                        let re = Regex::new(&anchored)
                            .map_err(|e| format!("route '{}' invalid regex '{}': {e}", r.name, p))?;
                        paths.push(PathMatcher::Regex {
                            raw: pat.to_string(),
                            regex: re,
                        });
                    } else {
                        paths.push(PathMatcher::Prefix(p.clone()));
                    }
                }

                let mut headers = Vec::with_capacity(r.headers.len());
                for (hname, vals) in &r.headers {
                    let mut patterns = Vec::with_capacity(vals.len());
                    for v in vals {
                        if let Some(pat) = v.strip_prefix("~*") {
                            let re = Regex::new(&format!("(?i){pat}")).map_err(|e| {
                                format!("route '{}' invalid header regex '{}': {e}", r.name, v)
                            })?;
                            patterns.push(HeaderPattern::Regex(re));
                        } else if let Some(pat) = v.strip_prefix('~') {
                            let re = Regex::new(pat).map_err(|e| {
                                format!("route '{}' invalid header regex '{}': {e}", r.name, v)
                            })?;
                            patterns.push(HeaderPattern::Regex(re));
                        } else {
                            patterns.push(HeaderPattern::Exact(v.clone()));
                        }
                    }
                    headers.push(HeaderMatcher {
                        name: hname.to_ascii_lowercase(),
                        patterns,
                    });
                }

                let mut jwt: Option<JwtPolicy> = None;
                let mut rate_limit: Option<RateLimitRule> = None;
                let mut open_scope: Option<OpenScopePolicy> = None;
                let mut admin_role_required = false;
                let mut service_call_gate: Option<String> = None;
                let mut check_revocation = false;
                let mut response_crypto: Option<ResponseCryptoPolicy> = None;

                for pl in &r.plugins {
                    match pl.name.as_str() {
                        "jwt" => {
                            let key_claim = pl
                                .config
                                .get("key_claim_name")
                                .and_then(|v| v.as_str())
                                .unwrap_or("iss")
                                .to_string();
                            let verify_exp = pl
                                .config
                                .get("claims_to_verify")
                                .and_then(|v| v.as_sequence())
                                .map(|seq| seq.iter().any(|x| x.as_str() == Some("exp")))
                                .unwrap_or(true);
                            let run_on_preflight = pl
                                .config
                                .get("run_on_preflight")
                                .and_then(|v| v.as_bool())
                                .unwrap_or(false);
                            jwt = Some(JwtPolicy {
                                key_claim_name: key_claim,
                                verify_exp,
                                run_on_preflight,
                            });
                        }
                        "rate-limiting" => {
                            if let Some(rl) = parse_rate_limit(&pl.config)? {
                                if rl_redis.is_none() {
                                    rl_redis = rl.redis.clone();
                                }
                                rate_limit = Some(rl);
                            }
                        }
                        "pre-function" => {
                            let access_src = join_lua_phase(&pl.config, "access");
                            let header_src = join_lua_phase(&pl.config, "header_filter");
                            let body_src = join_lua_phase(&pl.config, "body_filter");

                            if let Some(os) = extract_open_scope(&access_src, &svc.name) {
                                open_scope = Some(os);
                            }
                            if access_src.contains("admin role required")
                                || access_src.contains("app token forbidden on admin route")
                            {
                                admin_role_required = true;
                            }
                            if let Some(call_svc) = extract_service_call_gate(&access_src) {
                                service_call_gate = Some(call_svc);
                            }
                            if access_src.contains("pf:revoke:") {
                                check_revocation = true;
                                if lua_redis.is_none() {
                                    lua_redis = extract_redis_from_lua(&access_src);
                                }
                            }
                            if !body_src.is_empty() && body_src.contains("aes-256-gcm") {
                                let secret = std::env::var("PF_DATA_SECRET")
                                    .ok()
                                    .map(|s| s.trim().to_string())
                                    .filter(|s| !s.is_empty())
                                    .or_else(|| extract_crypto_secret(&body_src))
                                    .ok_or_else(|| {
                                        format!(
                                            "route '{}' declares aes-256-gcm response encryption but no secret could be extracted (set PF_DATA_SECRET)",
                                            r.name
                                        )
                                    })?;
                                let exempt = extract_crypto_exempt(&header_src);
                                response_crypto = Some(ResponseCryptoPolicy {
                                    secret,
                                    exempt_paths: exempt,
                                });
                            }
                        }
                        _ => {}
                    }
                }

                routes.push(Arc::new(CompiledRoute {
                    name: r.name.clone(),
                    service_name: svc.name.clone(),
                    upstream_scheme: scheme.clone(),
                    upstream_host: host.clone(),
                    upstream_port: port,
                    upstream_base_path: base_path.clone(),
                    retries: svc.retries,
                    paths,
                    methods: r.methods.iter().map(|m| m.to_ascii_uppercase()).collect(),
                    headers,
                    strip_path: r.strip_path,
                    regex_priority: r.regex_priority,
                    jwt,
                    rate_limit,
                    open_scope,
                    admin_role_required,
                    service_call_gate,
                    check_revocation,
                    response_crypto,
                }));
            }
        }

        if routes.is_empty() {
            return Err("kong.yml contains 0 routes; refusing to load empty routing table".to_string());
        }

        let global_redis = lua_redis.or(env_redis).or(rl_redis);
        if let Some(ref r) = global_redis {
            r.to_connection_info()?; // fail fast if ssl: true is requested without TLS support
        }

        Ok(CompiledConfig {
            routes,
            jwt_keys,
            upstreams,
            redis: global_redis,
        })
    }
}

fn parse_service_url(raw: &str) -> Result<(String, String, u16, String), String> {
    let (scheme, rest) = raw
        .split_once("://")
        .ok_or_else(|| format!("invalid service url: {raw}"))?;
    let (authority, path) = match rest.find('/') {
        Some(idx) => (&rest[..idx], rest[idx..].to_string()),
        None => (rest, String::new()),
    };
    let default_port = if scheme.eq_ignore_ascii_case("https") {
        443
    } else {
        80
    };
    let (host, port) = split_host_port(authority, default_port);
    Ok((
        scheme.to_ascii_lowercase(),
        host,
        port,
        path.trim_end_matches('/').to_string(),
    ))
}

fn split_host_port(authority: &str, default_port: u16) -> (String, u16) {
    if let Some((h, p)) = authority.rsplit_once(':') {
        if let Ok(port) = p.parse::<u16>() {
            return (h.to_string(), port);
        }
    }
    (authority.to_string(), default_port)
}

/// Parses both Kong 3.x nested `redis: { host, port, username, password, database, ssl }`
/// (emitted by `tools/pctl/redisurl.go:kongRedisInline`) AND legacy flat `redis_*` keys.
fn parse_rate_limit(cfg: &serde_yaml::Value) -> Result<Option<RateLimitRule>, String> {
    let Some(minute) = cfg.get("minute").and_then(|v| v.as_u64()) else {
        return Ok(None);
    };
    let policy = cfg
        .get("policy")
        .and_then(|v| v.as_str())
        .unwrap_or("local");
    let use_redis = policy.eq_ignore_ascii_case("redis");

    let redis = if use_redis {
        let rc = if let Some(nested) = cfg.get("redis").filter(|v| v.is_mapping()) {
            let host = nested
                .get("host")
                .and_then(|v| v.as_str())
                .unwrap_or("redis")
                .to_string();
            let port = nested
                .get("port")
                .and_then(|v| v.as_u64())
                .unwrap_or(6379) as u16;
            let database = nested
                .get("database")
                .and_then(|v| v.as_i64())
                .unwrap_or(0);
            let username = nested
                .get("username")
                .and_then(|v| v.as_str())
                .map(|s| s.to_string())
                .filter(|s| !s.is_empty());
            let password = nested
                .get("password")
                .and_then(|v| v.as_str())
                .map(|s| s.to_string())
                .filter(|s| !s.is_empty());
            let ssl = nested
                .get("ssl")
                .and_then(|v| v.as_bool())
                .unwrap_or(false);
            RedisConfig {
                host,
                port,
                database,
                username,
                password,
                ssl,
            }
        } else {
            let host = cfg
                .get("redis_host")
                .and_then(|v| v.as_str())
                .unwrap_or("redis")
                .to_string();
            let port = cfg
                .get("redis_port")
                .and_then(|v| v.as_u64())
                .unwrap_or(6379) as u16;
            let database = cfg
                .get("redis_database")
                .and_then(|v| v.as_i64())
                .unwrap_or(0);
            let username = cfg
                .get("redis_username")
                .and_then(|v| v.as_str())
                .map(|s| s.to_string())
                .filter(|s| !s.is_empty());
            let password = cfg
                .get("redis_password")
                .and_then(|v| v.as_str())
                .map(|s| s.to_string())
                .filter(|s| !s.is_empty());
            let ssl = cfg
                .get("redis_ssl")
                .and_then(|v| v.as_bool())
                .unwrap_or(false);
            RedisConfig {
                host,
                port,
                database,
                username,
                password,
                ssl,
            }
        };
        rc.to_connection_info()?; // fail fast if ssl: true without TLS build
        Some(rc)
    } else {
        None
    };

    let limit_by = match cfg.get("limit_by").and_then(|v| v.as_str()) {
        Some("header") => {
            let hdr = cfg
                .get("header_name")
                .and_then(|v| v.as_str())
                .unwrap_or("X-PF-App-Key")
                .to_ascii_lowercase();
            LimitBy::Header(hdr)
        }
        _ => LimitBy::Ip,
    };

    Ok(Some(RateLimitRule {
        minute,
        use_redis,
        redis,
        limit_by,
    }))
}

fn join_lua_phase(cfg: &serde_yaml::Value, phase: &str) -> String {
    cfg.get(phase)
        .and_then(|v| v.as_sequence())
        .map(|seq| {
            seq.iter()
                .filter_map(|s| s.as_str())
                .collect::<Vec<_>>()
                .join("\n")
        })
        .unwrap_or_default()
}

fn extract_open_scope(lua: &str, default_svc: &str) -> Option<OpenScopePolicy> {
    static SCOPE_RE: OnceLock<Regex> = OnceLock::new();
    static SVC_RE: OnceLock<Regex> = OnceLock::new();
    let re = SCOPE_RE.get_or_init(|| Regex::new(r#"missing scope ([^"\s]+)"#).unwrap());
    let caps = re.captures(lua)?;
    let scope = caps.get(1)?.as_str().to_string();
    let svc_re = SVC_RE.get_or_init(|| Regex::new(r#"s == "([^":]+):[^"]+""#).unwrap());
    let service_id = svc_re
        .captures(lua)
        .and_then(|c| c.get(1).map(|m| m.as_str().to_string()))
        .unwrap_or_else(|| default_svc.to_string());
    Some(OpenScopePolicy { service_id, scope })
}

fn extract_service_call_gate(lua: &str) -> Option<String> {
    static CALL_RE: OnceLock<Regex> = OnceLock::new();
    let re = CALL_RE.get_or_init(|| Regex::new(r#"service token lacks a ([^\s"]+) scope"#).unwrap());
    let caps = re.captures(lua)?;
    Some(caps.get(1)?.as_str().to_string())
}

fn extract_redis_from_lua(lua: &str) -> Option<RedisConfig> {
    static CONN_RE: OnceLock<Regex> = OnceLock::new();
    static DB_RE: OnceLock<Regex> = OnceLock::new();
    static AUTH2_RE: OnceLock<Regex> = OnceLock::new();
    static AUTH1_RE: OnceLock<Regex> = OnceLock::new();

    let conn_re = CONN_RE.get_or_init(|| Regex::new(r#"red:connect\("([^"]+)",\s*(\d+)\)"#).unwrap());
    let caps = conn_re.captures(lua)?;
    let host = unescape_go_quoted(caps.get(1)?.as_str());
    let port = caps.get(2)?.as_str().parse::<u16>().unwrap_or(6379);

    let db_re = DB_RE.get_or_init(|| Regex::new(r#"red:select\((\d+)\)"#).unwrap());
    let database = db_re
        .captures(lua)
        .and_then(|c| c.get(1)?.as_str().parse::<i64>().ok())
        .unwrap_or(0);

    let auth2_re = AUTH2_RE.get_or_init(|| Regex::new(r#"red:auth\("((?:\\.|[^"\\])*)",\s*"((?:\\.|[^"\\])*)"\)"#).unwrap());
    let auth1_re = AUTH1_RE.get_or_init(|| Regex::new(r#"red:auth\("((?:\\.|[^"\\])*)"\)"#).unwrap());
    let (username, password) = if let Some(c) = auth2_re.captures(lua) {
        (
            Some(unescape_go_quoted(c.get(1)?.as_str())),
            Some(unescape_go_quoted(c.get(2)?.as_str())),
        )
    } else if let Some(c) = auth1_re.captures(lua) {
        (None, Some(unescape_go_quoted(c.get(1)?.as_str())))
    } else {
        (None, None)
    };

    Some(RedisConfig {
        host,
        port,
        database,
        username,
        password,
        ssl: false,
    })
}

fn extract_crypto_secret(lua: &str) -> Option<String> {
    static SECRET_RE: OnceLock<Regex> = OnceLock::new();
    let re = SECRET_RE.get_or_init(|| Regex::new(r#"local secret = "((?:\\.|[^"\\])*)""#).unwrap());
    let caps = re.captures(lua)?;
    Some(unescape_go_quoted(caps.get(1)?.as_str()))
}

fn extract_crypto_exempt(lua: &str) -> Vec<String> {
    static LIST_RE: OnceLock<Regex> = OnceLock::new();
    static ITEM_RE: OnceLock<Regex> = OnceLock::new();
    let re = LIST_RE.get_or_init(|| Regex::new(r#"local exempt = \{([^}]*)\}"#).unwrap());
    let Some(caps) = re.captures(lua) else {
        return Vec::new();
    };
    let inner = caps.get(1).map(|m| m.as_str()).unwrap_or("");
    let item_re = ITEM_RE.get_or_init(|| Regex::new(r#""((?:\\.|[^"\\])*)""#).unwrap());
    item_re
        .captures_iter(inner)
        .filter_map(|c| c.get(1).map(|m| unescape_go_quoted(m.as_str())))
        .collect()
}

/// Unescape inner contents of a Go `%q` / `strconv.Quote` string literal.
fn unescape_go_quoted(s: &str) -> String {
    let mut out = String::with_capacity(s.len());
    let mut chars = s.chars();
    while let Some(c) = chars.next() {
        if c != '\\' {
            out.push(c);
            continue;
        }
        match chars.next() {
            Some('a') => out.push('\x07'),
            Some('b') => out.push('\x08'),
            Some('f') => out.push('\x0c'),
            Some('n') => out.push('\n'),
            Some('r') => out.push('\r'),
            Some('t') => out.push('\t'),
            Some('v') => out.push('\x0b'),
            Some('\\') => out.push('\\'),
            Some('"') => out.push('"'),
            Some('x') => {
                let hex: String = chars.by_ref().take(2).collect();
                if let Ok(b) = u8::from_str_radix(&hex, 16) {
                    out.push(b as char);
                }
            }
            Some('u') => {
                let hex: String = chars.by_ref().take(4).collect();
                if let Ok(cp) = u32::from_str_radix(&hex, 16) {
                    if let Some(ch) = char::from_u32(cp) {
                        out.push(ch);
                    }
                }
            }
            Some('U') => {
                let hex: String = chars.by_ref().take(8).collect();
                if let Ok(cp) = u32::from_str_radix(&hex, 16) {
                    if let Some(ch) = char::from_u32(cp) {
                        out.push(ch);
                    }
                }
            }
            Some(other) => out.push(other),
            None => break,
        }
    }
    out
}

fn percent_decode_str(s: &str) -> String {
    let bytes = s.as_bytes();
    let mut out = Vec::with_capacity(bytes.len());
    let mut i = 0;
    while i < bytes.len() {
        if bytes[i] == b'%' && i + 2 < bytes.len() {
            if let Ok(hex_str) = std::str::from_utf8(&bytes[i + 1..i + 3]) {
                if let Ok(b) = u8::from_str_radix(hex_str, 16) {
                    out.push(b);
                    i += 3;
                    continue;
                }
            }
        }
        out.push(bytes[i]);
        i += 1;
    }
    String::from_utf8_lossy(&out).into_owned()
}

pub fn parse_redis_url(raw: &str) -> Result<RedisConfig, String> {
    let trimmed = raw.trim();
    let (ssl, rest) = if let Some(r) = trimmed.strip_prefix("rediss://") {
        (true, r)
    } else if let Some(r) = trimmed.strip_prefix("redis://") {
        (false, r)
    } else {
        return Err(format!("unsupported PF_REDIS_URL scheme: {trimmed}"));
    };

    let (creds, host_part) = match rest.rsplit_once('@') {
        Some((c, h)) => (Some(c), h),
        None => (None, rest),
    };
    let (username, password) = match creds {
        Some(c) => match c.split_once(':') {
            Some((u, p)) => (
                if u.is_empty() {
                    None
                } else {
                    Some(percent_decode_str(u))
                },
                if p.is_empty() {
                    None
                } else {
                    Some(percent_decode_str(p))
                },
            ),
            None => (None, Some(percent_decode_str(c))),
        },
        None => (None, None),
    };
    let (hp, db_str) = match host_part.split_once('/') {
        Some((hp, d)) => (hp, d),
        None => (host_part, "0"),
    };
    let (host, port) = split_host_port(hp, 6379);
    let database = db_str.parse::<i64>().unwrap_or(0);
    Ok(RedisConfig {
        host,
        port,
        database,
        username,
        password,
        ssl,
    })
}
