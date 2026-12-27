package docker

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/images"
	"github.com/eutelic/runnerhub/internal/provider"
)

func TestCgroupFSParentFailureIsAdvertisedWithoutAggregateCapacity(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "cgroup.controllers"), []byte("cpu memory"), 0o644); err != nil {
		t.Fatal(err)
	}
	// A directory at the control file guarantees a write error even when CI runs as root.
	if err := os.Mkdir(filepath.Join(root, "cgroup.subtree_control"), 0o755); err != nil {
		t.Fatal(err)
	}
	errno := syscall.EISDIR
	hostReason := fmt.Sprintf("parent_creation_failed (enable root controllers cgroup.subtree_control: errno %d, %s)", errno, errno.Error())
	for _, tc := range []struct {
		name   string
		budget bool
		want   string
	}{
		// Without the opt-in the probe behaves exactly as before budget
		// containers existed: no Docker runs, the host-cgroup reason only.
		{"budget containers off", false, hostReason},
		{"budget containers on", true, hostReason + "; budget_container_failed (start budget container)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeRunner{fn: func(_ string, args ...string) (string, error) {
				switch {
				case args[0] == "ps", args[0] == "network" && args[1] == "ls":
					return "", nil
				case args[0] == "version":
					return "28.0.0", nil
				case args[0] == "info":
					return "2|cgroupfs", nil
				case tc.budget && args[0] == "run" && strings.HasSuffix(args[slices.Index(args, "--name")+1], "-budget"):
					return "", errors.New("daemon refused /private/host/path")
				case tc.budget && args[0] == "inspect" && strings.HasSuffix(args[1], "-budget"):
					return "", errors.New("Error: No such object: " + args[1])
				}
				t.Fatalf("probe ran Docker %v despite a failed parent", args)
				return "", nil
			}}
			p, err := newWithRunner(Config{
				StateDir: t.TempDir(), CgroupRoot: root, AllowedImages: []string{"img"},
				DinDImage: images.DefaultDinDImage, AllowPrivilegedWorkers: true, BudgetContainers: tc.budget,
			}, f)
			if err != nil {
				t.Fatal(err)
			}
			caps, err := p.Capabilities(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if got := caps.Labels["docker.aggregate-fallback-reason"]; got != tc.want {
				t.Fatalf("fallback reason = %q, want %q", got, tc.want)
			}
			if caps.Features[aggregateResourceFeature] || caps.Labels["isolation.container-dind"] != "true" {
				t.Fatalf("parent failure must retain only legacy DinD support: %+v", caps)
			}
		})
	}
}

func TestAggregateParentFailureReasonSanitizesErrors(t *testing.T) {
	for _, errno := range []syscall.Errno{syscall.EROFS, syscall.EACCES, syscall.EPERM, syscall.EBUSY} {
		t.Run(errno.Error(), func(t *testing.T) {
			err := &aggregateParentError{stage: "enable root controllers", err: &os.PathError{
				Op: "write", Path: "/private/mount/cgroup.subtree_control", Err: errno,
			}}
			want := fmt.Sprintf("parent_creation_failed (enable root controllers cgroup.subtree_control: errno %d, %s)", errno, errno.Error())
			if got := aggregateParentFailureReason(err); got != want {
				t.Fatalf("fallback reason = %q, want %q", got, want)
			}
		})
	}
	for _, tc := range []struct {
		stage string
		err   error
		want  string
	}{
		{"enable runnerhub controllers", fmt.Errorf("/private/mount/runnerhub: %w", errAggregateControllersUnavailable), "parent_creation_failed (enable runnerhub controllers: cpu or memory controller unavailable)"},
		{"create systemd slice", errors.New("systemd stderr contains private data"), "parent_creation_failed (create systemd slice)"},
	} {
		t.Run(tc.stage, func(t *testing.T) {
			if got := aggregateParentFailureReason(&aggregateParentError{stage: tc.stage, err: tc.err}); got != tc.want {
				t.Fatalf("fallback reason = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestAggregateLimitsBoundSwapLikeDocker(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"cpu.max", "memory.max", "memory.swap.max"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("max\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	resources := core.Resources{CPUMillis: 1500, MemoryBytes: 1 << 30}
	if err := writeCgroupLimit(dir, resources); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "memory.swap.max")); string(b) != "1073741824" {
		t.Fatalf("memory.swap.max=%q, want the memory limit", b)
	}
	p := &Provider{cfg: Config{CgroupRoot: filepath.Dir(dir)}}
	group := aggregateGroup{RelativePath: filepath.Base(dir)}
	if err := p.verifyAggregateLimits(context.Background(), group, resources); err != nil {
		t.Fatalf("bounded limits rejected: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "memory.swap.max"), []byte("max\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := p.verifyAggregateLimits(context.Background(), group, resources); err == nil {
		t.Fatal("unbounded aggregate swap must not verify")
	}
}

func TestNestedCgroupContainedRequiresSleeperIdentityBelowParent(t *testing.T) {
	root := t.TempDir()
	id := strings.Repeat("ab", 32)
	rel := "/docker/" + id
	parent := filepath.Join(root, "runnerhubwp.slice")
	inside := filepath.Join(parent, "docker-sidecar.scope", "docker", id)
	outside := filepath.Join(root, "system.slice", "docker-sidecar.scope", "docker", id)
	for _, dir := range []string{inside, outside} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	inodeOf := func(dir string) string {
		info, err := os.Stat(dir)
		if err != nil {
			t.Fatal(err)
		}
		ino, err := fileInode(info)
		if err != nil {
			t.Skip(err)
		}
		return strconv.FormatUint(ino, 10)
	}
	if err := nestedCgroupContained(parent, id, rel+" "+inodeOf(inside)); err != nil {
		t.Fatalf("in-parent sleeper cgroup rejected: %v", err)
	}
	// A same-named, occupied-looking directory under the parent must not pass
	// when the sleeper's real cgroup (by inode) is elsewhere.
	if err := nestedCgroupContained(parent, id, rel+" "+inodeOf(outside)); err == nil {
		t.Fatal("sleeper cgroup outside the parent must not verify")
	}
	for _, identity := range []string{
		"", rel, "/ " + inodeOf(inside), "/../../docker/" + id + " " + inodeOf(inside),
		"/docker/../docker/" + id + " " + inodeOf(inside), "docker/" + id + " " + inodeOf(inside),
		rel + " notanumber", rel + " " + inodeOf(inside) + " extra",
	} {
		if err := nestedCgroupContained(parent, id, identity); err == nil {
			t.Fatalf("identity %q accepted", identity)
		}
	}
	for _, bad := range []string{"", "/../../docker/" + id, "abc"} {
		if err := nestedCgroupContained(parent, bad, rel+" "+inodeOf(inside)); err == nil {
			t.Fatalf("invalid container id %q accepted", bad)
		}
	}
}

func TestVerifySwapBoundFailsClosed(t *testing.T) {
	withSwaps := func(t *testing.T, content string) {
		t.Helper()
		f := filepath.Join(t.TempDir(), "swaps")
		if err := os.WriteFile(f, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		old := swapsFile
		swapsFile = f
		t.Cleanup(func() { swapsFile = old })
	}
	const header = "Filename\tType\tSize\tUsed\tPriority\n"
	dir := t.TempDir()
	swap := filepath.Join(dir, "memory.swap.max")

	withSwaps(t, header+"/swap.img file 8388604 0 -2\n")
	if err := verifySwapBound(dir, 1<<30); err == nil {
		t.Fatal("absent memory.swap.max with active host swap must not verify")
	}
	withSwaps(t, header)
	if err := verifySwapBound(dir, 1<<30); err != nil {
		t.Fatalf("absent memory.swap.max without host swap rejected: %v", err)
	}
	withSwaps(t, header+"/swap.img file 8388604 0 -2\n")
	if err := os.WriteFile(swap, []byte("2147483648\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := verifySwapBound(dir, 1<<30); err == nil {
		t.Fatal("over-limit swap must not verify")
	}
	if err := os.WriteFile(swap, []byte("1073741824\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := verifySwapBound(dir, 1<<30); err != nil {
		t.Fatalf("bounded swap rejected: %v", err)
	}
	// A lookup error other than "not found" fails closed.
	notDir := filepath.Join(dir, "file")
	if err := os.WriteFile(notDir, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := verifySwapBound(notDir, 1<<30); err == nil {
		t.Fatal("swap lookup error must not verify")
	}
}

func TestLastLineSkipsPullProgress(t *testing.T) {
	id := strings.Repeat("cd", 32)
	out := "Unable to find image 'img' locally\nStatus: Downloaded newer image for img\n" + id + "\n"
	if got := lastLine(out); got != id {
		t.Fatalf("lastLine=%q, want %q", got, id)
	}
	// A trailing warning after the ID must not be mistaken for it; the probe
	// rejects anything that is not a full container ID.
	if got := lastLine(id + "\nWARNING: something\n"); containerIDPattern.MatchString(got) {
		t.Fatalf("trailing warning parsed as container id %q", got)
	}
}

func TestDeleteRetriesFailedSystemdAggregateCleanup(t *testing.T) {
	const workerID = "systemd-cleanup-retry"
	stateDir := t.TempDir()
	failed := true
	var stops []string
	f := &fakeRunner{fn: func(_ string, args ...string) (string, error) {
		if len(args) > 0 && args[0] == "inspect" {
			return "", errors.New("Error: No such object: " + args[1])
		}
		if len(args) >= 2 && args[0] == "run" {
			for i := 0; i+2 < len(args); i++ {
				if args[i] == "/usr/bin/systemctl" && args[i+1] == "stop" {
					stops = append(stops, args[i+2])
					if failed {
						return "", errors.New("temporary systemd bus failure")
					}
					return "", nil
				}
			}
		}
		t.Fatalf("unexpected Docker command: %v", args)
		return "", nil
	}}
	p, err := newWithRunner(Config{
		StateDir: stateDir, AllowedImages: []string{"img"},
		DinDImage: images.DefaultDinDImage,
	}, f)
	if err != nil {
		t.Fatal(err)
	}
	dir := p.workerStateDir(workerID)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	group := aggregateGroup{
		Driver: "systemd", Parent: "runnerhubwsystemdcleanupretry.slice",
		RelativePath: "runnerhubwsystemdcleanupretry.slice", KeeperUnit: "runnerhubwsystemdcleanupretrykeeper.service",
	}
	if err := writeAggregateMarker(dir, group); err != nil {
		t.Fatal(err)
	}
	handle := provider.WorkerHandle{ProviderID: workerCleanupPrefix + workerID}
	if err := p.Delete(context.Background(), handle); err == nil {
		t.Fatal("Delete succeeded despite failing systemctl stop")
	}
	if _, err := readAggregateMarker(dir); err != nil {
		t.Fatalf("failed Delete lost aggregate marker needed for retry: %v", err)
	}
	if len(stops) != 2 {
		t.Fatalf("expected both systemd units to be attempted, got %v", stops)
	}
	failed = false
	if err := p.Delete(context.Background(), handle); err != nil {
		t.Fatalf("retry after systemd recovery failed: %v", err)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("successful Delete retained worker state: %v", err)
	}
	if len(stops) != 4 {
		t.Fatalf("expected both systemd units retried, got %v", stops)
	}
}

func TestSystemdAggregateCleanupRejectsMalformedMarkerBeforeStoppingUnits(t *testing.T) {
	for _, tc := range []struct {
		name  string
		group aggregateGroup
	}{
		{"missing slice", aggregateGroup{Driver: "systemd", KeeperUnit: "runnerhubwcleanupkeeper.service"}},
		{"mismatched keeper", aggregateGroup{Driver: "systemd", KeeperUnit: "runnerhubwotherkeeper.service", Parent: "runnerhubwcleanup.slice"}},
		{"invalid slice punctuation", aggregateGroup{Driver: "systemd", KeeperUnit: "runnerhubwcleanupkeeper.service", Parent: "runnerhubwfoo@bar.slice"}},
		{"foreign keeper", aggregateGroup{Driver: "systemd", KeeperUnit: "ssh.service", Parent: "runnerhubwcleanup.slice"}},
		{"foreign slice", aggregateGroup{Driver: "systemd", KeeperUnit: "runnerhubwcleanupkeeper.service", Parent: "system.slice"}},
		{"bad keeper", aggregateGroup{Driver: "systemd", KeeperUnit: "../escape.service", Parent: "runnerhubwcleanup.slice"}},
		{"bad slice", aggregateGroup{Driver: "systemd", KeeperUnit: "runnerhubwcleanupkeeper.service", Parent: "../escape.slice"}},
		{"wrong suffix", aggregateGroup{Driver: "systemd", KeeperUnit: "runnerhubwcleanupkeeper.service", Parent: "runnerhubwcleanupkeeper.service"}},
		{"option keeper", aggregateGroup{Driver: "systemd", KeeperUnit: "--help.service", Parent: "runnerhubwcleanup.slice"}},
		{"option slice", aggregateGroup{Driver: "systemd", KeeperUnit: "runnerhubwcleanupkeeper.service", Parent: "--help.slice"}},
		{"newline keeper", aggregateGroup{Driver: "systemd", KeeperUnit: "runnerhub\ncleanup.service", Parent: "runnerhubwcleanup.slice"}},
		{"space slice", aggregateGroup{Driver: "systemd", KeeperUnit: "runnerhubwcleanupkeeper.service", Parent: "runnerhub cleanup.slice"}},
		{"nul keeper", aggregateGroup{Driver: "systemd", KeeperUnit: "runnerhub\x00cleanup.service", Parent: "runnerhubwcleanup.slice"}},
		{"control slice", aggregateGroup{Driver: "systemd", KeeperUnit: "runnerhubwcleanupkeeper.service", Parent: "runnerhub\x1bcleanup.slice"}},
		{"unicode whitespace slice", aggregateGroup{Driver: "systemd", KeeperUnit: "runnerhubwcleanupkeeper.service", Parent: "runnerhub\u00a0cleanup.slice"}},
		{"unicode letter slice", aggregateGroup{Driver: "systemd", KeeperUnit: "runnerhubwcafékeeper.service", Parent: "runnerhubwcafé.slice"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			f := &fakeRunner{fn: func(_ string, args ...string) (string, error) {
				calls++
				return "", fmt.Errorf("unexpected host command: %v", args)
			}}
			p, err := newWithRunner(Config{
				StateDir: t.TempDir(), AllowedImages: []string{"img"},
				DinDImage: images.DefaultDinDImage,
			}, f)
			if err != nil {
				t.Fatal(err)
			}
			if err := p.cleanupAggregateGroup(context.Background(), tc.group); err == nil {
				t.Fatal("malformed marker accepted")
			}
			if calls != 0 {
				t.Fatalf("malformed marker triggered %d host commands", calls)
			}
		})
	}
}

func TestSystemdAggregateCleanupReportsPartialStopFailure(t *testing.T) {
	var stops []string
	f := &fakeRunner{fn: func(_ string, args ...string) (string, error) {
		for i := 0; i+2 < len(args); i++ {
			if args[i] == "/usr/bin/systemctl" && args[i+1] == "stop" {
				unit := args[i+2]
				stops = append(stops, unit)
				if strings.HasSuffix(unit, ".service") {
					return "", errors.New("keeper stop failed")
				}
				return "", nil
			}
		}
		t.Fatalf("unexpected Docker command: %v", args)
		return "", nil
	}}
	p, err := newWithRunner(Config{
		StateDir: t.TempDir(), AllowedImages: []string{"img"},
		DinDImage: images.DefaultDinDImage,
	}, f)
	if err != nil {
		t.Fatal(err)
	}
	err = p.cleanupAggregateGroup(context.Background(), aggregateGroup{
		Driver: "systemd", KeeperUnit: "runnerhubwcleanupkeeper.service",
		Parent: "runnerhubwcleanup.slice",
	})
	if err == nil || !strings.Contains(err.Error(), "keeper stop failed") {
		t.Fatalf("partial cleanup failure not reported: %v", err)
	}
	if len(stops) != 2 || stops[0] != "runnerhubwcleanupkeeper.service" || stops[1] != "runnerhubwcleanup.slice" {
		t.Fatalf("expected both units to be attempted despite keeper failure, got %v", stops)
	}
}

func TestSystemdAggregateCleanupReportsBothStopFailures(t *testing.T) {
	var stops []string
	f := &fakeRunner{fn: func(_ string, args ...string) (string, error) {
		for i := 0; i+2 < len(args); i++ {
			if args[i] == "/usr/bin/systemctl" && args[i+1] == "stop" {
				unit := args[i+2]
				stops = append(stops, unit)
				if strings.HasSuffix(unit, ".service") {
					return "", errors.New("keeper bus unavailable")
				}
				return "", errors.New("slice bus unavailable")
			}
		}
		t.Fatalf("unexpected Docker command: %v", args)
		return "", nil
	}}
	p, err := newWithRunner(Config{
		StateDir: t.TempDir(), AllowedImages: []string{"img"},
		DinDImage: images.DefaultDinDImage,
	}, f)
	if err != nil {
		t.Fatal(err)
	}
	err = p.cleanupAggregateGroup(context.Background(), aggregateGroup{
		Driver: "systemd", KeeperUnit: "runnerhubwcleanupkeeper.service",
		Parent: "runnerhubwcleanup.slice",
	})
	if err == nil || !strings.Contains(err.Error(), "keeper bus unavailable") || !strings.Contains(err.Error(), "slice bus unavailable") {
		t.Fatalf("both stop failures must be preserved: %v", err)
	}
	if len(stops) != 2 || stops[0] != "runnerhubwcleanupkeeper.service" || stops[1] != "runnerhubwcleanup.slice" {
		t.Fatalf("expected both units to be attempted, got %v", stops)
	}
}

func TestSystemdAggregateCleanupWithoutKeeperStopsSlice(t *testing.T) {
	var stops []string
	f := &fakeRunner{fn: func(_ string, args ...string) (string, error) {
		for i := 0; i+2 < len(args); i++ {
			if args[i] == "/usr/bin/systemctl" && args[i+1] == "stop" {
				stops = append(stops, args[i+2])
				return "", nil
			}
		}
		t.Fatalf("unexpected Docker command: %v", args)
		return "", nil
	}}
	p, err := newWithRunner(Config{
		StateDir: t.TempDir(), AllowedImages: []string{"img"},
		DinDImage: images.DefaultDinDImage,
	}, f)
	if err != nil {
		t.Fatal(err)
	}
	err = p.cleanupAggregateGroup(context.Background(), aggregateGroup{
		Driver: "systemd", Parent: "runnerhubwcleanup.slice",
	})
	if err != nil {
		t.Fatalf("slice-only cleanup failed: %v", err)
	}
	if len(stops) != 1 || stops[0] != "runnerhubwcleanup.slice" {
		t.Fatalf("slice-only cleanup stopped unexpected units: %v", stops)
	}
}

type systemdContextRunner struct {
	calls []string
	stop  func(context.Context, string) error
}

func (r *systemdContextRunner) Run(ctx context.Context, _ string, args ...string) (string, error) {
	for i := 0; i+2 < len(args); i++ {
		if args[i] == "/usr/bin/systemctl" && args[i+1] == "stop" {
			unit := args[i+2]
			r.calls = append(r.calls, unit)
			return "", r.stop(ctx, unit)
		}
	}
	return "", fmt.Errorf("unexpected host command: %v", args)
}

func TestSystemdAggregateCleanupIndependentDeadlinesAndCallerCancellation(t *testing.T) {
	group := aggregateGroup{Driver: "systemd", KeeperUnit: "runnerhubwcleanupkeeper.service", Parent: "runnerhubwcleanup.slice"}
	t.Run("keeper failure does not exhaust slice deadline", func(t *testing.T) {
		r := &systemdContextRunner{stop: func(ctx context.Context, unit string) error {
			deadline, ok := ctx.Deadline()
			if !ok || time.Until(deadline) < 14*time.Second {
				t.Fatalf("unit %s missing fresh stop deadline", unit)
			}
			if strings.HasSuffix(unit, ".service") {
				return context.DeadlineExceeded
			}
			if err := ctx.Err(); err != nil {
				t.Fatalf("slice inherited failed keeper context: %v", err)
			}
			return nil
		}}
		p, err := newWithRunner(Config{StateDir: t.TempDir(), AllowedImages: []string{"img"}, DinDImage: images.DefaultDinDImage}, r)
		if err != nil {
			t.Fatal(err)
		}
		if err := p.cleanupAggregateGroup(context.Background(), group); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("keeper timeout not preserved: %v", err)
		}
		if !slices.Equal(r.calls, []string{group.KeeperUnit, group.Parent}) {
			t.Fatalf("both stops required: %v", r.calls)
		}
	})
	t.Run("caller cancellation remains authoritative", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		r := &systemdContextRunner{stop: func(stopCtx context.Context, unit string) error {
			if strings.HasSuffix(unit, ".service") {
				cancel()
			}
			return stopCtx.Err()
		}}
		p, err := newWithRunner(Config{StateDir: t.TempDir(), AllowedImages: []string{"img"}, DinDImage: images.DefaultDinDImage}, r)
		if err != nil {
			t.Fatal(err)
		}
		if err := p.cleanupAggregateGroup(ctx, group); !errors.Is(err, context.Canceled) {
			t.Fatalf("caller cancellation not preserved: %v", err)
		}
		if !slices.Equal(r.calls, []string{group.KeeperUnit, group.Parent}) {
			t.Fatalf("expected both attempts without uncancelled context: %v", r.calls)
		}
	})
}
