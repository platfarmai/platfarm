mod admin;
mod auth;
mod config;
mod crypto;
mod proxy;
mod redis_store;
mod router;
mod upstream;

use crate::admin::{check_health, run_admin_server};
use crate::config::CompiledConfig;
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
}

#[async_trait]
impl BackgroundService for AdminBackgroundService {
    async fn start(&self, mut shutdown: ShutdownWatch) {
        tokio::select! {
            _ = run_admin_server(self.bind_addr.clone(), Arc::clone(&self.config)) => {}
            _ = shutdown.changed() => {
                log::info!("admin server shutting down");
            }
        }
    }
}

fn main() {
    env_logger::Builder::from_env(env_logger::Env::default().default_filter_or("info")).init();

    let args: Vec<String> = std::env::args().collect();
    let admin_listen = std::env::var("PF_GATEWAY_ADMIN_LISTEN")
        .or_else(|_| std::env::var("KONG_ADMIN_LISTEN"))
        .unwrap_or_else(|_| "127.0.0.1:8001".to_string());

    // Docker healthcheck subcommand: `pf-gateway health`
    if args.get(1).map(|s| s.as_str()) == Some("health") {
        let rt = tokio::runtime::Builder::new_current_thread()
            .enable_all()
            .build()
            .expect("build health runtime");
        match rt.block_on(check_health(&admin_listen)) {
            Ok(()) => std::process::exit(0),
            Err(e) => {
                eprintln!("pf-gateway unhealthy: {e}");
                std::process::exit(1);
            }
        }
    }

    let config_path = std::env::var("PF_GATEWAY_CONFIG")
        .or_else(|_| std::env::var("KONG_DECLARATIVE_CONFIG"))
        .unwrap_or_else(|_| "/kong/kong.yml".to_string());
    let proxy_listen = std::env::var("PF_GATEWAY_LISTEN")
        .unwrap_or_else(|_| "0.0.0.0:8000".to_string());
    let threads: usize = std::env::var("PF_GATEWAY_THREADS")
        .or_else(|_| std::env::var("KONG_NGINX_WORKER_PROCESSES"))
        .ok()
        .and_then(|v| {
            if v.eq_ignore_ascii_case("auto") {
                Some(std::thread::available_parallelism().map(|n| n.get()).unwrap_or(2))
            } else {
                v.parse::<usize>().ok()
            }
        })
        .unwrap_or(2)
        .max(1);

    let yaml_raw = std::fs::read_to_string(&config_path)
        .unwrap_or_else(|e| panic!("failed to read gateway config '{config_path}': {e}"));
    let initial_cfg = CompiledConfig::from_yaml(&yaml_raw)
        .unwrap_or_else(|e| panic!("failed to compile gateway config '{config_path}': {e}"));

    log::info!(
        "pf-gateway (Cloudflare Pingora) loaded {} routes, {} JWT keys, {} upstreams from {}",
        initial_cfg.routes.len(),
        initial_cfg.jwt_keys.len(),
        initial_cfg.upstreams.len(),
        config_path
    );

    let shared_cfg = Arc::new(ArcSwap::from_pointee(initial_cfg));

    let mut conf = ServerConf::default();
    conf.threads = threads;
    conf.grace_period_seconds = Some(5);
    conf.graceful_shutdown_timeout_seconds = Some(5);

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
        },
    );
    server.add_service(admin_svc);

    log::info!("pf-gateway proxy listening on http://{proxy_listen} ({threads} Pingora workers)");
    server.run_forever();
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::auth::{check_global_ingress, enforce_route_gates, normalize_and_validate_path};
    use crate::config::parse_redis_url;
    use crate::proxy::TrustedCidr;
    use crate::router::{match_route, rewrite_upstream_uri};
    use base64::engine::general_purpose::URL_SAFE_NO_PAD;
    use base64::Engine;
    use rsa::pkcs1v15::SigningKey;
    use rsa::pkcs8::EncodePublicKey;
    use rsa::signature::{SignatureEncoding, Signer};
    use rsa::RsaPrivateKey;
    use sha2::Sha256;
    use std::collections::HashMap;
    use std::net::IpAddr;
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

        // rediss:// / ssl: true must fail config load rather than silently downgrade to plaintext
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

        // Suffix-spoofed path MUST NOT match unanchored public regex; must land on -protected!
        let m = match_route(&cfg.routes, "GET", "/api/demo/secret/api/demo/public", &HashMap::new()).unwrap();
        assert_eq!(m.route.name, "svc-demo-protected");

        // Percent-encoded / double-slash / dot-segment admin paths normalize & hit admin gate!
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

        // Encoded slash / backslash / traversal rejected with 400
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
    fn trusted_cidr_parsing_and_matching() {
        let c = TrustedCidr::parse("172.18.0.0/16").unwrap();
        assert!(c.contains("172.18.0.5".parse::<IpAddr>().unwrap()));
        assert!(!c.contains("172.19.0.5".parse::<IpAddr>().unwrap()));
        let single = TrustedCidr::parse("127.0.0.1").unwrap();
        assert!(single.contains("127.0.0.1".parse::<IpAddr>().unwrap()));
        assert!(!single.contains("127.0.0.2".parse::<IpAddr>().unwrap()));
    }

    #[test]
    fn rejects_empty_config() {
        assert!(CompiledConfig::from_yaml("_format_version: '3.0'\nservices: []\n").is_err());
    }

    #[test]
    fn parses_real_kong_yml_if_present() {
        let path = "../../gateway/kong.yml";
        if let Ok(raw) = std::fs::read_to_string(path) {
            let cfg = CompiledConfig::from_yaml(&raw).expect("compile real kong.yml");
            assert!(cfg.routes.len() >= 5, "expected >= 5 routes, got {}", cfg.routes.len());
            assert!(cfg.jwt_keys.contains_key("pf-auth"), "missing pf-auth RS256 key");

            let m = match_route(&cfg.routes, "POST", "/auth/login", &HashMap::new()).unwrap();
            assert_eq!(m.route.service_name, "auth");
            let m = match_route(&cfg.routes, "GET", "/platform/console/apps", &HashMap::new()).unwrap();
            assert_eq!(m.route.service_name, "console");
            assert!(m.route.strip_path);
            assert_eq!(
                rewrite_upstream_uri("/platform/console/apps", Some("tab=1"), m.matched_prefix_len, m.route.strip_path, ""),
                "/apps?tab=1"
            );
        }
    }

    #[test]
    fn enforces_ingress_csrf_jwt_and_route_gates() {
        let mut rng = rand::thread_rng();
        let priv_key = RsaPrivateKey::new(&mut rng, 2048).unwrap();
        let pub_pem = priv_key
            .to_public_key()
            .to_public_key_pem(rsa::pkcs8::LineEnding::LF)
            .unwrap();

        let indented_pem = pub_pem
            .lines()
            .map(|l| format!("          {l}"))
            .collect::<Vec<_>>()
            .join("\n");

        let yaml = format!(
            r#"_format_version: "3.0"
services:
  - name: svc-demo
    url: http://svc-demo:8080
    routes:
      - name: svc-demo-open-0
        paths: ["~/api/demo/items(?:/.*)?$"]
        methods: ["GET"]
        strip_path: false
        plugins:
          - name: jwt
            config: {{ key_claim_name: iss, claims_to_verify: ["exp"], run_on_preflight: false }}
          - name: pre-function
            config:
              access:
                - |
                  if s == "svc-demo:read" then ok = true end
                  return kong.response.exit(403, {{ error = "missing scope read" }})
                  return kong.response.exit(403, {{ error = "service token lacks a svc-demo scope (declare it in permissions.calls)" }})
      - name: svc-demo-admin-0
        paths: ["~/api/demo/admin(?:/.*)?$"]
        regex_priority: 100
        strip_path: false
        plugins:
          - name: jwt
            config: {{ key_claim_name: iss, claims_to_verify: ["exp"], run_on_preflight: false }}
          - name: pre-function
            config:
              access:
                - |
                  return kong.response.exit(403, {{ error = "app token forbidden on admin route" }})
                  return kong.response.exit(403, {{ error = "admin role required" }})
                  return kong.response.exit(403, {{ error = "service token lacks a svc-demo scope (declare it in permissions.calls)" }})
consumers:
  - username: pf-auth-issuer
    jwt_secrets:
      - key: pf-auth
        algorithm: RS256
        rsa_public_key: |
{indented_pem}
"#
        );

        let cfg = CompiledConfig::from_yaml(&yaml).unwrap();
        let now = SystemTime::now().duration_since(UNIX_EPOCH).unwrap().as_secs();

        // Cross-site cookie POST rejected
        let mut h = HashMap::new();
        h.insert("cookie".into(), "pf_access=abc".into());
        h.insert("sec-fetch-site".into(), "cross-site".into());
        assert_eq!(check_global_ingress("/api/demo/admin", "POST", &h, false).unwrap_err().status, 403);

        // Valid app token with matching scope passes open route & yields trusted_app_key
        let app_tok = sign_rs256(
            &priv_key,
            serde_json::json!({"alg": "RS256", "typ": "JWT"}),
            serde_json::json!({"iss": "pf-auth", "exp": now + 600, "tokenType": "app", "appKey": "ak_live_1", "scopes": ["svc-demo:read"]}),
        );
        let open_m = match_route(&cfg.routes, "GET", "/api/demo/items", &HashMap::new()).unwrap();
        let out = enforce_route_gates(&open_m.route, "GET", Some(&format!("Bearer {app_tok}")), &cfg.jwt_keys).unwrap();
        assert_eq!(out.trusted_app_key.as_deref(), Some("ak_live_1"));

        // Same app token is forbidden on admin route
        let admin_m = match_route(&cfg.routes, "GET", "/api/demo/admin/users", &HashMap::new()).unwrap();
        assert_eq!(
            enforce_route_gates(&admin_m.route, "GET", Some(&format!("Bearer {app_tok}")), &cfg.jwt_keys)
                .unwrap_err()
                .status,
            403
        );

        // Admin user access token passes admin route
        let admin_tok = sign_rs256(
            &priv_key,
            serde_json::json!({"alg": "RS256", "typ": "JWT"}),
            serde_json::json!({"iss": "pf-auth", "exp": now + 600, "tokenType": "access", "role": "admin", "tokenId": "t1"}),
        );
        assert!(enforce_route_gates(&admin_m.route, "GET", Some(&format!("Bearer {admin_tok}")), &cfg.jwt_keys).is_ok());
    }
}
