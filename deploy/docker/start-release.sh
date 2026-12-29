#!/usr/bin/env bash
# Start RunnerHub from published images and print the link that connects GitHub.
#
# Usage: bash start.sh [--url URL] [--allow-http] [--pull never]
#
#   --url URL      address you open RunnerHub at (default http://localhost:8080).
#                  Only for the first start; later, edit .env.
#   --allow-http   accept a plain http:// URL on your network. Sign-in cookies
#                  and the setup link then travel unencrypted.
#   --pull never   use images already on this machine, without downloading.
#
# Safe to run again: it keeps an existing .env and all data. The self-host
# bundle ships this file as start.sh.
set -euo pipefail

say() { printf '%s\n' "$*"; }
fail() { printf 'error: %s\n' "$*" >&2; exit 1; }

here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
env_file="$here/.env"
init="$here/init-env.sh" compose_file="$here/compose.yaml"
if [ -f "$here/compose.release.yaml" ]; then # a repository checkout
  init="$here/init-release-env.sh" compose_file="$here/compose.release.yaml"
fi

url='' allow_http=false
pull=()
while (($#)); do
  case "$1" in
    --url) (($# >= 2)) || fail "--url needs a value"; url="${2%/}"; shift 2 ;;
    --url=*) url="${1#--url=}"; url="${url%/}"; shift ;;
    --pull) [ "${2:-}" = never ] || fail "use --pull never for local images"; pull=(--pull never); shift 2 ;;
    --allow-http) allow_http=true; shift ;;
    -h|--help) sed -n '2,/^set -euo/{/^#/s/^# \{0,1\}//p}' "${BASH_SOURCE[0]}"; exit 0 ;;
    *) fail "unknown option: $1 (try --help)" ;;
  esac
done

compose() { docker compose --env-file "$env_file" -f "$compose_file" "$@"; }
env_value() { # Compose also accepts a quoted value
  sed -n "s/^$1=//p" "$env_file" | tail -n 1 | sed -e 's/^"\(.*\)"$/\1/' -e "s/^'\(.*\)'\$/\1/"
}
loopback() { [[ "$1" =~ ^https?://(localhost|127\.[0-9.]+|\[::1\])(:[0-9]+)?$ ]]; }

if [ -L "$env_file" ] && [ ! -e "$env_file" ]; then
  fail "$env_file is a broken link. Restore the file it points to, then run this again."
fi
if [ -n "$url" ]; then
  [ ! -e "$env_file" ] || fail "$env_file already exists; change RUNNERHUB_PUBLIC_URL there, then run this again without --url"
  [[ "$url" =~ ^https?://([A-Za-z0-9.-]+|\[[0-9A-Fa-f:]+\])(:([0-9]{1,5}))?$ ]] ||
    fail "--url must look like https://runnerhub.example.com or http://localhost:8080"
  port="${BASH_REMATCH[3]}"
  if [ -n "$port" ] && ((10#$port < 1 || 10#$port > 65535)); then
    fail "choose a port from 1 to 65535 in --url"
  fi
  [[ "$url" != http://\[* ]] || fail "$url is an IPv6 address, which works only behind an https:// reverse proxy. Use an IPv4 address or a name"
  if [[ "$url" = http://* ]] && ! loopback "$url" && [ "$allow_http" = false ]; then
    fail "$url is not encrypted, so others on that network could read your sign-in. Use an https:// address behind a reverse proxy, or add --allow-http if you fully trust the network"
  fi
fi

docker_bin="$(command -v docker)" || fail "Docker is not installed; see https://docs.docker.com/engine/install/"
# Podman reports "docker version" when linked or copied to a file named docker.
docker_path="$(readlink -f "$docker_bin" 2>/dev/null || true)"
docker_version="$(docker --version 2>/dev/null || true)"
if [[ "$docker_path" = */podman || "$docker_path" = */podman-remote || "$docker_version" = *podman* ]] ||
   [[ "$docker_version" = "docker version "* && "$(docker --help 2>/dev/null)" = *"Manage pods"* ]]; then
  fail "The docker command on this machine runs Podman. Install Docker Engine 24 or newer and use its docker command."
fi
docker compose version >/dev/null 2>&1 || fail "the Docker Compose plugin is missing; see https://docs.docker.com/compose/install/linux/"
docker compose up --help 2>/dev/null | grep -E -- '--wait([[:space:]]|$)' >/dev/null ||
  fail "this Compose plugin cannot wait for RunnerHub to start. Please update the Docker Compose plugin"
# Docker 24 to 27 print an empty version and still exit 0 when they cannot connect.
info="$(docker info --format '{{.ServerVersion}} {{json .SecurityOptions}}' 2>/dev/null)" || info=
[ -n "${info%% *}" ] || fail "cannot reach Docker. Start it, or run this script with sudo if your user may not use Docker"

[[ "$info" != *name=rootless* ]] ||
  fail "the agent needs /var/run/docker.sock. Switch from rootless Docker to the system Docker Engine"
if [[ "$info" =~ ^([0-9]+)\. ]] && ((BASH_REMATCH[1] < 24)); then
  fail "RunnerHub needs Docker Engine 24 or newer. Update Docker Engine and try again"
fi

if [ ! -e "$env_file" ]; then
  # Every folder on this machine runs the same Compose project. New secrets
  # would lock out the agents and settings of the RunnerHub already here.
  volumes="$(docker volume ls -q)" || fail "cannot check whether this machine already has RunnerHub data. See the Docker error above, then run this again"
  if grep -qxF "${COMPOSE_PROJECT_NAME:-runnerhub}_runnerhub-data" <<<"$volumes"; then
    fail "this machine already has RunnerHub data, but there is no .env in $here. Copy .env here from the folder you installed RunnerHub from, then run this again. If that file is lost, run bash $(basename "$init") first; every agent must then enroll again. To upgrade, see \"Upgrading\" in the self-hosting guide"
  fi
  bind=127.0.0.1 http_port=8080
  if [[ "$url" = http://* ]]; then
    # Nothing else listens on that address, so publish the port it names.
    http_port="${port:-80}"
    loopback "$url" || bind=0.0.0.0
  fi
  RUNNERHUB_PUBLIC_URL="${url:-http://localhost:8080}" RUNNERHUB_HTTP_BIND="$bind" RUNNERHUB_HTTP_PORT="$http_port" \
    bash "$init" "$env_file" >/dev/null
  say "Created $env_file with new secrets. Keep it private."
fi

[ -r "$env_file" ] || fail "cannot read $env_file. Run this again with sudo, or as the user who created it"
state_dir="$(env_value RUNNERHUB_STATE_DIR)"
state_dir="${state_dir:-/var/lib/runnerhub}"
if [ ! -d "$state_dir" ]; then
  if ! mkdir -p "$state_dir" 2>/dev/null; then
    command -v sudo >/dev/null 2>&1 || fail "create $state_dir as root, then run this again"
    say "Creating $state_dir (needs sudo)…"
    sudo mkdir -p "$state_dir"
  fi
fi

download_hint="Check your connection and RUNNERHUB_IMAGE_TAG in $env_file, then run this again. If the images are already here, add --pull never"
if ((${#pull[@]})); then
  say "Starting RunnerHub with local images…"
else
  say "Starting RunnerHub. The first start downloads its images, which can take a few minutes…"
  # Only Compose itself can draw live progress, so download outside the pipe below.
  if [ -t 2 ]; then
    cancelled() {
      say "Download cancelled. Run this command again to continue." >&2
      exit 130
    }
    trap cancelled INT
    compose pull || {
      [ "$?" -ne 130 ] || cancelled
      fail "could not download RunnerHub. $download_hint"
    }
    trap - INT
    pull=(--pull never)
  fi
fi
# Keep progress visible, and give a next step for common Docker errors.
up() {
  compose up -d --wait "$@" --quiet-pull ${pull[@]+"${pull[@]}"} 2>&1 | while IFS= read -r line; do
    say "$line" >&2
    case "$line" in
      *"port is already allocated"*|*"address already in use"*)
        say "Free the port or change RUNNERHUB_HTTP_PORT and RUNNERHUB_PUBLIC_URL in $env_file, then run this again" ;;
      *"No such image"*)
        say "An image is not on this machine yet. Run this again without --pull never to download it" ;;
      *"failed to resolve reference"*|*"manifest unknown"*|*"dial tcp"*|*"TLS handshake timeout"*|*"Client.Timeout exceeded"*)
        say "$download_hint" ;;
    esac
  done
}
started=true
hint="$(up)" || started=false
# After a port conflict, Compose can start the containers with no port at all.
if [ "$started" = true ] && ! compose port control 8080 2>/dev/null | grep -q ':[1-9]'; then
  hint="$(up --force-recreate)" || started=false
fi
if [ "$started" = false ]; then
  compose ps >&2 || true
  # The reason, for example a setting that RunnerHub refuses.
  compose logs --no-log-prefix --tail 5 control >&2 || true
  hint="${hint%%$'\n'*}"
  fail "RunnerHub did not start. ${hint:-Check the error above, then run this again}"
fi

public_url="$(env_value RUNNERHUB_PUBLIC_URL)"
public_url="${public_url%/}"
say ""
if [ -n "$(env_value RUNNERHUB_GITHUB_APP_ID)" ] || compose exec -T control test -e /github-app/app.json 2>/dev/null </dev/null; then
  say "RunnerHub is running. Open $public_url"
  exit 0
fi

link="$(compose exec -T control runnerhub-setup-link 2>/dev/null </dev/null)" || link=
case "$link" in
  *'#token='*) ;;
  *) fail "RunnerHub is running, but it could not make a setup link. Run this to see why: docker compose --env-file $env_file -f $compose_file exec control runnerhub-setup-link" ;;
esac
say "RunnerHub is running. Open this link to connect GitHub:"
say ""
say "  $link"
say ""
say "It works for an hour. Keep it private: whoever opens it first controls this RunnerHub."
say "Run this script again for a new one."
if loopback "$public_url"; then
  port="$(env_value RUNNERHUB_HTTP_PORT)"; port="${port:-8080}"
  # sudo usually hides SSH_CONNECTION, so always mention the tunnel.
  server="this-machine"
  [ -z "${SSH_CONNECTION:-}" ] || read -r _ _ server _ <<<"$SSH_CONNECTION"
  say ""
  say "The link opens only on this machine. If you are connected over SSH, first run this on your own computer and leave it open:"
  say "  ssh -L $port:localhost:$port ${SUDO_USER:-$(id -un)}@$server"
elif [[ "$public_url" = https://* ]]; then
  say ""
  say "Your reverse proxy must forward $public_url to http://127.0.0.1:$(env_value RUNNERHUB_HTTP_PORT)."
fi
