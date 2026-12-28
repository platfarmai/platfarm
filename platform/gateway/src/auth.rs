use crate::config::{CompiledRoute, JwtPolicy};
use base64::engine::general_purpose::URL_SAFE_NO_PAD;
use base64::Engine;
use rsa::pkcs1v15::VerifyingKey;
use rsa::signature::Verifier;
use rsa::RsaPublicKey;
use serde::Deserialize;
use sha2::Sha256;
use std::collections::HashMap;
use std::sync::Arc;
use std::time::{SystemTime, UNIX_EPOCH};

#[derive(Debug, Clone, Deserialize)]
pub struct JwtHeader {
    pub alg: Option<String>,
    pub kid: Option<String>,
}

#[derive(Debug, Clone, Deserialize)]
pub struct JwtClaims {
    pub iss: Option<String>,
    pub exp: Option<u64>,
    pub iat: Option<u64>,
    #[serde(rename = "tokenType")]
    pub token_type: Option<String>,
    #[serde(rename = "tokenId")]
    pub token_id: Option<String>,
    pub jti: Option<String>,
    #[serde(rename = "userId")]
    pub user_id: Option<serde_json::Value>,
    pub role: Option<String>,
    #[serde(default)]
    pub scopes: Vec<String>,
    #[serde(rename = "appKey")]
    pub app_key: Option<String>,
}

impl JwtClaims {
    pub fn effective_token_id(&self) -> Option<&str> {
        self.token_id
            .as_deref()
            .filter(|s| !s.is_empty())
            .or_else(|| self.jti.as_deref().filter(|s| !s.is_empty()))
    }

    pub fn effective_user_id(&self) -> Option<String> {
        match &self.user_id {
            Some(serde_json::Value::String(s)) if !s.is_empty() => Some(s.clone()),
            Some(serde_json::Value::Number(n)) => Some(n.to_string()),
            _ => None,
        }
    }
}

#[derive(Debug, Clone)]
pub struct GateRejection {
    pub status: u16,
    pub message: String,
}

impl GateRejection {
    pub fn new(status: u16, msg: impl Into<String>) -> Self {
        Self {
            status,
            message: msg.into(),
        }
    }

    pub fn json_body(&self) -> Vec<u8> {
        serde_json::json!({ "error": self.message })
            .to_string()
            .into_bytes()
    }
}

/// Normalize an incoming origin-form HTTP path before routing and forwarding:
/// 1. Require leading `/` (reject non-origin-form or empty paths).
/// 2. Reject raw traversal / encoded-slash / backslash / null-byte payloads (`..`, `%2e`, `%252e`, `%2f`, `%5c`, `\`, `%00`).
/// 3. Decode safe ASCII percent-encodings (e.g. `%61` -> `a`) so `/api/demo/%61dmin` cannot bypass `admin_routes` / `open_api` regexes.
/// 4. Collapse duplicate slashes (`//` -> `/`) and resolve `/./` segments (matching Nginx `merge_slashes on` / Kong).
/// 5. Reject if any `..` segment remains after normalization.
pub fn normalize_and_validate_path(raw_path: &str) -> Result<String, GateRejection> {
    if !raw_path.starts_with('/') {
        return Err(GateRejection::new(400, "invalid path"));
    }

    let low = raw_path.to_ascii_lowercase();
    if low.contains("..")
        || low.contains("%2e")
        || low.contains("%252e")
        || low.contains("%2f")
        || low.contains("%5c")
        || low.contains('\\')
        || low.contains("%00")
        || raw_path.contains('\0')
    {
        return Err(GateRejection::new(400, "invalid path"));
    }

    let bytes = raw_path.as_bytes();
    let mut decoded = String::with_capacity(bytes.len());
    let mut i = 0;
    while i < bytes.len() {
        if bytes[i] == b'%' {
            if i + 2 >= bytes.len() {
                return Err(GateRejection::new(400, "invalid percent encoding"));
            }
            let hex_str = std::str::from_utf8(&bytes[i + 1..i + 3])
                .map_err(|_| GateRejection::new(400, "invalid percent encoding"))?;
            let val = u8::from_str_radix(hex_str, 16)
                .map_err(|_| GateRejection::new(400, "invalid percent encoding"))?;
            if val == b'/' || val == b'\\' || val == b'.' || val < 0x20 || val == 0x7f {
                return Err(GateRejection::new(400, "invalid path"));
            }
            if val.is_ascii_alphanumeric() || matches!(val, b'-' | b'_' | b'~' | b':' | b'@') {
                decoded.push(val as char);
            } else {
                decoded.push('%');
                decoded.push_str(&hex_str.to_ascii_uppercase());
            }
            i += 3;
        } else {
            let ch = raw_path[i..].chars().next().unwrap();
            decoded.push(ch);
            i += ch.len_utf8();
        }
    }

    let trailing_slash = decoded.len() > 1 && decoded.ends_with('/');
    let mut segments: Vec<&str> = Vec::new();
    for seg in decoded.split('/') {
        if seg.is_empty() || seg == "." {
            continue;
        }
        if seg == ".." || seg.to_ascii_lowercase().contains("%2e") {
            return Err(GateRejection::new(400, "invalid path"));
        }
        segments.push(seg);
    }

    let mut normalized = if segments.is_empty() {
        "/".to_string()
    } else {
        let mut s = String::with_capacity(decoded.len());
        for seg in &segments {
            s.push('/');
            s.push_str(seg);
        }
        if trailing_slash {
            s.push('/');
        }
        s
    };

    if normalized.contains("..") {
        return Err(GateRejection::new(400, "invalid path"));
    }
    if normalized.is_empty() {
        normalized.push('/');
    }
    Ok(normalized)
}

/// Global ingress check matching `globalIngressLua()` in `tools/pctl/sync.go` + strict CSRF hardening:
/// 1. Validate & normalize path (returns normalized path).
/// 2. Convert `Cookie: pf_access=...` -> `Authorization: Bearer ...`.
/// 3. For cookie-authenticated unsafe methods (`POST/PUT/PATCH/DELETE`), enforce strict same-origin
///    validation (scheme + host + port via `Origin` and/or `Sec-Fetch-Site: same-origin`), rejecting
///    requests missing both headers so legacy/cross-site CSRF cannot bypass the check.
pub fn check_global_ingress(
    raw_path: &str,
    method: &str,
    headers: &HashMap<String, String>,
    trust_forwarded: bool,
) -> Result<(String, Option<String>), GateRejection> {
    let normalized_path = normalize_and_validate_path(raw_path)?;

    if headers.contains_key("authorization") {
        return Ok((normalized_path, None));
    }

    let Some(cookie) = headers.get("cookie") else {
        return Ok((normalized_path, None));
    };
    let Some(token) = extract_cookie(cookie, "pf_access") else {
        return Ok((normalized_path, None));
    };

    if matches!(method, "POST" | "PUT" | "PATCH" | "DELETE") {
        let sfs = headers
            .get("sec-fetch-site")
            .map(|s| s.trim().to_ascii_lowercase())
            .filter(|s| !s.is_empty());
        let origin = headers
            .get("origin")
            .map(|s| s.trim())
            .filter(|s| !s.is_empty());

        if let Some(ref sfs_val) = sfs {
            if sfs_val != "same-origin" {
                return Err(GateRejection::new(
                    403,
                    "cross-site cookie request forbidden",
                ));
            }
        }

        if let Some(origin_val) = origin {
            let Some((orig_scheme, orig_host)) = parse_origin(origin_val) else {
                return Err(GateRejection::new(403, "invalid origin header"));
            };
            let expected_scheme = if trust_forwarded {
                headers
                    .get("x-forwarded-proto")
                    .and_then(|s| s.rsplit(',').next())
                    .map(|s| s.trim().to_ascii_lowercase())
                    .filter(|s| s == "http" || s == "https")
                    .unwrap_or_else(|| "http".to_string())
            } else {
                "http".to_string()
            };
            let req_host = headers
                .get("host")
                .map(|s| normalize_host_port(s, &expected_scheme))
                .unwrap_or_default();
            let xf_host = if trust_forwarded {
                headers
                    .get("x-forwarded-host")
                    .and_then(|s| s.rsplit(',').next())
                    .map(|s| normalize_host_port(s, &expected_scheme))
                    .unwrap_or_default()
            } else {
                String::new()
            };

            let norm_orig_host = normalize_host_port(&orig_host, &orig_scheme);
            let scheme_ok = orig_scheme == expected_scheme;
            let host_ok = !norm_orig_host.is_empty()
                && (norm_orig_host == req_host
                    || (!xf_host.is_empty() && norm_orig_host == xf_host));
            if !scheme_ok || !host_ok {
                return Err(GateRejection::new(403, "origin mismatch"));
            }
        } else if sfs.is_none() {
            return Err(GateRejection::new(
                403,
                "cookie mutation requires Origin or Sec-Fetch-Site",
            ));
        }
    }

    Ok((normalized_path, Some(format!("Bearer {token}"))))
}

fn extract_cookie<'a>(cookie_header: &'a str, name: &str) -> Option<&'a str> {
    for part in cookie_header.split(';') {
        let trimmed = part.trim();
        if let Some((k, v)) = trimmed.split_once('=') {
            if k.trim() == name {
                let val = v.trim();
                if !val.is_empty() {
                    return Some(val);
                }
            }
        }
    }
    None
}

fn parse_origin(origin: &str) -> Option<(String, String)> {
    let (scheme, rest) = if let Some(r) = origin.strip_prefix("https://") {
        ("https", r)
    } else if let Some(r) = origin.strip_prefix("http://") {
        ("http", r)
    } else {
        return None;
    };
    // Origin MUST NOT include path/query/fragment beyond host[:port]
    if rest.contains('/') || rest.contains('?') || rest.contains('#') || rest.is_empty() {
        return None;
    }
    Some((scheme.to_string(), rest.to_ascii_lowercase()))
}

fn normalize_host_port(host: &str, scheme: &str) -> String {
    let h = host.trim().to_ascii_lowercase();
    if scheme == "https" {
        h.strip_suffix(":443").unwrap_or(&h).to_string()
    } else if scheme == "http" {
        h.strip_suffix(":80").unwrap_or(&h).to_string()
    } else {
        h
    }
}

/// Case-insensitive `Bearer <token>` extractor matching Go `pfauth` & RFC 6750.
pub fn strip_bearer(raw: &str) -> Option<&str> {
    let trimmed = raw.trim();
    if trimmed.is_empty() {
        return None;
    }
    if trimmed.len() >= 7 && trimmed[..7].eq_ignore_ascii_case("bearer ") {
        let rest = trimmed[7..].trim();
        if !rest.is_empty() && !rest.contains(char::is_whitespace) {
            return Some(rest);
        }
        return None;
    }
    if !trimmed.contains(char::is_whitespace) {
        Some(trimmed)
    } else {
        None
    }
}

/// Verify RS256 JWT signature, issuer (`iss`), and `exp` against `consumers[].jwt_secrets[]` keys.
/// Enforces `iss == policy.expected_issuer` in BOTH `iss` and `kid` rotation modes (RFC 8725 §3.12).
pub fn verify_rs256_jwt(
    auth_header: &str,
    policy: &JwtPolicy,
    jwt_keys: &HashMap<String, Arc<RsaPublicKey>>,
) -> Result<JwtClaims, GateRejection> {
    let token = strip_bearer(auth_header).ok_or_else(|| GateRejection::new(401, "Unauthorized"))?;
    let parts: Vec<&str> = token.split('.').collect();
    if parts.len() != 3 {
        return Err(GateRejection::new(401, "invalid token"));
    }

    let header_bytes = URL_SAFE_NO_PAD
        .decode(parts[0])
        .map_err(|_| GateRejection::new(401, "invalid token header"))?;
    let header: JwtHeader = serde_json::from_slice(&header_bytes)
        .map_err(|_| GateRejection::new(401, "invalid token header"))?;

    if header.alg.as_deref() != Some("RS256") {
        return Err(GateRejection::new(401, "unsupported jwt alg"));
    }

    let payload_bytes = URL_SAFE_NO_PAD
        .decode(parts[1])
        .map_err(|_| GateRejection::new(401, "invalid token payload"))?;
    let claims: JwtClaims = serde_json::from_slice(&payload_bytes)
        .map_err(|_| GateRejection::new(401, "invalid token claims"))?;

    // Always validate issuer regardless of whether key lookup uses `iss` or `kid`
    if claims.iss.as_deref() != Some(policy.expected_issuer.as_str()) {
        return Err(GateRejection::new(401, "invalid token issuer"));
    }

    let lookup_key = if policy.key_claim_name == "kid" {
        header
            .kid
            .as_deref()
            .ok_or_else(|| GateRejection::new(401, "token missing kid"))?
    } else {
        claims
            .iss
            .as_deref()
            .ok_or_else(|| GateRejection::new(401, "token missing iss"))?
    };

    let pub_key = jwt_keys
        .get(lookup_key)
        .ok_or_else(|| GateRejection::new(401, "unknown token signing key"))?;

    let sig_bytes = URL_SAFE_NO_PAD
        .decode(parts[2])
        .map_err(|_| GateRejection::new(401, "invalid token signature"))?;
    let signature = rsa::pkcs1v15::Signature::try_from(sig_bytes.as_slice())
        .map_err(|_| GateRejection::new(401, "invalid token signature"))?;

    let signing_input = format!("{}.{}", parts[0], parts[1]);
    let verifying_key = VerifyingKey::<Sha256>::new((**pub_key).clone());
    verifying_key
        .verify(signing_input.as_bytes(), &signature)
        .map_err(|_| GateRejection::new(401, "invalid signature"))?;

    if policy.verify_exp {
        let exp = claims
            .exp
            .ok_or_else(|| GateRejection::new(401, "token missing exp"))?;
        let now = SystemTime::now()
            .duration_since(UNIX_EPOCH)
            .unwrap_or_default()
            .as_secs();
        if now >= exp {
            return Err(GateRejection::new(401, "token expired"));
        }
    }

    Ok(claims)
}

/// Cryptographically verify an OBO delegated `X-PF-User-Token` header:
/// must be a valid RS256-signed, unexpired `access` token issued by `expected_issuer`.
pub fn verify_obo_user_token(
    raw_header: &str,
    policy: &JwtPolicy,
    jwt_keys: &HashMap<String, Arc<RsaPublicKey>>,
) -> Result<JwtClaims, GateRejection> {
    let claims = verify_rs256_jwt(raw_header, policy, jwt_keys)
        .map_err(|_| GateRejection::new(401, "invalid delegated user token"))?;
    if claims.token_type.as_deref() != Some("access") {
        return Err(GateRejection::new(
            401,
            "delegated user token must be access token",
        ));
    }
    Ok(claims)
}

#[derive(Debug, Default)]
pub struct AuthOutcome {
    pub claims: Option<JwtClaims>,
    pub obo_claims: Option<JwtClaims>,
    pub trusted_app_key: Option<String>,
}

/// Enforce route-level PlatFarm policies after JWT verification:
/// - Strict tokenType allowlist:
///   - `open_scope` routes: `app` (must carry required scope) | `access` | `service`
///   - ordinary protected & admin routes: `access` | `service` ONLY (`refresh` & `app` rejected!)
/// - `service_call_gate`: `service` token must hold `<svc>` or `<svc>:*` scope
/// - `admin_role_required`: require `role == "admin"` for `access`, allow authorized `service`
/// - OBO `X-PF-User-Token` on `service` calls: cryptographically verified as an `access` token
pub fn enforce_route_gates(
    route: &CompiledRoute,
    method: &str,
    auth_header: Option<&str>,
    obo_header: Option<&str>,
    jwt_keys: &HashMap<String, Arc<RsaPublicKey>>,
) -> Result<AuthOutcome, GateRejection> {
    let Some(jwt_policy) = &route.jwt else {
        return Ok(AuthOutcome::default());
    };

    if method.eq_ignore_ascii_case("OPTIONS") && !jwt_policy.run_on_preflight {
        return Ok(AuthOutcome::default());
    }

    let hdr = auth_header.ok_or_else(|| GateRejection::new(401, "token required"))?;
    let claims = verify_rs256_jwt(hdr, jwt_policy, jwt_keys)?;
    let token_type = claims.token_type.as_deref().unwrap_or("");
    let mut trusted_app_key: Option<String> = None;

    // 1. Token type allowlist + open route dual-track gate
    if let Some(open) = &route.open_scope {
        match token_type {
            "app" => {
                let qualified = format!("{}:{}", open.service_id, open.scope);
                let allowed = claims
                    .scopes
                    .iter()
                    .any(|s| s == &open.scope || s == &qualified);
                if !allowed {
                    return Err(GateRejection::new(
                        403,
                        format!("missing scope {}", open.scope),
                    ));
                }
                trusted_app_key = Some(claims.app_key.clone().unwrap_or_default());
            }
            "access" | "service" => {}
            _ => return Err(GateRejection::new(403, "unsupported token type")),
        }
    } else {
        // Non-open protected/admin routes MUST NOT accept `refresh` or `app` tokens
        match token_type {
            "access" | "service" => {}
            "app" => {
                return Err(GateRejection::new(
                    403,
                    "app token not allowed on this route",
                ));
            }
            _ => return Err(GateRejection::new(403, "unsupported token type")),
        }
    }

    // 2. Service-to-service call gate (`permissions.calls`)
    if let Some(target_svc) = &route.service_call_gate {
        if token_type == "service" {
            let prefix = format!("{target_svc}:");
            let allowed = claims
                .scopes
                .iter()
                .any(|s| s == target_svc || s.starts_with(&prefix));
            if !allowed {
                return Err(GateRejection::new(
                    403,
                    format!(
                        "service token lacks a {target_svc} scope (declare it in permissions.calls)"
                    ),
                ));
            }
        }
    }

    // 3. Admin route L2 gate
    if route.admin_role_required {
        match token_type {
            "access" => {
                if claims.role.as_deref() != Some("admin") {
                    return Err(GateRejection::new(403, "admin role required"));
                }
            }
            "service" => {}
            _ => {
                return Err(GateRejection::new(
                    403,
                    "admin or service token required",
                ));
            }
        }
    }

    // 4. Cryptographically verify OBO delegated user token if present on a service call
    let obo_claims = if token_type == "service" {
        if let Some(raw_obo) = obo_header.map(|s| s.trim()).filter(|s| !s.is_empty()) {
            Some(verify_obo_user_token(raw_obo, jwt_policy, jwt_keys)?)
        } else {
            None
        }
    } else {
        None
    };

    Ok(AuthOutcome {
        claims: Some(claims),
        obo_claims,
        trusted_app_key,
    })
}
