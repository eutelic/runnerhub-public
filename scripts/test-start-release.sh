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
  "buildx version") [ -n "${FAKE_BUILDX:-}" ] ;;
  --help) echo "${FAKE_HELP:-A self-sufficient runtime for containers}" ;;
  --version) echo "${FAKE_ENGINE:-Docker version 29.0.0}" ;;
  "info --format "*) # Docker 24 to 27 exit 0 when they cannot connect.
    if [ -n "${FAKE_NO_DAEMON:-}" ]; then echo ' null'; exit "$FAKE_NO_DAEMON"; fi; echo "${FAKE_INFO:-29.0.0 []}" ;;
  "compose up --help") [ -n "${FAKE_OLD_COMPOSE:-}" ] || echo "  --wait   Wait for services" ;;
  "compose version") [ -z "${FAKE_NO_COMPOSE:-}" ] ;;
  "volume ls -q") [ -z "${FAKE_NO_VOLUMES:-}" ] || exit 1; echo other; [ -z "${FAKE_OLD_DATA:-}" ] || echo runnerhub_runnerhub-data ;;
  *" pull")
    case "${FAKE_CANCEL:-}" in
      signal) kill -INT "$PPID"; exit 1 ;;
      status) exit 130 ;;
    esac
    [ -z "${FAKE_PULL_FAILS:-}" ] ;;
  *" up -d --wait"*) if [ -n "${FAKE_UP_FAILS:-}" ]; then echo "$FAKE_UP_FAILS" >&2; exit 1; fi ;;
  *" logs "*" control") echo 'RUNNERHUB_GITHUB_OWNER is "me@example.com"' ;;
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

# A dangling settings link must survive both entry points.
fresh
ln -s missing "$dir/.env"
! bash "$dir/init-env.sh" >"$tmp/out" 2>&1 || fail "replaced dangling link"
says 'broken link'
! start FAKE_OLD_DATA=1 -- || fail "started with a dangling link"
says 'broken link'
[ -L "$dir/.env" ] && [ ! -e "$dir/missing" ] || fail "changed the link or its target"

# Interrupt the generator before it publishes settings.
fresh
cat >"$tmp/bin/cat" <<'FAKE'
#!/bin/sh
echo partial
kill -"$SIGNAL" "$PPID"
FAKE
# Ctrl+C also reaches the commands that the generator runs.
printf '#!/bin/sh\nkill -"$SIGNAL" $$\nexec "%s" "$@"\n' "$(command -v rm)" >"$tmp/bin/rm"
chmod +x "$tmp/bin/cat" "$tmp/bin/rm"
touch "$dir/.env.abcdef"
for signal in INT TERM HUP; do
  ! start SIGNAL="$signal" -- || fail "ignored $signal while writing settings"
  [ "$(compgen -G "$dir/.env*")" = "$dir/.env.abcdef" ] && [ -f "$dir/.env.abcdef" ] || fail "left settings behind after $signal"
done
rm "$tmp/bin/cat" "$tmp/bin/rm"
printf '#!/bin/sh\nname="$("%s" "$@")"\nkill -"$SIGNAL" $$\necho "$name"\n' "$(command -v mktemp)" >"$tmp/bin/mktemp"
chmod +x "$tmp/bin/mktemp"
for signal in INT TERM HUP; do
  start SIGNAL="$signal" -- || true
  rm -f "$dir/.env"
  [ "$(compgen -G "$dir/.env*")" = "$dir/.env.abcdef" ] || fail "left settings behind after $signal in mktemp"
done
rm "$tmp/bin/mktemp"

# A failed write must not leave an empty .env that blocks every retry.
fresh
cat >"$tmp/bin/cat" <<'FAKE'
#!/bin/sh
echo partial
exit 1
FAKE
chmod +x "$tmp/bin/cat"
! start -- --url http://localhost:9000 || fail "ignored a failed write"
rm "$tmp/bin/cat"
[ ! -e "$dir/.env" ] || fail "failed write left an incomplete .env"
says 'free space'
start -- --url http://localhost:9000 || fail "cannot retry the same command after a failed write"
has 'RUNNERHUB_PUBLIC_URL=http://localhost:9000'
has 'RUNNERHUB_HTTP_PORT=9000'

# Some file systems have no hard links, and another start may win the race.
fresh
printf '#!/bin/sh\nexit 1\n' >"$tmp/bin/ln"
chmod +x "$tmp/bin/ln"
start -- || fail "needs hard links"
has 'RUNNERHUB_PUBLIC_URL=http://localhost:8080'
fresh
printf '#!/bin/sh\necho theirs >"$2"\nexit 1\n' >"$tmp/bin/ln"
! start -- || fail "went on after another start created .env"
rm "$tmp/bin/ln"
has 'theirs'
says 'Another start'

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
says 'run bash init-env.sh first'
[ ! -e "$dir/.env" ] && ! grep -q ' up -d ' "$tmp/log" || fail "touched an existing RunnerHub"
printf '%s\n' "$before" | sed "s|^RUNNERHUB_STATE_DIR=.*|RUNNERHUB_STATE_DIR=\"$dir/quoted\"|" >"$dir/.env"
start FAKE_OLD_DATA=1 -- || fail "refused an existing RunnerHub with its .env"
[ -d "$dir/quoted" ] || fail "misread a quoted state directory"

# A stack that came up without its port is recreated.
start FAKE_NO_PORT=1 -- || fail "start without a port failed"
grep -q ' up -d --wait --force-recreate' "$tmp/log" || fail "left the stack without a port"

# Use local images even on the retry after a port conflict.
fresh
start FAKE_NO_PORT=1 -- --pull never || fail "cannot start offline"
[ "$(grep ' up -d' "$tmp/log" | grep -c -- '--pull never')" = 2 ] || fail "tried to pull offline"

# On a terminal, Compose downloads on its own so that it can show progress.
fresh
terminal() {
  env -u SSH_CONNECTION -u SUDO_USER -u COMPOSE_PROJECT_NAME PATH="$tmp/bin:$PATH" FAKE_LOG="$tmp/log" "$@" python3 -c \
    'import os, pty, sys; sys.exit(os.waitstatus_to_exitcode(pty.spawn(sys.argv[1:])))' bash "$dir/start.sh" >"$tmp/out" 2>&1 </dev/null
}
terminal || fail "cannot start on a terminal"
grep -q ' pull$' "$tmp/log" && grep -q ' up -d --wait.* --pull never' "$tmp/log" || fail "no separate download on a terminal"
! terminal FAKE_PULL_FAILS=1 || fail "ignored a failed download"
says 'could not download RunnerHub'
for cancel in signal status; do
  : >"$tmp/log"
  status=0
  terminal FAKE_CANCEL="$cancel" || status=$?
  says 'Download cancelled'
  says 'Run this command again to continue'
  quiet 'could not download'
  [ "$status" = 130 ] && ! grep -q ' up -d ' "$tmp/log" || fail "continued after Ctrl+C"
  [ -s "$dir/.env" ] || fail "lost settings on cancellation"
done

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
for bad in 'hub.example.com' 'https://hub.example.com/path' 'https://a|b' 'https://u@h' $'https://a\nX=1' 'https://a&b' 'http://localhost.evil.com' 'http://127.evil.com' 'http://[::1]:8080' 'http://localhost:0' 'https://example.com:65536'; do
  fresh
  ! start -- --url "$bad" || fail "accepted $bad"
  [ ! -e "$dir/.env" ] || fail "$bad left an .env"
done

# Failures say what to do.
fresh
! start FAKE_INFO='23.0.6 []' -- || fail "accepted old Docker"
says 'Docker Engine 24'
! start FAKE_INFO='29.0.0 ["name=rootless"]' -- || fail "accepted rootless Docker"
says 'rootless'
! start FAKE_ENGINE='podman version 5.0.0' -- || fail "accepted Podman"
says 'The docker command on this machine runs Podman.'
# Podman uses the name it was invoked with in --version.
for binary in podman podman-remote; do
  mv "$tmp/bin/docker" "$tmp/bin/$binary"
  ln -s "$binary" "$tmp/bin/docker"
  ! start FAKE_ENGINE='docker version 5.8.11' FAKE_NO_COMPOSE=1 -- || fail "accepted a link to $binary"
  says 'The docker command on this machine runs Podman.'
  rm "$tmp/bin/docker"
  mv "$tmp/bin/$binary" "$tmp/bin/docker"
done
! start FAKE_ENGINE='docker version 5.7.0' FAKE_HELP='Manage pods, containers and images' -- || fail "accepted a copy of Podman"
says 'The docker command on this machine runs Podman.'
! start FAKE_OLD_COMPOSE=1 -- || fail "accepted old Compose"
says 'update'
for code in 0 1; do
  ! start FAKE_NO_DAEMON=$code -- || fail "ignored a missing daemon (exit $code)"
  says 'cannot reach Docker'
done
! start FAKE_NO_VOLUMES=1 -- || fail "took unreadable volumes for a new machine"
says 'cannot check'
! start FAKE_NO_COMPOSE=1 -- || fail "ignored missing Compose"
[ ! -e "$dir/.env" ] || fail "wrote .env before checking Docker"
! start FAKE_UP_FAILS=1 -- || fail "ignored a failed start"
says 'did not start'
says 'RUNNERHUB_GITHUB_OWNER is "me@example.com"'
quiet 'port is taken'
! start 'FAKE_UP_FAILS=port is already allocated' -- || fail "ignored a port conflict"
says 'RUNNERHUB_HTTP_PORT'
for error in 'failed to resolve reference' 'Get "https://ghcr.io/v2/": dial tcp: lookup ghcr.io' 'manifest unknown'; do
  ! start "FAKE_UP_FAILS=$error" -- || fail "ignored a failed pull"
  says 'add --pull never'
done
! start 'FAKE_UP_FAILS=Error: No such image: x' -- --pull never || fail "ignored a missing image"
says 'without --pull never'
if [ "$(id -u)" != 0 ]; then
  chmod 000 "$dir/.env"
  ! start -- || fail "unreadable .env"
  says 'cannot read'
  chmod 600 "$dir/.env"
fi
! start FAKE_NO_LINK=1 -- || fail "ignored a missing link"
says 'could not make a setup link'
! start FAKE_LINK='some error' -- || fail "printed something that is no link"
! start -- --nope || fail "accepted an unknown option"
start -- --help || fail "--help failed"
says '--allow-http'
quiet 'set -euo'

# Only a local dev build needs Buildx. Stop before touching the daemon.
dev_up() {
  : >"$tmp/log"
  HOME="$tmp" RUNNERHUB_DEV_HOME="$tmp/dev" PATH="$tmp/bin:$PATH" FAKE_LOG="$tmp/log" \
    bash "$repo_root/scripts/dev-instance.sh" up "$@" >"$tmp/out" 2>&1
}
mkdir "$tmp/dev"
touch "$tmp/dev/.env"
! dev_up || fail "built without Buildx"
says 'Buildx'
says 'docker buildx version'
[ "$(cat "$tmp/log")" = "buildx version" ] || fail "changed the instance before checking Buildx"
FAKE_BUILDX=1 dev_up || true
grep -q '^inspect ' "$tmp/log" || fail "stopped with Buildx installed"
dev_up --images v0.1.1 || true
grep -q '^inspect ' "$tmp/log" && ! grep -q buildx "$tmp/log" || fail "published images need Buildx"

echo "[ ok ] start.sh"
