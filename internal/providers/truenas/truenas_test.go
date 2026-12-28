package truenas

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/images"
	"github.com/eutelic/runnerhub/internal/provider"
)

type testRunner struct{}

func (testRunner) Run(_ context.Context, _ string, _ ...string) (string, error) {
	return "ok", nil
}

func TestProviderRequiresExplicitDatasetRoot(t *testing.T) {
	if _, err := newWithRunner(Config{}, nil); err == nil {
		t.Fatal("expected empty TrueNAS root to be rejected")
	}
}

func TestProviderRejectsRelativeDatasetRoot(t *testing.T) {
	if _, err := newWithRunner(Config{Root: "runnerhub"}, nil); err == nil {
		t.Fatal("expected relative TrueNAS root to be rejected")
	}
}

func TestJITBindMountFileIsReadableByNonRootRunner(t *testing.T) {
	root := t.TempDir()
	p, err := newWithRunner(Config{Root: root, AllowedImages: []string{"img"}}, testRunner{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.Create(context.Background(), provider.WorkerSpec{
		WorkerID:   "worker-1",
		PoolID:     "pool-1",
		RunnerName: "runner-1",
		JITConfig:  "secret",
		Image:      "img",
		Isolation:  core.IsolationContainerTrusted,
	}); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(root + "/workers/rh-worker-1/jitconfig")
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != 0o400 && got != 0o444 {
		t.Fatalf("jitconfig mode=%o, want normalized 0400 or non-root fallback 0444", got)
	}
}

type captureRunner struct{ calls [][]string }

func (r *captureRunner) Run(_ context.Context, name string, args ...string) (string, error) {
	r.calls = append(r.calls, append([]string{name}, args...))
	return "ok", nil
}

func TestTrustedCustomAppEnforcesCpuMemoryAndTmpfsLimits(t *testing.T) {
	root := t.TempDir()
	runner := &captureRunner{}
	p, err := newWithRunner(Config{Root: root, AllowedImages: []string{"img"}}, runner)
	if err != nil {
		t.Fatal(err)
	}
	_, err = p.Create(context.Background(), provider.WorkerSpec{
		WorkerID: "worker-1", PoolID: "pool-1", RunnerName: "runner-1",
		JITConfig: "secret", Image: "img", Isolation: core.IsolationContainerTrusted,
		Resources: core.Resources{CPUMillis: 2500, MemoryBytes: 8 << 30, DiskBytes: 20 << 30},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(runner.calls) == 0 {
		t.Fatal("no midclt call captured")
	}
	joined := strings.Join(runner.calls[0], " ")
	for _, want := range []string{
		`"cpus":"2.500"`,
		`"mem_limit":"8589934592"`,
		`"no-new-privileges:true"`,
		`/home/runner/_work:rw,exec,nosuid,nodev,size=21474836480`,
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("custom app payload missing %q: %s", want, joined)
		}
	}
}

type replayRunner string

func (r replayRunner) Run(_ context.Context, _ string, args ...string) (string, error) {
	if args[1] == "app.get_instance" {
		if r == "missing" {
			return "", errors.New("not found")
		}
		return `{"state":"` + string(r) + `"}`, nil
	}
	return "", errors.New("create failed")
}

func TestCreateRecoveryRequiresLiveApp(t *testing.T) {
	for _, state := range []string{"missing", "CRASHED", "STOPPED", "UNKNOWN", "RUNNING", "DEPLOYING"} {
		t.Run(state, func(t *testing.T) {
			root := t.TempDir()
			p, err := newWithRunner(Config{Root: root, AllowedImages: []string{"img"}}, replayRunner(state))
			if err != nil {
				t.Fatal(err)
			}
			h, err := p.Create(t.Context(), provider.WorkerSpec{WorkerID: "worker", PoolID: "pool", RunnerName: "runner", Image: "img", JITConfig: "secret", Isolation: core.IsolationContainerTrusted})
			live := state == "RUNNING" || state == "DEPLOYING"
			if !live && (err == nil || err.Error() != "create failed") {
				t.Fatalf("expected create failure, got %v", err)
			}
			if (err == nil) != live || (state != "missing" && h.ProviderID != "rh-worker") {
				t.Fatalf("handle=%+v error=%v", h, err)
			}
			if _, err := os.Stat(root + "/workers/rh-worker"); !live && !os.IsNotExist(err) {
				t.Fatalf("failed create left data: %v", err)
			}
		})
	}
}

func TestCleanupValidatesAppBeforeMidclt(t *testing.T) {
	r := &captureRunner{}
	root := t.TempDir()
	p, err := newWithRunner(Config{Root: root}, r)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"", "..", "other", "rh-", "rh-A", "rh--a", "rh-a-", "rh-../../x", "rh-" + strings.Repeat("a", 38)} {
		h := provider.WorkerHandle{ProviderID: id}
		if p.Stop(t.Context(), h) == nil || p.Delete(t.Context(), h) == nil {
			t.Fatalf("accepted %q", id)
		}
	}
	if len(r.calls) != 0 {
		t.Fatal(r.calls)
	}
	id := appName("A--" + strings.Repeat("b", 50))
	outside := t.TempDir()
	if err := os.Mkdir(outside+"/"+id, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, root+"/workers"); err != nil {
		t.Skip(err)
	}
	if err := p.Delete(t.Context(), provider.WorkerHandle{ProviderID: id}); err == nil {
		t.Fatal("escaped dataset")
	}
	if _, err := os.Stat(outside + "/" + id); err != nil {
		t.Fatal(err)
	}
	if len(r.calls) != 1 {
		t.Fatal("valid historical name rejected")
	}
}

func TestCreateReplacesRetiredRunnerImage(t *testing.T) {
	const retired = "ghcr.io/actions/actions-runner:2.337.0@sha256:e5496277be5d09bc968b3d64911b74e219ac4a3f2edce956a3ecf9271bea1ef4"
	runner := &captureRunner{}
	p, err := newWithRunner(Config{Root: t.TempDir(), AllowedImages: []string{retired}}, runner)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.Create(context.Background(), provider.WorkerSpec{
		WorkerID: "worker-1", PoolID: "pool-1", RunnerName: "runner-1",
		JITConfig: "secret", Image: retired, Isolation: core.IsolationContainerTrusted,
	}); err != nil {
		t.Fatal(err)
	}
	got := strings.Join(runner.calls[0], " ")
	if !strings.Contains(got, images.DefaultRunnerImage) || strings.Contains(got, retired) {
		t.Fatalf("retired image was used: %s", got)
	}
}
