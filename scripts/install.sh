#!/usr/bin/env bash
# ==============================================================================
# AnGe-Chrome v0.3.1 一键安装与升级部署脚本 (Linux / NAS / Docker Host)
# ==============================================================================
set -euo pipefail

INSTALL_DIR="/opt/ange-chrome"
HTTP_PORT=""
HTTPS_PORT=""
GATEWAY_IMAGE="ghcr.io/liandu2024/ange-chrome:latest"
IMAGE_EXPLICIT=0
LOCAL_BUILD=0
USE_CHROMIUM=0
STANDALONE_PASSWORD=""
FORCE_ENV=0

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]:-$0}")" && pwd)"
REPO_ROOT="$(cd "${SCRIPT_DIR}/.." 2>/dev/null && pwd || pwd)"

usage() {
  cat <<'USAGE'
Usage: ./scripts/install.sh [options]

Options:
  --dir <path>                    Target install root directory (default: /opt/ange-chrome)
  --http-port <port>              Host HTTP port bound to 127.0.0.1 (default: auto-detect from 8088)
  --https-port <port>             Host HTTPS port bound to 0.0.0.0 (default: auto-detect from 8443)
  --image <image>                 Gateway image (default: ghcr.io/liandu2024/ange-chrome:latest)
  --build                         Build gateway image locally from Dockerfile instead of pulling
  --chromium                      Use open-source lscr.io/linuxserver/chromium:latest instead of Chrome
  --standalone-password <pass>    Pre-seed admin & /login PBKDF2-SHA256 hash safely single-quoted in .env
  --force-env                     Regenerate .env secrets even if .env already exists
  -h, --help                      Show this help message
USAGE
}

log_info() {
  printf '\033[1;34m[ange-chrome]\033[0m %s\n' "$*"
}

log_warn() {
  printf '\033[1;33m[ange-chrome WARN]\033[0m %s\n' "$*" >&2
}

log_err() {
  printf '\033[1;31m[ange-chrome ERROR]\033[0m %s\n' "$*" >&2
}

validate_port() {
  local p="$1"
  if [[ ! "$p" =~ ^[0-9]+$ ]] || (( p < 1 || p > 65535 )); then
    log_err "Invalid TCP port: ${p} (must be 1..65535)"
    exit 1
  fi
}

while [[ $# -gt 0 ]]; do
  case "$1" in
    --dir)
      [[ $# -ge 2 ]] || { log_err "--dir requires a directory argument"; exit 1; }
      INSTALL_DIR="$2"
      shift 2
      ;;
    --http-port)
      [[ $# -ge 2 ]] || { log_err "--http-port requires a port number"; exit 1; }
      validate_port "$2"
      HTTP_PORT="$2"
      shift 2
      ;;
    --https-port)
      [[ $# -ge 2 ]] || { log_err "--https-port requires a port number"; exit 1; }
      validate_port "$2"
      HTTPS_PORT="$2"
      shift 2
      ;;
    --image)
      [[ $# -ge 2 ]] || { log_err "--image requires an image reference"; exit 1; }
      GATEWAY_IMAGE="$2"
      IMAGE_EXPLICIT=1
      shift 2
      ;;
    --build)
      LOCAL_BUILD=1
      shift
      ;;
    --chromium)
      USE_CHROMIUM=1
      shift
      ;;
    --standalone-password)
      [[ $# -ge 2 ]] || { log_err "--standalone-password requires a non-empty password"; exit 1; }
      if [[ -z "$2" ]]; then
        log_err "--standalone-password must not be empty"
        exit 1
      fi
      STANDALONE_PASSWORD="$2"
      shift 2
      ;;
    --force-env)
      FORCE_ENV=1
      shift
      ;;
    -h|--help)
      usage
      exit 0
      ;;
    *)
      log_err "Unknown option: $1"
      usage
      exit 1
      ;;
  esac
done

check_docker() {
  if ! command -v docker >/dev/null 2>&1; then
    log_err "docker CLI not found. Please install Docker Engine first."
    exit 1
  fi
  if ! docker info >/dev/null 2>&1; then
    log_err "Cannot connect to Docker daemon (check service status or run with sudo)."
    exit 1
  fi
  if ! docker compose version >/dev/null 2>&1; then
    log_err "docker compose v2 plugin not found (run 'docker compose version' to verify)."
    exit 1
  fi
}

detect_docker_gid() {
  local sock="/var/run/docker.sock"
  local gid=""
  if [[ -S "$sock" ]]; then
    gid="$(stat -c '%g' "$sock" 2>/dev/null || stat -f '%g' "$sock" 2>/dev/null || true)"
  fi
  if [[ -z "$gid" ]] && command -v getent >/dev/null 2>&1; then
    gid="$(getent group docker 2>/dev/null | cut -d: -f3 || true)"
  fi
  if [[ ! "$gid" =~ ^[0-9]+$ ]]; then
    gid="999"
  fi
  printf '%s' "$gid"
}

is_port_in_use() {
  local port="$1"
  if command -v ss >/dev/null 2>&1; then
    if ss -ltn 2>/dev/null | awk '{print $4}' | grep -Eq "(^|:|\\])${port}$"; then
      return 0
    fi
    return 1
  fi
  if command -v lsof >/dev/null 2>&1; then
    if lsof -nP -iTCP:"${port}" -sTCP:LISTEN >/dev/null 2>&1; then
      return 0
    fi
    return 1
  fi
  if command -v netstat >/dev/null 2>&1; then
    if netstat -ltn 2>/dev/null | awk '{print $4}' | grep -Eq "(^|:|\\.)${port}$"; then
      return 0
    fi
    return 1
  fi
  return 1
}

find_free_port() {
  local start_port="$1"
  local avoid_port="${2:-0}"
  local p="$start_port"
  while (( p <= 65535 )); do
    if (( p != avoid_port )) && ! is_port_in_use "$p"; then
      printf '%s' "$p"
      return 0
    fi
    p=$(( p + 1 ))
  done
  log_err "Unable to find a free TCP port starting from ${start_port}"
  exit 1
}

detect_lan_ip() {
  local ip=""
  if command -v ip >/dev/null 2>&1; then
    ip="$(ip -4 route get 1.1.1.1 2>/dev/null | awk '{for(i=1;i<=NF;i++) if($i=="src") {print $(i+1); exit}}' || true)"
  fi
  if [[ -z "$ip" ]] && command -v hostname >/dev/null 2>&1; then
    ip="$(hostname -I 2>/dev/null | awk '{for(i=1;i<=NF;i++) if($i !~ /^127\./ && $i !~ /^169\.254\./ && $i !~ /:/) {print $i; exit}}' || true)"
  fi
  if [[ -z "$ip" ]] && command -v ipconfig >/dev/null 2>&1; then
    ip="$(ipconfig getifaddr en0 2>/dev/null || ipconfig getifaddr en1 2>/dev/null || true)"
  fi
  printf '%s' "$ip"
}

gen_random_36b_secret() {
  local prefix="$1"
  local token=""
  if command -v openssl >/dev/null 2>&1; then
    token="$(openssl rand -base64 36 | tr '+/' '-_' | tr -d '=\r\n')"
  else
    token="$(head -c 36 /dev/urandom | base64 | tr '+/' '-_' | tr -d '=\r\n')"
  fi
  if [[ ${#token} -lt 40 ]]; then
    log_err "Failed to generate 36-byte random secret"
    exit 1
  fi
  printf '%s%s' "$prefix" "$token"
}

upsert_env_kv() {
  local file="$1"
  local key="$2"
  local raw_line="$3"
  local tmp="${file}.tmp.$$"
  if grep -Eq "^${key}=" "$file" 2>/dev/null; then
    awk -v k="${key}=" -v rep="${raw_line}" '
      index($0, k) == 1 { print rep; next }
      { print }
    ' "$file" > "$tmp"
    mv "$tmp" "$file"
  else
    printf '\n%s\n' "$raw_line" >> "$file"
  fi
  chmod 600 "$file"
}

prepare_gateway_data_dir() {
  local gw_data="$1"
  mkdir -p "$gw_data"
  if chown 65534:65534 "$gw_data" 2>/dev/null; then
    chmod 700 "$gw_data"
  else
    chmod 777 "$gw_data"
    log_warn "Non-root install detected: applied chmod 777 on ${gw_data} so container UID 65534 can persist /data."
    log_warn "Recommended production hardening: sudo chown -R 65534:65534 ${gw_data} && sudo chmod 700 ${gw_data}"
  fi
}

prepare_chrome_policy_dir() {
  local policy_dir="$1"
  mkdir -p "$policy_dir"
  if chown 65534:65534 "$policy_dir" 2>/dev/null; then
    chmod 755 "$policy_dir"
  else
    chmod 777 "$policy_dir"
    log_warn "Non-root install detected: applied chmod 777 on ${policy_dir} so container UID 65534 can write managed Chrome policies."
    log_warn "Recommended production hardening: sudo chown -R 65534:65534 ${policy_dir} && sudo chmod 755 ${policy_dir}"
  fi
  chmod 644 "${policy_dir}"/*.json 2>/dev/null || true
  chown 65534:65534 "${policy_dir}"/*.json 2>/dev/null || true
}

prepare_fonts_dir() {
  local fonts_dir="$1"
  mkdir -p "${fonts_dir}/builtin" "${fonts_dir}/custom"
  if chown -R 65534:65534 "$fonts_dir" 2>/dev/null; then
    chmod 755 "$fonts_dir" "${fonts_dir}/builtin" "${fonts_dir}/custom"
  else
    chmod 777 "$fonts_dir" "${fonts_dir}/builtin" "${fonts_dir}/custom"
    log_warn "Non-root install detected: applied chmod 777 on ${fonts_dir} so container UID 65534 can manage custom font uploads."
    log_warn "Recommended production hardening: sudo chown -R 65534:65534 ${fonts_dir} && sudo chmod 755 ${fonts_dir} ${fonts_dir}/builtin ${fonts_dir}/custom"
  fi
}

prepare_init_script() {
  local target_init="$1"
  mkdir -p "$(dirname "$target_init")"
  cat > "$target_init" <<'INIT_EOF'
#!/usr/bin/env bash
# Clean stale Chromium/Chrome Singleton lock symlinks left in the non-default CDP profile directory
# after container recreation, host reboot, or unclean shutdown (mirrors upstream default-dir cleanup).
rm -f \
  /config/chrome-profile/SingletonLock \
  /config/chrome-profile/SingletonSocket \
  /config/chrome-profile/SingletonCookie
INIT_EOF
  chmod 755 "$target_init"
}

prepare_compose_file() {
  local target_compose="$1"
  if [[ -f "${REPO_ROOT}/deploy/docker-compose.yml" ]]; then
    if [[ "$(cd "$(dirname "${REPO_ROOT}/deploy/docker-compose.yml")" && pwd)/docker-compose.yml" != "$(cd "$(dirname "$target_compose")" && pwd)/docker-compose.yml" ]]; then
      cp "${REPO_ROOT}/deploy/docker-compose.yml" "$target_compose"
    fi
    return 0
  fi

  cat > "$target_compose" <<'COMPOSE_EOF'
services:
  socket-proxy:
    image: ghcr.io/wollomatic/socket-proxy:1
    container_name: ange-chrome-socket-proxy
    restart: unless-stopped
    network_mode: "none"
    read_only: true
    user: "65534:${DOCKER_GID:-999}"
    mem_limit: 32m
    security_opt:
      - no-new-privileges:true
    cap_drop:
      - ALL
    volumes:
      - /var/run/docker.sock:/var/run/docker.sock:ro
      - socket-proxy-run:/var/run/docker-proxy
    command:
      - "-loglevel=info"
      - "-proxysocketendpoint=/var/run/docker-proxy/docker.sock"
      - "-proxysocketendpointfilemode=0660"
      - "-allowGET=(/v[0-9.]+)?/(_ping|containers/json(\\?[^/]+)?|containers/(ange-chrome-gateway|ange-chrome-browser|ange-chrome-u-[a-z0-9-]+)/json|images/json(\\?[^/]+)?|images/[A-Za-z0-9._:@%/-]+/json)"
      - "-allowPOST=(/v[0-9.]+)?/(containers/(create(\\?name=ange-chrome-u-[a-z0-9-]+)?|(ange-chrome-browser|ange-chrome-u-[a-z0-9-]+)/(start|stop(\\?t=[0-9]+)?))|images/create(\\?[^/]+)?)"
      - "-allowDELETE=(/v[0-9.]+)?/(containers/ange-chrome-u-[a-z0-9-]+(\\?force=(1|true))?|images/sha256:[a-f0-9]{64}(\\?force=(0|false))?)"
      - "-watchdoginterval=3600"
      - "-stoponwatchdog"

  gateway:
    image: ${GATEWAY_IMAGE:-ghcr.io/liandu2024/ange-chrome:latest}
    container_name: ange-chrome-gateway
    hostname: ange-chrome
    restart: unless-stopped
    user: "65534:65534"
    read_only: true
    mem_limit: 96m
    security_opt:
      - no-new-privileges:true
    cap_drop:
      - ALL
    networks:
      - ange-chrome-net
    ports:
      - "${GATEWAY_BIND:-127.0.0.1:8088}:8080"
      - "${GATEWAY_TLS_BIND:-0.0.0.0:8443}:8443"
    volumes:
      - socket-proxy-run:/var/run/docker-proxy
      - ./data/gateway:/data
      - ./data/chrome-policy:/chrome-policy
      - ./data/fonts:/fonts
      - ./init:/init-scripts:ro
      - ./data/users:/host-data/users:ro
      - ./data/browser-config:/host-data/browser-config:ro
    environment:
      - TZ=${TZ:-Asia/Shanghai}
      - ANGE_CHROME_LISTEN=:8080
      - ANGE_CHROME_TLS_LISTEN=${ANGE_CHROME_TLS_LISTEN:-:8443}
      - ANGE_CHROME_TLS_HOSTS=${ANGE_CHROME_TLS_HOSTS:-}
      - ANGE_CHROME_PUBLIC_URL=${ANGE_CHROME_PUBLIC_URL:-}
      - ANGE_CHROME_DATA_DIR=/data
      - ANGE_CHROME_FONTS_DIR=${ANGE_CHROME_FONTS_DIR:-/fonts}
      - ANGE_CHROME_POLICY_DIR=${ANGE_CHROME_POLICY_DIR:-/chrome-policy}
      - ANGE_CHROME_INIT_DIR=/init-scripts
      - ANGE_CHROME_STATELESS=${ANGE_CHROME_STATELESS:-false}
      - ANGE_CHROME_DRIVER=${ANGE_CHROME_DRIVER:-selkies}
      - ANGE_CHROME_DOCKER_ADDR=unix:///var/run/docker-proxy/docker.sock
      - ANGE_CHROME_DOCKER_API_VERSION=${ANGE_CHROME_DOCKER_API_VERSION:-v1.45}
      - ANGE_CHROME_GATEWAY_CONTAINER=ange-chrome-gateway
      - ANGE_CHROME_POOL_ENABLED=${ANGE_CHROME_POOL_ENABLED:-true}
      - ANGE_CHROME_POOL_NETWORK=${ANGE_CHROME_POOL_NETWORK:-ange-chrome-net}
      - ANGE_CHROME_MAX_ACTIVE_BROWSERS=${ANGE_CHROME_MAX_ACTIVE_BROWSERS:-2}
      - ANGE_CHROME_DEFAULT_UI_MODE=${ANGE_CHROME_DEFAULT_UI_MODE:-standard}
      - ANGE_CHROME_HOST_DATA_DIR=${ANGE_CHROME_HOST_DATA_DIR:-}
      - ANGE_CHROME_HOST_FONTS_DIR=${ANGE_CHROME_HOST_FONTS_DIR:-}
      - ANGE_CHROME_HOST_INIT_DIR=${ANGE_CHROME_HOST_INIT_DIR:-}
      - ANGE_CHROME_HOST_POLICY_DIR=${ANGE_CHROME_HOST_POLICY_DIR:-}
      - ANGE_CHROME_TARGET_CONTAINER=ange-chrome-browser
      - ANGE_CHROME_UPSTREAM_ADDR=${ANGE_CHROME_UPSTREAM_ADDR:-127.0.0.1:3000}
      - ANGE_CHROME_UPSTREAM_USER=${ANGE_CHROME_UPSTREAM_USER:-ange}
      - ANGE_CHROME_UPSTREAM_PASS=${UPSTREAM_BASIC_PASS}
      - ANGE_CHROME_CDP_ADDR=127.0.0.1:9222
      - ANGE_CHROME_CDP_PROXY_PORT=${ANGE_CHROME_CDP_PROXY_PORT:-9223}
      - ANGE_CHROME_IDLE_TIMEOUT=${ANGE_CHROME_IDLE_TIMEOUT:-15m}
      - ANGE_CHROME_DISCONNECT_GRACE=${ANGE_CHROME_DISCONNECT_GRACE:-120s}
      - ANGE_CHROME_STOP_TIMEOUT=${ANGE_CHROME_STOP_TIMEOUT:-20s}
      - ANGE_CHROME_WAKING_TIMEOUT=${ANGE_CHROME_WAKING_TIMEOUT:-45s}
      - ANGE_CHROME_SESSION_TTL=${ANGE_CHROME_SESSION_TTL:-12h}
      - ANGE_CHROME_KEEPALIVE_MAX_MIN=${ANGE_CHROME_KEEPALIVE_MAX_MIN:-360}
      - ANGE_CHROME_ALLOW_PRIVATE_URLS=${ANGE_CHROME_ALLOW_PRIVATE_URLS:-true}
      - ANGE_CHROME_ALLOWED_PROBE_PROXIES=${ANGE_CHROME_ALLOWED_PROBE_PROXIES:-}
      - ANGE_CHROME_PROBE_MAX_CONCURRENCY=${ANGE_CHROME_PROBE_MAX_CONCURRENCY:-2}
      - ANGE_CHROME_TRUST_PROXY=${ANGE_CHROME_TRUST_PROXY:-true}
      - ANGE_CHROME_INSECURE_COOKIE=${ANGE_CHROME_INSECURE_COOKIE:-false}
      - ANGE_CHROME_API_SECRET=${ANGE_CHROME_API_SECRET:-}
      - ANGE_CHROME_SESSION_SECRET=${ANGE_CHROME_SESSION_SECRET:-}
      - ANGE_CHROME_STANDALONE_PASSWORD_HASH=${ANGE_CHROME_STANDALONE_PASSWORD_HASH:-}
      - BROWSER_IMAGE=${BROWSER_IMAGE:-lscr.io/linuxserver/chrome:latest}
      - BROWSER_SHM_SIZE=${BROWSER_SHM_SIZE:-1gb}
      - BROWSER_MEM_LIMIT=${BROWSER_MEM_LIMIT:-2g}
      - BROWSER_CPUS=${BROWSER_CPUS:-2.0}
      - PUID=${PUID:-1000}
      - PGID=${PGID:-1000}
      - BROWSER_LANG=${BROWSER_LANG:-zh_CN:zh}
      - BROWSER_UI_FONT_SIZE=${BROWSER_UI_FONT_SIZE:-9}
      - EXTRA_CHROME_FLAGS=${EXTRA_CHROME_FLAGS:-}
      - BROWSER_DOCKER_MODS=${BROWSER_DOCKER_MODS:-}
      - BROWSER_INSTALL_PACKAGES=${BROWSER_INSTALL_PACKAGES:-}
      - SELKIES_FRAMERATE=${SELKIES_FRAMERATE:-30,8-60}
      - SELKIES_USE_CSS_SCALING=${SELKIES_USE_CSS_SCALING:-false}
      - SELKIES_VIDEO_FULLCOLOR=${SELKIES_VIDEO_FULLCOLOR:-false}
      - SELKIES_VIDEO_CRF=${SELKIES_VIDEO_CRF:-22,5-50}
      - SELKIES_VIDEO_PAINTOVER_CRF=${SELKIES_VIDEO_PAINTOVER_CRF:-14,5-50}
      - SELKIES_USE_PAINT_OVER_QUALITY=${SELKIES_USE_PAINT_OVER_QUALITY:-true}
      - SELKIES_VIDEO_BITRATE=${SELKIES_VIDEO_BITRATE:-15000,100-1000000}
      - SELKIES_AUDIO_ON_START=${SELKIES_AUDIO_ON_START:-true}
      - SELKIES_AUDIO_FRAME_DURATION_MS=${SELKIES_AUDIO_FRAME_DURATION_MS:-10}
      - SELKIES_AUDIO_REDUNDANCY=${SELKIES_AUDIO_REDUNDANCY:-false}
      - SELKIES_JPEG_QUALITY=${SELKIES_JPEG_QUALITY:-90,1-100}
      - SELKIES_PAINT_OVER_JPEG_QUALITY=${SELKIES_PAINT_OVER_JPEG_QUALITY:-98,1-100}
      - SELKIES_CPU_ENCODE_THREADING=${SELKIES_CPU_ENCODE_THREADING:-true}
      - SELKIES_UI_TITLE=${SELKIES_UI_TITLE:-AnGe-Chrome}
    depends_on:
      - socket-proxy

  browser:
    profiles: ["legacy-single"]
    image: ${BROWSER_IMAGE:-lscr.io/linuxserver/chrome:latest}
    container_name: ange-chrome-browser
    restart: "no"
    network_mode: "service:gateway"
    shm_size: "${BROWSER_SHM_SIZE:-1gb}"
    mem_limit: "${BROWSER_MEM_LIMIT:-2g}"
    cpus: ${BROWSER_CPUS:-2.0}
    security_opt:
      - seccomp:unconfined
    environment:
      - PUID=${PUID:-1000}
      - PGID=${PGID:-1000}
      - TZ=${TZ:-Asia/Shanghai}
      - CUSTOM_USER=${ANGE_CHROME_UPSTREAM_USER:-ange}
      - PASSWORD=${UPSTREAM_BASIC_PASS}
      - CHROME_CLI=--user-data-dir=/config/chrome-profile --remote-debugging-port=9222 --lang=zh-CN --no-first-run --no-default-browser-check --autoplay-policy=no-user-gesture-required ${EXTRA_CHROME_FLAGS:-}
      - BROWSER_KIOSK=${BROWSER_KIOSK:-true}
      - ANGE_FONT_FALLBACK=${ANGE_FONT_FALLBACK:-HarmonyOS Sans SC}
      - BROWSER_LANG=${BROWSER_LANG:-zh_CN:zh}
      - BROWSER_UI_FONT_SIZE=${BROWSER_UI_FONT_SIZE:-9}
      - DOCKER_MODS=${BROWSER_DOCKER_MODS:-}
      - INSTALL_PACKAGES=${BROWSER_INSTALL_PACKAGES:-}
      - DISABLE_SUDO=true
      - DISABLE_TERMINALS=true
      - DISABLE_OPEN_TOOLS=true
      - HARDEN_KEYBINDS=true
      - NO_DECOR=true
      - SELKIES_ENABLE_SHARING=false
      - SELKIES_ENABLE_COLLAB=false
      - SELKIES_FRAMERATE=${SELKIES_FRAMERATE:-30,8-60}
      - SELKIES_USE_CSS_SCALING=${SELKIES_USE_CSS_SCALING:-false}
      - SELKIES_VIDEO_FULLCOLOR=${SELKIES_VIDEO_FULLCOLOR:-false}
      - SELKIES_VIDEO_CRF=${SELKIES_VIDEO_CRF:-22,5-50}
      - SELKIES_VIDEO_PAINTOVER_CRF=${SELKIES_VIDEO_PAINTOVER_CRF:-14,5-50}
      - SELKIES_USE_PAINT_OVER_QUALITY=${SELKIES_USE_PAINT_OVER_QUALITY:-true}
      - SELKIES_VIDEO_BITRATE=${SELKIES_VIDEO_BITRATE:-15000,100-1000000}
      - SELKIES_AUDIO_ON_START=${SELKIES_AUDIO_ON_START:-true}
      - SELKIES_AUDIO_FRAME_DURATION_MS=${SELKIES_AUDIO_FRAME_DURATION_MS:-10}
      - SELKIES_AUDIO_REDUNDANCY=${SELKIES_AUDIO_REDUNDANCY:-false}
      - SELKIES_JPEG_QUALITY=${SELKIES_JPEG_QUALITY:-90,1-100}
      - SELKIES_PAINT_OVER_JPEG_QUALITY=${SELKIES_PAINT_OVER_JPEG_QUALITY:-98,1-100}
      - SELKIES_CPU_ENCODE_THREADING=${SELKIES_CPU_ENCODE_THREADING:-true}
      - SELKIES_UI_TITLE=${SELKIES_UI_TITLE:-AnGe-Chrome}
    volumes:
      - ./data/browser-config:/config
      - ./data/fonts:/usr/local/share/fonts/ange:ro
      - ./data/chrome-policy:/etc/opt/chrome/policies/managed:ro
      - ./data/chrome-policy:/etc/chromium/policies/managed:ro
      - ./init/10-clean-chrome-locks.sh:/custom-cont-init.d/10-clean-chrome-locks.sh:ro
      - ./init/20-chrome-keepalive.sh:/custom-cont-init.d/20-chrome-keepalive.sh:ro
    depends_on:
      - gateway

networks:
  ange-chrome-net:
    name: ${ANGE_CHROME_POOL_NETWORK:-ange-chrome-net}
    driver: bridge

volumes:
  socket-proxy-run:
    driver: local
    driver_opts:
      type: tmpfs
      device: tmpfs
      o: size=64k,uid=65534,gid=65534,mode=0750,noexec,nosuid,nodev
COMPOSE_EOF
}

check_docker

if (( LOCAL_BUILD == 1 )); then
  if [[ ! -f "${REPO_ROOT}/Dockerfile" ]]; then
    log_err "--build requires Dockerfile in ${REPO_ROOT}"
    exit 1
  fi
  if (( IMAGE_EXPLICIT == 0 )); then
    GATEWAY_IMAGE="ange-chrome:local"
  fi
  log_info "Building gateway image locally (${GATEWAY_IMAGE})..."
  docker build -t "${GATEWAY_IMAGE}" "${REPO_ROOT}"
fi

DEPLOY_DIR="${INSTALL_DIR%/}/deploy"
mkdir -p "${DEPLOY_DIR}/init" "${DEPLOY_DIR}/data/browser-config" "${DEPLOY_DIR}/data/users"
prepare_gateway_data_dir "${DEPLOY_DIR}/data/gateway"
prepare_chrome_policy_dir "${DEPLOY_DIR}/data/chrome-policy"
prepare_fonts_dir "${DEPLOY_DIR}/data/fonts"

if [[ -f "${REPO_ROOT}/deploy/init/10-clean-chrome-locks.sh" ]]; then
  chmod 755 "${REPO_ROOT}/deploy/init/10-clean-chrome-locks.sh"
fi
if [[ -f "${REPO_ROOT}/deploy/init/20-chrome-keepalive.sh" ]]; then
  chmod 755 "${REPO_ROOT}/deploy/init/20-chrome-keepalive.sh"
  if [[ "$(cd "$(dirname "${REPO_ROOT}/deploy/init/20-chrome-keepalive.sh")" && pwd)/20-chrome-keepalive.sh" != "$(cd "${DEPLOY_DIR}/init" && pwd)/20-chrome-keepalive.sh" ]]; then
    cp "${REPO_ROOT}/deploy/init/20-chrome-keepalive.sh" "${DEPLOY_DIR}/init/20-chrome-keepalive.sh"
    chmod 755 "${DEPLOY_DIR}/init/20-chrome-keepalive.sh"
  fi
fi
prepare_init_script "${DEPLOY_DIR}/init/10-clean-chrome-locks.sh"
prepare_compose_file "${DEPLOY_DIR}/docker-compose.yml"

if [[ -f "${REPO_ROOT}/deploy/scripts/download-fonts.sh" ]]; then
  chmod 755 "${REPO_ROOT}/deploy/scripts/download-fonts.sh"
  mkdir -p "${DEPLOY_DIR}/scripts"
  if [[ "$(cd "$(dirname "${REPO_ROOT}/deploy/scripts/download-fonts.sh")" && pwd)/download-fonts.sh" != "$(cd "${DEPLOY_DIR}/scripts" && pwd)/download-fonts.sh" ]]; then
    cp "${REPO_ROOT}/deploy/scripts/download-fonts.sh" "${DEPLOY_DIR}/scripts/download-fonts.sh"
  fi
  chmod 755 "${DEPLOY_DIR}/scripts/download-fonts.sh"
fi

if [[ -f "${REPO_ROOT}/scripts/upgrade.sh" ]]; then
  chmod 755 "${REPO_ROOT}/scripts/upgrade.sh"
  mkdir -p "${INSTALL_DIR%/}/scripts"
  if [[ "$(cd "$(dirname "${REPO_ROOT}/scripts/upgrade.sh")" && pwd)/upgrade.sh" != "$(cd "${INSTALL_DIR%/}/scripts" && pwd)/upgrade.sh" ]]; then
    cp "${REPO_ROOT}/scripts/upgrade.sh" "${INSTALL_DIR%/}/scripts/upgrade.sh"
  fi
  chmod 755 "${INSTALL_DIR%/}/scripts/upgrade.sh"
fi

BROWSER_IMG="lscr.io/linuxserver/chrome:latest"
if (( USE_CHROMIUM == 1 )); then
  BROWSER_IMG="lscr.io/linuxserver/chromium:latest"
fi

STANDALONE_HASH=""
if [[ -n "$STANDALONE_PASSWORD" ]]; then
  log_info "Computing PBKDF2-SHA256 standalone password hash via ${GATEWAY_IMAGE}..."
  STANDALONE_HASH="$(printf '%s\n' "$STANDALONE_PASSWORD" | docker run --rm -i "${GATEWAY_IMAGE}" hash-password - | tr -d '\r\n')"
  if [[ ! "$STANDALONE_HASH" =~ ^pbkdf2_sha256\$ ]]; then
    log_err "Unexpected hash-password output from container"
    exit 1
  fi
fi

ENV_FILE="${DEPLOY_DIR}/.env"
if [[ -f "$ENV_FILE" && "$FORCE_ENV" -eq 0 ]]; then
  log_info "Preserving existing ${ENV_FILE} (pass --force-env to regenerate secrets)."
  chmod 600 "$ENV_FILE"
  if (( IMAGE_EXPLICIT == 1 || LOCAL_BUILD == 1 )); then
    upsert_env_kv "$ENV_FILE" "GATEWAY_IMAGE" "GATEWAY_IMAGE=${GATEWAY_IMAGE}"
  fi
  if (( USE_CHROMIUM == 1 )); then
    upsert_env_kv "$ENV_FILE" "BROWSER_IMAGE" "BROWSER_IMAGE=${BROWSER_IMG}"
  fi
  if [[ -n "$HTTP_PORT" ]]; then
    upsert_env_kv "$ENV_FILE" "GATEWAY_BIND" "GATEWAY_BIND=127.0.0.1:${HTTP_PORT}"
  fi
  if [[ -n "$HTTPS_PORT" ]]; then
    upsert_env_kv "$ENV_FILE" "GATEWAY_TLS_BIND" "GATEWAY_TLS_BIND=0.0.0.0:${HTTPS_PORT}"
  fi
  if [[ -n "$STANDALONE_HASH" ]]; then
    upsert_env_kv "$ENV_FILE" "ANGE_CHROME_STANDALONE_PASSWORD_HASH" "ANGE_CHROME_STANDALONE_PASSWORD_HASH='${STANDALONE_HASH}'"
  fi
else
  if [[ -z "$HTTP_PORT" ]]; then
    HTTP_PORT="$(find_free_port 8088 0)"
  fi
  if [[ -z "$HTTPS_PORT" ]]; then
    HTTPS_PORT="$(find_free_port 8443 "$HTTP_PORT")"
  fi

  DOCKER_GID="$(detect_docker_gid)"
  LAN_IP="$(detect_lan_ip)"
  SESSION_SECRET="$(gen_random_36b_secret "ags_")"
  UPSTREAM_PASS="$(gen_random_36b_secret "")"

  STANDALONE_LINE="ANGE_CHROME_STANDALONE_PASSWORD_HASH="
  if [[ -n "$STANDALONE_HASH" ]]; then
    STANDALONE_LINE="ANGE_CHROME_STANDALONE_PASSWORD_HASH='${STANDALONE_HASH}'"
  fi

  umask 077
  cat > "$ENV_FILE" <<ENV_EOF
# Generated by scripts/install.sh on $(date -u +"%Y-%m-%dT%H:%M:%SZ")
# ANGE_CHROME_API_SECRET is intentionally left blank: sign in to /admin to issue scoped API keys.
ANGE_CHROME_DATA_DIR=/data
ANGE_CHROME_FONTS_DIR=/fonts
ANGE_CHROME_HOST_FONTS_DIR=
ANGE_CHROME_POLICY_DIR=/chrome-policy
ANGE_CHROME_STATELESS=false
ANGE_CHROME_API_SECRET=
ANGE_CHROME_SESSION_SECRET=${SESSION_SECRET}
UPSTREAM_BASIC_PASS=${UPSTREAM_PASS}

DOCKER_GID=${DOCKER_GID}
GATEWAY_IMAGE=${GATEWAY_IMAGE}
GATEWAY_BIND=127.0.0.1:${HTTP_PORT}
GATEWAY_TLS_BIND=0.0.0.0:${HTTPS_PORT}
ANGE_CHROME_TLS_LISTEN=:8443
ANGE_CHROME_TLS_HOSTS=${LAN_IP}
ANGE_CHROME_PUBLIC_URL=

BROWSER_IMAGE=${BROWSER_IMG}
ANGE_CHROME_DRIVER=selkies
BROWSER_DOCKER_MODS=
BROWSER_INSTALL_PACKAGES=
BROWSER_UI_FONT_SIZE=9
EXTRA_CHROME_FLAGS=
SELKIES_FRAMERATE=30,8-60
SELKIES_USE_CSS_SCALING=false
SELKIES_VIDEO_FULLCOLOR=false
SELKIES_VIDEO_CRF=22,5-50
SELKIES_VIDEO_PAINTOVER_CRF=14,5-50
SELKIES_USE_PAINT_OVER_QUALITY=true
SELKIES_VIDEO_BITRATE=15000,100-1000000
SELKIES_AUDIO_ON_START=true
SELKIES_AUDIO_FRAME_DURATION_MS=10
SELKIES_AUDIO_REDUNDANCY=false
SELKIES_CPU_ENCODE_THREADING=true
SELKIES_UI_TITLE=AnGe-Chrome

ANGE_CHROME_IDLE_TIMEOUT=15m
ANGE_CHROME_DISCONNECT_GRACE=120s
ANGE_CHROME_STOP_TIMEOUT=20s
ANGE_CHROME_WAKING_TIMEOUT=45s
ANGE_CHROME_SESSION_TTL=12h
ANGE_CHROME_KEEPALIVE_MAX_MIN=360

BROWSER_SHM_SIZE=1gb
BROWSER_MEM_LIMIT=2g
BROWSER_CPUS=2.0

ANGE_CHROME_ALLOW_PRIVATE_URLS=true
ANGE_CHROME_ALLOWED_PROBE_PROXIES=
ANGE_CHROME_PROBE_MAX_CONCURRENCY=2
ANGE_CHROME_TRUST_PROXY=true
ANGE_CHROME_INSECURE_COOKIE=false

${STANDALONE_LINE}

TZ=Asia/Shanghai
PUID=1000
PGID=1000
ENV_EOF
  chmod 600 "$ENV_FILE"
  log_info "Generated ${ENV_FILE} (mode 0600, HTTP=${HTTP_PORT}, HTTPS=${HTTPS_PORT}, DOCKER_GID=${DOCKER_GID})."
fi

log_info "Starting AnGe-Chrome stack in ${DEPLOY_DIR}..."
(
  cd "${DEPLOY_DIR}"
  # Pool mode creates containers through the Engine API, which needs a local image.
  docker compose --profile legacy-single pull --policy missing browser
  docker compose up -d
)

FINAL_HTTP="$(grep -E '^GATEWAY_BIND=' "$ENV_FILE" | tail -n1 | cut -d= -f2- || printf '127.0.0.1:8088')"
FINAL_HTTPS_PORT="$(grep -E '^GATEWAY_TLS_BIND=' "$ENV_FILE" | tail -n1 | awk -F: '{print $NF}' || printf '8443')"
FINAL_TLS_HOST="$(grep -E '^ANGE_CHROME_TLS_HOSTS=' "$ENV_FILE" | tail -n1 | cut -d= -f2- | cut -d, -f1 || true)"
DISPLAY_HOST="${FINAL_TLS_HOST:-127.0.0.1}"
HTTPS_SCHEME="https"

log_info "AnGe-Chrome v0.3.1 deployment complete!"
printf '  - Deploy directory : %s\n' "${DEPLOY_DIR}"
printf '  - Gateway Data Dir : %s/data/gateway\n' "${DEPLOY_DIR}"
printf '  - Fonts Dir        : %s/data/fonts\n' "${DEPLOY_DIR}"
printf '  - Config (.env)    : %s (mode 0600)\n' "${ENV_FILE}"
printf '  - Admin Console    : %s://%s:%s/admin\n' "${HTTPS_SCHEME}" "${DISPLAY_HOST}" "${FINAL_HTTPS_PORT}"
printf '  - Local Open API   : %s/api/v1/health\n' "${FINAL_HTTP}"
