#!/bin/bash
# Makes the gateway's token-revocation gate work.
#
# The gate is a pre-function Lua block on every protected route in gateway/kong.yml. It is meant to reject a token that auth has
# revoked (pf:revoke:<tokenId>, written on logout and refresh rotation) or that predates a user-level cutoff (pf:userkill:<userId>,
# written on password change or disable). It has never worked, for four independent reasons:
#   1. red:auth(nil, nil): Redis answers "ERR wrong number of arguments" (with or without a password), so the
#      `if red:auth(...)` branch is never taken. pctl would generate red:auth(pw, pw) for a password, which is WRONGPASS;
#      only red:auth(pw) works.
#   2. red:select(0): auth writes to the db given in PF_REDIS_URL (1 here).
#   3. `local ok, claims = raw and pcall(...)`: `a and f()` truncates f()'s results to ONE value, so claims is always nil
#      and the gate is never entered.
#   4. The gateway's Lua sandbox (KONG_UNTRUSTED_LUA_SANDBOX_REQUIRES) does not allow resty.redis. Fixing 3 alone would make
#      require("resty.redis") raise, and every request with an access token would get a 500.
# What this script does (re-runnable; each step is skipped when already done):
#   Phase A  allow resty.redis in the sandbox through docker-compose.override.yml and recreate the gateway container (a few
#            seconds). The gate is still inert at this point, so this changes no behaviour and tests the recreate on its own.
#   Phase B  rewrite the gate in gateway/kong.yml: 3 -> pcall(..., raw or ""), 1 and 2 -> red:auth("<password>") and
#            red:select(<db>) taken from PF_REDIS_URL in /opt/paycenter/.env (exactly what auth uses), plus a safety net: if
#            resty.redis cannot be required the gate turns itself off (fail-open) instead of failing every request.
#            Then a graceful reload. The password is substituted on the server only: never printed, never on a command line,
#            never in the repo. kong.yml becomes root:1001 640 because it now holds a secret (1001 = kong's group).
# Backs up first, validates with kong config parse, verifies, and restores the backup on failure.
# deploy4.sh applies the Phase B rewrite on every release; without that a release would bring the originals back.
#
#   PC_DRY_RUN=1 PC_ROOT=<dir with .env and gateway/kong.yml> [PC_OUT=<file>] bash kong-revocation-fix.sh
#       -> read the credentials, rewrite a copy, check counts, optionally write the rewritten copy to PC_OUT; no docker, no changes.
set -euo pipefail
trap '' HUP
root=${PC_ROOT:-/opt/paycenter}
dry=${PC_DRY_RUN:-0}
out=${PC_OUT:-}
g=paycenter-gateway-1
cd "$root"

# --- 0. the credentials auth uses
url=$(grep '^PF_REDIS_URL=' .env | head -1 | cut -d= -f2-)
rest=${url#*://}
[ "$rest" != "$url" ] && [ "${rest%%@*}" != "$rest" ] || { echo "PF_REDIS_URL has no credentials; nothing to do"; exit 1; }
cred=${rest%%@*}; hostpart=${rest#*@}
user=${cred%%:*}; pw=${cred#*:}
db=${hostpart##*/}; db=${db%%\?*}
host=${hostpart%%:*}
[ -z "$user" ] || { echo "PF_REDIS_URL names an ACL user; this script handles the default user only"; exit 1; }
[ "$host" = redis ] || { echo "PF_REDIS_URL host is '$host'; the gate connects to 'redis'. Aborting"; exit 1; }
[[ "$db" =~ ^[0-9]+$ ]] || { echo "unexpected db in PF_REDIS_URL"; exit 1; }
[[ "$pw" =~ ^[A-Za-z0-9_]{6,64}$ ]] || { echo "password has characters that would need escaping in Lua/YAML; aborting"; exit 1; }
echo "credentials: default user, db=$db, password length=${#pw} (not shown)"

ts=$(date +%Y%m%d-%H%M%S)
bk=${PC_BACKUP_DIR:-/opt/paycenter-backups}/$ts-kong-revocation
umask 077
mkdir -p "$bk"
cp -p gateway/kong.yml "$bk/kong.yml"
[ ! -f docker-compose.override.yml ] || cp -p docker-compose.override.yml "$bk/docker-compose.override.yml"
echo "backup: $bk"

# --- 1. what is left to rewrite in kong.yml
blocks=$(grep -c 'red:connect("redis", 6379)' gateway/kong.yml || true)
n_auth=$(grep -c 'red:auth(nil, nil)' gateway/kong.yml || true)
n_sel=$(grep -c 'red:select(0)' gateway/kong.yml || true)
n_claims=$(grep -c 'local ok, claims = raw and pcall(' gateway/kong.yml || true)
n_req=$(grep -c 'local redis = require("resty.redis")' gateway/kong.yml || true)
echo "gate blocks: $blocks; still to rewrite: auth=$n_auth select=$n_sel claims=$n_claims require=$n_req"
[ "$blocks" -gt 0 ] || { echo "no gate in this config; nothing to do"; exit 0; }
for n in $n_auth $n_sel $n_claims $n_req; do
  [ "$n" = 0 ] || [ "$n" = "$blocks" ] || { echo "unexpected count ($n of $blocks blocks); aborting"; exit 1; }
done
todo=$((n_auth + n_sel + n_claims + n_req))

sedf=$(mktemp); new=$(mktemp)
trap 'rm -f "$sedf" "$new"' EXIT
: > "$sedf"
if [ "$n_claims" != 0 ]; then cat >> "$sedf" <<'SED'
s#local ok, claims = raw and pcall\(function\(\) return require\("cjson"\)\.decode\(raw\) end\)#local ok, claims = pcall(function() return require("cjson").decode(raw or "") end)#
SED
fi
if [ "$n_req" != 0 ]; then cat >> "$sedf" <<'SED'
s#local redis = require\("resty\.redis"\)#local okr, redis = pcall(require, "resty.redis"); if not okr or type(redis) ~= "table" then redis = { new = function() return { set_timeouts = function() end, connect = function() return nil end, close = function() end } end } end#
SED
fi
# the secret goes into the sed script through printf (a builtin), so it never appears in any argv
[ "$n_auth" = 0 ] || printf 's#red:auth\\(nil, nil\\)#red:auth("%s")#\n' "$pw" >> "$sedf"
[ "$n_sel" = 0 ] || printf 's#red:select\\(0\\)#red:select(%s)#\n' "$db" >> "$sedf"
sed -E -f "$sedf" "$bk/kong.yml" > "$new"
[ "$(wc -l < "$new")" = "$(wc -l < "$bk/kong.yml")" ] || { echo "line count changed; aborting"; exit 1; }
changed=$(diff "$bk/kong.yml" "$new" | grep -c '^>' || true)
stray=$(diff "$bk/kong.yml" "$new" | grep '^[<>]' | grep -cvE 'red:auth\(|red:select\(|local ok, claims = (raw and )?pcall\(|local (okr, )?redis = (pcall|require)' || true)
left=$(grep -cE 'red:auth\(nil, nil\)|red:select\(0\)|local ok, claims = raw and pcall\(|local redis = require\("resty\.redis"\)' "$new" || true)
echo "lines changed: $changed (expected $todo); outside the gate: $stray; originals left: $left"
[ "$changed" = "$todo" ] && [ "$stray" = 0 ] && [ "$left" = 0 ] || { echo "unexpected diff; aborting before any change"; exit 1; }
if [ -n "$out" ]; then cp "$new" "$out"; fi
if [ "$dry" = 1 ]; then echo "dry run: stopping here (nothing applied)"; exit 0; fi

# --- docker compose handle for the project (same -f list the running stack was started with)
files=$(docker inspect $g --format '{{ index .Config.Labels "com.docker.compose.project.config_files" }}')
args=""; IFS=',' read -ra arr <<< "$files"; for f in "${arr[@]}"; do args="$args -f $f"; done
dc() { docker compose $args "$@"; }
up() { dc up -d --no-build --no-deps "$@" 2>&1 | grep -v -i 'variable is not set' | tail -2; }
wait_healthy() { for i in $(seq 1 40); do [ "$(docker inspect $g --format '{{.State.Health.Status}}' 2>/dev/null)" = healthy ] && return 0; sleep 2; done; return 1; }
pr() { docker exec paycenter-svc-pay-1 wget -S -O /dev/null "$@" 2>&1 || true; }
code() { awk '/^  HTTP\//{c=$2} END{print c}'; }
basic_probes() {
  local info unauth login
  info=$(pr http://gateway:8000/platform/info | code)
  unauth=$(pr http://gateway:8000/api/pay/portal/me | code)
  login=$(pr --header=Content-Type:application/json --post-data='{}' http://gateway:8000/auth/login | code)
  echo "platform/info=$info portal/me(unauth)=$unauth login(empty)=$login"
  [ "$info" = 200 ] && [ "$unauth" = 401 ] && [ "$login" = 400 ]
}
restore_all() {
  echo "!! failure -> restoring the previous kong.yml and override"
  cat "$bk/kong.yml" > gateway/kong.yml
  if [ -f "$bk/docker-compose.override.yml" ]; then cat "$bk/docker-compose.override.yml" > docker-compose.override.yml; fi
  up gateway || true
  wait_healthy || true
  exit 1
}

# --- 2. Phase A: allow resty.redis in the Lua sandbox (recreates the gateway container)
cur=$(docker inspect $g --format '{{range .Config.Env}}{{println .}}{{end}}' | grep '^KONG_UNTRUSTED_LUA_SANDBOX_REQUIRES=' | head -1 | cut -d= -f2- || true)
if echo ",$cur," | grep -q ',resty.redis,'; then
  echo "phase A: sandbox already allows resty.redis"
else
  [ -n "$cur" ] || { echo "phase A: the gateway has no KONG_UNTRUSTED_LUA_SANDBOX_REQUIRES to extend; aborting"; exit 1; }
  grep -q '^  gateway:' docker-compose.override.yml || { echo "phase A: no gateway block in the override; aborting"; exit 1; }
  awk '/^  gateway:/{f=1; next} /^  [A-Za-z0-9_-]+:/{f=0} f && /environment:/{found=1} END{exit found?0:1}' docker-compose.override.yml \
    && { echo "phase A: the gateway block already has an environment key; extend it by hand"; exit 1; }
  tr -d '\r' < docker-compose.override.yml | awk -v val="$cur,resty.redis" '
    /^  [A-Za-z0-9_-]+:[[:space:]]*$/ { svc=$1 }
    { print }
    svc=="gateway:" && /^    restart: unless-stopped[[:space:]]*$/ && !done {
      print "    environment: # the revocation gate needs resty.redis in the Lua sandbox (compose merges this with the base env)"
      print "      KONG_UNTRUSTED_LUA_SANDBOX_REQUIRES: " val
      done=1
    }
    END { if (!done) exit 3 }' > /tmp/pc-override.new || { echo "phase A: override does not look as expected; not touching it"; rm -f /tmp/pc-override.new; exit 1; }
  cat /tmp/pc-override.new > docker-compose.override.yml; rm -f /tmp/pc-override.new
  dc config -q 2>/dev/null || { echo "phase A: compose config invalid"; cat "$bk/docker-compose.override.yml" > docker-compose.override.yml; exit 1; }
  echo "phase A: recreating the gateway with resty.redis allowed"
  up gateway
  if ! wait_healthy || ! docker inspect $g --format '{{range .Config.Env}}{{println .}}{{end}}' | grep '^KONG_UNTRUSTED_LUA_SANDBOX_REQUIRES=' | grep -q 'resty.redis' || ! basic_probes; then
    restore_all
  fi
  echo "phase A: done; gateway healthy and the gate is still inert (no behaviour change yet)"
fi

# --- 3. Phase B: rewrite the gate
if [ "$todo" = 0 ]; then echo "phase B: gate already rewritten"; echo "OK"; exit 0; fi
chgrp 1001 "$new"; chmod 640 "$new"   # the copy inside the container holds the secret: kong's group only
docker cp "$new" $g:/tmp/kong.rev.yml
parse=$(docker exec $g kong config parse /tmp/kong.rev.yml 2>&1 | tail -1) || true
docker exec -u 0 $g rm -f /tmp/kong.rev.yml
echo "$parse"
echo "$parse" | grep -qi 'parse successful' || { echo "kong rejected the new config; nothing applied"; exit 1; }
trap 'restore_all' ERR
cat "$new" > gateway/kong.yml
chown root:1001 gateway/kong.yml
chmod 640 gateway/kong.yml
docker exec $g kong reload | tail -1
sleep 4
docker exec $g kong health | tail -1
envf=$(mktemp); printf 'RPW=%s\nRDB=%s\n' "$pw" "$db" > "$envf"
probe=$(docker exec --env-file "$envf" $g resty -e '
local redis=require("resty.redis"); local red=redis:new(); red:set_timeouts(800,800,800)
local ok,err=red:connect("redis",6379); if not ok then print("connect failed: "..tostring(err)); os.exit(1) end
local a,ae=red:auth(os.getenv("RPW")); if not a then print("auth failed: "..tostring(ae)); os.exit(1) end
local s,se=red:select(tonumber(os.getenv("RDB"))); if not s then print("select failed: "..tostring(se)); os.exit(1) end
local n=red:exists("pf:revoke:gate-probe"); print("gate path ok; exists(probe)="..tostring(n))' 2>&1) || true
rm -f "$envf"
echo "gate path from inside the gateway: $probe"
echo "$probe" | grep -q 'gate path ok' || { echo "gate path failed"; false; }
sleep 1
errs=$(docker logs --since 2m $g 2>&1 | grep -cE 'lua entry thread aborted|attempt to |runtime error|pre-function' || true)
echo "gateway Lua errors since the reload: $errs"
[ "$errs" = 0 ] || { echo "Lua errors after the reload"; false; }
basic_probes || { echo "basic probes failed"; false; }
trap - ERR
echo "OK: gate rewritten (auth + db $db + claims fix + safety net), sandbox allows resty.redis. Backup: $bk"
echo "Now test with a real revoked token from outside; to undo: cat $bk/kong.yml > $root/gateway/kong.yml && docker exec $g kong reload"
exit 0
