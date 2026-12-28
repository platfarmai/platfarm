use crate::config::{non_empty_env, CompiledConfig};
use arc_swap::ArcSwap;
use sha2::{Digest, Sha256};
use std::net::{SocketAddr, ToSocketAddrs};
use std::sync::Arc;
use std::time::Duration;
use tokio::io::{AsyncReadExt, AsyncWriteExt};
use tokio::net::{TcpListener, TcpStream};
use tokio::sync::Semaphore;

const MAX_BODY: usize = 16 * 1024 * 1024;
const REQUEST_DEADLINE: Duration = Duration::from_secs(15);
const MAX_CONCURRENT_ADMIN_CONNS: usize = 16;

/// Guard against accidentally exposing the unauthenticated Admin API on a non-loopback address.
pub fn validate_admin_bind(bind_addr: &str, admin_token: Option<&str>) -> Result<(), String> {
    let has_token = admin_token.map(|s| !s.trim().is_empty()).unwrap_or(false);
    let is_loopback = if let Ok(parsed) = bind_addr.parse::<SocketAddr>() {
        parsed.ip().is_loopback()
    } else {
        let mut addrs = bind_addr
            .to_socket_addrs()
            .map_err(|e| format!("invalid admin listen address '{bind_addr}': {e}"))?;
        let mut any = false;
        let mut all_loopback = true;
        for sa in addrs.by_ref() {
            any = true;
            if !sa.ip().is_loopback() {
                all_loopback = false;
            }
        }
        if !any {
            return Err(format!("admin listen address '{bind_addr}' resolved to no addresses"));
        }
        all_loopback
    };
    if !is_loopback && !has_token {
        return Err(format!(
            "refusing to bind unauthenticated admin API on non-loopback address '{bind_addr}'; set PF_GATEWAY_ADMIN_TOKEN or bind to 127.0.0.1"
        ));
    }
    Ok(())
}

/// Fixed-length SHA-256 constant-time comparison (does not early-return on length mismatch).
fn constant_time_eq(a: &[u8], b: &[u8]) -> bool {
    let da = Sha256::digest(a);
    let db = Sha256::digest(b);
    let mut diff = 0u8;
    for (x, y) in da.iter().zip(db.iter()) {
        diff |= x ^ y;
    }
    diff == 0 && a.len() == b.len()
}

/// Minimal Kong-compatible Admin API on `127.0.0.1:8001`:
/// - `GET /status` -> 200 JSON with live route count & engine info
/// - `POST /config` -> validates & atomically swaps via `ArcSwap` (retaining last valid config on error)
/// - `POST /config?check_only=true` -> validates candidate YAML without mutating live config
pub async fn run_admin_server(
    bind_addr: String,
    config_state: Arc<ArcSwap<CompiledConfig>>,
    admin_token: Option<String>,
) {
    let listener = match TcpListener::bind(&bind_addr).await {
        Ok(l) => {
            log::info!("pf-gateway admin API listening on http://{bind_addr}");
            l
        }
        Err(e) => {
            log::error!("fatal: failed to bind admin API on {bind_addr}: {e}");
            std::process::exit(1);
        }
    };

    let sem = Arc::new(Semaphore::new(MAX_CONCURRENT_ADMIN_CONNS));
    let token_arc = Arc::new(admin_token);

    loop {
        match listener.accept().await {
            Ok((stream, _)) => {
                let Ok(permit) = Arc::clone(&sem).try_acquire_owned() else {
                    drop(stream);
                    continue;
                };
                let cfg = Arc::clone(&config_state);
                let tok = Arc::clone(&token_arc);
                tokio::spawn(async move {
                    let _permit = permit;
                    if let Err(e) = handle_admin_conn(stream, cfg, tok.as_deref()).await {
                        log::warn!("admin connection error: {e}");
                    }
                });
            }
            Err(e) => {
                log::warn!("admin accept error: {e}");
                tokio::time::sleep(Duration::from_millis(50)).await;
            }
        }
    }
}

struct AdminRequest {
    method: String,
    path: String,
    query: String,
    content_type: String,
    authorization: Option<String>,
    body: Vec<u8>,
}

async fn handle_admin_conn(
    mut stream: TcpStream,
    config_state: Arc<ArcSwap<CompiledConfig>>,
    admin_token: Option<&str>,
) -> Result<(), String> {
    let req = match tokio::time::timeout(REQUEST_DEADLINE, read_http1_request(&mut stream)).await {
        Ok(Ok(req)) => req,
        Ok(Err(msg)) => {
            let payload = serde_json::json!({ "error": msg }).to_string();
            let _ = write_http1_response(&mut stream, 400, "Bad Request", &payload).await;
            return Err(msg);
        }
        Err(_) => {
            let payload = serde_json::json!({ "error": "request timeout" }).to_string();
            let _ = write_http1_response(&mut stream, 408, "Request Timeout", &payload).await;
            return Err("request timeout".to_string());
        }
    };

    if let Some(expected) = admin_token {
        let provided = req
            .authorization
            .as_deref()
            .and_then(|h| {
                let t = h.trim();
                if t.len() >= 7 && t[..7].eq_ignore_ascii_case("bearer ") {
                    Some(t[7..].trim())
                } else {
                    None
                }
            })
            .unwrap_or("");
        if !constant_time_eq(provided.as_bytes(), expected.as_bytes()) {
            let payload = serde_json::json!({ "error": "admin unauthorized" }).to_string();
            return write_http1_response(&mut stream, 401, "Unauthorized", &payload).await;
        }
    }

    let check_only = req
        .query
        .split('&')
        .any(|kv| kv == "check_only=true" || kv == "check_only=1" || kv == "validate=1");

    match (req.method.as_str(), req.path.as_str()) {
        ("GET", "/status") | ("GET", "/") => {
            let snap = config_state.load();
            let payload = serde_json::json!({
                "status": "ok",
                "engine": "cloudflare-pingora",
                "routes": snap.routes.len(),
                "jwt_keys": snap.jwt_keys.len(),
                "upstreams": snap.upstreams.len(),
            })
            .to_string();
            write_http1_response(&mut stream, 200, "OK", &payload).await
        }
        ("POST", "/config") => {
            let yaml_str = match extract_config_yaml(&req.content_type, &req.body) {
                Ok(y) => y,
                Err(err) => {
                    let payload = serde_json::json!({ "error": err }).to_string();
                    return write_http1_response(&mut stream, 400, "Bad Request", &payload).await;
                }
            };
            match CompiledConfig::from_yaml(&yaml_str) {
                Ok(new_cfg) => {
                    let route_count = new_cfg.routes.len();
                    let key_count = new_cfg.jwt_keys.len();
                    if check_only {
                        let payload = serde_json::json!({
                            "status": "valid",
                            "engine": "cloudflare-pingora",
                            "routes": route_count,
                            "jwt_keys": key_count,
                        })
                        .to_string();
                        return write_http1_response(&mut stream, 200, "OK", &payload).await;
                    }
                    config_state.store(Arc::new(new_cfg));
                    log::info!(
                        "admin POST /config: hot-reloaded {route_count} routes, {key_count} JWT keys"
                    );
                    let payload = serde_json::json!({
                        "status": "reloaded",
                        "engine": "cloudflare-pingora",
                        "routes": route_count,
                        "jwt_keys": key_count,
                    })
                    .to_string();
                    write_http1_response(&mut stream, 201, "Created", &payload).await
                }
                Err(err) => {
                    log::warn!("admin POST /config rejected (previous config retained): {err}");
                    let payload = serde_json::json!({ "error": err }).to_string();
                    write_http1_response(&mut stream, 400, "Bad Request", &payload).await
                }
            }
        }
        _ => {
            let payload = serde_json::json!({ "error": "not found" }).to_string();
            write_http1_response(&mut stream, 404, "Not Found", &payload).await
        }
    }
}

async fn read_http1_request(stream: &mut TcpStream) -> Result<AdminRequest, String> {
    let mut buf = Vec::with_capacity(4096);
    let mut tmp = [0u8; 4096];

    let header_end = loop {
        let n = stream
            .read(&mut tmp)
            .await
            .map_err(|e| format!("read error: {e}"))?;
        if n == 0 {
            return Err("unexpected eof while reading headers".to_string());
        }
        buf.extend_from_slice(&tmp[..n]);
        if let Some(pos) = find_subslice(&buf, b"\r\n\r\n") {
            break pos + 4;
        }
        if buf.len() > 64 * 1024 {
            return Err("headers too large".to_string());
        }
    };

    let header_text = String::from_utf8_lossy(&buf[..header_end - 4]);
    let mut lines = header_text.split("\r\n");
    let req_line = lines.next().ok_or("missing request line")?;
    let mut parts = req_line.split_whitespace();
    let method = parts.next().unwrap_or("").to_ascii_uppercase();
    let raw_target = parts.next().unwrap_or("/");
    let (path, query) = match raw_target.split_once('?') {
        Some((p, q)) => (p.to_string(), q.to_string()),
        None => (raw_target.to_string(), String::new()),
    };

    let mut content_length: Option<usize> = None;
    let mut is_chunked = false;
    let mut content_type = String::new();
    let mut authorization: Option<String> = None;
    let mut expect_continue = false;

    for line in lines {
        if let Some((k, v)) = line.split_once(':') {
            let kl = k.trim().to_ascii_lowercase();
            let val = v.trim();
            match kl.as_str() {
                "content-length" => {
                    if content_length.is_some() {
                        return Err("duplicate Content-Length header".to_string());
                    }
                    let parsed = val
                        .parse::<usize>()
                        .map_err(|_| "invalid Content-Length header".to_string())?;
                    content_length = Some(parsed);
                }
                "transfer-encoding" => {
                    if val.to_ascii_lowercase().contains("chunked") {
                        is_chunked = true;
                    } else {
                        return Err("unsupported Transfer-Encoding".to_string());
                    }
                }
                "content-type" => {
                    content_type = val.to_string();
                }
                "authorization" => {
                    authorization = Some(val.to_string());
                }
                "expect" if val.eq_ignore_ascii_case("100-continue") => {
                    expect_continue = true;
                }
                _ => {}
            }
        }
    }

    if is_chunked && content_length.is_some() {
        return Err("conflicting Transfer-Encoding and Content-Length headers".to_string());
    }

    if let Some(cl) = content_length {
        if cl > MAX_BODY {
            return Err("request body too large".to_string());
        }
    }

    if expect_continue {
        let _ = stream.write_all(b"HTTP/1.1 100 Continue\r\n\r\n").await;
    }

    let body = if is_chunked {
        read_chunked_incremental(stream, &buf[header_end..], MAX_BODY).await?
    } else {
        let target_len = content_length.unwrap_or(0);
        let mut body = buf[header_end..].to_vec();
        while body.len() < target_len {
            let n = stream
                .read(&mut tmp)
                .await
                .map_err(|e| format!("body read error: {e}"))?;
            if n == 0 {
                return Err(format!(
                    "truncated request body: expected {target_len} bytes, got {}",
                    body.len()
                ));
            }
            body.extend_from_slice(&tmp[..n]);
        }
        body.truncate(target_len);
        body
    };

    Ok(AdminRequest {
        method,
        path,
        query,
        content_type,
        authorization,
        body,
    })
}

/// O(N) incremental chunked decoder with overflow checks (`checked_add`).
async fn read_chunked_incremental(
    stream: &mut TcpStream,
    initial: &[u8],
    max_body: usize,
) -> Result<Vec<u8>, String> {
    let mut raw = initial.to_vec();
    let mut pos = 0usize;
    let mut out = Vec::new();
    let mut tmp = [0u8; 4096];

    loop {
        let rel_end = loop {
            if let Some(idx) = find_subslice(&raw[pos..], b"\r\n") {
                break idx;
            }
            if raw.len() - pos > 4096 {
                return Err("chunk header line too long".to_string());
            }
            let n = stream
                .read(&mut tmp)
                .await
                .map_err(|e| format!("chunked read error: {e}"))?;
            if n == 0 {
                return Err("unexpected eof in chunk header".to_string());
            }
            raw.extend_from_slice(&tmp[..n]);
        };

        let size_line = std::str::from_utf8(&raw[pos..pos + rel_end])
            .map_err(|_| "invalid chunk size utf8")?
            .split(';')
            .next()
            .unwrap_or("")
            .trim();
        let size = usize::from_str_radix(size_line, 16)
            .map_err(|_| format!("invalid chunk size: {size_line}"))?;
        pos = pos
            .checked_add(rel_end)
            .and_then(|v| v.checked_add(2))
            .ok_or("chunk cursor overflow")?;

        if size == 0 {
            return Ok(out);
        }

        let new_total = out
            .len()
            .checked_add(size)
            .ok_or("chunked body size overflow")?;
        if new_total > max_body {
            return Err("chunked body too large".to_string());
        }

        let needed = pos
            .checked_add(size)
            .and_then(|v| v.checked_add(2))
            .ok_or("chunk cursor overflow")?;

        while raw.len() < needed {
            let n = stream
                .read(&mut tmp)
                .await
                .map_err(|e| format!("chunked body read error: {e}"))?;
            if n == 0 {
                return Err("unexpected eof in chunk payload".to_string());
            }
            raw.extend_from_slice(&tmp[..n]);
        }

        if &raw[pos + size..pos + size + 2] != b"\r\n" {
            return Err("missing CRLF after chunk payload".to_string());
        }

        out.extend_from_slice(&raw[pos..pos + size]);
        pos = needed;

        if pos > 65_536 {
            raw.drain(..pos);
            pos = 0;
        }
    }
}

fn find_subslice(haystack: &[u8], needle: &[u8]) -> Option<usize> {
    haystack.windows(needle.len()).position(|w| w == needle)
}

/// Extract YAML from either `multipart/form-data` (`curl -F config=@/kong/kong.yml`)
/// or raw YAML/JSON body.
pub fn extract_config_yaml(content_type: &str, body: &[u8]) -> Result<String, String> {
    if let Some(boundary) = parse_multipart_boundary(content_type) {
        let delim = format!("--{boundary}");
        let text = std::str::from_utf8(body).map_err(|_| "invalid utf-8 multipart body")?;
        for part in text.split(&delim) {
            let part = part.trim_start_matches("\r\n");
            if part.is_empty() || part.starts_with("--") {
                continue;
            }
            if let Some((hdrs, content)) = part.split_once("\r\n\r\n") {
                if hdrs.contains("name=\"config\"") {
                    let trimmed = content.strip_suffix("\r\n").unwrap_or(content);
                    return Ok(trimmed.to_string());
                }
            }
        }
        return Err("multipart form missing 'config' field".to_string());
    }

    String::from_utf8(body.to_vec()).map_err(|_| "invalid utf-8 config body".to_string())
}

fn parse_multipart_boundary(content_type: &str) -> Option<String> {
    if !content_type
        .to_ascii_lowercase()
        .contains("multipart/form-data")
    {
        return None;
    }
    for param in content_type.split(';') {
        let trimmed = param.trim();
        if let Some(val) = trimmed
            .strip_prefix("boundary=")
            .or_else(|| trimmed.strip_prefix("BOUNDARY="))
        {
            return Some(val.trim().trim_matches('"').to_string());
        }
    }
    None
}

async fn write_http1_response(
    stream: &mut TcpStream,
    status: u16,
    reason: &str,
    body: &str,
) -> Result<(), String> {
    let resp = format!(
        "HTTP/1.1 {status} {reason}\r\nContent-Type: application/json\r\nContent-Length: {}\r\nConnection: close\r\n\r\n{body}",
        body.len()
    );
    stream
        .write_all(resp.as_bytes())
        .await
        .map_err(|e| format!("write error: {e}"))?;
    let _ = stream.shutdown().await;
    Ok(())
}

fn to_loopback_probe_addr(listen_addr: &str) -> String {
    if let Ok(sa) = listen_addr.parse::<SocketAddr>() {
        if sa.ip().is_unspecified() {
            return match sa {
                SocketAddr::V4(_) => format!("127.0.0.1:{}", sa.port()),
                SocketAddr::V6(_) => format!("[::1]:{}", sa.port()),
            };
        }
        return sa.to_string();
    }
    listen_addr.to_string()
}

async fn http1_probe_ok(addr: &str, path: &str, bearer: Option<&str>) -> Result<String, String> {
    let mut stream = tokio::time::timeout(Duration::from_secs(2), TcpStream::connect(addr))
        .await
        .map_err(|_| format!("probe {addr}{path} connect timeout"))?
        .map_err(|e| format!("probe {addr}{path} connect failed: {e}"))?;

    let auth_line = match bearer {
        Some(t) if !t.is_empty() => format!("Authorization: Bearer {t}\r\n"),
        _ => String::new(),
    };
    let req = format!("GET {path} HTTP/1.1\r\nHost: {addr}\r\n{auth_line}Connection: close\r\n\r\n");
    stream
        .write_all(req.as_bytes())
        .await
        .map_err(|e| format!("probe {addr}{path} write failed: {e}"))?;

    let mut resp = Vec::new();
    tokio::time::timeout(Duration::from_secs(2), stream.read_to_end(&mut resp))
        .await
        .map_err(|_| format!("probe {addr}{path} read timeout"))?
        .map_err(|e| format!("probe {addr}{path} read failed: {e}"))?;

    let text = String::from_utf8_lossy(&resp).into_owned();
    if text.starts_with("HTTP/1.1 200") || text.starts_with("HTTP/1.0 200") {
        Ok(text)
    } else {
        Err(format!(
            "probe {addr}{path} unhealthy: {}",
            text.lines().next().unwrap_or("")
        ))
    }
}

/// Used by `pf-gateway health` CLI subcommand for Docker healthcheck.
/// Probes BOTH the Admin API (`/status`) AND the Pingora data plane (`/__pf_ready`).
pub async fn check_health(admin_addr: &str, proxy_listen: &str) -> Result<(), String> {
    let admin_probe = to_loopback_probe_addr(admin_addr);
    let admin_token = non_empty_env(&["PF_GATEWAY_ADMIN_TOKEN"]);
    let admin_resp = http1_probe_ok(&admin_probe, "/status", admin_token.as_deref()).await?;
    if !admin_resp.contains("\"routes\":") {
        return Err("admin /status response missing routes field".to_string());
    }

    let proxy_probe = to_loopback_probe_addr(proxy_listen);
    let proxy_resp = http1_probe_ok(&proxy_probe, "/__pf_ready", None).await?;
    if !proxy_resp.contains("\"ready\"") {
        return Err("data plane /__pf_ready did not return ready".to_string());
    }
    Ok(())
}
