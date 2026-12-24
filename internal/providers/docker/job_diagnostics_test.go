package docker

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/provider"
)

const (
	logDone  = "[2026-12-22 10:00:09Z INFO Listener] Runner execution has finished with return code 0\n"
	logCrash = "[2026-12-22 10:00:08Z INFO JobDispatcher] Return code 137 indicate worker encounter an unhandled exception or app crash, attach worker stdout/stderr to JobRequest result.\n"
	logStep  = "[2026-12-22 10:00:05Z INFO StepsRunner] Starting the step.\n"
)

type diagFile struct {
	name, body string
	link       bool // Symbolic link to body.
	hard       bool // Hard link to body.
}

func diagArchive(t *testing.T, files ...diagFile) []byte {
	t.Helper()
	var buf bytes.Buffer
	w := tar.NewWriter(&buf)
	for _, f := range files {
		h := &tar.Header{Name: f.name, Mode: 0o644, Size: int64(len(f.body)), Typeflag: tar.TypeReg}
		if f.link {
			h.Typeflag, h.Linkname, h.Size = tar.TypeSymlink, f.body, 0
		}
		if f.hard {
			h.Typeflag, h.Linkname, h.Size = tar.TypeLink, f.body, 0
		}
		if err := w.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if h.Typeflag == tar.TypeReg {
			if _, err := io.WriteString(w, f.body); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

type jobFixture struct {
	p        *Provider
	run      *fakeRunner
	id       string
	state    string
	dind     string
	archive  []byte
	copyErr  error
	jit      string
	jitFile  string
	streamed [][]string
}

func newJobFixture(t *testing.T, state string, files ...diagFile) *jobFixture {
	t.Helper()
	f := &jobFixture{id: strings.Repeat("a", 64), state: state, archive: diagArchive(t, files...)}
	f.jit = base64.StdEncoding.EncodeToString([]byte(`{".runner":"cnVubmVyLXNldHRpbmdzLXBhcnQ=",".credentials":"Y3JlZGVudGlhbC1wYXJ0LXZhbHVl"}`))
	f.run = &fakeRunner{fn: func(_ string, a ...string) (string, error) {
		joined := strings.Join(a, " ")
		switch {
		case a[0] == "logs":
			t.Error("container stdout was read on the job diagnostics path")
		case a[0] == "ps":
			if f.dind != "" {
				return "sidecar\n", nil
			}
		case a[0] == "inspect" && strings.Contains(joined, "io.runnerhub.worker"):
			return "w1\n", nil
		case a[0] == "inspect" && a[1] == "sidecar":
			return f.dind, nil
		case a[0] == "inspect":
			if f.state == "" {
				return "", errors.New("No such container")
			}
			return f.state, nil
		}
		return "", nil
	}}
	p, err := newWithRunner(Config{StateDir: t.TempDir(), AllowedImages: []string{"img"}}, f.run)
	if err != nil {
		t.Fatal(err)
	}
	p.stream = func(_ context.Context, _ string, args []string, read func(io.Reader) error) error {
		f.streamed = append(f.streamed, args)
		if f.copyErr != nil {
			return f.copyErr
		}
		if err := read(bytes.NewReader(f.archive)); err != nil && !errors.Is(err, errStopStream) {
			return err
		}
		return nil
	}
	dir := p.workerStateDir("w1")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	f.jitFile = filepath.Join(dir, "jitconfig")
	if err := os.WriteFile(f.jitFile, []byte(f.jit), 0o600); err != nil {
		t.Fatal(err)
	}
	f.p = p
	return f
}

func (f *jobFixture) collect(observed *provider.WorkerState) *core.JobDiagnostics {
	return f.p.CollectJobDiagnostics(context.Background(), provider.WorkerHandle{ProviderID: f.id}, observed)
}

func exitedState(code int, oom bool) string {
	return fmt.Sprintf(`{"Status":"exited","Running":false,"ExitCode":%d,"OOMKilled":%t,"StartedAt":"2026-12-22T10:00:00Z","FinishedAt":"2026-12-22T10:00:10Z"}`, code, oom)
}

const runningState = `{"Status":"running","Running":true,"ExitCode":0,"StartedAt":"2026-12-22T10:00:00Z","FinishedAt":"0001-01-01T00:00:00Z"}`

func jobLogs(runner, worker string) []diagFile {
	return []diagFile{{name: "_diag/Runner_20261222-100000-utc.log", body: runner}, {name: "_diag/Worker_20261222-100001-utc.log", body: worker}}
}

func TestJobDiagnosticsTriggers(t *testing.T) {
	abandoned := "[2026-12-22 10:00:08Z INFO JobDispatcher] finish job request for job 1b2c with result: Abandoned\n"
	for name, tc := range map[string]struct {
		state, dind, runner string
		noJob               bool
		observed            *provider.WorkerState
		want                string
	}{
		"clean exit after a job":                {state: exitedState(0, false), runner: logDone},
		"normal delete while still running":     {state: runningState, runner: logStep},
		"error exit before any job":             {state: exitedState(1, false), runner: logDone, noJob: true},
		"non-zero exit":                         {state: exitedState(137, false), runner: logStep, want: core.JobDiagnosticsNonZeroExit},
		"out of memory":                         {state: exitedState(0, true), runner: logDone, want: core.JobDiagnosticsOOMKilled},
		"out of memory seen by the cgroup":      {state: exitedState(1, false), runner: logDone, observed: &provider.WorkerState{OOMKilled: true}, want: core.JobDiagnosticsOOMKilled},
		"sidecar exited":                        {state: runningState, dind: exitedState(2, false), runner: logStep, observed: &provider.WorkerState{}, want: core.JobDiagnosticsDinDExited},
		"sidecar out of memory":                 {state: runningState, dind: exitedState(137, true), runner: logStep, observed: &provider.WorkerState{}, want: core.JobDiagnosticsOOMKilled},
		"sidecar exited, seen only on delete":   {state: runningState, dind: exitedState(2, false), runner: logStep},
		"sidecar exited after the runner":       {state: exitedState(0, false), dind: exitedState(137, true), runner: logDone, observed: &provider.WorkerState{}},
		"healthy sidecar":                       {state: runningState, dind: runningState, runner: logStep},
		"job process crashed":                   {state: runningState, runner: logCrash, want: core.JobDiagnosticsWorkerCrashed},
		"job process crashed, listener is done": {state: exitedState(0, false), runner: logCrash + logDone, want: core.JobDiagnosticsWorkerCrashed},
		"listener killed but container exits 0": {state: exitedState(0, false), runner: logStep, want: core.JobDiagnosticsRunnerLost},
		"connection to GitHub lost":             {state: exitedState(0, false), runner: abandoned + logDone, want: core.JobDiagnosticsRunnerLost},
	} {
		t.Run(name, func(t *testing.T) {
			files := jobLogs(tc.runner, logStep)
			if tc.noJob {
				files = files[:1]
			}
			f := newJobFixture(t, tc.state, files...)
			f.dind = tc.dind
			got := f.collect(tc.observed)
			if tc.want == "" {
				if got != nil {
					t.Fatalf("unexpected capture: %+v", got)
				}
				return
			}
			if got == nil || got.Trigger != tc.want || !got.JobProcessSeen || got.Dropped != "" || got.WorkerLog == "" || !got.Valid() {
				t.Fatalf("capture = %+v, want trigger %s", got, tc.want)
			}
			if (got.DinD != nil) != (tc.dind != "") {
				t.Fatalf("sidecar metadata = %+v", got.DinD)
			}
			if got.Runner.StartedAt.IsZero() || (got.Runner.Status == "running") != (got.Runner.ExitCode == nil) {
				t.Fatalf("runner metadata = %+v", got.Runner)
			}
		})
	}
}

func TestJobDiagnosticsMissingContainer(t *testing.T) {
	f := newJobFixture(t, "")
	if got := f.collect(nil); got != nil || len(f.streamed) != 0 {
		t.Fatalf("capture = %+v, copies = %v", got, f.streamed)
	}
	if got := f.p.CollectJobDiagnostics(t.Context(), provider.WorkerHandle{ProviderID: workerCleanupPrefix + "w1"}, nil); got != nil {
		t.Fatalf("cleanup handle captured: %+v", got)
	}
}

func TestJobDiagnosticsRedactsAndOmitsJobData(t *testing.T) {
	line := func(level, component, message string) string {
		return fmt.Sprintf("[2026-12-22 10:00:05Z %s %s] %s\n", level, component, message)
	}
	f := newJobFixture(t, exitedState(137, false))
	leaks := []string{
		"env-value-1", "arg-value-2", "job-json-3", "expr-value-4", "step-output-5", "input-value-6", "linked-7",
		"hunter2", "correct horse", "ghs_abcdefghijklmnop", "eyJhbGciOiJSUzI1NiJ9.eyJzdWIiOiJ4In0", "c2lnbmF0dXJl",
		"github_pat_11ABCDEFG", "opaquebearervalue", "dXNlcjpwYXNzd29yZA", "urlpass", "sigvalue", "AKIAIOSFODNN7EXAMPLE",
		"cnVubmVyLXNldHRpbmdzLXBhcnQ", "Y3JlZGVudGlhbC1wYXJ0LXZhbHVl", f.jit,
	}
	worker := line("INFO", "ActionManifestManager", "Add env FOO = env-value-1") +
		line("INFO", "ProcessInvokerWrapper", "  Arguments: '-c arg-value-2'") +
		line("INFO", "Worker", "Job message:") + " {\n  \"variables\": { \"x\": \"job-json-3\" }\n}\n" +
		line("INFO", "StepsRunner", "Expanded: ('expr-value-4' == 'x')") +
		line("INFO", "ExecutionContext", "Set input input-value-6") +
		line("ERR ", "JobRunner", `{"password": "hunter2"}`) +
		line("ERR ", "JobRunner", "passphrase = correct horse") +
		line("ERR ", "JobRunner", "remote said ghs_abcdefghijklmnop") +
		line("ERR ", "JobRunner", "remote said gh\x00s_abcdefghijklmnop") +
		line("ERR ", "JobRunner", "jwt ghs_12345_eyJhbGciOiJSUzI1NiJ9.eyJzdWIiOiJ4In0.c2lnbmF0dXJl") +
		line("ERR ", "JobRunner", "pat github_pat_11ABCDEFG0123456789") +
		line("ERR ", "JobRunner", "Authorization: Custom opaquebearervalue") +
		line("ERR ", "JobRunner", "sent basic dXNlcjpwYXNzd29yZA==") +
		line("ERR ", "JobRunner", "fetch https://user:urlpass@example.com/a?sig=sigvalue failed") +
		line("ERR ", "JobRunner", "key AKIAIOSFODNN7EXAMPLE") +
		line("ERR ", "JobRunner", "part cnVubmVyLXNldHRpbmdzLXBhcnQ= and Y3JlZGVudGlhbC1wYXJ0LXZhbHVl") +
		line("ERR ", "JobRunner", "config "+f.jit) +
		line("ERR ", "JobRunner", "System.IO.IOException: No space left on device") +
		"   at GitHub.Runner.Worker.JobRunner.RunAsync(AgentJobRequestMessage message)\n" + logStep
	f.archive = diagArchive(t,
		diagFile{name: "_diag/Runner_20261222-100000-utc.log", body: logStep},
		diagFile{name: "_diag/Worker_20261222-100001-utc.log", body: worker},
		diagFile{name: "_diag/Worker_20261222-100002-utc.log", body: "/run/runnerhub/jitconfig-linked-7", link: true},
		diagFile{name: "_diag/pages/step.log", body: line("ERR ", "Worker", "step-output-5")},
	)
	got := f.collect(nil)
	if got == nil || got.Dropped != "" {
		t.Fatalf("capture = %+v", got)
	}
	for _, leak := range leaks {
		if strings.Contains(got.RunnerLog+got.WorkerLog, leak) {
			t.Errorf("%q leaked:\n%s", leak, got.WorkerLog)
		}
	}
	for _, want := range []string{"No space left on device", "at GitHub.Runner.Worker.JobRunner.RunAsync", "Starting the step.", "lines omitted]"} {
		if !strings.Contains(got.WorkerLog, want) {
			t.Errorf("useful evidence %q is missing:\n%s", want, got.WorkerLog)
		}
	}
	if want := []string{"cp", f.id + ":/home/runner/_diag", "-"}; len(f.streamed) != 1 || strings.Join(f.streamed[0], " ") != strings.Join(want, " ") {
		t.Fatalf("copies = %v", f.streamed)
	}
}

// Every secret the pre-job redactor recognizes must also go on this path.
func TestJobDiagnosticsCoversExistingRedaction(t *testing.T) {
	for _, secret := range []string{
		"Authorization: Bearer super-secret-token", "password=hunter2", "github_pat_abcdefghijklmnopqrstuvwxyz",
		"vcp_abcdefghijklmnopqrstuvwxyz012345", "token: abc", "jitconfig=abc", strings.Repeat("a", 96),
	} {
		raw := "[2026-12-22 10:00:05Z ERR  Runner] " + secret + "\n"
		got, _, err := redactJobLog(raw, nil)
		value := secret[strings.LastIndexAny(secret, " =")+1:]
		if err != nil || strings.Contains(got, value) || !strings.Contains(got, "[REDACTED") {
			t.Errorf("redact %q = %q, %v", secret, got, err)
		}
	}
}

func TestJobDiagnosticsFailClosed(t *testing.T) {
	for name, tc := range map[string]struct {
		breakIt func(*jobFixture)
		want    string
	}{
		"redaction error": {func(f *jobFixture) {
			f.p.redactJobLog = func(string, []string) (string, bool, error) { return "leak", false, errors.New("boom") }
		}, core.JobDiagnosticsRedactionFailed},
		"error in the second log only": {func(f *jobFixture) {
			f.p.redactJobLog = func(raw string, known []string) (string, bool, error) {
				if raw == logStep {
					return "leak", false, errors.New("boom")
				}
				return redactJobLog(raw, known)
			}
		}, core.JobDiagnosticsRedactionFailed},
		"redaction panic": {func(f *jobFixture) {
			f.p.redactJobLog = func(string, []string) (string, bool, error) { panic("leak") }
		}, core.JobDiagnosticsRedactionFailed},
		"JIT configuration missing": {func(f *jobFixture) { _ = os.Remove(f.jitFile) }, core.JobDiagnosticsRedactionFailed},
		"JIT configuration empty":   {func(f *jobFixture) { _ = os.WriteFile(f.jitFile, nil, 0o600) }, core.JobDiagnosticsRedactionFailed},
		"copy fails":                {func(f *jobFixture) { f.copyErr = errors.New("leak") }, core.JobDiagnosticsLogsUnreadable},
		"archive is cut short":      {func(f *jobFixture) { f.archive = f.archive[:600] }, core.JobDiagnosticsLogsUnreadable},
	} {
		t.Run(name, func(t *testing.T) {
			f := newJobFixture(t, exitedState(137, false), jobLogs(logCrash, logStep)...)
			tc.breakIt(f)
			got := f.collect(nil)
			if got == nil || got.Dropped != tc.want || got.RunnerLog != "" || got.WorkerLog != "" || got.Truncated || !got.Valid() {
				t.Fatalf("capture = %+v, want dropped %s", got, tc.want)
			}
			if got.Trigger != core.JobDiagnosticsNonZeroExit || got.Runner.ExitCode == nil || *got.Runner.ExitCode != 137 {
				t.Fatalf("exit metadata lost: %+v", got)
			}
		})
	}
	for _, survivor := range []string{"x known-secret x", "ghs_abcdefgh", "-----BEGIN RSA", strings.Repeat("Z", 72)} {
		if checkJobLogRedacted(survivor, []string{"known-secret"}) == nil {
			t.Errorf("%q passed the final check", survivor)
		}
	}
}

func TestJobDiagnosticsBounds(t *testing.T) {
	var big strings.Builder
	for i := range 20000 {
		fmt.Fprintf(&big, "[2026-12-22 10:00:05Z ERR  Runner] problem %d %s\n", i, strings.Repeat("words ", i%200))
	}
	f := newJobFixture(t, exitedState(1, false), jobLogs(big.String(), big.String())...)
	got := f.collect(nil)
	if got == nil || !got.Truncated || !got.Valid() {
		t.Fatalf("capture is not bounded: %+v", got)
	}
	for _, text := range []string{got.RunnerLog, got.WorkerLog} {
		if len(text) > core.MaxJobDiagnosticsLogBytes || !strings.HasPrefix(text, "[truncated]\n[2026") || !strings.Contains(text, "problem 19999 ") {
			t.Fatalf("tail of %d bytes starts %.60q", len(text), text)
		}
	}

	if _, err := newJobFixture(t, "").p.readRunnerLogs(t.Context(), "x", time.Time{}); err != nil {
		t.Fatalf("empty archive: %v", err)
	}
	huge := newJobFixture(t, exitedState(1, false))
	header := diagArchive(t, diagFile{name: "_diag/aaa", body: ""})[:512]
	var tarHead bytes.Buffer
	w := tar.NewWriter(&tarHead)
	if err := w.WriteHeader(&tar.Header{Name: "_diag/Runner_20261222-100000-utc.log", Mode: 0o644, Size: 1 << 40, Typeflag: tar.TypeReg, Format: tar.FormatGNU}); err != nil {
		t.Fatal(err)
	}
	huge.p.stream = func(_ context.Context, _ string, _ []string, read func(io.Reader) error) error {
		return read(io.MultiReader(bytes.NewReader(header), &tarHead, zeros{}))
	}
	if got := huge.collect(nil); got == nil || got.Dropped != core.JobDiagnosticsLogsTooLarge {
		t.Fatalf("endless log: %+v", got)
	}
}

type zeros struct{}

func (zeros) Read(b []byte) (int, error) { clear(b); return len(b), nil }

// A secret cut by the raw read limit has lost the prefix that identifies it.
func TestReadTailDropsPartialFirstLine(t *testing.T) {
	got, cut, err := readTail(strings.NewReader("ghs_"+strings.Repeat("s", 90)+"\nnext\nlast\n"), 40)
	if err != nil || !cut || got != "next\nlast\n" {
		t.Fatalf("tail = %q, %t, %v", got, cut, err)
	}
}

// A script's output can look like a stack frame only if it reaches the log,
// but a frame must still not smuggle arbitrary text past the line filter.
func TestStackFramePatternRejectsFreeText(t *testing.T) {
	for line, want := range map[string]bool{
		"   at GitHub.Runner.Sdk.ProcessInvoker.ExecuteAsync(String a) in /src/x.cs:line 3": true,
		"   at System.Collections.Generic.List`1.get_Item(Int32 index)":                     true,
		"   at noon the password is x":                                                      false,
		"  \"at\": \"value(\"":                                                              false,
	} {
		if stackFramePattern.MatchString(line) != want {
			t.Errorf("%q: want %t", line, want)
		}
	}
}

// A delete removes the sidecar and then kills the runner. When it stops
// halfway, the retry must not read those traces as a failed job.
func TestJobDiagnosticsDeleteRetry(t *testing.T) {
	for name, tc := range map[string]struct {
		before, dind, runner string
		after                string
		want                 string
	}{
		"finished job, sidecar removed":             {before: exitedState(0, false), dind: runningState, runner: logDone, after: exitedState(0, false)},
		"finished job, runner killed by the delete": {before: runningState, dind: runningState, runner: logStep, after: exitedState(137, false)},
		"failed job keeps its first exit state":     {before: exitedState(3, false), dind: runningState, runner: logStep, after: exitedState(3, false), want: core.JobDiagnosticsNonZeroExit},
		"crashed job, runner killed by the delete":  {before: runningState, dind: runningState, runner: logCrash, after: exitedState(137, false), want: core.JobDiagnosticsWorkerCrashed},
	} {
		for _, restart := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, agent restart %t", name, restart), func(t *testing.T) {
				f := newJobFixture(t, tc.before, jobLogs(tc.runner, logStep)...)
				f.dind = tc.dind
				dir := f.p.workerStateDir("w1")
				for file, body := range map[string]string{"provider-id": f.id, "dind-mode": ""} {
					if err := os.WriteFile(filepath.Join(dir, file), []byte(body), 0o600); err != nil {
						t.Fatal(err)
					}
				}
				normal := f.run.fn
				f.run.fn = func(name string, a ...string) (string, error) {
					if a[0] != "rm" {
						return normal(name, a...)
					}
					if a[len(a)-1] == f.id {
						f.state = tc.after
						return "", errors.New("removal of container is already in progress")
					}
					f.dind = ""
					return "", nil
				}
				first := f.collect(nil)
				if err := f.p.Delete(t.Context(), provider.WorkerHandle{ProviderID: f.id}); err == nil {
					t.Fatal("delete did not stop halfway")
				}
				if f.dind != "" || !f.p.handleUsesDinD(f.id) {
					t.Fatal("the sidecar is not missing")
				}
				if restart {
					p, err := newWithRunner(f.p.cfg, f.run)
					if err != nil {
						t.Fatal(err)
					}
					p.stream = f.p.stream
					f.p = p
				}
				// Neither the retried delete nor an inspection between the two
				// attempts may judge the worker again.
				for _, got := range []*core.JobDiagnostics{first, f.collect(nil), f.collect(&provider.WorkerState{State: core.WorkerFailed})} {
					if tc.want == "" {
						if got != nil {
							t.Fatalf("a finished job was captured: %+v", got)
						}
						continue
					}
					if got == nil || got.Trigger != tc.want || got.WorkerLog == "" || got.DinD == nil {
						t.Fatalf("capture = %+v, want %s", got, tc.want)
					}
					if (got.Runner.Status == "running") != (tc.before == runningState) {
						t.Fatalf("exit state is from the delete: %+v", got.Runner)
					}
				}
			})
		}
	}
}

// The agent can stop after the first delete attempt touched the containers but
// before anything was recorded. The runner's own exit then decides.
func TestJobDiagnosticsMissingSidecarIsNoFailureOnDelete(t *testing.T) {
	f := newJobFixture(t, exitedState(0, false), jobLogs(logDone, logStep)...)
	for file, body := range map[string]string{"provider-id": f.id, "dind-mode": ""} {
		if err := os.WriteFile(filepath.Join(f.p.workerStateDir("w1"), file), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if got := f.collect(nil); got != nil {
		t.Fatalf("captured %+v", got)
	}
}

func TestJobDiagnosticsDeleteLook(t *testing.T) {
	look := func(f *jobFixture) string { return filepath.Join(f.p.workerStateDir("w1"), deleteLookFile) }

	inspected := newJobFixture(t, exitedState(1, false), jobLogs(logStep, logStep)...)
	if inspected.collect(&provider.WorkerState{}) == nil {
		t.Fatal("no capture")
	}
	if _, err := os.Stat(look(inspected)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("an inspection recorded a delete: %v", err)
	}

	// A cancelled command never reaches the delete, so nothing is settled yet.
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	f := newJobFixture(t, exitedState(1, false), jobLogs(logStep, logStep)...)
	f.p.CollectJobDiagnostics(cancelled, provider.WorkerHandle{ProviderID: f.id}, nil)
	if _, err := os.Stat(look(f)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a cancelled command recorded a delete: %v", err)
	}

	if err := os.WriteFile(look(f), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := f.collect(nil); got != nil {
		t.Fatalf("damaged record: captured %+v", got)
	}
	if err := os.WriteFile(look(f), []byte(`{"providerId":"other"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := f.collect(nil); got == nil {
		t.Fatal("a record for another container was used")
	}
}

func TestJobDiagnosticsDeleteLimitFitsTheLease(t *testing.T) {
	const lease = time.Minute // agenthub's command lease.
	f := newJobFixture(t, exitedState(1, false), jobLogs(logStep, logStep)...)
	stream := f.p.stream
	var left time.Duration
	f.p.stream = func(ctx context.Context, name string, args []string, read func(io.Reader) error) error {
		deadline, _ := ctx.Deadline()
		left = time.Until(deadline)
		return stream(ctx, name, args, read)
	}
	if f.collect(nil) == nil || left <= 0 || left > lease/10 {
		t.Fatalf("capture before delete may take %s", left)
	}
}

func TestJobDiagnosticsPlantedFiles(t *testing.T) {
	forged := "[2026-12-22 10:00:01Z INFO JobDispatcher] forged-text\n"
	real := jobLogs(logStep, logStep)
	for name, tc := range map[string]struct {
		files   []diagFile
		want    string
		dropped string
	}{
		"made-up name":                      {files: []diagFile{real[0], {name: "_diag/Runner_zzzzzzzz.log", body: logCrash + forged}, real[1]}},
		"later time":                        {files: []diagFile{real[0], {name: "_diag/Runner_20261222-100500-utc.log", body: logCrash + forged}, real[1]}},
		"time before the container started": {files: []diagFile{{name: "_diag/Runner_20261222-095959-utc.log", body: logCrash + forged}, real[0], real[1]}},
		"impossible time":                   {files: []diagFile{{name: "_diag/Runner_20261222-100099-utc.log", body: logCrash + forged}, real[0], real[1]}},
		"symbolic link":                     {files: []diagFile{{name: "_diag/Runner_20261222-100000-utc.log", body: "/etc/shadow", link: true}, real[1]}},
		"later files next to a real crash": {files: []diagFile{
			{name: "_diag/Runner_20261222-100000-utc.log", body: logCrash}, {name: "_diag/Runner_20261222-100500-utc.log", body: logDone + forged},
			real[1], {name: "_diag/Worker_20261222-100500-utc.log", body: forged},
		}, want: core.JobDiagnosticsWorkerCrashed},
		"hard link to the worker log": {files: []diagFile{
			{name: "_diag/AAA", body: logStep}, {name: "_diag/Runner_20261222-100000-utc.log", body: logCrash},
			{name: "_diag/Worker_20261222-100001-utc.log", body: "_diag/AAA", hard: true},
		}, want: core.JobDiagnosticsWorkerCrashed, dropped: core.JobDiagnosticsLogsUnreadable},
		"hard link to the runner log": {files: []diagFile{
			{name: "_diag/AAA", body: logStep}, {name: "_diag/Runner_20261222-100000-utc.log", body: "_diag/AAA", hard: true}, real[1],
		}},
	} {
		t.Run(name, func(t *testing.T) {
			state := runningState
			if name == "hard link to the runner log" {
				state = exitedState(0, false)
			}
			f := newJobFixture(t, state, tc.files...)
			got := f.collect(nil)
			if tc.want == "" {
				if got != nil {
					t.Fatalf("a planted file made a capture: %+v", got)
				}
				return
			}
			if got == nil || got.Trigger != tc.want || got.Dropped != tc.dropped || strings.Contains(got.RunnerLog+got.WorkerLog, "forged-text") {
				t.Fatalf("capture = %+v", got)
			}
		})
	}
}

// The runner itself continues in a new file once one is full.
func TestJobDiagnosticsFollowsFullLogs(t *testing.T) {
	full := strings.Repeat(strings.Repeat("x", 1023)+"\n", runnerLogPageBytes/1024)
	f := newJobFixture(t, exitedState(0, false),
		diagFile{name: "_diag/Runner_20261222-100000-utc.log", body: full},
		diagFile{name: "_diag/Runner_20261222-110000-utc.log", body: logCrash + logDone},
		diagFile{name: "_diag/Runner_20261222-120000-utc.log", body: logStep},
		diagFile{name: "_diag/Worker_20261222-100001-utc.log", body: logStep})
	if got := f.collect(nil); got == nil || got.Trigger != core.JobDiagnosticsWorkerCrashed || !got.Truncated || !strings.Contains(got.RunnerLog, "Return code 137") {
		t.Fatalf("capture = %+v", got)
	}
}

func TestJobDiagnosticsStopsBeforeStepOutput(t *testing.T) {
	for _, dir := range []string{"_diag/blocks/", "_diag/pages/"} {
		f := newJobFixture(t, exitedState(1, false), diagFile{name: "_diag/Runner_20261222-100000-utc.log", body: logStep})
		archive := io.MultiReader(bytes.NewReader(diagArchive(t, diagFile{name: "_diag/Runner_20261222-100000-utc.log", body: logStep}, diagFile{name: dir + "x"})[:2048-512]), failingReader{t})
		f.p.stream = func(_ context.Context, _ string, _ []string, read func(io.Reader) error) error {
			if err := read(archive); !errors.Is(err, errStopStream) {
				t.Errorf("read ended with %v", err)
			}
			return nil
		}
		if got := f.collect(nil); got != nil {
			t.Fatalf("no job started, but captured %+v", got)
		}
	}
}

type failingReader struct{ t *testing.T }

func (r failingReader) Read([]byte) (int, error) {
	r.t.Error("read past the start of the step output")
	return 0, io.ErrUnexpectedEOF
}

func TestJobLogLeakShapes(t *testing.T) {
	const hex40, secret = "3f9a1c0b7e5d48261f0e9d8c7b6a594837261504", "Tr0ub4dor&3"
	const hex64 = hex40 + "3f9a1c0b7e5d48261f0e9d8c"
	b64 := base64.StdEncoding.EncodeToString
	const token = "ghs_16C7e42F292c6912E7"
	stepLine := func(name string) string { return "INFO StepsRunner] Processing step: DisplayName='" + name + "'" }
	for name, tc := range map[string]struct{ line, leak, keep string }{
		"step mysql -p":        {stepLine("Run mysql -uroot -p" + secret + " db"), secret, "DisplayName='Run [script omitted]"},
		"step docker login -p": {stepLine("Run docker login registry.test -u ci -p " + secret), secret, "Run [script omitted]"},
		"step --password":      {stepLine("Run tool --password " + secret + " sync"), secret, "Run [script omitted]"},
		"step .netrc":          {stepLine("Run echo machine h login ci password " + secret + " > ~/.netrc"), secret, "Run [script omitted]"},
		"step after Post":      {stepLine("Post Run echo " + secret), secret, "Post Run [script omitted]"},
		"step password with @": {stepLine("Run sqlplus scott/" + secret + "@db"), secret, "Run [script omitted]"},
		"action step":          {stepLine("Run actions/checkout@v4"), "", "DisplayName='Run actions/checkout@v4'"},
		"action post step":     {stepLine("Post Run actions/cache/save@v4.2.0"), "", "DisplayName='Post Run actions/cache/save@v4.2.0'"},
		"action, then script":  {stepLine("Run a/b@v1 " + secret), secret, "Run [script omitted]"},
		"token as action ref":  {stepLine("Run a/b@" + token), token, ""},
		"step name elsewhere":  {"ERR  JobRunner] step 'Run echo " + secret + "' failed", secret, "step 'Run [script omitted]"},
		"named step":           {stepLine("Build the image"), "", "DisplayName='Build the image'"},

		"40 hex characters":      {"ERR  JobRunner] value " + hex40, hex40, "value [REDACTED"},
		"64 hex characters":      {"WARN Runner] value " + hex40 + hex40[:24], hex40, "value [REDACTED"},
		"32 characters":          {"WARN Runner] value " + hex40[:32], hex40[:32], "value [REDACTED"},
		"cloud secret key":       {"ERR  JobRunner] value wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY", "wJalrXUtnFEMI", ""},
		"letters only":           {"ERR  JobRunner] value qWxZbNtRuJpLkHvGcFdSaQeWyTzXrMnB", "qWxZ", ""},
		"PEM body line":          {"ERR  JobRunner] MIIEpAIBAAKCAQEA7bq8Yy0mS1q3c2V4u5t6r7e8w9q0a1s2d3f4g5h6j7k8l9z0", "MIIEpAIB", ""},
		"cookie":                 {"ERR  JobRunner] Cookie: session=" + secret + "; b=2", secret, "Cookie: [REDACTED]"},
		"set-cookie":             {"ERR  JobRunner] Set-Cookie: sid=" + secret, secret, ""},
		"sig outside a URL":      {"ERR  JobRunner] query se=2026&sig=" + secret, secret, ""},
		"Pwd":                    {"ERR  JobRunner] Server=db;Uid=ci;Pwd=" + secret + ";", secret, "Server=db"},
		"docker auth":            {`ERR  JobRunner] {"auths":{"r.test":{"auth": "Y2k6cGFzcw=="}}}`, "Y2k6cGFzcw", ""},
		"webhook path":           {"ERR  JobRunner] POST https://hooks.example.test/services/T0AB/B0CD/a8Kd03jfLq failed", "a8Kd03jfLq", "https://hooks.example.test/[path omitted] failed"},
		"password with a space":  {"ERR  JobRunner] login ci password " + secret, secret, "login ci password [REDACTED]"},
		"flag with a space":      {"ERR  JobRunner] tool --api-key " + secret, secret, ""},
		"image digest":           {"INFO ProcessInvokerWrapper] pull ghcr.io/a/b@sha256:" + hex64, "", "pull ghcr.io/a/b@sha256:" + hex64},
		"digest with a tail":     {"ERR  JobRunner] value sha256:" + hex64 + "ab", hex40, ""},
		"digest as a password":   {"ERR  JobRunner] password=sha256:" + hex64, hex40, ""},
		"port mapping":           {"ERR  JobRunner] docker run -p 8080:80 -p 53:53/udp image", "", "docker run -p 8080:80 -p 53:53/udp image"},
		"port, then a password":  {"ERR  JobRunner] run -p 8080:80 -p " + secret + " x", secret, "run -p 8080:80 -p [REDACTED]"},
		"password like a port":   {"ERR  JobRunner] login -p 8080:80" + secret, secret, "login -p [REDACTED]"},
		"-p with a value":        {"ERR  JobRunner] mysql -uroot -p" + secret, secret, ""},
		"URL password with /":    {"ERR  JobRunner] https://ci:pa/ss1@h.example/x", "ss1", ""},
		"base64 token":           {"ERR  JobRunner] value " + b64([]byte(token)), b64([]byte(token))[4:12], ""},
		"base64 token, offset 1": {"ERR  JobRunner] value " + b64([]byte("x"+token)), b64([]byte("x" + token))[4:12], ""},
		"base64 token, offset 2": {"ERR  JobRunner] value " + b64([]byte("xy"+token)), b64([]byte("xy" + token))[4:12], ""},
		"joined base64 token":    {"ERR  JobRunner] value a" + base64.RawURLEncoding.EncodeToString([]byte(token)), b64([]byte(token))[4:12], ""},
		"URL-encoded token":      {"ERR  JobRunner] value ghs%5F16C7e42F292c", "16C7e42F292c", ""},
		"twice-encoded token":    {"ERR  JobRunner] value github%255Fpat%255F11ABCDEFG0", "11ABCDEFG0", ""},

		"message of another component": {"ERR  ActionRunner] System.InvalidOperationException: bad " + secret, secret, "ActionRunner] System.InvalidOperationException: [message omitted]"},
		"warning without an exception": {"WARN GitHubActionsService] sent " + secret, secret, "WARN GitHubActionsService] [message omitted]"},
		"critical":                     {"CRIT Terminal] " + secret, secret, "CRIT Terminal] [message omitted]"},
		"useful runner error":          {"ERR  JobDispatcher] GitHub.DistributedTask.WebApi.TaskOrchestrationJobNotFoundException: job not found", "", "TaskOrchestrationJobNotFoundException: job not found"},
	} {
		t.Run(name, func(t *testing.T) {
			got, _, err := redactJobLog("[2026-12-22 10:00:05Z "+tc.line+"\n", nil)
			if err != nil {
				t.Fatal(err)
			}
			if tc.leak != "" && strings.Contains(got, tc.leak) {
				t.Errorf("leaked: %s", got)
			}
			if !strings.HasPrefix(got, "[2026-12-22 10:00:05Z ") || !strings.Contains(got, tc.keep) {
				t.Errorf("got %s\nwant it to keep %q", got, tc.keep)
			}
		})
	}
	for _, survivor := range []string{hex40, b64([]byte(token)), "ghs%5F16C7e42F292c"} {
		if checkJobLogRedacted("x "+survivor, nil) == nil {
			t.Errorf("%q passed the final check", survivor)
		}
	}
}

// The start script starts the listener again in the same container, and each
// start has its own log.
func TestJobDiagnosticsFollowsListenerRestarts(t *testing.T) {
	code := func(n int) string {
		return fmt.Sprintf("[2026-12-22 10:00:03Z INFO Listener] Runner execution has finished with return code %d\n", n)
	}
	// An unhandled error is code 2, but the listener does not log the code.
	unhandled := func(exception string) string {
		return "[2026-12-22 10:00:03Z ERR  Terminal] WRITE ERROR: An error occurred\n[2026-12-22 10:00:03Z ERR  Listener] " + exception + ": x\n   at System.Net.Http.HttpClient.Send()\n"
	}
	network := unhandled("System.Net.Http.HttpRequestException")
	for name, tc := range map[string]struct {
		logs []string
		want string
	}{
		"code 2, healthy job":             {logs: []string{code(2), logDone}},
		"update codes, healthy job":       {logs: []string{code(3), code(4), logDone}},
		"unhandled error, healthy job":    {logs: []string{network, logDone}},
		"code 2, real crash":              {logs: []string{code(2), logCrash + logDone}, want: core.JobDiagnosticsWorkerCrashed},
		"unhandled error, real crash":     {logs: []string{network, logCrash + logDone}, want: core.JobDiagnosticsWorkerCrashed},
		"crash, then restart":             {logs: []string{logCrash + network, logDone}, want: core.JobDiagnosticsWorkerCrashed},
		"restarted listener was killed":   {logs: []string{network, logStep}, want: core.JobDiagnosticsRunnerLost},
		"planted after a normal end":      {logs: []string{logDone, logCrash}},
		"planted after a fatal error":     {logs: []string{unhandled("GitHub.Runner.Sdk.NonRetryableException"), logDone}, want: core.JobDiagnosticsRunnerLost},
		"planted after a killed listener": {logs: []string{logStep, logDone}, want: core.JobDiagnosticsRunnerLost},
		"planted after the chain ended":   {logs: []string{code(2), logDone, logCrash}},
		"chain ends without a verdict":    {logs: []string{code(2), logStep, logCrash}, want: core.JobDiagnosticsRunnerLost},
	} {
		t.Run(name, func(t *testing.T) {
			var files []diagFile
			for i, body := range tc.logs {
				files = append(files, diagFile{name: fmt.Sprintf("_diag/Runner_20261222-1000%02d-utc.log", 10*i), body: body})
			}
			files = append(files, diagFile{name: "_diag/Worker_20261222-100045-utc.log", body: logStep})
			for _, observed := range []*provider.WorkerState{nil, {State: core.WorkerCompleted}} {
				got := newJobFixture(t, exitedState(0, false), files...).collect(observed)
				if tc.want == "" && got != nil || tc.want != "" && (got == nil || got.Trigger != tc.want || got.Dropped != "") {
					t.Fatalf("capture = %+v, want %q", got, tc.want)
				}
			}
		})
	}
}

// A delete that nobody judged can still kill the runner. Its retry must not
// read that as a failed job, also when the state directory is gone.
func TestJobDiagnosticsUnjudgedDelete(t *testing.T) {
	for _, noStateDir := range []bool{false, true} {
		f := newJobFixture(t, runningState, jobLogs(logStep, logStep)...)
		if noStateDir {
			if err := os.RemoveAll(f.p.workerStateDir("w1")); err != nil {
				t.Fatal(err)
			}
		}
		f.p.MarkJobDiagnosticsDelete(t.Context(), provider.WorkerHandle{ProviderID: f.id})
		f.state = exitedState(137, false)
		if got := f.collect(nil); got != nil || len(f.streamed) != 0 {
			t.Fatalf("captured %+v", got)
		}
	}

	// A verdict from before is worth more than the mark.
	f := newJobFixture(t, exitedState(3, false), jobLogs(logStep, logStep)...)
	first := f.collect(nil)
	f.p.MarkJobDiagnosticsDelete(t.Context(), provider.WorkerHandle{ProviderID: f.id})
	if got := f.collect(nil); first == nil || got == nil || got.Trigger != first.Trigger {
		t.Fatalf("captures = %+v, %+v", first, got)
	}
}

func TestJobDiagnosticsRecordsFailedCheck(t *testing.T) {
	for name, tc := range map[string]struct {
		breakIt func(*jobFixture)
		want    string
	}{
		"logs unreadable":   {func(f *jobFixture) { f.copyErr = errors.New("daemon error") }, deleteLookCheckFailed},
		"inspect fails":     {func(f *jobFixture) { f.state = "not JSON" }, deleteLookCheckFailed},
		"container is gone": {func(f *jobFixture) { f.state = "" }, ""},
		"healthy":           {func(*jobFixture) {}, ""},
	} {
		f := newJobFixture(t, runningState, jobLogs(logCrash, logStep)...)
		if name == "healthy" {
			f.archive = diagArchive(t, jobLogs(logStep, logStep)...)
		}
		crashed := f.state
		tc.breakIt(f)
		if got := f.collect(nil); got != nil {
			t.Fatalf("%s: captured %+v", name, got)
		}
		raw, err := os.ReadFile(filepath.Join(f.p.workerStateDir("w1"), deleteLookFile))
		var look deleteLook
		if err != nil || json.Unmarshal(raw, &look) != nil || look.Skipped != tc.want {
			t.Fatalf("%s: record %s, %v", name, raw, err)
		}
		f.state, f.copyErr = crashed, nil
		if got := f.collect(nil); got != nil {
			t.Fatalf("%s: the retry captured %+v", name, got)
		}
	}
}

func TestJobDiagnosticsRetryKeepsJobProcessSeen(t *testing.T) {
	f := newJobFixture(t, exitedState(3, false), jobLogs(logStep, logStep)...)
	if err := os.WriteFile(filepath.Join(f.p.workerStateDir("w1"), "provider-id"), []byte(f.id), 0o600); err != nil {
		t.Fatal(err)
	}
	if f.collect(nil) == nil {
		t.Fatal("no first capture")
	}
	f.run.fn = func(string, ...string) (string, error) { return "", errors.New("No such container") }
	f.copyErr = errors.New("No such container")
	got := f.collect(nil)
	if got == nil || !got.JobProcessSeen || got.Trigger != core.JobDiagnosticsNonZeroExit || got.Dropped != core.JobDiagnosticsLogsUnreadable {
		t.Fatalf("capture = %+v", got)
	}
}
