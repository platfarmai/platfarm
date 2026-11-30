# Local integration test of the gateway revocation gate: kong:3.9 (same major as production) + redis:7 with a password.
# The Lua under test is cut out of the REAL rewritten gateway/kong.yml (route svc-pay-protected), not retyped.
# Needs Docker, Python with PyYAML, and a rewritten copy of kong.yml at $env:TEMP\gatetest\out.yml. Produce it with the fix script's dry run
# (a fake password, no server involved):
#   mkdir -p /tmp/gt/gateway; cp gateway/kong.yml /tmp/gt/gateway/; printf 'PF_REDIS_URL=redis://:gatepw_12345@redis:6379/1\n' > /tmp/gt/.env
#   PC_DRY_RUN=1 PC_ROOT=/tmp/gt PC_BACKUP_DIR=/tmp/gt PC_OUT=$TEMP/gatetest/out.yml bash deploy/paycenter/kong-revocation-fix.sh
# Expected result is in docs/handover-2026-11-30.zh-CN.md section 4.12 (V1 + sandbox allows resty.redis: revoked token -> 401 token revoked).
$ErrorActionPreference = 'Continue'
$work = Join-Path $env:TEMP 'gatetest'
$pwd_ = 'gatepw_12345'
$full = Join-Path $work 'out.yml'          # all four rewrites applied (what the fix script produces)
if (-not (Test-Path $full)) { throw "missing $full" }

# --- variants derived from the rewritten file by undoing rules (so every variant is the same file otherwise)
$txt = [IO.File]::ReadAllText($full)
$undoClaims = { param($t) $t.Replace('local ok, claims = pcall(function() return require("cjson").decode(raw or "") end)', 'local ok, claims = raw and pcall(function() return require("cjson").decode(raw) end)') }
$undoReq    = { param($t) [regex]::Replace($t, '(?m)^( *)local okr, redis = pcall\(require, "resty\.redis"\);.*$', '$1local redis = require("resty.redis")') }
$variants = @{
  'V0 as deployed now (auth+db only)'           = (& $undoReq (& $undoClaims $txt))
  'V2 claims fixed, no safety net'               = (& $undoReq $txt)
  'V1 full fix (claims + safety net + auth/db)'  = $txt
}
docker rm -f gt-kong gt-redis 2>$null | Out-Null
# The Docker daemon here has no free address pool for new networks, so everything runs on the default bridge. The gate's hostname
# "redis" is replaced by the Redis container's bridge IP in the extracted TEST code only (name resolution was already checked
# on the real gateway); the rest of the Lua is untouched.
docker run -d --name gt-redis redis:7-alpine redis-server --requirepass $pwd_ | Out-Null
Start-Sleep -Seconds 2
$redisIp = (docker inspect -f '{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}' gt-redis).Trim()
"redis container ip: $redisIp"
if (-not $redisIp) { throw 'no redis ip' }
$py = @'
import sys, yaml
src, dst, host = sys.argv[1], sys.argv[2], sys.argv[3]
cfg = yaml.safe_load(open(src, encoding="utf-8"))
code = None
for s in cfg["services"]:
    if s["name"] == "svc-pay":
        for r in s["routes"]:
            if r["name"] == "svc-pay-protected":
                for p in r["plugins"]:
                    if p["name"] == "pre-function":
                        code = p["config"]["access"][0]
assert code and "red:connect" in code, "gate not found"
assert code.count('red:connect("redis", 6379)') == 1, "expected exactly one connect to redis"
code = code.replace('red:connect("redis", 6379)', 'red:connect("%s", 6379)' % host)
test ={"_format_version": "3.0", "services": [{"name": "gate", "url": "http://127.0.0.1:9", "routes": [{"name": "gate", "paths": ["/gate"],
        "plugins": [{"name": "pre-function", "config": {"access": [code, "return kong.response.exit(200, { passed = true })"]}}]}]}]}
yaml.safe_dump(test, open(dst, "w", encoding="utf-8"), allow_unicode=True, default_flow_style=False, width=100000)
'@
Set-Content -Path (Join-Path $work 'extract.py') -Value $py -Encoding utf8
$cfgs = @{}
$i = 0
foreach ($k in $variants.Keys) {
  $i++; $src = Join-Path $work "variant$i.yml"; $dst = Join-Path $work "test$i.yml"
  [IO.File]::WriteAllText($src, $variants[$k])
  python (Join-Path $work 'extract.py') $src $dst $redisIp
  if ($LASTEXITCODE -ne 0) { throw "extract failed for $k" }
  $cfgs[$k] = $dst
}

function b64url($s) { [Convert]::ToBase64String([Text.Encoding]::UTF8.GetBytes($s)).TrimEnd('=').Replace('+','-').Replace('/','_') }
function tok($claims) { (b64url '{"alg":"RS256","typ":"JWT"}') + '.' + (b64url ($claims | ConvertTo-Json -Compress)) + '.sig' }
$now = [int][DateTimeOffset]::UtcNow.ToUnixTimeSeconds()
function hit($bearer) {
  $a = @('-s', '-m', '8', '-w', '|%{http_code}', 'http://127.0.0.1:18900/gate')
  if ($bearer) { $a = @('-H', "Authorization: Bearer $bearer") + $a }
  $o = curl.exe @a 2>&1
  $parts = ($o -join '') -split '\|'
  ($parts[-1]) + $(if ($parts.Count -gt 1 -and $parts[0]) { ' ' + $parts[0].Trim().Substring(0, [Math]::Min(40, $parts[0].Trim().Length)) } else { '' })
}
function rcli { docker exec -e REDISCLI_AUTH=$pwd_ gt-redis redis-cli -n 1 @args 2>&1 | Out-Null }

function Run-Kong($cfg, $requires) {
  docker rm -f gt-kong 2>$null | Out-Null
  docker run -d --name gt-kong -p 18900:8000 `
    -e KONG_DATABASE=off -e KONG_DECLARATIVE_CONFIG=/kong/kong.yml -e KONG_PROXY_LISTEN=0.0.0.0:8000 -e KONG_ADMIN_LISTEN=off `
    -e KONG_UNTRUSTED_LUA=sandbox -e "KONG_UNTRUSTED_LUA_SANDBOX_REQUIRES=$requires" -e KONG_NGINX_WORKER_PROCESSES=1 `
    -v "${cfg}:/kong/kong.yml:ro" kong:3.9 | Out-Null
  for ($n = 0; $n -lt 40; $n++) { Start-Sleep -Milliseconds 700; $r = curl.exe -s -m 3 -o NUL -w '%{http_code}' http://127.0.0.1:18900/gate 2>$null; if ($r -match '^\d{3}$' -and $r -ne '000') { return } }
  "kong did not come up"; docker logs gt-kong 2>&1 | Select-Object -Last 8
}

$base = 'cjson,resty.openssl.kdf,resty.openssl.cipher,resty.random'     # production's list today
$withRedis = "$base,resty.redis"
function Matrix($name, $requires) {
  Run-Kong $cfgs[$name] $requires
  rcli FLUSHALL
  $access = tok @{ tokenType = 'access'; tokenId = 't1'; userId = 7; iat = $now }
  $later  = tok @{ tokenType = 'access'; tokenId = 't2'; userId = 7; iat = $now + 60 }
  $svc    = tok @{ tokenType = 'service'; tokenId = 't1'; userId = 7; iat = $now }
  $res = [ordered]@{}
  $res['no Authorization header']                = hit $null
  $res['access token, nothing revoked']          = hit $access
  rcli SET pf:revoke:t1 1 EX 300
  $res['access token, pf:revoke:<tokenId> set']  = hit $access
  $res['service token with the same tokenId']    = hit $svc
  rcli DEL pf:revoke:t1
  rcli SET pf:userkill:7 ($now + 30) EX 300
  $res['token issued BEFORE the user cutoff']    = hit $access
  $res['token issued AFTER the user cutoff']     = hit $later
  rcli DEL pf:userkill:7
  $res['malformed token (not 3 parts)']          = hit 'abc'
  $res['malformed token (payload not base64)']   = hit 'a.!!!.c'
  rcli SET pf:revoke:t1 1 EX 300
  docker pause gt-redis | Out-Null
  $res['redis UNREACHABLE, revoked token (fail-open)'] = hit $access
  docker unpause gt-redis | Out-Null; Start-Sleep -Seconds 1
  $res['redis back, revoked token']              = hit $access
  $errs = (docker logs gt-kong 2>&1 | Select-String -Pattern 'not allowed within sandbox|attempt to|lua entry thread aborted' | Select-Object -First 1)
  $msg = 'none'
  if ($errs) { $t = ($errs.Line -replace '^.*?\[(error|warn)\]', '').Trim(); $msg = $t.Substring(0, [Math]::Min(110, $t.Length)) }
  $res['(kong log, first Lua error)'] = $msg
  $res
}
$plan = @(
  @('V0 as deployed now (auth+db only)',          $withRedis, 'sandbox ALLOWS resty.redis'),
  @('V2 claims fixed, no safety net',             $base,      'sandbox does NOT allow resty.redis (production today)'),
  @('V1 full fix (claims + safety net + auth/db)', $base,     'sandbox does NOT allow resty.redis (production today)'),
  @('V1 full fix (claims + safety net + auth/db)', $withRedis, 'sandbox ALLOWS resty.redis')
)
foreach ($p in $plan) {
  "`n=== $($p[0])  |  $($p[2]) ==="
  $r = Matrix $p[0] $p[1]
  $r.GetEnumerator() | ForEach-Object { '  {0,-44} -> {1}' -f $_.Key, $_.Value }
}
docker rm -f gt-kong gt-redis 2>$null | Out-Null
"`ncleaned up"
