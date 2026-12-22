package process_test

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/provider"
	"github.com/eutelic/runnerhub/internal/providers/firecracker"
	"github.com/eutelic/runnerhub/internal/providers/process"
	"github.com/eutelic/runnerhub/internal/providers/process/pidfile"
)

// Both providers recover from disk after restart. Simulate PID reuse with
// a real, unrelated process and change only one part of its saved identity.
func TestRecoveredWorkerRejectsUnverifiedPID(t *testing.T) {
	root := t.TempDir()
	native, err := process.New(process.Config{RunnerDir: t.TempDir(), StateDir: root})
	if err != nil {
		t.Fatal(err)
	}
	vm, err := firecracker.New(firecracker.Config{KernelImage: "unused", RootFS: "unused", Bridge: "unused", IPBinary: "true", StateDir: root})
	if err != nil {
		t.Fatal(err)
	}
	child := exec.Command("sleep", "60")
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { _ = child.Wait(); close(done) }()
	t.Cleanup(func() { _ = child.Process.Kill(); <-done })

	for name, p := range map[string]provider.Provider{"native": native, "vm": vm} {
		for _, field := range []string{"legacy", "start", "command"} {
			t.Run(name+"-"+field, func(t *testing.T) {
				h := provider.WorkerHandle{ProviderID: name + "-" + field}
				dir := filepath.Join(root, h.ProviderID)
				if err := os.Mkdir(dir, 0700); err != nil {
					t.Fatal(err)
				}
				if err := pidfile.Write(dir, child.Process); err != nil {
					t.Fatal(err)
				}
				if state, err := p.Inspect(t.Context(), h); err != nil || state.State != core.WorkerReady {
					t.Fatalf("matching identity: %+v, %v", state, err)
				}
				path := filepath.Join(dir, "pid")
				data, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				if field == "legacy" {
					data = []byte(strconv.Itoa(child.Process.Pid))
				} else {
					var id map[string]any
					if err := json.Unmarshal(data, &id); err != nil {
						t.Fatal(err)
					}
					id[field] = "stale"
					data, err = json.Marshal(id)
					if err != nil {
						t.Fatal(err)
					}
				}
				if err := os.WriteFile(path, data, 0600); err != nil {
					t.Fatal(err)
				}
				if state, err := p.Inspect(t.Context(), h); err != nil || state.State != core.WorkerFailed {
					t.Fatalf("unverified identity: %+v, %v", state, err)
				}
				if err := p.Stop(t.Context(), h); err != nil {
					t.Fatal(err)
				}
				if err := p.Delete(t.Context(), h); err != nil {
					t.Fatal(err)
				}
				if _, err := os.Stat(dir); !os.IsNotExist(err) {
					t.Fatalf("cleanup left state: %v", err)
				}
				select {
				case <-done:
					t.Fatal("unrelated process killed")
				case <-time.After(25 * time.Millisecond):
				}
			})
		}
	}
}

// An agent upgraded while a worker started by the previous version is still
// running finds only a decimal PID. Such a worker must be recovered and
// stopped, not declared lost and have its state removed from under it.
func TestLegacyDecimalPidfileRecoversLiveWorker(t *testing.T) {
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash required to set argv[0]")
	}
	root := t.TempDir()
	native, err := process.New(process.Config{RunnerDir: t.TempDir(), StateDir: root})
	if err != nil {
		t.Fatal(err)
	}
	vm, err := firecracker.New(firecracker.Config{KernelImage: "unused", RootFS: "unused", Bridge: "unused", IPBinary: "true", StateDir: root})
	if err != nil {
		t.Fatal(err)
	}
	cases := map[string]struct {
		p     provider.Provider
		token string // appears in the command line, as the old launcher's did
	}{
		"native": {native, filepath.Join("native-legacy", "runner", "run.sh")},
		"vm":     {vm, filepath.Join("vm-legacy", "vm.json")},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			id := name + "-legacy"
			dir := filepath.Join(root, id)
			if err := os.Mkdir(dir, 0700); err != nil {
				t.Fatal(err)
			}
			child := exec.Command(bash, "-c", `exec -a "$0" sleep 60`, filepath.Join(root, tc.token))
			if err := child.Start(); err != nil {
				t.Fatal(err)
			}
			done := make(chan struct{})
			go func() { _ = child.Wait(); close(done) }()
			t.Cleanup(func() { _ = child.Process.Kill(); <-done })
			// Wait for bash to exec so argv[0] carries the worker path.
			deadline := time.Now().Add(5 * time.Second)
			for {
				cmd, _ := os.ReadFile("/proc/" + strconv.Itoa(child.Process.Pid) + "/cmdline")
				if len(cmd) > 0 && string(cmd[:len(filepath.Join(root, tc.token))]) == filepath.Join(root, tc.token) {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("child never exec'd")
				}
				time.Sleep(time.Millisecond)
			}
			if err := os.WriteFile(filepath.Join(dir, "pid"), []byte(strconv.Itoa(child.Process.Pid)), 0600); err != nil {
				t.Fatal(err)
			}
			h := provider.WorkerHandle{ProviderID: id}
			if state, err := tc.p.Inspect(t.Context(), h); err != nil || state.State != core.WorkerReady {
				t.Fatalf("legacy live worker: %+v, %v", state, err)
			}
			if err := tc.p.Delete(t.Context(), h); err != nil {
				t.Fatal(err)
			}
			select {
			case <-done:
			case <-time.After(10 * time.Second):
				t.Fatal("legacy worker orphaned: Delete removed state without stopping it")
			}
			if _, err := os.Stat(dir); !os.IsNotExist(err) {
				t.Fatalf("cleanup left state: %v", err)
			}
		})
	}
}
