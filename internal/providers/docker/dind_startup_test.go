package docker

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/provider"
)

type startupTestContainer struct {
	id      string
	labels  []string
	running bool
}

type startupTestDocker struct {
	t          *testing.T
	containers map[string]startupTestContainer
	onStart    func(string) error
	onCreate   func(string, startupTestContainer) error
	removeErr  error
	removed    []string
}

func (d *startupTestDocker) Run(ctx context.Context, _ string, args ...string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	switch args[0] {
	case "image", "pull":
		return "", nil
	case "version":
		return "28.0.0", nil
	case "info":
		return "1|cgroupfs", nil
	case "network":
		if args[1] == "ls" {
			return "", nil
		}
	case "run":
		return "1001:1001:123", nil
	case "create":
		name := args[slices.Index(args, "--name")+1]
		if _, exists := d.containers[name]; exists {
			return "", errors.New("name already in use")
		}
		c := startupTestContainer{id: strings.Repeat("a", 64)}
		if strings.HasSuffix(name, "-dind") {
			c.id = strings.Repeat("b", 64)
		}
		for i, arg := range args {
			if arg == "--label" {
				c.labels = append(c.labels, args[i+1])
			}
		}
		if d.onCreate != nil {
			if err := d.onCreate(name, c); err != nil {
				return "", err
			}
		}
		d.containers[name] = c
		return c.id, nil
	case "start":
		for name, c := range d.containers {
			if c.id == args[1] {
				c.running = true
				d.containers[name] = c
				return "", d.onStart(name)
			}
		}
	case "ps":
		if _, ok := ctx.Deadline(); !ok {
			d.t.Fatal("DinD cleanup must have a deadline")
		}
		var ids []string
		for _, c := range d.containers {
			matches := true
			for i, arg := range args {
				if arg == "--filter" && !slices.Contains(c.labels, strings.TrimPrefix(args[i+1], "label=")) {
					matches = false
				}
			}
			if matches {
				ids = append(ids, c.id)
			}
		}
		return strings.Join(ids, "\n"), nil
	case "rm":
		if _, ok := ctx.Deadline(); !ok {
			d.t.Fatal("DinD removal must have a deadline")
		}
		if d.removeErr != nil {
			return "", d.removeErr
		}
		for name, c := range d.containers {
			if c.id == args[len(args)-1] {
				delete(d.containers, name)
				d.removed = append(d.removed, c.id)
				return "", nil
			}
		}
	}
	d.t.Fatalf("unexpected Docker call: %v", args)
	return "", nil
}

var startupTestSpec = provider.WorkerSpec{
	WorkerID: "w1", PoolID: "p1", RunnerName: "r1", Image: "img", JITConfig: "jit",
	Isolation: core.IsolationContainerDinD,
}

func TestCanceledDinDStartupRollsBackRunnerAndSidecar(t *testing.T) {
	for _, target := range []string{"runnerhub-w1", "runnerhub-w1-dind"} {
		t.Run(target, func(t *testing.T) {
			cfg := Config{StateDir: t.TempDir(), AllowedImages: []string{"img"}, AllowPrivilegedWorkers: true}
			d := &startupTestDocker{t: t, containers: make(map[string]startupTestContainer)}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			d.onStart = func(name string) error {
				if name == target {
					cancel()
					// Docker may report success even as the request is canceled.
					if strings.HasSuffix(name, "-dind") {
						return nil
					}
					return ctx.Err()
				}
				return nil
			}

			p, err := newWithRunner(cfg, d)
			if err != nil {
				t.Fatal(err)
			}
			h, err := p.Create(ctx, startupTestSpec)
			if !errors.Is(err, context.Canceled) || h.ProviderID != "" {
				t.Fatalf("Create returned (%+v, %v), want canceled with complete rollback", h, err)
			}
			want := []string{strings.Repeat("a", 64)}
			if strings.HasSuffix(target, "-dind") {
				want = append([]string{strings.Repeat("b", 64)}, want...)
			}
			if len(d.containers) != 0 || !slices.Equal(d.removed, want) {
				t.Fatalf("containers = %v, removed = %v, want %v removed", d.containers, d.removed, want)
			}
			assertDinDStartupClean(t, cfg)
		})
	}
}

func TestCapabilitiesSkipsBusyDinDStartupJournal(t *testing.T) {
	cfg := Config{StateDir: t.TempDir(), AllowedImages: []string{"img"}, AllowPrivilegedWorkers: true}
	p, err := newWithRunner(cfg, &startupTestDocker{t: t})
	if err != nil {
		t.Fatal(err)
	}
	// Create holds this lock across pulls, probes and runner startup.
	dir, err := p.openDinDStartup(t.Context(), true)
	if err != nil {
		t.Fatal(err)
	}
	defer dir.Close()

	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	start := time.Now()
	caps, err := p.Capabilities(ctx)
	if err != nil || !caps.Features["dockerInDocker"] {
		t.Fatalf("capabilities with busy journal: %+v, %v", caps, err)
	}
	if elapsed := time.Since(start); elapsed >= time.Second {
		t.Fatalf("capabilities waited %s on the DinD startup lock", elapsed)
	}
}

func TestDinDStartupRecoveryAfterRestart(t *testing.T) {
	for _, crash := range []bool{false, true} {
		t.Run(fmt.Sprintf("crash=%t", crash), func(t *testing.T) {
			cfg := Config{StateDir: t.TempDir(), AllowedImages: []string{"img"}, AllowPrivilegedWorkers: true}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			d := &startupTestDocker{t: t, containers: make(map[string]startupTestContainer)}
			d.onStart = func(name string) error {
				if name == "runnerhub-w1-dind" {
					if crash {
						panic("simulated process exit after Docker start")
					}
					cancel()
					return ctx.Err()
				}
				return nil
			}
			d.removeErr = errors.New("daemon temporarily refuses removal")
			p, err := newWithRunner(cfg, d)
			if err != nil {
				t.Fatal(err)
			}
			var h provider.WorkerHandle
			if crash {
				func() {
					defer func() {
						if got := recover(); got != "simulated process exit after Docker start" {
							t.Fatalf("startup did not reach crash point: %v", got)
						}
					}()
					_, _ = p.Create(ctx, startupTestSpec)
				}()
			} else {
				h, err = p.Create(ctx, startupTestSpec)
				if !errors.Is(err, context.Canceled) || !strings.HasPrefix(h.ProviderID, dindCleanupPrefix) {
					t.Fatalf("Create returned (%+v, %v), want durable cleanup handle", h, err)
				}
			}

			if _, err := os.Stat(filepath.Join(cfg.StateDir, dindStartupDir, "w1.json")); err != nil {
				t.Fatalf("startup record missing: %v", err)
			}
			// The runner was renamed and an unrelated container reused its name.
			d.containers["renamed-runner"] = d.containers["runnerhub-w1"]
			foreign := startupTestContainer{id: strings.Repeat("f", 64), running: true,
				labels: []string{"io.runnerhub.worker=w1", "io.runnerhub.role=runner"}}
			d.containers["runnerhub-w1"] = foreign
			d.removeErr = nil

			restarted, err := newWithRunner(cfg, d)
			if err != nil {
				t.Fatal(err)
			}
			if crash {
				if _, err := restarted.Capabilities(t.Context()); err != nil {
					t.Fatal(err)
				}
			} else if err := restarted.Delete(t.Context(), h); err != nil {
				t.Fatal(err)
			}
			want := []string{strings.Repeat("b", 64), strings.Repeat("a", 64)}
			if !slices.Equal(d.removed, want) || len(d.containers) != 1 || d.containers["runnerhub-w1"].id != foreign.id {
				t.Fatalf("removed %v, remaining %v", d.removed, d.containers)
			}
			assertDinDStartupClean(t, cfg)
			if h.ProviderID != "" {
				if err := restarted.Delete(t.Context(), h); err != nil {
					t.Fatalf("repeated cleanup: %v", err)
				}
			}
		})
	}
}

func TestDinDLateCreateRecoveryAndReplay(t *testing.T) {
	for _, failure := range []string{"cancel", "timeout", "crash"} {
		t.Run(failure, func(t *testing.T) {
			cfg := Config{StateDir: t.TempDir(), AllowedImages: []string{"img"}, AllowPrivilegedWorkers: true}
			name := workerContainerName(startupTestSpec.WorkerID)
			foreign := startupTestContainer{id: strings.Repeat("f", 64), running: true,
				labels: []string{"io.runnerhub.worker=w1", "io.runnerhub.role=runner"}}
			d := &startupTestDocker{t: t, containers: map[string]startupTestContainer{"foreign": foreign}}
			d.onStart = func(string) error { return nil }
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var late startupTestContainer
			d.onCreate = func(_ string, c startupTestContainer) error {
				late = c
				switch failure {
				case "crash":
					panic("process exited during Docker create")
				case "cancel":
					cancel()
					return context.Canceled
				default:
					return context.DeadlineExceeded
				}
			}
			p, err := newWithRunner(cfg, d)
			if err != nil {
				t.Fatal(err)
			}
			func() {
				if failure == "crash" {
					defer func() {
						if recover() != "process exited during Docker create" {
							t.Fatal("did not reach the create crash point")
						}
					}()
				}
				handle, err := p.Create(ctx, startupTestSpec)
				want := context.Canceled
				if failure == "timeout" {
					want = context.DeadlineExceeded
				}
				if !errors.Is(err, want) || handle.ProviderID != "" {
					t.Fatalf("Create returned (%+v, %v), want %v", handle, err, want)
				}
			}()
			restarted, err := newWithRunner(cfg, d)
			if err != nil {
				t.Fatal(err)
			}
			// Recover while the daemon still has no container to list.
			if _, err := restarted.Capabilities(t.Context()); err != nil {
				t.Fatal(err)
			}
			assertDinDStartupClean(t, cfg)
			if len(d.removed) != 0 || late.id == "" {
				t.Fatalf("early recovery removed %v, delayed create = %+v", d.removed, late)
			}
			// The daemon finishes after the empty scan and takes the exact
			// name replay needs. Exercise both periodic recovery and replay recovery.
			d.containers[name] = late
			if failure == "crash" {
				if _, err := restarted.Capabilities(t.Context()); err != nil {
					t.Fatal(err)
				}
			}
			d.onCreate = nil
			handle, err := restarted.Create(t.Context(), startupTestSpec)
			if err != nil || handle.ProviderID == "" {
				t.Fatalf("replay returned (%+v, %v)", handle, err)
			}
			if !slices.Equal(d.removed, []string{late.id}) || d.containers["foreign"].id != foreign.id ||
				!d.containers[name].running || !d.containers[name+"-dind"].running {
				t.Fatalf("removed %v, remaining %v", d.removed, d.containers)
			}
			files, err := os.ReadDir(filepath.Join(cfg.StateDir, dindStartupDir))
			if err != nil || len(files) != 0 {
				t.Fatalf("recovery records remain: %v, %v", files, err)
			}
		})
	}
}

func TestDinDStartFailureRetainsCleanupForRestart(t *testing.T) {
	cfg := Config{StateDir: t.TempDir(), AllowedImages: []string{"img"}, AllowPrivilegedWorkers: true}
	d := &startupTestDocker{t: t, containers: make(map[string]startupTestContainer)}
	d.onStart = func(name string) error {
		if name == "runnerhub-w1-dind" {
			return errors.New("Docker start failed")
		}
		return nil
	}
	d.removeErr = errors.New("Docker removal unavailable")
	p, err := newWithRunner(cfg, d)
	if err != nil {
		t.Fatal(err)
	}
	handle, err := p.Create(t.Context(), startupTestSpec)
	if err == nil || !strings.HasPrefix(handle.ProviderID, dindCleanupPrefix) {
		t.Fatalf("Create returned (%+v, %v), want durable cleanup handle", handle, err)
	}
	if len(d.containers) == 0 {
		t.Fatal("failed cleanup unexpectedly removed all containers")
	}
	if _, err := os.Stat(filepath.Join(cfg.StateDir, dindStartupDir, "w1.json")); err != nil {
		t.Fatalf("durable startup marker missing: %v", err)
	}

	d.removeErr = nil
	restarted, err := newWithRunner(cfg, d)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := restarted.Capabilities(t.Context()); err != nil {
		t.Fatal(err)
	}
	if len(d.containers) != 0 {
		t.Fatalf("restart left orphan containers: %v", d.containers)
	}
	assertDinDStartupClean(t, cfg)
}

func assertDinDStartupClean(t *testing.T, cfg Config) {
	t.Helper()
	for _, path := range []string{
		filepath.Join(cfg.StateDir, dindStartupDir, "w1.json"),
		filepath.Join(cfg.StateDir, "workers", "w1"),
	} {
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("state remains at %s: %v", path, err)
		}
	}
}

func TestDinDLateCreateWinsNameAfterReplayPreflight(t *testing.T) {
	for _, suffix := range []string{"", "-dind"} {
		name := workerContainerName(startupTestSpec.WorkerID) + suffix
		t.Run(name, func(t *testing.T) {
			cfg := Config{StateDir: t.TempDir(), AllowedImages: []string{"img"}, AllowPrivilegedWorkers: true}
			d := &startupTestDocker{t: t, containers: make(map[string]startupTestContainer)}
			d.onStart = func(string) error { return nil }
			var late startupTestContainer
			conflict := errors.New("name already in use")
			d.onCreate = func(candidate string, c startupTestContainer) error {
				if candidate != name {
					return nil
				}
				if late.id == "" {
					late = c
					late.id = strings.Repeat("c", 64)
					return context.DeadlineExceeded
				}
				// The old request wins the daemon's name reservation only
				// after replay has passed its empty recovery scan.
				d.containers[name] = late
				return conflict
			}
			p, err := newWithRunner(cfg, d)
			if err != nil {
				t.Fatal(err)
			}
			if h, err := p.Create(t.Context(), startupTestSpec); !errors.Is(err, context.DeadlineExceeded) || h.ProviderID != "" {
				t.Fatalf("first create = %+v, %v", h, err)
			}
			restarted, err := newWithRunner(cfg, d)
			if err != nil {
				t.Fatal(err)
			}
			if h, err := restarted.Create(t.Context(), startupTestSpec); !errors.Is(err, conflict) || h.ProviderID != "" {
				t.Fatalf("conflicting replay = %+v, %v", h, err)
			}
			if len(d.containers) != 1 || d.containers[name].id != late.id || d.containers[name].running {
				t.Fatalf("replay started or adopted the delayed container: %+v", d.containers)
			}
			// Even with a new occupant at the original name, recovery must
			// follow the old attempt's labels and remove only its full ID.
			d.containers["renamed"] = late
			replacement := startupTestContainer{id: strings.Repeat("d", 64), running: true}
			for _, label := range late.labels {
				if !strings.HasPrefix(label, dindStartupLabel+"=") {
					replacement.labels = append(replacement.labels, label)
				}
			}
			d.containers[name] = replacement
			d.removed = nil
			if _, err := restarted.Capabilities(t.Context()); err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(d.removed, []string{late.id}) || len(d.containers) != 1 || d.containers[name].id != replacement.id {
				t.Fatalf("removed %v, remaining %v", d.removed, d.containers)
			}
			for _, label := range late.labels {
				if token, ok := strings.CutPrefix(label, dindStartupLabel+"="); ok {
					matches, err := filepath.Glob(filepath.Join(cfg.StateDir, dindStartupDir, token+"-*.create"))
					if err != nil || len(matches) != 0 {
						t.Fatalf("late intent still present: %v, %v", matches, err)
					}
				}
			}
		})
	}
}
