package docker

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/images"
)

func TestWorkerImagePull(t *testing.T) {
	for _, tc := range []struct {
		name, policy, failure    string
		cached, recover, wantRun bool
		wantPulls                int
	}{
		{"cold timeout", "always", "context deadline exceeded", false, true, true, 2},
		{"registry offline", "always", "dial tcp: connection refused", true, false, true, 1},
		{"cached and hung", "always", "hang", true, false, true, 1},
		{"broken DNS", "always", "lookup ghcr.io on 127.0.0.53:53: server misbehaving", true, false, true, 1},
		{"rate limit", "always", "toomanyrequests: rate exceeded", true, false, true, 1},
		{"HTTP 429", "always", "unexpected status: 429 Too Many Requests", true, false, true, 1},
		{"denial with network detail", "always", "unauthorized: upstream connection refused", true, false, false, 1},
		{"unavailable", "always", "503 Service Unavailable", false, false, false, 2},
		{"access denied", "always", "unauthorized: authentication required", true, false, false, 1},
		{"bad certificate", "always", "x509: certificate signed by unknown authority", true, false, false, 1},
		{"full disk", "always", "no space left on device", true, false, false, 1},
		{"local only", "never", "", true, false, true, 0},
		{"cached", "missing", "", true, false, true, 0},
		{"cold", "missing", "", false, false, true, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				dir := t.TempDir()
				start := time.Now()
				pulls, runs := 0, 0
				run := cleanupRunner(func(ctx context.Context, a ...string) (string, error) {
					if slices.Contains(a, "jit") || !slices.Contains(a, images.DefaultRunnerImage) {
						t.Fatalf("unexpected image or credential in arguments: %v", a)
					}
					switch a[0] {
					case "pull":
						pulls++
						if _, err := os.Stat(filepath.Join(dir, "workers", "w1", "jitconfig")); !os.IsNotExist(err) {
							t.Fatal("JIT secret already on disk at pull time")
						}
						if deadline, ok := ctx.Deadline(); !ok || !tc.cached && time.Until(deadline) < time.Minute || time.Until(deadline) >= 10*time.Minute {
							t.Errorf("image pull deadline %v", deadline)
						}
						if tc.failure == "hang" {
							<-ctx.Done()
							if time.Since(start) > 30*time.Second {
								t.Error("a cached image waited for a full download")
							}
							return "", ctx.Err()
						}
						if tc.failure != "" && (!tc.recover || pulls == 1) {
							return "", errors.New(tc.failure)
						}
					case "image":
						if tc.policy == "never" || a[1] != "inspect" {
							t.Fatalf("unexpected %v", a)
						}
						if !tc.cached {
							return "", errors.New("No such image")
						}
						return "sha256:" + strings.Repeat("a", 64), nil
					case "run":
						runs++
						if !strings.Contains(strings.Join(a, " "), "--pull never") {
							t.Errorf("worker can pull again: %v", a)
						}
						return strings.Repeat("a", 64), nil
					default:
						t.Fatalf("unexpected %v", a)
					}
					return "", nil
				})
				p, err := newWithRunner(Config{StateDir: dir, PullPolicy: tc.policy}, run)
				if err != nil {
					t.Fatal(err)
				}
				_, err = p.Create(t.Context(), egressSpec(core.IsolationContainerTrusted, ""))
				if (err == nil) != tc.wantRun || (runs == 1) != tc.wantRun || pulls != tc.wantPulls {
					t.Fatalf("pulls=%d runs=%d err=%v", pulls, runs, err)
				}
				if err != nil && !strings.Contains(err.Error(), "image pull") {
					t.Errorf("no stage in %v", err)
				}
			})
		})
	}
}

func TestWorkersShareSlowPull(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var pulls, runs atomic.Int32
		run := cleanupRunner(func(ctx context.Context, a ...string) (string, error) {
			switch a[0] {
			case "pull":
				pulls.Add(1)
				select {
				case <-time.After(70 * time.Second):
					return "", nil
				case <-ctx.Done():
					return "", ctx.Err()
				}
			case "run":
				runs.Add(1)
				return strings.Repeat("b", 64), nil
			}
			return "", errors.New("unexpected command")
		})
		p, err := newWithRunner(Config{StateDir: t.TempDir()}, run)
		if err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 3)
		for _, id := range []string{"one", "two", "three"} {
			go func() {
				ctx := t.Context()
				if id == "two" {
					var cancel context.CancelFunc
					ctx, cancel = context.WithTimeout(ctx, time.Second)
					defer cancel()
				}
				spec := egressSpec(core.IsolationContainerTrusted, "")
				spec.WorkerID = id
				_, err := p.Create(ctx, spec)
				done <- err
			}()
			synctest.Wait()
		}
		if err := <-done; !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("canceled waiter: %v", err)
		}
		for range 2 {
			if err := <-done; err != nil {
				t.Fatal(err)
			}
		}
		if pulls.Load() != 1 || runs.Load() != 2 {
			t.Fatalf("pulls=%d starts=%d", pulls.Load(), runs.Load())
		}
	})
}

func TestDinDWorkerPullsEachPinOnlyOnce(t *testing.T) {
	p, d := newEgressTest(t)
	if _, err := p.Create(t.Context(), egressSpec(core.IsolationContainerDinD, "")); err != nil {
		t.Fatal(err)
	}
	for _, image := range []string{images.DefaultRunnerImage, images.DefaultDinDImage} {
		count := 0
		for _, a := range d.calls {
			if a[0] == "image" || !slices.Contains(a, image) {
				continue
			}
			if a[0] == "pull" {
				count++
				continue
			}
			if !strings.Contains(strings.Join(a, " "), "--pull never") {
				t.Errorf("repeated registry check: %v", a)
			}
		}
		if count != 1 {
			t.Errorf("%d pulls for %s", count, image)
		}
	}
}

// On a slow connection the download at agent start outlives several workers.
func TestSlowWarmupFinishesAfterAWorkerGivesUp(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var pulls atomic.Int32
		var local atomic.Bool
		run := cleanupRunner(func(ctx context.Context, a ...string) (string, error) {
			switch a[0] {
			case "image":
				if !local.Load() {
					return "", errors.New("No such image")
				}
			case "pull":
				if local.Load() {
					break
				}
				pulls.Add(1)
				select {
				case <-ctx.Done():
					return "", ctx.Err()
				case <-time.After(25 * time.Minute):
					local.Store(true)
				}
			}
			return "sha256:" + strings.Repeat("a", 64), nil
		})
		p, err := newWithRunner(Config{StateDir: t.TempDir(), PullPolicy: "always", AllowedImages: []string{images.DefaultRunnerImage}}, run)
		if err != nil {
			t.Fatal(err)
		}
		go p.WarmRunnerImage(t.Context())
		synctest.Wait()
		spec := egressSpec(core.IsolationContainerTrusted, "")
		if err := p.prepareWorkerImages(t.Context(), spec); err == nil || !strings.Contains(err.Error(), "not finished after 8m0s") {
			t.Fatalf("a worker that ran out of time reported %v", err)
		}
		time.Sleep(20 * time.Minute)
		if err := p.prepareWorkerImages(t.Context(), spec); err != nil || pulls.Load() != 1 {
			t.Fatalf("pulls=%d err=%v", pulls.Load(), err)
		}
	})
}

// A registry can keep the connection open and send nothing. An image that
// reached the host some other way must not wait for that download.
func TestStuckWarmupDoesNotBlockACachedImage(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var pulls atomic.Int32
		var local atomic.Bool
		run := cleanupRunner(func(ctx context.Context, a ...string) (string, error) {
			switch {
			case a[0] == "pull":
				pulls.Add(1)
				<-ctx.Done()
				return "", ctx.Err()
			case a[0] == "image" && !local.Load():
				return "", errors.New("No such image")
			}
			return "sha256:" + strings.Repeat("a", 64), nil
		})
		p, err := newWithRunner(Config{StateDir: t.TempDir(), PullPolicy: "always", AllowedImages: []string{images.DefaultRunnerImage}}, run)
		if err != nil {
			t.Fatal(err)
		}
		start := time.Now()
		done := make(chan struct{})
		go func() { p.WarmRunnerImage(t.Context()); close(done) }()
		synctest.Wait()
		local.Store(true)
		if err := p.prepareWorkerImages(t.Context(), egressSpec(core.IsolationContainerTrusted, "")); err != nil || time.Since(start) != cachedPullTimeout || pulls.Load() != 1 {
			t.Fatalf("waited %s, pulls=%d, err=%v", time.Since(start), pulls.Load(), err)
		}
		<-done
		if time.Since(start) > warmPullTimeout {
			t.Fatalf("a stuck download lasted %s", time.Since(start))
		}
	})
}

func TestWarmRunnerImage(t *testing.T) {
	for _, policy := range []string{"always", "missing", "never"} {
		t.Run(policy, func(t *testing.T) {
			f := &fakeRunner{fn: func(_ string, a ...string) (string, error) {
				if a[0] == "image" {
					return "", errors.New("No such image")
				}
				return "", nil
			}}
			p, err := newWithRunner(Config{StateDir: t.TempDir(), PullPolicy: policy, AllowedImages: []string{images.DefaultRunnerImage, "runner:tag"}}, f)
			if err != nil {
				t.Fatal(err)
			}
			p.WarmRunnerImage(t.Context())
			if policy == "never" {
				if len(f.calls) != 0 {
					t.Fatalf("unexpected calls %v", f.calls)
				}
			} else if len(f.calls) != 2 || f.calls[0][1] != "image" || f.calls[1][1] != "pull" || !slices.Contains(f.calls[1], images.DefaultRunnerImage) {
				t.Fatalf("warmup %v", f.calls)
			}
		})
	}
}

func TestWorkerHelpersUseLocalDinDImage(t *testing.T) {
	for policy, want := range map[string]string{"always": "missing", "missing": "missing", "never": "never"} {
		p, err := newWithRunner(Config{StateDir: t.TempDir(), PullPolicy: policy}, &fakeRunner{})
		if err != nil {
			t.Fatal(err)
		}
		for _, args := range [][]string{p.hostSystemdArgs("systemctl"), p.budgetRunArgs("budget", "worker", "pool", core.Resources{}, 0)} {
			if !strings.Contains(strings.Join(args, " "), "--pull "+want) {
				t.Errorf("policy %s: expected --pull %s on DinD helper", policy, want)
			}
		}
	}
}

func TestPullFailureOnReplayPreservesCleanup(t *testing.T) {
	for _, isolation := range []core.IsolationMode{core.IsolationContainerTrusted, core.IsolationContainerDinD} {
		dir := t.TempDir()
		p, err := newWithRunner(Config{StateDir: dir, AllowPrivilegedWorkers: true}, &fakeRunner{fn: func(_ string, a ...string) (string, error) {
			if a[0] == "pull" {
				return "", errors.New("manifest unknown")
			}
			return "", nil
		}})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(p.workerStateDir("w1"), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(p.workerStateDir("w1"), "provider-id"), []byte(strings.Repeat("a", 64)), 0600); err != nil {
			t.Fatal(err)
		}
		h, err := p.Create(t.Context(), egressSpec(isolation, ""))
		if err == nil || h.ProviderID != "worker:w1" {
			t.Errorf("%s: handle=%+v err=%v", isolation, h, err)
		}
	}
}
