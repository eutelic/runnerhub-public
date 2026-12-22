#!/bin/sh

runnerhub_load_secret() {
  env_name="$1"
  file_env_name="$2"

  eval "current=\${${env_name}:-}"
  [ -n "$current" ] && return 0

  eval "secret_file=\${${file_env_name}:-}"
  [ -n "$secret_file" ] || return 0

  if [ ! -r "$secret_file" ]; then
    echo "RunnerHub cannot read $env_name from $secret_file" >&2
    return 1
  fi

  secret_value="$(cat "$secret_file")"
  if [ -z "$secret_value" ]; then
    echo "RunnerHub secret file is empty: $secret_file" >&2
    return 1
  fi

  export "$env_name=$secret_value"
}

# The helpers below run as root but must work with only CHOWN, SETUID and
# SETGID, as in the TrueNAS catalog app. Without DAC_OVERRIDE and FOWNER, root
# cannot enter a 0700 directory owned by the service user, or chmod it.

# Create or repair a private directory owned by the service user. The mode is
# set by its new owner, so an existing directory stays readable throughout.
runnerhub_private_dir() {
  # Try as the service user first: only it can reach a directory whose parent
  # is private to it.
  if setpriv --reuid=runnerhub --regid=runnerhub --init-groups /bin/sh -c '
    [ ! -L "$1" ] && mkdir -p "$1" && [ -O "$1" ] && chmod 0700 "$1"
  ' sh "$1" 2>/dev/null; then
    return 0
  fi
  if [ -L "$1" ]; then
    echo "RunnerHub directory must not be a symbolic link: $1" >&2
    return 1
  fi
  mkdir -p "$1" || return 1
  chown runnerhub:runnerhub "$1" || return 1
  setpriv --reuid=runnerhub --regid=runnerhub --init-groups chmod 0700 "$1"
}

# Prepare the container's runtime directory while root owns it. It survives
# container restarts, when it already belongs to the service user. Follow with
# runnerhub_private_dir once root has finished writing to it.
runnerhub_claim_runtime_dir() {
  if [ -L "$1" ]; then
    echo "RunnerHub runtime directory must not be a symbolic link: $1" >&2
    return 1
  fi
  mkdir -p "$1" || return 1
  chown root:root "$1" || return 1
  chmod 0700 "$1"
}
