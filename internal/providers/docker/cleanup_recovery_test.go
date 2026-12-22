package docker

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/provider"
)

type cleanupRunner func(context.Context, ...string) (string, error)

func (f cleanupRunner) Run(ctx context.Context, _ string, args ...string) (string, error) {
	return f(ctx, args...)
}

func requireCleanupContext(t *testing.T, ctx context.Context) {
	t.Helper()
	if _, ok := ctx.Deadline(); !ok || ctx.Err() != nil {
		t.Fatalf("expected live bounded cleanup context, got %v", ctx)
	}
}

func TestTrustedCancellationReturnsRetryHandle(t *testing.T) {
	for _, mode := range []string{"lost response", "after run", "foreign"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			id := strings.Repeat("a", 64)
			removed := 0
			run := cleanupRunner(func(c context.Context, a ...string) (string, error) {
				switch a[0] {
				case "run":
					cancel()
					if mode == "after run" {
						return id, nil
					}
					return "", ctx.Err()
				case "inspect":
					if a[1] == "runnerhub-w1-dind" {
						return "", errors.New("No such object")
					}
					if removed == 0 {
						requireCleanupContext(t, c)
					}
					if mode == "foreign" {
						return id + "|runner|other", nil
					}
					return id + "|runner|w1", nil
				case "rm":
					if !slices.Equal(a, []string{"rm", "-f", "-v", id}) || mode == "foreign" {
						t.Fatalf("unsafe removal %v", a)
					}
					removed++
					if removed == 1 {
						requireCleanupContext(t, c)
						return "", errors.New("transient failure")
					}
				}
				return "", nil
			})
			p, err := newWithRunner(Config{StateDir: t.TempDir(), HostID: "host", AllowedImages: []string{"img"}}, run)
			if err != nil {
				t.Fatal(err)
			}
			h, err := p.Create(ctx, provider.WorkerSpec{WorkerID: "w1", PoolID: "p", RunnerName: "r", JITConfig: "jit", Image: "img", Isolation: core.IsolationContainerTrusted})
			if !errors.Is(err, context.Canceled) || h.ProviderID != "worker:w1" || h.HostID != "host" {
				t.Fatalf("handle=%+v err=%v", h, err)
			}
			if mode != "foreign" {
				if removed != 1 {
					t.Fatal("rollback missing")
				}
				if err := p.Delete(t.Context(), h); err != nil || removed != 2 {
					t.Fatalf("retry removals=%d err=%v", removed, err)
				}
			}
		})
	}
}

func TestSidecarNameFallbackRequiresOwnedID(t *testing.T) {
	id := strings.Repeat("d", 64)
	for _, labels := range []string{"dind|w1", "runner|w1", "dind|other"} {
		t.Run(labels, func(t *testing.T) {
			var targets []string
			f := &fakeRunner{fn: func(_ string, a ...string) (string, error) {
				switch a[0] {
				case "inspect":
					if a[1] == "runner" {
						return "w1", nil
					}
					if a[1] == "runnerhub-w1-dind" {
						return id + "|" + labels, nil
					}
				case "rm", "stop":
					targets = append(targets, a[len(a)-1])
				}
				return "", nil
			}}
			p, err := newWithRunner(Config{StateDir: t.TempDir()}, f)
			if err != nil {
				t.Fatal(err)
			}
			h := provider.WorkerHandle{ProviderID: "runner"}
			if err := p.Stop(t.Context(), h); err != nil {
				t.Fatal(err)
			}
			if err := p.Delete(t.Context(), h); err != nil {
				t.Fatal(err)
			}
			want := []string{"runner", "runner"}
			if labels == "dind|w1" {
				want = []string{id, "runner", id, "runner"}
			}
			if !slices.Equal(targets, want) {
				t.Fatalf("targets=%v want %v", targets, want)
			}
		})
	}
}

func TestCapabilitiesSweepsOwnedProbesBeforePrivilegedOptIn(t *testing.T) {
	sidecar, keeper := strings.Repeat("a", 64), strings.Repeat("b", 64)
	var removed []string
	var name string
	run := cleanupRunner(func(ctx context.Context, a ...string) (string, error) {
		switch a[0] {
		case "ps":
			requireCleanupContext(t, ctx)
			if !slices.Contains(a, "label=io.runnerhub.cgroup-probe="+name) {
				t.Fatalf("unscoped probe sweep %v", a)
			}
			return keeper + "|" + budgetContainerName(name) + "\n" + sidecar + "|" + name + "\n" + strings.Repeat("c", 64) + "|other", nil
		case "rm":
			requireCleanupContext(t, ctx)
			removed = append(removed, a[len(a)-1])
		}
		return "", nil
	})
	p, err := newWithRunner(Config{StateDir: t.TempDir(), HostID: "host"}, run)
	if err != nil {
		t.Fatal(err)
	}
	name = probePrefix + p.probeSuffix()
	if _, err := p.Capabilities(t.Context()); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(removed, []string{sidecar, keeper}) {
		t.Fatalf("removed=%v", removed)
	}
}

func TestAuditLegacyProbeNames(t *testing.T) {
	for suffix, want := range map[string]string{"": "dind", "-budget": "budget"} {
		c := auditDockerContainer{Names: []string{"/runnerhub-cgroup-probe-abc" + suffix}}
		if worker, role, owned := c.worker(); !owned || worker != "runnerhub-cgroup-probe-abc" || role != want {
			t.Fatalf("worker=%q role=%q owned=%t", worker, role, owned)
		}
	}
}
