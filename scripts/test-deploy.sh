#!/usr/bin/env bash
# Exercise installation and interrupted upgrades entirely in a temporary directory.
set -euo pipefail
repo="$(cd "$(dirname "$0")/.." && pwd)"
work="$(mktemp -d)"
trap 'rm -rf -- "$work"' EXIT
export MOCK_STATE="$work" PATH="$work/bin:$PATH"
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
