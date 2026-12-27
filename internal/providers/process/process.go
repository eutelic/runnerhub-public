package process

import (
	"context"
	"errors"
	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/hostinfo"
	"github.com/eutelic/runnerhub/internal/provider"
	"github.com/eutelic/runnerhub/internal/providers/process/pidfile"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Config configures the native host-persistent process provider.
//
// Security boundary: workers launched by this provider run directly under the
// runnerhub-agent process's own OS user account without separate per-job OS
// user, container, or VM isolation. Although child runner environments are
// restricted to an explicit allowlist (excluding RUNNERHUB_* agent secrets),
// workflow code runs with the same OS account privileges and can access files
// readable by that user (including the agent's state directory and
// agent-credentials.json). Only use this provider for trusted private
// repositories on dedicated hosts/accounts.
type Config struct {
	RunnerDir, StateDir, HostID string
	AndroidEmulatorOnly         bool
}
type nativeRun struct {
	proc       *os.Process
	done       chan struct{}
	exitCode   int
	persistErr error
}
type Provider struct {
	cfg                Config
	kvmReady           func() bool
	availableResources func() core.Resources
	activeRuns         sync.Map // key: worker provider ID; value: *nativeRun
	persistExitCode    func(string, int) error
}

func New(c Config) (*Provider, error) {
	if c.RunnerDir == "" {
		return nil, errors.New("runner directory required")
	}
	if c.StateDir == "" {
		c.StateDir = "/var/lib/runnerhub/process"
	}
	return &Provider{cfg: c, kvmReady: hostinfo.KVMUsable, availableResources: func() core.Resources { return hostinfo.AvailableCapacity(c.StateDir) }, persistExitCode: writeNativeExitCode}, nil
}
func (p *Provider) Capabilities(context.Context) (provider.Capabilities, error) {
	features := map[string]bool{"specialHardware": true}
	labels := map[string]string{"os": runtime.GOOS, "arch": runtime.GOARCH, "isolation.host-persistent": "true"}
	// Never trust an operator-defined tag as proof of KVM: this label is
	// derived from a real ioctl by the same host account running the worker.
	if p.cfg.AndroidEmulatorOnly {
		labels[core.AndroidEmulatorDedicatedTag] = "true"
		features["android-emulator-only"] = true
	}
	if runtime.GOOS == "linux" && runtime.GOARCH == "amd64" && p.kvmReady() {
		features["kvm"] = true
		labels[core.AndroidEmulatorCapabilityTag] = "true"
	}
	return provider.Capabilities{
		Provider: "process", OS: runtime.GOOS, Architecture: runtime.GOARCH,
		Capacity:       hostinfo.Capacity(p.cfg.StateDir),
		IsolationModes: []core.IsolationMode{core.IsolationHostPersistent},
		Features:       features, Labels: labels,
	}, nil
}
func (p *Provider) Validate(_ context.Context, s provider.WorkerSpec) error {
	if err := s.RequireTrusted(); err != nil {
		return err
	}
	if strings.TrimSpace(s.WorkerID) == "" || strings.TrimSpace(s.RunnerName) == "" {
		return errors.New("worker id and runner name are required")
	}
	if s.Isolation != core.IsolationHostPersistent {
		return errors.New("process provider requires host-persistent isolation")
	}
	if s.JITConfig == "" {
		return errors.New("jit config required")
	}
	if p.cfg.AndroidEmulatorOnly && !core.IsAndroidEmulatorPool(core.RunnerPool{Labels: s.Labels}) {
		return errors.New("dedicated Android KVM host rejects non-emulator native jobs")
	}
	if core.IsAndroidEmulatorPool(core.RunnerPool{Labels: s.Labels}) {
		if runtime.GOOS != "linux" || runtime.GOARCH != "amd64" || !p.kvmReady() {
			return errors.New("android emulator worker rejected: Linux amd64 KVM device unavailable to runner account at job creation")
		}
		available := p.availableResources()
		if !core.Fits(available, core.Resources{}, s.Resources) {
			return errors.New("android emulator worker rejected: host CPU/RAM/disk capacity no longer meets reservation")
		}
		if s.Resources.CPUMillis < 4000 || s.Resources.MemoryBytes < 8<<30 || s.Resources.DiskBytes < 20<<30 {
			return errors.New("android emulator worker rejected: reservation requires 4 CPU, 8 GiB RAM and 20 GiB disk")
		}
	}
	return nil
}

// CountLocalWorkers counts the workers whose state is still on this machine,
// including ones that have ended but are not deleted yet.
func (p *Provider) CountLocalWorkers(context.Context) (int, error) {
	entries, err := os.ReadDir(p.cfg.StateDir)
	if err != nil && !os.IsNotExist(err) {
		return 0, err
	}
	n := 0
	for _, entry := range entries {
		if entry.IsDir() {
			n++
		}
	}
	return n, nil
}

func (p *Provider) Create(ctx context.Context, s provider.WorkerSpec) (provider.WorkerHandle, error) {
	if err := p.Validate(ctx, s); err != nil {
		return provider.WorkerHandle{}, err
	}
	h := provider.WorkerHandle{ProviderID: safe(s.WorkerID), HostID: p.cfg.HostID}
	if h.ProviderID == "" {
		return provider.WorkerHandle{}, errors.New("invalid worker id")
	}
	st, err := p.Inspect(ctx, h)
	if err != nil {
		return h, err
	}
	if st.State != core.WorkerDeleted && st.State != core.WorkerCompleted && st.State != core.WorkerFailed {
		return h, nil
	}
	if err := ensurePrivateDir(p.cfg.StateDir); err != nil {
		return provider.WorkerHandle{}, err
	}
	dir := filepath.Join(p.cfg.StateDir, h.ProviderID)
	// Every JIT worker runs in a new private copy of the trusted runner
	// installation. GitHub's ephemeral registration does not sanitize the
	// executable directory or workspaces of a previous self-hosted job.
	if err := os.RemoveAll(dir); err != nil {
		return provider.WorkerHandle{}, err
	}
	if err := ensurePrivateDir(dir); err != nil {
		return provider.WorkerHandle{}, err
	}
	workerRunnerDir := filepath.Join(dir, "runner")
	if err := stageNativeRunner(p.cfg.RunnerDir, workerRunnerDir); err != nil {
		_ = os.RemoveAll(dir)
		return provider.WorkerHandle{}, err
	}
	// An ephemeral worker ID may be retried after an earlier completed process.
	// Do not mistake its saved exit result for the new process's status.
	exitPath := filepath.Join(dir, "exit-code")
	if err := os.Remove(exitPath); err != nil && !os.IsNotExist(err) {
		return provider.WorkerHandle{}, err
	}
	// Staging can be slow; do not start a runner nobody is waiting for.
	if err := ctx.Err(); err != nil {
		_ = os.RemoveAll(dir)
		return provider.WorkerHandle{}, err
	}
	cmd := nativeRunnerCommand(workerRunnerDir)
	cmd.Dir = workerRunnerDir
	cmd.Env = buildRunnerEnv(s, os.LookupEnv)
	logf, err := os.OpenFile(filepath.Join(dir, "runner.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		return provider.WorkerHandle{}, err
	}
	cmd.Stdout = logf
	cmd.Stderr = logf
	if err := cmd.Start(); err != nil {
		_ = logf.Close()
		return provider.WorkerHandle{}, err
	}
	if err := pidfile.Write(dir, cmd.Process); err != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait() // reap a failed-to-record runner immediately
		_ = logf.Close()
		return provider.WorkerHandle{}, err
	}
	// Without Wait, a completed child can remain a zombie. On Linux kill(pid,0)
	// succeeds for zombies and Inspect would incorrectly report Ready forever.
	// The exit status survives subsequent process-provider inspections.
	// Register the child before Wait can finish: Inspect must not report a
	// definitive unknown exit in the interval between reaping the process
	// and persisting its exit code.
	run := &nativeRun{proc: cmd.Process, done: make(chan struct{})}
	p.activeRuns.Store(h.ProviderID, run)
	go func() {
		defer close(run.done)
		err := cmd.Wait()
		code := 0
		if err != nil {
			code = -1
			var exitErr *exec.ExitError
			if errors.As(err, &exitErr) {
				code = exitErr.ExitCode()
			}
		}
		run.exitCode = code
		run.persistErr = p.persistExitCode(dir, code)
		_ = logf.Close()
	}()
	return h, nil
}
func (p *Provider) Inspect(_ context.Context, h provider.WorkerHandle) (provider.WorkerState, error) {
	if safe(h.ProviderID) == "" {
		return provider.WorkerState{}, errors.New("process handle required")
	}
	dir := filepath.Join(p.cfg.StateDir, safe(h.ProviderID))
	if b, err := os.ReadFile(filepath.Join(dir, "exit-code")); err == nil {
		code, parseErr := strconv.Atoi(strings.TrimSpace(string(b)))
		if parseErr != nil {
			return provider.WorkerState{}, parseErr
		}
		return exitedState(dir, code), nil
	} else if !os.IsNotExist(err) {
		return provider.WorkerState{}, err
	}
	// A child can already be reaped by cmd.Wait before its exit-code file is
	// renamed into place. While the owning provider still tracks that child,
	// keep it nonterminal until the wait/persist goroutine completes.
	if active, ok := p.activeRuns.Load(safe(h.ProviderID)); ok {
		run := active.(*nativeRun)
		select {
		case <-run.done:
			code := run.exitCode
			if run.persistErr != nil {
				return provider.WorkerState{State: core.WorkerFailed, ExitCode: &code, SafeDetail: "native runner exit code could not be persisted"}, nil
			}
			return exitedState(dir, code), nil
		default:
			return provider.WorkerState{State: core.WorkerReady, SafeDetail: "native runner active or exit status pending"}, nil
		}
	}

	alive, err := pidfile.Alive(dir, legacyRunnerToken(dir))
	if os.IsNotExist(err) {
		return provider.WorkerState{State: core.WorkerDeleted}, nil
	}
	if err != nil {
		return provider.WorkerState{}, err
	}
	if alive {
		return provider.WorkerState{State: core.WorkerReady, SafeDetail: "runner process active"}, nil
	}
	// After an agent restart the local wait goroutine is unknown. Never
	// report an unconfirmed exit as success.
	return provider.WorkerState{State: core.WorkerFailed, SafeDetail: core.NativeRunnerUnverifiedReason}, nil
}

// exitedState classifies a confirmed exit. The runner's start script exits 0
// after GitHub refused its version, so that shows only in its output.
func exitedState(dir string, code int) provider.WorkerState {
	if version, refused := core.DetectDeprecatedRunner(provider.ReadRunnerOutput(filepath.Join(dir, "runner.log"))); refused {
		return provider.WorkerState{State: core.WorkerFailed, ExitCode: &code, SafeDetail: core.DeprecatedRunnerDetail(version)}
	}
	if code == 0 {
		return provider.WorkerState{State: core.WorkerCompleted, ExitCode: &code, SafeDetail: "native runner exited successfully"}
	}
	return provider.WorkerState{State: core.WorkerFailed, ExitCode: &code, SafeDetail: "native runner process exited unsuccessfully"}
}
func (p *Provider) Stop(ctx context.Context, h provider.WorkerHandle) error {
	key := safe(h.ProviderID)
	if key == "" {
		return errors.New("process handle required")
	}
	if active, ok := p.activeRuns.Load(key); ok {
		run := active.(*nativeRun)
		select {
		case <-run.done:
			return nil
		default:
			return stopNativeProcess(ctx, run.proc)
		}
	}
	proc, err := pidfile.Open(filepath.Join(p.cfg.StateDir, key), legacyRunnerToken(filepath.Join(p.cfg.StateDir, key)))
	if os.IsNotExist(err) {
		return nil
	}
	if proc == nil {
		return err
	}
	defer proc.Release()
	return stopNativeProcess(ctx, proc)
}
func (p *Provider) Delete(ctx context.Context, h provider.WorkerHandle) error {
	key := safe(h.ProviderID)
	if key == "" {
		return errors.New("process handle required")
	}
	state, err := p.Inspect(ctx, h)
	if err != nil {
		return err
	}
	if state.State == core.WorkerReady {
		stopErr := p.Stop(ctx, h)
		if stopErr != nil {
			next, readErr := p.Inspect(ctx, h)
			if readErr != nil {
				return readErr
			}
			if next.State == core.WorkerReady {
				return stopErr
			}
		}
		// Do not discard the PID/diagnostics while the native process could still
		// run. That would strand a live emulator outside RunnerHub reconciliation.
		timeout := time.NewTimer(2 * time.Second)
		defer timeout.Stop()
		ticker := time.NewTicker(50 * time.Millisecond)
		defer ticker.Stop()
		for {
			state, err = p.Inspect(ctx, h)
			if err != nil {
				return err
			}
			if state.State != core.WorkerReady {
				break
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-timeout.C:
				return errors.New("native runner still running after interrupt; retained provider handle for safe retry")
			case <-ticker.C:
			}
		}
	}
	if err := os.RemoveAll(filepath.Join(p.cfg.StateDir, key)); err != nil {
		return err
	}
	p.activeRuns.Delete(key)
	return nil
}

// Write atomically so Inspect never parses a partially written exit code.
func writeNativeExitCode(dir string, code int) error {
	f, err := os.CreateTemp(dir, ".runnerhub-exit-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if err := f.Chmod(0600); err != nil {
		_ = f.Close()
		return err
	}
	if _, err := f.WriteString(strconv.Itoa(code)); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(f.Name(), filepath.Join(dir, "exit-code"))
}

// legacyRunnerToken is the per-worker private runner directory that pre-
// identity pidfiles' live process must have in its command line.
func legacyRunnerToken(dir string) string {
	return filepath.Join(dir, "runner") + string(filepath.Separator)
}

func safe(v string) string {
	v = strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' {
			return r
		}
		return '-'
	}, v)
	return strings.Trim(v, "-")
}

var allowedRunnerEnvVars = []string{
	"PATH",
	"HOME",
	"USER",
	"LOGNAME",
	"SHELL",
	"TMPDIR",
	"TEMP",
	"TMP",
	"LANG",
	"LC_ALL",
	"LC_CTYPE",
	"LC_MESSAGES",
	"TZ",
	"TERM",
	"SSL_CERT_FILE",
	"SSL_CERT_DIR",
	"HTTP_PROXY",
	"HTTPS_PROXY",
	"NO_PROXY",
	"http_proxy",
	"https_proxy",
	"no_proxy",
	"DOTNET_ROOT",
	"DOTNET_SYSTEM_GLOBALIZATION_INVARIANT",
	"JAVA_HOME",
	"ANDROID_HOME",
	"ANDROID_SDK_ROOT",
	"ANDROID_USER_HOME",
	"XDG_CACHE_HOME",
	"XDG_RUNTIME_DIR",
}

var windowsAllowedRunnerEnvVars = []string{
	"SystemRoot",
	"windir",
	"ComSpec",
	"PATHEXT",
	"OS",
	"NUMBER_OF_PROCESSORS",
	"PROCESSOR_ARCHITECTURE",
	"PROCESSOR_IDENTIFIER",
	"PROCESSOR_LEVEL",
	"PROCESSOR_REVISION",
	"SystemDrive",
	"ProgramData",
	"ProgramFiles",
	"ProgramFiles(x86)",
	"ProgramW6432",
	"CommonProgramFiles",
	"CommonProgramFiles(x86)",
	"CommonProgramW6432",
	"USERPROFILE",
	"APPDATA",
	"LOCALAPPDATA",
	"PUBLIC",
	"HOMEDRIVE",
	"HOMEPATH",
	"USERNAME",
	"USERDOMAIN",
	"COMPUTERNAME",
	"PSModulePath",
	"VSLANG",
}

// buildRunnerEnv constructs an isolated environment for native runner processes
// from an explicit allowlist plus the job's JIT config and worker ID. It never
// inherits os.Environ() wholesale so RUNNERHUB_* agent secrets and bootstrap
// tokens are excluded.
func buildRunnerEnv(s provider.WorkerSpec, lookupEnv func(string) (string, bool)) []string {
	env := make([]string, 0, len(allowedRunnerEnvVars)+2)
	for _, key := range allowedRunnerEnvVars {
		if val, ok := lookupEnv(key); ok {
			env = append(env, key+"="+val)
		}
	}
	if runtime.GOOS == "windows" {
		for _, key := range windowsAllowedRunnerEnvVars {
			if val, ok := lookupEnv(key); ok {
				env = append(env, key+"="+val)
			}
		}
	}
	return append(env,
		"ACTIONS_RUNNER_INPUT_JITCONFIG="+s.JITConfig,
		"RUNNERHUB_WORKER_ID="+s.WorkerID,
	)
}

func ensurePrivateDir(dir string) error {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	if runtime.GOOS != "windows" {
		return os.Chmod(dir, 0700)
	}
	return nil
}
