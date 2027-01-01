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
  'compose -f '*" config --quiet") test ! -f fail-config ;;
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
# Exercise the unprivileged fallback regardless of the UID running CI.
printf '#!/usr/bin/env bash\nexit 1\n' > "$work/bin/chown"
printf '#!/usr/bin/env bash\necho Linux\n' > "$work/bin/uname"
printf '#!/usr/bin/env bash\nexit 0\n' > "$work/bin/ss"
chmod +x "$work/bin/ss"
cat > "$work/bin/setfacl" <<'MOCK'
#!/usr/bin/env bash
set -eu
if [[ "$1" != "-m" || -f "$MOCK_STATE/fail-acl" ]]; then exit 1; fi
case "$2" in
  u:65534:rwx,g::---,o::---) chmod 700 "$3" ;;
  u:65534:rwx,g::r-x,o::r-x) chmod 755 "$3" ;;
  *) exit 1 ;;
esac
MOCK
chmod +x "$work/bin/docker" "$work/bin/chown" "$work/bin/setfacl" "$work/bin/uname"
test "$(command -v docker)" = "$work/bin/docker"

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
test "$(cat "$work/tag")" = new
test "$(cat "$work/running-gateway")" = old
rm "$work/fail-up"
"${upgrade[@]}"
test "$(cat "$work/running-gateway")" = new
"${upgrade[@]}"
test "$(wc -l < "$work/calls")" -eq 2 # Already running the right images.
: > "$work/running-gateway" # Stopped
"${upgrade[@]}"
test "$(cat "$work/running-gateway")" = new
rm "$work/running-proxy" # Missing
"${upgrade[@]}"
test "$(cat "$work/running-proxy")" = proxy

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
if find "$work/standalone/deploy/data" -type d -perm -0002 | grep -q .; then
  echo "Installer left world-writable data directories" >&2
  exit 1
fi
test -z "$(find "$work/standalone/deploy/.env" ! -perm 0600)"
test -z "$(find "$work/standalone/deploy/data/gateway" -perm -0004)"
grep -Fxq 'GATEWAY_BIND=0.0.0.0:18088' "$work/standalone/deploy/.env"
grep -Fxq 'GATEWAY_TLS_BIND=0.0.0.0:18443' "$work/standalone/deploy/.env"
grep -Fxq 'ANGE_CHROME_TLS_HOSTS=192.168.3.20,chrome.local' "$work/standalone/deploy/.env"
grep -Fxq 'ANGE_CHROME_PUBLIC_URL=https://chrome.example.com' "$work/standalone/deploy/.env"
grep -Fq 'ANGE_CHROME_GATEWAY_CONTAINER=ange-chrome-gateway' "$work/standalone/deploy/docker-compose.yml"
grep -Fq 'SELKIES_JPEG_QUALITY' "$work/standalone/deploy/docker-compose.yml"
# Both paths must deploy the same runtime configuration. Only the local build
# context depends on having a checkout.
sed '/^    build:$/,/^      dockerfile: Dockerfile$/d' "$repo/deploy/docker-compose.yml" > "$work/standalone-expected.yml"
diff -u "$work/standalone-expected.yml" "$work/standalone/deploy/docker-compose.yml"

# 3. Incremental .env bind update preserving existing UPSTREAM_BASIC_PASS & ANGE_CHROME_SESSION_SECRET
orig_pass="$(grep -E '^UPSTREAM_BASIC_PASS=' "$work/standalone/deploy/.env" | cut -d= -f2-)"
orig_sess="$(grep -E '^ANGE_CHROME_SESSION_SECRET=' "$work/standalone/deploy/.env" | cut -d= -f2-)"
test -n "$orig_pass"
test -n "$orig_sess"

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

# 5. Ownership and ACL failures must stop installation before credentials or services are created.
touch "$work/fail-acl"
if bash "$repo/scripts/install.sh" --dir "$work/no-access" >/dev/null 2>&1; then
  echo "Expected installation without gateway access to fail" >&2
  exit 1
fi
test ! -e "$work/no-access/deploy/.env"
rm "$work/fail-acl"

# An explicit HTTPS port must be reserved before selecting the HTTP default.
bash "$work/source/scripts/install.sh" --dir "$work/ports" --https-port 8088 >/dev/null
grep -Fxq 'GATEWAY_BIND=127.0.0.1:8089' "$work/ports/deploy/.env"
grep -Fxq 'GATEWAY_TLS_BIND=0.0.0.0:8088' "$work/ports/deploy/.env"
for args in '--http-port 08088' '--https-port 65536'; do
  if bash "$work/source/scripts/install.sh" --dir "$work/invalid" $args >/dev/null 2>&1; then
    echo "Expected invalid port to fail: $args" >&2
    exit 1
  fi
done
if bash "$work/source/scripts/install.sh" --dir "$work/invalid" --image $'invalid\nimage' >/dev/null 2>&1; then
  echo "Expected multiline image reference to fail" >&2
  exit 1
fi
test ! -e "$work/invalid/deploy/.env"

# 6. Upgrade with a changed local Compose template and an existing backup.
mkdir -p "$work/app/.git"
cp "$work/app/deploy/docker-compose.yml" "$work/before.yml"
echo previous > "$work/app/deploy/docker-compose.yml.bak"
cp "$work/before.yml" "$work/next.yml"
printf '\n# test revision\n' >> "$work/next.yml"
REPO_COMPOSE_OVERRIDE="$work/next.yml" bash "$work/app/scripts/upgrade.sh" --dir "$work/app" --if-changed --quiet
cmp "$work/app/deploy/docker-compose.yml" "$work/next.yml"
cmp "$work/app/deploy/docker-compose.yml.bak" "$work/before.yml"

# 7. Retry a Compose-only update even when both images were already current.
cp "$work/next.yml" "$work/config-change.yml"
printf '\n# config change\n' >> "$work/config-change.yml"
touch "$work/fail-up"
if REPO_COMPOSE_OVERRIDE="$work/config-change.yml" bash "$work/app/scripts/upgrade.sh" --dir "$work/app" --if-changed --quiet; then
  echo "Expected a failed Compose-only upgrade" >&2
  exit 1
fi
rm "$work/fail-up"
attempts="$(wc -l < "$work/calls")"
"${upgrade[@]}"
"${upgrade[@]}"
test "$(wc -l < "$work/calls")" -eq $(( attempts + 1 )) || {
  echo "Expected exactly one retry for interrupted Compose-only upgrade" >&2
  exit 1
}

# 8. A template rejected by Docker Compose must not replace working files.
touch "$work/fail-config"
if REPO_COMPOSE_OVERRIDE="$work/before.yml" bash "$work/app/scripts/upgrade.sh" --dir "$work/app" --if-changed --quiet; then
  echo "Expected an invalid template to abort deployment" >&2
  exit 1
fi
rm "$work/fail-config"
cmp "$work/app/deploy/docker-compose.yml" "$work/config-change.yml"
cmp "$work/app/deploy/docker-compose.yml.bak" "$work/next.yml"

# A partial copy may pass the template sanity checks despite a write error.
cat > "$work/bin/cp" <<'MOCK'
#!/usr/bin/env bash
printf 'services:\n  ange-chrome-gateway:\n' > "$2"
exit 1
MOCK
chmod +x "$work/bin/cp"
REPO_COMPOSE_OVERRIDE="$work/before.yml" bash "$work/app/scripts/upgrade.sh" --dir "$work/app" --if-changed --quiet
cmp "$work/app/deploy/docker-compose.yml" "$work/config-change.yml"
cmp "$work/app/deploy/docker-compose.yml.bak" "$work/next.yml"
