#!/usr/bin/env bash
set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
envfile="${1:-$root/deploy/docker/.env}"
compose_file="$root/deploy/docker/compose.yaml"
# shellcheck source=scripts/json-quote.sh
source "$root/scripts/json-quote.sh"

fail() {
  echo "RunnerHub bootstrap: $*" >&2
  exit 1
}

for cmd in docker curl; do
  command -v "$cmd" >/dev/null 2>&1 || fail "$cmd is required"
done

docker compose version >/dev/null 2>&1 || fail "Docker Compose v2 is required"
[ -f "$envfile" ] || fail "$envfile does not exist; run scripts/init-docker-env.sh first"

set -a
# The generated file is intentionally shell-compatible as well as Compose-compatible.
# shellcheck disable=SC1090
source "$envfile"
set +a

required=(
  RUNNERHUB_ENROLLMENT_TOKEN
  RUNNERHUB_AGENT_SECRET
  RUNNERHUB_ADMIN_KEY
  RUNNERHUB_SCALESET_KEY
  RUNNERHUB_API_KEYS
  RUNNERHUB_GITHUB_APP_ID
  RUNNERHUB_GITHUB_APP_CLIENT_ID
  RUNNERHUB_GITHUB_APP_SLUG
  RUNNERHUB_GITHUB_APP_INSTALLATION_ID
  RUNNERHUB_GITHUB_APP_PRIVATE_KEY_FILE
  RUNNERHUB_GITHUB_URL
)
for name in "${required[@]}"; do
  [ -n "${!name:-}" ] || fail "$name is required in $envfile"
done

case "$RUNNERHUB_GITHUB_APP_ID" in
  REPLACE_*|"") fail "set RUNNERHUB_GITHUB_APP_ID in $envfile" ;;
esac
[[ "$RUNNERHUB_GITHUB_APP_ID" =~ ^[1-9][0-9]*$ ]] || fail "RUNNERHUB_GITHUB_APP_ID must be a positive integer"
case "$RUNNERHUB_GITHUB_APP_CLIENT_ID" in
  REPLACE_*|Iv1.replace-*|"") fail "set RUNNERHUB_GITHUB_APP_CLIENT_ID in $envfile" ;;
esac
case "$RUNNERHUB_GITHUB_APP_SLUG" in
  REPLACE_*|"") fail "set RUNNERHUB_GITHUB_APP_SLUG in $envfile" ;;
esac
[[ "$RUNNERHUB_GITHUB_APP_SLUG" =~ ^[A-Za-z0-9-]+$ ]] || fail "RUNNERHUB_GITHUB_APP_SLUG contains unsupported characters"
[[ "$RUNNERHUB_GITHUB_APP_INSTALLATION_ID" =~ ^[0-9]+$ ]] || fail "RUNNERHUB_GITHUB_APP_INSTALLATION_ID must be numeric"
[ -r "$RUNNERHUB_GITHUB_APP_PRIVATE_KEY_FILE" ] || fail "GitHub App private key is not readable: $RUNNERHUB_GITHUB_APP_PRIVATE_KEY_FILE"

case "$RUNNERHUB_GITHUB_URL" in
  http://*|https://*) ;;
  *) fail "RUNNERHUB_GITHUB_URL must be an http(s) repository URL" ;;
esac
case "$RUNNERHUB_GITHUB_URL" in
  *\?*|*\#*) fail "RUNNERHUB_GITHUB_URL must not contain a query or fragment" ;;
esac

github_url="${RUNNERHUB_GITHUB_URL%/}"
authority_and_path="${github_url#*://}"
path="${authority_and_path#*/}"
[ "$path" != "$authority_and_path" ] || fail "RUNNERHUB_GITHUB_URL must identify a repository"
owner="${path%%/*}"
repo="${path#*/}"
[ -n "$owner" ] && [ -n "$repo" ] && [[ "$repo" != */* ]] || fail "RUNNERHUB_GITHUB_URL must have exactly OWNER/REPOSITORY after the host"

pool_id="${RUNNERHUB_POOL_ID:-pool-docker}"
scale_name="${RUNNERHUB_SCALESET_NAME:-runnerhub}"
max_runners="${RUNNERHUB_MAX_RUNNERS:-2}"
runner_group_id="${RUNNERHUB_RUNNER_GROUP_ID:-1}"
runner_image="${RUNNERHUB_RUNNER_IMAGE:-ghcr.io/actions/actions-runner:2.339.1@sha256:c42d2486c3e48af611257202bf1616cceaa916d5b56d5a1c84a5a138d206e84f}"
pool_isolation="${RUNNERHUB_POOL_ISOLATION:-container-trusted}"
[[ "$max_runners" =~ ^[1-9][0-9]*$ ]] || fail "RUNNERHUB_MAX_RUNNERS must be a positive integer"
[[ "$runner_group_id" =~ ^[1-9][0-9]*$ ]] || fail "RUNNERHUB_RUNNER_GROUP_ID must be a positive integer"
[[ "$scale_name" =~ ^[A-Za-z0-9._-]+$ ]] || fail "RUNNERHUB_SCALESET_NAME may contain only letters, numbers, dot, underscore, and hyphen"
case "$pool_isolation" in
  container-trusted) ;;
  container-dind)
    [ "${RUNNERHUB_ALLOW_PRIVILEGED_WORKERS:-false}" = "true" ] || fail "container-dind requires RUNNERHUB_ALLOW_PRIVILEGED_WORKERS=true"
    ;;
  *) fail "RUNNERHUB_POOL_ISOLATION must be container-trusted or container-dind" ;;
esac

compose=(docker compose --env-file "$envfile" -f "$compose_file")

# Shows the logs, and mentions port 8080 only when they say it was taken.
fail_with_logs() {
  local message="$1" logs
  shift
  logs="$("${compose[@]}" logs --tail=100 "$@" 2>&1 || true)"
  printf '%s\n' "$logs" >&2
  case "$logs" in
    *"address already in use"*) message+=". The control plane listens on 127.0.0.1:8080, so port 8080 must be free" ;;
  esac
  fail "$message"
}

echo "Starting RunnerHub control plane and Docker host agent..."
if ! "${compose[@]}" up -d --build control agent; then
  fail_with_logs "docker compose could not start the stack; see the output above" control agent
fi

healthy=false
for _ in $(seq 1 60); do
  if curl --fail --silent http://127.0.0.1:8080/healthz >/dev/null 2>&1; then
    healthy=true
    break
  fi
  sleep 1
done
if [ "$healthy" != true ]; then
  fail_with_logs "control plane did not become healthy" control
fi

enrolled=false
for _ in $(seq 1 60); do
  hosts="$(curl --fail --silent -H "Authorization: Bearer ${RUNNERHUB_ADMIN_KEY}" http://127.0.0.1:8080/api/v1/hosts 2>/dev/null || true)"
  if printf '%s' "$hosts" | grep -q '"provider":"docker"' && printf '%s' "$hosts" | grep -q '"state":"online"'; then
    enrolled=true
    break
  fi
  sleep 1
done
if [ "$enrolled" != true ]; then
  "${compose[@]}" logs --tail=100 control agent >&2 || true
  fail "Docker agent did not enroll and become online"
fi

json_quote "$pool_id"
pool_id_json=$JSON_QUOTED
json_quote "$owner"
owner_json=$JSON_QUOTED
json_quote "$repo"
repo_json=$JSON_QUOTED
json_quote "$scale_name"
scale_name_json=$JSON_QUOTED
json_quote "$pool_isolation"
pool_isolation_json=$JSON_QUOTED
json_quote "$runner_image"
runner_image_json=$JSON_QUOTED
printf -v pool_payload '{\n  "id": %s,\n  "name": "runnerhub",\n  "scope": {\n    "kind": "repository",\n    "owner": %s,\n    "repository": %s\n  },\n  "labels": [%s],\n  "isolation": %s,\n  "resources": {\n    "cpuMillis": 4000,\n    "memoryBytes": 8589934592,\n    "diskBytes": 21474836480\n  },\n  "minIdle": 0,\n  "maxConcurrency": %s,\n  "runnerGroupId": %s,\n  "image": %s\n}' \
  "$pool_id_json" "$owner_json" "$repo_json" "$scale_name_json" \
  "$pool_isolation_json" "$max_runners" "$runner_group_id" "$runner_image_json"

echo "Configuring repository pool $pool_id for $owner/$repo with isolation $pool_isolation..."
# The response body says why a pool was refused.
if ! response="$(curl --fail-with-body --silent --show-error \
  -X POST \
  -H "Authorization: Bearer ${RUNNERHUB_ADMIN_KEY}" \
  -H 'Content-Type: application/json' \
  http://127.0.0.1:8080/api/v1/pools \
  -d "$pool_payload")"; then
  printf '%s\n' "$response" >&2
  fail "RunnerHub refused the pool configuration"
fi

echo "Starting outbound GitHub scale-set listener..."
if ! "${compose[@]}" --profile autoscale up -d --build scaleset; then
  "${compose[@]}" --profile autoscale logs --tail=100 control scaleset >&2 || true
  fail "docker compose could not start the scale-set listener; see the output above"
fi

listener_ready=false
for _ in $(seq 1 60); do
  # Capture the logs first: grep -q stops reading at the first match, and pipefail
  # then reports the still-writing logs command as failed. A failure means try again.
  if logs="$("${compose[@]}" --profile autoscale logs --no-color scaleset 2>/dev/null)" &&
    grep -q 'scale-set listener ready' <<<"$logs"; then
    listener_ready=true
    break
  fi
  container_id="$("${compose[@]}" --profile autoscale ps -q scaleset 2>/dev/null || true)"
  if [ -n "$container_id" ]; then
    running="$(docker inspect -f '{{.State.Running}}' "$container_id" 2>/dev/null || true)"
    if [ "$running" = "false" ]; then
      "${compose[@]}" --profile autoscale logs --tail=100 scaleset >&2 || true
      fail "scale-set listener exited during GitHub setup"
    fi
  fi
  sleep 1
done
if [ "$listener_ready" != true ]; then
  "${compose[@]}" --profile autoscale logs --tail=100 scaleset >&2 || true
  fail "scale-set listener did not become ready"
fi

cat <<EOF
RunnerHub automatic Docker setup is running.

Repository: $owner/$repo
Pool:       $pool_id
Runs-on:    $scale_name
Isolation:  $pool_isolation

Use this in the repository workflow:

  runs-on: $scale_name

Inspect the listener with:
  docker compose --env-file "$envfile" -f "$compose_file" --profile autoscale logs -f scaleset
EOF
