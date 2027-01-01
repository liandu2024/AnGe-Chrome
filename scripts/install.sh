#!/usr/bin/env bash
# ==============================================================================
# AnGe-Chrome v0.4.7 一键安装与升级部署脚本 (Linux / NAS / Docker Host)
# 支持本地克隆仓库执行，或通过 curl -fsSL .../install.sh | sudo bash 单脚本在线部署
# ==============================================================================
set -euo pipefail

INSTALL_DIR="/opt/ange-chrome"
HTTP_BIND=""
HTTP_BIND_EXPLICIT=0
HTTPS_BIND=""
HTTPS_BIND_EXPLICIT=0
HTTP_HOST="127.0.0.1"
HTTP_HOST_EXPLICIT=0
HTTPS_HOST="0.0.0.0"
HTTPS_HOST_EXPLICIT=0
HTTP_PORT=""
HTTP_PORT_EXPLICIT=0
HTTPS_PORT=""
HTTPS_PORT_EXPLICIT=0
TLS_HOSTS=""
TLS_HOSTS_EXPLICIT=0
PUBLIC_URL=""
PUBLIC_URL_EXPLICIT=0
GATEWAY_IMAGE="ghcr.io/liandu2024/ange-chrome:latest"
IMAGE_EXPLICIT=0
LOCAL_BUILD=0
USE_CHROMIUM=0
STANDALONE_PASSWORD=""
FORCE_ENV=0

UPGRADE_RAW_URL="https://raw.githubusercontent.com/liandu2024/AnGe-Chrome/main/scripts/upgrade.sh"

# Safely detect repository context only when executed from an actual on-disk file inside a full checkout.
# When piped via `curl ... | bash` or `cat install.sh | bash -s --`, BASH_SOURCE[0] is empty -> IN_REPO=0.
SCRIPT_DIR=""
REPO_ROOT=""
IN_REPO=0
if [[ -n "${BASH_SOURCE[0]:-}" && -f "${BASH_SOURCE[0]}" ]]; then
  SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
  CANDIDATE_ROOT="$(cd "${SCRIPT_DIR}/.." 2>/dev/null && pwd || true)"
  if [[ -n "$CANDIDATE_ROOT" && -f "${CANDIDATE_ROOT}/deploy/docker-compose.yml" ]]; then
    IN_REPO=1
    REPO_ROOT="$CANDIDATE_ROOT"
  fi
fi

usage() {
  cat <<'USAGE'
Usage: ./scripts/install.sh [options]
   or: curl -fsSL https://raw.githubusercontent.com/liandu2024/AnGe-Chrome/main/scripts/install.sh | sudo bash -s -- [options]

Options:
  --dir <path>                    Target install root directory (default: /opt/ange-chrome)
  --http-bind <host:port>         Full host HTTP bind address and port (e.g. 0.0.0.0:8088, 127.0.0.1:8090, [::]:8088)
  --https-bind <host:port>        Full host HTTPS bind address and port (e.g. 0.0.0.0:8443, 127.0.0.1:8443)
  --http-host <ip>                Host HTTP bind IP when --http-bind is not set (default: 127.0.0.1)
  --https-host <ip>               Host HTTPS bind IP when --https-bind is not set (default: 0.0.0.0)
  --http-port <port>              Host HTTP port (default: auto-detect free port starting from 8088)
  --https-port <port>             Host HTTPS port (default: auto-detect free port starting from 8443)
  --tls-hosts <csv>               Additional self-signed TLS SAN hosts/IPs (comma-separated, e.g. 192.168.1.20,chrome.local)
  --public-url <url>              External reverse-proxy HTTPS root URL (written to ANGE_CHROME_PUBLIC_URL)
  --image <image>                 Gateway image (default: ghcr.io/liandu2024/ange-chrome:latest)
  --build                         Build gateway image locally from Dockerfile (requires cloned source repository)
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
  if [[ ! "$p" =~ ^[1-9][0-9]{0,4}$ ]] || (( p > 65535 )); then
    log_err "Invalid TCP port: ${p} (must be 1..65535)"
    exit 1
  fi
}

normalize_host_for_bind() {
  local raw_host="$1"
  local flag_name="$2"
  if [[ -z "$raw_host" || "$raw_host" =~ [[:space:]] || "$raw_host" == "[]" ]]; then
    log_err "Invalid host for ${flag_name}: '${raw_host}' (must be non-empty without whitespace)"
    exit 1
  fi
  if [[ "$raw_host" == *:* && "$raw_host" != \[*\] ]]; then
    printf '[%s]' "$raw_host"
    return 0
  fi
  printf '%s' "$raw_host"
}

validate_bind_addr() {
  local raw="$1"
  local flag_name="$2"
  if [[ "$raw" != *:* ]]; then
    log_err "Invalid ${flag_name}: '${raw}' (expected <host:port>, e.g. 0.0.0.0:8088 or [::]:8088)"
    exit 1
  fi
  local host_part="${raw%:*}"
  local port_part="${raw##*:}"
  if [[ -z "$host_part" || "$host_part" =~ [[:space:]] || "$host_part" == "[]" ]]; then
    log_err "Invalid host in ${flag_name}: '${raw}' (host before :port must not be empty)"
    exit 1
  fi
  if [[ "$host_part" == *:* && "$host_part" != \[*\] ]]; then
    log_err "Invalid IPv6 host in ${flag_name}: '${raw}' (wrap IPv6 host in brackets, e.g. [${host_part}]:${port_part})"
    exit 1
  fi
  validate_port "$port_part"
}

validate_no_newlines_or_spaces() {
  local val="$1"
  local flag_name="$2"
  if [[ "$val" =~ [[:space:]] ]]; then
    log_err "${flag_name} must not contain whitespace"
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
    --http-bind)
      [[ $# -ge 2 ]] || { log_err "--http-bind requires a <host:port> argument"; exit 1; }
      validate_bind_addr "$2" "--http-bind"
      HTTP_BIND="$2"
      HTTP_BIND_EXPLICIT=1
      shift 2
      ;;
    --https-bind)
      [[ $# -ge 2 ]] || { log_err "--https-bind requires a <host:port> argument"; exit 1; }
      validate_bind_addr "$2" "--https-bind"
      HTTPS_BIND="$2"
      HTTPS_BIND_EXPLICIT=1
      shift 2
      ;;
    --http-host)
      [[ $# -ge 2 ]] || { log_err "--http-host requires an IP or host argument"; exit 1; }
      HTTP_HOST="$(normalize_host_for_bind "$2" "--http-host")"
      HTTP_HOST_EXPLICIT=1
      shift 2
      ;;
    --https-host)
      [[ $# -ge 2 ]] || { log_err "--https-host requires an IP or host argument"; exit 1; }
      HTTPS_HOST="$(normalize_host_for_bind "$2" "--https-host")"
      HTTPS_HOST_EXPLICIT=1
      shift 2
      ;;
    --http-port)
      [[ $# -ge 2 ]] || { log_err "--http-port requires a port number"; exit 1; }
      validate_port "$2"
      HTTP_PORT="$2"
      HTTP_PORT_EXPLICIT=1
      shift 2
      ;;
    --https-port)
      [[ $# -ge 2 ]] || { log_err "--https-port requires a port number"; exit 1; }
      validate_port "$2"
      HTTPS_PORT="$2"
      HTTPS_PORT_EXPLICIT=1
      shift 2
      ;;
    --tls-hosts)
      [[ $# -ge 2 ]] || { log_err "--tls-hosts requires a comma-separated host/IP list"; exit 1; }
      validate_no_newlines_or_spaces "$2" "--tls-hosts"
      TLS_HOSTS="$2"
      TLS_HOSTS_EXPLICIT=1
      shift 2
      ;;
    --public-url)
      [[ $# -ge 2 ]] || { log_err "--public-url requires a URL argument"; exit 1; }
      validate_no_newlines_or_spaces "$2" "--public-url"
      PUBLIC_URL="$2"
      PUBLIC_URL_EXPLICIT=1
      shift 2
      ;;
    --image)
      [[ $# -ge 2 ]] || { log_err "--image requires an image reference"; exit 1; }
      [[ -n "$2" ]] || { log_err "--image requires an image reference"; exit 1; }
      validate_no_newlines_or_spaces "$2" "--image"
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
  if ! docker info >/dev/null 2>&1 < /dev/null; then
    log_err "Cannot connect to Docker daemon (check service status or run with sudo)."
    exit 1
  fi
  if ! docker compose version >/dev/null 2>&1 < /dev/null; then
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
  local tmp
  if grep -Eq "^${key}=" "$file" 2>/dev/null; then
    tmp="$(mktemp "${file}.tmp.XXXXXXXX")"
    # awk -v expands backslash escapes; keep the supplied line literal.
    ANGE_ENV_LINE="$raw_line" awk -v k="${key}=" '
      index($0, k) == 1 { print ENVIRON["ANGE_ENV_LINE"]; next }
      { print }
    ' "$file" > "$tmp"
    mv "$tmp" "$file"
  else
    printf '\n%s\n' "$raw_line" >> "$file"
  fi
  chmod 600 "$file"
}

# On Linux, grant the gateway UID access without making state or managed
# policies writable by every local account. Docker Desktop maps host ownership.
prepare_gateway_access() {
  local mode="$1" dir acl="r-x"
  if [[ "$mode" == 700 ]]; then acl="---"; fi
  shift
  for dir in "$@"; do
    if [[ -L "$dir" ]]; then
      log_err "Refusing a symlink for a gateway data directory: $dir"
      exit 1
    fi
    mkdir -p "$dir"
    if chown 65534:65534 "$dir" 2>/dev/null; then
      chmod "$mode" "$dir"
    elif [[ "$(uname -s)" == "Darwin" ]]; then
      chmod "$mode" "$dir"
    elif [[ "$(stat -c '%u:%a' "$dir" 2>/dev/null || true)" == "65534:$mode" ]]; then
      continue
    elif command -v setfacl >/dev/null 2>&1 && setfacl -m "u:65534:rwx,g::${acl},o::${acl}" "$dir"; then
      continue
    else
      log_err "Cannot grant UID 65534 access to $dir. Install the ACL tools or run the installer with sudo."
      exit 1
    fi
  done
}

prepare_gateway_data_dir() {
  prepare_gateway_access 700 "$1"
}

prepare_chrome_policy_dir() {
  local policy_dir="$1"
  prepare_gateway_access 755 "$policy_dir"
  chmod 644 "${policy_dir}"/*.json 2>/dev/null || true
  chown 65534:65534 "${policy_dir}"/*.json 2>/dev/null || true
}

prepare_fonts_dir() {
  local fonts_dir="$1"
  prepare_gateway_access 755 "$fonts_dir" "${fonts_dir}/builtin" "${fonts_dir}/custom"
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
  if (( IN_REPO == 1 )) && [[ -f "${REPO_ROOT}/deploy/docker-compose.yml" ]]; then
    if [[ "$(cd "$(dirname "${REPO_ROOT}/deploy/docker-compose.yml")" && pwd)/docker-compose.yml" != "$(cd "$(dirname "$target_compose")" && pwd)/docker-compose.yml" ]]; then
      cp "${REPO_ROOT}/deploy/docker-compose.yml" "$target_compose"
    fi
    return 0
  fi

  cat > "$target_compose" <<'COMPOSE_EOF'
services:
  # 1. 最小权限 Docker Socket Proxy（纯 Go 零依赖、network_mode: none + 私有 tmpfs Unix Socket 隔离）
  #    仅放行网关自检、受控用户浏览器容器 ange-chrome-u-*（及兼容旧单容器）的生命周期接口，
  #    以及云端 Chrome 镜像查询/拉取/按 sha256(force=false) 清理未引用旧镜像的极窄接口；
  #    严禁放行 exec、volumes、networks 或 force=true 镜像删除等其他接口。
  socket-proxy:
    image: ghcr.io/wollomatic/socket-proxy:1
    container_name: ange-chrome-socket-proxy
    restart: unless-stopped
    network_mode: "none"
    read_only: true
    # 65534 为 nobody UID；GID 需匹配宿主机 /var/run/docker.sock 所属 docker 组 GID（Linux 可用 stat -c '%g' /var/run/docker.sock 查询）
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

  # 2. AnGe-Chrome 极薄纯 Go 网关（内建 /admin 管理控制台与多应用/多用户按需动态容器池，常驻 < 25MB）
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
      # HTTP 端口供外部 Nginx / Caddy / Cloudflare Tunnel 反代终结 HTTPS，或同机/内网服务端调用开放 API
      - "${GATEWAY_BIND:-127.0.0.1:8088}:8080"
      # 内置自签 HTTPS 端口供局域网/IP 直连（满足 Selkies WebCodecs/剪贴板/音频的 HTTPS 安全上下文要求，含 /admin）
      - "${GATEWAY_TLS_BIND:-0.0.0.0:8443}:8443"
    volumes:
      # Linux connect(2) 连接 Unix Domain Socket 需写权限，不可加 :ro（tmpfs 自身已限制 64KB + noexec/nosuid/nodev）
      - socket-proxy-run:/var/run/docker-proxy
      # 网关专属持久化卷（存放 0600 权限的 seal.key 与 state.json，宿主机需 chown 65534:65534 ./data/gateway && chmod 700 ./data/gateway）
      - ./data/gateway:/data
      # Chrome 官方托管策略共享卷（gateway 原子写入 0644 JSON，各用户 browser 容器只读挂载并由 Chrome inotify 实时热加载）
      - ./data/chrome-policy:/chrome-policy
      # 共享字体目录（builtin 开源内置字体 + custom 后台上传自备版权字体，各用户 browser 容器只读挂载到 /usr/local/share/fonts/ange）
      - ./data/fonts:/fonts
      # 只读挂载 init 脚本目录，供网关自动推导宿主机 <deployDir>/init 绝对路径（无需手工填写宿主机路径）
      - ./init:/init-scripts:ro
      # 只读挂载各用户工作区及单容器配置目录，供网关 /shell/api/cursor-map 读取容器自动生成的 .ange-cursor-map.json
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
      - ANGE_CHROME_DEFAULT_UI_MODE=${ANGE_CHROME_DEFAULT_UI_MODE:-immersive}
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
      - ANGE_CHROME_PROBE_MAX_CONCURRENCY=${ANGE_CHROME_PROBE_MAX_CONCURRENCY:-2}
      - ANGE_CHROME_TRUST_PROXY=${ANGE_CHROME_TRUST_PROXY:-true}
      - ANGE_CHROME_INSECURE_COOKIE=${ANGE_CHROME_INSECURE_COOKIE:-false}
      - ANGE_CHROME_API_SECRET=${ANGE_CHROME_API_SECRET:-}
      - ANGE_CHROME_SESSION_SECRET=${ANGE_CHROME_SESSION_SECRET:-}
      - ANGE_CHROME_STANDALONE_PASSWORD_HASH=${ANGE_CHROME_STANDALONE_PASSWORD_HASH:-}
      # 动态容器池浏览器模板参数透传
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

  # 3. 旧单容器兼容模式（默认不随 docker compose up -d 拉起；仅当显式设置 ANGE_CHROME_POOL_ENABLED=false
  #    并指定 --profile legacy-single 时启用）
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
      - ANGE_FONT_LATIN_FALLBACK=${ANGE_FONT_LATIN_FALLBACK:-}
      - ANGE_FONT_MONO_FALLBACK=${ANGE_FONT_MONO_FALLBACK:-}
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
  # 自定义桥接网络供 gateway 与各动态用户容器 ange-chrome-u-* 按容器名互通；
  # 严禁设置 internal: true（云浏览器需访问公网与局域网目标站点），且浏览器容器不配置宿主机 ports 映射。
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

sync_upgrade_helper() {
  local target_upgrade="${INSTALL_DIR%/}/scripts/upgrade.sh"
  if (( IN_REPO == 1 )) && [[ -f "${REPO_ROOT}/scripts/upgrade.sh" ]]; then
    chmod 755 "${REPO_ROOT}/scripts/upgrade.sh"
    mkdir -p "${INSTALL_DIR%/}/scripts"
    if [[ "$(cd "$(dirname "${REPO_ROOT}/scripts/upgrade.sh")" && pwd)/upgrade.sh" != "$(cd "${INSTALL_DIR%/}/scripts" && pwd)/upgrade.sh" ]]; then
      cp "${REPO_ROOT}/scripts/upgrade.sh" "$target_upgrade"
    fi
    chmod 755 "$target_upgrade"
    return 0
  fi

  if (( IN_REPO == 0 )) && [[ "${ANGE_CHROME_SKIP_REMOTE_FETCH:-0}" != "1" ]] && [[ ! -f "$target_upgrade" ]]; then
    mkdir -p "${INSTALL_DIR%/}/scripts"
    local tmp_upg
    tmp_upg="$(mktemp "${target_upgrade}.tmp.XXXXXXXX")"
    local fetched=0
    if command -v curl >/dev/null 2>&1; then
      if curl -fsSL --connect-timeout 8 --max-time 20 "$UPGRADE_RAW_URL" -o "$tmp_upg" < /dev/null 2>/dev/null; then
        fetched=1
      fi
    elif command -v wget >/dev/null 2>&1; then
      if wget -qO "$tmp_upg" --timeout=15 "$UPGRADE_RAW_URL" < /dev/null 2>/dev/null; then
        fetched=1
      fi
    fi
    if (( fetched == 1 )) && [[ -s "$tmp_upg" ]] && grep -Fq "AnGe-Chrome" "$tmp_upg" 2>/dev/null; then
      mv "$tmp_upg" "$target_upgrade"
      chmod 755 "$target_upgrade"
      log_info "Downloaded host upgrade helper to ${target_upgrade}."
    else
      rm -f "$tmp_upg"
      log_warn "Could not fetch optional host upgrade helper (${UPGRADE_RAW_URL}); continuing installation."
    fi
  fi
}

check_docker

if (( LOCAL_BUILD == 1 )); then
  if (( IN_REPO == 0 )) || [[ -z "$REPO_ROOT" || ! -f "${REPO_ROOT}/Dockerfile" ]]; then
    log_err "--build requires a cloned AnGe-Chrome source repository containing Dockerfile (run 'git clone' first, or omit --build to pull the official GHCR image)."
    exit 1
  fi
  if (( IMAGE_EXPLICIT == 0 )); then
    GATEWAY_IMAGE="ange-chrome:local"
  fi
  log_info "Building gateway image locally (${GATEWAY_IMAGE})..."
  docker build -t "${GATEWAY_IMAGE}" "${REPO_ROOT}" < /dev/null
fi

DEPLOY_DIR="${INSTALL_DIR%/}/deploy"
mkdir -p "${DEPLOY_DIR}/init" "${DEPLOY_DIR}/data/browser-config" "${DEPLOY_DIR}/data/users"
prepare_gateway_data_dir "${DEPLOY_DIR}/data/gateway"
prepare_chrome_policy_dir "${DEPLOY_DIR}/data/chrome-policy"
prepare_fonts_dir "${DEPLOY_DIR}/data/fonts"

if (( IN_REPO == 1 )); then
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
  if [[ -f "${REPO_ROOT}/deploy/scripts/download-fonts.sh" ]]; then
    chmod 755 "${REPO_ROOT}/deploy/scripts/download-fonts.sh"
    mkdir -p "${DEPLOY_DIR}/scripts"
    if [[ "$(cd "$(dirname "${REPO_ROOT}/deploy/scripts/download-fonts.sh")" && pwd)/download-fonts.sh" != "$(cd "${DEPLOY_DIR}/scripts" && pwd)/download-fonts.sh" ]]; then
      cp "${REPO_ROOT}/deploy/scripts/download-fonts.sh" "${DEPLOY_DIR}/scripts/download-fonts.sh"
    fi
    chmod 755 "${DEPLOY_DIR}/scripts/download-fonts.sh"
  fi
fi

prepare_init_script "${DEPLOY_DIR}/init/10-clean-chrome-locks.sh"
prepare_compose_file "${DEPLOY_DIR}/docker-compose.yml"
sync_upgrade_helper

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
if [[ -L "$ENV_FILE" ]]; then
  log_err "Refusing a symlink for $ENV_FILE"
  exit 1
fi
if [[ -f "$ENV_FILE" && "$FORCE_ENV" -eq 0 ]]; then
  log_info "Preserving existing ${ENV_FILE} (pass --force-env to regenerate secrets)."
  chmod 600 "$ENV_FILE"
  if (( IMAGE_EXPLICIT == 1 || LOCAL_BUILD == 1 )); then
    upsert_env_kv "$ENV_FILE" "GATEWAY_IMAGE" "GATEWAY_IMAGE=${GATEWAY_IMAGE}"
  fi
  if (( USE_CHROMIUM == 1 )); then
    upsert_env_kv "$ENV_FILE" "BROWSER_IMAGE" "BROWSER_IMAGE=${BROWSER_IMG}"
  fi

  if (( HTTP_BIND_EXPLICIT == 1 )); then
    upsert_env_kv "$ENV_FILE" "GATEWAY_BIND" "GATEWAY_BIND=${HTTP_BIND}"
  elif (( HTTP_HOST_EXPLICIT == 1 || HTTP_PORT_EXPLICIT == 1 )); then
    cur_http_bind="$(grep -E '^GATEWAY_BIND=' "$ENV_FILE" | tail -n1 | cut -d= -f2- || true)"
    [[ -n "$cur_http_bind" && "$cur_http_bind" == *:* ]] || cur_http_bind="127.0.0.1:8088"
    next_http_host="${cur_http_bind%:*}"
    next_http_port="${cur_http_bind##*:}"
    if (( HTTP_HOST_EXPLICIT == 1 )); then
      next_http_host="$HTTP_HOST"
    fi
    if (( HTTP_PORT_EXPLICIT == 1 )); then
      next_http_port="$HTTP_PORT"
    fi
    upsert_env_kv "$ENV_FILE" "GATEWAY_BIND" "GATEWAY_BIND=${next_http_host}:${next_http_port}"
  fi

  if (( HTTPS_BIND_EXPLICIT == 1 )); then
    upsert_env_kv "$ENV_FILE" "GATEWAY_TLS_BIND" "GATEWAY_TLS_BIND=${HTTPS_BIND}"
  elif (( HTTPS_HOST_EXPLICIT == 1 || HTTPS_PORT_EXPLICIT == 1 )); then
    cur_https_bind="$(grep -E '^GATEWAY_TLS_BIND=' "$ENV_FILE" | tail -n1 | cut -d= -f2- || true)"
    [[ -n "$cur_https_bind" && "$cur_https_bind" == *:* ]] || cur_https_bind="0.0.0.0:8443"
    next_https_host="${cur_https_bind%:*}"
    next_https_port="${cur_https_bind##*:}"
    if (( HTTPS_HOST_EXPLICIT == 1 )); then
      next_https_host="$HTTPS_HOST"
    fi
    if (( HTTPS_PORT_EXPLICIT == 1 )); then
      next_https_port="$HTTPS_PORT"
    fi
    upsert_env_kv "$ENV_FILE" "GATEWAY_TLS_BIND" "GATEWAY_TLS_BIND=${next_https_host}:${next_https_port}"
  fi

  if (( TLS_HOSTS_EXPLICIT == 1 )); then
    upsert_env_kv "$ENV_FILE" "ANGE_CHROME_TLS_HOSTS" "ANGE_CHROME_TLS_HOSTS=${TLS_HOSTS}"
  fi
  if (( PUBLIC_URL_EXPLICIT == 1 )); then
    upsert_env_kv "$ENV_FILE" "ANGE_CHROME_PUBLIC_URL" "ANGE_CHROME_PUBLIC_URL=${PUBLIC_URL}"
  fi
  if [[ -n "$STANDALONE_HASH" ]]; then
    upsert_env_kv "$ENV_FILE" "ANGE_CHROME_STANDALONE_PASSWORD_HASH" "ANGE_CHROME_STANDALONE_PASSWORD_HASH='${STANDALONE_HASH}'"
  fi
else
  if (( HTTP_BIND_EXPLICIT == 1 )); then
    EFFECTIVE_HTTP_BIND="$HTTP_BIND"
    EFFECTIVE_HTTP_PORT="${HTTP_BIND##*:}"
  else
    if [[ -z "$HTTP_PORT" ]]; then
      # An explicit HTTPS bind wins over an auto-selected HTTP port.
      reserved_https_port="${HTTPS_PORT:-0}"
      if (( HTTPS_BIND_EXPLICIT == 1 )); then
        reserved_https_port="${HTTPS_BIND##*:}"
      fi
      HTTP_PORT="$(find_free_port 8088 "$reserved_https_port")"
    fi
    EFFECTIVE_HTTP_PORT="$HTTP_PORT"
    EFFECTIVE_HTTP_BIND="${HTTP_HOST}:${EFFECTIVE_HTTP_PORT}"
  fi

  if (( HTTPS_BIND_EXPLICIT == 1 )); then
    EFFECTIVE_HTTPS_BIND="$HTTPS_BIND"
    EFFECTIVE_HTTPS_PORT="${HTTPS_BIND##*:}"
  else
    if [[ -z "$HTTPS_PORT" ]]; then
      HTTPS_PORT="$(find_free_port 8443 "$EFFECTIVE_HTTP_PORT")"
    fi
    EFFECTIVE_HTTPS_PORT="$HTTPS_PORT"
    EFFECTIVE_HTTPS_BIND="${HTTPS_HOST}:${EFFECTIVE_HTTPS_PORT}"
  fi

  DOCKER_GID="$(detect_docker_gid)"
  if (( TLS_HOSTS_EXPLICIT == 1 )); then
    EFFECTIVE_TLS_HOSTS="$TLS_HOSTS"
  else
    EFFECTIVE_TLS_HOSTS="$(detect_lan_ip)"
  fi
  EFFECTIVE_PUBLIC_URL="$PUBLIC_URL"
  SESSION_SECRET="$(gen_random_36b_secret "ags_")"
  UPSTREAM_PASS="$(gen_random_36b_secret "")"

  STANDALONE_LINE="ANGE_CHROME_STANDALONE_PASSWORD_HASH="
  if [[ -n "$STANDALONE_HASH" ]]; then
    STANDALONE_LINE="ANGE_CHROME_STANDALONE_PASSWORD_HASH='${STANDALONE_HASH}'"
  fi

  umask 077
  new_env="$(mktemp "${ENV_FILE}.tmp.XXXXXXXX")"
  cat > "$new_env" <<ENV_EOF
# Generated by scripts/install.sh on $(date -u +"%Y-%m-%dT%H:%M:%SZ")
# ANGE_CHROME_API_SECRET is intentionally left blank: sign in to /admin to issue named API keys.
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
GATEWAY_BIND=${EFFECTIVE_HTTP_BIND}
GATEWAY_TLS_BIND=${EFFECTIVE_HTTPS_BIND}
ANGE_CHROME_TLS_LISTEN=:8443
ANGE_CHROME_TLS_HOSTS=${EFFECTIVE_TLS_HOSTS}
ANGE_CHROME_PUBLIC_URL=${EFFECTIVE_PUBLIC_URL}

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
SELKIES_JPEG_QUALITY=90,1-100
SELKIES_PAINT_OVER_JPEG_QUALITY=98,1-100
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
ANGE_CHROME_PROBE_MAX_CONCURRENCY=2
ANGE_CHROME_TRUST_PROXY=true
ANGE_CHROME_INSECURE_COOKIE=false

${STANDALONE_LINE}

TZ=Asia/Shanghai
PUID=1000
PGID=1000
ENV_EOF
  chmod 600 "$new_env"
  mv "$new_env" "$ENV_FILE"
  log_info "Generated ${ENV_FILE} (mode 0600, HTTP=${EFFECTIVE_HTTP_BIND}, HTTPS=${EFFECTIVE_HTTPS_BIND}, DOCKER_GID=${DOCKER_GID})."
fi

log_info "Starting AnGe-Chrome stack in ${DEPLOY_DIR}..."
(
  cd "${DEPLOY_DIR}"
  # Pool mode creates containers through the Engine API, which needs a local image.
  docker compose --profile legacy-single pull --policy missing browser < /dev/null
  docker compose up -d < /dev/null
)

FINAL_HTTP="$(grep -E '^GATEWAY_BIND=' "$ENV_FILE" | tail -n1 | cut -d= -f2- || printf '127.0.0.1:8088')"
FINAL_HTTP_HOST="${FINAL_HTTP%:*}"
FINAL_HTTP_PORT="${FINAL_HTTP##*:}"
FINAL_HTTPS="$(grep -E '^GATEWAY_TLS_BIND=' "$ENV_FILE" | tail -n1 | cut -d= -f2- || printf '0.0.0.0:8443')"
FINAL_HTTPS_HOST="${FINAL_HTTPS%:*}"
FINAL_HTTPS_PORT="${FINAL_HTTPS##*:}"
FINAL_TLS_HOST="$(grep -E '^ANGE_CHROME_TLS_HOSTS=' "$ENV_FILE" | tail -n1 | cut -d= -f2- | cut -d, -f1 || true)"
DISPLAY_HOST="${FINAL_TLS_HOST:-127.0.0.1}"
ADMIN_HOST="$DISPLAY_HOST"
if [[ -n "$FINAL_HTTPS_HOST" && "$FINAL_HTTPS_HOST" != "0.0.0.0" && "$FINAL_HTTPS_HOST" != "[::]" ]]; then
  ADMIN_HOST="$FINAL_HTTPS_HOST"
fi
HTTP_SCHEME="http"
HTTPS_SCHEME="https"

log_info "AnGe-Chrome v0.4.7 deployment complete!"
printf '  - Deploy directory : %s\n' "${DEPLOY_DIR}"
printf '  - Gateway Data Dir : %s/data/gateway\n' "${DEPLOY_DIR}"
printf '  - Fonts Dir        : %s/data/fonts\n' "${DEPLOY_DIR}"
printf '  - Config (.env)    : %s (mode 0600)\n' "${ENV_FILE}"
printf '  - Admin Console    : %s://%s:%s/admin\n' "${HTTPS_SCHEME}" "${ADMIN_HOST}" "${FINAL_HTTPS_PORT}"
if [[ "$FINAL_HTTP_HOST" == "0.0.0.0" || "$FINAL_HTTP_HOST" == "[::]" ]]; then
  printf '  - Open API         : %s://%s:%s/api/v1/health (bound to %s)\n' "${HTTP_SCHEME}" "${DISPLAY_HOST}" "${FINAL_HTTP_PORT}" "${FINAL_HTTP}"
else
  printf '  - Open API         : %s://%s/api/v1/health\n' "${HTTP_SCHEME}" "${FINAL_HTTP}"
fi
