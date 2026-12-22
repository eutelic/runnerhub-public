package firecracker

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/provider"
)

func TestDeleteCancelledEscalatesAndWaitsForExit(t *testing.T) {
	p, _ := newTestProvider(t, "#!/bin/sh\ntrap '' TERM\n: > \"$3.ready\"\nexec sleep 60\n")
	h, err := p.Create(t.Context(), provider.WorkerSpec{WorkerID: "stubborn", RunnerName: "vm", JITConfig: "dummy", Isolation: core.IsolationMicroVM})
	if err != nil {
		t.Fatal(err)
	}
	active, _ := p.activeRuns.Load(h.ProviderID)
	run := active.(*vmRun)
	t.Cleanup(func() { _ = run.proc.Kill(); <-run.done })
	dir := filepath.Join(p.cfg.StateDir, h.ProviderID)
	deadline := time.Now().Add(3 * time.Second)
	for {
		if _, err := os.Stat(filepath.Join(dir, "vm.json.ready")); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("fake VM did not install TERM handler")
		}
		time.Sleep(10 * time.Millisecond)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := p.Delete(ctx, h); err != nil {
		t.Fatal(err)
	}
	select {
	case <-run.done:
		if run.persistErr != nil || run.exitCode != -1 {
			t.Fatalf("exit status %d, persist error %v", run.exitCode, run.persistErr)
		}
	default:
		t.Fatal("Delete returned before Wait and persistence finished")
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("unexpected state after deletion: %v", err)
	}
}

func TestDeleteRetainsTapAndStateUntilWaiterFinishes(t *testing.T) {
	p, _ := newTestProvider(t, "#!/bin/sh\nexit 0\n")
	h := provider.WorkerHandle{ProviderID: "pending"}
	dir := filepath.Join(p.cfg.StateDir, h.ProviderID)
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(p.cfg.StateDir, "deleted-tap")
	p.cfg.IPBinary = writeFakeBinary(t, t.TempDir(), "ip", "#!/bin/sh\n: > '"+marker+"'\n")
	child := exec.Command("true")
	if err := child.Run(); err != nil {
		t.Fatal(err)
	}
	synctest.Test(t, func(t *testing.T) {
		// Simulate a reaped VM blocked in exit-code persistence.
		run := &vmRun{proc: child.Process, done: make(chan struct{})}
		p.activeRuns.Store(h.ProviderID, run)
		if err := p.Delete(t.Context(), h); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Delete: %v", err)
		}
		if _, err := os.Stat(dir); err != nil {
			t.Fatalf("lost state: %v", err)
		}
		if _, err := os.Stat(marker); !os.IsNotExist(err) {
			t.Fatal("tap torn down before completion")
		}
		if _, ok := p.activeRuns.Load(h.ProviderID); !ok {
			t.Fatal("waiter lost")
		}
		close(run.done)
		if err := p.Delete(t.Context(), h); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(marker); err != nil {
			t.Fatalf("missing tap teardown: %v", err)
		}
	})
}

func TestRecoveredVMStopWaitsForExit(t *testing.T) {
	p, _ := newTestProvider(t, "#!/bin/sh\nwhile :; do sleep 0.05; done\n")
	h, err := p.Create(t.Context(), provider.WorkerSpec{WorkerID: "recovered", RunnerName: "vm", JITConfig: "dummy", Isolation: core.IsolationMicroVM})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = p.Delete(context.Background(), h) })
	restarted, err := New(p.cfg)
	if err != nil {
		t.Fatal(err)
	}
	waitForState(t, restarted, h, core.WorkerReady)
	if err := restarted.Stop(t.Context(), h); err != nil {
		t.Fatal(err)
	}
	if state, err := restarted.Inspect(t.Context(), h); err != nil || state.State == core.WorkerReady {
		t.Fatalf("after stop: %+v, %v", state, err)
	}
}
