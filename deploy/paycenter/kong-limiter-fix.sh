#!/bin/bash
# Makes Kong's rate limiter actually work on paycenter (graceful reload, no container restart):
#   1. rate-limiting redis host: "redis" resolves to the shared 1Panel Redis (needs a password -> NOAUTH on every request)
#      -> paycenter-redis-1 (this project's own Redis, no password).
#   2. limit_by: ip -> limit_by: header X-Real-IP. Behind the host proxy Kong sees every client as 172.19.0.1, so per-IP
#      buckets would be ONE bucket for everybody; the host proxy overwrites X-Real-IP with the real client address (verified).
# Backs up first, validates with kong config parse, verifies afterwards and restores the backup on any failure. Prints no secrets.
set -euo pipefail
trap '' HUP
cd /opt/paycenter
g=paycenter-gateway-1
ts=$(date +%Y%m%d-%H%M%S)
bk=/opt/paycenter-backups/$ts-kong-limiter
mkdir -p "$bk"
cp -p gateway/kong.yml "$bk/kong.yml"
echo "backup: $bk"

applied=0
rollback() {
  echo "!! failure -> restoring previous kong.yml"
  cat "$bk/kong.yml" > gateway/kong.yml
  docker exec $g kong reload | tail -1 || true
  exit 1
}
trap 'if [ "$applied" = 1 ]; then rollback; fi' ERR

# 0. preconditions
docker exec paycenter-redis-1 redis-cli PING | grep -q PONG || { echo "paycenter-redis-1 is down or wants a password; nothing changed"; exit 1; }
n_host=$(grep -cE 'host: redis, port: 6379' gateway/kong.yml || true)
n_ip=$(grep -cE 'limit_by: ip \}' gateway/kong.yml || true)
echo "before: redis-host lines=$n_host ip-limited lines=$n_ip ; NOAUTH errors so far=$(docker logs $g 2>&1 | grep -c 'rate-limiting.*NOAUTH')"
if [ "$n_host" = 0 ] && [ "$n_ip" = 0 ]; then echo "already applied, nothing to do"; exit 0; fi

# 1. build the new file and prove only the intended lines differ
sed -E \
  -e 's#(host: )redis(, port: 6379)#\1paycenter-redis-1\2#' \
  -e 's#limit_by: ip \}#limit_by: header, header_name: X-Real-IP }#' \
  "$bk/kong.yml" > /tmp/pc-kong-rl.new
[ "$(wc -l < /tmp/pc-kong-rl.new)" = "$(wc -l < "$bk/kong.yml")" ] || { echo "line count changed; abort"; exit 1; }
if diff "$bk/kong.yml" /tmp/pc-kong-rl.new | grep -E '^[<>]' | grep -vE 'rate-limiting|config: \{ minute: [0-9]+, policy: redis' >/dev/null; then
  echo "unexpected difference outside rate-limiting config lines; abort"; exit 1
fi
echo "lines changed: $(diff "$bk/kong.yml" /tmp/pc-kong-rl.new | grep -c '^>')  | redis host now: $(grep -cE 'host: paycenter-redis-1, port: 6379' /tmp/pc-kong-rl.new) | left on old host: $(grep -cE 'host: redis, port: 6379' /tmp/pc-kong-rl.new || true)"

# 2. validate with Kong itself, then apply and reload
docker cp /tmp/pc-kong-rl.new $g:/tmp/kong.rl.yml
docker exec $g kong config parse /tmp/kong.rl.yml | tail -1
applied=1
cat /tmp/pc-kong-rl.new > gateway/kong.yml
docker exec $g kong reload | tail -1
sleep 4
rm -f /tmp/pc-kong-rl.new

# 3. verify (all from inside the project network; no external side effects)
docker exec $g kong health | tail -1
probe() { docker exec paycenter-svc-pay-1 wget -S -O /dev/null "$@" 2>&1 || true; }
hdr() { awk -v k="$1" 'tolower($1)==tolower(k":"){print $2}' | tail -1; }
noauth_before=$(docker logs $g 2>&1 | grep -c 'rate-limiting.*NOAUTH' || true)
r1=$(probe --header=Content-Type:application/json --post-data='{}' http://gateway:8000/auth/login)
r2=$(probe --header=Content-Type:application/json --post-data='{}' http://gateway:8000/auth/login)
code=$(echo "$r1" | awk '/^  HTTP\//{c=$2} END{print c}')
lim=$(echo "$r1" | hdr X-RateLimit-Limit-Minute)
rem1=$(echo "$r1" | hdr X-RateLimit-Remaining-Minute)
rem2=$(echo "$r2" | hdr X-RateLimit-Remaining-Minute)
echo "login probe: HTTP $code, limit/min=${lim:-?}, remaining ${rem1:-?} -> ${rem2:-?}"
info=$(probe http://gateway:8000/platform/info | awk '/^  HTTP\//{c=$2} END{print c}')
docs=$(probe http://gateway:8000/docs | awk '/^  HTTP\//{c=$2} END{print c}')
unauth=$(probe http://gateway:8000/api/pay/portal/me | awk '/^  HTTP\//{c=$2} END{print c}')
echo "platform/info=$info docs=$docs portal/me(unauth)=$unauth"
noauth_after=$(docker logs $g 2>&1 | grep -c 'rate-limiting.*NOAUTH' || true)
echo "NOAUTH errors: before=$noauth_before after=$noauth_after"
echo "limiter keys in paycenter-redis-1: $(docker exec paycenter-redis-1 redis-cli --scan --pattern 'ratelimit:*' | wc -l)"

if ! { [ "$code" = 400 ] && [ "$lim" = 60 ] && [ -n "$rem1" ] && [ -n "$rem2" ] && [ "$rem2" -lt "$rem1" ] \
  && [ "$info" = 200 ] && [ "$unauth" = 401 ] && [ "$noauth_after" = "$noauth_before" ]; }; then
  echo "verification failed"
  rollback
fi
applied=0
echo "OK: limiter works, backup $bk"
exit 0
