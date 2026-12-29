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

var systemdTestResources = core.Resources{CPUMillis: 2500, MemoryBytes: 2 << 30}
var systemdTestCreatorID = strings.Repeat("a", 64)

const systemdTestWorker = "systemd-worker"

// The fake retains host state when a test creates a replacement Provider.
// It models the Docker helper separately so recovery ordering can be checked.
type systemdRecoveryRunner struct {
	t          *testing.T
	cfg        Config
	record     pendingSystemdGroup
	helper     bool
	worker     bool
	stage      string
	failStops  bool
	absent     bool
	wrongOwner bool
	commands   []string
	stops      []string
	limitArgs  []string
	removals   []string
}

func (r *systemdRecoveryRunner) Run(ctx context.Context, _ string, args ...string) (string, error) {
	switch args[0] {
	case "image", "pull":
		return "", nil
	case "version":
		return "28.0.0", nil
	case "info":
		return "2|systemd", nil
	case "ps", "network":
		return "", nil
	case "create":
		label := args[slices.Index(args, "--label")+1]
		r.record.Token = strings.TrimPrefix(label, "io.runnerhub.systemd-creator=")
		group := r.record.group()
		if !slices.Contains(args, "--unit="+group.KeeperUnit) || !slices.Contains(args, "--slice="+group.Parent) {
			r.t.Fatalf("unexpected systemd creation args: %v", args)
		}
		pending := filepath.Join(r.cfg.StateDir, systemdRecoveryDir, r.record.filename())
		data, err := os.ReadFile(pending)
		if err != nil || !strings.Contains(string(data), `"worker":"`+r.record.Worker+`"`) {
			r.t.Fatalf("creation began without a scoped ownership record: %s, %v", data, err)
		}
		r.commands = append(r.commands, "create helper")
		r.helper = true
		return systemdTestCreatorID, nil
	case "start":
		if !r.helper || !slices.Equal(args, []string{"start", "--attach", systemdTestCreatorID}) {
			r.t.Fatalf("start did not use the creator ID: %v", args)
		}
		r.commands = append(r.commands, "start helper")
		if r.stage == "interrupt" {
			panic("simulated agent exit during creation")
		}
		if r.stage == "create" {
			return "", errors.New("systemd-run failed after partial creation")
		}
		if r.stage != "stat" {
			dir := filepath.Join(r.cfg.CgroupRoot, r.record.group().RelativePath)
			if err := os.Mkdir(dir, 0o755); err != nil {
				r.t.Fatal(err)
			}
			for file, contents := range map[string]string{"cpu.max": "250000 100000", "memory.max": "2147483648", "memory.swap.max": "2147483648"} {
				if err := os.WriteFile(filepath.Join(dir, file), []byte(contents), 0o600); err != nil {
					r.t.Fatal(err)
				}
			}
		}
		return "", nil
	case "rm":
		if args[3] != systemdTestCreatorID {
			r.removals = append(r.removals, args[3])
			return "", errors.New("Error: No such object: " + args[3])
		}
		if !slices.Equal(args, []string{"rm", "-f", "-v", systemdTestCreatorID}) {
			r.t.Fatalf("unexpected container removal: %v", args)
		}
		r.helper = false
		r.commands = append(r.commands, "remove helper")
		return "", nil
	case "inspect":
		if args[1] == r.record.helper() && r.helper {
			if r.wrongOwner {
				return systemdTestCreatorID + "|foreign", nil
			}
			return systemdTestCreatorID + "|" + r.record.Token, nil
		}
		if args[1] == workerContainerPrefix+r.record.Worker && r.worker {
			return strings.Repeat("b", 64), nil
		}
		return "", errors.New("Error: No such object: " + args[1])
	case "run":
		i := slices.Index(args, "/usr/bin/systemctl")
		if i == -1 {
			break
		}
		args = args[i+1:]
		switch args[0] {
		case "set-property":
			r.limitArgs = slices.Clone(args)
			if r.stage == "limit" {
				return "", errors.New("limit rejected")
			}
			if r.stage == "marker" {
				// A concurrent filesystem error at publication, after setup.
				path := filepath.Join(r.cfg.StateDir, "workers", r.record.Worker, aggregateMarkerName)
				if err := os.Mkdir(path, 0o700); err != nil {
					r.t.Fatal(err)
				}
			}
			return "", nil
		case "stop":
			group := r.record.group()
			if args[1] != group.KeeperUnit && args[1] != group.Parent {
				r.t.Fatalf("recovery tried to stop an unrelated unit %q", args[1])
			}
			if r.helper {
				r.t.Fatal("recovery stopped a unit while its creator could still run")
			}
			deadline, ok := ctx.Deadline()
			if !ok || time.Until(deadline) < 14*time.Second {
				r.t.Fatalf("missing independent deadline for %q", args[1])
			}
			r.commands = append(r.commands, "stop "+args[1])
			r.stops = append(r.stops, args[1])
			if r.failStops || r.absent {
				return "", errors.New("systemd stop failed")
			}
			return "", nil
		case "show":
			if r.absent {
				return fmt.Sprintf("Id=%s\nLoadState=not-found\nActiveState=inactive\n", args[2]), errors.New("unit not found")
			}
			return "", errors.New("systemd state unavailable")
		}
	}
	r.t.Fatalf("unexpected Docker command: %v", args)
	return "", nil
}

func newSystemdRecoveryTest(t *testing.T, worker string) (*Provider, *systemdRecoveryRunner) {
	t.Helper()
	r := &systemdRecoveryRunner{t: t, cfg: Config{StateDir: t.TempDir(), CgroupRoot: t.TempDir()}, record: pendingSystemdGroup{Worker: worker}}
	if worker != "" {
		if err := os.MkdirAll(filepath.Join(r.cfg.StateDir, "workers", worker), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	return r.provider(), r
}

func (r *systemdRecoveryRunner) provider() *Provider {
	r.t.Helper()
	p, err := newWithRunner(r.cfg, r)
	if err != nil {
		r.t.Fatal(err)
	}
	return p
}

func (r *systemdRecoveryRunner) checkPending(want bool) {
	r.t.Helper()
	path := filepath.Join(r.cfg.StateDir, systemdRecoveryDir, r.record.filename())
	_, err := os.Stat(path)
	if (want && err != nil) || (!want && !errors.Is(err, os.ErrNotExist)) {
		r.t.Fatalf("pending record present wanted %v, stat returned %v", want, err)
	}
}

func TestWorkerSystemdGroupHandoffPreservesActiveGroup(t *testing.T) {
	stateWorker := strings.Repeat("w", 47) + "-"
	workerID := stateWorker + "tail"
	if got := workerContainerName(workerID); got != workerContainerPrefix+stateWorker {
		t.Fatalf("container name = %q, want to keep the existing truncated name", got)
	}
	p, r := newSystemdRecoveryTest(t, stateWorker)
	workerDir := filepath.Join(r.cfg.StateDir, "workers", stateWorker)
	group, err := p.prepareWorkerSystemdGroup(context.Background(), stateWorker, workerDir, systemdTestResources, 50)
	if err != nil {
		t.Fatal(err)
	}
	if !group.validWorkerSystemdGroup(stateWorker) {
		t.Fatalf("invalid committed worker group: %+v", group)
	}
	if got, err := readAggregateMarker(workerDir); err != nil || got != group {
		t.Fatalf("worker marker = %+v, %v", got, err)
	}
	for _, want := range []string{"CPUQuota=250%", "MemoryMax=2147483648", "MemorySwapMax=2147483648", "CPUWeight=50"} {
		if !slices.Contains(r.limitArgs, want) {
			t.Fatalf("set-property args %v missing %q", r.limitArgs, want)
		}
	}
	r.checkPending(false)
	// Even if a stale pending entry is restored, a worker with containers
	// and a matching marker must keep its running group.
	if err := publishSystemdState(filepath.Join(r.cfg.StateDir, systemdRecoveryDir), r.record.filename(), r.record); err != nil {
		t.Fatal(err)
	}
	r.worker = true
	if err := r.provider().recoverSystemdGroups(context.Background(), ""); err != nil {
		t.Fatal(err)
	}
	if len(r.stops) != 0 {
		t.Fatalf("recovery stopped an active worker's units: %v", r.stops)
	}
	r.checkPending(false)
	if got, err := readAggregateMarker(workerDir); err != nil || got != group {
		t.Fatalf("recovery lost the active group's marker: %+v, %v", got, err)
	}

	// Once the runner is absent, Delete can only recover the exact state
	// directory name. A neighboring worker may own the trimmed name.
	r.worker = false
	providerID := strings.Repeat("b", 64)
	if err := os.WriteFile(filepath.Join(workerDir, "provider-id"), []byte(providerID), 0o600); err != nil {
		t.Fatal(err)
	}
	neighborDir := filepath.Join(r.cfg.StateDir, "workers", strings.TrimSuffix(stateWorker, "-"))
	if err := os.Mkdir(neighborDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := r.provider().Delete(context.Background(), provider.WorkerHandle{ProviderID: providerID}); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(r.removals, []string{providerID}) ||
		!slices.Equal(r.stops, []string{group.KeeperUnit, group.Parent}) {
		t.Fatalf("Delete used the wrong names: removals %v, stops %v", r.removals, r.stops)
	}
	if _, err := os.Stat(workerDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("Delete kept the worker directory: %v", err)
	}
	if _, err := os.Stat(neighborDir); err != nil {
		t.Fatalf("Delete touched the neighboring worker directory: %v", err)
	}
}

func TestWorkerSystemdGroupFailureRetainsRecoveryRecord(t *testing.T) {
	for _, stage := range []string{"create", "limit", "stat", "marker"} {
		t.Run(stage, func(t *testing.T) {
			p, r := newSystemdRecoveryTest(t, systemdTestWorker)
			r.stage, r.failStops = stage, true
			workerDir := p.workerStateDir(systemdTestWorker)
			_, err := p.prepareWorkerSystemdGroup(context.Background(), systemdTestWorker, workerDir, systemdTestResources, 0)
			if !errors.Is(err, errSystemdCleanupPending) || strings.Count(err.Error(), "systemd stop failed") != 2 {
				t.Fatalf("both rollback failures must survive setup failure: %v", err)
			}
			group := r.record.group()
			if !strings.Contains(err.Error(), group.KeeperUnit) || !strings.Contains(err.Error(), group.Parent) {
				t.Fatalf("both unit names must be reported: %v", err)
			}
			r.checkPending(true)
			// The worker directory may be removed by the failed Create path.
			if err := os.RemoveAll(workerDir); err != nil {
				t.Fatal(err)
			}
			r.failStops, r.absent = false, true
			handle := provider.WorkerHandle{ProviderID: workerCleanupPrefix + systemdTestWorker}
			if err := r.provider().Delete(context.Background(), handle); err != nil {
				t.Fatalf("Delete could not retry recorded units: %v", err)
			}
			if !slices.Equal(r.stops, []string{group.KeeperUnit, group.Parent, group.KeeperUnit, group.Parent}) {
				t.Fatalf("expected both units to be retried: %v", r.stops)
			}
			r.checkPending(false)
		})
	}
}

func TestInterruptedSystemdProbeIsRecoveredOnStartup(t *testing.T) {
	p, r := newSystemdRecoveryTest(t, "")
	if err := os.WriteFile(filepath.Join(r.cfg.CgroupRoot, "cgroup.controllers"), []byte("cpu memory"), 0o600); err != nil {
		t.Fatal(err)
	}
	r.stage = "interrupt"
	func() {
		defer func() {
			if got := recover(); got != "simulated agent exit during creation" {
				t.Fatalf("unexpected interruption: %v", got)
			}
		}()
		_ = p.probeSystemdAggregateGroup(context.Background(), "probe", systemdTestResources)
	}()
	r.checkPending(true)
	if len(r.stops) != 0 || !r.helper {
		t.Fatalf("interrupted probe unexpectedly cleaned up: %v", r.commands)
	}
	// Startup reconciliation also runs if privileged workers were disabled.
	if _, err := r.provider().Capabilities(context.Background()); err != nil {
		t.Fatal(err)
	}
	group := r.record.group()
	want := []string{"create helper", "start helper", "remove helper", "stop " + group.KeeperUnit, "stop " + group.Parent}
	if !slices.Equal(r.commands, want) {
		t.Fatalf("interrupted creator was not fenced before both stops: %v", r.commands)
	}
	r.checkPending(false)
}

func TestSystemdRecoveryRejectsMalformedRecordsAndForeignCreator(t *testing.T) {
	p, r := newSystemdRecoveryTest(t, "")
	ctx := context.Background()
	dir, err := p.openSystemdRecovery(ctx, true)
	if err != nil {
		t.Fatal(err)
	}
	probe := pendingSystemdGroup{Token: strings.Repeat("b", 32)}
	badScope := pendingSystemdGroup{Token: strings.Repeat("d", 32), Worker: "../system"}
	invalid := []struct{ name, token, worker string }{
		{"malformed.json", "ssh.service", ""},
		{(pendingSystemdGroup{Token: strings.Repeat("a", 32)}).filename(), strings.Repeat("c", 32), ""},
		{probe.filename(), probe.Token, systemdTestWorker},
		{badScope.filename(), badScope.Token, badScope.Worker},
	}
	for _, bad := range invalid {
		if err := publishSystemdState(dir.Name(), bad.name, pendingSystemdGroup{Token: bad.token, Worker: bad.worker}); err != nil {
			t.Fatal(err)
		}
	}
	r.record.Token, r.helper, r.wrongOwner = strings.Repeat("e", 32), true, true
	if err := publishSystemdState(dir.Name(), r.record.filename(), r.record); err != nil {
		t.Fatal(err)
	}
	if err := dir.Close(); err != nil {
		t.Fatal(err)
	}
	if err := p.recoverSystemdGroups(ctx, ""); err == nil || !strings.Contains(err.Error(), "ownership could not be verified") {
		t.Fatalf("recovery did not report malformed or unowned records: %v", err)
	}
	if len(r.commands) != 0 {
		t.Fatalf("untrusted state caused host mutations: %v", r.commands)
	}
	r.checkPending(true)
}

func TestSystemdCreateReturnsCleanupHandleWhenRollbackFails(t *testing.T) {
	_, r := newSystemdRecoveryTest(t, systemdTestWorker)
	r.cfg.AllowPrivilegedWorkers = true
	r.stage, r.failStops = "create", true
	p := r.provider()
	p.aggregate.checked, p.aggregate.supported, p.aggregate.driver = true, true, "systemd"
	handle, err := p.Create(context.Background(), provider.WorkerSpec{
		WorkerID: systemdTestWorker, PoolID: "test-pool", RunnerName: "test-runner", JITConfig: "test-config",
		Isolation: core.IsolationContainerDinD, Resources: systemdTestResources, AggregateResources: true,
	})
	if !errors.Is(err, errSystemdCleanupPending) || handle.ProviderID != workerCleanupPrefix+systemdTestWorker {
		t.Fatalf("Create did not return a retryable cleanup handle: %+v, %v", handle, err)
	}
	r.checkPending(true)
	if _, err := readAggregateMarker(p.workerStateDir(systemdTestWorker)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("failed preparation looked like a provisioned worker: %v", err)
	}
}

func TestSystemdCreateReturnsCleanupHandleWhenScopedRecoveryFails(t *testing.T) {
	stateWorker := strings.Repeat("r", 47) + "-"
	workerID := stateWorker + "tail"
	_, r := newSystemdRecoveryTest(t, stateWorker)
	r.cfg.AllowPrivilegedWorkers = true
	r.record.Token, r.failStops = strings.Repeat("c", 32), true
	p := r.provider()
	p.aggregate.checked, p.aggregate.supported, p.aggregate.driver = true, true, "systemd"
	ctx := context.Background()
	dir, err := p.openSystemdRecovery(ctx, true)
	if err != nil {
		t.Fatal(err)
	}
	err = publishSystemdState(dir.Name(), r.record.filename(), r.record)
	if err := errors.Join(err, dir.Close()); err != nil {
		t.Fatal(err)
	}
	handle, err := p.Create(ctx, provider.WorkerSpec{
		WorkerID: workerID, PoolID: "test-pool", RunnerName: "test-runner", JITConfig: "test-config",
		Isolation: core.IsolationContainerDinD, Resources: systemdTestResources, AggregateResources: true,
	})
	if !errors.Is(err, errSystemdCleanupPending) || handle.ProviderID != workerCleanupPrefix+workerID {
		t.Fatalf("Create did not return a cleanup handle for failed scoped recovery: %+v, %v", handle, err)
	}
	group := r.record.group()
	if !slices.Equal(r.stops, []string{group.KeeperUnit, group.Parent}) {
		t.Fatalf("Create did not retry the recorded units: %v", r.stops)
	}
	r.checkPending(true)
	r.failStops = false
	if err := r.provider().Delete(ctx, handle); err != nil {
		t.Fatalf("Delete could not finish scoped recovery: %v", err)
	}
	r.checkPending(false)
}

func TestSystemdRecoveryCompletesInterruptedMarkerHandoff(t *testing.T) {
	p, r := newSystemdRecoveryTest(t, systemdTestWorker)
	ctx := context.Background()
	workerDir := p.workerStateDir(systemdTestWorker)
	r.record.Token = strings.Repeat("d", 32)
	dir, err := p.openSystemdRecovery(ctx, true)
	if err != nil {
		t.Fatal(err)
	}
	err = publishSystemdState(dir.Name(), r.record.filename(), r.record)
	if err := errors.Join(err, dir.Close()); err != nil {
		t.Fatal(err)
	}
	group := r.record.group()
	// The process exited after linking the marker and before committing
	// the handoff. No runner or sidecar may have started yet.
	if err := linkRecoveryState(workerDir, aggregateMarkerName, group); err != nil {
		t.Fatal(err)
	}
	r.failStops = true
	if err := r.provider().recoverSystemdGroups(ctx, ""); err == nil {
		t.Fatal("recovery cleared the handoff despite failed cleanup")
	}
	r.checkPending(true)
	if got, err := readAggregateMarker(workerDir); err != nil || got != group {
		t.Fatalf("failed recovery lost the marker: %+v, %v", got, err)
	}
	r.failStops = false
	if err := r.provider().recoverSystemdGroups(ctx, ""); err != nil {
		t.Fatal(err)
	}
	r.checkPending(false)
	if _, err := readAggregateMarker(workerDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("completed recovery left a stale marker: %v", err)
	}
	if !slices.Equal(r.stops, []string{group.KeeperUnit, group.Parent, group.KeeperUnit, group.Parent}) {
		t.Fatalf("recovery did not retry both units: %v", r.stops)
	}
}

func TestSystemdPreparationRequiresWritableJournal(t *testing.T) {
	p, r := newSystemdRecoveryTest(t, systemdTestWorker)
	if err := os.WriteFile(filepath.Join(r.cfg.StateDir, systemdRecoveryDir), []byte("blocked"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := p.prepareWorkerSystemdGroup(context.Background(), systemdTestWorker, p.workerStateDir(systemdTestWorker), systemdTestResources, 0); err == nil {
		t.Fatal("preparation succeeded without a writable journal")
	}
	if len(r.commands) != 0 {
		t.Fatalf("host commands ran without a durable record: %v", r.commands)
	}
}
