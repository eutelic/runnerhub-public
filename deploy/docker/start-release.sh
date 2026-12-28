#!/usr/bin/env bash
# Start RunnerHub from published images and print the link that connects GitHub.
#
# Usage: bash start.sh [--url URL] [--allow-http]
#
#   --url URL      address you open RunnerHub at (default http://localhost:8080).
#                  Only for the first start; later, edit .env.
#   --allow-http   accept a plain http:// URL on your network. Sign-in cookies
#                  and the setup link then travel unencrypted.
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
while (($#)); do
  case "$1" in
    --url) (($# >= 2)) || fail "--url needs a value"; url="${2%/}"; shift 2 ;;
    --url=*) url="${1#--url=}"; url="${url%/}"; shift ;;
    --allow-http) allow_http=true; shift ;;
    -h|--help) sed -n '2,/^set -euo/{/^#/s/^# \{0,1\}//p}' "${BASH_SOURCE[0]}"; exit 0 ;;
    *) fail "unknown option: $1 (try --help)" ;;
  esac
done

compose() { docker compose --env-file "$env_file" -f "$compose_file" "$@"; }
env_value() { # Compose also accepts a quoted value
  sed -n "s/^$1=//p" "$env_file" | tail -n 1 | sed -e 's/^"\(.*\)"$/\1/' -e "s/^'\(.*\)'\$/\1/"
}
set_env() { # NAME VALUE; the callers pass only checked values
  grep -q "^$1=" "$env_file" || fail "$env_file has no $1 line"
  sed -i "s|^$1=.*|$1=$2|" "$env_file"
}
loopback() { [[ "$1" =~ ^https?://(localhost|127\.[0-9.]+|\[::1\])(:[0-9]+)?$ ]]; }

if [ -n "$url" ]; then
  [ ! -e "$env_file" ] || fail "$env_file already exists; change RUNNERHUB_PUBLIC_URL there, then run this again without --url"
  [[ "$url" =~ ^https?://([A-Za-z0-9.-]+|\[[0-9A-Fa-f:]+\])(:([0-9]{1,5}))?$ ]] ||
    fail "--url must look like https://runnerhub.example.com or http://localhost:8080"
  port="${BASH_REMATCH[3]}"
  [[ "$url" != http://\[* ]] || fail "$url is an IPv6 address, which works only behind an https:// reverse proxy. Use an IPv4 address or a name"
  if [[ "$url" = http://* ]] && ! loopback "$url" && [ "$allow_http" = false ]; then
    fail "$url is not encrypted, so others on that network could read your sign-in. Use an https:// address behind a reverse proxy, or add --allow-http if you fully trust the network"
  fi
fi

command -v docker >/dev/null 2>&1 || fail "Docker is not installed; see https://docs.docker.com/engine/install/"
docker compose version >/dev/null 2>&1 || fail "the Docker Compose plugin is missing; see https://docs.docker.com/compose/install/linux/"
docker info >/dev/null 2>&1 || fail "cannot reach Docker. Start it, or run this script with sudo if your user may not use Docker"

if [ ! -e "$env_file" ]; then
  # Every folder on this machine runs the same Compose project. New secrets
  # would lock out the agents and settings of the RunnerHub already here.
  if docker volume inspect "${COMPOSE_PROJECT_NAME:-runnerhub}_runnerhub-data" >/dev/null 2>&1; then
    fail "this machine already has RunnerHub data, but there is no .env in $here. Copy .env here from the folder you installed RunnerHub from, then run this again. If that file is lost, run $(basename "$init") first; every agent must then enroll again. To upgrade, see \"Upgrading\" in the self-hosting guide"
  fi
  bash "$init" "$env_file" >/dev/null
  say "Created $env_file with new secrets. Keep it private."
  if [ -n "$url" ]; then
    set_env RUNNERHUB_PUBLIC_URL "$url"
    if [[ "$url" = http://* ]]; then
      # Nothing else listens on that address, so publish the port it names.
      set_env RUNNERHUB_HTTP_PORT "${port:-80}"
      loopback "$url" || set_env RUNNERHUB_HTTP_BIND 0.0.0.0
    fi
  fi
fi

state_dir="$(env_value RUNNERHUB_STATE_DIR)"
state_dir="${state_dir:-/var/lib/runnerhub}"
if [ ! -d "$state_dir" ]; then
  if ! mkdir -p "$state_dir" 2>/dev/null; then
    command -v sudo >/dev/null 2>&1 || fail "create $state_dir as root, then run this again"
    say "Creating $state_dir (needs sudo)…"
    sudo mkdir -p "$state_dir"
  fi
fi

say "Starting RunnerHub. The first start downloads its images…"
started=true
compose up -d --wait || started=false
# After a port conflict, Compose can start the containers with no port at all.
if [ "$started" = true ] && ! compose port control 8080 2>/dev/null | grep -q ':[1-9]'; then
  compose up -d --wait --force-recreate || started=false
fi
if [ "$started" = false ]; then
  compose ps >&2 || true
  fail "RunnerHub did not start. If its port is taken, free it and run this again, or first change RUNNERHUB_HTTP_PORT and the port in RUNNERHUB_PUBLIC_URL in $env_file"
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
