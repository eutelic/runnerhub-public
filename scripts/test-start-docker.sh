#!/usr/bin/env bash
# start-docker.sh must show why it failed, without printing secrets.
set -euo pipefail

repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT

fail() { printf '[fail] %s\n' "$*" >&2; cat "$tmp/out" >&2; exit 1; }

# Stand-ins for Docker and curl. FAKE_FAIL picks the step that fails.
mkdir "$tmp/bin"
cat >"$tmp/bin/docker" <<'SH'
#!/bin/sh
case "$*" in
  *" logs "*"--tail=100"*)
    echo "fake-control-log-line"
    [ "$FAKE_FAIL" != port ] || echo "listen tcp 127.0.0.1:8080: bind: address already in use"
    ;;
  *" logs "*) echo "scale-set listener ready" ;;
  *" up "*"--build control agent"*) [ "$FAKE_FAIL" != up ] && [ "$FAKE_FAIL" != port ] ;;
  *" up "*"--build scaleset"*) [ "$FAKE_FAIL" != scaleset ] ;;
esac
SH
cat >"$tmp/bin/curl" <<'SH'
#!/bin/sh
case "$*" in
  */api/v1/hosts*) echo '[{"provider":"docker","state":"online"}]' ;;
  */api/v1/pools*)
    if [ "$FAKE_FAIL" = pool ]; then
      echo "fake-pool-refusal"
      echo "curl: (22) The requested URL returned error: 400" >&2
      exit 22
    fi
    ;;
esac
SH
chmod +x "$tmp/bin/docker" "$tmp/bin/curl"

bash "$repo_root/scripts/init-docker-env.sh" "$tmp/env" >/dev/null
touch "$tmp/key.pem"
sed -i \
  -e 's|REPLACE_WITH_GITHUB_APP_ID|1|' \
  -e 's|REPLACE_WITH_GITHUB_APP_CLIENT_ID|Iv1.test|' \
  -e 's|REPLACE_WITH_GITHUB_APP_SLUG|test|' \
  -e 's|REPLACE_WITH_INSTALLATION_ID|2|' \
  -e "s|/absolute/path/to/runnerhub-github-app.pem|$tmp/key.pem|" \
  -e 's|OWNER/REPOSITORY|acme/app|' \
  "$tmp/env"

run() {
  FAKE_FAIL="$1" PATH="$tmp/bin:$PATH" bash "$repo_root/scripts/start-docker.sh" "$tmp/env" >"$tmp/out" 2>&1
}
expect_failure() {
  local step="$1" want
  shift
  if run "$step"; then fail "$step: the script succeeded"; fi
  for want in "$@"; do
    grep -qF -- "$want" "$tmp/out" || fail "$step: missing '$want'"
  done
  while IFS='=' read -r name value; do
    case "$name" in
      *_TOKEN | *_SECRET | *_KEY)
        if grep -qF -- "$value" "$tmp/out"; then fail "$step: printed $name"; fi
        ;;
    esac
  done <"$tmp/env"
}

run none || fail "the script failed with working stand-ins"
expect_failure up "fake-control-log-line" "could not start the stack"
# Any other reason, such as a refused key, must not end with the port hint.
if grep -qF "port 8080" "$tmp/out"; then fail "up: blamed port 8080"; fi
expect_failure port "address already in use" "port 8080 must be free"
expect_failure pool "fake-pool-refusal" "refused the pool configuration"
expect_failure scaleset "fake-control-log-line" "could not start the scale-set listener"

echo "[ ok ] start-docker.sh failure output"
