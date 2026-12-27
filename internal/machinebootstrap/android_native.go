package machinebootstrap

import "errors"

// ErrAndroidAgentRunning means the setup stopped before replacing anything
// because the machine's Android agent is running. Stopping it would also stop its jobs.
var ErrAndroidAgentRunning = errors.New("the Android agent is still running on this machine")

// androidAgentRunningExit is the script's exit status for that refusal.
const androidAgentRunningExit = 62

// ErrSetupRunning means that another setup on the same machine had not ended.
var ErrSetupRunning = errors.New("another setup is still running on this machine")

const setupRunningExit = 63

// This native process-provider bootstrap is intentionally a separate systemd
// service and Linux account. It never stops or replaces the existing
// runnerhub-agent Docker container, preserving ordinary RunnerHub CI.
func startAndroidNativeScript(req Request, token, tokenPath string) string {
	return commonScript(req) + "\nNATIVE_TOKEN=" + shellQuote(tokenPath) + "\n" +
		`set -eu
NATIVE_USER=runnerhub-android
NATIVE_HOME=/var/lib/runnerhub-android
STATE_DIR="$NATIVE_HOME/state"
RUNNER_BASE=/usr/local/share/runnerhub-android
RUNNER_DIR="$RUNNER_BASE/actions-runner"
SERVICE=runnerhub-android-agent
RUNNER_VERSION=2.339.1
RUNNER_SHA=54f810059f43463d2caf9d57fec2fc04fab8f57fd207c6d77be57ff7f07ba11f
if [ "$(uname -s)" != Linux ] || [ "$(uname -m)" != x86_64 ]; then
  echo "Android KVM native agent requires Linux x86_64" >&2
  exit 61
fi
# Install common runtime prerequisites on Debian/Ubuntu when missing.
# This is scoped to the native setup and does not restart Docker or the
# existing RunnerHub agent.
need_runtime_tools=false
for bin in curl tar sha256sum python3 unzip; do
  if ! command -v "$bin" >/dev/null 2>&1; then need_runtime_tools=true; fi
done
if [ "$need_runtime_tools" = true ] && command -v apt-get >/dev/null 2>&1; then
  sudo_cmd apt-get update -qq
  sudo_cmd apt-get install -y --no-install-recommends curl tar coreutils python3 unzip ca-certificates
fi
for bin in curl tar sha256sum python3 unzip bash systemctl flock; do
  if ! command -v "$bin" >/dev/null 2>&1; then
    echo "Missing prerequisite $bin on native Android KVM host" >&2
    exit 61
  fi
done
# The native account is never added to docker or sudo. The SSH bootstrap user
# temporarily uses Docker only to extract our trusted agent build.
ensure_docker
refuse_running_agent() {
  if sudo_cmd systemctl is-active --quiet "$SERVICE"; then
    echo "The Android KVM agent is still running, so setup did not replace it. Drain the host first: disable it in RunnerHub and wait for its jobs. Then run: sudo systemctl stop $SERVICE. Wait until RunnerHub shows the host as offline, and run setup again." >&2
    exit 62
  fi
}
refuse_running_agent
if ! getent group kvm >/dev/null 2>&1; then
  echo "KVM group is missing from the host" >&2
  exit 61
fi
if ! id -u "$NATIVE_USER" >/dev/null 2>&1; then
  sudo_cmd useradd --system --user-group --create-home --home-dir "$NATIVE_HOME" --shell /usr/sbin/nologin "$NATIVE_USER"
fi
sudo_cmd usermod -aG kvm "$NATIVE_USER"
for dir in "$NATIVE_HOME" "$STATE_DIR"; do
  sudo_cmd install -d -m 0700 -o "$NATIVE_USER" -g "$NATIVE_USER" "$dir"
done
# The reusable GitHub runner distribution is a root-managed trust anchor.
# Each JIT job runs in its own private copy; the native account must never
# be able to rewrite the template for subsequent jobs.
sudo_cmd install -d -m 0755 -o root -g root "$RUNNER_BASE"
# Keep other setups out until this shell ends. The lock file is never replaced,
# and jobs of the native account cannot open it.
sudo_cmd touch "$RUNNER_BASE/.setup.lock"
sudo_cmd chown "$(id -u)" "$RUNNER_BASE/.setup.lock"
sudo_cmd chmod 0600 "$RUNNER_BASE/.setup.lock"
exec 9<"$RUNNER_BASE/.setup.lock"
if ! flock -n 9; then
  echo "Another Android setup is still running on this machine" >&2
  exit 63
fi
if [ -d "$RUNNER_DIR" ] && [ ! -L "$RUNNER_DIR" ]; then
  sudo_cmd chown -R root:root "$RUNNER_DIR"
  sudo_cmd chmod -R a+rX "$RUNNER_DIR"
fi
sudo_as "$NATIVE_USER" python3 -c 'import os,fcntl,stat; s=os.stat("/dev/kvm"); assert stat.S_ISCHR(s.st_mode); fd=os.open("/dev/kvm",os.O_RDWR); assert fcntl.ioctl(fd,0xAE00,0)==12; os.close(fd)'
if [ "$(getconf _NPROCESSORS_ONLN)" -lt 4 ]; then
  echo "Android emulator needs at least 4 available CPU cores" >&2
  exit 61
fi
if ! awk '/^MemAvailable:/ { if ($2 >= 8388608) ready=1 } END { exit !ready }' /proc/meminfo; then
  echo "Android emulator needs 8 GiB available RAM" >&2
  exit 61
fi
free_kb="$(sudo_as "$NATIVE_USER" df -Pk "$NATIVE_HOME" | awk 'END {print $4}')"
if [ "$free_kb" -lt 20971520 ]; then
  echo "Android emulator needs 20 GiB available disk space" >&2
  exit 61
fi

# Pull before setting the temporary-file cleanup trap: authenticated Docker
# pulls replace shell traps while using an ephemeral registry login config.
pull_agent_image
tmp="$(mktemp -d /tmp/runnerhub-android-setup.XXXXXX)"
stage_id=""
installing_token=false
runner_stage=""
cleanup_stage() {
  rm -rf "$tmp"
  if [ -n "$runner_stage" ]; then (sudo_cmd rm -rf "$runner_stage") || true; fi
  if [ "$installing_token" = true ]; then
    (sudo_cmd rm -f "$NATIVE_TOKEN") || true
  fi
  if [ -n "$stage_id" ]; then docker_cmd rm -f "$stage_id" >/dev/null 2>&1 || true; fi
}
trap cleanup_stage 0
trap 'exit 1' 1 2 15
installed_runner_version="$(sudo_as "$NATIVE_USER" cat "$RUNNER_DIR/.runnerhub-runner-version" 2>/dev/null || true)"
# Remove what an interrupted setup left behind. Only setup uses this name.
sudo_cmd find "$RUNNER_BASE" -mindepth 1 -maxdepth 1 -type d -name '.actions-runner-setup.??????????' -exec rm -rf {} +
if [ "$installed_runner_version" != "$RUNNER_VERSION" ]; then
  echo "Downloading verified GitHub Actions runner $RUNNER_VERSION..."
  curl -fL --retry 3 --connect-timeout 15 \
    "https://github.com/actions/runner/releases/download/v$RUNNER_VERSION/actions-runner-linux-x64-$RUNNER_VERSION.tar.gz" \
    -o "$tmp/actions-runner.tar.gz"
  printf '%s  %s\n' "$RUNNER_SHA" "$tmp/actions-runner.tar.gz" | sha256sum -c -
  # GitHub's checksum-verified runner archive contains the dependency
  # installer. Stage that script in the trusted SSH user's private temporary
  # directory before running it as root. Never root-execute a mutable file
  # from the lower-privileged native runner account.
  mkdir -m 0700 "$tmp/runtime-deps"
  dep_path="$(tar -tzf "$tmp/actions-runner.tar.gz" | grep -E '(^|/)bin/installdependencies[.]sh$' | head -n 1)"
  if [ -z "$dep_path" ]; then echo "Pinned runner has no dependency installer" >&2; exit 61; fi
  tar -xzf "$tmp/actions-runner.tar.gz" -C "$tmp/runtime-deps" "$dep_path"
  sudo_cmd bash "$tmp/runtime-deps/$dep_path"
  # Unpack beside the installed runner, on the same filesystem, so that a
  # failure or reboot before the swap leaves the installed one untouched.
  runner_stage="$(sudo_cmd mktemp -d "$RUNNER_BASE/.actions-runner-setup.XXXXXXXXXX")"
  staged_runner="$runner_stage/runner"
  sudo_cmd mkdir "$staged_runner"
  sudo_cmd tar -xzf "$tmp/actions-runner.tar.gz" -C "$staged_runner" --no-same-owner
  sudo_cmd chown -R root:root "$staged_runner"
  sudo_cmd chmod -R a+rX "$staged_runner"
  sudo_cmd chmod 0755 "$runner_stage" "$staged_runner"
  check_staged_runner() {
    for file in run.sh bin/Runner.Listener bin/Runner.Worker; do
      if ! sudo_as "$NATIVE_USER" test -x "$staged_runner/$file"; then
        echo "The unpacked runner is incomplete: $file is missing" >&2
        exit 61
      fi
    done
  }
  check_staged_runner
  printf '%s\n' "$RUNNER_VERSION" > "$tmp/runner-version"
  sudo_cmd install -m 0644 -o root -g root "$tmp/runner-version" "$staged_runner/.runnerhub-runner-version"
  sudo_cmd sync -f "$staged_runner"
  # The agent may have been started, or the copy damaged, in the meantime.
  refuse_running_agent
  check_staged_runner
  # Exchange both directories in one step (renameat2 with RENAME_EXCHANGE), so
  # a runner is always in place. Filesystems without it need two renames.
  sudo_cmd python3 -I -c '
import ctypes, errno, os, sys
new, current = sys.argv[1:]
if not os.path.lexists(current):
    os.rename(new, current)
    sys.exit()
libc = ctypes.CDLL(None, use_errno=True)
if libc.syscall(ctypes.c_long(316), -100, os.fsencode(new), -100, os.fsencode(current), ctypes.c_uint(2)) == 0:
    sys.exit()
code = ctypes.get_errno()
if code not in (errno.ENOSYS, errno.EINVAL, errno.EXDEV):
    raise OSError(code, os.strerror(code), current)
old = os.path.join(os.path.dirname(new), "replaced")
os.rename(current, old)
try:
    os.rename(new, current)
except OSError:
    os.rename(old, current)
    raise
' "$staged_runner" "$RUNNER_DIR"
  # The staging directory now holds the replaced runner, if there was one.
  sudo_cmd rm -rf "$runner_stage"
  runner_stage=""
fi
sudo_as "$NATIVE_USER" test -x "$RUNNER_DIR/run.sh"
echo "Extracting RunnerHub agent from published image..."
stage_id="$(docker_cmd create "$IMAGE")"
docker_cmd cp "$stage_id:/usr/local/bin/runnerhub-agent" "$tmp/runnerhub-agent"
docker_cmd rm -f "$stage_id" >/dev/null
stage_id=""
test -s "$tmp/runnerhub-agent"
sudo_cmd install -d -m 0755 /usr/local/lib/runnerhub-android
sudo_cmd install -m 0755 -o root -g root "$tmp/runnerhub-agent" /usr/local/lib/runnerhub-android/runnerhub-agent

printf '%s\n' \
  "RUNNERHUB_PROVIDER=process" \
  "RUNNERHUB_ANDROID_EMULATOR_ONLY=true" \
  "RUNNERHUB_HOST_NAME=$HOST_NAME" \
  "RUNNERHUB_RUNNER_DIR=$RUNNER_DIR" \
  "RUNNERHUB_STATE_DIR=$STATE_DIR" \
  "RUNNERHUB_CONTROL_PLANE_URL=$CONTROL" \
  "RUNNERHUB_ENROLLMENT_TOKEN_FILE=$NATIVE_TOKEN" \
  "RUNNERHUB_ALLOW_INSECURE_HTTP=$INSECURE" \
  "HOME=$NATIVE_HOME" > "$tmp/agent.env"
sudo_cmd install -m 0600 -o root -g root "$tmp/agent.env" /etc/runnerhub-android-agent.env

cat > "$tmp/agent.service" <<'UNIT'
[Unit]
Description=RunnerHub dedicated native Android KVM agent
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
User=runnerhub-android
Group=runnerhub-android
SupplementaryGroups=kvm
WorkingDirectory=/var/lib/runnerhub-android
EnvironmentFile=/etc/runnerhub-android-agent.env
ExecStart=/usr/local/lib/runnerhub-android/runnerhub-agent
Restart=on-failure
RestartSec=10s
NoNewPrivileges=true
ProtectSystem=strict
ReadWritePaths=/var/lib/runnerhub-android
ProtectHome=true
PrivateTmp=true
ProtectControlGroups=true
ProtectKernelTunables=true

[Install]
WantedBy=multi-user.target
UNIT
sudo_cmd install -m 0644 -o root -g root "$tmp/agent.service" /etc/systemd/system/runnerhub-android-agent.service
sudo_cmd systemctl daemon-reload
# Stage inside the private setup directory. The service reads a per-attempt
# file under root-owned /run, outside its writable state directory.
umask 077
TOKEN_PATH="$tmp/enrollment-token"
` + writeToken(token) + `
installing_token=true
sudo_cmd install -m 0600 -o "$NATIVE_USER" -g "$NATIVE_USER" "$TOKEN_PATH" "$NATIVE_TOKEN"
rm -f "$TOKEN_PATH"
sudo_cmd systemctl enable --now "$SERVICE"
installing_token=false
echo "Native Android KVM agent started; awaiting its first verified RunnerHub heartbeat."`
}
func finalizeAndroidNativeScript(req Request, tokenPath string) string {
	return cleanupAndroidNativeScript(req, tokenPath) + `
sudo_cmd systemctl is-active --quiet runnerhub-android-agent
echo "Native Android KVM host enrolled and short-lived token removed."`
}

func cleanupAndroidNativeScript(req Request, tokenPath string) string {
	req.RegistryUsername = ""
	req.RegistryPassword = ""
	// Never stop an existing service or remove another attempt's credential.
	return commonScript(req) + "\nsudo_cmd rm -f " + shellQuote(tokenPath) + "\n"
}

func diagnosticsAndroidNativeScript(req Request) string {
	req.RegistryUsername = ""
	req.RegistryPassword = ""
	return commonScript(req) + "\n" +
		`set -eu
if command -v systemctl >/dev/null 2>&1; then
  sudo_cmd systemctl --no-pager status runnerhub-android-agent 2>&1 || true
  sudo_cmd journalctl -u runnerhub-android-agent -n 30 --no-pager 2>&1 || true
fi`
}
