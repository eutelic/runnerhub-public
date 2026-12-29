#!/usr/bin/env bash
# Start a rendered TrueNAS catalog scenario with locally built images and check
# that it survives a restart and an update. Rendering alone cannot detect a
# service that fails under the catalog's reduced container capabilities.
#
# Starts a RunnerHub agent with access to the Docker daemon in use. Run it only
# against a disposable daemon, never one that already serves RunnerHub.
#
# usage: test-live-start.sh SCENARIO RENDERED_COMPOSE [LOCAL_IMAGE_PREFIX]
set -euo pipefail

scenario="${1:?scenario name}"
rendered="${2:?rendered compose file}"
prefix="${3:-runnerhub-ci}"
socket="${DOCKER_HOST:-unix:///var/run/docker.sock}"
case "$socket" in
  unix://*) socket="${socket#unix://}" ;;
  *) echo "a unix Docker socket is required" >&2; exit 1 ;;
esac

tmp="$(mktemp -d "${RUNNER_TEMP:-/tmp}/runnerhub-catalog.XXXXXX")"
root="$tmp/state"
file="$tmp/compose.yaml"
project="rh-catalog-$scenario-${GITHUB_RUN_ID:-local}-$$"
port="$(python3 -c 'import socket; s=socket.socket(); s.bind(("127.0.0.1", 0)); print(s.getsockname()[1])')"
url="http://127.0.0.1:$port"

compose() { docker compose -p "$project" -f "$file" "$@"; }
# State belongs to container users, so read and write it from a container.
as_root() { docker run --rm -i --user 0 --entrypoint /bin/sh -v "$root:/state" "$prefix-control" -c "$1"; }
cleanup() {
  status=$?
  if [ "$status" -ne 0 ]; then
    compose ps -a >&2 || true
    compose logs --no-color --tail 40 >&2 || true
  fi
  if [ -f "$file" ] && ! compose down --remove-orphans >"$tmp/down.log" 2>&1; then
    cat "$tmp/down.log" >&2
    echo "[fail] $scenario: could not stop the test services; state kept in $tmp" >&2
    exit 1
  fi
  for network in "${created_networks[@]}"; do
    docker network rm "$network" >/dev/null || status=1
  done
  if [ -d "$root" ] && ! as_root 'rm -rf /state/*' || ! rm -rf "$tmp"; then
    echo "[fail] $scenario: could not remove test state in $tmp" >&2
    exit 1
  fi
  exit "$status"
}
created_networks=()
trap cleanup EXIT

mkdir -p "$root"
python3 - "$rendered" "$file" "$root" "$prefix" "$port" "$socket" "$project" <<'PY'
import re, sys
source, target, root, prefix, port, socket, project = sys.argv[1:]
text = open(source).read()
text = re.sub(r"(?m)^name: .*$", f"name: {project}", text, count=1)
text = re.sub(r"(?m)^    name: [0-9a-f]+_default$", f"    name: {project}_default", text)
text = re.sub(r"(RUNNERHUB_PUBLIC_URL: http://127\.0\.0\.1):\d+", rf"\1:{port}", text)
# The template's network name is fixed, so keep concurrent runs apart.
text, shared = re.subn(r"ix-internal-[a-z0-9-]+-runnerhub-net", f"{project}-internal", text)
if not shared:
    sys.exit("unexpected rendered compose: no shared RunnerHub network")
text = text.replace("/opt/tests/mnt/runnerhub", root)
text, images = re.subn(r"image: ghcr\.io/eutelic/runnerhub-([a-z]+):\S+", rf"image: {prefix}-\1", text)
text, ports = re.subn(r'published: "\d+"', f'published: "{port}"', text)
text = text.replace("source: /var/run/docker.sock", f"source: {socket}")
if images < 3 or ports != 1:
    sys.exit(f"unexpected rendered compose: {images} images, {ports} published ports")
open(target, "w").write(text)
PY

services="runnerhub-agent runnerhub-control runnerhub-init"
has_scaleset=false
case "$scenario" in
  basic|control-network) ;;
  github-dashboard|github-host-path) has_scaleset=true; services="$services runnerhub-scaleset" ;;
  *) echo "unknown scenario: $scenario" >&2; exit 1 ;;
esac
test "$(compose config --services | sort | xargs)" = "$services" || {
  echo "[fail] $scenario: expected services: $services" >&2
  exit 1
}
# Networks a user added to the app must exist before it starts.
external="$(compose config --format json | python3 -c '
import json, sys
for network in json.load(sys.stdin).get("networks", {}).values():
    if network.get("external"):
        print(network["name"])
')"
for network in $external; do
  docker network inspect "$network" >/dev/null 2>&1 && continue
  docker network create "$network" >/dev/null
  created_networks+=("$network")
done
if [ "$scenario" = control-network ]; then
  compose config --format json | python3 -c '
import json, sys
config = json.load(sys.stdin)
attached = {name: set(s.get("networks") or {}) for name, s in config["services"].items()}
shared = attached["runnerhub-control"] & attached["runnerhub-agent"]
extra = attached["runnerhub-control"] - attached["runnerhub-agent"]
if len(shared) != 1 or len(extra) != 1:
    sys.exit(f"[fail] unexpected networks: {attached}")
if config["networks"][shared.pop()].get("internal"):
    sys.exit("[fail] the shared network blocks outbound access")
'
fi
compose config --format json | python3 -c '
import json, sys
services = json.load(sys.stdin)["services"]
for name, service in services.items():
    want = ["CHOWN", "SETGID", "SETUID"] if name in ("runnerhub-control", "runnerhub-scaleset") else []
    if name == "runnerhub-agent":
        want = ["CHOWN", "DAC_OVERRIDE", "FOWNER"]
    if service.get("cap_drop") != ["ALL"] or sorted(service.get("cap_add") or []) != want or service.get("privileged"):
        sys.exit(f"[fail] unexpected privileges for {name}")
    if not {"no-new-privileges=true", "no-new-privileges:true"} & set(service.get("security_opt") or []):
        sys.exit(f"[fail] {name} may gain privileges")
'
if [ "$scenario" = github-host-path ]; then
  # The optional form fields must reach the control plane.
  compose config --format json | python3 -c '
import json, sys
control = json.load(sys.stdin)["services"]["runnerhub-control"]
env = control["environment"]
if env.get("TZ") != "Europe/London" or env.get("RUNNERHUB_CATALOG_CI_EXTRA") != "extra":
    sys.exit("[fail] timezone or additional environment variable is missing")
if not any(v["target"] == "/mnt/extra" and v.get("read_only") for v in control["volumes"]):
    sys.exit("[fail] additional storage is not mounted")
'
fi
container_ids() { compose ps -q | sort; }

wait_healthy() {
  compose up -d --wait --wait-timeout 90 --pull never "$@" >"$tmp/up.log" 2>&1 || {
    cat "$tmp/up.log" >&2
    echo "[fail] $scenario: services did not become healthy" >&2
    return 1
  }
  curl --fail --silent "$url/healthz" >/dev/null
  test -n "$(as_root 'cat /state/agent-state/agent-credentials.json')"
}
secret_hash() { as_root 'cd /state/secrets && sha256sum admin-key agent-secret enrollment-token scaleset-key | sha256sum'; }

wait_healthy
before="$(secret_hash)"
first_ids="$(container_ids)"
echo "[ ok ] $scenario: clean install is healthy"

# A healthy agent can still be unable to start workers. Repeat what it does with
# each worker's credential: give it to the runner user, have the Docker daemon
# mount it from the same path, and overwrite it as a retried start would.
compose exec -T -e PROBE_IMAGE="$prefix-control" runnerhub-agent sh -ec '
  dir="$RUNNERHUB_STATE_DIR/workers/catalog-probe"
  trap "rm -rf \"$dir\"" EXIT
  mkdir -p "$dir"
  chmod 0700 "$dir"
  (umask 077 && echo probe > "$dir/jitconfig")
  chown 1001:1001 "$dir/jitconfig"
  chmod 0400 "$dir/jitconfig"
  test "$(docker run --rm --pull never --user 1001:1001 --entrypoint cat \
    --mount "type=bind,src=$dir/jitconfig,dst=/jitconfig,readonly" "$PROBE_IMAGE" /jitconfig)" = probe
  echo retry > "$dir/jitconfig"
' || {
  echo "[fail] $scenario: the agent cannot hand a credential to a worker" >&2
  exit 1
}
echo "[ ok ] $scenario: the agent can hand a credential to a worker"

if [ "$scenario" = github-dashboard ]; then
  # The install notes tell the user to print a setup link in the control container.
  link="$(compose exec -T runnerhub-control runnerhub-setup-link 2>"$tmp/link.log")" || true
  [[ "$link" =~ ^"$url"/setup/github-app#token=[0-9a-f]{64}$ ]] || {
    cat "$tmp/link.log" >&2
    echo "[fail] $scenario: no setup link" >&2
    exit 1
  }
  # The form still accepts the admin key.
  # Capture output before matching it: grep -q stops reading at the first match,
  # and pipefail then reports the command that was still writing as failed.
  page="$(curl --fail --silent "$url/setup/github-app")"
  grep -q 'name="admin_key"' <<<"$page"
  key="$(compose exec -T runnerhub-control cat /run/runnerhub-secrets/admin-key)"
  submit() {
    curl --silent -H "Origin: $url" --data-urlencode "admin_key=$1" \
      --data-urlencode "owner=catalog-ci" "$url/setup/github-app"
  }
  page="$(submit wrong-key)"
  grep -q 'not valid for this RunnerHub' <<<"$page"
  page="$(submit "$key")"
  grep -q 'github.com/settings/apps/new' <<<"$page"
  grep -q "$url/setup/github-app/callback" <<<"$page"
  echo "[ ok ] $scenario: a setup link prints and the generated admin key works"

  # Stand in for GitHub's reply: save an App the way setup does, then restart.
  openssl genrsa 2048 2>/dev/null | as_root 'cat > /state/github-app/private-key.pem'
  as_root 'cat > /state/github-app/app.json' <<'JSON'
{"app_id":123456789,"client_id":"Iv1.catalog-ci","client_secret":"catalog-ci","slug":"runnerhub-catalog-ci"}
JSON
  as_root 'chown 10001:10001 /state/github-app/* && chmod 0600 /state/github-app/*'
fi

# Datasets private to the service user must stay usable without DAC_OVERRIDE,
# and a restored database owned by another user must still be repaired.
compose stop >/dev/null 2>&1
as_root 'chown 10001:10001 /state/data && chmod 0700 /state/data &&
  chown 0:0 /state/data/runnerhub.db && chmod 0600 /state/data/runnerhub.db'
if [ "$has_scaleset" = true ]; then
  as_root 'chown 10001:10001 /state/scaleset-state && chmod 0700 /state/scaleset-state'
fi
compose start >/dev/null 2>&1
wait_healthy
test "$(container_ids)" = "$first_ids"
test "$(as_root 'stat -c "%u" /state/data /state/data/runnerhub.db | xargs')" = "10001 10001"
echo "[ ok ] $scenario: healthy after a restart"

check_saved_app() {
  logs="$(compose logs --no-color runnerhub-scaleset)"
  grep -q 'using GitHub App created from the dashboard' <<<"$logs"
  login="$(curl --silent --output /dev/null --write-out '%{http_code} %{redirect_url}' "$url/auth/github/login")"
  python3 - "$login" "$url" <<'PY'
import sys
from urllib.parse import parse_qs, urlsplit
status, target = sys.argv[1].split(" ", 1)
query = parse_qs(urlsplit(target).query)
assert status == "302" and query["client_id"] == ["Iv1.catalog-ci"], sys.argv[1]
assert query["redirect_uri"] == [sys.argv[2] + "/auth/github/callback"], sys.argv[1]
PY
  echo "[ ok ] $scenario: control plane and listener both use the saved App"
}
if [ "$scenario" = github-dashboard ]; then check_saved_app; fi

wait_healthy --force-recreate
test "$(secret_hash)" = "$before"
if [ "$scenario" = github-dashboard ]; then check_saved_app; fi
test -z "$(comm -12 <(container_ids) <(printf '%s\n' "$first_ids"))"
if [ "$has_scaleset" = true ]; then
  test "$(as_root 'stat -c "%u %a" /state/scaleset-state/registrations')" = "10001 700"
fi
echo "[ ok ] $scenario: healthy with the same secrets after an update"
