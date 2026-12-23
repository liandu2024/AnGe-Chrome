#!/usr/bin/env bash
# Exercise installation (both repo and standalone piped modes) and interrupted upgrades offline in a temporary directory.
set -euo pipefail
repo="$(cd "$(dirname "$0")/.." && pwd)"
work="$(mktemp -d)"
trap 'rm -rf -- "$work"' EXIT
export MOCK_STATE="$work" PATH="$work/bin:$PATH" ANGE_CHROME_SKIP_REMOTE_FETCH=1
mkdir -p "$work/bin" "$work/source/scripts" "$work/source/deploy" "$work/app/deploy"
cp "$repo/scripts/install.sh" "$repo/scripts/upgrade.sh" "$work/source/scripts/"
cp "$repo/deploy/docker-compose.yml" "$work/source/deploy/"
printf 'GATEWAY_BIND=127.0.0.1:8088\nGATEWAY_TLS_BIND=0.0.0.0:8443\n' > "$work/app/deploy/.env"

cat > "$work/bin/docker" <<'MOCK'
#!/usr/bin/env bash
set -euo pipefail
cd "$MOCK_STATE"
case "$*" in
  info|'compose version') ;;
  'compose --profile legacy-single pull --policy missing browser') touch browser ;;
  'compose up -d') test -f browser ;;
  'compose pull gateway socket-proxy') echo new > tag ;;
  'image inspect '*socket-proxy*) echo proxy ;;
  'image inspect '*) cat tag ;;
  'inspect '*ange-chrome-socket-proxy) cat running-proxy ;;
  'inspect '*ange-chrome-gateway) cat running-gateway ;;
  'compose up -d socket-proxy gateway')
    echo up >> calls
    if [[ -f fail-up ]]; then exit 1; fi
    cp tag running-gateway
    echo proxy > running-proxy ;;
  *) echo "Unexpected Docker command: $*" >&2; exit 2 ;;
esac
MOCK
chmod +x "$work/bin/docker"
[[ "$(command -v docker)" == "$work/bin/docker" ]]

# 1. Repo-based install & interrupted/idempotent upgrade recovery
bash "$work/source/scripts/install.sh" --dir "$work/app" >/dev/null
test -f "$work/browser"

upgrade=(bash "$work/app/scripts/upgrade.sh" --dir "$work/app" --if-changed --skip-compose-sync --quiet)
echo old > "$work/tag"
echo old > "$work/running-gateway"
echo proxy > "$work/running-proxy"
touch "$work/fail-up"
if "${upgrade[@]}"; then
  echo "Expected the first upgrade to fail" >&2
  exit 1
fi
[[ "$(cat "$work/tag")" == new && "$(cat "$work/running-gateway")" == old ]]
rm "$work/fail-up"
"${upgrade[@]}"
[[ "$(cat "$work/running-gateway")" == new ]]
"${upgrade[@]}"
[[ "$(wc -l < "$work/calls")" -eq 2 ]] # Already running the right images.
: > "$work/running-gateway" # Stopped
"${upgrade[@]}"
[[ "$(cat "$work/running-gateway")" == new ]]
rm "$work/running-proxy" # Missing
"${upgrade[@]}"
[[ "$(cat "$work/running-proxy")" == proxy ]]

# 2. Standalone piped single-script install (no git clone) + custom bind/TLS/public-url options
rm -f "$work/browser"
(
  cd "$work"
  cat "$repo/scripts/install.sh" | bash -s -- \
    --dir "$work/standalone" \
    --http-bind 0.0.0.0:18088 \
    --https-bind 0.0.0.0:18443 \
    --tls-hosts 192.168.3.20,chrome.local \
    --public-url https://chrome.example.com >/dev/null
)
test -f "$work/browser"
test -f "$work/standalone/deploy/docker-compose.yml"
test -f "$work/standalone/deploy/.env"
grep -Fxq 'GATEWAY_BIND=0.0.0.0:18088' "$work/standalone/deploy/.env"
grep -Fxq 'GATEWAY_TLS_BIND=0.0.0.0:18443' "$work/standalone/deploy/.env"
grep -Fxq 'ANGE_CHROME_TLS_HOSTS=192.168.3.20,chrome.local' "$work/standalone/deploy/.env"
grep -Fxq 'ANGE_CHROME_PUBLIC_URL=https://chrome.example.com' "$work/standalone/deploy/.env"
grep -Fq 'ANGE_CHROME_GATEWAY_CONTAINER=ange-chrome-gateway' "$work/standalone/deploy/docker-compose.yml"
grep -Fq 'SELKIES_JPEG_QUALITY' "$work/standalone/deploy/docker-compose.yml"

# 3. Incremental .env bind update preserving existing UPSTREAM_BASIC_PASS & ANGE_CHROME_SESSION_SECRET
orig_pass="$(grep -E '^UPSTREAM_BASIC_PASS=' "$work/standalone/deploy/.env" | cut -d= -f2-)"
orig_sess="$(grep -E '^ANGE_CHROME_SESSION_SECRET=' "$work/standalone/deploy/.env" | cut -d= -f2-)"
[[ -n "$orig_pass" && -n "$orig_sess" ]]

bash "$repo/scripts/install.sh" --dir "$work/standalone" --http-bind 127.0.0.1:18090 >/dev/null
grep -Fxq 'GATEWAY_BIND=127.0.0.1:18090' "$work/standalone/deploy/.env"
grep -Fxq 'GATEWAY_TLS_BIND=0.0.0.0:18443' "$work/standalone/deploy/.env"
grep -Fxq "UPSTREAM_BASIC_PASS=${orig_pass}" "$work/standalone/deploy/.env"
grep -Fxq "ANGE_CHROME_SESSION_SECRET=${orig_sess}" "$work/standalone/deploy/.env"

bash "$repo/scripts/install.sh" --dir "$work/standalone" --http-host 0.0.0.0 >/dev/null
grep -Fxq 'GATEWAY_BIND=0.0.0.0:18090' "$work/standalone/deploy/.env"
grep -Fxq "UPSTREAM_BASIC_PASS=${orig_pass}" "$work/standalone/deploy/.env"

# 4. Standalone piped --build outside a cloned repository must fail fast with a clear error
if (cd "$work" && cat "$repo/scripts/install.sh" | bash -s -- --dir "$work/fail-build" --build >/dev/null 2>&1); then
  echo "Expected standalone piped --build without repo Dockerfile to fail" >&2
  exit 1
fi
