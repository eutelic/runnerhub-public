package docker

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/images"
	"github.com/eutelic/runnerhub/internal/provider"
)

const aggregateResourceFeature = "aggregateResourceGroups"

var errAggregateControllersUnavailable = errors.New("cgroup does not expose cpu and memory controllers")

type aggregateParentError struct {
	stage string
	err   error
}

func (e *aggregateParentError) Error() string { return e.stage + ": " + e.err.Error() }
func (e *aggregateParentError) Unwrap() error { return e.err }

func aggregateParentFailureReason(err error) string {
	const reason = "parent_creation_failed"
	var parentErr *aggregateParentError
	if !errors.As(err, &parentErr) {
		return reason
	}
	// The stage is a fixed label. Never publish absolute paths or Docker/systemd output.
	stage := parentErr.stage
	var pathErr *os.PathError
	if errors.As(err, &pathErr) {
		switch file := filepath.Base(pathErr.Path); file {
		case "cgroup.controllers", "cgroup.subtree_control", "cpu.max", "memory.max", "memory.oom.group":
			stage += " " + file
		}
	}
	var errno syscall.Errno
	switch {
	case errors.As(err, &errno):
		return fmt.Sprintf("%s (%s: errno %d, %s)", reason, stage, errno, errno.Error())
	case errors.Is(err, errAggregateControllersUnavailable):
		return fmt.Sprintf("%s (%s: cpu or memory controller unavailable)", reason, stage)
	default:
		return fmt.Sprintf("%s (%s)", reason, stage)
	}
}

type aggregateState struct {
	mu        sync.Mutex
	checked   bool
	supported bool
	version   string
	driver    string
	reason    string
	// budget selects budget-container groups on cgroupfs hosts whose agent
	// cannot write the host cgroup hierarchy (see cgroup_budget.go).
	budget bool
	cpu    map[string]cpuUsageSample
	// readFailures records when consecutive aggregate reads of a running,
	// still-enforced budget container started failing.
	readFailures map[string]time.Time
}

type cpuUsageSample struct {
	usageUsec int64
	at        time.Time
}

type aggregateGroup struct {
	Driver       string `json:"driver"`
	Parent       string `json:"parent"`
	RelativePath string `json:"relativePath"`
	KeeperUnit   string `json:"keeperUnit,omitempty"`
	// Container names the budget container of a budget-container group.
	Container string `json:"container,omitempty"`
	// Worker identifies the budget container owner or the systemd worker state directory.
	Worker       string `json:"worker,omitempty"`
	SystemdToken string `json:"systemdToken,omitempty"`
	// recovered indicates a replayed Create reused the worker's group.
	// It is never persisted.
	recovered bool
}

type aggregateProbeResult struct {
	supported               bool
	version, driver, reason string
	budget                  bool
}

func newAggregateState() *aggregateState {
	return &aggregateState{cpu: map[string]cpuUsageSample{}, readFailures: map[string]time.Time{}}
}

func (p *Provider) aggregateResourceGroupCapabilities(ctx context.Context) (supported bool, version, driver, reason string) {
	p.aggregate.mu.Lock()
	defer p.aggregate.mu.Unlock()
	if p.aggregate.checked {
		return p.aggregate.supported, p.aggregate.version, p.aggregate.driver, p.aggregate.reason
	}
	p.aggregate.checked = true
	r := p.probeAggregateResourceGroups(ctx)
	p.aggregate.supported, p.aggregate.version, p.aggregate.driver, p.aggregate.reason = r.supported, r.version, r.driver, r.reason
	p.aggregate.budget = r.supported && r.budget
	return p.aggregate.supported, p.aggregate.version, p.aggregate.driver, p.aggregate.reason
}

// aggregateBudgetMode reports whether verified aggregate groups on this host
// are budget containers rather than agent-managed host cgroups.
func (p *Provider) aggregateBudgetMode() bool {
	p.aggregate.mu.Lock()
	defer p.aggregate.mu.Unlock()
	return p.aggregate.supported && p.aggregate.budget
}

func (p *Provider) disableAggregateResourceGroups() {
	p.aggregate.mu.Lock()
	p.aggregate.checked = true
	p.aggregate.supported = false
	p.aggregate.reason = "runtime_containment_lost"
	p.aggregate.mu.Unlock()
}

const probePrefix = "runnerhub-cgroup-probe-"

// Scope probe ownership to one agent even when several share a daemon.
func (p *Provider) probeSuffix() string {
	owner := p.cfg.HostID
	if owner == "" {
		owner = p.cfg.StateDir
	}
	return fmt.Sprintf("%x", sha256.Sum256([]byte(owner)))[:20]
}

// Docker filters by the exact ownership label. Check names as well, and
// remove immutable IDs in dependency order, never a replacement by name.
func (p *Provider) sweepProbes(ctx context.Context, name string) error {
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), dindCleanupTimeout)
	defer cancel()
	out, err := p.run.Run(cleanup, p.cfg.DockerBinary, "ps", "-a", "--no-trunc", "--filter", "label=io.runnerhub.cgroup-probe="+name, "--format", "{{.ID}}|{{.Names}}")
	if err != nil {
		return err
	}
	ids := map[string]string{}
	for _, line := range strings.Split(out, "\n") {
		id, container, ok := strings.Cut(strings.TrimSpace(line), "|")
		if ok && detachedContainerIDPattern.MatchString(id) {
			ids[container] = id
		}
	}
	if err := p.removeWorkerContainer(cleanup, ids[name]); err != nil {
		return err
	}
	return p.removeWorkerContainer(cleanup, ids[budgetContainerName(name)])
}

func (p *Provider) cleanupProbeGroup(ctx context.Context, group aggregateGroup) error {
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), dindCleanupTimeout)
	defer cancel()
	return p.cleanupAggregateGroup(cleanup, group)
}

func (p *Provider) probeAggregateResourceGroups(ctx context.Context) aggregateProbeResult {
	suffix := p.probeSuffix()
	name := probePrefix + suffix
	sweepErr := p.sweepProbes(ctx, name)
	recoveryErr := p.recoverSystemdGroups(ctx, "")
	if recoveryErr != nil {
		log.Printf("docker: recover pending systemd aggregate groups: %s", sanitizeDiagnostics(recoveryErr.Error()))
	}
	if sweepErr != nil {
		return aggregateProbeResult{reason: probeCleanupReason("", sweepErr)}
	}
	if !p.cfg.AllowPrivilegedWorkers {
		return aggregateProbeResult{reason: "privileged_workers_disabled"}
	}
	out, err := p.run.Run(ctx, p.cfg.DockerBinary, "info", "--format", "{{.CgroupVersion}}|{{.CgroupDriver}}")
	if err != nil {
		return aggregateProbeResult{reason: "docker_info_unavailable"}
	}
	parts := strings.SplitN(strings.TrimSpace(out), "|", 2)
	if len(parts) != 2 {
		return aggregateProbeResult{reason: "docker_cgroup_info_invalid"}
	}
	r := aggregateProbeResult{version: strings.TrimSpace(parts[0]), driver: strings.TrimSpace(parts[1])}
	if r.version != "2" {
		r.reason = "cgroup_v2_required"
		return r
	}
	if r.driver != "cgroupfs" && r.driver != "systemd" {
		r.reason = "unsupported_cgroup_driver"
		return r
	}

	resources := core.Resources{CPUMillis: 1000, MemoryBytes: 1 << 30}
	if r.driver == "systemd" {
		if recoveryErr != nil {
			r.reason = "systemd_cleanup_recovery_failed"
			return r
		}
		r.reason = p.probeSystemdAggregateGroup(ctx, name, resources)
	} else {
		group, reason := p.prepareProbeCgroupFSGroup(ctx, suffix, resources)
		if reason != "" {
			r.reason = reason
			return r
		}
		r.budget = group.Driver == budgetContainerDriver
		r.reason = p.probeAggregateContainment(ctx, group, name, resources)
		r.reason = probeCleanupReason(r.reason, p.cleanupProbeGroup(ctx, group))
	}
	r.supported = r.reason == ""
	return r
}

func probeCleanupReason(reason string, err error) string {
	if err == nil {
		return reason
	}
	log.Printf("docker: aggregate probe cleanup incomplete: %s", sanitizeDiagnostics(err.Error()))
	if reason == "" {
		return "probe_cleanup_failed"
	}
	return reason + "; probe_cleanup_failed"
}

func (p *Provider) probeSystemdAggregateGroup(ctx context.Context, name string, resources core.Resources) string {
	if !p.cgroupRootReadable() {
		return "host_cgroup_inaccessible"
	}
	dir, err := p.openSystemdRecovery(ctx, true)
	if err != nil {
		log.Printf("docker: open systemd aggregate recovery state: %s", sanitizeDiagnostics(err.Error()))
		return "systemd_cleanup_recovery_failed"
	}
	defer dir.Close()
	record, err := p.prepareSystemdGroup(ctx, dir, "", resources, 0)
	if err != nil {
		log.Printf("docker: prepare systemd aggregate probe: %s", sanitizeDiagnostics(err.Error()))
		reason := aggregateParentFailureReason(err)
		if errors.Is(err, errSystemdCleanupPending) {
			reason += "; probe_cleanup_failed"
		}
		return reason
	}
	reason := p.probeAggregateContainment(ctx, record.group(), name, resources)
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), dindCleanupTimeout)
	defer cancel()
	return probeCleanupReason(reason, p.cleanupPendingSystemdGroup(cleanup, dir, record))
}

// prepareProbeCgroupFSGroup prefers an agent-managed host cgroup (an explicitly
// approved writable host-cgroup deployment). Otherwise the Docker daemon
// creates the bounded parent through a budget container, which needs no added
// agent privilege. When neither works the reason keeps both failures.
func (p *Provider) prepareProbeCgroupFSGroup(ctx context.Context, suffix string, resources core.Resources) (aggregateGroup, string) {
	hostReason := "host_cgroup_inaccessible"
	if p.cgroupRootReadable() {
		group, err := p.prepareCgroupFSGroup("probe-"+suffix, resources, 0)
		if err == nil {
			return group, ""
		}
		hostReason = aggregateParentFailureReason(err)
	}
	if !p.cfg.BudgetContainers {
		// Budget containers are an explicit opt-in until the #281 security
		// decision and staging acceptance are recorded.
		return aggregateGroup{}, hostReason
	}
	group, err := p.prepareBudgetGroup(ctx, probePrefix+suffix, probePrefix+suffix, "", resources, 0, "")
	if err != nil {
		if cleanupErr := p.cleanupProbeGroup(ctx, group); cleanupErr != nil {
			// Budget probe groups have no worker marker. A failed rollback must
			// remain visible instead of silently abandoning the reservation.
			log.Printf("docker: aggregate budget probe cleanup incomplete: %s", sanitizeDiagnostics(cleanupErr.Error()))
			return aggregateGroup{}, hostReason + "; " + budgetFailureReason(err) + "; probe_cleanup_failed"
		}
		return aggregateGroup{}, hostReason + "; " + budgetFailureReason(err)
	}
	return group, ""
}

// probeAggregateContainment verifies the parent's limits, starts a privileged
// DinD sidecar below it and requires a nested workload to stay below it. It
// returns the fallback reason, or "" when containment is proven.
func (p *Provider) probeAggregateContainment(ctx context.Context, group aggregateGroup, name string, resources core.Resources) (reason string) {
	if err := p.verifyAggregateLimits(ctx, group, resources); err != nil {
		return "parent_limits_unverified"
	}

	runDir, err := os.MkdirTemp(p.cfg.StateDir, "aggregate-cgroup-probe-")
	if err != nil {
		return "probe_state_unavailable"
	}
	defer os.RemoveAll(runDir)
	args := append([]string{"run", "-d", "--name", name,
		"--label", "io.runnerhub.cgroup-probe=" + name,
		"--label", "io.runnerhub.worker=" + name, "--label", "io.runnerhub.role=dind", "--privileged"}, aggregateSidecarArgs(group)...)
	out, runErr := p.run.Run(ctx, p.cfg.DockerBinary, append(args,
		"--mount", "type=bind,src="+runDir+",dst="+dindSocketDir,
		p.cfg.DinDImage,
		"dockerd",
		"--host=unix://"+dindSocketPath,
		"--registry-mirror=https://mirror.gcr.io",
	)...)
	defer func() {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), dindCleanupTimeout)
		defer cancel()
		id := detachedContainerIDFromOutput(out)
		var cleanupErr error
		if id == "" || runErr != nil {
			id, cleanupErr = p.findOwnedWorkerContainer(cleanup, name, name, "dind")
		}
		if cleanupErr == nil {
			cleanupErr = p.removeWorkerContainer(cleanup, id)
		}
		reason = probeCleanupReason(reason, cleanupErr)
	}()
	if runErr != nil {
		return "probe_sidecar_start_failed"
	}
	if err := p.waitForPrivateDocker(ctx, name); err != nil {
		return "probe_private_docker_unavailable"
	}
	if err := p.verifyContainerCgroupParent(ctx, name, group.Parent); err != nil {
		return "probe_parent_mismatch"
	}

	// Start a nested workload exactly as jobs do (default namespace modes).
	// Its PID is only meaningful inside the sidecar's PID namespace, so the
	// sidecar reports the sleeper's own cgroup and that directory's inode;
	// the agent then requires the same cgroup (by inode) below the bounded
	// parent in the host view. Namespace-relative paths alone can climb out
	// with "/../" and are never trusted on their own.
	nestedID, err := p.run.Run(ctx, p.cfg.DockerBinary,
		"exec", "-e", "DOCKER_HOST=unix://"+dindSocketPath, name,
		"docker", "run", "-d", "--rm", "--pull", "always",
		"--entrypoint", "/bin/sleep", p.cfg.DinDImage, "300",
	)
	if err != nil {
		return "nested_probe_failed"
	}
	id := lastLine(nestedID)
	if !containerIDPattern.MatchString(id) {
		return "nested_probe_failed"
	}
	identity, err := p.run.Run(ctx, p.cfg.DockerBinary,
		"exec", "-e", "DOCKER_HOST=unix://"+dindSocketPath, name,
		"sh", "-c", nestedIdentityScript, "runnerhub-probe", id,
	)
	if err != nil {
		return "nested_probe_failed"
	}
	if group.Driver == budgetContainerDriver {
		// The agent has no host cgroup view in this mode; the budget
		// container's own cgroup namespace root is the bounded parent.
		sidecarID, findErr := p.findExact(ctx, name)
		if findErr != nil || p.budgetNestedContained(ctx, group, sidecarID, id, lastLine(identity)) != nil {
			return "nested_cgroup_not_contained"
		}
		return ""
	}
	parentPath := filepath.Join(p.cfg.CgroupRoot, filepath.FromSlash(group.RelativePath))
	if err := nestedCgroupContained(parentPath, id, lastLine(identity)); err != nil {
		return "nested_cgroup_not_contained"
	}
	return ""
}

// lastLine returns the final non-empty line. The runner returns combined
// output, so `docker run -d` may prefix the container ID with pull progress.
func lastLine(out string) string {
	lines := strings.Split(strings.TrimSpace(out), "\n")
	return strings.TrimSpace(lines[len(lines)-1])
}

var containerIDPattern = regexp.MustCompile(`^[0-9a-f]{64}$`)

// nestedIdentityScript runs inside the DinD sidecar, whose PID namespace
// contains the nested container. It prints the sleeper's unified cgroup path
// (relative to the sidecar's cgroup namespace) and that cgroup's inode.
const nestedIdentityScript = `set -e
pid=$(docker inspect -f '{{.State.Pid}}' "$1")
test "$pid" -gt 0
cg=$(sed -n 's/^0:://p' "/proc/$pid/cgroup")
printf '%s %s\n' "$cg" "$(stat -c %i "/sys/fs/cgroup$cg")"`

// nestedCgroupContained proves the nested container's actual cgroup (named
// by identity as "<namespace-relative path> <inode>") is a directory below
// parentPath in the host hierarchy.
func nestedCgroupContained(parentPath, containerID, identity string) error {
	rel, inode, err := parseNestedIdentity(containerID, identity)
	if err != nil {
		return err
	}
	suffix := string(filepath.Separator) + filepath.FromSlash(strings.TrimPrefix(rel, "/"))
	var found string
	err = filepath.WalkDir(parentPath, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() || p == parentPath || !strings.HasSuffix(p, suffix) {
			return nil
		}
		info, statErr := os.Stat(p)
		if statErr != nil {
			return statErr
		}
		if ino, inoErr := fileInode(info); inoErr == nil && ino == inode {
			found = p
			return fs.SkipAll
		}
		return nil
	})
	if err != nil {
		return err
	}
	if found == "" {
		return fmt.Errorf("nested container %s cgroup (inode %d) not found below %s", containerID, inode, parentPath)
	}
	within, err := filepath.Rel(parentPath, found)
	if err != nil || within == "." || within == ".." || strings.HasPrefix(within, ".."+string(filepath.Separator)) {
		return fmt.Errorf("nested cgroup %s is not below %s", found, parentPath)
	}
	return nil
}

// parseNestedIdentity validates a nested container ID and its
// "<sidecar-namespace path> <inode>" cgroup identity.
func parseNestedIdentity(containerID, identity string) (string, uint64, error) {
	if !containerIDPattern.MatchString(containerID) {
		return "", 0, fmt.Errorf("invalid nested container id %q", containerID)
	}
	fields := strings.Fields(identity)
	if len(fields) != 2 {
		return "", 0, fmt.Errorf("invalid nested cgroup identity %q", identity)
	}
	rel, inodeText := fields[0], fields[1]
	if !strings.HasPrefix(rel, "/") || rel == "/" || path.Clean(rel) != rel || strings.Contains(rel+"/", "/../") {
		return "", 0, fmt.Errorf("nested cgroup path %q escapes or is not below the sidecar namespace", rel)
	}
	inode, err := strconv.ParseUint(inodeText, 10, 64)
	if err != nil {
		return "", 0, fmt.Errorf("invalid nested cgroup inode %q", inodeText)
	}
	return rel, inode, nil
}

// hostSwapActive reports whether any swap device is in use. /proc/swaps is
// not namespaced, so the agent container sees the host's swap devices.
var swapsFile = "/proc/swaps"

func hostSwapActive() (bool, error) {
	b, err := os.ReadFile(swapsFile)
	if err != nil {
		return false, err
	}
	lines := strings.Split(strings.TrimSpace(string(b)), "\n")
	return len(lines) > 1, nil
}

func (p *Provider) cgroupRootReadable() bool {
	if p.cfg.CgroupRoot == "" {
		return false
	}
	available, err := os.ReadFile(filepath.Join(p.cfg.CgroupRoot, "cgroup.controllers"))
	if err != nil {
		return false
	}
	hasCPU, hasMemory := false, false
	for _, field := range strings.Fields(string(available)) {
		switch field {
		case "cpu":
			hasCPU = true
		case "memory":
			hasMemory = true
		}
	}
	return hasCPU && hasMemory
}

func (p *Provider) prepareCgroupFSGroup(name string, resources core.Resources, weight int) (aggregateGroup, error) {
	root := p.cfg.CgroupRoot
	if err := enableControllers(root); err != nil {
		return aggregateGroup{}, &aggregateParentError{stage: "enable root controllers", err: err}
	}
	base := filepath.Join(root, "runnerhub")
	if err := os.MkdirAll(base, 0o755); err != nil {
		return aggregateGroup{}, &aggregateParentError{stage: "create runnerhub cgroup", err: err}
	}
	if err := enableControllers(base); err != nil {
		return aggregateGroup{}, &aggregateParentError{stage: "enable runnerhub controllers", err: err}
	}
	groupName := "worker-" + safeID(name)
	groupPath := filepath.Join(base, groupName)
	if err := os.MkdirAll(groupPath, 0o755); err != nil {
		return aggregateGroup{}, &aggregateParentError{stage: "create worker cgroup", err: err}
	}
	if err := enableControllers(groupPath); err != nil {
		removeEmptyCgroupTree(groupPath)
		return aggregateGroup{}, &aggregateParentError{stage: "enable worker controllers", err: err}
	}
	if err := writeCgroupLimit(groupPath, resources); err != nil {
		removeEmptyCgroupTree(groupPath)
		return aggregateGroup{}, &aggregateParentError{stage: "write worker limits", err: err}
	}
	if validCPUWeight(weight) {
		if err := os.WriteFile(filepath.Join(groupPath, "cpu.weight"), []byte(strconv.Itoa(weight)), 0o644); err != nil {
			removeEmptyCgroupTree(groupPath)
			return aggregateGroup{}, &aggregateParentError{stage: "write worker CPU weight", err: err}
		}
	}
	return aggregateGroup{
		Driver:       "cgroupfs",
		Parent:       "/runnerhub/" + groupName,
		RelativePath: "runnerhub/" + groupName,
	}, nil
}

func (p *Provider) createSystemdGroup(ctx context.Context, record pendingSystemdGroup, resources core.Resources, weight int) error {
	if err := images.ValidatePinned(p.cfg.DinDImage); err != nil {
		return &aggregateParentError{stage: "validate systemd helper image", err: err}
	}
	group := record.group()
	slice, keeper := group.Parent, group.KeeperUnit
	// Use separate create and start calls so a recovery can fence a helper
	// after the agent exits. A Docker create that completes late cannot start
	// systemd-run on its own.
	create := []string{"create", "--name", record.helper(), "--label", "io.runnerhub.systemd-creator=" + record.Token}
	out, err := p.run.Run(ctx, p.cfg.DockerBinary, append(create, p.hostSystemdArgs("systemd-run",
		"--quiet", "--unit="+keeper, "--slice="+slice, "--property=RemainAfterExit=yes", "/bin/true",
	)...)...)
	if err != nil {
		return &aggregateParentError{stage: "create systemd helper", err: err}
	}
	id := lastLine(out)
	if !containerIDPattern.MatchString(id) {
		return &aggregateParentError{stage: "create systemd helper", err: errors.New("missing Docker container ID")}
	}
	if _, err := p.run.Run(ctx, p.cfg.DockerBinary, "start", "--attach", id); err != nil {
		return &aggregateParentError{stage: "create systemd slice", err: err}
	}
	if err := p.removeWorkerContainer(ctx, id); err != nil {
		return &aggregateParentError{stage: "remove systemd helper", err: err}
	}

	args := []string{"set-property", "--runtime", slice}
	if resources.CPUMillis > 0 {
		args = append(args, "CPUQuota="+formatCPUQuota(resources.CPUMillis))
	}
	if resources.MemoryBytes > 0 {
		// Match Docker's per-container default (--memory-swap = 2x --memory,
		// i.e. memory.swap.max = memory.max). Without it the slice's swap is
		// unbounded and a DinD worker can push the whole host into swap.
		limit := strconv.FormatInt(resources.MemoryBytes, 10)
		args = append(args, "MemoryMax="+limit, "MemorySwapMax="+limit)
	}
	if validCPUWeight(weight) {
		args = append(args, "CPUWeight="+strconv.Itoa(weight))
	}
	if len(args) > 3 {
		if _, err := p.hostSystemd(ctx, "systemctl", args...); err != nil {
			return &aggregateParentError{stage: "limit systemd slice", err: err}
		}
	}
	if _, err := os.Stat(filepath.Join(p.cfg.CgroupRoot, group.RelativePath)); err != nil {
		return &aggregateParentError{stage: "locate systemd slice", err: err}
	}
	return nil
}

func (p *Provider) hostSystemd(ctx context.Context, program string, args ...string) (string, error) {
	if program != "systemctl" && program != "systemd-run" {
		return "", fmt.Errorf("unsupported host systemd helper %q", program)
	}
	if err := images.ValidatePinned(p.cfg.DinDImage); err != nil {
		return "", fmt.Errorf("validate systemd helper image: %w", err)
	}
	dockerArgs := append([]string{"run", "--rm"}, p.hostSystemdArgs(program, args...)...)
	return p.run.Run(ctx, p.cfg.DockerBinary, dockerArgs...)
}

func (p *Provider) hostSystemdArgs(program string, args ...string) []string {
	hostProgram := "/usr/bin/" + program
	dockerArgs := []string{
		"--pull", p.helperPullPolicy(),
		"--network", "none",
		// systemctl/systemd-run validate the private-bus peer with
		// SO_PEERCRED; from a private PID namespace PID 1 appears as PID 0 and
		// the client fails with "Failed to connect to system scope bus via
		// local transport: No data available". That silently forced every
		// DinD worker on systemd-driver hosts onto the legacy x2 reservation.
		// Sharing the host PID namespace additionally lets this short-lived,
		// network-less helper see host processes (and signal them via Docker's
		// default CAP_KILL); the trusted agent already has equivalent host
		// authority through the Docker socket and the helper's chroot.
		"--pid", "host",
		"--mount", "type=bind,src=/,dst=/host,readonly",
		"--entrypoint", "/bin/sh",
		p.cfg.DinDImage,
		"-c", `program="$1"; shift; exec chroot /host "$program" "$@"`, "runnerhub-systemd", hostProgram,
	}
	return append(dockerArgs, args...)
}

func formatCPUQuota(cpuMillis int64) string {
	if cpuMillis <= 0 {
		return "infinity"
	}
	// systemd parses CPUQuota= as a permyriad and rejects more than two
	// decimal places ("500.000%" fails with EINVAL). One millicore is exactly
	// 0.1%, so the shortest exact representation never needs more than one.
	return strconv.FormatFloat(float64(cpuMillis)/10.0, 'f', -1, 64) + "%"
}

func enableControllers(path string) error {
	available, err := os.ReadFile(filepath.Join(path, "cgroup.controllers"))
	if err != nil {
		return err
	}
	fields := strings.Fields(string(available))
	hasCPU, hasMemory := false, false
	for _, field := range fields {
		switch field {
		case "cpu":
			hasCPU = true
		case "memory":
			hasMemory = true
		}
	}
	if !hasCPU || !hasMemory {
		return fmt.Errorf("cgroup %s: %w", path, errAggregateControllersUnavailable)
	}
	return os.WriteFile(filepath.Join(path, "cgroup.subtree_control"), []byte("+cpu +memory"), 0o644)
}

func writeCgroupLimit(path string, resources core.Resources) error {
	cpu := "max 100000"
	if resources.CPUMillis > 0 {
		cpu = fmt.Sprintf("%d 100000", resources.CPUMillis*100)
	}
	if err := os.WriteFile(filepath.Join(path, "cpu.max"), []byte(cpu), 0o644); err != nil {
		return err
	}
	memory := "max"
	if resources.MemoryBytes > 0 {
		memory = strconv.FormatInt(resources.MemoryBytes, 10)
	}
	if err := os.WriteFile(filepath.Join(path, "memory.max"), []byte(memory), 0o644); err != nil {
		return err
	}
	// memory.swap.max only exists when swap accounting is enabled; mirror
	// Docker's default of allowing as much swap as memory.
	if _, err := os.Stat(filepath.Join(path, "memory.swap.max")); err == nil {
		if err := os.WriteFile(filepath.Join(path, "memory.swap.max"), []byte(memory), 0o644); err != nil {
			return err
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if _, err := os.Stat(filepath.Join(path, "memory.oom.group")); err == nil {
		if err := os.WriteFile(filepath.Join(path, "memory.oom.group"), []byte("1"), 0o644); err != nil {
			return err
		}
	}
	return nil
}

// verifySwapBound fails closed: swap must be capped at the memory limit, or
// the group must lack per-cgroup swap control while the host has no swap.
func verifySwapBound(path string, memoryBytes int64) error {
	files, err := readHostCgroupFiles(path, "memory.swap.max")
	if err != nil {
		return err
	}
	return verifySwapBoundFiles(files, memoryBytes)
}

func verifySwapBoundFiles(files map[string]string, memoryBytes int64) error {
	value, ok := files["memory.swap.max"]
	if !ok {
		active, swapErr := hostSwapActive()
		if swapErr != nil {
			return fmt.Errorf("cannot determine host swap state: %w", swapErr)
		}
		if active {
			return errors.New("host swap is active but the aggregate group has no memory.swap.max")
		}
		return nil
	}
	swap, err := parseCgroupInt("memory.swap.max", value)
	if err != nil {
		return fmt.Errorf("aggregate memory.swap.max is not bounded: %w", err)
	}
	if swap > memoryBytes {
		return fmt.Errorf("aggregate memory.swap.max=%d exceeds requested %d", swap, memoryBytes)
	}
	return nil
}

// readHostCgroupFiles reads cgroup interface files below dir. Missing files are
// omitted so callers can tell "absent" from "unreadable".
func readHostCgroupFiles(dir string, names ...string) (map[string]string, error) {
	files := map[string]string{}
	for _, name := range names {
		b, err := os.ReadFile(filepath.Join(dir, name))
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		files[name] = string(b)
	}
	return files, nil
}

// readAggregateFiles reads the logical worker group's interface files from the
// host hierarchy or, for budget containers, through the budget container.
func (p *Provider) readAggregateFiles(ctx context.Context, group aggregateGroup, names ...string) (map[string]string, error) {
	if group.Driver == budgetContainerDriver {
		return p.readBudgetFiles(ctx, group, names...)
	}
	return readHostCgroupFiles(filepath.Join(p.cfg.CgroupRoot, filepath.FromSlash(group.RelativePath)), names...)
}

func (p *Provider) verifyAggregateLimits(ctx context.Context, group aggregateGroup, resources core.Resources) error {
	files, err := p.readAggregateFiles(ctx, group, "memory.max", "memory.swap.max", "cpu.max")
	if err != nil {
		return err
	}
	return verifyAggregateLimitFiles(files, resources)
}

func verifyAggregateLimitFiles(files map[string]string, resources core.Resources) error {
	if resources.MemoryBytes > 0 {
		got, err := requiredCgroupInt(files, "memory.max")
		if err != nil {
			return err
		}
		if got > resources.MemoryBytes {
			return fmt.Errorf("aggregate memory.max=%d exceeds requested %d", got, resources.MemoryBytes)
		}
		if err := verifySwapBoundFiles(files, resources.MemoryBytes); err != nil {
			return err
		}
	}
	if resources.CPUMillis > 0 {
		value, ok := files["cpu.max"]
		if !ok {
			return errors.New("aggregate cpu.max is missing")
		}
		fields := strings.Fields(value)
		if len(fields) != 2 || fields[0] == "max" {
			return fmt.Errorf("aggregate cpu.max is not bounded: %q", strings.TrimSpace(value))
		}
		quota, qErr := strconv.ParseInt(fields[0], 10, 64)
		period, pErr := strconv.ParseInt(fields[1], 10, 64)
		if qErr != nil || pErr != nil || quota <= 0 || period <= 0 {
			return fmt.Errorf("invalid aggregate cpu.max %q", strings.TrimSpace(value))
		}
		effectiveMillis := quota * 1000 / period
		if effectiveMillis > resources.CPUMillis+10 {
			return fmt.Errorf("aggregate cpu.max=%dm exceeds requested %dm", effectiveMillis, resources.CPUMillis)
		}
	}
	return nil
}

// prepareAggregateResourceGroup creates and verifies the worker's bounded
// parent. A zero group means none was requested. Budget groups persist their
// container identity before verification and are cleaned up by Delete.
func (p *Provider) prepareAggregateResourceGroup(ctx context.Context, s provider.WorkerSpec, secretDir string) (aggregateGroup, error) {
	if !s.AggregateResources {
		return aggregateGroup{}, nil
	}
	supported, _, driver, _ := p.aggregateResourceGroupCapabilities(ctx)
	if !supported {
		return aggregateGroup{}, fmt.Errorf("aggregate Docker resource groups requested but host verification is unavailable")
	}
	budget := driver == "cgroupfs" && p.aggregateBudgetMode()
	stateWorker := safeID(s.WorkerID)
	if recorded, ok := p.workerAggregateGroup(stateWorker); ok && recorded.Driver == budgetContainerDriver && !budget {
		return aggregateGroup{}, errors.New("worker has a budget container but budget mode is unavailable")
	}
	var group aggregateGroup
	var err error
	switch {
	case budget:
		group, err = p.prepareBudgetGroup(ctx, workerContainerName(s.WorkerID), s.WorkerID, s.PoolID, s.Resources, s.CPUWeight, secretDir)
	case driver == "cgroupfs":
		group, err = p.prepareCgroupFSGroup(s.WorkerID, s.Resources, s.CPUWeight)
	case driver == "systemd":
		group, err = p.prepareWorkerSystemdGroup(ctx, stateWorker, secretDir, s.Resources, s.CPUWeight)
		if err != nil && !group.recovered {
			p.disableAggregateResourceGroups()
		}
		return group, err
	default:
		err = fmt.Errorf("unsupported aggregate cgroup driver %q", driver)
	}
	if err == nil {
		err = p.verifyAggregateLimits(ctx, group, s.Resources)
	}
	if err != nil {
		if !group.recovered {
			p.disableAggregateResourceGroups()
		}
		if group.Parent != "" && !budget {
			err = errors.Join(err, p.cleanupAggregateGroup(context.Background(), group))
		}
		return aggregateGroup{}, err
	}
	if !budget {
		if err := writeAggregateMarker(secretDir, group); err != nil {
			return aggregateGroup{}, errors.Join(err, p.cleanupAggregateGroup(context.Background(), group))
		}
	}
	return group, nil
}

// verifyAggregatePlacement proves both outer containers of a DinD worker were
// started below the logical worker's bounded parent.
func (p *Provider) verifyAggregatePlacement(ctx context.Context, group aggregateGroup, runnerID, dindID string) error {
	if err := p.verifyContainerCgroupParent(ctx, runnerID, group.Parent); err != nil {
		return fmt.Errorf("verify aggregate runner cgroup: %w", err)
	}
	if err := p.verifyContainerCgroupParent(ctx, dindID, group.Parent); err != nil {
		return fmt.Errorf("verify aggregate DinD cgroup: %w", err)
	}
	if group.Driver != budgetContainerDriver {
		return nil
	}
	return p.verifyBudgetPlacement(ctx, group, runnerID, dindID)
}

func (p *Provider) workerAggregateGroup(stateWorker string) (aggregateGroup, bool) {
	if stateWorker == "" {
		return aggregateGroup{}, false
	}
	group, err := readAggregateMarker(p.workerStateDir(stateWorker))
	return group, err == nil && group.valid() && (group.Driver != "systemd" || group.validWorkerSystemdGroup(stateWorker))
}

func (g aggregateGroup) valid() bool {
	switch g.Driver {
	case budgetContainerDriver:
		return validBudgetGroup(g)
	case "cgroupfs", "systemd":
		return strings.TrimSpace(g.Parent) != "" && strings.TrimSpace(g.RelativePath) != "" &&
			!strings.Contains(g.RelativePath, "..") && !filepath.IsAbs(g.RelativePath)
	default:
		return false
	}
}

func (p *Provider) workerCgroupParent(stateWorker string) string {
	group, ok := p.workerAggregateGroup(stateWorker)
	if !ok {
		return ""
	}
	return group.Parent
}

// cleanupAggregateResourceGroup releases a worker's aggregate group. It
// returns an error when a budget container could not be removed, so the
// caller keeps local state and the delete is retried.
func (p *Provider) cleanupAggregateResourceGroup(workerID string) error {
	return p.cleanupWorkerAggregate(context.Background(), workerID, safeID(workerID), true, true)
}

func (p *Provider) cleanupWorkerAggregate(ctx context.Context, workerID, stateWorker string, lookupUnmarkedBudget, killCgroup bool) error {
	if err := p.recoverSystemdGroups(ctx, stateWorker); err != nil {
		return fmt.Errorf("recover worker systemd aggregate group: %w", err)
	}
	dir := p.workerStateDir(stateWorker)
	group, err := readAggregateMarker(dir)
	missing := os.IsNotExist(err)
	if err == nil && group.Driver == "systemd" && !group.validWorkerSystemdGroup(stateWorker) {
		return errors.New("invalid worker systemd aggregate marker")
	}
	if err != nil || !group.valid() {
		if !missing && (!lookupUnmarkedBudget || p.cfg.BudgetContainers || group.Driver == budgetContainerDriver) {
			if err == nil {
				err = errors.New("invalid aggregate marker")
			}
			return fmt.Errorf("read worker aggregate marker before cleanup: %w", err)
		}
		// The cgroupfs name is deterministic, so still clean up a partially
		// persisted create. Systemd groups persist a marker before startup.
		group = aggregateGroup{
			Driver:       "cgroupfs",
			Parent:       "/runnerhub/worker-" + stateWorker,
			RelativePath: "runnerhub/worker-" + stateWorker,
		}
	}
	if group.Driver == budgetContainerDriver && group.Worker == "" {
		group.Worker = workerID
	}
	if group.Driver == budgetContainerDriver && group.budgetID() == "" {
		err = p.removePendingBudgetContainer(ctx, dir, group)
	} else if group.Driver == "cgroupfs" && !killCgroup {
		removeEmptyCgroupTree(filepath.Join(p.cfg.CgroupRoot, filepath.FromSlash(group.RelativePath)))
		err = nil
	} else {
		err = p.cleanupAggregateGroup(ctx, group)
	}
	if err == nil && lookupUnmarkedBudget && missing && p.cgroupfsHost() {
		// Budget containers are named deterministically, so one whose marker
		// was lost (or that predates a disabled opt-in) is still released,
		// but only after its ownership and worker labels are verified.
		ref := budgetContainerName(workerContainerPrefix + stateWorker)
		if p.cfg.BudgetContainers {
			err = p.removePendingBudgetContainer(ctx, dir, aggregateGroup{Driver: budgetContainerDriver, Container: ref, Worker: workerID})
		} else if err := p.removeBudgetContainer(ctx, ref, workerID); err != nil {
			// With the opt-in off this lookup is best effort, so Delete
			// behaves as before budget containers existed; the resource
			// audit still reports any leftover as orphanBudgetContainers.
			log.Printf("docker: best-effort budget container cleanup for worker %s failed: %s", stateWorker, sanitizeDiagnostics(err.Error()))
		}
	}
	if err != nil {
		return err
	}
	p.aggregate.mu.Lock()
	delete(p.aggregate.cpu, stateWorker)
	delete(p.aggregate.readFailures, stateWorker)
	p.aggregate.mu.Unlock()
	return nil
}

func (p *Provider) cgroupfsHost() bool {
	p.aggregate.mu.Lock()
	defer p.aggregate.mu.Unlock()
	return p.aggregate.driver == "cgroupfs"
}

func (p *Provider) cleanupAggregateGroup(ctx context.Context, group aggregateGroup) error {
	switch group.Driver {
	case "systemd":
		if group.SystemdToken != "" {
			record := pendingSystemdGroup{Token: group.SystemdToken, Worker: group.Worker}
			if !systemdTokenPattern.MatchString(record.Token) || group != record.group() {
				return errors.New("invalid recorded systemd group identity")
			}
		}
		// A missing slice cannot be cleaned up or verified. Keep the marker
		// for investigation instead of falsely reporting successful deletion.
		if group.Parent == "" {
			return errors.New("aggregate systemd slice is missing")
		}
		// Validate both identifiers before issuing any host command. A malformed
		// marker must never partially stop a valid unit.
		// Only stop units with the exact names created by prepareSystemdGroup.
		// A prefix alone permits a corrupted marker to target unrelated services.
		stem, ok := strings.CutSuffix(group.Parent, ".slice")
		if !ok || !strings.HasPrefix(stem, "runnerhubw") || len(stem) == len("runnerhubw") ||
			strings.IndexFunc(stem, func(r rune) bool { return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9') }) >= 0 {
			return fmt.Errorf("invalid aggregate slice %q", group.Parent)
		}
		if group.KeeperUnit != "" && group.KeeperUnit != stem+"keeper.service" {
			return fmt.Errorf("invalid aggregate keeper unit %q", group.KeeperUnit)
		}
		// Do not discard failed stops: Delete must retain the marker for retry.
		// Each stop needs its own deadline: a stalled keeper stop must not
		// consume the slice stop's entire budget. Respect caller cancellation.
		stopUnit := func(unit, label string) error {
			stopCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
			defer cancel()
			if _, err := p.hostSystemd(stopCtx, "systemctl", "stop", unit); err != nil {
				if group.SystemdToken == "" || !p.systemdUnitAbsent(stopCtx, unit) {
					return fmt.Errorf("stop aggregate %s unit %q: %w", label, unit, err)
				}
			}
			return nil
		}
		var stopErrors []error
		if group.KeeperUnit != "" {
			if err := stopUnit(group.KeeperUnit, "keeper"); err != nil {
				stopErrors = append(stopErrors, err)
			}
		}
		if err := stopUnit(group.Parent, "slice"); err != nil {
			stopErrors = append(stopErrors, err)
		}
		return errors.Join(stopErrors...)
	case budgetContainerDriver:
		// Callers remove the runner and sidecar first. Removing the budget
		// container while a child cgroup is still populated would leave its
		// (still limited) cgroup directory behind until the child exits.
		return p.removeBudgetContainer(ctx, group.budgetRef(), group.Worker)
	case "cgroupfs":
		path := filepath.Join(p.cfg.CgroupRoot, filepath.FromSlash(group.RelativePath))
		if _, err := os.Stat(filepath.Join(path, "cgroup.kill")); err == nil {
			_ = os.WriteFile(filepath.Join(path, "cgroup.kill"), []byte("1"), 0o644)
		}
		removeEmptyCgroupTree(path)
	}
	return nil
}

func removeEmptyCgroupTree(path string) {
	entries, err := os.ReadDir(path)
	if err != nil {
		return
	}
	for _, entry := range entries {
		if entry.IsDir() {
			removeEmptyCgroupTree(filepath.Join(path, entry.Name()))
		}
	}
	_ = os.Remove(path)
}

func (p *Provider) waitForPrivateDocker(ctx context.Context, container string) error {
	var last error
	for i := 0; i < 40; i++ {
		_, err := p.run.Run(ctx, p.cfg.DockerBinary,
			"exec", "-e", "DOCKER_HOST=unix://"+dindSocketPath, container,
			"docker", "info",
		)
		if err == nil {
			return nil
		}
		last = err
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(250 * time.Millisecond):
		}
	}
	return fmt.Errorf("private Docker daemon did not become ready: %w", last)
}

func (p *Provider) verifyContainerCgroupParent(ctx context.Context, container, expected string) error {
	out, err := p.run.Run(ctx, p.cfg.DockerBinary, "inspect", container, "--format", "{{.HostConfig.CgroupParent}}")
	if err != nil {
		return err
	}
	got := strings.TrimSpace(out)
	if got != expected {
		return fmt.Errorf("container cgroup parent=%q, want %q", got, expected)
	}
	return nil
}

func unifiedCgroupPath(value string) string {
	for _, line := range strings.Split(strings.TrimSpace(value), "\n") {
		if strings.HasPrefix(line, "0::") {
			path := strings.TrimSpace(strings.TrimPrefix(line, "0::"))
			if path == "" {
				return "/"
			}
			return path
		}
	}
	return ""
}

// budgetReadGrace is how long budget usage reads may fail before Inspect
// reports the worker as degraded rather than as a transient sample gap. Either
// way a running worker stays running: usage is telemetry, and the agent turns
// any Inspect error into a failed worker.
const budgetReadGrace = 5 * time.Minute

// aggregateInspection is the aggregate-cgroup part of Inspect.
type aggregateInspection struct {
	usage *provider.WorkerUsage
	oom   bool
	// unavailable: usage could not be read but containment is not known to be
	// lost (the budget container runs, Docker could not answer, or the runner
	// stopped meanwhile). degraded: unavailable for longer than budgetReadGrace.
	unavailable, degraded bool
	failed                *provider.WorkerState
}

// inspectAggregate never returns an error for telemetry failures. It fails
// the worker only when its budget container is confirmed gone while the runner
// is confirmed still running, or a host-mode cgroup disappeared.
func (p *Provider) inspectAggregate(ctx context.Context, runnerID, stateWorker string, runnerRunning bool) aggregateInspection {
	usage, oom, err := p.aggregateUsage(ctx, stateWorker)
	if err == nil {
		p.clearAggregateReadFailure(stateWorker)
		return aggregateInspection{usage: usage, oom: oom}
	}
	if !runnerRunning {
		// Nothing of a stopped worker is left to contain, for example after a
		// Docker daemon restart stopped the runner, sidecar and budget
		// container together. Its exit status decides the outcome.
		return aggregateInspection{}
	}
	group, _ := p.workerAggregateGroup(stateWorker)
	if group.Driver == budgetContainerDriver && !p.budgetContainmentLost(ctx, group, runnerID) {
		return aggregateInspection{unavailable: true, degraded: p.aggregateReadFailingFor(stateWorker) >= budgetReadGrace}
	}
	p.disableAggregateResourceGroups()
	return aggregateInspection{failed: &provider.WorkerState{
		State:       core.WorkerFailed,
		SafeDetail:  "aggregate resource group unavailable",
		Diagnostics: sanitizeDiagnostics(err.Error()),
	}}
}

func aggregateUnavailableDetail(degraded bool) string {
	if degraded {
		return "container running; aggregate usage unavailable for over 5m, budget container limits still enforced"
	}
	return "container running; aggregate usage sample unavailable, retrying"
}

// budgetContainmentLost is true only when Docker confirms the budget
// container is gone or stopped and, re-checked afterwards, confirms the runner
// is still running. Docker API errors are transient, and a runner that stopped
// in between (for example a daemon restart during Inspect) needs no
// containment.
func (p *Provider) budgetContainmentLost(ctx context.Context, group aggregateGroup, runnerID string) bool {
	if !p.budgetContainerGone(ctx, group) {
		return false
	}
	state, err := p.inspectContainer(ctx, runnerID)
	return err == nil && state.Running
}

// aggregateReadFailingFor records a failed read and returns how long reads of
// the worker's aggregate group have been failing.
func (p *Provider) aggregateReadFailingFor(workerID string) time.Duration {
	p.aggregate.mu.Lock()
	defer p.aggregate.mu.Unlock()
	first, ok := p.aggregate.readFailures[workerID]
	if !ok {
		p.aggregate.readFailures[workerID] = time.Now()
		return 0
	}
	return time.Since(first)
}

func (p *Provider) clearAggregateReadFailure(workerID string) {
	p.aggregate.mu.Lock()
	delete(p.aggregate.readFailures, workerID)
	p.aggregate.mu.Unlock()
}

func (p *Provider) aggregateUsage(ctx context.Context, stateWorker string) (*provider.WorkerUsage, bool, error) {
	group, ok := p.workerAggregateGroup(stateWorker)
	if !ok || group.Parent == "" {
		return nil, false, fmt.Errorf("worker %s has no aggregate cgroup marker", stateWorker)
	}
	files, err := p.readAggregateFiles(ctx, group, "memory.current", "memory.peak", "cpu.stat", "memory.events")
	if err != nil {
		return nil, false, err
	}
	memory, err := requiredCgroupInt(files, "memory.current")
	if err != nil {
		return nil, false, err
	}
	peakMemory := memory
	if peak, err := requiredCgroupInt(files, "memory.peak"); err == nil && peak > peakMemory {
		peakMemory = peak
	}
	usageUsec, err := cpuUsageUsec(files["cpu.stat"])
	if err != nil {
		return nil, false, err
	}
	now := time.Now()
	cpuMillis := int64(0)
	p.aggregate.mu.Lock()
	if prev, ok := p.aggregate.cpu[stateWorker]; ok && usageUsec >= prev.usageUsec && now.After(prev.at) {
		elapsedUsec := now.Sub(prev.at).Microseconds()
		if elapsedUsec > 0 {
			cpuMillis = (usageUsec - prev.usageUsec) * 1000 / elapsedUsec
		}
	}
	p.aggregate.cpu[stateWorker] = cpuUsageSample{usageUsec: usageUsec, at: now}
	p.aggregate.mu.Unlock()

	oom := false
	if events, ok := files["memory.events"]; ok {
		for _, line := range strings.Split(events, "\n") {
			fields := strings.Fields(line)
			if len(fields) != 2 || (fields[0] != "oom_kill" && fields[0] != "oom_group_kill") {
				continue
			}
			if n, err := strconv.ParseInt(fields[1], 10, 64); err == nil && n > 0 {
				oom = true
			}
		}
	}
	return &provider.WorkerUsage{
		CPUMillis:           cpuMillis,
		MemoryBytes:         memory,
		EnvelopeCPUMillis:   cpuMillis,
		EnvelopeMemoryBytes: peakMemory,
		AggregateResources:  true,
	}, oom, nil
}

func requiredCgroupInt(files map[string]string, name string) (int64, error) {
	value, ok := files[name]
	if !ok {
		return 0, fmt.Errorf("aggregate %s is missing", name)
	}
	return parseCgroupInt(name, value)
}

func parseCgroupInt(name, value string) (int64, error) {
	value = strings.TrimSpace(value)
	if value == "max" {
		return 0, fmt.Errorf("%s is unbounded", name)
	}
	return strconv.ParseInt(value, 10, 64)
}

func cpuUsageUsec(stat string) (int64, error) {
	for _, line := range strings.Split(stat, "\n") {
		fields := strings.Fields(line)
		if len(fields) == 2 && fields[0] == "usage_usec" {
			return strconv.ParseInt(fields[1], 10, 64)
		}
	}
	return 0, fmt.Errorf("cpu.stat missing usage_usec")
}
