#!/usr/bin/env bash
# Prove that a setup link printed in the control container is accepted by the
# server running there: same user, private file, no second server started.
#
# Usage: bash deploy/docker/test-setup-link.sh [CONTROL_IMAGE]
set -euo pipefail

image="${1:-runnerhub-ci-control}"
name="setup-link-test-$$-$RANDOM"
trap 'docker rm -f -v "$name" >/dev/null 2>&1 || true' EXIT

fail() {
  docker logs --tail 20 "$name" >&2 || true
  echo "[fail] ${caps:-default capabilities}: $*" >&2
  exit 1
}

# Prints the page RunnerHub answers with. The token stays inside the container.
submit() {
  docker exec "$name" curl --silent --data-urlencode "setup_token=$1" \
    --data account=personal http://127.0.0.1:8080/setup/github-app
}

# Docker's default capabilities, and the reduced set of the TrueNAS catalog app,
# where root cannot enter the service user's private directories.
for caps in "" "--cap-drop=ALL --cap-add=CHOWN --cap-add=SETUID --cap-add=SETGID --security-opt=no-new-privileges"; do
  # shellcheck disable=SC2086 # caps is a list of options
  docker run -d --name "$name" $caps \
    -e RUNNERHUB_HTTP_ADDR=127.0.0.1:8080 \
    -e RUNNERHUB_DB=/data/runnerhub.db \
    -e RUNNERHUB_ENROLLMENT_TOKEN=test-enrollment-token \
    -e RUNNERHUB_AGENT_SECRET=test-agent-secret-012345678901234567890123456789 \
    -e RUNNERHUB_ADMIN_KEY=test-admin-key-0123 \
    -e RUNNERHUB_SCALESET_KEY=test-scaler-key-0123 \
    -e RUNNERHUB_PUBLIC_URL=http://localhost:8080 \
    -e RUNNERHUB_GITHUB_APP_DIR=/data/github-app \
    -e RUNNERHUB_GITHUB_APP_PRIVATE_KEY_FILE=/dev/null \
    -e RUNNERHUB_GITHUB_CLIENT_SECRET_FILE=/dev/null \
    "$image" >/dev/null
  ready=
  for _ in $(seq 1 60); do
    if docker exec "$name" curl --fail --silent http://127.0.0.1:8080/healthz >/dev/null 2>&1; then ready=1; break; fi
    sleep 0.5
  done
  [ -n "$ready" ] || fail "RunnerHub did not start"

  first="$(docker exec "$name" runnerhub-setup-link 2>/dev/null)" || fail "root could not print a link"
  second="$(docker exec --user runnerhub "$name" runnerhub-setup-link 2>/dev/null)" || fail "the service user could not print a link"
  [[ "$second" =~ ^http://localhost:8080/setup/github-app#token=[0-9a-f]{64}$ ]] || fail "unexpected link format"
  # Without DAC_OVERRIDE only the service user can look inside.
  mode="$(docker exec --user runnerhub "$name" stat -c '%u %g %a' /data/github-app/setup-link)"
  [ "$mode" = "10001 10001 600" ] || fail "link file is $mode"

  grep -q 'was replaced by a newer one' <<<"$(submit "${first#*#token=}")" || fail "a replaced link was accepted"
  grep -q 'github.com/settings/apps/new' <<<"$(submit "${second#*#token=}")" || fail "the newest link was refused"
  if grep -qF -e "${first#*#token=}" -e "${second#*#token=}" <<<"$(docker logs "$name" 2>&1)"; then
    fail "a token was logged"
  fi

  if docker exec -e RUNNERHUB_GITHUB_APP_ID=1 "$name" runnerhub-setup-link >/dev/null 2>&1; then
    fail "a link was printed although an App is configured"
  fi
  docker rm -f -v "$name" >/dev/null
done

printf 'Setup link container tests passed.\n'
