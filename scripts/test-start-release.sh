#!/usr/bin/env bash
# Tests deploy/docker/start-release.sh against a fake docker; starts nothing.
set -euo pipefail

repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT
fail() { echo "[fail] start.sh: $*" >&2; [ ! -f "$tmp/out" ] || cat "$tmp/out" >&2; exit 1; }

mkdir "$tmp/bin"
cat >"$tmp/bin/docker" <<'FAKE'
#!/usr/bin/env bash
printf '%s\n' "$*" >>"$FAKE_LOG"
case "$*" in *" exec "*) cat >/dev/null ;; esac # as the real one does
case "$*" in
  info) [ -z "${FAKE_NO_DAEMON:-}" ] ;;
  "compose version") [ -z "${FAKE_NO_COMPOSE:-}" ] ;;
  "volume inspect runnerhub_runnerhub-data") [ -n "${FAKE_OLD_DATA:-}" ] ;;
  *" up -d --wait"*) [ -z "${FAKE_UP_FAILS:-}" ] ;;
  *" port control 8080") if [ -n "${FAKE_NO_PORT:-}" ]; then echo ':0'; else echo 127.0.0.1:8080; fi ;;
  *"test -e /github-app/app.json") [ -n "${FAKE_APP:-}" ] ;;
  *" runnerhub-setup-link") [ -z "${FAKE_NO_LINK:-}" ] || exit 1; echo "${FAKE_LINK:-http://localhost:8080/setup/github-app#token=abc}" ;;
esac
FAKE
chmod +x "$tmp/bin/docker"

# A fresh bundle directory whose state directory is inside $tmp.
fresh() {
  dir="$(mktemp -d "$tmp/bundle.XXXX")"
  cp "$repo_root/deploy/docker/start-release.sh" "$dir/start.sh"
  cp "$repo_root/deploy/docker/compose.release.yaml" "$dir/compose.yaml"
  sed "s|/var/lib/runnerhub|$dir/state|g" "$repo_root/deploy/docker/init-release-env.sh" >"$dir/init-env.sh"
  : >"$tmp/log"
}
start() { # [NAME=VALUE...] -- [ARGS...]
  local vars=()
  while [ "$1" != -- ]; do vars+=("$1"); shift; done
  shift
  env -u SSH_CONNECTION -u SUDO_USER -u COMPOSE_PROJECT_NAME PATH="$tmp/bin:$PATH" FAKE_LOG="$tmp/log" "${vars[@]}" bash "$dir/start.sh" "$@" >"$tmp/out" 2>&1
}
says() { grep -qF -- "$1" "$tmp/out" || fail "does not say: $1"; }
quiet() { ! grep -qF -- "$1" "$tmp/out" || fail "says: $1"; }
has() { grep -qxF -- "$1" "$dir/.env" || fail ".env lacks $1"; }

# First start: new .env, loopback only, link printed, nothing secret printed.
fresh
start -- || fail "first start failed"
says 'http://localhost:8080/setup/github-app#token=abc'
says '@this-machine'
! grep -q -- '--force-recreate' "$tmp/log" || fail "recreated a healthy stack"
grep -q ' up -d --wait' "$tmp/log" || fail "did not start the stack"
[ "$(stat -c %a "$dir/.env")" = 600 ] || fail ".env is readable by others"
[ -d "$dir/state" ] || fail "no state directory"
! grep -qx 'RUNNERHUB_HTTP_BIND=0.0.0.0' "$dir/.env" || fail "listens on the network by default"
while IFS='=' read -r _ value; do
  [[ ! "$value" =~ ^[0-9a-f]{32,}$ ]] || quiet "$value"
done <"$dir/.env"

# Again: same .env. Over SSH it explains the tunnel.
before="$(cat "$dir/.env")"
start SSH_CONNECTION='10.0.0.2 5000 10.0.0.9 22' -- || fail "second start failed"
[ "$before" = "$(cat "$dir/.env")" ] || fail "changed an existing .env"
says 'ssh -L 8080:localhost:8080'
says '@10.0.0.9'
start SUDO_USER=ana SSH_CONNECTION='10.0.0.2 5000 10.0.0.9 22' -- || fail "start with sudo failed"
says 'ana@10.0.0.9'
! start -- --url http://localhost:9000 || fail "--url was ignored for an existing .env"
says 'already exists'

# A script piped to a shell goes on after start.sh.
[ "$(printf 'bash "%s/start.sh" >/dev/null 2>&1\necho next\n' "$dir" | PATH="$tmp/bin:$PATH" FAKE_LOG="$tmp/log" bash -s)" = next ] ||
  fail "swallowed its caller's input"

# With an App there is no new setup link.
start FAKE_APP=1 -- || fail "start with an App failed"
says 'Open http://localhost:8080'
! grep -q 'token=' "$tmp/out" || fail "made a setup link although an App exists"

# A new folder must not give an existing RunnerHub new secrets.
fresh
! start FAKE_OLD_DATA=1 -- || fail "replaced the settings of an existing RunnerHub"
says 'already has RunnerHub data'
says 'run init-env.sh first'
[ ! -e "$dir/.env" ] && ! grep -q ' up ' "$tmp/log" || fail "touched an existing RunnerHub"
printf '%s\n' "$before" | sed "s|^RUNNERHUB_STATE_DIR=.*|RUNNERHUB_STATE_DIR=\"$dir/quoted\"|" >"$dir/.env"
start FAKE_OLD_DATA=1 -- || fail "refused an existing RunnerHub with its .env"
[ -d "$dir/quoted" ] || fail "misread a quoted state directory"

# A stack that came up without its port is recreated.
start FAKE_NO_PORT=1 -- || fail "start without a port failed"
grep -q ' up -d --wait --force-recreate' "$tmp/log" || fail "left the stack without a port"

# Addresses.
fresh
start -- --url https://hub.example.com/ || fail "https address refused"
has 'RUNNERHUB_PUBLIC_URL=https://hub.example.com'
says 'must forward https://hub.example.com to http://127.0.0.1:8080'
fresh
start -- --url=http://localhost:9000 || fail "other local port refused"
has 'RUNNERHUB_PUBLIC_URL=http://localhost:9000'
has 'RUNNERHUB_HTTP_PORT=9000'
fresh
! start -- --url http://10.0.0.9:8080 || fail "accepted plain http on a network"
says 'not encrypted'
[ ! -e "$dir/.env" ] && [ ! -s "$tmp/log" ] || fail "a refused address changed something"
start -- --url http://10.0.0.9:8080 --allow-http || fail "--allow-http refused"
has 'RUNNERHUB_HTTP_BIND=0.0.0.0'
for bad in 'hub.example.com' 'https://hub.example.com/path' 'https://a|b' 'https://u@h' $'https://a\nX=1' 'https://a&b' 'http://localhost.evil.com' 'http://127.evil.com' 'http://[::1]:8080'; do
  fresh
  ! start -- --url "$bad" || fail "accepted $bad"
  [ ! -e "$dir/.env" ] || fail "$bad left an .env"
done

# Failures say what to do.
fresh
! start FAKE_NO_DAEMON=1 -- || fail "ignored a missing daemon"
says 'cannot reach Docker'
! start FAKE_NO_COMPOSE=1 -- || fail "ignored missing Compose"
[ ! -e "$dir/.env" ] || fail "wrote .env before checking Docker"
! start FAKE_UP_FAILS=1 -- || fail "ignored a failed start"
says 'did not start'
! start FAKE_NO_LINK=1 -- || fail "ignored a missing link"
says 'could not make a setup link'
! start FAKE_LINK='some error' -- || fail "printed something that is no link"
! start -- --nope || fail "accepted an unknown option"
start -- --help || fail "--help failed"
says '--allow-http'
quiet 'set -euo'

echo "[ ok ] start.sh"
