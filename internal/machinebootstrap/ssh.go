package machinebootstrap

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/publicerr"
)

type Request struct {
	Address                string
	User                   string
	Password               string
	SudoPassword           string
	PrivateKey             string
	HostKeyFingerprint     string
	RegistryUsername       string
	RegistryPassword       string
	HostName               string
	ControlPlaneURL        string
	AgentImage             string
	AgentUpdaterImage      string
	InstallDocker          bool
	AllowInsecureHTTP      bool
	AllowPrivilegedWorkers bool
	AndroidEmulator        bool
	// RevokeEnrollment retires the server-side grant before diagnostics or rollback.
	RevokeEnrollment func() `json:"-"`
}

func (req Request) revokeEnrollment() {
	if req.RevokeEnrollment != nil {
		req.RevokeEnrollment()
	}
}

type WaitForHost func(context.Context, string) (core.Host, error)

type Bootstrapper interface {
	Bootstrap(context.Context, Request, string, WaitForHost) (core.Host, error)
}

type HostKeyScanner interface {
	ScanHostKey(context.Context, string) ([]string, error)
}

type SSH struct {
	SSHBinary     string
	SSHPassBinary string
}

var safeUser = regexp.MustCompile(`^[A-Za-z0-9._][A-Za-z0-9._-]*$`)
var pinnedUpdaterImage = regexp.MustCompile(`^ghcr\.io/eutelic/runnerhub-agent-updater@sha256:[a-f0-9]{64}$`)

func (s SSH) Bootstrap(ctx context.Context, req Request, enrollmentToken string, wait WaitForHost) (core.Host, error) {
	if wait == nil {
		return core.Host{}, errors.New("host enrollment waiter is required")
	}
	if _, _, err := splitAddress(req.Address); err != nil {
		return core.Host{}, err
	}
	req.User = strings.TrimSpace(req.User)
	req.HostName = strings.TrimSpace(req.HostName)
	req.ControlPlaneURL = strings.TrimSpace(req.ControlPlaneURL)
	req.AgentImage = strings.TrimSpace(req.AgentImage)
	req.AgentUpdaterImage = strings.TrimSpace(req.AgentUpdaterImage)
	if req.AgentUpdaterImage != "" && !pinnedUpdaterImage.MatchString(req.AgentUpdaterImage) {
		return core.Host{}, errors.New("updater image must be the official pinned digest")
	}
	if req.User == "" || !safeUser.MatchString(req.User) {
		return core.Host{}, &SSHSetupError{"Enter an SSH user name without spaces or a leading dash.", nil}
	}
	if passphraseProtected(req.PrivateKey) {
		return core.Host{}, &SSHSetupError{protectedKeyAdvice, nil}
	}
	if req.HostName == "" {
		return core.Host{}, errors.New("host name is required")
	}
	if req.ControlPlaneURL == "" || req.AgentImage == "" || enrollmentToken == "" {
		return core.Host{}, errors.New("bootstrap control URL, agent image, and enrollment token are required")
	}

	sshBin := s.SSHBinary
	if sshBin == "" {
		sshBin = "ssh"
	}
	passBin := s.SSHPassBinary
	if passBin == "" {
		passBin = "sshpass"
	}
	if _, err := exec.LookPath(sshBin); err != nil {
		return core.Host{}, fmt.Errorf("SSH client unavailable: %w", err)
	}

	tmp, err := os.MkdirTemp("", "runnerhub-ssh-*")
	if err != nil {
		return core.Host{}, err
	}
	defer os.RemoveAll(tmp)

	knownHosts := filepath.Join(tmp, "known_hosts")
	if strings.TrimSpace(req.HostKeyFingerprint) != "" {
		reportProgress(ctx, "verifying-host-key")
		if err := pinHostKey(ctx, req.Address, req.HostKeyFingerprint, knownHosts); err != nil {
			return core.Host{}, err
		}
	}
	keyPath := ""
	if strings.TrimSpace(req.PrivateKey) != "" {
		keyPath = filepath.Join(tmp, "id")
		if err := os.WriteFile(keyPath, []byte(normalizePrivateKey(req.PrivateKey)), 0o600); err != nil {
			return core.Host{}, err
		}
	}

	runOutput := func(ctx context.Context, command string) (string, error) {
		args, env, err := sshCommand(req, sshBin, passBin, knownHosts, keyPath)
		if err != nil {
			return "", err
		}
		cmd := exec.CommandContext(ctx, args[0], args[1:]...)
		cmd.Env = append(os.Environ(), env...)
		// Parse the full script before making changes. Child commands must
		// never consume script text (including secrets) from SSH stdin.
		cmd.Stdin = strings.NewReader("set +xv\n{\n" + command + "\n} </dev/null\n")
		out, err := cmd.CombinedOutput()
		msg := strings.TrimSpace(redactOutput(string(out), enrollmentToken, req.RegistryPassword, req.SudoPassword))
		if len(msg) > 2048 {
			msg = msg[len(msg)-2048:]
		}
		if err != nil {
			if msg != "" {
				return msg, fmt.Errorf("remote bootstrap failed: %s: %w", msg, err)
			}
			return "", fmt.Errorf("remote bootstrap failed: %w", err)
		}
		return msg, nil
	}
	// A retry must never clean up another attempt or the permanent agent.
	attempt := rand.Text()
	start, finalize := startScript(req, enrollmentToken, attempt), finalizeScript(req, attempt)
	diagnostics, cleanup := diagnosticsScript(req), cleanupScript(req, attempt)
	if req.AndroidEmulator {
		if req.AllowPrivilegedWorkers {
			return core.Host{}, errors.New("native Android agent cannot enable publisher/DinD privileges")
		}
		tokenPath := "/run/runnerhub-android-enrollment-" + attempt
		start = startAndroidNativeScript(req, enrollmentToken, tokenPath)
		finalize = finalizeAndroidNativeScript(req, tokenPath)
		diagnostics = diagnosticsAndroidNativeScript(req)
		cleanup = cleanupAndroidNativeScript(req, tokenPath)
	}
	rollback := func(cause error) error {
		// Long enough to wait for a start shell that outlived its connection and
		// to stop one agent and start the other.
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 90*time.Second)
		defer cancel()
		if _, err := runOutput(cleanupCtx, cleanup); err != nil {
			return errors.Join(cause, req.rollbackError(cause, err), fmt.Errorf("enrollment cleanup failed: %w", err))
		}
		return cause
	}
	reportProgress(ctx, "configuring-remote-host")
	if err := req.startAgent(ctx, runOutput, start); err != nil {
		req.revokeEnrollment()
		return core.Host{}, rollback(req.explainStart(err))
	}
	reportProgress(ctx, "waiting-for-agent")
	host, err := wait(ctx, req.HostName)
	req.revokeEnrollment()
	if err != nil {
		diagCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
		output, _ := runOutput(diagCtx, diagnostics)
		cancel()
		err = rollback(err)
		if output != "" {
			return core.Host{}, fmt.Errorf("%w; agent diagnostics: %s", err, output)
		}
		return core.Host{}, err
	}
	reportProgress(ctx, "cleaning-enrollment-secret")
	if _, err := runOutput(ctx, finalize); err != nil {
		return host, fmt.Errorf("host enrolled but enrollment-secret cleanup failed: %w", rollback(err))
	}
	return host, nil
}

// ErrAgentNotRestored means that a failed Docker setup could not start the
// previous agent again. ErrRestoreUnconfirmed means that it could not find out.
var (
	ErrAgentNotRestored   = errors.New("the previous agent container could not be started again")
	ErrRestoreUnconfirmed = errors.New("the state of the previous agent container is unknown")
	// errAgentUntouched marks failures from before the start script, which is the
	// first to touch the running agent.
	errAgentUntouched = errors.New("the running agent was not touched")
)

const agentNotRestoredExit = 47

func exitCode(err error) int {
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return exit.ExitCode()
	}
	return -1
}

// explainStart names the refusals of the start scripts.
func (req Request) explainStart(err error) error {
	switch code := exitCode(err); {
	case code == setupRunningExit:
		return errors.Join(ErrSetupRunning, err)
	case code == androidAgentRunningExit && req.AndroidEmulator:
		return errors.Join(ErrAndroidAgentRunning, err)
	case code == 255:
		return req.explainLogin(err)
	case code == 5 && req.Password != "":
		return &SSHSetupError{req.loginDenied(), err}
	case code == 42:
		if strings.Contains(err.Error(), "Docker installation requires sudo") {
			return &SSHSetupError{"Docker is missing and sudo is unavailable. Install Docker on the machine before trying again.", err}
		}
		if !req.InstallDocker {
			return &SSHSetupError{"Docker is missing. Select “Install Docker automatically if it is missing” in Add machine and try again.", err}
		}
		return &SSHSetupError{"Docker is missing. Install Docker on the machine before trying again.", err}
	case code == 43:
		return &SSHSetupError{"The SSH user could not use Docker. If docker info works on the machine only with sudo, enter that user's password in the Sudo password field in Add machine. Otherwise, give the user access to Docker first.", err}
	case code == 44:
		return &SSHSetupError{"The machine requires a password for sudo. Enter it in the Sudo password field in Add machine.", err}
	}
	return err
}

// rollbackError says what a failed cleanup means for the previous agent. The
// Android setup never stops one.
func (req Request) rollbackError(cause, err error) error {
	switch {
	case req.AndroidEmulator:
		return nil
	case exitCode(err) == agentNotRestoredExit:
		return ErrAgentNotRestored
	case errors.Is(cause, errAgentUntouched):
		return nil
	}
	return ErrRestoreUnconfirmed
}

func (req Request) startAgent(ctx context.Context, run func(context.Context, string) (string, error), start string) error {
	if !req.AndroidEmulator {
		// A remote shell can outlive the local SSH client. Keep the slow pull
		// separate so a cancelled pull cannot later stage a file or replace
		// the retry's container after rollback has already finished.
		if _, err := run(ctx, prepareDockerScript(req)); err != nil {
			return errors.Join(errAgentUntouched, err)
		}
	}
	_, err := run(ctx, start)
	return err
}

func sshCommand(req Request, sshBin, passBin, knownHosts, keyPath string) ([]string, []string, error) {
	host, port, err := splitAddress(req.Address)
	if err != nil {
		return nil, nil, err
	}
	strictHostKeyChecking := "accept-new"
	if strings.TrimSpace(req.HostKeyFingerprint) != "" {
		strictHostKeyChecking = "yes"
	}
	args := []string{sshBin, "-F", "/dev/null",
		"-o", "ConnectTimeout=10",
		"-o", "ServerAliveInterval=5",
		"-o", "StrictHostKeyChecking=" + strictHostKeyChecking,
		"-o", "UserKnownHostsFile=" + knownHosts,
		"-o", "GlobalKnownHostsFile=/dev/null",
		"-p", port,
	}
	if keyPath != "" {
		args = append(args, "-i", keyPath, "-o", "IdentitiesOnly=yes")
	}
	env := []string{}
	if req.Password != "" {
		if _, err := exec.LookPath(passBin); err != nil {
			return nil, nil, fmt.Errorf("password SSH requires sshpass: %w", err)
		}
		args = append([]string{passBin, "-e"}, args...)
		env = append(env, "SSHPASS="+req.Password)
	} else if keyPath == "" {
		args = append(args, "-o", "BatchMode=yes")
	}
	args = append(args, req.User+"@"+host, "sh", "-s")
	return args, env, nil
}

func (s SSH) ScanHostKey(ctx context.Context, address string) ([]string, error) {
	tmp, err := os.MkdirTemp("", "runnerhub-hostkey-*")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmp)
	return scanHostKeys(ctx, address, filepath.Join(tmp, "known_hosts"))
}

func pinHostKey(ctx context.Context, address, expected, knownHosts string) error {
	expected = strings.TrimSpace(expected)
	if !strings.HasPrefix(expected, "SHA256:") || strings.ContainsAny(expected, " \t\r\n") {
		return errors.New("SSH host key fingerprint must use SHA256:<fingerprint> format")
	}
	observed, err := scanHostKeys(ctx, address, knownHosts)
	if err != nil {
		return err
	}
	if !slices.Contains(observed, expected) {
		return &SSHSetupError{hostKeyMissing, nil}
	}
	return retainPinnedHostKeys(ctx, knownHosts, expected)
}

func retainPinnedHostKeys(ctx context.Context, knownHosts, expected string) error {
	keygenBin, err := exec.LookPath("ssh-keygen")
	if err != nil {
		return fmt.Errorf("SSH host-key pinning requires ssh-keygen: %w", err)
	}
	data, err := os.ReadFile(knownHosts)
	if err != nil {
		return err
	}
	candidate := knownHosts + ".candidate"
	defer os.Remove(candidate)
	matched := []string{}
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if err := os.WriteFile(candidate, []byte(line+"\n"), 0o600); err != nil { // #nosec G703 -- candidate is derived from RunnerHub's private os.MkdirTemp known_hosts path, not a user-selected filesystem path.
			return err
		}
		out, err := exec.CommandContext(ctx, keygenBin, "-l", "-f", candidate, "-E", "sha256").Output()
		if err != nil {
			continue
		}
		if strings.Contains(" "+string(out)+" ", " "+expected+" ") {
			matched = append(matched, line)
		}
	}
	if len(matched) == 0 {
		return errors.New("verified SSH fingerprint could not be mapped back to a host key")
	}
	return os.WriteFile(knownHosts, []byte(strings.Join(matched, "\n")+"\n"), 0o600) // #nosec G703 -- knownHosts is created by RunnerHub inside a private os.MkdirTemp directory before this helper is called.
}

func scanHostKeys(ctx context.Context, address, knownHosts string) ([]string, error) {
	host, port, err := splitAddress(address)
	if err != nil {
		return nil, err
	}
	scanBin, err := exec.LookPath("ssh-keyscan")
	if err != nil {
		return nil, fmt.Errorf("SSH host-key scan requires ssh-keyscan: %w", err)
	}
	keygenBin, err := exec.LookPath("ssh-keygen")
	if err != nil {
		return nil, fmt.Errorf("SSH host-key scan requires ssh-keygen: %w", err)
	}
	scan := exec.CommandContext(ctx, scanBin, "-T", strconv.Itoa(scanSeconds), "-p", port, host)
	out, err := scan.Output()
	if err != nil || len(strings.TrimSpace(string(out))) == 0 {
		return nil, explainScan(ctx, host, port, err)
	}
	if err := os.WriteFile(knownHosts, out, 0o600); err != nil {
		return nil, err
	}
	fingerprintOut, err := exec.CommandContext(ctx, keygenBin, "-l", "-f", knownHosts, "-E", "sha256").Output()
	if err != nil {
		return nil, fmt.Errorf("fingerprint SSH host key: %w", err)
	}
	observed := []string{}
	for _, line := range strings.Split(string(fingerprintOut), "\n") {
		for _, field := range strings.Fields(line) {
			if strings.HasPrefix(field, "SHA256:") && !slices.Contains(observed, field) {
				observed = append(observed, field)
			}
		}
	}
	if len(observed) == 0 {
		return nil, errors.New("SSH host-key scan produced no SHA256 fingerprints")
	}
	return observed, nil
}

// ErrInvalidAddress is wrapped by the errors that tell the user what to type.
var ErrInvalidAddress = errors.New("invalid SSH address")

var errAddressForm = publicerr.New("Enter only a host name or IP address, with an optional port, such as nas.local or 192.0.2.10:22. The user name goes in its own field.", ErrInvalidAddress)

// validHostname also keeps an address from being read as an option by the SSH
// tools. A zone such as %eth0 may follow an IPv6 address.
var validHostname = regexp.MustCompile(`^[A-Za-z0-9_:][A-Za-z0-9._:%-]*$`)

func splitAddress(value string) (string, string, error) {
	host, port := strings.TrimSpace(value), "22"
	if inner, ok := strings.CutPrefix(host, "["); ok && strings.HasSuffix(inner, "]") {
		host = strings.TrimSuffix(inner, "]")
	} else if ok || strings.Count(host, ":") == 1 {
		var err error
		if host, port, err = net.SplitHostPort(host); err != nil {
			return "", "", errAddressForm
		}
	}
	if strings.ContainsFunc(host, func(r rune) bool { return r > unicode.MaxASCII && unicode.IsLetter(r) }) {
		return "", "", publicerr.New("RunnerHub cannot use a host name with letters such as ü. Enter the machine's IP address instead.", ErrInvalidAddress)
	}
	if !validHostname.MatchString(host) || port == "" || strings.Trim(port, "0123456789") != "" {
		return "", "", errAddressForm
	}
	if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 {
		return "", "", publicerr.New("The port must be a number from 1 to 65535, such as nas.local:22.", ErrInvalidAddress)
	}
	return host, port, nil
}

func prepareDockerScript(req Request) string {
	// A cancelled start shell can outlive rollback. On the next attempt
	// sweep only this SSH user's expired, private Docker token files. Do
	// not descend into directories or follow symlinks in shared /tmp.
	return commonScript(req) + `
find /tmp/runnerhub-enrollment.??????????????????????????.?????????? -maxdepth 0 -type f -uid "$(id -u)" -perm 0600 -mmin +10 -exec rm -f {} + 2>/dev/null || true
ensure_docker
pull_agent_image
`
}

func startScript(req Request, token, attempt string) string {
	req.RegistryUsername = ""
	req.RegistryPassword = ""
	return commonScript(req) + enrollmentContainer(attempt) + `
umask 077
# Create the file before waiting for the lock. A rollback removes it first, so a
# start that gets the lock only after its rollback leaves the agent alone.
TOKEN_PATH="$(mktemp "${TOKEN_PREFIX}XXXXXXXXXX")"
trap 'rm -f "$TOKEN_PATH"' 0
trap 'exit 1' 1 2 15
lock_agent
if [ ! -f "$TOKEN_PATH" ]; then echo "This setup was already rolled back" >&2; exit 1; fi
cleanup_start() {
  status=$?
  if [ "$status" -ne 0 ]; then
    rm -f "$TOKEN_PATH"
    remove_enrolling_agent
    restore_previous_agent
  fi
}
trap cleanup_start 0
` + writeToken(token) + `
args="run -d --name runnerhub-agent --label $ENROLLMENT_LABEL -v /var/run/docker.sock:/var/run/docker.sock -v /var/lib/runnerhub:/var/lib/runnerhub --mount type=bind,src=$TOKEN_PATH,dst=/run/runnerhub-enrollment-token,readonly -e RUNNERHUB_CONTROL_PLANE_URL=$CONTROL -e RUNNERHUB_ENROLLMENT_TOKEN_FILE=/run/runnerhub-enrollment-token -e RUNNERHUB_HOST_NAME=$HOST_NAME -e RUNNERHUB_PROVIDER=docker"
if [ -n "$UPDATER_IMAGE" ]; then args="$args -e RUNNERHUB_AGENT_UPDATER_IMAGE=$UPDATER_IMAGE"; fi
if [ "$INSECURE" = true ]; then args="$args -e RUNNERHUB_ALLOW_INSECURE_HTTP=true"; fi
if [ "$PRIVILEGED" = true ]; then args="$args -e RUNNERHUB_ALLOW_PRIVILEGED_WORKERS=true -e RUNNERHUB_CGROUP_ROOT=/sys/fs/cgroup-host --cgroupns=host --cap-add SYS_ADMIN -v /sys/fs/cgroup:/sys/fs/cgroup-host:rw"; fi
if [ -n "$AGENT_DNS" ]; then args="$args --dns=$AGENT_DNS"; fi
set_agent_aside
# Values are validated/quoted before reaching this shell; use positional expansion only for fixed option shapes.
docker_cmd $args "$IMAGE" >/dev/null
`
}

func finalizeScript(req Request, attempt string) string {
	req.RegistryUsername = ""
	req.RegistryPassword = ""
	return commonScript(req) + enrollmentContainer(attempt) + `
lock_agent
remove_enrollment_files
ensure_docker
remove_enrolling_agent
args="run -d --name runnerhub-agent --restart unless-stopped -v /var/run/docker.sock:/var/run/docker.sock -v /var/lib/runnerhub:/var/lib/runnerhub -e RUNNERHUB_CONTROL_PLANE_URL=$CONTROL -e RUNNERHUB_HOST_NAME=$HOST_NAME -e RUNNERHUB_PROVIDER=docker"
if [ -n "$UPDATER_IMAGE" ]; then args="$args -e RUNNERHUB_AGENT_UPDATER_IMAGE=$UPDATER_IMAGE"; fi
if [ "$INSECURE" = true ]; then args="$args -e RUNNERHUB_ALLOW_INSECURE_HTTP=true"; fi
if [ "$PRIVILEGED" = true ]; then args="$args -e RUNNERHUB_ALLOW_PRIVILEGED_WORKERS=true -e RUNNERHUB_CGROUP_ROOT=/sys/fs/cgroup-host --cgroupns=host --cap-add SYS_ADMIN -v /sys/fs/cgroup:/sys/fs/cgroup-host:rw"; fi
if [ -n "$AGENT_DNS" ]; then args="$args --dns=$AGENT_DNS"; fi
docker_cmd $args "$IMAGE" >/dev/null
find_previous_agent
# The next setup removes a container that is left behind here.
if [ -n "$previous" ]; then docker_cmd rm -f "$previous" >/dev/null || true; fi
`
}

// The agent that a setup replaces is renamed and stopped, not deleted, until
// the new one is confirmed and has restarted without its token. Its new name
// records whether it was running, so that a later setup can also restore it
// after this one was killed. It is renamed before it is stopped, and started
// before it gets its name back, so that this record is never lost.
//
// VM-backed Docker may open the bind source after docker run returns.
// Keep it until finalize or rollback, scoped to the same attempt as the
// container. Match the mktemp suffix even if the start shell was killed.
func enrollmentContainer(attempt string) string {
	return "\nENROLLMENT_LABEL=" + shellQuote("io.runnerhub.enrollment="+attempt) + `
TOKEN_PREFIX=` + shellQuote("/tmp/runnerhub-enrollment."+attempt+".") + `
remove_enrollment_files() {
  rm -f "${TOKEN_PREFIX}"??????????
}
remove_enrolling_agent() {
  id="$(docker_cmd ps -aq --no-trunc --filter "label=$ENROLLMENT_LABEL" --filter 'name=^/runnerhub-agent$')"
  if [ -n "$id" ]; then docker_cmd rm -f "$id" >/dev/null; fi
}
# A start shell can outlive its SSH connection. Make rollback and the next setup
# wait for it, without leaving a lock file. The lock ends with the shell and the
# command it is running. Without flock, a rollback still stops a late start by
# removing its token file.
lock_agent() {
  if ! command -v flock >/dev/null 2>&1 || [ ! -r "${HOME:-/nonexistent}" ]; then return 0; fi
  exec 9<"$HOME"
  locked=0
  flock -E 75 -w 40 9 2>/dev/null || locked=$?
  if [ "$locked" = 75 ]; then
    echo "Another setup is still running on this machine" >&2
    exit ` + strconv.Itoa(setupRunningExit) + `
  fi
}
container_id() { docker_cmd ps -aq --no-trunc --filter "name=^/$1\$"; }
find_previous_agent() {
  previous_running=true
  previous="$(container_id runnerhub-agent-previous)"
  if [ -z "$previous" ]; then
    previous_running=false
    previous="$(container_id runnerhub-agent-previous-stopped)"
  fi
}
# Resolve an unfinished setup. A running agent without an enrollment label is
# confirmed, so the previous one is redundant. A stopped one is a failed restart.
# One that is still enrolling belongs to another setup: only the next start, with
# the argument "all", removes it.
settle_agents() {
  current="$(container_id runnerhub-agent)"
  find_previous_agent
  if [ -z "$current" ] || [ -z "$previous" ]; then return 0; fi
  state="$(docker_cmd inspect -f '{{.State.Running}} {{index .Config.Labels "io.runnerhub.enrollment"}}' "$current")"
  case "$state" in
  "true ")
    docker_cmd rm -f "$previous" >/dev/null
    previous="" ;;
  *)
    if [ "$state" != "false " ] && [ "${1:-}" != all ]; then return 0; fi
    docker_cmd rm -f "$current" >/dev/null
    current="" ;;
  esac
}
set_agent_aside() {
  settle_agents all
  if [ -n "$current" ]; then
    aside=runnerhub-agent-previous
    state="$(docker_cmd inspect -f '{{.State.Running}}' "$current")"
    if [ "$state" != true ]; then aside=runnerhub-agent-previous-stopped; fi
    docker_cmd rename "$current" "$aside"
    previous="$current"
  fi
  if [ -n "$previous" ]; then docker_cmd stop --time 30 "$previous" >/dev/null; fi
}
restore_previous_agent() {
  settle_agents
  if [ -z "$previous" ] || [ -n "$current" ]; then return 0; fi
  if [ "$previous_running" = false ] || docker_cmd start "$previous" >/dev/null; then
    if docker_cmd rename "$previous" runnerhub-agent; then return 0; fi
  fi
  echo "The previous agent container could not be restored" >&2
  exit ` + strconv.Itoa(agentNotRestoredExit) + `
}
`
}

func cleanupScript(req Request, attempt string) string {
	req.RegistryUsername = ""
	req.RegistryPassword = ""
	return commonScript(req) + enrollmentContainer(attempt) + "remove_enrollment_files\nlock_agent\nremove_enrolling_agent\nrestore_previous_agent\n"
}

// The agent trims whitespace. Use a here-document so even shells with an
// external printf never pass the token as a process argument.
func writeToken(token string) string {
	return `unset TOKEN
TOKEN=` + shellQuote(token) + `
cat > "$TOKEN_PATH" <<EOF
$TOKEN
EOF
unset TOKEN
`
}

func commonScript(req Request) string {
	install := "false"
	if req.InstallDocker {
		install = "true"
	}
	insecure := "false"
	if req.AllowInsecureHTTP {
		insecure = "true"
	}
	privileged := "false"
	if req.AllowPrivilegedWorkers {
		privileged = "true"
	}
	registry := registryHost(req.AgentImage)
	agentDNS := agentDNSForControlURL(req.ControlPlaneURL)
	return `set -eu
CONTROL=` + shellQuote(req.ControlPlaneURL) + `
IMAGE=` + shellQuote(req.AgentImage) + `
UPDATER_IMAGE=` + shellQuote(req.AgentUpdaterImage) + `
HOST_NAME=` + shellQuote(req.HostName) + `
SUDO_PASSWORD=` + shellQuote(req.SudoPassword) + `
REGISTRY=` + shellQuote(registry) + `
REGISTRY_USER=` + shellQuote(req.RegistryUsername) + `
REGISTRY_PASSWORD=` + shellQuote(req.RegistryPassword) + `
AGENT_DNS=` + shellQuote(agentDNS) + `
INSTALL_DOCKER=` + install + `
INSECURE=` + insecure + `
PRIVILEGED=` + privileged + `
sudo_try() {
  if sudo -n "$@" >/dev/null 2>&1; then return 0; fi
  if [ -n "$SUDO_PASSWORD" ]; then
    printf '%s\n' "$SUDO_PASSWORD" | sudo -S -p '' -- "$@"
    return $?
  fi
  return 1
}
sudo_cmd() {
  if sudo -n true >/dev/null 2>&1; then sudo -n "$@"; return; fi
  if [ -n "$SUDO_PASSWORD" ]; then
    printf '%s\n' "$SUDO_PASSWORD" | sudo -S -p '' -- "$@"
    return
  fi
  echo "sudo requires authentication; provide a sudo password in Add machine" >&2
  exit 44
}
# sudo_as USER COMMAND... runs a command as another account. The user option
# has to come before "--": after it, sudo would take -u as the command.
sudo_as() {
  sudo_as_user="$1"; shift
  if sudo -n true >/dev/null 2>&1; then sudo -n -u "$sudo_as_user" -- "$@"; return; fi
  if [ -n "$SUDO_PASSWORD" ]; then
    printf '%s\n' "$SUDO_PASSWORD" | sudo -S -p '' -u "$sudo_as_user" -- "$@"
    return
  fi
  echo "sudo requires authentication; provide a sudo password in Add machine" >&2
  exit 44
}
docker_cmd() {
  if docker info >/dev/null 2>&1; then docker "$@"; return; fi
  if command -v sudo >/dev/null 2>&1 && sudo_try docker info >/dev/null 2>&1; then sudo_cmd docker "$@"; return; fi
  echo "Docker is installed but this SSH user cannot access the daemon" >&2
  exit 43
}
ensure_docker() {
  if ! command -v docker >/dev/null 2>&1; then
    if [ "$INSTALL_DOCKER" != true ]; then echo "Docker is not installed" >&2; exit 42; fi
    if ! command -v sudo >/dev/null 2>&1; then echo "Docker installation requires sudo" >&2; exit 42; fi
    if command -v apt-get >/dev/null 2>&1; then
      sudo_cmd apt-get update
      sudo_cmd apt-get install -y docker.io
    elif command -v dnf >/dev/null 2>&1; then
      sudo_cmd dnf install -y docker
    elif command -v yum >/dev/null 2>&1; then
      sudo_cmd yum install -y docker
    elif command -v pacman >/dev/null 2>&1; then
      sudo_cmd pacman -Sy --noconfirm docker
    else
      echo "Unsupported package manager; install Docker manually" >&2
      exit 42
    fi
    if command -v systemctl >/dev/null 2>&1; then sudo_cmd systemctl enable --now docker; fi
  fi
  docker_cmd version >/dev/null
}
registry_login() {
  set -- --config "$cfg" login "$REGISTRY" -u "$REGISTRY_USER" --password-stdin
  if docker info </dev/null >/dev/null 2>&1; then
    printf '%s' "$REGISTRY_PASSWORD" | docker "$@"
    return
  fi
  # Authenticate before piping the registry password. Never let sudo -S
  # replace docker login's stdin with the sudo password stream.
  sudo_try docker info </dev/null >/dev/null 2>&1 || return 1
  if sudo -n true </dev/null >/dev/null 2>&1; then
    printf '%s' "$REGISTRY_PASSWORD" | sudo -n docker "$@"
    return
  fi
  # Hosts with timestamp_timeout=0 require a fresh password per command.
  # Redirect inside the elevated shell, using the private config directory.
  (umask 077; printf '%s' "$REGISTRY_PASSWORD" > "$cfg/password") || return 1
  sudo_cmd sh -c 'exec docker "$@" < "$2/password"' sh "$@" || return 1
  rm -f "$cfg/password"
}
pull_agent_image() {
  if [ -n "$REGISTRY_PASSWORD" ]; then
    if [ -z "$REGISTRY_USER" ]; then
      echo "registry username is required when a registry token/password is provided" >&2
      exit 45
    fi
    cfg="$(mktemp -d /tmp/runnerhub-docker-config.XXXXXX)"
    chmod 700 "$cfg"
    trap 'rm -rf "$cfg"' 0
    trap 'exit 1' 1 2 15
    if ! registry_login >/dev/null; then
      echo "RunnerHub agent registry authentication failed for $REGISTRY" >&2
      exit 45
    fi
    if ! docker_cmd --config "$cfg" pull "$IMAGE" >/dev/null; then
      echo "RunnerHub agent image pull failed for $IMAGE after registry authentication" >&2
      exit 46
    fi
    rm -rf "$cfg"
    trap - 0 1 2 15
    return
  fi
  if ! docker_cmd pull "$IMAGE" >/dev/null; then
    echo "RunnerHub agent image pull failed for $IMAGE; if the image is private, provide registry credentials in Add machine" >&2
    exit 46
  fi
}
`
}

func diagnosticsScript(req Request) string {
	req.RegistryUsername = ""
	req.RegistryPassword = ""
	return commonScript(req) + `
ensure_docker
docker_cmd logs --tail 40 runnerhub-agent 2>&1 || true
`
}

func registryHost(image string) string {
	image = strings.TrimSpace(image)
	parts := strings.SplitN(image, "/", 2)
	if len(parts) == 1 {
		return "docker.io"
	}
	first := parts[0]
	if strings.Contains(first, ".") || strings.Contains(first, ":") || strings.EqualFold(first, "localhost") {
		return first
	}
	return "docker.io"
}

func agentDNSForControlURL(controlURL string) string {
	u, err := url.Parse(strings.TrimSpace(controlURL))
	if err != nil {
		return ""
	}
	host := strings.ToLower(strings.TrimSpace(u.Hostname()))
	if strings.HasSuffix(host, ".ts.net") {
		return "100.100.100.100"
	}
	return ""
}

func shellQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "'\"'\"'") + "'"
}

func redactOutput(output string, secrets ...string) string {
	for _, secret := range secrets {
		if secret != "" {
			output = strings.ReplaceAll(output, shellQuote(secret), "[redacted]")
			output = strings.ReplaceAll(output, secret, "[redacted]")
		}
	}
	return output
}

func WaitTimeout(parent context.Context, timeout time.Duration, fn func() (core.Host, bool, error)) (core.Host, error) {
	if timeout <= 0 {
		timeout = 45 * time.Second
	}
	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()
	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()
	for {
		host, ok, err := fn()
		if err != nil {
			return core.Host{}, err
		}
		if ok {
			return host, nil
		}
		select {
		case <-ctx.Done():
			return core.Host{}, fmt.Errorf("timed out waiting for RunnerHub agent enrollment: %w", ctx.Err())
		case <-ticker.C:
		}
	}
}
