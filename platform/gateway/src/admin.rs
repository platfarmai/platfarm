use crate::config::CompiledConfig;
use arc_swap::ArcSwap;
use std::sync::Arc;
use std::time::Duration;
use tokio::io::{AsyncReadExt, AsyncWriteExt};
use tokio::net::{TcpListener, TcpStream};
use tokio::sync::Semaphore;

const MAX_BODY: usize = 16 * 1024 * 1024;
const REQUEST_DEADLINE: Duration = Duration::from_secs(15);
const MAX_CONCURRENT_ADMIN_CONNS: usize = 16;

/// Minimal Kong-compatible Admin API on `127.0.0.1:8001`:
/// - `GET /status` -> 200 JSON with live route count & engine info
/// - `POST /config` -> accepts multipart `config=@/kong/kong.yml` OR raw YAML body,
///   validates & compiles into `CompiledConfig`, and atomically swaps via `ArcSwap` (zero dropped requests).
pub async fn run_admin_server(
    bind_addr: String,
    config_state: Arc<ArcSwap<CompiledConfig>>,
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

    loop {
        match listener.accept().await {
            Ok((stream, _)) => {
                let Ok(permit) = Arc::clone(&sem).try_acquire_owned() else {
                    drop(stream);
                    continue;
                };
                let cfg = Arc::clone(&config_state);
                tokio::spawn(async move {
                    let _permit = permit;
                    if let Err(e) = handle_admin_conn(stream, cfg).await {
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

async fn handle_admin_conn(
    mut stream: TcpStream,
    config_state: Arc<ArcSwap<CompiledConfig>>,
) -> Result<(), String> {
    let parsed = match tokio::time::timeout(REQUEST_DEADLINE, read_http1_request(&mut stream)).await
    {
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

    let (method, path, content_type, body) = parsed;

    match (method.as_str(), path.as_str()) {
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
            let yaml_str = match extract_config_yaml(&content_type, &body) {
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
                    log::warn!("admin POST /config rejected: {err}");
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

async fn read_http1_request(
    stream: &mut TcpStream,
) -> Result<(String, String, String, Vec<u8>), String> {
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
    let path = raw_target.split('?').next().unwrap_or("/").to_string();

    let mut content_length: Option<usize> = None;
    let mut is_chunked = false;
    let mut content_type = String::new();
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

    Ok((method, path, content_type, body))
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
        // Ensure we have the chunk-size line (`<hex>\r\n`)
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

        // Compact already-consumed prefix periodically to bound memory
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

/// Used by `pf-gateway health` CLI subcommand for Docker healthcheck.
pub async fn check_health(admin_addr: &str) -> Result<(), String> {
    let mut stream = tokio::time::timeout(
        Duration::from_secs(2),
        TcpStream::connect(admin_addr),
    )
    .await
    .map_err(|_| "health connect timeout".to_string())?
    .map_err(|e| format!("health connect failed: {e}"))?;

    let req = format!(
        "GET /status HTTP/1.1\r\nHost: {admin_addr}\r\nConnection: close\r\n\r\n"
    );
    stream
        .write_all(req.as_bytes())
        .await
        .map_err(|e| format!("health write failed: {e}"))?;

    let mut resp = Vec::new();
    tokio::time::timeout(Duration::from_secs(2), stream.read_to_end(&mut resp))
        .await
        .map_err(|_| "health read timeout".to_string())?
        .map_err(|e| format!("health read failed: {e}"))?;

    let text = String::from_utf8_lossy(&resp);
    if text.starts_with("HTTP/1.1 200") || text.starts_with("HTTP/1.0 200") {
        Ok(())
    } else {
        Err(format!("unhealthy response: {}", text.lines().next().unwrap_or("")))
    }
}
