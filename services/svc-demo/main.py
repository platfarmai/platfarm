"""svc-demo — Platfarm 业务服务（接入约定见 docs/architecture-v2.md §2.2 + 附录 H.5）。"""

import os
import signal
from contextlib import asynccontextmanager

import jwt
from fastapi import FastAPI, Header, HTTPException
from fastapi.responses import HTMLResponse

_draining = False


def _begin_drain(*_args):
    global _draining
    _draining = True


signal.signal(signal.SIGTERM, _begin_drain)
signal.signal(signal.SIGINT, _begin_drain)


@asynccontextmanager
async def lifespan(_app: FastAPI):
    yield
    _begin_drain()

# RS256 公钥由平台挂载（支持 JWT_PUBLIC_KEY_FILE 与 JWT_EXTRA_PUB_DIR/*.pub 轮换旧钥）
def _load_keys() -> tuple[str, dict[str, str]]:
    pub_path = os.environ.get("JWT_PUBLIC_KEY_FILE", "/pf/jwt.pub")
    with open(pub_path, encoding="utf-8") as fh:
        pub = fh.read()
    extra: dict[str, str] = {}
    extra_dir = os.environ.get("JWT_EXTRA_PUB_DIR", "")
    if extra_dir and os.path.isdir(extra_dir):
        for name in os.listdir(extra_dir):
            if name.endswith(".pub"):
                with open(os.path.join(extra_dir, name), encoding="utf-8") as efh:
                    extra[name[:-4]] = efh.read()
    return pub, extra


PUB, EXTRA_PUBS = _load_keys()
ISSUER = "pf-auth"
MOUNT = "/api/demo"
# 允许用 service token 调本服务的调用方白名单（service.yaml accept_service_tokens 注入，支持 "*"）
ACCEPT_SERVICES = {
    s.strip() for s in os.environ.get("PF_ACCEPT_SERVICE_TOKENS", "").split(",") if s.strip()
}

app = FastAPI(lifespan=lifespan)


def _service_allowed(svc: str | None) -> bool:
    return "*" in ACCEPT_SERVICES or (bool(svc) and svc in ACCEPT_SERVICES)


def decode(token: str) -> dict:
    token = token.strip()
    if not token:
        raise HTTPException(401, "missing bearer token")
    try:
        header = jwt.get_unverified_header(token)
        kid = header.get("kid") or ""
        key = EXTRA_PUBS.get(kid, PUB)
        return jwt.decode(token, key, algorithms=["RS256"], issuer=ISSUER)
    except jwt.PyJWTError as e:
        raise HTTPException(401, f"invalid token: {e}")


def identity(authorization: str | None, x_user_token: str | None = None) -> dict:
    """六步约定 + OBO：access 直接得身份；service 需在白名单（含 '*'），可携 X-PF-User-Token 代表用户。"""
    if not authorization or not authorization.startswith("Bearer "):
        raise HTTPException(401, "missing bearer token")
    claims = decode(authorization[7:])
    kind = claims.get("tokenType")
    if kind == "access":
        return claims
    if kind == "service":
        if not _service_allowed(claims.get("svc")):
            raise HTTPException(401, "service caller not allowed")
        ut = (x_user_token or "").strip()
        if ut.lower().startswith("bearer "):
            ut = ut[7:].strip()
        if ut:  # On-Behalf-Of：代表用户
            uc = decode(ut)
            if uc.get("tokenType") != "access":
                raise HTTPException(401, "X-PF-User-Token must be an access token")
            return uc
        return claims  # 后台任务上下文（无用户身份）
    raise HTTPException(401, "access or service token required")


@app.get(f"{MOUNT}/public/ping")
def ping():
    return {"pong": True, "service": "svc-demo", "auth": "not required"}


@app.get(f"{MOUNT}/data")
def open_data(authorization: str | None = Header(None)):
    """开放平台样例（specs/009）：即便经 core-net 直连，也强制校验 Bearer JWT 与 scope。"""
    if not authorization or not authorization.startswith("Bearer "):
        raise HTTPException(401, "missing bearer token")
    claims = decode(authorization[7:])
    kind = claims.get("tokenType")
    if kind == "app":
        scopes = claims.get("scopes") or []
        if "data.orders.read" not in scopes and "*" not in scopes:
            raise HTTPException(403, "missing scope data.orders.read")
    elif kind == "service":
        if not _service_allowed(claims.get("svc")):
            raise HTTPException(401, "service caller not allowed")
    elif kind != "access":
        raise HTTPException(401, "valid token required")
    return {
        "service": "svc-demo",
        "appKey": claims.get("appKey"),
        "scopes": claims.get("scopes", []),
        "data": [{"orderId": 1, "amount": 99}, {"orderId": 2, "amount": 58}],
    }


@app.get(f"{MOUNT}/me")
def me(
    authorization: str | None = Header(None),
    x_pf_user_token: str | None = Header(None),
):
    c = identity(authorization, x_pf_user_token)
    return {
        "service": "svc-demo",
        "userId": c.get("userId"),
        "username": c.get("username"),
        "role": c.get("role"),
        "tenantId": c.get("tenantId"),
        "svc": c.get("svc"),
    }


# admin_ui 嵌入样例（specs/006）：同源 cookie 会话，无需再次登录
_ADMIN_HTML = """<!doctype html><html lang="zh-CN"><head><meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>svc-demo admin</title>
<link rel="stylesheet" href="/platform/ui/v1/pf-ui.css">
<link rel="stylesheet" href="/platform/ui/v1/tw.css">
<script src="/platform/ui/v1/pf-ui.js" defer></script></head>
<body class="pf-body">
<pf-topbar title="svc-demo 后台（SSO 嵌入样例）"></pf-topbar>
<div class="p-5">
<div class="pf-card flex flex-col gap-3">
<p class="pf-muted m-0">本页由平台壳 iframe 嵌入，未再次登录即可读取当前身份：</p>
<pre id="out" class="pf-log">loading…</pre>
</div>
</div>
<script>
fetch('/api/demo/me', { credentials: 'same-origin' })
  .then(r => r.json())
  .then(d => document.getElementById('out').textContent = JSON.stringify(d, null, 2))
  .catch(e => document.getElementById('out').textContent = String(e));
</script></body></html>"""


@app.get(f"{MOUNT}/console", response_class=HTMLResponse)
def admin_console():
    return _ADMIN_HTML


@app.get("/healthz")
def healthz():
    return {"ok": True}


@app.get("/readyz")
def readyz():
    if _draining:
        raise HTTPException(503, "draining")
    return {"ok": True}

