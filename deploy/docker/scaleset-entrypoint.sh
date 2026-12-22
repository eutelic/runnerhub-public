#!/bin/sh
set -eu

. /usr/local/lib/runnerhub/secret-file.sh

# An empty key file (the release stack's /dev/null default) means the App is
# not configured here; the listener then waits for one saved in
# RUNNERHUB_GITHUB_APP_DIR by the dashboard setup flow.
if [ -n "${RUNNERHUB_GITHUB_APP_PRIVATE_KEY_FILE:-}" ] && [ -e "$RUNNERHUB_GITHUB_APP_PRIVATE_KEY_FILE" ] && [ ! -s "$RUNNERHUB_GITHUB_APP_PRIVATE_KEY_FILE" ]; then
  unset RUNNERHUB_GITHUB_APP_PRIVATE_KEY_FILE
fi
runnerhub_load_secret RUNNERHUB_CONTROL_TOKEN RUNNERHUB_CONTROL_TOKEN_FILE

# Keep the journal independent of the control database and App credentials.
export RUNNERHUB_SCALESET_STATE_DIR=/var/lib/runnerhub-scaleset/registrations
runnerhub_private_dir "$RUNNERHUB_SCALESET_STATE_DIR"

runtime_dir=/run/runnerhub
runnerhub_claim_runtime_dir "$runtime_dir"

# Docker restart policies restart the same container filesystem. Clear the
# previous process's all-listeners-ready marker before launch so an old ready
# state cannot survive while GitHub authentication or listener setup is pending.
ready_file="$runtime_dir/scaleset-ready"
rm -f "$ready_file" "$ready_file.tmp"
export RUNNERHUB_READY_FILE="$ready_file"

if [ -n "${RUNNERHUB_GITHUB_APP_PRIVATE_KEY_FILE:-}" ]; then
  source_key="$RUNNERHUB_GITHUB_APP_PRIVATE_KEY_FILE"
  if [ ! -r "$source_key" ]; then
    echo "RunnerHub scale-set listener cannot read the configured GitHub App private key: $source_key" >&2
    exit 1
  fi

  runtime_key="$runtime_dir/github-app.pem"
  rm -f "$runtime_key"
  install -m 0600 "$source_key" "$runtime_key"
  chown runnerhub:runnerhub "$runtime_key"
  export RUNNERHUB_GITHUB_APP_PRIVATE_KEY_FILE="$runtime_key"
fi
runnerhub_private_dir "$runtime_dir"

exec setpriv \
  --reuid=runnerhub \
  --regid=runnerhub \
  --init-groups \
  /usr/local/bin/runnerhub-scaleset "$@"
