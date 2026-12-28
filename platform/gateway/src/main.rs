mod admin;
mod auth;
mod config;
mod crypto;
mod proxy;
mod redis_store;
mod router;
mod upstream;

use crate::admin::{check_health, run_admin_server, validate_admin_bind};
use crate::config::{non_empty_env, CompiledConfig};
use crate::proxy::PlatfarmGateway;
use arc_swap::ArcSwap;
use async_trait::async_trait;
use pingora_core::server::configuration::ServerConf;
use pingora_core::server::{Server, ShutdownWatch};
use pingora_core::services::background::{background_service, BackgroundService};
use pingora_proxy::http_proxy_service;
use std::sync::Arc;

struct AdminBackgroundService {
    bind_addr: String,
    config: Arc<ArcSwap<CompiledConfig>>,
    admin_token: Option<String>,
}

#[async_trait]
impl BackgroundService for AdminBackgroundService {
    async fn start(&self, mut shutdown: ShutdownWatch) {
        tokio::select! {
            _ = run_admin_server(
                self.bind_addr.clone(),
                Arc::clone(&self.config),
                self.admin_token.clone(),
            ) => {}
            _ = shutdown.changed() => {
                log::info!("admin server shutting down");
            }
        }
    }
}

fn main() {
    env_logger::Builder::from_env(env_logger::Env::default().default_filter_or("info")).init();

    let args: Vec<String> = std::env::args().collect();
    let admin_listen = non_empty_env(&["PF_GATEWAY_ADMIN_LISTEN", "KONG_ADMIN_LISTEN"])
        .unwrap_or_else(|| "127.0.0.1:8001".to_string());
    let proxy_listen = non_empty_env(&["PF_GATEWAY_LISTEN"])
        .unwrap_or_else(|| "0.0.0.0:8000".to_string());
    let admin_token = non_empty_env(&["PF_GATEWAY_ADMIN_TOKEN"]);

    // Docker healthcheck subcommand: `pf-gateway health` (probes both Admin API and Data Plane)
    if args.get(1).map(|s| s.as_str()) == Some("health") {
        let rt = tokio::runtime::Builder::new_current_thread()
            .enable_all()
            .build()
            .expect("build health runtime");
        match rt.block_on(check_health(&admin_listen, &proxy_listen)) {
            Ok(()) => std::process::exit(0),
            Err(e) => {
                eprintln!("pf-gateway unhealthy: {e}");
                std::process::exit(1);
            }
        }
    }

    if let Err(e) = validate_admin_bind(&admin_listen, admin_token.as_deref()) {
        panic!("{e}");
    }

    let config_path = non_empty_env(&["PF_GATEWAY_CONFIG", "KONG_DECLARATIVE_CONFIG"])
        .unwrap_or_else(|| "/kong/kong.yml".to_string());
    let threads: usize = non_empty_env(&["PF_GATEWAY_THREADS", "KONG_NGINX_WORKER_PROCESSES"])
        .and_then(|v| {
            if v.eq_ignore_ascii_case("auto") {
                Some(std::thread::available_parallelism().map(|n| n.get()).unwrap_or(2))
            } else {
                v.parse::<usize>().ok()
            }
        })
        .unwrap_or(2)
        .max(1);
    let grace_period_secs: u64 = non_empty_env(&["PF_GATEWAY_GRACE_PERIOD_SECS"])
        .and_then(|v| v.parse::<u64>().ok())
        .unwrap_or(120)
        .max(5);
    let shutdown_timeout_secs: u64 = non_empty_env(&["PF_GATEWAY_SHUTDOWN_TIMEOUT_SECS"])
        .and_then(|v| v.parse::<u64>().ok())
        .unwrap_or(15)
        .max(5);

    let yaml_raw = std::fs::read_to_string(&config_path)
        .unwrap_or_else(|e| panic!("failed to read gateway config '{config_path}': {e}"));
    let initial_cfg = CompiledConfig::from_yaml(&yaml_raw)
        .unwrap_or_else(|e| panic!("failed to compile gateway config '{config_path}': {e}"));

    log::info!(
        "pf-gateway (Cloudflare Pingora) loaded {} routes, {} JWT keys, {} upstreams from {} (grace={}s)",
        initial_cfg.routes.len(),
        initial_cfg.jwt_keys.len(),
        initial_cfg.upstreams.len(),
        config_path,
        grace_period_secs
    );

    let shared_cfg = Arc::new(ArcSwap::from_pointee(initial_cfg));

    let mut conf = ServerConf::default();
    conf.threads = threads;
    conf.grace_period_seconds = Some(grace_period_secs);
    conf.graceful_shutdown_timeout_seconds = Some(shutdown_timeout_secs);

    let mut server = Server::new_with_opt_and_conf(None, conf);
    server.bootstrap();

    let mut proxy_svc = http_proxy_service(
        &server.configuration,
        PlatfarmGateway::new(Arc::clone(&shared_cfg)),
    );
    proxy_svc.add_tcp(&proxy_listen);
    server.add_service(proxy_svc);

    let admin_svc = background_service(
        "pf-gateway-admin",
        AdminBackgroundService {
            bind_addr: admin_listen,
            config: Arc::clone(&shared_cfg),
            admin_token,
        },
    );
    server.add_service(admin_svc);

    log::info!("pf-gateway proxy listening on http://{proxy_listen} ({threads} Pingora workers)");
    server.run_forever();
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::auth::{check_global_ingress, enforce_route_gates, normalize_and_validate_path, strip_bearer};
    use crate::config::{parse_redis_url, PassiveHealthPolicy};
    use crate::proxy::{redact_uri_for_log, TrustedCidr};
    use crate::router::{match_route, rewrite_upstream_uri};
    use crate::upstream::UpstreamResolver;
    use base64::engine::general_purpose::URL_SAFE_NO_PAD;
    use base64::Engine;
    use rsa::pkcs1v15::SigningKey;
    use rsa::pkcs8::EncodePublicKey;
    use rsa::signature::{SignatureEncoding, Signer};
    use rsa::RsaPrivateKey;
    use sha2::Sha256;
    use std::collections::HashMap;
    use std::net::{IpAddr, SocketAddr};
    use std::time::{SystemTime, UNIX_EPOCH};

    fn sign_rs256(priv_key: &RsaPrivateKey, header: serde_json::Value, claims: serde_json::Value) -> String {
        let h = URL_SAFE_NO_PAD.encode(serde_json::to_vec(&header).unwrap());
        let p = URL_SAFE_NO_PAD.encode(serde_json::to_vec(&claims).unwrap());
        let input = format!("{h}.{p}");
        let signing_key = SigningKey::<Sha256>::new(priv_key.clone());
        let sig = signing_key.sign(input.as_bytes());
        format!("{input}.{}", URL_SAFE_NO_PAD.encode(sig.to_bytes()))
    }

    #[test]
    fn parses_kong3_nested_redis_config_and_rejects_tls_downgrade() {
        let yaml = r#"_format_version: "3.0"
services:
  - name: auth
    url: http://auth:8080
    routes:
      - name: auth-route
        paths: ["/auth"]
        strip_path: false
        plugins:
          - name: rate-limiting
            config: { minute: 60, policy: redis, redis: { host: redis-ext.internal, port: 6380, timeout: 2000, database: 6, username: "acl-user", password: "p@ss:word#1" }, limit_by: ip }
"#;
        let cfg = CompiledConfig::from_yaml(yaml).unwrap();
        let rl_redis = cfg.routes[0].rate_limit.as_ref().unwrap().redis.as_ref().unwrap();
        assert_eq!(rl_redis.host, "redis-ext.internal");
        assert_eq!(rl_redis.port, 6380);
        assert_eq!(rl_redis.database, 6);
        assert_eq!(rl_redis.username.as_deref(), Some("acl-user"));
        assert_eq!(rl_redis.password.as_deref(), Some("p@ss:word#1"));
        assert!(rl_redis.to_connection_info().is_ok());

        let yaml_tls = r#"_format_version: "3.0"
services:
  - name: auth
    url: http://auth:8080
    routes:
      - name: auth-route
        paths: ["/auth"]
        plugins:
          - name: rate-limiting
            config: { minute: 60, policy: redis, redis: { host: r.example.com, port: 6379, database: 0, ssl: true }, limit_by: ip }
"#;
        assert!(CompiledConfig::from_yaml(yaml_tls).is_err());

        let parsed = parse_redis_url("redis://user%401:p%40ss%3A2@10.0.0.5:6381/3").unwrap();
        assert_eq!(parsed.username.as_deref(), Some("user@1"));
        assert_eq!(parsed.password.as_deref(), Some("p@ss:2"));
        assert_eq!(parsed.database, 3);
    }

    #[test]
    fn anchored_regex_and_path_normalization_block_auth_bypass() {
        let yaml = r#"_format_version: "3.0"
services:
  - name: svc-demo
    url: http://svc-demo:8080
    routes:
      - name: svc-demo-public-0
        paths: ["~/api/demo/public(?:/.*)?$"]
        strip_path: false
      - name: svc-demo-admin-0
        paths: ["~/api/demo/admin(?:/.*)?$"]
        regex_priority: 100
        strip_path: false
        plugins:
          - name: jwt
            config: { key_claim_name: iss, claims_to_verify: ["exp"], run_on_preflight: false }
      - name: svc-demo-protected
        paths: ["/api/demo"]
        strip_path: false
        plugins:
          - name: jwt
            config: { key_claim_name: iss, claims_to_verify: ["exp"], run_on_preflight: false }
"#;
        let cfg = CompiledConfig::from_yaml(yaml).unwrap();

        let m = match_route(&cfg.routes, "GET", "/api/demo/secret/api/demo/public", &HashMap::new()).unwrap();
        assert_eq!(m.route.name, "svc-demo-protected");

        // Kong 3.9 traditional_compat parity: plain prefix `/api/demo` matches `/api/demox`
        // while anchored regex `~/api/demo/public(?:/.*)?$` enforces segment boundary.
        let mx = match_route(&cfg.routes, "GET", "/api/demox", &HashMap::new()).unwrap();
        assert_eq!(mx.route.name, "svc-demo-protected");
        let mpub_spoof = match_route(&cfg.routes, "GET", "/api/demo/publicx", &HashMap::new()).unwrap();
        assert_eq!(mpub_spoof.route.name, "svc-demo-protected");

        for raw in [
            "/api/demo/%61dmin/users",
            "/api/demo//admin/users",
            "/api/demo/./admin/users",
        ] {
            let norm = normalize_and_validate_path(raw).unwrap();
            assert_eq!(norm, "/api/demo/admin/users");
            let m = match_route(&cfg.routes, "GET", &norm, &HashMap::new()).unwrap();
            assert_eq!(m.route.name, "svc-demo-admin-0");
        }

        for bad in [
            "/api/demo/%2e%2e/secret",
            "/api/demo/%252e%252e/secret",
            "/api/demo/admin%2fusers",
            "/api/demo/admin%5cusers",
            "http://evil.com/api/demo",
        ] {
            assert_eq!(normalize_and_validate_path(bad).unwrap_err().status, 400);
        }
    }

    #[test]
    fn jwt_enforces_iss_in_kid_mode_and_strict_token_type_and_obo() {
        let mut rng = rand::thread_rng();
        let priv_key = RsaPrivateKey::new(&mut rng, 2048).unwrap();
        let pub_pem = priv_key.to_public_key().to_public_key_pem(rsa::pkcs8::LineEnding::LF).unwrap();
        let now = SystemTime::now().duration_since(UNIX_EPOCH).unwrap().as_secs();

        let yaml = format!(
            r#"_format_version: "3.0"
services:
  - name: svc-trade
    url: http://svc-trade:8080
    routes:
      - name: svc-trade-open-0
        paths: ["/api/trade/orders"]
        methods: ["GET"]
        tags: ["pf-v1", "pf-svc:svc-trade", "pf-open-scope:orders.read", "pf-call-gate:svc-trade", "pf-revoke:1"]
        plugins:
          - name: jwt
            config: {{ key_claim_name: kid, claims_to_verify: ["exp"], run_on_preflight: false }}
      - name: svc-trade-protected
        paths: ["/api/trade"]
        tags: ["pf-v1", "pf-svc:svc-trade", "pf-call-gate:svc-trade", "pf-revoke:1"]
        plugins:
          - name: jwt
            config: {{ key_claim_name: kid, claims_to_verify: ["exp"], run_on_preflight: false }}
consumers:
  - username: pf-auth-issuer
    jwt_secrets:
      - key: key-v2
        algorithm: RS256
        rsa_public_key: |
{}
"#,
            pub_pem.lines().map(|l| format!("          {l}")).collect::<Vec<_>>().join("\n")
        );
        let cfg = CompiledConfig::from_yaml(&yaml).unwrap();
        let open_route = cfg.routes.iter().find(|r| r.name == "svc-trade-open-0").unwrap();
        let prot_route = cfg.routes.iter().find(|r| r.name == "svc-trade-protected").unwrap();

        // 1. kid rotation mode MUST still require iss=pf-auth
        let bad_iss_tok = sign_rs256(
            &priv_key,
            serde_json::json!({"alg": "RS256", "kid": "key-v2"}),
            serde_json::json!({"iss": "evil-issuer", "exp": now + 300, "tokenType": "access", "tokenId": "t1"}),
        );
        assert_eq!(
            enforce_route_gates(prot_route, "GET", Some(&format!("Bearer {bad_iss_tok}")), None, &cfg.jwt_keys)
                .unwrap_err()
                .status,
            401
        );

        // 2. Refresh token & app token MUST be rejected on ordinary protected routes
        let refresh_tok = sign_rs256(
            &priv_key,
            serde_json::json!({"alg": "RS256", "kid": "key-v2"}),
            serde_json::json!({"iss": "pf-auth", "exp": now + 300, "tokenType": "refresh", "tokenId": "r1"}),
        );
        assert_eq!(
            enforce_route_gates(prot_route, "GET", Some(&format!("Bearer {refresh_tok}")), None, &cfg.jwt_keys)
                .unwrap_err()
                .status,
            403
        );
        let app_tok = sign_rs256(
            &priv_key,
            serde_json::json!({"alg": "RS256", "kid": "key-v2"}),
            serde_json::json!({"iss": "pf-auth", "exp": now + 300, "tokenType": "app", "appKey": "ak_1", "scopes": ["orders.read"]}),
        );
        assert_eq!(
            enforce_route_gates(prot_route, "GET", Some(&format!("Bearer {app_tok}")), None, &cfg.jwt_keys)
                .unwrap_err()
                .status,
            403
        );
        // App token IS allowed on declared open route with matching scope (case-insensitive BEARER)
        let ok_open = enforce_route_gates(open_route, "GET", Some(&format!("BEARER {app_tok}")), None, &cfg.jwt_keys).unwrap();
        assert_eq!(ok_open.trusted_app_key.as_deref(), Some("ak_1"));

        // 3. Service call with malformed OBO X-PF-User-Token MUST be rejected with 401 (never silently skip revocation)
        let svc_tok = sign_rs256(
            &priv_key,
            serde_json::json!({"alg": "RS256", "kid": "key-v2"}),
            serde_json::json!({"iss": "pf-auth", "exp": now + 300, "tokenType": "service", "scopes": ["svc-trade:read"]}),
        );
        assert_eq!(
            enforce_route_gates(prot_route, "GET", Some(&format!("Bearer {svc_tok}")), Some("not-a-valid-jwt"), &cfg.jwt_keys)
                .unwrap_err()
                .status,
            401
        );
        // Service call with valid signed access OBO token succeeds & returns verified obo_claims
        let user_tok = sign_rs256(
            &priv_key,
            serde_json::json!({"alg": "RS256", "kid": "key-v2"}),
            serde_json::json!({"iss": "pf-auth", "exp": now + 300, "tokenType": "access", "tokenId": "u-tid-99", "userId": 42}),
        );
        let ok_obo = enforce_route_gates(
            prot_route,
            "GET",
            Some(&format!("Bearer {svc_tok}")),
            Some(&format!("bEaReR {user_tok}")),
            &cfg.jwt_keys,
        )
        .unwrap();
        assert_eq!(ok_obo.obo_claims.as_ref().unwrap().effective_token_id(), Some("u-tid-99"));
        assert_eq!(strip_bearer("BEARER abc.def.ghi"), Some("abc.def.ghi"));
    }

    #[test]
    fn fail_closed_on_unsupported_plugins_and_missing_data_secret() {
        let bad_plugin_yaml = r#"_format_version: "3.0"
services:
  - name: svc-a
    url: http://svc-a:8080
    routes:
      - name: r1
        paths: ["/api/a"]
        plugins:
          - name: acl
            config: { allow: ["admins"] }
"#;
        assert!(CompiledConfig::from_yaml(bad_plugin_yaml).is_err());

        let bad_lua_yaml = r#"_format_version: "3.0"
services:
  - name: svc-a
    url: http://svc-a:8080
    routes:
      - name: r1
        paths: ["/api/a"]
        plugins:
          - name: pre-function
            config:
              access:
                - "return kong.response.exit(403, { error = 'custom unknown check' })"
"#;
        assert!(CompiledConfig::from_yaml(bad_lua_yaml).is_err());

        // Route declaring pf-auth:jwt without a jwt plugin fails closed
        let missing_jwt_yaml = r#"_format_version: "3.0"
services:
  - name: svc-a
    url: http://svc-a:8080
    routes:
      - name: r1
        paths: ["/api/a"]
        tags: ["pf-v1", "pf-svc:svc-a", "pf-auth:jwt"]
"#;
        assert!(CompiledConfig::from_yaml(missing_jwt_yaml).is_err());

        // Service-level plugins fail closed
        let svc_plugin_yaml = r#"_format_version: "3.0"
services:
  - name: svc-a
    url: http://svc-a:8080
    plugins:
      - name: acl
        config: {}
    routes:
      - name: r1
        paths: ["/api/a"]
"#;
        assert!(CompiledConfig::from_yaml(svc_plugin_yaml).is_err());

        // Route declaring pf-encrypt:v1 without PF_DATA_SECRET fails closed
        let enc_yaml = r#"_format_version: "3.0"
services:
  - name: svc-file
    url: http://svc-file:8080
    routes:
      - name: svc-file-protected
        paths: ["/api/file"]
        tags: ["pf-v1", "pf-svc:svc-file", "pf-encrypt:v1", "pf-encrypt-exempt:%2Fhealthz"]
"#;
        if std::env::var("PF_DATA_SECRET").ok().filter(|s| !s.trim().is_empty()).is_none() {
            assert!(CompiledConfig::from_yaml(enc_yaml).is_err());
        }
    }

    #[test]
    fn cookie_csrf_enforces_scheme_host_and_requires_header_on_mutations() {
        let mut hdrs = HashMap::new();
        hdrs.insert("cookie".to_string(), "pf_access=tok123".to_string());
        hdrs.insert("host".to_string(), "fc.mmom.com".to_string());
        hdrs.insert("x-forwarded-proto".to_string(), "https".to_string());

        // Missing both Origin and Sec-Fetch-Site on POST must be rejected (403)
        assert_eq!(check_global_ingress("/api/trade/orders", "POST", &hdrs, true).unwrap_err().status, 403);

        // Scheme mismatch (http Origin on https request) must be rejected (403)
        hdrs.insert("origin".to_string(), "http://fc.mmom.com".to_string());
        assert_eq!(check_global_ingress("/api/trade/orders", "POST", &hdrs, true).unwrap_err().status, 403);

        // Exact https same-origin succeeds
        hdrs.insert("origin".to_string(), "https://fc.mmom.com".to_string());
        let (_, bearer) = check_global_ingress("/api/trade/orders", "POST", &hdrs, true).unwrap();
        assert_eq!(bearer.as_deref(), Some("Bearer tok123"));
    }

    #[test]
    fn redacts_sensitive_order_tokens_and_validates_admin_bind() {
        assert_eq!(
            redact_uri_for_log("/api/trade/public/orders/LW-20261226-SECRET99/checkout?token=abc"),
            "/api/trade/public/orders/<redacted>/checkout"
        );
        assert_eq!(
            redact_uri_for_log("/pay/0123456789abcdef0123456789abcdef"),
            "/pay/<redacted>"
        );
        assert_eq!(
            redact_uri_for_log("/api/storefront/catalog/fc-coins"),
            "/api/storefront/catalog/fc-coins"
        );

        assert!(validate_admin_bind("127.0.0.1:8001", None).is_ok());
        assert!(validate_admin_bind("0.0.0.0:8001", None).is_err());
        assert!(validate_admin_bind("0.0.0.0:8001", Some("super-secret-admin-token")).is_ok());
    }

    #[test]
    fn strip_path_partial_regex_and_upstream_weight_zero_and_health() {
        assert_eq!(rewrite_upstream_uri("/platform/info", None, 14, true, ""), "/");
        assert_eq!(rewrite_upstream_uri("/api/v1foo", Some("a=1"), 7, true, ""), "/foo?a=1");

        let yaml_zero = r#"_format_version: "3.0"
services:
  - name: svc-a
    url: http://svc-a.upstream:8080
    routes:
      - name: r1
        paths: ["/api/a"]
upstreams:
  - name: svc-a.upstream
    targets:
      - target: 127.0.0.1:19991
        weight: 0
      - target: 127.0.0.1:19992
        weight: 100
"#;
        let cfg = CompiledConfig::from_yaml(yaml_zero).unwrap();
        let up = cfg.upstreams.get("svc-a.upstream").unwrap();
        assert_eq!(up.targets.len(), 1);
        assert_eq!(up.targets[0].port, 19992);

        let rt = tokio::runtime::Builder::new_current_thread().enable_all().build().unwrap();
        let resolver = UpstreamResolver::new();
        let policy = PassiveHealthPolicy { tcp_failures: 1, ..Default::default() };
        let bad_addr: SocketAddr = "127.0.0.1:19992".parse().unwrap();
        resolver.record_tcp_failure("127.0.0.1:19992", Some(bad_addr), &policy);
        // Recovery fallback still returns address if only 1 exists and not yet tried
        let (addr, _, _, _) = rt.block_on(resolver.select_peer(&cfg, &cfg.routes[0], &[])).unwrap();
        assert_eq!(addr, bad_addr);

        // Multi-target: cooling addr on target #1 MUST be skipped in favor of healthy target #2
        let yaml_two = r#"_format_version: "3.0"
services:
  - name: svc-b
    url: http://svc-b.upstream:8080
    routes:
      - name: r2
        paths: ["/api/b"]
upstreams:
  - name: svc-b.upstream
    targets:
      - target: 127.0.0.1:19991
        weight: 100
      - target: 127.0.0.1:19992
        weight: 100
"#;
        let cfg_two = CompiledConfig::from_yaml(yaml_two).unwrap();
        let res2 = UpstreamResolver::new();
        let addr1: SocketAddr = "127.0.0.1:19991".parse().unwrap();
        res2.record_tcp_failure("127.0.0.1:19991", Some(addr1), &policy);
        for _ in 0..5 {
            let (chosen, _, _, _) = rt.block_on(res2.select_peer(&cfg_two, &cfg_two.routes[0], &[])).unwrap();
            assert_eq!(chosen.port(), 19992, "cooling target #1 must never beat healthy target #2");
        }

        let c = TrustedCidr::parse("172.18.0.0/16").unwrap();
        assert!(c.contains("172.18.0.5".parse::<IpAddr>().unwrap()));
        assert!(c.contains("::ffff:172.18.0.5".parse::<IpAddr>().unwrap()));
        assert!(!c.contains("172.19.0.5".parse::<IpAddr>().unwrap()));

        // PF_REVOKE_FAIL_CLOSED=true MUST return 503 even when redis_cfg is None
        let strict_store = crate::redis_store::RedisStore::with_policy(true);
        let dummy_claims = crate::auth::JwtClaims {
            iss: Some("pf-auth".to_string()),
            exp: Some(9999999999),
            iat: Some(100),
            token_type: Some("access".to_string()),
            token_id: Some("tid-1".to_string()),
            jti: None,
            user_id: Some(serde_json::json!(1)),
            role: Some("user".to_string()),
            scopes: vec![],
            app_key: None,
        };
        let rev_err = rt.block_on(strict_store.check_revocation(None, &dummy_claims, None)).unwrap_err();
        assert_eq!(rev_err.status, 503);
    }
}
