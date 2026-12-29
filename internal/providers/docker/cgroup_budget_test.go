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
	"github.com/eutelic/runnerhub/internal/images"
	"github.com/eutelic/runnerhub/internal/provider"
)

// budgetDocker fakes the Docker CLI for a cgroupfs daemon whose agent cannot
// write the host cgroup hierarchy, so aggregate groups are budget containers.
type budgetDocker struct {
	t                             *testing.T
	keeperID, sidecarID, nestedID string
	runnerID                      string
	limits                        string // budget read-script output
	inodeOut                      string // budget inode-script output
	readErr                       error
	keeperRunning                 bool
	runnerStopped, runnerGone     bool
	runs, removed                 []string
	placement                     []string
	placementErr                  error
	// names holds containers Docker currently knows by name; a second
	// `docker run` with one of them conflicts, as after a replayed Create.
	names map[string]bool
	// keeperWorker and keeperRole are the budget container's labels.
	keeperWorker, keeperRole string
	keeperInspectErr         error // Docker API error inspecting the budget container
	keeperInspectOnceErr     error
	keeperRmErr              error // Docker error removing the budget container
	// replacementID, when set, is a different container that now holds the
	// budget name; the original keeper ID no longer exists.
	replacementID string
	gone          map[string]bool // container IDs removed so far
	// runnerStates, when set, is consumed by successive runner state
	// inspections (true = running) to model a daemon restart mid-Inspect.
	runnerStates []bool
}

func newBudgetDocker(t *testing.T) *budgetDocker {
	return &budgetDocker{
		t:             t,
		keeperID:      strings.Repeat("a", 64),
		sidecarID:     strings.Repeat("c", 64),
		nestedID:      strings.Repeat("e", 64),
		runnerID:      strings.Repeat("b", 64),
		keeperRunning: true,
		names:         map[string]bool{},
		gone:          map[string]bool{},
		keeperRole:    "budget",
		limits: "==> cgroup.subtree_control\ncpuset cpu io memory pids\n" +
			"==> memory.max\n1073741824\n==> memory.swap.max\n1073741824\n==> cpu.max\n100000 100000\n" +
			"==> memory.current\n104857600\n==> memory.peak\n209715200\n" +
			"==> cpu.stat\nusage_usec 5000\nuser_usec 3000\n==> memory.events\nmax 0\noom 0\noom_kill 0\noom_group_kill 0\n",
	}
}

func (b *budgetDocker) parent() string { return "/runnerhub/" + b.keeperID }

func (b *budgetDocker) Run(_ context.Context, _ string, a ...string) (string, error) {
	joined := strings.Join(a, " ")
	switch a[0] {
	case "context":
		return "tcp://fake", nil
	case "image", "pull":
		return "", nil
	case "version":
		return "28.0.0", nil
	case "info":
		return "2|cgroupfs", nil
	case "rm":
		return b.rm(a[len(a)-1])
	case "create", "run":
		return b.dockerRun(a)
	case "start":
		return "", nil
	case "inspect":
		return b.inspect(a, joined)
	case "exec":
		return b.exec(a, joined)
	case "ps":
		if b.gone[b.sidecarID] {
			return "", nil
		}
		return b.sidecarID + "\n", nil
	case "logs":
		return "", nil
	case "network":
		if a[1] == "ls" {
			return "", nil
		}
	}
	b.t.Fatalf("unexpected docker %v", a)
	return "", nil
}

func (b *budgetDocker) dockerRun(a []string) (string, error) {
	joined := strings.Join(a, " ")
	b.runs = append(b.runs, joined)
	name := ""
	if i := slices.Index(a, "--name"); i >= 0 {
		name = a[i+1]
	}
	if name != "" && b.names[name] {
		return "", errors.New(`Error response from daemon: Conflict. The container name "/` + name + `" is already in use`)
	}
	if name != "" {
		b.names[name] = true
	}
	if strings.HasSuffix(name, "-budget") {
		b.keeperWorker = strings.TrimPrefix(a[slices.Index(a, "--label")+1], "io.runnerhub.worker=")
	}
	switch {
	case strings.Contains(joined, "--entrypoint /bin/bash"):
		return "1001:1001:123", nil
	case strings.HasSuffix(name, "-budget"):
		return "Status: Downloaded newer image\n" + b.keeperID + "\n", nil
	case strings.HasSuffix(name, "-dind") || strings.HasPrefix(name, "runnerhub-cgroup-probe-"):
		return b.sidecarID + "\n", nil
	case name != "":
		return b.runnerID + "\n", nil
	}
	return "", nil // preflight
}

func (b *budgetDocker) rm(target string) (string, error) {
	if target == b.keeperID || strings.HasSuffix(target, "-budget") {
		if b.keeperRmErr != nil {
			return "", b.keeperRmErr
		}
		for name := range b.names {
			if strings.HasSuffix(name, "-budget") {
				delete(b.names, name)
			}
		}
	}
	delete(b.names, target)
	switch target {
	case b.runnerID:
		delete(b.names, "runnerhub-w1")
	case b.sidecarID:
		delete(b.names, "runnerhub-w1-dind")
	}
	b.gone[target] = true
	b.removed = append(b.removed, target)
	return "", nil
}

func (b *budgetDocker) keeperExists() bool {
	for name := range b.names {
		if strings.HasSuffix(name, "-budget") {
			return true
		}
	}
	return false
}

// keeperByID reports whether ref is the original, still existing keeper.
func (b *budgetDocker) keeperByID(ref string) bool {
	return ref == b.keeperID && b.keeperExists() && b.replacementID == ""
}

// addKeeper registers an existing budget container for workerID, as left by
// an earlier agent run.
func (b *budgetDocker) addKeeper(name, workerID string) {
	b.names[name] = true
	b.keeperWorker = workerID
}

func (b *budgetDocker) inspectKeeper(name string) (string, error) {
	if err := b.keeperInspectOnceErr; err != nil {
		b.keeperInspectOnceErr = nil
		return "", err
	}
	if b.keeperInspectErr != nil {
		return "", b.keeperInspectErr
	}
	id := b.keeperID
	switch {
	case b.keeperByID(name):
	case b.names[name] && b.replacementID != "":
		id = b.replacementID
	case !b.names[name]:
		return "", errors.New("Error: No such object: " + name)
	}
	return fmt.Sprintf("%s|%s|%s|%t\n", id, b.keeperRole, b.keeperWorker, b.keeperRunning), nil
}

func (b *budgetDocker) runnerRunning() bool {
	if len(b.runnerStates) > 0 {
		running := b.runnerStates[0]
		b.runnerStates = b.runnerStates[1:]
		return running
	}
	return !b.runnerStopped
}

func (b *budgetDocker) inspect(a []string, joined string) (string, error) {
	switch {
	case strings.Contains(joined, dindStartupLabel):
		name := a[len(a)-1]
		if !b.names[name] {
			return "", errors.New("Error: No such object: " + name)
		}
		if name == "runnerhub-w1-dind" {
			return b.sidecarID + "|dind|w1||" + b.runnerID, nil
		}
		return b.runnerID + "|runner|w1||", nil
	case strings.Contains(joined, "{{.HostConfig.CgroupParent}}"):
		return b.parent() + "\n", nil
	case a[3] == budgetInspectFormat:
		return b.inspectKeeper(a[1])
	case strings.Contains(joined, "io.runnerhub.role"):
		if !b.names[a[1]] {
			return "", errors.New("Error: No such object: " + a[1])
		}
		if a[1] == "runnerhub-w1-dind" {
			return b.sidecarID + "|dind|w1", nil
		}
		return b.runnerID + "|runner|w1", nil
	case strings.Contains(joined, "{{.ID}}") && a[1] == "runnerhub-w1":
		return b.runnerID + "\n", nil
	case strings.Contains(joined, "{{.ID}}"):
		return b.sidecarID + "\n", nil
	case strings.Contains(joined, "io.runnerhub.worker"):
		if (b.runnerGone || b.gone[b.runnerID]) && a[1] == b.runnerID {
			return "", errors.New("Error: No such object: " + a[1])
		}
		return "w1\n", nil
	case strings.Contains(joined, "{{json .State}}") && a[1] == b.runnerID && !b.runnerRunning():
		return `{"Running":false,"Status":"exited","ExitCode":137}`, nil
	case strings.Contains(joined, "{{json .State}}"):
		return `{"Running":true,"Status":"running"}`, nil
	}
	b.t.Fatalf("unexpected docker %v", a)
	return "", nil
}

func (b *budgetDocker) exec(a []string, joined string) (string, error) {
	budgetScript := strings.Contains(joined, budgetReadScript) || strings.Contains(joined, budgetPlacementScript) || strings.Contains(joined, budgetInodeScript)
	if budgetScript && !b.keeperByID(a[1]) {
		// The agent must address the keeper by its recorded ID.
		return "", errors.New("Error response from daemon: No such container: " + a[1])
	}
	switch {
	case strings.Contains(joined, budgetReadScript):
		return b.limits, b.readErr
	case strings.Contains(joined, budgetPlacementScript):
		b.placement = append([]string(nil), a[len(a)-2:]...)
		return "", b.placementErr
	case strings.Contains(joined, budgetInodeScript):
		if a[len(a)-1] != "4242" {
			b.t.Fatalf("inode lookup used %q", a[len(a)-1])
		}
		return b.inodeOut, nil
	case strings.Contains(joined, "docker info"):
		return "", nil
	case strings.Contains(joined, "docker run -d --rm"):
		return b.nestedID + "\n", nil
	case strings.Contains(joined, nestedIdentityScript):
		return "/docker/" + b.nestedID + " 4242\n", nil
	}
	b.t.Fatalf("unexpected docker %v", a)
	return "", nil
}

// readOnlyCgroupRoot looks like a private, read-only cgroup namespace: the
// controllers are listed but cgroup.subtree_control cannot be written.
func readOnlyCgroupRoot(t *testing.T) string {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "cgroup.controllers"), []byte("cpu memory"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(root, "cgroup.subtree_control"), 0o755); err != nil {
		t.Fatal(err)
	}
	return root
}

func newBudgetProvider(t *testing.T, d *budgetDocker) *Provider {
	t.Helper()
	p, err := newWithRunner(Config{
		StateDir: t.TempDir(), CgroupRoot: readOnlyCgroupRoot(t), AllowedImages: []string{"img"},
		DinDImage: images.DefaultDinDImage, AllowPrivilegedWorkers: true, BudgetContainers: true,
	}, d)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestBudgetContainerProbeAdvertisesAggregateWithoutHostCgroupWrites(t *testing.T) {
	d := newBudgetDocker(t)
	d.inodeOut = budgetCgroupMount + "/" + d.sidecarID + "/docker/" + d.nestedID + "\n"
	p := newBudgetProvider(t, d)
	caps, err := p.Capabilities(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !caps.Features[aggregateResourceFeature] || caps.Labels["docker.aggregate-mode"] != budgetContainerDriver {
		t.Fatalf("budget-container aggregate not advertised: %+v %+v", caps.Features, caps.Labels)
	}
	if reason := caps.Labels["docker.aggregate-fallback-reason"]; reason != "" {
		t.Fatalf("unexpected fallback reason %q", reason)
	}
	for _, run := range d.runs[:2] {
		if !strings.Contains(run, "--label io.runnerhub.cgroup-probe="+probePrefix+p.probeSuffix()+" ") {
			t.Fatalf("probe missing ownership label: %s", run)
		}
	}
	budget := d.runs[0]
	for _, want := range []string{
		"--privileged", "--cgroupns private", "--network none", "--read-only", "--oom-score-adj -1000", "--pids-limit -1",
		"--cgroup-parent /runnerhub ", "--cpus 1.000", "--memory 1073741824", "--entrypoint /bin/sh " + images.DefaultDinDImage,
	} {
		if !strings.Contains(budget, want) {
			t.Fatalf("budget container %q missing %q", budget, want)
		}
	}
	for _, forbidden := range []string{"/sys/fs/cgroup:", "SYS_ADMIN", "--mount", "-v "} {
		if strings.Contains(budget, forbidden) {
			t.Fatalf("budget container %q must not use %q", budget, forbidden)
		}
	}
	if !strings.Contains(d.runs[1], "--cgroup-parent "+d.parent()+" --cgroupns private") {
		t.Fatalf("probe sidecar not below the budget cgroup: %s", d.runs[1])
	}
	// The probe sidecar must be removed before its budget parent.
	if len(d.removed) != 2 || d.removed[0] != d.sidecarID || d.removed[1] != d.keeperID {
		t.Fatalf("probe cleanup order=%v", d.removed)
	}
}

func TestBudgetContainerProbeFailsClosed(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(*budgetDocker)
		want   string
	}{
		{"nested cgroup outside the budget", func(d *budgetDocker) {
			d.inodeOut = budgetCgroupMount + "/" + strings.Repeat("f", 64) + "/docker/" + d.nestedID + "\n"
		}, "nested_cgroup_not_contained"},
		{"nested cgroup missing", func(d *budgetDocker) { d.inodeOut = "" }, "nested_cgroup_not_contained"},
		{"unbounded swap", func(d *budgetDocker) {
			d.limits = strings.Replace(d.limits, "==> memory.swap.max\n1073741824", "==> memory.swap.max\nmax", 1)
		}, "parent_limits_unverified"},
		{"memory limit above request", func(d *budgetDocker) {
			d.limits = strings.Replace(d.limits, "==> memory.max\n1073741824", "==> memory.max\n2147483648", 1)
		}, "parent_limits_unverified"},
		{"cpu unbounded", func(d *budgetDocker) {
			d.limits = strings.Replace(d.limits, "100000 100000", "max 100000", 1)
		}, "parent_limits_unverified"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := newBudgetDocker(t)
			d.inodeOut = budgetCgroupMount + "/" + d.sidecarID + "/docker/" + d.nestedID + "\n"
			tc.mutate(d)
			caps, err := newBudgetProvider(t, d).Capabilities(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if caps.Features[aggregateResourceFeature] || caps.Labels["docker.aggregate-fallback-reason"] != tc.want {
				t.Fatalf("features=%v labels=%v, want fallback %q", caps.Features, caps.Labels, tc.want)
			}
			if got := d.removed[len(d.removed)-1]; got != d.keeperID {
				t.Fatalf("budget container not removed last: %v", d.removed)
			}
		})
	}
}

func TestBudgetContainerFallbackReasonExplainsBothModes(t *testing.T) {
	d := newBudgetDocker(t)
	d.limits = "==> cgroup.subtree_control\n\n" // keeper never delegates controllers
	p := newBudgetProvider(t, d)
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // skip the delegation wait
	_, reason := p.prepareProbeCgroupFSGroup(ctx, "x1", core.Resources{CPUMillis: 1000, MemoryBytes: 1 << 30})
	if !strings.HasPrefix(reason, "parent_creation_failed (enable root controllers cgroup.subtree_control: errno ") ||
		!strings.HasSuffix(reason, "; budget_container_failed (delegate budget controllers)") {
		t.Fatalf("reason=%q", reason)
	}
	if !slices.Equal(d.removed, []string{d.keeperID}) {
		t.Fatalf("failed budget container not removed: %v", d.removed)
	}
	if got := budgetFailureReason(&aggregateParentError{stage: "start budget container", err: errors.New("daemon said /secret/path")}); got != "budget_container_failed (start budget container)" {
		t.Fatalf("budget reason leaked daemon output: %q", got)
	}
}

func enableBudgetMode(p *Provider) {
	p.aggregate.mu.Lock()
	p.aggregate.checked, p.aggregate.supported, p.aggregate.budget = true, true, true
	p.aggregate.version, p.aggregate.driver = "2", "cgroupfs"
	p.aggregate.mu.Unlock()
}

func TestBudgetContainerWorkerLifecycle(t *testing.T) {
	d := newBudgetDocker(t)
	p := newBudgetProvider(t, d)
	enableBudgetMode(p)
	ctx := context.Background()
	spec := provider.WorkerSpec{
		WorkerID: "w1", PoolID: "p1", RunnerName: "r1", JITConfig: "jit", Image: "img",
		Isolation: core.IsolationContainerDinD, AggregateResources: true,
		Resources: core.Resources{CPUMillis: 1000, MemoryBytes: 1 << 30},
	}
	h, err := p.Create(ctx, spec)
	if err != nil {
		t.Fatal(err)
	}
	if h.ProviderID != d.runnerID {
		t.Fatalf("handle=%+v", h)
	}
	budgetAt, runnerAt, dindAt := -1, -1, -1
	for i, run := range d.runs {
		switch {
		case strings.Contains(run, "--name runnerhub-w1-budget"):
			budgetAt = i
			if !strings.Contains(run, "io.runnerhub.worker=w1") || !strings.Contains(run, "io.runnerhub.role=budget") || !strings.Contains(run, "io.runnerhub.pool=p1") {
				t.Fatalf("budget container labels: %s", run)
			}
		case strings.Contains(run, "--name runnerhub-w1-dind"):
			dindAt = i
			if !strings.Contains(run, "--cgroupns private") {
				t.Fatalf("budget-mode sidecar must request a private cgroup namespace: %s", run)
			}
		case strings.Contains(run, "--name runnerhub-w1 "):
			runnerAt = i
		default:
			continue
		}
		if i != budgetAt && !strings.Contains(run, "--cgroup-parent "+d.parent()) {
			t.Fatalf("outer container not below the budget cgroup: %s", run)
		}
	}
	if budgetAt < 0 || runnerAt < budgetAt || dindAt < runnerAt {
		t.Fatalf("start order budget=%d runner=%d dind=%d: %v", budgetAt, runnerAt, dindAt, d.runs)
	}
	if !slices.Equal(d.placement, []string{d.runnerID, d.sidecarID}) {
		t.Fatalf("placement verified for %v", d.placement)
	}
	group, ok := p.workerAggregateGroup("w1")
	if !ok || group.Driver != budgetContainerDriver || group.Parent != d.parent() || group.Container != "runnerhub-w1-budget" {
		t.Fatalf("marker=%+v ok=%v", group, ok)
	}

	st, err := p.Inspect(ctx, h)
	if err != nil {
		t.Fatal(err)
	}
	if st.State != core.WorkerReady || st.Usage == nil || !st.Usage.AggregateResources || st.Usage.MemoryBytes != 100<<20 || st.Usage.EnvelopeMemoryBytes != 200<<20 {
		t.Fatalf("inspect=%+v usage=%+v", st, st.Usage)
	}

	// Usage is telemetry: the first failed read while Docker still runs the
	// budget container reports the running worker Ready (the agent turns any
	// Inspect error into a failed command, which fails the worker), with
	// usage marked unavailable rather than substituted.
	d.readErr = errors.New("exec hiccup")
	st, err = p.Inspect(ctx, h)
	if err != nil || st.State != core.WorkerReady || st.Usage != nil || !strings.Contains(st.SafeDetail, "usage sample unavailable") {
		t.Fatalf("transient inspect=%+v err=%v", st, err)
	}
	if !p.aggregateBudgetMode() {
		t.Fatal("transient read disabled aggregate groups")
	}
	// Past the grace period the worker is reported degraded, still Ready.
	p.aggregate.mu.Lock()
	p.aggregate.readFailures["w1"] = time.Now().Add(-budgetReadGrace - time.Second)
	p.aggregate.mu.Unlock()
	st, err = p.Inspect(ctx, h)
	if err != nil || st.State != core.WorkerReady || st.Usage != nil || !strings.Contains(st.SafeDetail, "unavailable for over 5m") {
		t.Fatalf("degraded inspect=%+v err=%v", st, err)
	}
	// A Docker API error inspecting the budget container is not proof the
	// container is gone.
	d.keeperInspectErr = errors.New("Cannot connect to the Docker daemon")
	st, err = p.Inspect(ctx, h)
	if err != nil || st.State != core.WorkerReady {
		t.Fatalf("budget inspect API error: state=%+v err=%v", st, err)
	}
	d.keeperInspectErr = nil
	// A successful read clears the failure and restores usage.
	d.readErr = nil
	if st, err = p.Inspect(ctx, h); err != nil || st.Usage == nil {
		t.Fatalf("recovered inspect=%+v err=%v", st, err)
	}
	d.readErr = errors.New("exec hiccup")
	if !p.aggregateBudgetMode() {
		t.Fatal("degraded read disabled aggregate groups")
	}
	d.keeperRunning = false
	st, err = p.Inspect(ctx, h)
	if err != nil || st.State != core.WorkerFailed || st.SafeDetail != "aggregate resource group unavailable" {
		t.Fatalf("lost budget container: state=%+v err=%v", st, err)
	}
	if p.aggregateBudgetMode() {
		t.Fatal("aggregate groups stayed enabled after the budget container disappeared")
	}

	d.removed = nil
	if err := p.Delete(ctx, h); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(d.removed, []string{d.sidecarID, d.runnerID, d.keeperID}) {
		t.Fatalf("delete order=%v, want sidecar, runner, then budget container by ID", d.removed)
	}
}

func budgetSpec() provider.WorkerSpec {
	return provider.WorkerSpec{
		WorkerID: "w1", PoolID: "p1", RunnerName: "r1", JITConfig: "jit", Image: "img",
		Isolation: core.IsolationContainerDinD, AggregateResources: true,
		Resources: core.Resources{CPUMillis: 1000, MemoryBytes: 1 << 30},
	}
}

func TestBudgetCreateReplayReusesOwnedBudgetContainer(t *testing.T) {
	d := newBudgetDocker(t)
	p := newBudgetProvider(t, d)
	enableBudgetMode(p)
	ctx := context.Background()
	first, err := p.Create(ctx, budgetSpec())
	if err != nil {
		t.Fatal(err)
	}
	// The agent crashed after start, before acknowledging: the control plane
	// replays Create while the budget, runner and sidecar all still exist.
	d.removed, d.runs = nil, nil
	// The production agent is root; this non-root test cannot rewrite the
	// read-only fallback-mode JIT secret without relaxing it first.
	if err := os.Chmod(filepath.Join(p.cfg.StateDir, "workers", "w1", "jitconfig"), 0o600); err != nil {
		t.Fatal(err)
	}
	again, err := p.Create(ctx, budgetSpec())
	if err != nil {
		t.Fatal(err)
	}
	if again != first {
		t.Fatalf("replayed handle=%+v, want %+v", again, first)
	}
	if len(d.removed) != 0 {
		t.Fatalf("replay removed %v", d.removed)
	}
	for _, run := range d.runs {
		if strings.Contains(run, "--name runnerhub-w1-budget") {
			t.Fatalf("replay started a second budget container: %s", run)
		}
	}
	if group, ok := p.workerAggregateGroup("w1"); !ok || group.Parent != d.parent() {
		t.Fatalf("replayed marker=%+v ok=%v", group, ok)
	}

	// A container that holds the name but is not this worker's budget
	// container is neither reused nor removed.
	for _, foreign := range []struct{ role, worker string }{{"budget", "w2"}, {"", "w1"}} {
		d2 := newBudgetDocker(t)
		d2.addKeeper("runnerhub-w1-budget", foreign.worker)
		d2.keeperRole = foreign.role
		p2 := newBudgetProvider(t, d2)
		enableBudgetMode(p2)
		if _, err := p2.Create(ctx, budgetSpec()); err == nil || !strings.Contains(err.Error(), "budget container name in use") {
			t.Fatalf("foreign %+v: err=%v", foreign, err)
		}
		if len(d2.removed) != 0 || len(d2.runs) != 0 {
			t.Fatalf("foreign %+v: removed=%v runs=%v", foreign, d2.removed, d2.runs)
		}
	}
}

func TestBudgetDeleteKeepsStateWhenBudgetRemovalFails(t *testing.T) {
	d := newBudgetDocker(t)
	p := newBudgetProvider(t, d)
	enableBudgetMode(p)
	ctx := context.Background()
	h, err := p.Create(ctx, budgetSpec())
	if err != nil {
		t.Fatal(err)
	}
	stateDir := filepath.Join(p.cfg.StateDir, "workers", "w1")
	d.keeperRmErr = errors.New("daemon busy")
	if err := p.Delete(ctx, h); err == nil {
		t.Fatal("delete reported success with the budget container still present")
	}
	if _, ok := p.workerAggregateGroup("w1"); !ok {
		t.Fatalf("budget marker discarded after failed removal")
	}
	if _, err := os.Stat(stateDir); err != nil {
		t.Fatalf("state dir removed after failed budget removal: %v", err)
	}
	// The retried delete finds the marker and finishes the job.
	d.keeperRmErr, d.removed = nil, nil
	if err := p.Delete(ctx, h); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(d.removed, d.keeperID) {
		t.Fatalf("retried delete removed %v", d.removed)
	}
	if _, err := os.Stat(stateDir); !os.IsNotExist(err) {
		t.Fatalf("state dir kept after successful delete: %v", err)
	}
	// An inspect error before removal also fails the delete.
	d2 := newBudgetDocker(t)
	p2 := newBudgetProvider(t, d2)
	enableBudgetMode(p2)
	h2, err := p2.Create(ctx, budgetSpec())
	if err != nil {
		t.Fatal(err)
	}
	d2.keeperInspectErr = errors.New("Cannot connect to the Docker daemon")
	if err := p2.Delete(ctx, h2); err == nil {
		t.Fatal("delete succeeded without confirming the budget container")
	}
}

func TestBudgetInspectRechecksRunnerAfterBudgetLookup(t *testing.T) {
	for _, tc := range []struct {
		name         string
		mutate       func(*budgetDocker)
		runnerStates []bool
		wantFailed   bool
	}{
		// Docker API error on the budget container: transient, never lost.
		{"budget inspect api error", func(d *budgetDocker) {
			d.keeperInspectErr = errors.New("error during connect: EOF")
		}, nil, false},
		// Runner seen running, then the daemon restarts: the budget container
		// is stopped and the re-check finds the runner stopped too.
		{"daemon restart mid inspect", func(d *budgetDocker) { d.keeperRunning = false }, []bool{true, false}, false},
		// Confirmed gone while the runner keeps running: containment lost.
		{"budget gone runner running", func(d *budgetDocker) { delete(d.names, "runnerhub-w1-budget") }, []bool{true, true}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := newBudgetDocker(t)
			p := newBudgetProvider(t, d)
			enableBudgetMode(p)
			ctx := context.Background()
			h, err := p.Create(ctx, budgetSpec())
			if err != nil {
				t.Fatal(err)
			}
			d.readErr = errors.New("container is not running")
			tc.mutate(d)
			d.runnerStates = tc.runnerStates
			st, err := p.Inspect(ctx, h)
			if err != nil {
				t.Fatalf("inspect error %v", err)
			}
			lost := st.State == core.WorkerFailed && st.SafeDetail == "aggregate resource group unavailable"
			if lost != tc.wantFailed || p.aggregateBudgetMode() == tc.wantFailed {
				t.Fatalf("state=%+v budget mode=%v, want lost=%v", st, p.aggregateBudgetMode(), tc.wantFailed)
			}
		})
	}
}

// relaxJIT lets this non-root test rewrite the read-only fallback-mode JIT
// secret on a replayed Create; the production agent is root.
func relaxJIT(t *testing.T, p *Provider) {
	t.Helper()
	if err := os.Chmod(filepath.Join(p.cfg.StateDir, "workers", "w1", "jitconfig"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestBudgetCreateReplayKeepsResourcesForDelete(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(*budgetDocker)
	}{
		{"keeper inspect fails", func(d *budgetDocker) { d.keeperInspectErr = errors.New("daemon busy") }},
		{"delegation read fails", func(d *budgetDocker) { d.readErr = errors.New("exec hiccup") }},
		{"limit verification fails", func(d *budgetDocker) {
			d.limits = strings.Replace(d.limits, "==> memory.swap.max\n1073741824", "==> memory.swap.max\nmax", 1)
		}},
		{"placement check fails", func(d *budgetDocker) { d.placementErr = errors.New("invalid placement") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := newBudgetDocker(t)
			p := newBudgetProvider(t, d)
			enableBudgetMode(p)
			if _, err := p.Create(context.Background(), budgetSpec()); err != nil {
				t.Fatal(err)
			}
			tc.mutate(d)
			d.removed = nil
			relaxJIT(t, p)
			ctx, cancel := context.WithCancel(context.Background())
			cancel() // a single delegation read, no waiting
			h, err := p.Create(ctx, budgetSpec())
			if err == nil || h.ProviderID != workerCleanupPrefix+"w1" {
				t.Fatalf("replay handle=%+v err=%v, want cleanup handle with error", h, err)
			}
			if len(d.removed) != 0 {
				t.Fatalf("replay failure removed %v", d.removed)
			}
			if group, ok := p.workerAggregateGroup("w1"); !ok || group.budgetID() != d.keeperID {
				t.Fatalf("replay failure lost the marker: %+v ok=%v", group, ok)
			}
			if d.placementErr == nil && !p.aggregateBudgetMode() {
				t.Fatal("transient replay failure disabled aggregate groups")
			}
			d.keeperInspectErr = nil
			if err := p.Delete(context.Background(), h); err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(d.removed, []string{d.sidecarID, d.runnerID, d.keeperID}) {
				t.Fatalf("cleanup order=%v, want sidecar, runner, keeper", d.removed)
			}
		})
	}
}

func TestBudgetCreateReplayRejectsKeeperReplacement(t *testing.T) {
	d := newBudgetDocker(t)
	p := newBudgetProvider(t, d)
	enableBudgetMode(p)
	ctx := t.Context()
	if _, err := p.Create(ctx, budgetSpec()); err != nil {
		t.Fatal(err)
	}
	relaxJIT(t, p)
	d.replacementID = strings.Repeat("d", 64)
	h, err := p.Create(ctx, budgetSpec())
	if err == nil || h.ProviderID != workerCleanupPrefix+"w1" {
		t.Fatalf("replacement replay handle=%+v err=%v", h, err)
	}
	if group, ok := p.workerAggregateGroup("w1"); !ok || group.budgetID() != d.keeperID {
		t.Fatalf("replay changed the recorded keeper: %+v ok=%v", group, ok)
	}
	// Retrying deletion after the marker has been removed must still leave
	// the replacement alone.
	for range 2 {
		if err := p.Delete(ctx, h); err != nil {
			t.Fatal(err)
		}
	}
	if !slices.Equal(d.removed, []string{d.sidecarID, d.runnerID}) || !d.keeperExists() {
		t.Fatalf("cleanup touched the replacement: removed=%v", d.removed)
	}
}

func TestFirstBudgetCreateFailureReturnsCleanupHandle(t *testing.T) {
	d := newBudgetDocker(t)
	d.limits = strings.Replace(d.limits, "==> memory.swap.max\n1073741824", "==> memory.swap.max\nmax", 1)
	p := newBudgetProvider(t, d)
	enableBudgetMode(p)
	h, err := p.Create(t.Context(), budgetSpec())
	if err == nil || h.ProviderID != workerCleanupPrefix+"w1" {
		t.Fatalf("first create handle=%+v err=%v", h, err)
	}
	if err := p.Delete(t.Context(), h); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(d.removed, []string{d.keeperID}) {
		t.Fatalf("cleanup removed %v, want only the keeper", d.removed)
	}
}

func TestBudgetKeeperIsAddressedByRecordedID(t *testing.T) {
	d := newBudgetDocker(t)
	p := newBudgetProvider(t, d)
	enableBudgetMode(p)
	ctx := context.Background()
	h, err := p.Create(ctx, budgetSpec())
	if err != nil {
		t.Fatal(err)
	}
	// The original keeper is gone and an owned, running container with the
	// same name and labels took its place. Reads by name would succeed and
	// mask the loss; by the recorded ID they fail and the loss is confirmed.
	d.replacementID = strings.Repeat("d", 64)
	st, err := p.Inspect(ctx, h)
	if err != nil || st.State != core.WorkerFailed || st.SafeDetail != "aggregate resource group unavailable" {
		t.Fatalf("replaced keeper: state=%+v err=%v", st, err)
	}
	if p.aggregateBudgetMode() {
		t.Fatal("aggregate groups stayed enabled after the original keeper was lost")
	}
	d.removed = nil
	if err := p.Delete(ctx, h); err != nil {
		t.Fatal(err)
	}
	if slices.Contains(d.removed, d.replacementID) || slices.Contains(d.removed, "runnerhub-w1-budget") {
		t.Fatalf("delete touched the replacement: %v", d.removed)
	}
}

func TestDeleteWithoutStateRetriesFailedBudgetRemoval(t *testing.T) {
	d := newBudgetDocker(t)
	d.runnerGone = true // the runner's labels are gone; the sidecar's remain
	d.addKeeper("runnerhub-w1-budget", "w1")
	p := newBudgetProvider(t, d)
	enableBudgetMode(p)
	h := provider.WorkerHandle{ProviderID: d.runnerID}
	d.keeperRmErr = errors.New("daemon busy")
	if err := p.Delete(context.Background(), h); err == nil {
		t.Fatal("delete reported success with the budget container still present")
	}
	if !d.gone[d.sidecarID] {
		t.Fatalf("sidecar not removed first: %v", d.removed)
	}
	// The sidecar that carried the worker label is gone; the retry must
	// still find the worker and finish.
	d.keeperRmErr, d.removed = nil, nil
	if err := p.Delete(context.Background(), h); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(d.removed, d.keeperID) {
		t.Fatalf("retried delete removed %v, want the budget container", d.removed)
	}
	if _, err := os.Stat(filepath.Join(p.cfg.StateDir, "workers", "w1")); !os.IsNotExist(err) {
		t.Fatalf("identity state left after successful delete: %v", err)
	}
}

func TestFlagOffLegacyDeleteIgnoresBudgetLookupError(t *testing.T) {
	d := newBudgetDocker(t)
	d.runnerGone = true
	d.keeperInspectErr = errors.New("Cannot connect to the Docker daemon")
	p := newBudgetProvider(t, d)
	p.cfg.BudgetContainers = false
	p.aggregate.mu.Lock()
	p.aggregate.checked, p.aggregate.driver = true, "cgroupfs"
	p.aggregate.mu.Unlock()
	if err := p.Delete(context.Background(), provider.WorkerHandle{ProviderID: d.runnerID}); err != nil {
		t.Fatalf("flag-off legacy delete failed on a best-effort lookup: %v", err)
	}
	if !slices.Equal(d.removed, []string{d.sidecarID, d.runnerID}) {
		t.Fatalf("removed=%v", d.removed)
	}
	// With the opt-in on, the same lookup error keeps the delete retryable.
	d2 := newBudgetDocker(t)
	d2.runnerGone = true
	d2.keeperInspectErr = d.keeperInspectErr
	p2 := newBudgetProvider(t, d2)
	p2.aggregate.mu.Lock()
	p2.aggregate.checked, p2.aggregate.driver = true, "cgroupfs"
	p2.aggregate.mu.Unlock()
	if err := p2.Delete(context.Background(), provider.WorkerHandle{ProviderID: d2.runnerID}); err == nil {
		t.Fatal("opt-in delete ignored an unconfirmed budget container")
	}
}

func TestFlagOffLegacyDeleteWithUnwritableState(t *testing.T) {
	d := newBudgetDocker(t)
	p := newBudgetProvider(t, d)
	p.cfg.BudgetContainers = false
	// A regular file at workers makes it impossible to create a mapping,
	// regardless of the test process's filesystem privileges.
	if err := os.WriteFile(filepath.Join(p.cfg.StateDir, "workers"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := p.Delete(t.Context(), provider.WorkerHandle{ProviderID: d.runnerID}); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(d.removed, []string{d.sidecarID, d.runnerID}) {
		t.Fatalf("removed=%v, want sidecar then runner", d.removed)
	}
}

func TestBudgetInspectAfterDaemonRestartKeepsAggregateEnabled(t *testing.T) {
	d := newBudgetDocker(t)
	p := newBudgetProvider(t, d)
	enableBudgetMode(p)
	ctx := context.Background()
	h, err := p.Create(ctx, provider.WorkerSpec{
		WorkerID: "w1", PoolID: "p1", RunnerName: "r1", JITConfig: "jit", Image: "img",
		Isolation: core.IsolationContainerDinD, AggregateResources: true,
		Resources: core.Resources{CPUMillis: 1000, MemoryBytes: 1 << 30},
	})
	if err != nil {
		t.Fatal(err)
	}
	// A daemon restart stops the runner, sidecar and budget container
	// together: the budget read fails, but nothing is left uncontained.
	d.runnerStopped, d.keeperRunning = true, false
	d.readErr = errors.New("container is not running")
	st, err := p.Inspect(ctx, h)
	if err != nil {
		t.Fatal(err)
	}
	if st.State != core.WorkerFailed || st.SafeDetail == "aggregate resource group unavailable" || st.ExitCode == nil || *st.ExitCode != 137 {
		t.Fatalf("stopped worker reported as lost containment: %+v", st)
	}
	if !p.aggregateBudgetMode() {
		t.Fatal("daemon restart flapped the host to legacy x2 accounting")
	}
}

func TestDeleteReleasesBudgetContainerWithoutRunnerOrState(t *testing.T) {
	for _, tc := range []struct {
		name         string
		keeperWorker string // "" = no container with the budget name
		keeperRole   string
		wantRemoved  bool
	}{
		{"owned budget container", "w1", "budget", true},
		{"no budget container", "", "budget", false},
		{"other worker's container", "w2", "budget", false},
		{"non-budget container", "w1", "dind", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := newBudgetDocker(t)
			d.runnerGone = true
			if tc.keeperWorker != "" {
				d.addKeeper("runnerhub-w1-budget", tc.keeperWorker)
			}
			d.keeperRole = tc.keeperRole
			p := newBudgetProvider(t, d)
			p.aggregate.mu.Lock()
			p.aggregate.checked, p.aggregate.driver = true, "cgroupfs" // opt-in off
			p.aggregate.mu.Unlock()
			if err := p.Delete(context.Background(), provider.WorkerHandle{ProviderID: d.runnerID}); err != nil {
				t.Fatal(err)
			}
			want := []string{d.sidecarID, d.runnerID}
			if tc.wantRemoved {
				// Named via the sidecar's worker label, removed by ID.
				want = append(want, d.keeperID)
			}
			if !slices.Equal(d.removed, want) {
				t.Fatalf("removed=%v, want %v", d.removed, want)
			}
		})
	}
}

func TestBudgetMarkerValidationAndPendingCleanup(t *testing.T) {
	d := newBudgetDocker(t)
	p := newBudgetProvider(t, d)
	dir := filepath.Join(p.cfg.StateDir, "workers", "w1")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	id := strings.Repeat("a", 64)
	for _, tc := range []struct {
		group aggregateGroup
		ok    bool
	}{
		{aggregateGroup{Driver: budgetContainerDriver, Container: "runnerhub-w1-budget"}, true},
		{aggregateGroup{Driver: budgetContainerDriver, Container: "runnerhub-w1-budget", Parent: "/runnerhub/" + id, RelativePath: "runnerhub/" + id}, true},
		{aggregateGroup{Driver: budgetContainerDriver, Container: "runnerhub-w1-budget", Parent: "/runnerhub/" + id, RelativePath: "runnerhub/other"}, false},
		{aggregateGroup{Driver: budgetContainerDriver, Container: "runnerhub-w1-budget", Parent: "/docker/" + id, RelativePath: "docker/" + id}, false},
		{aggregateGroup{Driver: budgetContainerDriver, Container: "agent; rm -rf /", Parent: "/runnerhub/" + id, RelativePath: "runnerhub/" + id}, false},
		{aggregateGroup{Driver: budgetContainerDriver, Container: "runnerhub-agent"}, false},
	} {
		if err := writeAggregateMarker(dir, tc.group); err != nil {
			t.Fatal(err)
		}
		if _, ok := p.workerAggregateGroup("w1"); ok != tc.ok {
			t.Fatalf("group %+v valid=%v, want %v", tc.group, ok, tc.ok)
		}
	}
	// A marker persisted before `docker run` returned still removes the
	// budget container by name, and is not treated as an aggregate parent.
	if err := writeAggregateMarker(dir, aggregateGroup{Driver: budgetContainerDriver, Container: "runnerhub-w1-budget"}); err != nil {
		t.Fatal(err)
	}
	if parent := p.workerCgroupParent("w1"); parent != "" {
		t.Fatalf("pending marker produced cgroup parent %q", parent)
	}
	d.addKeeper("runnerhub-w1-budget", "w1")
	if err := p.cleanupAggregateResourceGroup("w1"); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(d.removed, []string{d.keeperID}) {
		t.Fatalf("pending budget container not removed: %v", d.removed)
	}
	// Without any local marker, every cgroupfs host still removes the
	// deterministic budget container, even with budget mode off.
	if err := os.Remove(filepath.Join(dir, "aggregate-cgroup.json")); err != nil {
		t.Fatal(err)
	}
	p.aggregate.mu.Lock()
	p.aggregate.checked, p.aggregate.driver = true, "cgroupfs"
	p.aggregate.mu.Unlock()
	d.removed = nil
	d.addKeeper("runnerhub-w1-budget", "w1")
	if err := p.cleanupAggregateResourceGroup("w1"); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(d.removed, []string{d.keeperID}) {
		t.Fatalf("budget container without marker not removed: %v", d.removed)
	}
}

func TestParseBudgetFiles(t *testing.T) {
	files := parseBudgetFiles("==> cpu.max\n500000 100000\n==> cpu.stat\nusage_usec 7\nuser_usec 3\n\n==> memory.events\noom_kill 0\n")
	if files["cpu.max"] != "500000 100000\n" || files["cpu.stat"] != "usage_usec 7\nuser_usec 3\n\n" || files["memory.events"] != "oom_kill 0\n\n" {
		t.Fatalf("files=%q", files)
	}
	if _, ok := files["memory.swap.max"]; ok {
		t.Fatal("absent file reported present")
	}
	if got, err := cpuUsageUsec(files["cpu.stat"]); err != nil || got != 7 {
		t.Fatalf("usage=%d err=%v", got, err)
	}
	if files := parseBudgetFiles("stray\n==> ../etc/passwd\nroot\n"); len(files) != 0 {
		t.Fatalf("unexpected sections %q", files)
	}
}
