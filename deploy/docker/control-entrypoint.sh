#!/bin/sh
set -eu

. /usr/local/lib/runnerhub/secret-file.sh

# The release stack always mounts these secret paths. An empty file (the
# /dev/null default) means the App is not configured here: RunnerHub then uses,
# or offers to create, an App saved in RUNNERHUB_GITHUB_APP_DIR.
for name in RUNNERHUB_GITHUB_APP_PRIVATE_KEY_FILE RUNNERHUB_GITHUB_CLIENT_SECRET_FILE; do
  eval "path=\${$name:-}"
  if [ -n "$path" ] && [ -e "$path" ] && [ ! -s "$path" ]; then
    unset "$name"
  fi
done

runnerhub_load_secret RUNNERHUB_ENROLLMENT_TOKEN RUNNERHUB_ENROLLMENT_TOKEN_FILE
runnerhub_load_secret RUNNERHUB_AGENT_SECRET RUNNERHUB_AGENT_SECRET_FILE
runnerhub_load_secret RUNNERHUB_ADMIN_KEY RUNNERHUB_ADMIN_KEY_FILE
runnerhub_load_secret RUNNERHUB_SCALESET_KEY RUNNERHUB_SCALESET_KEY_FILE
runnerhub_load_secret RUNNERHUB_VIEWER_KEY RUNNERHUB_VIEWER_KEY_FILE
runnerhub_load_secret RUNNERHUB_GITHUB_CLIENT_SECRET RUNNERHUB_GITHUB_CLIENT_SECRET_FILE
runnerhub_load_secret RUNNERHUB_ALERT_WEBHOOK_URL RUNNERHUB_ALERT_WEBHOOK_URL_FILE
runnerhub_load_secret RUNNERHUB_ALERT_WEBHOOK_TOKEN RUNNERHUB_ALERT_WEBHOOK_TOKEN_FILE
runnerhub_load_secret RUNNERHUB_ALERT_WEBHOOK_SIGNING_SECRET RUNNERHUB_ALERT_WEBHOOK_SIGNING_SECRET_FILE
runnerhub_load_secret RUNNERHUB_ALERT_WEBHOOK_DESTINATIONS RUNNERHUB_ALERT_WEBHOOK_DESTINATIONS_FILE

runtime_dir=/run/runnerhub
runnerhub_claim_runtime_dir "$runtime_dir"

if [ -n "${RUNNERHUB_GITHUB_APP_PRIVATE_KEY_FILE:-}" ]; then
  source_key="$RUNNERHUB_GITHUB_APP_PRIVATE_KEY_FILE"
  if [ ! -r "$source_key" ]; then
    echo "RunnerHub cannot read the configured GitHub App private key: $source_key" >&2
    exit 1
  fi

  runtime_key="$runtime_dir/github-app.pem"
  rm -f "$runtime_key"
  install -m 0600 "$source_key" "$runtime_key"
  chown runnerhub:runnerhub "$runtime_key"
  export RUNNERHUB_GITHUB_APP_PRIVATE_KEY_FILE="$runtime_key"
fi
runnerhub_private_dir "$runtime_dir"

# Release/TrueNAS Compose can provide the two credentials separately so the
# scaler key does not need to be repeated inside a hand-built API key string.
if [ -z "${RUNNERHUB_API_KEYS:-}" ] && [ -n "${RUNNERHUB_ADMIN_KEY:-}" ] && [ -n "${RUNNERHUB_SCALESET_KEY:-}" ]; then
  export RUNNERHUB_API_KEYS="${RUNNERHUB_ADMIN_KEY}:admin:local-admin,${RUNNERHUB_SCALESET_KEY}:scaler:scaleset-listener"
fi

# A newly-created named volume or dedicated bind mount may not retain the
# ownership baked into the image. The image uses a fixed runnerhub UID/GID, but
# repair an existing database once here as well so the first upgrade from older
# auto-assigned service UIDs and restores from backup remain readable.
#
# Root owns the directory while it is checked. Otherwise, without DAC_OVERRIDE,
# root cannot look inside a private one and would skip the checks below. The
# trap hands the directory back if a check stops startup.
trap 'chown runnerhub:runnerhub /data' EXIT
chown root:root /data

db_path="${RUNNERHUB_DB:-/data/runnerhub.db}"
case "$db_path" in
  /data/*) ;;
  *)
    echo "RunnerHub container database path must remain beneath /data: $db_path" >&2
    exit 1
    ;;
esac

repair_db_file() {
  path="$1"
  if [ -L "$path" ]; then
    echo "RunnerHub database state must not be a symbolic link: $path" >&2
    exit 1
  fi
  if [ -e "$path" ]; then
    chown runnerhub:runnerhub "$path"
  fi
}

repair_db_file "$db_path"
repair_db_file "$db_path-wal"
repair_db_file "$db_path-shm"
repair_db_file "$db_path-journal"
repair_db_file "$db_path.lock"
chown runnerhub:runnerhub /data
trap - EXIT

# This directory may be inside /data, so prepare it after /data is handed back.
if [ -n "${RUNNERHUB_GITHUB_APP_DIR:-}" ]; then
  runnerhub_private_dir "$RUNNERHUB_GITHUB_APP_DIR"
fi

exec setpriv \
  --reuid=runnerhub \
  --regid=runnerhub \
  --init-groups \
  /usr/local/bin/runnerhubd "$@"
