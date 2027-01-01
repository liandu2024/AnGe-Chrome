#!/usr/bin/env bash
# ==============================================================================
# AnGe-Chrome 宿主机一键升级与定时自动更新脚本 (Linux / NAS / Docker Host)
# ==============================================================================
# - 同步更新 deploy/docker-compose.yml (自动备份 .bak)、gateway 与 socket-proxy 镜像；
# - 完整保留 deploy/.env 与 deploy/data/* (工作区登录态、密钥、字体与审计)；
# - 内嵌于新版 gateway 的 init 脚本在网关启动后自动原子同步至 /data/init/；
# - 支持优先注册 systemd timer、无 systemd 时自动回退 /etc/cron.d/ange-chrome-upgrade。
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]:-$0}")" && pwd)"
DEFAULT_DIR="$(cd "${SCRIPT_DIR}/.." 2>/dev/null && pwd || printf '/opt/ange-chrome')"
if [[ ! -d "${DEFAULT_DIR}/deploy" && -d "/opt/ange-chrome/deploy" ]]; then
  DEFAULT_DIR="/opt/ange-chrome"
fi

INSTALL_DIR="${DEFAULT_DIR}"
IF_CHANGED=0
SKIP_COMPOSE_SYNC=0
QUIET=0
ACTION="upgrade"

AUTO_FREQ="weekly"
AUTO_WEEKDAY="0"
AUTO_TIME="04:00"

PROTO="https"
RAW_GH_HOST="raw.githubusercontent.com"
GH_REPO="liandu2024/AnGe-Chrome"
GH_BRANCH="main"

SYSTEMD_UNIT_NAME="ange-chrome-upgrade"
SYSTEMD_SERVICE="/etc/systemd/system/${SYSTEMD_UNIT_NAME}.service"
SYSTEMD_TIMER="/etc/systemd/system/${SYSTEMD_UNIT_NAME}.timer"
CRON_FILE="/etc/cron.d/${SYSTEMD_UNIT_NAME}"

usage() {
  cat <<'USAGE'
Usage: ./scripts/upgrade.sh [options]

Upgrade Options:
  --dir <path>                    Target AnGe-Chrome root directory (default: auto-detect or /opt/ange-chrome)
  --if-changed                    Skip services already running the desired images when compose is unchanged
  --skip-compose-sync             Keep current deploy/docker-compose.yml without syncing upstream template
  --quiet                         Suppress non-essential info output (used by scheduled jobs)

Scheduled Host Auto-Update Options (requires root/sudo):
  --enable-auto-update            Install & enable scheduled host upgrade (systemd timer preferred, cron fallback)
  --daily                         Run scheduled upgrade every day (with --enable-auto-update)
  --weekly                        Run scheduled upgrade once a week (default, with --enable-auto-update)
  --weekday <0..6>                Day of week for --weekly: 0=Sun .. 6=Sat (default: 0)
  --time <HH:MM>                  24h local schedule time (default: 04:00)
  --disable-auto-update           Disable & remove scheduled systemd timer / cron job
  --status                        Show current gateway/socket-proxy versions and auto-update schedule status
  -h, --help                      Show this help message
USAGE
}

log_info() {
  if (( QUIET == 0 )); then
    printf '\033[1;34m[ange-chrome upgrade]\033[0m %s\n' "$*"
  fi
}

log_warn() {
  printf '\033[1;33m[ange-chrome WARN]\033[0m %s\n' "$*" >&2
}

log_err() {
  printf '\033[1;31m[ange-chrome ERROR]\033[0m %s\n' "$*" >&2
}

validate_weekday() {
  local d="$1"
  if [[ ! "$d" =~ ^[0-6]$ ]]; then
    log_err "Invalid --weekday '${d}' (must be 0..6, where 0=Sunday)"
    exit 1
  fi
}

validate_time() {
  local t="$1"
  if [[ ! "$t" =~ ^([01][0-9]|2[0-3]):([0-5][0-9])$ ]]; then
    log_err "Invalid --time '${t}' (must be HH:MM in 24-hour format, e.g. 04:00)"
    exit 1
  fi
}

while [[ $# -gt 0 ]]; do
  case "$1" in
    --dir)
      [[ $# -ge 2 ]] || { log_err "--dir requires a path argument"; exit 1; }
      INSTALL_DIR="$2"
      shift 2
      ;;
    --if-changed)
      IF_CHANGED=1
      shift
      ;;
    --skip-compose-sync)
      SKIP_COMPOSE_SYNC=1
      shift
      ;;
    --quiet|-q)
      QUIET=1
      shift
      ;;
    --enable-auto-update)
      ACTION="enable-auto"
      shift
      ;;
    --disable-auto-update)
      ACTION="disable-auto"
      shift
      ;;
    --status)
      ACTION="status"
      shift
      ;;
    --daily)
      AUTO_FREQ="daily"
      shift
      ;;
    --weekly)
      AUTO_FREQ="weekly"
      shift
      ;;
    --weekday)
      [[ $# -ge 2 ]] || { log_err "--weekday requires 0..6"; exit 1; }
      validate_weekday "$2"
      AUTO_WEEKDAY="$2"
      shift 2
      ;;
    --time)
      [[ $# -ge 2 ]] || { log_err "--time requires HH:MM"; exit 1; }
      validate_time "$2"
      AUTO_TIME="$2"
      shift 2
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

INSTALL_DIR="$(cd "${INSTALL_DIR}" 2>/dev/null && pwd || printf '%s' "${INSTALL_DIR%/}")"
DEPLOY_DIR="${INSTALL_DIR}/deploy"
COMPOSE_FILE="${DEPLOY_DIR}/docker-compose.yml"
COMPOSE_PENDING="${DEPLOY_DIR}/.ange-compose-pending"
ENV_FILE="${DEPLOY_DIR}/.env"
UPGRADE_SCRIPT_TARGET="${INSTALL_DIR}/scripts/upgrade.sh"

has_systemd() {
  command -v systemctl >/dev/null 2>&1 && [[ -d /run/systemd/system ]]
}

require_root_for_schedule() {
  if [[ "${EUID:-$(id -u)}" -ne 0 ]]; then
    log_err "Managing host auto-update schedules requires root privileges (re-run with sudo)."
    exit 1
  fi
}

weekday_to_systemd() {
  case "$1" in
    0) printf 'Sun' ;;
    1) printf 'Mon' ;;
    2) printf 'Tue' ;;
    3) printf 'Wed' ;;
    4) printf 'Thu' ;;
    5) printf 'Fri' ;;
    6) printf 'Sat' ;;
    *) printf 'Sun' ;;
  esac
}

ensure_installed_upgrade_script() {
  local self_path
  self_path="$(cd "$(dirname "${BASH_SOURCE[0]:-$0}")" && pwd)/$(basename "${BASH_SOURCE[0]:-$0}")"
  mkdir -p "${INSTALL_DIR}/scripts"
  if [[ "$self_path" != "$UPGRADE_SCRIPT_TARGET" ]]; then
    cp "$self_path" "$UPGRADE_SCRIPT_TARGET"
  fi
  chmod 755 "$UPGRADE_SCRIPT_TARGET"
}

do_enable_auto_update() {
  require_root_for_schedule
  if [[ ! -f "$COMPOSE_FILE" ]]; then
    log_err "Compose file not found at ${COMPOSE_FILE}. Check --dir <path>."
    exit 1
  fi
  ensure_installed_upgrade_script

  local hh="${AUTO_TIME%:*}"
  local mm="${AUTO_TIME#*:}"

  if has_systemd; then
    local on_cal="*-*-* ${hh}:${mm}:00"
    if [[ "$AUTO_FREQ" == "weekly" ]]; then
      local dow_name
      dow_name="$(weekday_to_systemd "$AUTO_WEEKDAY")"
      on_cal="${dow_name} *-*-* ${hh}:${mm}:00"
    fi

    cat > "$SYSTEMD_SERVICE" <<SERVICE_EOF
[Unit]
Description=AnGe-Chrome Gateway & Socket-Proxy Smooth Auto-Upgrade
After=network-online.target docker.service
Wants=network-online.target

[Service]
Type=oneshot
WorkingDirectory=${INSTALL_DIR}
ExecStart=${UPGRADE_SCRIPT_TARGET} --dir ${INSTALL_DIR} --if-changed --quiet
SERVICE_EOF
    chmod 644 "$SYSTEMD_SERVICE"

    cat > "$SYSTEMD_TIMER" <<TIMER_EOF
[Unit]
Description=Scheduled AnGe-Chrome Gateway Auto-Upgrade (${on_cal})

[Timer]
OnCalendar=${on_cal}
Persistent=true
RandomizedDelaySec=120

[Install]
WantedBy=timers.target
TIMER_EOF
    chmod 644 "$SYSTEMD_TIMER"

    rm -f "$CRON_FILE"
    systemctl daemon-reload
    systemctl enable --now "${SYSTEMD_UNIT_NAME}.timer"
    log_info "Enabled systemd auto-update timer (${SYSTEMD_TIMER}): ${on_cal}"
  else
    local cron_h=$((10#${hh}))
    local cron_m=$((10#${mm}))
    local cron_dow="*"
    if [[ "$AUTO_FREQ" == "weekly" ]]; then
      cron_dow="${AUTO_WEEKDAY}"
    fi

    cat > "$CRON_FILE" <<CRON_EOF
# Managed by AnGe-Chrome scripts/upgrade.sh
SHELL=/bin/bash
PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin
${cron_m} ${cron_h} * * ${cron_dow} root "${UPGRADE_SCRIPT_TARGET}" --dir "${INSTALL_DIR}" --if-changed --quiet >> /var/log/ange-chrome-upgrade.log 2>&1
CRON_EOF
    chmod 644 "$CRON_FILE"
    log_info "Enabled cron auto-update schedule (${CRON_FILE}): ${cron_m} ${cron_h} * * ${cron_dow}"
  fi
}

do_disable_auto_update() {
  require_root_for_schedule
  local removed=0
  if has_systemd; then
    if [[ -f "$SYSTEMD_TIMER" || -f "$SYSTEMD_SERVICE" ]]; then
      systemctl disable --now "${SYSTEMD_UNIT_NAME}.timer" >/dev/null 2>&1 || true
      rm -f "$SYSTEMD_TIMER" "$SYSTEMD_SERVICE"
      systemctl daemon-reload >/dev/null 2>&1 || true
      removed=1
    fi
  else
    if [[ -f "$SYSTEMD_TIMER" || -f "$SYSTEMD_SERVICE" ]]; then
      rm -f "$SYSTEMD_TIMER" "$SYSTEMD_SERVICE"
      removed=1
    fi
  fi
  if [[ -f "$CRON_FILE" ]]; then
    rm -f "$CRON_FILE"
    removed=1
  fi
  if (( removed == 1 )); then
    log_info "Disabled and removed AnGe-Chrome host auto-update schedule."
  else
    log_info "No AnGe-Chrome host auto-update schedule was configured."
  fi
}

do_status() {
  printf 'AnGe-Chrome Host Upgrade Status\n'
  printf '  - Install root : %s\n' "${INSTALL_DIR}"
  printf '  - Compose file : %s (%s)\n' "${COMPOSE_FILE}" "$([[ -f "$COMPOSE_FILE" ]] && printf 'present' || printf 'missing')"
  printf '  - Env file     : %s (%s)\n' "${ENV_FILE}" "$([[ -f "$ENV_FILE" ]] && printf 'present' || printf 'missing')"

  if command -v docker >/dev/null 2>&1 && docker info >/dev/null 2>&1; then
    local gw_ver gw_img sp_img
    gw_img="$(docker inspect -f '{{.Config.Image}} ({{slice .Image 7 19}})' ange-chrome-gateway 2>/dev/null || printf 'not running')"
    gw_ver="$(docker exec ange-chrome-gateway /ange-chrome --version 2>/dev/null || true)"
    sp_img="$(docker inspect -f '{{.Config.Image}} ({{slice .Image 7 19}})' ange-chrome-socket-proxy 2>/dev/null || printf 'not running')"
    printf '  - Gateway      : %s%s\n' "${gw_img}" "${gw_ver:+ [${gw_ver}]}"
    printf '  - Socket-Proxy : %s\n' "${sp_img}"
  fi

  if has_systemd && systemctl is-enabled "${SYSTEMD_UNIT_NAME}.timer" >/dev/null 2>&1; then
    local cal_line
    cal_line="$(grep -E '^OnCalendar=' "$SYSTEMD_TIMER" 2>/dev/null | cut -d= -f2- || printf 'active')"
    printf '  - Auto-Update  : enabled via systemd timer (%s)\n' "${cal_line}"
  elif [[ -f "$CRON_FILE" ]]; then
    local cron_line
    cron_line="$(grep -Ev '^(#|SHELL=|PATH=|$)' "$CRON_FILE" 2>/dev/null | head -n1 || printf 'configured')"
    printf '  - Auto-Update  : enabled via cron (%s)\n' "${cron_line}"
  else
    printf '  - Auto-Update  : disabled\n'
  fi
}

check_docker() {
  if ! command -v docker >/dev/null 2>&1; then
    log_err "docker CLI not found."
    exit 1
  fi
  if ! docker info >/dev/null 2>&1; then
    log_err "Cannot connect to Docker daemon (check service status or run with sudo)."
    exit 1
  fi
  if ! docker compose version >/dev/null 2>&1; then
    log_err "docker compose v2 plugin not found."
    exit 1
  fi
}

resolve_env_value() {
  local key="$1"
  local fallback="$2"
  local val=""
  if [[ -f "$ENV_FILE" ]]; then
    val="$(grep -E "^${key}=" "$ENV_FILE" 2>/dev/null | tail -n1 | cut -d= -f2- | sed -e "s/^'//" -e "s/'$//" -e 's/^"//' -e 's/"$//' || true)"
  fi
  if [[ -z "$val" ]]; then
    val="$fallback"
  fi
  printf '%s' "$val"
}

image_id_for_ref() {
  local ref="$1"
  docker image inspect -f '{{.Id}}' "$ref" 2>/dev/null || true
}

running_image_id() {
  docker inspect -f '{{if .State.Running}}{{.Image}}{{end}}' "$1" 2>/dev/null || true
}

sync_compose_template() {
  if (( SKIP_COMPOSE_SYNC == 1 )); then
    log_info "Skipping compose template sync (--skip-compose-sync)."
    return 1
  fi

  local tmp_compose tmp_backup
  tmp_compose="$(mktemp "${COMPOSE_FILE}.new.XXXXXXXX")" || return 1
  local fetched=0

  # 1. If running inside a git repository checkout with deploy/docker-compose.yml, sync local repo copy if different.
  if [[ -d "${INSTALL_DIR}/.git" && -f "${REPO_COMPOSE_OVERRIDE:-}" ]]; then
    if cp "${REPO_COMPOSE_OVERRIDE}" "$tmp_compose"; then fetched=1; fi
  elif [[ -d "${SCRIPT_DIR}/../.git" && -f "${SCRIPT_DIR}/../deploy/docker-compose.yml" ]]; then
    local src_compose
    src_compose="$(cd "${SCRIPT_DIR}/../deploy" && pwd)/docker-compose.yml"
    if [[ "$src_compose" != "$COMPOSE_FILE" ]]; then
      if cp "$src_compose" "$tmp_compose"; then fetched=1; fi
    else
      rm -f "$tmp_compose"
      return 1
    fi
  else
    local raw_url="${PROTO}://${RAW_GH_HOST}/${GH_REPO}/${GH_BRANCH}/deploy/docker-compose.yml"
    if command -v curl >/dev/null 2>&1; then
      if curl -fsSL --connect-timeout 10 --max-time 25 "$raw_url" -o "$tmp_compose" 2>/dev/null; then
        fetched=1
      fi
    elif command -v wget >/dev/null 2>&1; then
      if wget -qO "$tmp_compose" --timeout=20 "$raw_url" 2>/dev/null; then
        fetched=1
      fi
    fi
  fi

  if (( fetched == 0 )); then
    rm -f "$tmp_compose"
    log_warn "Could not fetch upstream docker-compose.yml; continuing with existing ${COMPOSE_FILE}."
    return 1
  fi

  if ! grep -Eq '^services:' "$tmp_compose" || ! grep -Eq 'ange-chrome-gateway' "$tmp_compose"; then
    rm -f "$tmp_compose"
    log_warn "Downloaded compose file failed sanity check; keeping existing ${COMPOSE_FILE}."
    return 1
  fi

  if cmp -s "$tmp_compose" "$COMPOSE_FILE"; then
    rm -f "$tmp_compose"
    return 1
  fi

  if ! (cd "$DEPLOY_DIR" && docker compose -f "$tmp_compose" config --quiet); then
    rm -f "$tmp_compose"
    log_err "Invalid Compose template. Kept the existing ${COMPOSE_FILE}."
    exit 1
  fi

  # This function runs in an if condition. Check errors explicitly even with set -e.
  # Persist the intent before replacement. If pull, up or the process fails,
  # a retry must apply the change even if the image IDs already match.
  if ! tmp_backup="$(mktemp "${COMPOSE_FILE}.bak.XXXXXXXX")" ||
     ! cp "$COMPOSE_FILE" "$tmp_backup" ||
     ! mv "$tmp_backup" "${COMPOSE_FILE}.bak" ||
     ! chmod 644 "$tmp_compose" ||
     ! mkdir -p "$COMPOSE_PENDING" ||
     ! mv "$tmp_compose" "$COMPOSE_FILE"; then
    rm -f "$tmp_compose" "${tmp_backup:-}"
    log_err "Failed to back up or replace the Compose template"
    exit 1
  fi
  log_info "Updated ${COMPOSE_FILE} (previous version backed up to ${COMPOSE_FILE}.bak)."
  return 0
}

do_upgrade() {
  check_docker
  if [[ ! -f "$COMPOSE_FILE" ]]; then
    log_err "Compose file not found at ${COMPOSE_FILE}. Pass --dir <install_dir> or run scripts/install.sh first."
    exit 1
  fi

  # Ensure persistent data directories exist without ever overwriting .env or ./data/*
  mkdir -p "${DEPLOY_DIR}/data/gateway" "${DEPLOY_DIR}/data/chrome-policy" "${DEPLOY_DIR}/data/fonts" "${DEPLOY_DIR}/data/users" "${DEPLOY_DIR}/init"

  local compose_changed=0
  if sync_compose_template; then
    compose_changed=1
  fi

  local gw_ref sp_ref
  gw_ref="$(resolve_env_value "GATEWAY_IMAGE" "ghcr.io/liandu2024/ange-chrome:latest")"
  sp_ref="ghcr.io/wollomatic/socket-proxy:1"

  local is_local_gw=0
  if [[ "$gw_ref" == *:local || "$gw_ref" == *:dev || "$gw_ref" != */* ]]; then
    is_local_gw=1
  fi

  if (( is_local_gw == 1 )); then
    log_info "Local development gateway image detected (${gw_ref}); pulling socket-proxy only..."
    (
      cd "$DEPLOY_DIR"
      docker compose pull socket-proxy
    )
  else
    log_info "Pulling latest gateway (${gw_ref}) and socket-proxy images..."
    (
      cd "$DEPLOY_DIR"
      docker compose pull gateway socket-proxy
    )
  fi

  # A previous pull may have succeeded even though compose up failed.
  if (( IF_CHANGED == 1 && compose_changed == 0 )) && [[ ! -d "$COMPOSE_PENDING" ]]; then
    local gw_id sp_id
    gw_id="$(image_id_for_ref "$gw_ref")"
    sp_id="$(image_id_for_ref "$sp_ref")"
    if [[ -n "$gw_id" && -n "$sp_id" &&
          "$(running_image_id ange-chrome-gateway)" == "$gw_id" &&
          "$(running_image_id ange-chrome-socket-proxy)" == "$sp_id" ]]; then
      log_info "Gateway and socket-proxy are already up to date (no restart needed)."
      return 0
    fi
  fi

  log_info "Applying smooth update to socket-proxy and gateway (preserving .env, ./data/, and active browser containers)..."
  (
    cd "$DEPLOY_DIR"
    docker compose up -d socket-proxy gateway
  )
  if [[ -d "$COMPOSE_PENDING" ]]; then
    rmdir "$COMPOSE_PENDING"
  fi
  log_info "Upgrade complete! Embedded init scripts will auto-sync to /data/init on gateway startup."
}

case "$ACTION" in
  enable-auto)
    do_enable_auto_update
    ;;
  disable-auto)
    do_disable_auto_update
    ;;
  status)
    do_status
    ;;
  upgrade)
    do_upgrade
    ;;
esac
