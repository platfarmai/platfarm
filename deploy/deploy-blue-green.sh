#!/usr/bin/env bash
# PlatFarm Zero-Downtime Blue-Green Deployment Script (Generic / Domain-Agnostic)
#
# Guarantees:
#   1. Binary integrity verified via SHA-256 before building candidate image.
#   2. Candidate image (:candidate-<ts>) is booted in an isolated GREEN container
#      (NO service DNS alias yet) and strictly smoke-tested against GREEN IP.
#   3. Any non-200 / error-fallback HTML / startup crash aborts cleanly —
#      production BLUE container & :latest tag are NEVER touched.
#   4. During Compose recreate, verified GREEN attaches to Docker DNS alias
#      (<service>) and serves 100% of live traffic -> 0ms Kong 502!
#   5. Previous :latest is preserved as :prev-<ts> for instant rollback.
#
# Usage:
#   deploy-blue-green.sh <service> <binary_path> <expected_sha256> [smoke_specs_csv]
#
# Smoke specs (optional, comma-separated):
#   - "/readyz"                   -> direct GET http://<green_ip>:<port>/readyz
#   - "app.example.com:/"         -> GET http://<green_ip>:<port>/ with Host: app.example.com
#   - "app.example.com:/products" -> GET http://<green_ip>:<port>/products with Host: app.example.com
#
# Optional environment overrides (all auto-detected from running BLUE container if omitted):
#   PF_CONTAINER        Target Compose container name (auto-detected by compose service label)
#   PF_COMPOSE_PROJECT  Docker Compose project name (auto-detected)
#   PF_COMPOSE_DIR      Working directory containing compose files (auto-detected)
#   PF_COMPOSE_FILES    Space-separated "-f ..." flags (auto-detected from container labels)
#   PF_IMAGE            Image repository without tag (auto-detected from BLUE container)
#   PF_PORT             Internal HTTP port (default: 8080)
#   PF_HEALTH_PATH      Health check path (default: /healthz)
#   PF_DNS_WAIT         Seconds to wait for Kong DNS TTL pickup (default: 6)
#   PF_BINARY_DEST      Binary path inside container image (default: /server)
#   PF_ERROR_PATTERN    Case-insensitive regex rejected in Host-based HTML smoke checks
#                       (default: "Temporarily unavailable|Site not found|502 —")

set -euo pipefail

SERVICE="${1:?missing service name (e.g. svc-billing, svc-ads, svc-storefront)}"
BIN_PATH="${2:?missing path to linux/amd64 binary}"
EXPECT_SHA="${3:?missing expected sha256}"
SMOKE_SPECS="${4:-}"

PF_PORT="${PF_PORT:-8080}"
PF_HEALTH_PATH="${PF_HEALTH_PATH:-/healthz}"
PF_DNS_WAIT="${PF_DNS_WAIT:-6}"
PF_BINARY_DEST="${PF_BINARY_DEST:-/server}"
PF_ERROR_PATTERN="${PF_ERROR_PATTERN:-Temporarily unavailable|Site not found|502 —}"

# 0. Auto-discover BLUE container & Compose metadata from Docker labels
BLUE_CONTAINER="${PF_CONTAINER:-}"
if [ -z "$BLUE_CONTAINER" ]; then
  if [ -n "${PF_COMPOSE_PROJECT:-}" ]; then
    BLUE_CONTAINER="$(docker ps --filter "label=com.docker.compose.project=${PF_COMPOSE_PROJECT}" --filter "label=com.docker.compose.service=${SERVICE}" --format '{{.Names}}' | head -n 1)"
  else
    BLUE_CONTAINER="$(docker ps --filter "label=com.docker.compose.service=${SERVICE}" --format '{{.Names}}' | head -n 1)"
  fi
fi
if [ -z "$BLUE_CONTAINER" ]; then
  echo "ERROR: cannot locate running BLUE container for service '${SERVICE}' (set PF_CONTAINER / PF_COMPOSE_PROJECT)" >&2
  exit 1
fi

PROJECT="${PF_COMPOSE_PROJECT:-$(docker inspect -f '{{index .Config.Labels "com.docker.compose.project"}}' "$BLUE_CONTAINER")}"
COMPOSE_DIR="${PF_COMPOSE_DIR:-$(docker inspect -f '{{index .Config.Labels "com.docker.compose.project.working_dir"}}' "$BLUE_CONTAINER")}"
RAW_IMAGE="$(docker inspect -f '{{.Config.Image}}' "$BLUE_CONTAINER")"
IMAGE="${PF_IMAGE:-${RAW_IMAGE%%:*}}"

COMPOSE_FILES="${PF_COMPOSE_FILES:-}"
if [ -z "$COMPOSE_FILES" ]; then
  CFG_CSV="$(docker inspect -f '{{index .Config.Labels "com.docker.compose.project.config_files"}}' "$BLUE_CONTAINER")"
  if [ -n "$CFG_CSV" ]; then
    IFS=',' read -ra CFGS <<< "$CFG_CSV"
    for f in "${CFGS[@]}"; do
      f="$(echo "$f" | xargs)"
      [ -n "$f" ] && COMPOSE_FILES="${COMPOSE_FILES} -f ${f}"
    done
  fi
fi

if [ -z "$PROJECT" ] || [ -z "$COMPOSE_DIR" ] || [ -z "$IMAGE" ]; then
  echo "ERROR: incomplete Compose metadata for ${BLUE_CONTAINER} (project=${PROJECT}, dir=${COMPOSE_DIR}, image=${IMAGE})" >&2
  exit 1
fi

echo "[0/6] Target BLUE=${BLUE_CONTAINER} project=${PROJECT} image=${IMAGE} dir=${COMPOSE_DIR}"

# 1. Verify binary integrity
chmod +x "$BIN_PATH"
GOT_SHA="$(sha256sum "$BIN_PATH" | awk '{print $1}')"
if [ "$GOT_SHA" != "$EXPECT_SHA" ]; then
  echo "ERROR: SHA256 mismatch (got=$GOT_SHA want=$EXPECT_SHA)" >&2
  exit 2
fi
echo "[1/6] SHA256 verified: $GOT_SHA"

# 2. Build candidate image WITHOUT overwriting :latest yet
TS="$(date +%Y%m%d%H%M%S)"
CANDIDATE_TAG="${IMAGE}:candidate-${TS}"
ROLLBACK_TAG="${IMAGE}:prev-${TS}"
BUILD_DIR="$(mktemp -d /tmp/pf-bg-build.XXXXXX)"
GREEN_CONTAINER="${BLUE_CONTAINER}-green-${TS}"

cleanup_build() {
  rm -rf "$BUILD_DIR"
}
cleanup_green_on_fail() {
  echo "[ABORT] Removing failed GREEN container $GREEN_CONTAINER (BLUE $BLUE_CONTAINER untouched!)" >&2
  docker rm -f "$GREEN_CONTAINER" >/dev/null 2>&1 || true
  docker rmi -f "$CANDIDATE_TAG" >/dev/null 2>&1 || true
  cleanup_build
}
trap cleanup_green_on_fail ERR

cp "$BIN_PATH" "$BUILD_DIR/server"
printf 'FROM %s:latest\nCOPY server %s\n' "$IMAGE" "$PF_BINARY_DEST" > "$BUILD_DIR/Dockerfile"
docker build --no-cache -t "$CANDIDATE_TAG" "$BUILD_DIR" >/dev/null
echo "[2/6] Built candidate image: $CANDIDATE_TAG"

# 3. Extract BLUE container networks, mounts & env, boot isolated GREEN (no service DNS alias yet!)
ALL_NETS="$(docker inspect -f '{{range $k,$v := .NetworkSettings.Networks}}{{$k}} {{end}}' "$BLUE_CONTAINER")"
NET_NAME=""
for n in $ALL_NETS; do
  if [[ "$n" == *core-net* ]]; then
    NET_NAME="$n"
    break
  fi
done
[ -z "$NET_NAME" ] && NET_NAME="$(echo "$ALL_NETS" | awk '{print $1}')"
if [ -z "$NET_NAME" ]; then
  echo "ERROR: cannot inspect network of $BLUE_CONTAINER" >&2
  exit 3
fi

ENV_FILE="$BUILD_DIR/blue.env"
docker inspect -f '{{range .Config.Env}}{{println .}}{{end}}' "$BLUE_CONTAINER" > "$ENV_FILE"
# Merge any newly added environment variables declared in Compose (e.g. new secret keys added to .env)
# that are not yet present on the running BLUE container, so GREEN smoke tests see the target config.
if command -v python3 >/dev/null 2>&1; then
  (cd "$COMPOSE_DIR" && docker compose -p "$PROJECT" $COMPOSE_FILES config --format json 2>/dev/null) | python3 - "$SERVICE" "$ENV_FILE" <<'PY' || true
import json, sys
svc, env_path = sys.argv[1], sys.argv[2]
try:
    cfg = json.load(sys.stdin)
except Exception:
    sys.exit(0)
env_map = (cfg.get("services") or {}).get(svc, {}).get("environment") or {}
existing = set()
with open(env_path, "r", encoding="utf-8") as f:
    for line in f:
        if "=" in line:
            existing.add(line.split("=", 1)[0])
added = []
for k, v in env_map.items():
    if k not in existing and v is not None and str(v) != "":
        added.append(f"{k}={v}\n")
if added:
    with open(env_path, "a", encoding="utf-8") as f:
        f.writelines(added)
PY
fi

MOUNT_ARGS=()
while IFS='|' read -r mtype msrc mdst mrw; do
  [ -z "$msrc" ] || [ -z "$mdst" ] && continue
  if [ "$mtype" = "bind" ] || [ "$mtype" = "volume" ]; then
    if [ "$mrw" = "false" ]; then
      MOUNT_ARGS+=(-v "${msrc}:${mdst}:ro")
    else
      MOUNT_ARGS+=(-v "${msrc}:${mdst}")
    fi
  fi
done < <(docker inspect -f '{{range .Mounts}}{{.Type}}|{{.Source}}|{{.Destination}}|{{.RW}}{{println}}{{end}}' "$BLUE_CONTAINER")

docker rm -f "$GREEN_CONTAINER" >/dev/null 2>&1 || true
docker run -d   --name "$GREEN_CONTAINER"   --network "$NET_NAME"   --env-file "$ENV_FILE"   --add-host "host.docker.internal:host-gateway"   "${MOUNT_ARGS[@]}"   "$CANDIDATE_TAG" >/dev/null

GREEN_IP="$(docker inspect -f "{{with index .NetworkSettings.Networks \"$NET_NAME\"}}{{.IPAddress}}{{end}}" "$GREEN_CONTAINER")"
echo "[3/6] Started isolated GREEN container $GREEN_CONTAINER ($GREEN_IP on $NET_NAME, mounts=${#MOUNT_ARGS[@]})"

# 4. Strict Health + End-to-End Smoke Gate against GREEN IP
check_http_200() {
  local ip="$1" host="$2" path="$3"
  local tmp="$BUILD_DIR/smoke.body"
  local code
  if [ -n "$host" ]; then
    code="$(curl -sS --max-time 8 -o "$tmp" -w "%{http_code}" -H "Host: $host" -H "X-Forwarded-Host: $host" "http://${ip}:${PF_PORT}${path}" || echo "000")"
  else
    code="$(curl -sS --max-time 8 -o "$tmp" -w "%{http_code}" "http://${ip}:${PF_PORT}${path}" || echo "000")"
  fi
  if [ "$code" != "200" ]; then
    echo "SMOKE FAIL: host=${host:-direct} path=${path} http=${code}" >&2
    return 1
  fi
  if [ -n "$host" ] && [ -n "$PF_ERROR_PATTERN" ] && grep -qiE "$PF_ERROR_PATTERN" "$tmp"; then
    echo "SMOKE FAIL: host=${host} path=${path} returned error fallback HTML" >&2
    return 1
  fi
  echo "  OK 200 host=${host:-direct} path=${path}"
}

ready=0
for _ in $(seq 1 30); do
  if curl -fsS --max-time 2 "http://${GREEN_IP}:${PF_PORT}${PF_HEALTH_PATH}" >/dev/null 2>&1; then
    ready=1
    break
  fi
  sleep 1
done
if [ "$ready" -ne 1 ]; then
  echo "ERROR: GREEN container failed ${PF_HEALTH_PATH} within 30s" >&2
  docker logs --tail 40 "$GREEN_CONTAINER" >&2 || true
  exit 4
fi
echo "[4/6] Running strict smoke checks against GREEN ($GREEN_IP)..."
check_http_200 "$GREEN_IP" "" "$PF_HEALTH_PATH"
if [ -n "$SMOKE_SPECS" ]; then
  IFS=',' read -ra SPECS <<< "$SMOKE_SPECS"
  for spec in "${SPECS[@]}"; do
    spec="$(echo "$spec" | xargs)"
    [ -z "$spec" ] && continue
    if [[ "$spec" == /* ]]; then
      check_http_200 "$GREEN_IP" "" "$spec"
    elif [[ "$spec" == *:* ]]; then
      host="${spec%%:*}"
      path="${spec#*:}"
      [ -z "$path" ] && path="/"
      check_http_200 "$GREEN_IP" "$host" "$path"
    else
      check_http_200 "$GREEN_IP" "$spec" "/"
    fi
  done
fi

# 5. Zero-Downtime Cutover: attach GREEN to production DNS alias BEFORE recreating BLUE
echo "[5/6] Promoting image & executing zero-502 Blue-Green cutover..."
docker tag "${IMAGE}:latest" "$ROLLBACK_TAG"
docker tag "$CANDIDATE_TAG" "${IMAGE}:latest"

docker network disconnect "$NET_NAME" "$GREEN_CONTAINER"
docker network connect --alias "$SERVICE" "$NET_NAME" "$GREEN_CONTAINER"
echo "  GREEN attached to live alias '${SERVICE}'; waiting ${PF_DNS_WAIT}s for Kong DNS TTL..."
sleep "$PF_DNS_WAIT"

cd "$COMPOSE_DIR"
# shellcheck disable=SC2086
docker compose -p "$PROJECT" $COMPOSE_FILES up -d --no-deps --force-recreate "$SERVICE"

NEW_BLUE_IP="$(docker inspect -f "{{with index .NetworkSettings.Networks \"$NET_NAME\"}}{{.IPAddress}}{{end}}" "$BLUE_CONTAINER")"
ready_blue=0
for _ in $(seq 1 30); do
  if curl -fsS --max-time 2 "http://${NEW_BLUE_IP}:${PF_PORT}${PF_HEALTH_PATH}" >/dev/null 2>&1; then
    ready_blue=1
    break
  fi
  sleep 1
done
if [ "$ready_blue" -ne 1 ]; then
  echo "ERROR: New Compose container $BLUE_CONTAINER failed ${PF_HEALTH_PATH} — keeping GREEN alive!" >&2
  trap - ERR
  cleanup_build
  exit 5
fi
echo "  New Compose container $BLUE_CONTAINER ($NEW_BLUE_IP) is healthy; waiting ${PF_DNS_WAIT}s for Kong DNS pickup..."
sleep "$PF_DNS_WAIT"

# 6. Drain & retire temporary GREEN container (Compose container now serves 100% cleanly)
trap - ERR
docker stop -t 10 "$GREEN_CONTAINER" >/dev/null 2>&1 || true
docker rm -f "$GREEN_CONTAINER" >/dev/null 2>&1 || true
docker rmi -f "$CANDIDATE_TAG" >/dev/null 2>&1 || true
cleanup_build

echo "[6/6] Blue-Green deployment COMPLETE (0ms 502)! Rollback tag kept: $ROLLBACK_TAG"
docker ps --filter "name=${BLUE_CONTAINER}" --format '{{.Names}} {{.Status}}'
