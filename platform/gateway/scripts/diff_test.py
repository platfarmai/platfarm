#!/usr/bin/env python3
"""
Container-level integration & Kong 3.9 vs Cloudflare Pingora differential test suite.
Uses only Python stdlib + `openssl` + `docker` CLI so it runs identically locally and in GitHub Actions CI.
"""
import base64
import gzip
import hashlib
import http.client
import http.server
import json
import os
import shutil
import socket
import struct
import subprocess
import sys
import tempfile
import threading
import time

GATEWAY_IMAGE = os.environ.get("PF_GATEWAY_TEST_IMAGE", "pf-gateway:ci")
KONG_IMAGE = os.environ.get("PF_KONG_TEST_IMAGE", "kong:3.9")
REDIS_IMAGE = os.environ.get("PF_REDIS_TEST_IMAGE", "redis:7-alpine")
SKIP_KONG = os.environ.get("PF_DIFF_SKIP_KONG", "0") == "1"


def free_port() -> int:
    with socket.socket(socket.AF_INET, socket.SOCK_STREAM) as s:
        s.bind(("127.0.0.1", 0))
        return s.getsockname()[1]


def b64url(data: bytes) -> str:
    return base64.urlsafe_b64encode(data).rstrip(b"=").decode("ascii")


def gen_rsa_keypair(tmpdir: str):
    priv = os.path.join(tmpdir, "priv.pem")
    pub = os.path.join(tmpdir, "pub.pem")
    subprocess.run(["openssl", "genrsa", "-out", priv, "2048"], check=True, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
    subprocess.run(["openssl", "rsa", "-in", priv, "-pubout", "-out", pub], check=True, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
    with open(pub, "r", encoding="utf-8") as f:
        pub_pem = f.read()
    return priv, pub_pem


def sign_jwt(priv_path: str, header: dict, claims: dict) -> str:
    h = b64url(json.dumps(header, separators=(",", ":")).encode("utf-8"))
    p = b64url(json.dumps(claims, separators=(",", ":")).encode("utf-8"))
    signing_input = f"{h}.{p}".encode("ascii")
    sig = subprocess.check_output(
        ["openssl", "dgst", "-sha256", "-sign", priv_path],
        input=signing_input,
    )
    return f"{h}.{p}.{b64url(sig)}"


def start_ws_echo_server(port: int):
    """Minimal RFC 6455 WebSocket echo server using Python stdlib sockets."""
    srv_sock = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
    srv_sock.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
    srv_sock.bind(("127.0.0.1", port))
    srv_sock.listen(8)

    def handle(conn: socket.socket):
        try:
            req = b""
            while b"\r\n\r\n" not in req:
                chunk = conn.recv(4096)
                if not chunk:
                    return
                req += chunk
            key = ""
            for line in req.decode("latin1").split("\r\n"):
                if line.lower().startswith("sec-websocket-key:"):
                    key = line.split(":", 1)[1].strip()
            accept = base64.b64encode(
                hashlib.sha1((key + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11").encode()).digest()
            ).decode("ascii")
            resp = (
                "HTTP/1.1 101 Switching Protocols\r\n"
                "Upgrade: websocket\r\n"
                "Connection: Upgrade\r\n"
                f"Sec-WebSocket-Accept: {accept}\r\n\r\n"
            )
            conn.sendall(resp.encode("ascii"))
            # Read one masked client text frame and echo it back unmasked
            hdr = conn.recv(2)
            if len(hdr) < 2:
                return
            length = hdr[1] & 0x7F
            mask = conn.recv(4)
            payload = bytearray(conn.recv(length))
            for i in range(len(payload)):
                payload[i] ^= mask[i % 4]
            conn.sendall(bytes([0x81, len(payload)]) + bytes(payload))
        finally:
            conn.close()

    def loop():
        while True:
            try:
                c, _ = srv_sock.accept()
                threading.Thread(target=handle, args=(c,), daemon=True).start()
            except OSError:
                break

    threading.Thread(target=loop, daemon=True).start()
    return srv_sock


class MockUpstreamHandler(http.server.BaseHTTPRequestHandler):
    def log_message(self, fmt, *args):
        return

    def _echo(self):
        if self.path == "/api/demo/sse":
            self.send_response(200)
            self.send_header("Content-Type", "text/event-stream")
            self.send_header("Cache-Control", "no-cache")
            self.end_headers()
            self.wfile.write(b"data: chunk-1\n\n")
            self.wfile.flush()
            time.sleep(0.45)
            self.wfile.write(b"data: chunk-2\n\n")
            self.wfile.flush()
            return

        if self.path == "/api/file/gzip":
            payload = gzip.compress(b'{"secret":"must-not-leak-plain"}')
            self.send_response(200)
            self.send_header("Content-Type", "application/json")
            self.send_header("Content-Encoding", "gzip")
            self.send_header("Content-Length", str(len(payload)))
            self.end_headers()
            self.wfile.write(payload)
            return

        body = json.dumps({
            "method": self.command,
            "path": self.path,
            "headers": {k.lower(): v for k, v in self.headers.items()},
        }).encode("utf-8")
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def do_GET(self):
        self._echo()

    def do_POST(self):
        length = int(self.headers.get("Content-Length", "0"))
        if length > 0:
            self.rfile.read(length)
        self._echo()


def http_req(port: int, method: str, path: str, headers: dict = None, body: bytes = None):
    conn = http.client.HTTPConnection("127.0.0.1", port, timeout=10)
    try:
        conn.request(method, path, body=body, headers=headers or {})
        resp = conn.getresponse()
        data = resp.read()
        hdrs = {k.lower(): v for k, v in resp.getheaders()}
        return resp.status, hdrs, data
    finally:
        conn.close()


def wait_http(port: int, path: str, headers: dict = None, timeout: float = 25.0):
    deadline = time.time() + timeout
    while time.time() < deadline:
        try:
            st, _, _ = http_req(port, "GET", path, headers=headers)
            if st == 200:
                return
        except Exception:
            pass
        time.sleep(0.3)
    raise RuntimeError(f"timed out waiting for http://127.0.0.1:{port}{path}")


def build_kong_yml(upstream_port: int, dead_port: int, ws_port: int, redis_port: int, pub_pem: str) -> str:
    indented_pem = "\n".join("          " + line for line in pub_pem.strip().splitlines())
    return f"""_format_version: "3.0"
services:
  - name: auth
    url: http://127.0.0.1:{upstream_port}
    retries: 2
    routes:
      - name: platform-info
        paths: ["/platform/info"]
        strip_path: true
        tags: ["pf-v1", "pf-svc:auth", "pf-auth:public"]
  - name: svc-ws
    url: http://127.0.0.1:{ws_port}
    retries: 0
    routes:
      - name: svc-ws-route
        paths: ["/ws"]
        strip_path: false
        tags: ["pf-v1", "pf-svc:svc-ws", "pf-auth:public"]
  - name: svc-ha
    url: http://svc-ha.upstream:{upstream_port}
    retries: 2
    routes:
      - name: svc-ha-route
        paths: ["/api/ha"]
        strip_path: false
        tags: ["pf-v1", "pf-svc:svc-ha", "pf-auth:public"]
  - name: svc-demo
    url: http://127.0.0.1:{upstream_port}
    retries: 2
    routes:
      - name: svc-demo-public-0
        paths: ['~/api/demo/public(?:/.*)?$']
        strip_path: false
        tags: ["pf-v1", "pf-svc:svc-demo", "pf-auth:public"]
        plugins:
          - name: rate-limiting
            config: {{ minute: 3, policy: redis, redis: {{ host: 127.0.0.1, port: {redis_port}, timeout: 2000, database: 0 }}, limit_by: ip }}
      - name: svc-demo-sse
        paths: ["/api/demo/sse"]
        strip_path: false
        tags: ["pf-v1", "pf-svc:svc-demo", "pf-auth:public"]
      - name: svc-demo-post-short
        paths: ["/api/demo"]
        methods: ["POST"]
        strip_path: false
        tags: ["pf-v1", "pf-svc:svc-demo", "pf-auth:public"]
      - name: svc-demo-open-0
        paths: ["/api/demo/items"]
        methods: ["GET"]
        strip_path: false
        tags: ["pf-v1", "pf-svc:svc-demo", "pf-auth:jwt", "pf-open-scope:read", "pf-call-gate:svc-demo", "pf-revoke:1"]
        plugins:
          - name: jwt
            config: {{ key_claim_name: kid, claims_to_verify: ["exp"], run_on_preflight: false }}
          - name: rate-limiting
            config: {{ minute: 60, policy: redis, redis: {{ host: 127.0.0.1, port: {redis_port}, timeout: 2000, database: 0 }}, limit_by: header, header_name: X-PF-App-Key }}
      - name: svc-demo-admin-0
        paths: ['~/api/demo/admin(?:/.*)?$']
        regex_priority: 100
        strip_path: false
        tags: ["pf-v1", "pf-svc:svc-demo", "pf-auth:jwt", "pf-call-gate:svc-demo", "pf-admin-role:1", "pf-revoke:1"]
        plugins:
          - name: jwt
            config: {{ key_claim_name: kid, claims_to_verify: ["exp"], run_on_preflight: false }}
      - name: svc-demo-protected
        paths: ["/api/demo"]
        strip_path: false
        tags: ["pf-v1", "pf-svc:svc-demo", "pf-auth:jwt", "pf-call-gate:svc-demo", "pf-revoke:1"]
        plugins:
          - name: jwt
            config: {{ key_claim_name: kid, claims_to_verify: ["exp"], run_on_preflight: false }}
  - name: svc-file
    url: http://127.0.0.1:{upstream_port}
    retries: 2
    routes:
      - name: svc-file-protected
        paths: ["/api/file"]
        strip_path: false
        tags: ["pf-v1", "pf-svc:svc-file", "pf-auth:jwt", "pf-call-gate:svc-file", "pf-revoke:1", "pf-encrypt:v1", "pf-encrypt-exempt:%2Fhealthz"]
        plugins:
          - name: jwt
            config: {{ key_claim_name: kid, claims_to_verify: ["exp"], run_on_preflight: false }}
consumers:
  - username: pf-auth-issuer
    jwt_secrets:
      - key: pf-auth
        algorithm: RS256
        rsa_public_key: |
{indented_pem}
      - key: key-v1
        algorithm: RS256
        rsa_public_key: |
{indented_pem}
upstreams:
  - name: svc-ha.upstream
    algorithm: round-robin
    healthchecks:
      passive:
        unhealthy:
          tcp_failures: 1
          http_failures: 2
          timeouts: 2
    targets:
      - target: 127.0.0.1:{dead_port}
        weight: 100
      - target: 127.0.0.1:{upstream_port}
        weight: 100
"""


def main():
    tmpdir = tempfile.mkdtemp(prefix="pf-gw-diff-")
    containers = []
    srv = None
    ws_srv = None
    try:
        upstream_port = free_port()
        dead_port = free_port()  # intentionally unbound
        ws_port = free_port()
        redis_port = free_port()
        pgw_port = free_port()
        pgw_admin_port = free_port()
        kong_port = free_port()
        kong_admin_port = free_port()

        srv = http.server.ThreadingHTTPServer(("127.0.0.1", upstream_port), MockUpstreamHandler)
        threading.Thread(target=srv.serve_forever, daemon=True).start()
        ws_srv = start_ws_echo_server(ws_port)

        priv_path, pub_pem = gen_rsa_keypair(tmpdir)
        data_secret = "diff-test-data-secret-0123456789"
        admin_token = "test-admin-secret-token-xyz"

        # 1. Start real Redis container
        redis_name = f"pf-diff-redis-{redis_port}"
        subprocess.run([
            "docker", "run", "-d", "--rm", "--name", redis_name, "--network", "host",
            REDIS_IMAGE, "redis-server", "--port", str(redis_port), "--save", "", "--appendonly", "no"
        ], check=True, stdout=subprocess.DEVNULL)
        containers.append(redis_name)
        time.sleep(1.0)

        yml_text = build_kong_yml(upstream_port, dead_port, ws_port, redis_port, pub_pem)
        pgw_yml_path = os.path.join(tmpdir, "kong-pingora.yml")
        with open(pgw_yml_path, "w", encoding="utf-8") as f:
            f.write(yml_text)

        # 2. Start pf-gateway with EMPTY PF_TRUSTED_PROXIES (proves KONG_TRUSTED_IPS fallback) & Admin Token
        pgw_name = f"pf-diff-pgw-{pgw_port}"
        subprocess.run([
            "docker", "run", "-d", "--rm", "--name", pgw_name, "--network", "host",
            "-v", f"{pgw_yml_path}:/kong/kong.yml:ro",
            "-e", "PF_GATEWAY_CONFIG=/kong/kong.yml",
            "-e", f"PF_GATEWAY_LISTEN=127.0.0.1:{pgw_port}",
            "-e", f"PF_GATEWAY_ADMIN_LISTEN=127.0.0.1:{pgw_admin_port}",
            "-e", f"PF_GATEWAY_ADMIN_TOKEN={admin_token}",
            "-e", f"PF_REDIS_URL=redis://127.0.0.1:{redis_port}/0",
            "-e", f"PF_DATA_SECRET={data_secret}",
            "-e", "PF_TRUSTED_PROXIES=",
            "-e", "KONG_TRUSTED_IPS=127.0.0.1/32",
            "-e", "PF_REAL_IP_HEADER=",
            "-e", "KONG_REAL_IP_HEADER=X-Real-IP",
            GATEWAY_IMAGE,
        ], check=True, stdout=subprocess.DEVNULL)
        containers.append(pgw_name)
        admin_hdr = {"Authorization": f"Bearer {admin_token}"}
        wait_http(pgw_admin_port, "/status", headers=admin_hdr)

        # Verify Admin API token enforcement + dual healthcheck (Admin + Data Plane /__pf_ready)
        assert http_req(pgw_admin_port, "GET", "/status")[0] == 401
        subprocess.run(["docker", "exec", pgw_name, "/usr/local/bin/pf-gateway", "health"], check=True)
        print("[PASS] 1. Admin API token auth & dual healthcheck (Admin + Data Plane /__pf_ready)")

        # Start Kong 3.9 for side-by-side differential parity
        kong_running = False
        if not SKIP_KONG:
            kong_name = f"pf-diff-kong-{kong_port}"
            subprocess.run([
                "docker", "run", "-d", "--rm", "--name", kong_name, "--network", "host",
                "-v", f"{pgw_yml_path}:/kong/kong.yml:ro",
                "-e", "KONG_DATABASE=off",
                "-e", "KONG_DECLARATIVE_CONFIG=/kong/kong.yml",
                "-e", f"KONG_PROXY_LISTEN=127.0.0.1:{kong_port}",
                "-e", f"KONG_ADMIN_LISTEN=127.0.0.1:{kong_admin_port}",
                "-e", "KONG_TRUSTED_IPS=127.0.0.1/32",
                "-e", "KONG_REAL_IP_HEADER=X-Real-IP",
                KONG_IMAGE,
            ], check=True, stdout=subprocess.DEVNULL)
            containers.append(kong_name)
            wait_http(kong_admin_port, "/status")
            kong_running = True
            print("[PASS] 1b. Kong 3.9 started with identical pf-v1 tagged kong.yml")

        now = int(time.time())
        access_tok = sign_jwt(priv_path, {"alg": "RS256", "kid": "key-v1"}, {"iss": "pf-auth", "exp": now + 300, "iat": now, "tokenType": "access", "tokenId": "tid-ok-1", "userId": 101, "role": "user"})
        admin_tok = sign_jwt(priv_path, {"alg": "RS256", "kid": "key-v1"}, {"iss": "pf-auth", "exp": now + 300, "iat": now, "tokenType": "access", "tokenId": "tid-adm-1", "userId": 1, "role": "admin"})
        bad_iss_tok = sign_jwt(priv_path, {"alg": "RS256", "kid": "key-v1"}, {"iss": "evil-iss", "exp": now + 300, "iat": now, "tokenType": "access", "tokenId": "tid-bad-1"})
        refresh_tok = sign_jwt(priv_path, {"alg": "RS256", "kid": "key-v1"}, {"iss": "pf-auth", "exp": now + 300, "iat": now, "tokenType": "refresh", "tokenId": "tid-ref-1"})
        app_tok = sign_jwt(priv_path, {"alg": "RS256", "kid": "key-v1"}, {"iss": "pf-auth", "exp": now + 300, "iat": now, "tokenType": "app", "appKey": "ak_real_99", "scopes": ["read"]})
        svc_tok = sign_jwt(priv_path, {"alg": "RS256", "kid": "key-v1"}, {"iss": "pf-auth", "exp": now + 300, "iat": now, "tokenType": "service", "scopes": ["svc-demo:read"]})
        revoked_tok = sign_jwt(priv_path, {"alg": "RS256", "kid": "key-v1"}, {"iss": "pf-auth", "exp": now + 300, "iat": now - 10, "tokenType": "access", "tokenId": "tid-revoked-9", "userId": 999, "role": "user"})

        # 2. P0 #1 + P1 #1: Real-IP fallback, single validated XFF (matches both leftmost & rightmost readers),
        #    stripped True-Client-IP/Forwarded, rightmost X-Forwarded-Proto/Host, per-client quota
        for i in range(3):
            st, _, body = http_req(pgw_port, "GET", "/api/demo/public/orders/LW-SECRET-ORDER-TOKEN-9999?key=secret", {
                "Host": "fc.mmom.com",
                "X-Real-IP": "203.0.113.10",
                "X-Forwarded-For": "1.2.3.4, 203.0.113.10",
                "X-Forwarded-Proto": "http, https",
                "X-Forwarded-Host": "evil.com, fc.mmom.com",
                "True-Client-IP": "9.9.9.9",
                "Forwarded": "for=9.9.9.9",
            })
            assert st == 200, f"expected 200 on req {i+1}, got {st}: {body}"
            echo = json.loads(body)
            assert echo["headers"]["x-forwarded-proto"] == "https", f"rightmost https failed: {echo['headers']}"
            assert echo["headers"]["x-real-ip"] == "203.0.113.10"
            assert echo["headers"]["x-forwarded-for"] == "203.0.113.10", f"XFF must be single validated IP: {echo['headers']}"
            assert "true-client-ip" not in echo["headers"], "True-Client-IP leaked!"
            assert "forwarded" not in echo["headers"], "Forwarded leaked!"
            assert echo["headers"]["x-forwarded-host"] == "fc.mmom.com"
            assert echo["headers"]["host"] == f"127.0.0.1:{upstream_port}"
        assert http_req(pgw_port, "GET", "/api/demo/public/ping", {"X-Real-IP": "203.0.113.10"})[0] == 429
        assert http_req(pgw_port, "GET", "/api/demo/public/ping", {"X-Real-IP": "203.0.113.11"})[0] == 200
        print("[PASS] 2. Single validated XFF, stripped True-Client-IP/Forwarded, rightmost proto/host, per-client quota")

        # 3. P1 #2: JWT iss/kid, strict tokenType allowlist, open_scope, admin_role, Cookie CSRF
        assert http_req(pgw_port, "GET", "/api/demo/me", {"Authorization": f"Bearer {bad_iss_tok}"})[0] == 401
        assert http_req(pgw_port, "GET", "/api/demo/me", {"Authorization": f"Bearer {refresh_tok}"})[0] == 403
        assert http_req(pgw_port, "GET", "/api/demo/me", {"Authorization": f"Bearer {app_tok}"})[0] == 403
        st_open, _, body_open = http_req(pgw_port, "GET", "/api/demo/items", {"Authorization": f"BEARER {app_tok}", "X-PF-App-Key": "spoofed"})
        assert st_open == 200 and json.loads(body_open)["headers"]["x-pf-app-key"] == "ak_real_99"
        assert http_req(pgw_port, "GET", "/api/demo/admin/users", {"Authorization": f"Bearer {access_tok}"})[0] == 403
        assert http_req(pgw_port, "GET", "/api/demo/admin/users", {"Authorization": f"Bearer {admin_tok}"})[0] == 200
        # Cookie CSRF on POST: missing Origin/SFS -> 403, scheme mismatch -> 403, valid https same-origin -> 200
        assert http_req(pgw_port, "POST", "/api/demo/post", {"Cookie": f"pf_access={access_tok}", "Host": "fc.mmom.com", "X-Forwarded-Proto": "https"})[0] == 403
        assert http_req(pgw_port, "POST", "/api/demo/post", {"Cookie": f"pf_access={access_tok}", "Host": "fc.mmom.com", "X-Forwarded-Proto": "https", "Origin": "http://fc.mmom.com"})[0] == 403
        assert http_req(pgw_port, "POST", "/api/demo/post", {"Cookie": f"pf_access={access_tok}", "Host": "fc.mmom.com", "X-Forwarded-Proto": "https", "Origin": "https://fc.mmom.com"})[0] == 200
        print("[PASS] 3. JWT iss/kid, tokenType allowlist, open_scope, admin_role & Cookie CSRF")

        # 4. P1 #3: Real Redis revocation + verified OBO X-PF-User-Token
        subprocess.run(["docker", "exec", redis_name, "redis-cli", "-p", str(redis_port), "SET", "pf:revoke:tid-revoked-9", "1"], check=True, stdout=subprocess.DEVNULL)
        assert http_req(pgw_port, "GET", "/api/demo/me", {"Authorization": f"Bearer {revoked_tok}"})[0] == 401
        assert http_req(pgw_port, "GET", "/api/demo/me", {"Authorization": f"Bearer {svc_tok}", "X-PF-User-Token": "garbage-not-jwt"})[0] == 401
        assert http_req(pgw_port, "GET", "/api/demo/me", {"Authorization": f"Bearer {svc_tok}", "X-PF-User-Token": f"Bearer {revoked_tok}"})[0] == 401
        assert http_req(pgw_port, "GET", "/api/demo/me", {"Authorization": f"Bearer {svc_tok}", "X-PF-User-Token": f"bEaReR {access_tok}"})[0] == 200
        print("[PASS] 4. Redis revocation & verified OBO X-PF-User-Token")

        # 5. P1 #4: Runtime PF_DATA_SECRET encryption + exempt path + compressed response fail-closed
        st_enc, hdr_enc, body_enc = http_req(pgw_port, "GET", "/api/file/meta", {"Authorization": f"Bearer {access_tok}"})
        assert st_enc == 200 and hdr_enc.get("x-pf-encrypted") == "1"
        env = json.loads(body_enc)
        assert env["alg"] == "A256GCM" and env["kid"] == "tid-ok-1"
        st_ex, hdr_ex, _ = http_req(pgw_port, "GET", "/api/file/healthz", {"Authorization": f"Bearer {access_tok}"})
        assert st_ex == 200 and hdr_ex.get("x-pf-encrypted") is None
        st_gz, _, body_gz = http_req(pgw_port, "GET", "/api/file/gzip", {"Authorization": f"Bearer {access_tok}"})
        assert st_gz >= 500 and b"must-not-leak-plain" not in body_gz
        print("[PASS] 5. Runtime PF_DATA_SECRET encryption, exemption & compressed fail-closed")

        # 6. Multi-target upstream passive failover (dead_port -> live upstream_port)
        for _ in range(4):
            st_ha, _, _ = http_req(pgw_port, "GET", "/api/ha/ping")
            assert st_ha == 200, f"expected failover 200, got {st_ha}"
        print("[PASS] 6. Multi-target upstream passive failover (dead -> live)")

        # 7. Kong 3.9 vs Pingora side-by-side differential parity (including method-vs-prefix priority!)
        if kong_running:
            cases = [
                ("GET", "/platform/info", {}),
                ("GET", "/api/demox", {}),
                ("GET", "/api/demo/me", {}),
                ("GET", "/api/demo/me", {"Authorization": f"Bearer {access_tok}"}),
                ("POST", "/api/demo/items", {}),  # POST /api/demo (method+path weight=2) beats GET-only & path-only protected!
                ("GET", "/api/unknown-404", {}),
            ]
            for method, path, hdrs in cases:
                sp, _, bp = http_req(pgw_port, method, path, hdrs)
                sk, _, bk = http_req(kong_port, method, path, hdrs)
                assert sp == sk, f"differential mismatch on {method} {path}: pingora={sp} kong={sk}"
                if sp == 200:
                    assert json.loads(bp)["path"] == json.loads(bk)["path"], f"uri rewrite mismatch on {method} {path}"
            print(f"[PASS] 7. Kong 3.9 vs Pingora live differential parity ({len(cases)} cases)")

        # 8. Non-root USER pf transactional reload via gzip+base64+mktemp + ?check_only=true + 400 rejection
        cand_gz_b64 = base64.b64encode(gzip.compress(yml_text.encode("utf-8"))).decode("ascii")
        reload_sh = (
            'set -eu; URL="$1"; CAND=$(mktemp); RESP=$(mktemp); ERR=$(mktemp); '
            'trap \'rm -f "$CAND" "$RESP" "$ERR"\' EXIT; '
            'printf "%s" "$PF_CAND_GZ_B64" | base64 -d | gzip -dc > "$CAND"; '
            'CODE=$(curl -sS -o "$RESP" -w "%{http_code}" -H "Authorization: Bearer ${PF_GATEWAY_ADMIN_TOKEN}" '
            '-X POST "$URL" -F "config=@${CAND}" 2>"$ERR" || echo "000"); '
            'printf "__CODE__=%s" "$CODE"'
        )
        out_chk = subprocess.check_output([
            "docker", "exec", "-e", f"PF_CAND_GZ_B64={cand_gz_b64}", pgw_name,
            "sh", "-c", reload_sh, "_", f"http://127.0.0.1:{pgw_admin_port}/config?check_only=true"
        ], text=True)
        assert "__CODE__=200" in out_chk, f"check_only failed under non-root USER pf: {out_chk}"

        bad_yml = b'_format_version: "3.0"\nservices:\n  - name: s\n    url: http://127.0.0.1:80\n    routes:\n      - name: r\n        paths: ["/x"]\n        plugins:\n          - name: acl\n            config: {}\n'
        st_bad, _, _ = http_req(pgw_admin_port, "POST", "/config", {**admin_hdr, "Content-Type": "application/yaml"}, bad_yml)
        assert st_bad == 400
        assert http_req(pgw_port, "GET", "/platform/info")[0] == 200
        print("[PASS] 8. Non-root USER pf gzip+mktemp check_only=true & 400 rejection retains routes")

        # 9. SSE true zero-buffering timing test (first chunk must arrive well before 450ms sleep!)
        t0 = time.monotonic()
        conn = http.client.HTTPConnection("127.0.0.1", pgw_port, timeout=5)
        conn.request("GET", "/api/demo/sse")
        resp = conn.getresponse()
        assert resp.status == 200
        first_chunk = resp.read(14)
        t_first = time.monotonic() - t0
        assert b"chunk-1" in first_chunk and t_first < 0.30, f"SSE buffered! t_first={t_first:.3f}s"
        rest = resp.read()
        assert b"chunk-2" in rest
        conn.close()
        print(f"[PASS] 9. SSE streaming zero-buffering verified (first chunk in {t_first*1000:.1f}ms < 300ms)")

        # 10. Live WebSocket 101 Switching Protocols + bidirectional echo
        ws_sock = socket.create_connection(("127.0.0.1", pgw_port), timeout=5)
        ws_req = (
            "GET /ws HTTP/1.1\r\n"
            f"Host: 127.0.0.1:{pgw_port}\r\n"
            "Upgrade: websocket\r\n"
            "Connection: Upgrade\r\n"
            "Sec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\n"
            "Sec-WebSocket-Version: 13\r\n\r\n"
        )
        ws_sock.sendall(ws_req.encode("ascii"))
        ws_hdr = ws_sock.recv(1024)
        assert b"101 Switching Protocols" in ws_hdr, f"WS upgrade failed: {ws_hdr}"
        msg = b"pingora-ws-ok"
        mask = b"\x12\x34\x56\x78"
        masked = bytes(msg[i] ^ mask[i % 4] for i in range(len(msg)))
        ws_sock.sendall(bytes([0x81, 0x80 | len(msg)]) + mask + masked)
        echo_frame = ws_sock.recv(1024)
        assert msg in echo_frame, f"WS echo failed: {echo_frame}"
        ws_sock.close()
        print("[PASS] 10. WebSocket 101 Switching Protocols & bidirectional echo verified")

        # 11. Sensitive order tokens & query strings redacted in container logs
        logs = subprocess.check_output(["docker", "logs", pgw_name], text=True, stderr=subprocess.STDOUT)
        assert "LW-SECRET-ORDER-TOKEN-9999" not in logs
        assert "key=secret" not in logs
        assert "/orders/<redacted>" in logs
        print("[PASS] 11. Sensitive order path & query string redaction verified in container logs")

        print("\nALL 11 GATEWAY DIFFERENTIAL & SECURITY TESTS PASSED!")
    finally:
        if srv:
            srv.shutdown()
        if ws_srv:
            ws_srv.close()
        for name in containers:
            subprocess.run(["docker", "rm", "-f", name], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
        shutil.rmtree(tmpdir, ignore_errors=True)


if __name__ == "__main__":
    main()
