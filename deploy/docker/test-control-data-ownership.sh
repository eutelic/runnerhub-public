#!/usr/bin/env bash
set -euo pipefail

image="${1:-runnerhub-ci-control}"
host_uid="$(id -u)"
host_gid="$(id -g)"

tmp="$(mktemp -d "${RUNNER_TEMP:-/tmp}/runnerhub-ownership.XXXXXX")"

run_chown() {
  local owner="$1"
  local path="$2"
  if [ "$host_uid" -eq 0 ]; then
    chown "$owner" "$path"
  else
    local rel="${path#"$tmp"/}"
    docker run --rm --user 0 --entrypoint /bin/sh -v "$tmp:/state" "$image" -c 'chown "$1" "$2"' sh "$owner" "/state/$rel"
  fi
}

cleanup() {
  if [ "$host_uid" -eq 0 ]; then
    rm -rf "$tmp"
  else
    docker run --rm --user 0 --entrypoint /bin/sh -v "$tmp:/state" "$image" -c 'rm -rf /state/*' >/dev/null 2>&1 || true
    rm -rf "$tmp" || true
  fi
}
trap cleanup EXIT

mkdir -p "$tmp/data"
touch "$tmp/data/runnerhub.db"
chmod 0600 "$tmp/data/runnerhub.db"

stat_uid() {
  local path="$1"
  if [ "$host_uid" -eq 0 ]; then
    stat -c '%u' "$path"
  else
    local rel="${path#"$tmp"/}"
    docker run --rm --user 0 --entrypoint /bin/sh -v "$tmp:/state:ro" "$image" -c 'stat -c "%u" "$1"' sh "/state/$rel"
  fi
}

stat_gid() {
  local path="$1"
  if [ "$host_uid" -eq 0 ]; then
    stat -c '%g' "$path"
  else
    local rel="${path#"$tmp"/}"
    docker run --rm --user 0 --entrypoint /bin/sh -v "$tmp:/state:ro" "$image" -c 'stat -c "%g" "$1"' sh "/state/$rel"
  fi
}

read_file() {
  local path="$1"
  if [ "$host_uid" -eq 0 ]; then
    cat "$path"
  else
    local rel="${path#"$tmp"/}"
    docker run --rm --user 0 --entrypoint /bin/sh -v "$tmp:/state:ro" "$image" -c 'cat "$1"' sh "/state/$rel"
  fi
}

run_chown 12345:12345 "$tmp/data/runnerhub.db"
[ "$(stat_uid "$tmp/data/runnerhub.db")" = "12345" ]

common_env=(
  -e RUNNERHUB_ENROLLMENT_TOKEN=test-enrollment
  -e RUNNERHUB_AGENT_SECRET=test-agent-secret-012345678901234567890123456789
  -e RUNNERHUB_ADMIN_KEY=test-admin-key-0123
  -e RUNNERHUB_SCALESET_KEY=test-scaler-key-0123
  -e RUNNERHUB_DB=/data/runnerhub.db
)

# Replace runnerhubd inside the disposable container with a probe. The production
# entrypoint still performs secret loading, ownership repair, and setpriv exactly
# as it does in the shipped image.
docker run --rm \
  -v "$tmp/data:/data" \
  "${common_env[@]}" \
  --entrypoint /bin/sh \
  "$image" \
  -c '
    set -eu
    cat > /usr/local/bin/runnerhubd <<"EOF"
#!/bin/sh
set -eu
printf "%s:%s\n" "$(id -u)" "$(id -g)" > /data/runtime-identity
EOF
    chmod 0755 /usr/local/bin/runnerhubd
    exec /usr/local/bin/runnerhub-control-entrypoint
  '

[ "$(stat_uid "$tmp/data/runnerhub.db")" = "10001" ] || {
  echo "persisted DB UID was not migrated to 10001" >&2
  exit 1
}
[ "$(stat_gid "$tmp/data/runnerhub.db")" = "10001" ] || {
  echo "persisted DB GID was not migrated to 10001" >&2
  exit 1
}
[ "$(read_file "$tmp/data/runtime-identity")" = "10001:10001" ] || {
  echo "control process did not drop to the fixed RunnerHub identity" >&2
  exit 1
}

# The entrypoint correctly changed the bind-mounted directory owner too. Give the
# test process temporary ownership again so it can set up the symlink scenario.
run_chown "$host_uid:$host_gid" "$tmp/data"
run_chown "$host_uid:$host_gid" "$tmp/data/runnerhub.db"
run_chown "$host_uid:$host_gid" "$tmp/data/runtime-identity"

# The root entrypoint must not follow an attacker-/corruption-controlled symlink
# while repairing database ownership.
rm -f "$tmp/data/runnerhub.db" "$tmp/data/runtime-identity"
touch "$tmp/outside-db"
ln -s "$tmp/outside-db" "$tmp/data/runnerhub.db"

if docker run --rm \
  -v "$tmp/data:/data" \
  "${common_env[@]}" \
  --entrypoint /bin/sh \
  "$image" \
  -c '
    set -eu
    cat > /usr/local/bin/runnerhubd <<"EOF"
#!/bin/sh
exit 0
EOF
    chmod 0755 /usr/local/bin/runnerhubd
    exec /usr/local/bin/runnerhub-control-entrypoint
  ' >/dev/null 2>&1; then
  echo 'control entrypoint unexpectedly accepted a symlinked database' >&2
  exit 1
fi

[ "$(stat_uid "$tmp/outside-db")" = "$host_uid" ] || {
  echo 'control entrypoint followed the symlink and changed the target owner' >&2
  exit 1
}

# Nor may it change the target of a symlinked runtime directory.
docker run --rm "${common_env[@]}" --entrypoint /bin/sh "$image" -c '
  mkdir -m 0755 /target && ln -s /target /run/runnerhub
  ! /usr/local/bin/runnerhub-control-entrypoint >/dev/null 2>&1 &&
    [ "$(stat -c "%u %a" /target)" = "0 755" ]
' || {
  echo 'control entrypoint followed a symlinked runtime directory' >&2
  exit 1
}

# The entrypoint must leave a configured snapshot directory alone, whether or
# not it is suitable: only runnerhubd decides that.
docker run --rm "${common_env[@]}" -e RUNNERHUB_BACKUP_ENABLED=false --entrypoint /bin/sh "$image" -c '
  set -eu
  printf "#!/bin/sh\n" > /usr/local/bin/runnerhubd
  chmod 0755 /usr/local/bin/runnerhubd /data
  mkdir -m 0755 /foreign && touch /foreign/file
  for dir in /foreign /foreign/. /data/. /; do
    RUNNERHUB_BACKUP_DIR="$dir" /usr/local/bin/runnerhub-control-entrypoint
  done
  [ "$(stat -c "%u %a" /foreign /foreign/file /data / | xargs)" = "0 755 0 644 10001 755 0 755" ]
' || {
  echo 'control entrypoint changed a configured snapshot directory' >&2
  exit 1
}

# A private data directory must work with the App directory nested inside it, on
# first start and restart, and must be handed back when a check stops startup.
# Cover Docker's default capabilities and the reduced TrueNAS catalog set.
nested_app_check='
  set -eu
  printf "#!/bin/sh\nid -u > /data/identity\n" > /usr/local/bin/runnerhubd
  chmod 0755 /usr/local/bin/runnerhubd
  chown root:root /data && chmod 0700 /data && chown runnerhub:runnerhub /data
  as_service() { setpriv --reuid=runnerhub --regid=runnerhub --init-groups "$@"; }
  for start in first restart; do
    /usr/local/bin/runnerhub-control-entrypoint
    [ "$(as_service cat /data/identity)" = 10001 ]
    [ "$(as_service stat -c "%u %a" /data/github-app)" = "10001 700" ]
  done
  as_service ln -s /etc/passwd /data/runnerhub.db-wal
  if /usr/local/bin/runnerhub-control-entrypoint 2>/dev/null; then exit 1; fi
  [ "$(stat -c "%u %a" /data)" = "10001 700" ]
  [ "$(stat -c %u /etc/passwd)" = 0 ]
'
for caps in "" "--cap-drop=ALL --cap-add=CHOWN --cap-add=SETUID --cap-add=SETGID"; do
  # shellcheck disable=SC2086 # caps is a list of options
  docker run --rm $caps "${common_env[@]}" -e RUNNERHUB_GITHUB_APP_DIR=/data/github-app \
    --entrypoint /bin/sh "$image" -c "$nested_app_check" || {
    echo "private data directory with a nested App directory failed (${caps:-default capabilities})" >&2
    exit 1
  }
done

printf 'Control persistent-data ownership tests passed.\n'
