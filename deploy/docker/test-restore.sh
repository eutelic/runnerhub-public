#!/usr/bin/env bash
# Take a snapshot in the control container and restore it with the published
# command, through a separate container as an operator would.
#
# Usage: bash deploy/docker/test-restore.sh [CONTROL_IMAGE]
#
# The scenarios run in parallel, because each waits a minute for the first
# scheduled snapshot. A second argument runs one, with those docker options.
set -euo pipefail

image="${1:-runnerhub-ci-control}"
caps="${2:-}"
name="restore-test-$$-$RANDOM"
cleanup() {
  docker rm -f "$name" >/dev/null 2>&1 || true
  docker volume rm -f "$name-data" "$name-backups" >/dev/null 2>&1 || true
}
if [ "$#" -lt 2 ]; then
  # Docker's default capabilities, and the reduced set of the TrueNAS catalog app.
  bash "$0" "$image" "" & default=$!
  bash "$0" "$image" "--cap-drop=ALL --cap-add=CHOWN --cap-add=SETUID --cap-add=SETGID --security-opt=no-new-privileges" & reduced=$!
  status=0
  wait "$default" || status=1
  wait "$reduced" || status=1
  [ "$status" -ne 0 ] || printf 'Database restore container tests passed.\n'
  exit "$status"
fi
trap cleanup EXIT

fail() {
  docker logs --tail 20 "$name" >&2 || true
  echo "[fail] ${caps:-default capabilities}: $*" >&2
  exit 1
}

# A new mount belongs to root. Preparing it is the operator's job.
docker run --rm -v "$name-backups:/backups" --entrypoint /bin/sh "$image" \
  -c 'chown runnerhub:runnerhub /backups && chmod 0700 /backups'

start() {
  # shellcheck disable=SC2086 # caps is a list of options
  docker run -d --name "$name" $caps -v "$name-data:/data" -v "$name-backups:/backups" \
    -e RUNNERHUB_HTTP_ADDR=127.0.0.1:8080 \
    -e RUNNERHUB_DB=/data/runnerhub.db \
    -e RUNNERHUB_BACKUP_DIR=/backups \
    -e RUNNERHUB_ENROLLMENT_TOKEN=test-enrollment-token \
    -e RUNNERHUB_AGENT_SECRET=test-agent-secret-012345678901234567890123456789 \
    -e RUNNERHUB_ADMIN_KEY=test-admin-key-0123 \
    -e RUNNERHUB_SCALESET_KEY=test-scaler-key-0123 \
    "$image" >/dev/null
  for _ in $(seq 1 60); do
    if docker exec "$name" curl --fail --silent http://127.0.0.1:8080/healthz >/dev/null 2>&1; then return; fi
    sleep 0.5
  done
  fail "RunnerHub did not start"
}
stop() { docker stop "$name" >/dev/null && docker rm "$name" >/dev/null; }
restore() {
  # shellcheck disable=SC2086 # caps is a list of options
  docker run --rm $caps -v "$name-data:/data" -v "$name-backups:/backups" \
    -e RUNNERHUB_DB=/data/runnerhub.db -e RUNNERHUB_BACKUP_DIR=/backups \
    --entrypoint runnerhub-restore "$image" "$@" 2>&1
}
enroll() {
  docker exec "$name" curl --fail --silent -o /dev/null -H 'Authorization: Bearer test-enrollment-token' \
    --json "{\"name\":\"$1\",\"provider\":\"docker\"}" http://127.0.0.1:8080/api/v1/agent/enroll || fail "could not enroll $1"
}
hosts() { docker exec "$name" curl --fail --silent -H 'Authorization: Bearer test-admin-key-0123' http://127.0.0.1:8080/api/v1/hosts; }

start
enroll before
snapshot=
for _ in $(seq 1 90); do # The first scheduled snapshot is due after a minute.
  list="$(restore)" # Captured first, so awk cannot stop reading too early.
  snapshot="$(awk '/-scheduled\.db/ {print $1; exit}' <<<"$list")"
  [ -z "$snapshot" ] || break
  sleep 1
done
[ -n "$snapshot" ] || fail "no scheduled snapshot was taken"
mode="$(docker exec --user runnerhub "$name" stat -c '%u %a' /backups "/backups/$snapshot" | xargs)"
[ "$mode" = "10001 700 10001 600" ] || fail "snapshot permissions are $mode"
enroll after

out="$(restore "$snapshot")" && fail "restored under a running control plane"
grep -q 'stop it first' <<<"$out" || fail "unexpected refusal: $out"
stop
out="$(restore "$snapshot")" || fail "restore failed: $out"
grep -q 'kept in /data/runnerhub.db.replaced-' <<<"$out" || fail "unexpected output: $out"

start
listed="$(hosts)"
grep -q '"before"' <<<"$listed" || fail "the restored database lost a host"
if grep -q '"after"' <<<"$listed"; then fail "the database was not restored"; fi

# Undo it with the path the restore printed.
stop
replaced="$(sed -n 's/^The previous database was kept in \([^ ]*\)\. .*/\1/p' <<<"$out")"
out="$(restore "$replaced")" || fail "undo failed: $out"
start
grep -q '"after"' <<<"$(hosts)" || fail "undoing the restore lost a host"
