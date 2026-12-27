package firecracker

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/provider"
)

func writeFakeBinary(t *testing.T, dir, name, script string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	return p
}

func newTestProvider(t *testing.T, fcScript string) (*Provider, string) {
	t.Helper()
	binDir := t.TempDir()
	stateDir := t.TempDir()
	kernel := filepath.Join(binDir, "vmlinux")
	rootfs := filepath.Join(binDir, "rootfs.ext4")
	if err := os.WriteFile(kernel, []byte("kernel"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(rootfs, []byte("rootfs"), 0600); err != nil {
		t.Fatal(err)
	}
	fcBin := writeFakeBinary(t, binDir, "firecracker", fcScript)
	ipBin := writeFakeBinary(t, binDir, "ip", "#!/bin/sh\nexit 0\n")
	mkfsBin := writeFakeBinary(t, binDir, "mkfs.ext4", "#!/bin/sh\nexit 0\n")

	p, err := New(Config{
		Binary:      fcBin,
		IPBinary:    ipBin,
		MkfsBinary:  mkfsBin,
		KernelImage: kernel,
		RootFS:      rootfs,
		StateDir:    stateDir,
		HostID:      "test-host",
		Bridge:      "br0",
	})
	if err != nil {
		t.Fatal(err)
	}
	return p, fcBin
}

func waitForState(t *testing.T, p *Provider, h provider.WorkerHandle, want core.WorkerState) provider.WorkerState {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		got, err := p.Inspect(context.Background(), h)
		if err != nil {
			t.Fatal(err)
		}
		if got.State == want {
			return got
		}
		time.Sleep(20 * time.Millisecond)
	}
	got, _ := p.Inspect(context.Background(), h)
	t.Fatalf("timed out waiting for state %s; last state: %+v", want, got)
	return provider.WorkerState{}
}

func TestMicroVMCompletionIsReapedAndInspectable(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("firecracker tests require linux")
	}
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
			p, _ := newTestProvider(t, tc.script)
			h, err := p.Create(context.Background(), provider.WorkerSpec{
				WorkerID:   "vm-" + tc.name,
				PoolID:     "test",
				RunnerName: "runner-" + tc.name,
				JITConfig:  "dummy-jit-config",
				Isolation:  core.IsolationMicroVM,
			})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = p.Delete(context.Background(), h) })

			got := waitForState(t, p, h, tc.state)
			if got.ExitCode == nil || *got.ExitCode != tc.exit {
				t.Fatalf("exit code got %+v, wanted %d", got.ExitCode, tc.exit)
			}
			if tc.detail != "" && got.SafeDetail != tc.detail {
				t.Fatalf("detail=%q, want %q", got.SafeDetail, tc.detail)
			}
		})
	}
}

func TestMicroVMProcessSurvivesCreateContextCancel(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("firecracker tests require linux")
	}
	p, _ := newTestProvider(t, "#!/bin/sh\nsleep 0.15\nexit 0\n")
	ctx, cancel := context.WithCancel(context.Background())
	h, err := p.Create(ctx, provider.WorkerSpec{
		WorkerID:   "vm-ctx",
		PoolID:     "test",
		RunnerName: "runner-ctx",
		JITConfig:  "dummy-jit-config",
		Isolation:  core.IsolationMicroVM,
	})
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	cancel()
	t.Cleanup(func() { _ = p.Delete(context.Background(), h) })

	got := waitForState(t, p, h, core.WorkerCompleted)
	if got.ExitCode == nil || *got.ExitCode != 0 {
		t.Fatalf("expected clean exit 0 after Create ctx cancel, got %+v", got)
	}
}

func TestMicroVMRetryClearsStaleExitCode(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("firecracker tests require linux")
	}
	p, fcBin := newTestProvider(t, "#!/bin/sh\nexit 12\n")
	spec := provider.WorkerSpec{
		WorkerID:   "vm-retry",
		PoolID:     "test",
		RunnerName: "runner-retry",
		JITConfig:  "dummy-jit-config",
		Isolation:  core.IsolationMicroVM,
	}
	h, err := p.Create(context.Background(), spec)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = p.Delete(context.Background(), h) })

	got := waitForState(t, p, h, core.WorkerFailed)
	if got.ExitCode == nil || *got.ExitCode != 12 {
		t.Fatalf("expected exit code 12, got %+v", got.ExitCode)
	}

	if err := os.WriteFile(fcBin, []byte("#!/bin/sh\nexit 0\n"), 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := p.Create(context.Background(), spec); err != nil {
		t.Fatal(err)
	}
	got = waitForState(t, p, h, core.WorkerCompleted)
	if got.ExitCode == nil || *got.ExitCode != 0 {
		t.Fatalf("expected exit code 0 on retry, got %+v", got.ExitCode)
	}
}
