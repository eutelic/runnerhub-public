#!/usr/bin/env bash
# Run a disposable, fully separate RunnerHub "customer" install on this machine.
#
# The instance runs the release Compose stack inside its own Docker-in-Docker
# daemon (container runnerhub-dev-docker). Its control plane, agent, workers,
# database and secrets never share a Docker daemon, port or credential with
# any other RunnerHub on the host. It uses its own GitHub App. The daemon
# restarts with the host and is capped in CPU and memory.
#
# Usage: bash scripts/dev-instance.sh <command> [options]
#
#   verify               test local enrollment and restart without a GitHub App
#   init                 create the instance's .env (first time only)
#   up [--images REF]    build/load images and start the instance
#                        REF = local (default: build this checkout), or a
#                        published tag such as v0.1.0, latest, sha-<commit>
#   update               pull newer images if a published tag is running
#                        (safe to run from cron; skips local builds)
#   ci PATH --offline    run the tester smoke step locally without GitHub
#   ci OWNER/REPO        --check, --run or --watch ID (private tester repo)
#   setup-link           print a new one-time link to create the GitHub App
#   status               show containers and the dashboard URL
#   logs [SERVICE]       follow logs (control, agent, scaleset)
#   shell                open a shell in the instance's Docker daemon
#   down                 stop the instance, keep its data
#   reset                delete the instance and all of its data (keeps .env)
#
# Environment:
#   RUNNERHUB_DEV_HOME        config directory (default ~/.runnerhub-dev)
#   RUNNERHUB_DEV_PUBLIC_URL  dashboard URL used by init
#                             (default http://localhost:18080; an https URL
#                             means a TLS proxy forwards to localhost:18080)
#   RUNNERHUB_DEV_CPUS        CPU count for the whole instance (default 8)
#   RUNNERHUB_DEV_MEMORY      memory for the whole instance (default 16g)
#                             init saves both in .env; edit them there and
#                             run down, then up, to change them
set -euo pipefail

repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
dev_home="${RUNNERHUB_DEV_HOME:-$HOME/.runnerhub-dev}"
env_file="$dev_home/.env"
container=runnerhub-dev-docker
data_volume=runnerhub-dev-docker-data
state_volume=runnerhub-dev-agent-state
dind_image='docker:29.8.1-dind@sha256:3f3c01aaaebf7cce837356b688b7c059a4749f10bd7660dec7c58fc454a283f0'
inner_dir=/srv/runnerhub
images=(runnerhub-control runnerhub-agent runnerhub-scaleset)

fail() { printf '[dev-instance] %s\n' "$*" >&2; exit 1; }
say() { printf '[dev-instance] %s\n' "$*"; }

# lock serializes commands that change the instance, so a cron update never
# interleaves with up, down, reset or another update. Pass -n to give up
# instead of waiting. The lock is released when the script exits. It is named
# after the container, not RUNNERHUB_DEV_HOME, because every config directory
# shares that container. Without flock, update refuses to run.
lock() {
  command -v flock >/dev/null 2>&1 || return 0
  mkdir -p "$HOME/.cache"
  exec 9>"$HOME/.cache/$container.lock"
  flock "$@" 9
}

env_value() {
  sed -n "s/^$1=//p" "$env_file" | tail -n 1
}

inner() { docker exec "$container" "$@"; }

inner_compose() {
  local tag="$1"; shift
  local files=(-f "$inner_dir/compose.yaml")
  if [ "$tag" = dev ]; then
    files+=(-f "$inner_dir/compose.local.yaml")
  fi
  docker exec -e RUNNERHUB_IMAGE_TAG="$tag" "$container" \
    docker compose --project-name runnerhub --env-file "$inner_dir/.env" "${files[@]}" "$@"
}

running() {
  [ "$(docker inspect -f '{{.State.Running}}' "$container" 2>/dev/null || true)" = true ]
}

cmd_init() {
  [ -e "$env_file" ] && fail "$env_file already exists"
  local url="${RUNNERHUB_DEV_PUBLIC_URL:-http://localhost:18080}"
  [[ "$url" =~ ^https?://([^/:]+)(:([0-9]+))?/?$ ]] || fail "RUNNERHUB_DEV_PUBLIC_URL must look like http://host:port"
  local host="${BASH_REMATCH[1]}" port="${BASH_REMATCH[3]:-80}"
  local bind=0.0.0.0
  case "$host" in localhost|127.0.0.1) bind=127.0.0.1 ;; esac
  # Behind a TLS proxy the dashboard itself stays on loopback.
  case "$url" in https://*) bind=127.0.0.1; port=18080 ;; esac

  mkdir -p "$dev_home"
  chmod 700 "$dev_home"
  RUNNERHUB_IMAGE_TAG=dev bash "$repo_root/deploy/docker/init-release-env.sh" "$env_file" >/dev/null
  sed -i \
    -e "s|^RUNNERHUB_PUBLIC_URL=.*|RUNNERHUB_PUBLIC_URL=${url%/}|" \
    -e "s|^RUNNERHUB_HTTP_BIND=.*|RUNNERHUB_HTTP_BIND=0.0.0.0|" \
    -e "s|^RUNNERHUB_HTTP_PORT=.*|RUNNERHUB_HTTP_PORT=8080|" \
    -e "s|^RUNNERHUB_HOST_NAME=.*|RUNNERHUB_HOST_NAME=dev-docker|" \
    "$env_file"
  cat >>"$env_file" <<EOF

# Dev-instance only: where the dashboard is published on the real host.
RUNNERHUB_DEV_BIND=$bind
RUNNERHUB_DEV_PORT=$port
# Limits for the whole instance, workers included.
RUNNERHUB_DEV_CPUS=${RUNNERHUB_DEV_CPUS:-8}
RUNNERHUB_DEV_MEMORY=${RUNNERHUB_DEV_MEMORY:-16g}
EOF
  cat <<EOF
Created $env_file

Next:
  1. bash scripts/dev-instance.sh up
  2. Open the one-time setup link that "up" prints and create a NEW GitHub App
     for this instance (never reuse your production App). The link works for an
     hour; print another with: bash scripts/dev-instance.sh setup-link
  3. Install the App on test repositories only
EOF
}

# app_configured reports whether .env names a GitHub App created by hand.
# Placeholders from older versions of init count as unset.
app_configured() {
  local name value
  for name in ID CLIENT_ID SLUG; do
    value="$(env_value "RUNNERHUB_GITHUB_APP_$name")"
    case "$value" in ''|REPLACE_WITH*) ;; *) return 0 ;; esac
  done
  [ -e "$dev_home/github-app.pem" ] || [ -e "$dev_home/github-client-secret" ]
}

check_config() {
  [ -f "$env_file" ] || fail "no instance yet; run: bash scripts/dev-instance.sh init"
  app_configured || return 0
  local name value
  for name in ID CLIENT_ID SLUG; do
    value="$(env_value "RUNNERHUB_GITHUB_APP_$name")"
    case "$value" in ''|REPLACE_WITH*) fail "set RUNNERHUB_GITHUB_APP_$name in $env_file, or remove every GitHub App value and file to create the App from the dashboard" ;; esac
  done
  [ -s "$dev_home/github-app.pem" ] || fail "missing $dev_home/github-app.pem"
  [ -s "$dev_home/github-client-secret" ] || fail "missing $dev_home/github-client-secret"
}

# install_config copies .env into the instance. GitHub App settings are only
# passed on when complete, so the dashboard can otherwise create the App.
install_config() {
  inner mkdir -p "$inner_dir" /var/lib/runnerhub
  if app_configured; then
    # Swap files into place so an interrupted run never leaves one missing.
    local file
    for file in github-app.pem github-client-secret; do
      docker exec -i "$container" sh -c "umask 077; cat > $inner_dir/$file.new && mv $inner_dir/$file.new $inner_dir/$file" <"$dev_home/$file"
    done
    {
      grep -Ev '^RUNNERHUB_GITHUB_(APP_PRIVATE_KEY|CLIENT_SECRET)_FILE=' "$env_file"
      printf '\nRUNNERHUB_GITHUB_APP_PRIVATE_KEY_FILE=%s\n' "$inner_dir/github-app.pem"
      printf 'RUNNERHUB_GITHUB_CLIENT_SECRET_FILE=%s\n' "$inner_dir/github-client-secret"
    }
  else
    grep -Ev '^RUNNERHUB_GITHUB_(APP_ID|APP_CLIENT_ID|APP_SLUG|APP_PRIVATE_KEY_FILE|CLIENT_SECRET_FILE)=' "$env_file"
  fi | docker exec -i "$container" sh -c "umask 077; cat > $inner_dir/.env.new && mv $inner_dir/.env.new $inner_dir/.env"
}

# instance_cpus picks the last CPUs containers may use. The agent counts the
# CPUs it may run on, so pinning also makes RunnerHub schedule within the cap;
# a CPU quota would leave it advertising the whole machine.
instance_cpus() {
  local want allowed part ids=()
  want="$(env_value RUNNERHUB_DEV_CPUS)"; want="${want:-8}"
  [[ "$want" =~ ^[1-9][0-9]*$ ]] || fail "RUNNERHUB_DEV_CPUS must be a whole number"
  allowed="$(docker run --rm --entrypoint sed "$dind_image" -n 's/^Cpus_allowed_list:[[:space:]]*//p' /proc/self/status)"
  [ -n "$allowed" ] || fail "cannot read which CPUs containers may use"
  for part in ${allowed//,/ }; do
    # shellcheck disable=SC2207 # seq prints plain numbers.
    ids+=($(seq "${part%-*}" "${part#*-}"))
  done
  ((want < ${#ids[@]})) || want="${#ids[@]}"
  local IFS=,
  printf '%s' "${ids[*]:${#ids[@]}-want}"
}

start_daemon() {
  if running; then return; fi
  local cpus memory
  cpus="$(instance_cpus)"
  memory="$(env_value RUNNERHUB_DEV_MEMORY)"; memory="${memory:-16g}"
  # All state is in the two volumes. Recreating a stopped daemon container
  # applies the current address, limits and restart policy.
  docker rm "$container" >/dev/null 2>&1 || true
  say "starting isolated Docker daemon ($container, CPUs $cpus, memory $memory)"
  docker run -d --privileged --name "$container" \
    --restart unless-stopped \
    --cpuset-cpus "$cpus" \
    --memory "$memory" --memory-swap "$memory" \
    --label io.runnerhub-dev.instance=true \
    --publish "$(env_value RUNNERHUB_DEV_BIND):$(env_value RUNNERHUB_DEV_PORT):8080" \
    --volume "$data_volume:/var/lib/docker" \
    --volume "$state_volume:/var/lib/runnerhub" \
    --env DOCKER_TLS_CERTDIR= \
    "$dind_image" dockerd --host=unix:///var/run/docker.sock >/dev/null
  for _ in $(seq 1 60); do
    inner docker info >/dev/null 2>&1 && return
    sleep 1
  done
  fail "the isolated Docker daemon did not start; see: docker logs $container"
}

load_local_images() {
  local version
  version="dev-$(git -C "$repo_root" rev-parse --short HEAD)"
  git -C "$repo_root" diff --quiet HEAD || version="$version-dirty"
  local refs=()
  for image in "${images[@]}"; do
    local target="${image#runnerhub-}"
    say "building $image from this checkout ($version)"
    docker build --quiet --target "$target" --build-arg VERSION="$version" \
      --tag "ghcr.io/eutelic/$image:dev" --file "$repo_root/deploy/docker/Dockerfile" "$repo_root" >/dev/null
    refs+=("ghcr.io/eutelic/$image:dev")
  done
  say "loading images into the isolated daemon"
  docker save "${refs[@]}" | docker exec -i "$container" docker load >/dev/null
  # Keep the real host's image list free of dev tags; layers stay cached.
  docker image rm "${refs[@]}" >/dev/null
}

registry_login() {
  local token
  if command -v gh >/dev/null 2>&1 && token="$(gh auth token 2>/dev/null)"; then
    printf '%s' "$token" | docker exec -i "$container" docker login ghcr.io -u runnerhub-dev --password-stdin >/dev/null 2>&1 \
      || say "GHCR login failed; continuing (works if the images are public)"
  fi
}

cmd_up() {
  local ref=local
  while (($#)); do
    case "$1" in
      --images) (($# >= 2)) || fail "--images needs a value"; ref="$2"; shift 2 ;;
      *) fail "unknown option: $1" ;;
    esac
  done
  check_config
  if [ "$ref" = local ]; then
    docker buildx version >/dev/null 2>&1 ||
      fail "Building local images requires Docker Buildx. Install docker-buildx-plugin (docker-buildx in some distributions), then check it with docker buildx version."
  fi
  lock
  start_daemon

  install_config
  docker cp -q "$repo_root/deploy/docker/compose.release.yaml" "$container:$inner_dir/compose.yaml"

  local tag
  if [ "$ref" = local ]; then
    tag=dev
    load_local_images
    printf 'services:\n  control:\n    pull_policy: never\n  agent:\n    pull_policy: never\n  scaleset:\n    pull_policy: never\n' \
      | docker exec -i "$container" sh -c "cat > $inner_dir/compose.local.yaml"
  else
    tag="$ref"
    registry_login
  fi

  say "starting RunnerHub ($tag)"
  # Recreate even when images are unchanged: entrypoints read the GitHub App
  # files only at startup, and Compose does not notice changed file contents.
  inner_compose "$tag" up -d --force-recreate --wait --wait-timeout 180
  # Only now does nothing mount the files of a removed manual App.
  app_configured || inner rm -f "$inner_dir/github-app.pem" "$inner_dir/github-client-secret"
  cmd_status
  print_setup_link "$tag"
}

# print_setup_link shows how to create the GitHub App, unless one is set. A
# failure never fails the caller. Images from before setup links lack the
# command, so their users get the admin key instructions.
print_setup_link() {
  local tag="$1" url link
  app_configured && return 0
  if inner_compose "$tag" exec -T control test -e /github-app/app.json 2>/dev/null; then
    return 0
  fi
  url="$(env_value RUNNERHUB_PUBLIC_URL)"
  link="$(inner_compose "$tag" exec -T control runnerhub-setup-link 2>/dev/null)" || link=
  case "$link" in
    *'#token='*)
      say "create this instance's GitHub App with this link (works once, within an hour; keep it private):"
      printf '\n  %s\n\n' "$link"
      case "$url" in
        http://localhost|http://localhost[:/]*|http://127.*) ;;
        http://*) say "warning: this link crosses the network unencrypted; open it only on a network you trust" ;;
      esac
      ;;
    *)
      say "create this instance's GitHub App at ${url%/}/setup/github-app"
      say "when asked for the admin key, use RUNNERHUB_ADMIN_KEY from $env_file"
      ;;
  esac
}

cmd_setup_link() {
  [ -f "$env_file" ] || fail "no instance yet; run: bash scripts/dev-instance.sh init"
  running || fail "not running; run: bash scripts/dev-instance.sh up"
  local image
  image="$(control_image)"
  [ -n "$image" ] || fail "no control container; run: bash scripts/dev-instance.sh up"
  if app_configured || inner docker exec runnerhub-control-1 test -e /github-app/app.json; then
    fail "this instance already has a GitHub App"
  fi
  print_setup_link "${image##*:}"
}

control_image() {
  inner docker inspect -f '{{.Config.Image}}' runnerhub-control-1 2>/dev/null || true
}

cmd_update() {
  command -v flock >/dev/null 2>&1 || fail "update needs flock (util-linux)"
  lock -n || { say "another command is changing the instance; skipping"; return; }
  running || { say "not running; nothing to update"; return; }
  local image tag
  image="$(control_image)"
  [ -n "$image" ] || fail "no control container; run: bash scripts/dev-instance.sh up"
  tag="${image##*:}"
  if [ "$tag" = dev ]; then
    say "running a local build; not updating"
    return
  fi
  if [ "$tag" = latest ]; then
    # Compose changes can ship without new images, so the image's revision
    # label may be older than the Compose file. Follow main instead.
    local compose
    if git -C "$repo_root" fetch --quiet origin +refs/heads/main:refs/remotes/origin/main \
      && compose="$(git -C "$repo_root" show refs/remotes/origin/main:deploy/docker/compose.release.yaml)"; then
      printf '%s\n' "$compose" | docker exec -i "$container" sh -c "cat > $inner_dir/compose.yaml.new && mv $inner_dir/compose.yaml.new $inner_dir/compose.yaml"
    else
      say "cannot read main; keeping the current Compose file"
    fi
  fi
  registry_login
  inner_compose "$tag" pull --quiet
  # Deploy exactly what was pulled. Service tags are promoted one at a time, so
  # a pull during publishing can mix releases; the next update corrects it.
  # Only changed services are recreated.
  inner_compose "$tag" up -d --pull never --wait --wait-timeout 180
  inner docker image prune -f >/dev/null
  say "up to date with $tag"
}

cmd_status() {
  running || { say "not running"; return; }
  local tag
  tag="$(control_image)"
  inner docker ps --format 'table {{.Names}}\t{{.Status}}\t{{.Image}}'
  say "dashboard: $(env_value RUNNERHUB_PUBLIC_URL)  (control image: ${tag:-none})"
}

cmd_logs() {
  running || fail "not running"
  docker exec "$container" sh -c "cd $inner_dir && docker compose --project-name runnerhub --env-file .env -f compose.yaml logs --tail 200 -f ${1:-}"
}

cmd_down() {
  lock
  running || { say "not running"; return; }
  docker exec "$container" sh -c "cd $inner_dir && docker compose --project-name runnerhub --env-file .env -f compose.yaml stop" || true
  docker stop -t 60 "$container" >/dev/null
  say "stopped; data kept. Start again with: bash scripts/dev-instance.sh up"
}

cmd_reset() {
  lock
  docker rm -f "$container" >/dev/null 2>&1 || true
  docker volume rm "$data_volume" "$state_volume" >/dev/null 2>&1 || true
  say "instance deleted (config in $dev_home kept). Runner registrations it left on GitHub expire on their own."
}

case "${1:-}" in
  verify) shift; exec python3 "$repo_root/scripts/dev_enrollment.py" "$@" ;;
  init) shift; cmd_init "$@" ;;
  up) shift; cmd_up "$@" ;;
  update) cmd_update ;;
  ci) shift; exec python3 "$repo_root/scripts/dev_ci.py" "$@" ;;
  setup-link) cmd_setup_link ;;
  status) cmd_status ;;
  logs) shift; cmd_logs "$@" ;;
  shell) running || fail "not running"; docker exec -it "$container" sh ;;
  down) cmd_down ;;
  reset) cmd_reset ;;
  *) sed -n '2,36p' "$0" | sed 's/^# \{0,1\}//'; exit 1 ;;
esac
