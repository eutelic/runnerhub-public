//go:build !windows

package process

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/provider"
)

func TestNativeRunnerCompletionIsReapedAndInspectable(t *testing.T) {
	for _, tc := range []struct {
		name   string
		script string
		state  core.WorkerState
		exit   int
		detail string
	}{
		{"success", "#!/bin/sh\nexit 0\n", core.WorkerCompleted, 0, ""},
		{"failure", "#!/bin/sh\nexit 17\n", core.WorkerFailed, 17, ""},
		{"refused", "#!/bin/sh\necho 'An error occurred: Runner version v2.337.0 is deprecated and cannot receive messages.' >&2\nexit 0\n", core.WorkerFailed, 0, core.DeprecatedRunnerDetail("2.337.0")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runnerDir := t.TempDir()
			stateDir := t.TempDir()
			script := filepath.Join(runnerDir, "run.sh")
			if err := os.WriteFile(script, []byte(tc.script), 0700); err != nil {
				t.Fatal(err)
			}
			p, err := New(Config{RunnerDir: runnerDir, StateDir: stateDir, HostID: "test"})
			if err != nil {
				t.Fatal(err)
			}
			h, err := p.Create(context.Background(), provider.WorkerSpec{
				WorkerID: "native", PoolID: "test", RunnerName: "test", JITConfig: "dummy-config",
				Labels: []string{"runnerhub"}, Isolation: core.IsolationHostPersistent,
			})
			if err != nil {
				t.Fatal(err)
			}
			deadline := time.Now().Add(5 * time.Second)
			for time.Now().Before(deadline) {
				got, err := p.Inspect(context.Background(), h)
				if err != nil {
					t.Fatal(err)
				}
				if got.State == tc.state {
					if got.ExitCode == nil || *got.ExitCode != tc.exit {
						t.Fatalf("exit code got %+v, wanted %d", got.ExitCode, tc.exit)
					}
					if tc.detail != "" && got.SafeDetail != tc.detail {
						t.Fatalf("detail=%q, want %q", got.SafeDetail, tc.detail)
					}
					return
				}
				time.Sleep(20 * time.Millisecond)
			}
			t.Fatal("native runner never became terminal: child exit was not reaped")
		})
	}
}

func TestNativeRunnerCanRetryAfterPreviousFailedProcess(t *testing.T) {
	runnerDir := t.TempDir()
	stateDir := t.TempDir()
	script := filepath.Join(runnerDir, "run.sh")
	if err := os.WriteFile(script, []byte("#!/bin/sh\nexit 12\n"), 0700); err != nil {
		t.Fatal(err)
	}
	p, err := New(Config{RunnerDir: runnerDir, StateDir: stateDir, HostID: "test"})
	if err != nil {
		t.Fatal(err)
	}
	spec := provider.WorkerSpec{
		WorkerID: "retry", PoolID: "test", RunnerName: "test", JITConfig: "dummy",
		Labels: []string{"runnerhub"}, Isolation: core.IsolationHostPersistent,
	}
	h, err := p.Create(context.Background(), spec)
	if err != nil {
		t.Fatal(err)
	}
	wait := func(want core.WorkerState) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			s, err := p.Inspect(context.Background(), h)
			if err != nil {
				t.Fatal(err)
			}
			if s.State == want {
				return
			}
			time.Sleep(25 * time.Millisecond)
		}
		t.Fatalf("native runner never entered %s", want)
	}
	wait(core.WorkerFailed)
	if err := os.WriteFile(script, []byte("#!/bin/sh\nexit 0\n"), 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := p.Create(context.Background(), spec); err != nil {
		t.Fatal(err)
	}
	wait(core.WorkerCompleted)
}

func TestNativeUnknownExitDoesNotReportSuccess(t *testing.T) {
	stateDir := t.TempDir()
	p, err := New(Config{RunnerDir: t.TempDir(), StateDir: stateDir})
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(stateDir, "missing-runner")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "pid"), []byte("999999999"), 0600); err != nil {
		t.Fatal(err)
	}
	got, err := p.Inspect(context.Background(), provider.WorkerHandle{ProviderID: "missing-runner"})
	if err != nil {
		t.Fatal(err)
	}
	if got.State != core.WorkerFailed {
		t.Fatalf("unconfirmed runner exit must not pass; got %+v", got)
	}
}

func TestNativeExitFileIsWrittenAtomically(t *testing.T) {
	dir := t.TempDir()
	if err := writeNativeExitCode(dir, 17); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(dir, "exit-code"))
	if err != nil {
		t.Fatal(err)
	}
	if string(b) != "17" {
		t.Fatalf("exit code=%q, want 17", b)
	}
}

func TestNativeRunnerExitedBeforeExitCodePersistDoesNotReportUnknownFailure(t *testing.T) {
	runnerDir := t.TempDir()
	stateDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(runnerDir, "run.sh"), []byte("#!/bin/sh\nexit 17\n"), 0700); err != nil {
		t.Fatal(err)
	}
	p, err := New(Config{RunnerDir: runnerDir, StateDir: stateDir, HostID: "test"})
	if err != nil {
		t.Fatal(err)
	}
	reaped := make(chan struct{})
	resume := make(chan struct{})
	t.Cleanup(func() {
		select {
		case <-resume:
		default:
			close(resume)
		}
	})
	p.persistExitCode = func(dir string, code int) error {
		close(reaped) // cmd.Wait has finished; no exit-code file exists yet
		<-resume
		return writeNativeExitCode(dir, code)
	}
	h, err := p.Create(context.Background(), provider.WorkerSpec{
		WorkerID: "delayed-exit", PoolID: "test", RunnerName: "test",
		JITConfig: "dummy-config", Labels: []string{"runnerhub"},
		Isolation: core.IsolationHostPersistent,
	})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-reaped:
	case <-time.After(5 * time.Second):
		t.Fatal("native runner did not exit")
	}
	pending, err := p.Inspect(context.Background(), h)
	if err != nil {
		t.Fatal(err)
	}
	if pending.State != core.WorkerReady || pending.ExitCode != nil {
		t.Fatalf("must not declare failure before reaped exit code is persisted: %+v", pending)
	}
	close(resume)
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		got, err := p.Inspect(context.Background(), h)
		if err != nil {
			t.Fatal(err)
		}
		if got.State == core.WorkerFailed && got.ExitCode != nil && *got.ExitCode == 17 {
			return
		}
		if got.State == core.WorkerFailed && got.ExitCode == nil {
			t.Fatalf("lost exit code during persistence: %+v", got)
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("runner did not report persisted failure exit code")
}

func TestNativeRunnerEnvIsolationAndStateDirPermissions(t *testing.T) {
	runnerDir := t.TempDir()
	stateDir := filepath.Join(t.TempDir(), "process-state")
	if err := os.MkdirAll(stateDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(stateDir, 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("LANG", "C.UTF-8")
	t.Setenv("RUNNERHUB_ENROLLMENT_TOKEN", "secret-bootstrap-token")
	t.Setenv("RUNNERHUB_AGENT_SECRET", "secret-agent-key")
	t.Setenv("UNEXPECTED_PARENT_SECRET", "do-not-inherit-value")

	script := filepath.Join(runnerDir, "run.sh")
	if err := os.WriteFile(script, []byte("#!/bin/sh\nenv > \"$PWD/env.out\"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	p, err := New(Config{RunnerDir: runnerDir, StateDir: stateDir, HostID: "test"})
	if err != nil {
		t.Fatal(err)
	}
	h, err := p.Create(context.Background(), provider.WorkerSpec{
		WorkerID: "env-isolation", PoolID: "test", RunnerName: "test",
		JITConfig: "jit-secret-value", Labels: []string{"runnerhub"},
		Isolation: core.IsolationHostPersistent,
	})
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		got, err := p.Inspect(context.Background(), h)
		if err != nil {
			t.Fatal(err)
		}
		if got.State == core.WorkerCompleted {
			break
		}
		if got.State == core.WorkerFailed {
			t.Fatalf("runner failed unexpectedly: %+v", got)
		}
		time.Sleep(20 * time.Millisecond)
	}

	stateInfo, err := os.Stat(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	if perm := stateInfo.Mode().Perm(); perm != 0700 {
		t.Fatalf("stateDir mode=%04o, want 0700", perm)
	}
	workerDir := filepath.Join(stateDir, h.ProviderID)
	workerInfo, err := os.Stat(workerDir)
	if err != nil {
		t.Fatal(err)
	}
	if perm := workerInfo.Mode().Perm(); perm != 0700 {
		t.Fatalf("workerDir mode=%04o, want 0700", perm)
	}

	rawEnv, err := os.ReadFile(filepath.Join(workerDir, "runner", "env.out"))
	if err != nil {
		t.Fatal(err)
	}
	captured := string(rawEnv)
	for _, want := range []string{
		"ACTIONS_RUNNER_INPUT_JITCONFIG=jit-secret-value",
		"RUNNERHUB_WORKER_ID=env-isolation",
		"LANG=C.UTF-8",
		"PATH=",
	} {
		if !strings.Contains(captured, want) {
			t.Fatalf("captured runner env missing %q:\n%s", want, captured)
		}
	}
	for _, forbidden := range []string{
		"RUNNERHUB_ENROLLMENT_TOKEN",
		"secret-bootstrap-token",
		"RUNNERHUB_AGENT_SECRET",
		"secret-agent-key",
		"UNEXPECTED_PARENT_SECRET",
		"do-not-inherit-value",
	} {
		if strings.Contains(captured, forbidden) {
			t.Fatalf("captured runner env leaked %q:\n%s", forbidden, captured)
		}
	}
	for _, line := range strings.Split(strings.TrimSpace(captured), "\n") {
		k, _, _ := strings.Cut(line, "=")
		if strings.HasPrefix(k, "RUNNERHUB_") && k != "RUNNERHUB_WORKER_ID" {
			t.Fatalf("captured runner env leaked RUNNERHUB_* variable %q", line)
		}
	}
}

func TestNativeRestartRecognizesAndStopsWorker(t *testing.T) {
	cfg := Config{RunnerDir: t.TempDir(), StateDir: t.TempDir()}
	if err := os.WriteFile(filepath.Join(cfg.RunnerDir, "run.sh"), []byte("#!/bin/sh\ntrap 'exit 0' INT\nwhile :; do sleep 0.05; done\n"), 0700); err != nil {
		t.Fatal(err)
	}
	p, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	h, err := p.Create(t.Context(), provider.WorkerSpec{WorkerID: "restart", RunnerName: "runner", JITConfig: "dummy", Isolation: core.IsolationHostPersistent})
	if err != nil {
		t.Fatal(err)
	}
	active, _ := p.activeRuns.Load(h.ProviderID)
	run := active.(*nativeRun)
	t.Cleanup(func() { _ = run.proc.Kill(); <-run.done })
	restarted, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if state, err := restarted.Inspect(t.Context(), h); err != nil || state.State != core.WorkerReady {
		t.Fatalf("recovery: %+v, %v", state, err)
	}
	if err := restarted.Stop(t.Context(), h); err != nil {
		t.Fatal(err)
	}
	select {
	case <-run.done:
	case <-time.After(3 * time.Second):
		t.Fatal("worker not stopped")
	}
}

// The agent cancels a command's context as soon as Create returns. The runner
// has to outlive it, or every native job dies right after it starts.
func TestNativeRunnerOutlivesCreateContext(t *testing.T) {
	runnerDir := t.TempDir()
	stateDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(runnerDir, "run.sh"), []byte("#!/bin/sh\nexec sleep 30\n"), 0700); err != nil {
		t.Fatal(err)
	}
	p, err := New(Config{RunnerDir: runnerDir, StateDir: stateDir, HostID: "test"})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	h, err := p.Create(ctx, provider.WorkerSpec{
		WorkerID: "outlives", PoolID: "test", RunnerName: "test", JITConfig: "dummy-config",
		Labels: []string{"runnerhub"}, Isolation: core.IsolationHostPersistent,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = p.Stop(context.Background(), h)
		_ = p.Delete(context.Background(), h)
	})
	cancel()
	// Long enough for a context-bound child to be killed and reaped.
	time.Sleep(500 * time.Millisecond)
	got, err := p.Inspect(context.Background(), h)
	if err != nil {
		t.Fatal(err)
	}
	if got.State != core.WorkerReady {
		t.Fatalf("runner state after the create context ended = %s (%s), want %s", got.State, got.SafeDetail, core.WorkerReady)
	}
}
