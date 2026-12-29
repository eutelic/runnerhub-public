package docker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/eutelic/runnerhub/internal/core"
)

// Budget-container aggregate groups (#281).
//
// On a cgroupfs-driver host the agent normally has to create and limit
// /runnerhub/worker-* itself, which needs a writable host cgroup mount. A
// stock image deployment (for example the TrueNAS app) only sees its own
// read-only cgroup namespace, so that fails with EROFS.
//
// Instead, the Docker daemon (which already owns the host hierarchy) creates
// the shared parent: a tiny per-worker "budget" container is started with the
// worker's CPU/memory limits, so Docker writes cpu.max, memory.max and
// memory.swap.max on its cgroup. Its only process moves itself into a
// "keeper" child cgroup and enables controllers for children, which cgroup
// v2's no-internal-processes rule requires before other cgroups can nest below
// a limited one (the docker:dind entrypoint does the same). The runner and
// DinD sidecar are then started with --cgroup-parent pointing at the budget
// container's cgroup, so their usage and everything nested in the sidecar is
// charged to, and capped by, the budget container's limits.
//
// The budget container needs a writable view of its own cgroup namespace root,
// which Docker only mounts for privileged containers; it runs the already
// pinned DinD image with no network, a read-only root filesystem and no
// mounts. The agent itself gets no new privilege: it reads the budget cgroup
// with `docker exec` instead of a host cgroup mount. Workflow processes never
// see the budget cgroup's control files, because the sidecar's cgroup
// namespace root is one level below it.
const (
	budgetContainerDriver = "budget-container"
	budgetCgroupParent    = "/runnerhub"
	budgetContainerSuffix = "-budget"
	budgetCgroupMount     = "/sys/fs/cgroup"
	budgetSectionPrefix   = "==> "
)

// budgetKeeperScript runs as PID 1 of the budget container. Docker already
// applied the limits to the cgroup it starts in. Enabling controllers fails
// with EBUSY while any process is in that cgroup, including an agent
// `docker exec` that raced the keeper, so move every process into the keeper
// child and retry. Once controllers are enabled, runc places later exec
// processes in the init process's cgroup.
const budgetKeeperScript = `set -eu
cg=/sys/fs/cgroup
mkdir "$cg/keeper"
enable=""
for c in $(cat "$cg/cgroup.controllers"); do enable="$enable +$c"; done
i=0
until {
  while read -r pid; do echo "$pid" > "$cg/keeper/cgroup.procs" || :; done < "$cg/cgroup.procs"
  echo $enable > "$cg/cgroup.subtree_control"
} 2>/dev/null; do
  i=$((i+1))
  [ "$i" -lt 100 ] || exit 1
  sleep 0.1
done
if [ -f "$cg/memory.oom.group" ]; then echo 1 > "$cg/memory.oom.group"; fi
exec sleep 2147483647`

// budgetReadScript prints each requested file that exists below the budget
// container's cgroup namespace root, preceded by a section header.
const budgetReadScript = `set -e
cd /sys/fs/cgroup
for f do
  if [ -f "$f" ]; then printf '==> %s\n' "$f"; cat "$f"; fi
done`

// budgetPlacementScript requires each named cgroup directly below the budget
// cgroup to exist and contain processes.
const budgetPlacementScript = `set -e
for id do
  grep -qx 'populated 1' "/sys/fs/cgroup/$id/cgroup.events"
done`

// budgetInodeScript lists the cgroup directories below the budget cgroup with
// the given inode.
const budgetInodeScript = `find /sys/fs/cgroup -mindepth 1 -type d -inum "$1"`

var budgetFileNamePattern = regexp.MustCompile(`^[a-z][a-z_.]*$`)

func budgetContainerName(workerName string) string { return workerName + budgetContainerSuffix }

// prepareBudgetGroup starts the per-worker budget container and returns the
// group once Docker's limits and the keeper's controller delegation are in
// place. name is the worker (or probe) container base name.
func (p *Provider) prepareBudgetGroup(ctx context.Context, name, workerID, poolID string, resources core.Resources, weight int, markerDir string) (aggregateGroup, error) {
	group := aggregateGroup{Driver: budgetContainerDriver, Container: budgetContainerName(name), Worker: workerID}
	if markerDir != "" {
		recorded, err := readAggregateMarker(markerDir)
		if os.IsNotExist(err) {
			// Persist the name before Docker can create the container.
			// An overlapping create may already have recorded the ID.
			err = publishAggregateMarker(markerDir, group, false)
			if err != nil && !os.IsExist(err) {
				return group, &aggregateParentError{stage: "persist budget container", err: err}
			}
			recorded, err = readAggregateMarker(markerDir)
		}
		switch {
		case err != nil:
			return group, &aggregateParentError{stage: "read budget container marker", err: err}
		case recorded.Driver != group.Driver || recorded.Container != group.Container || recorded.Worker != group.Worker || !validBudgetGroup(recorded):
			return group, &aggregateParentError{stage: "read budget container marker", err: errors.New("invalid budget container marker")}
		default:
			group = recorded
		}
	}

	recordedID := group.budgetID()
	id, recovered, err := p.startBudgetContainer(ctx, group.budgetRef(), workerID, poolID, resources, weight)
	group.recovered = recovered || recordedID != ""
	if err != nil {
		return group, err
	}
	if recordedID == "" {
		group = group.withBudgetID(id)
		if markerDir != "" {
			if err := writeAggregateMarker(markerDir, group); err != nil {
				return group, &aggregateParentError{stage: "persist budget container", err: err}
			}
		}
	}
	if err := p.waitForBudgetDelegation(ctx, group); err != nil {
		return group, &aggregateParentError{stage: "delegate budget controllers", err: err}
	}
	return group, nil
}

func (g aggregateGroup) withBudgetID(id string) aggregateGroup {
	g.Parent = budgetCgroupParent + "/" + id
	g.RelativePath = strings.TrimPrefix(g.Parent, "/")
	return g
}

// budgetID is the budget container's ID, persisted in the marker as the last
// element of Parent. It is empty for a marker written before `docker run`.
func (g aggregateGroup) budgetID() string {
	id, ok := strings.CutPrefix(g.Parent, budgetCgroupParent+"/")
	if !ok || !containerIDPattern.MatchString(id) {
		return ""
	}
	return id
}

// budgetRef addresses the budget container by ID whenever it is known. Only a
// create that crashed before `docker run` returned falls back to the name.
func (g aggregateGroup) budgetRef() string {
	if id := g.budgetID(); id != "" {
		return id
	}
	return g.Container
}

// startBudgetContainer reuses a running owned keeper for a replay. A
// recorded ID fixes the keeper identity for the lifetime of the worker.
func (p *Provider) startBudgetContainer(ctx context.Context, ref, workerID, poolID string, resources core.Resources, weight int) (id string, recovered bool, err error) {
	existing, found, err := p.inspectBudgetContainer(ctx, ref, workerID)
	switch {
	case err != nil:
		return "", false, &aggregateParentError{stage: "inspect budget container", err: err}
	case found && !existing.Owned:
		return "", false, &aggregateParentError{stage: "budget container name in use", err: errors.New("container is not owned by this worker")}
	case found && existing.Running:
		return existing.ID, true, nil
	case found || containerIDPattern.MatchString(ref):
		return "", found, &aggregateParentError{stage: "recover budget container", err: errors.New("budget container is missing or stopped")}
	}

	out, err := p.run.Run(ctx, p.cfg.DockerBinary, p.budgetRunArgs(ref, workerID, poolID, resources, weight)...)
	if err != nil {
		return "", false, &aggregateParentError{stage: "start budget container", err: err}
	}
	id, err = p.resolveRunContainerID(ctx, ref, out)
	if err != nil || !containerIDPattern.MatchString(id) {
		return "", false, &aggregateParentError{stage: "resolve budget container", err: errors.New("invalid container id")}
	}
	return id, false, nil
}

func (p *Provider) budgetRunArgs(container, workerID, poolID string, resources core.Resources, weight int) []string {
	args := []string{
		"run", "-d",
		"--pull", p.helperPullPolicy(),
		"--name", container,
		"--label", "io.runnerhub.worker=" + workerID,
		"--label", "io.runnerhub.pool=" + poolID,
		"--label", "io.runnerhub.role=budget",
		"--privileged",
		"--cgroupns", "private",
		"--network", "none",
		"--read-only",
		// Keep the keeper alive through a group OOM so the limits stay
		// observable; oom_score_adj -1000 is exempt from memory.oom.group.
		"--oom-score-adj", "-1000",
		// A daemon default-pids-limit on this cgroup would silently cap the
		// whole worker; the other aggregate modes set no pids limit either.
		"--pids-limit", "-1",
		"--cgroup-parent", budgetCgroupParent,
	}
	if strings.HasPrefix(workerID, probePrefix) && container == budgetContainerName(workerID) {
		args = append(args, "--label", "io.runnerhub.cgroup-probe="+workerID)
	}
	if resources.CPUMillis > 0 {
		args = append(args, "--cpus", strconv.FormatFloat(float64(resources.CPUMillis)/1000, 'f', 3, 64))
	}
	if resources.MemoryBytes > 0 {
		// Docker's default --memory-swap (2x) caps memory.swap.max at the
		// memory limit, matching the host-cgroup and systemd modes.
		args = append(args, "--memory", strconv.FormatInt(resources.MemoryBytes, 10))
	}
	args = append(args, cpuSharesArgs(weight)...)
	return append(args, "--entrypoint", "/bin/sh", p.cfg.DinDImage, "-c", budgetKeeperScript)
}

// aggregateSidecarArgs places a privileged DinD sidecar below the worker's
// aggregate group. In budget mode the sidecar's private cgroup namespace keeps
// its writable cgroup view and its nested containers below the budget cgroup,
// so request it explicitly instead of inheriting the daemon's default mode.
func aggregateSidecarArgs(group aggregateGroup) []string {
	if group.Parent == "" {
		return nil
	}
	args := []string{"--cgroup-parent", group.Parent}
	if group.Driver == budgetContainerDriver {
		args = append(args, "--cgroupns", "private")
	}
	return args
}

// budgetFailureReason publishes only the fixed stage label (never Docker
// output, which may contain host paths).
func budgetFailureReason(err error) string {
	const reason = "budget_container_failed"
	var parentErr *aggregateParentError
	if !errors.As(err, &parentErr) {
		return reason
	}
	if errors.Is(err, errAggregateControllersUnavailable) {
		return fmt.Sprintf("%s (%s: cpu or memory controller unavailable)", reason, parentErr.stage)
	}
	return fmt.Sprintf("%s (%s)", reason, parentErr.stage)
}

// budgetContainer is what Docker reports about a container with a budget
// container's name.
type budgetContainer struct {
	ID      string
	Running bool
	// Owned: RunnerHub budget role and the expected worker label.
	Owned bool
}

const budgetInspectFormat = `{{.Id}}|{{index .Config.Labels "io.runnerhub.role"}}|{{index .Config.Labels "io.runnerhub.worker"}}|{{.State.Running}}`

// inspectBudgetContainer looks up a budget container by full ID or, only
// before its ID is known, by name. found is false only when Docker confirms
// no such container; any other Docker error is returned as err so callers can
// treat it as transient. A lookup by ID is owned only by that exact container.
func (p *Provider) inspectBudgetContainer(ctx context.Context, name, workerID string) (c budgetContainer, found bool, err error) {
	byID := containerIDPattern.MatchString(name)
	if !byID && !budgetContainerNamePattern.MatchString(name) {
		return budgetContainer{}, false, fmt.Errorf("invalid budget container %q", name)
	}
	ctx, cancel := context.WithTimeout(ctx, budgetExecTimeout)
	defer cancel()
	out, err := p.run.Run(ctx, p.cfg.DockerBinary, "inspect", name, "--format", budgetInspectFormat)
	if err != nil {
		if isNoSuchContainer(err) {
			return budgetContainer{}, false, nil
		}
		return budgetContainer{}, false, err
	}
	fields := strings.Split(lastLine(out), "|")
	if len(fields) != 4 || !containerIDPattern.MatchString(fields[0]) {
		return budgetContainer{}, true, fmt.Errorf("unexpected inspect output for %s", name)
	}
	return budgetContainer{
		ID:      fields[0],
		Owned:   fields[1] == "budget" && fields[2] == workerID && (!byID || fields[0] == name),
		Running: fields[3] == "true",
	}, true, nil
}

func isNoSuchContainer(err error) bool {
	if err == nil {
		return false
	}
	detail := strings.ToLower(err.Error())
	return strings.Contains(detail, "no such container") || strings.Contains(detail, "no such object")
}

// budgetContainerGone is true only when Docker confirms the group's budget
// container, looked up by its persisted ID, is missing, foreign or stopped. A
// same-named replacement has another ID, so it never stands in for the
// original. A Docker error is not confirmation: callers treat it as
// transient.
func (p *Provider) budgetContainerGone(ctx context.Context, group aggregateGroup) bool {
	id := group.budgetID()
	if id == "" {
		return true
	}
	c, found, err := p.inspectBudgetContainer(ctx, id, group.Worker)
	if err != nil {
		return false
	}
	return !found || !c.Owned || !c.Running
}

// budgetGroupExec runs script in the group's budget container, addressed by
// its persisted ID, never by name.
func (p *Provider) budgetGroupExec(ctx context.Context, group aggregateGroup, script string, args ...string) (string, error) {
	id := group.budgetID()
	if id == "" {
		return "", fmt.Errorf("budget container %q has no recorded ID", group.Container)
	}
	return p.budgetExec(ctx, id, script, args...)
}

func (p *Provider) waitForBudgetDelegation(ctx context.Context, group aggregateGroup) error {
	var last error
	for i := 0; i < 40; i++ {
		files, err := p.readBudgetFiles(ctx, group, "cgroup.subtree_control")
		if err == nil {
			enabled := strings.Fields(files["cgroup.subtree_control"])
			if containsString(enabled, "cpu") && containsString(enabled, "memory") {
				return nil
			}
			err = errAggregateControllersUnavailable
		}
		last = err
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(250 * time.Millisecond):
		}
	}
	return last
}

func containsString(values []string, want string) bool {
	for _, v := range values {
		if v == want {
			return true
		}
	}
	return false
}

// Budget execs read a few cgroup files; a worker pinned at memory.max can make
// them stall, so bound every exec and removal.
const (
	budgetExecTimeout   = 15 * time.Second
	budgetRemoveTimeout = time.Minute
)

func (p *Provider) budgetExec(ctx context.Context, container, script string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, budgetExecTimeout)
	defer cancel()
	argv := append([]string{"exec", container, "sh", "-c", script, "runnerhub-budget"}, args...)
	return p.run.Run(ctx, p.cfg.DockerBinary, argv...)
}

// removeBudgetContainer removes the named budget container only after
// verifying RunnerHub ownership and the worker label, and removes it by ID.
// A missing or foreign container is left alone and is not an error.
func (p *Provider) removeBudgetContainer(ctx context.Context, container, workerID string) error {
	c, found, err := p.inspectBudgetContainer(ctx, container, workerID)
	if err != nil {
		return fmt.Errorf("inspect budget container before removal: %w", err)
	}
	if !found || !c.Owned {
		return nil
	}
	return p.removeBudgetContainerID(ctx, c.ID)
}

func (p *Provider) removePendingBudgetContainer(ctx context.Context, dir string, group aggregateGroup) error {
	c, found, err := p.inspectBudgetContainer(ctx, group.Container, group.Worker)
	if err != nil {
		return fmt.Errorf("inspect pending budget container before removal: %w", err)
	}
	if !found || !c.Owned {
		return nil
	}
	if err := writeAggregateMarker(dir, group.withBudgetID(c.ID)); err != nil {
		return fmt.Errorf("record pending budget container before removal: %w", err)
	}
	return p.removeBudgetContainerID(ctx, c.ID)
}

func (p *Provider) removeBudgetContainerID(ctx context.Context, id string) error {
	ctx, cancel := context.WithTimeout(ctx, budgetRemoveTimeout)
	defer cancel()
	if _, err := p.run.Run(ctx, p.cfg.DockerBinary, "rm", "-f", "-v", id); err != nil && !isNoSuchContainer(err) {
		return fmt.Errorf("remove budget container: %w", err)
	}
	return nil
}

var budgetContainerNamePattern = regexp.MustCompile(`^runnerhub-[a-z0-9-]+-budget$`)

// readBudgetFiles reads cgroup interface files of the budget cgroup through
// the budget container's own cgroup namespace. Missing files are omitted.
func (p *Provider) readBudgetFiles(ctx context.Context, group aggregateGroup, names ...string) (map[string]string, error) {
	if !budgetContainerNamePattern.MatchString(group.Container) {
		return nil, fmt.Errorf("invalid budget container %q", group.Container)
	}
	for _, name := range names {
		if !budgetFileNamePattern.MatchString(name) {
			return nil, fmt.Errorf("invalid cgroup file name %q", name)
		}
	}
	out, err := p.budgetGroupExec(ctx, group, budgetReadScript, names...)
	if err != nil {
		return nil, err
	}
	return parseBudgetFiles(out), nil
}

func parseBudgetFiles(out string) map[string]string {
	files := map[string]string{}
	current := ""
	var b strings.Builder
	flush := func() {
		if current != "" {
			files[current] = b.String()
		}
		b.Reset()
	}
	for _, line := range strings.Split(out, "\n") {
		if name, ok := strings.CutPrefix(line, budgetSectionPrefix); ok && budgetFileNamePattern.MatchString(name) {
			flush()
			current = name
			continue
		}
		if current != "" {
			b.WriteString(line)
			b.WriteByte('\n')
		}
	}
	flush()
	return files
}

// verifyBudgetPlacement proves the given containers' cgroups exist directly
// below the budget cgroup and are populated.
func (p *Provider) verifyBudgetPlacement(ctx context.Context, group aggregateGroup, containerIDs ...string) error {
	for _, id := range containerIDs {
		if !containerIDPattern.MatchString(id) {
			return fmt.Errorf("invalid container id %q", id)
		}
	}
	if _, err := p.budgetGroupExec(ctx, group, budgetPlacementScript, containerIDs...); err != nil {
		return fmt.Errorf("containers are not populated below the budget cgroup: %w", err)
	}
	return nil
}

// budgetNestedContained proves the nested probe container's cgroup, named by
// identity as "<sidecar-namespace path> <inode>", is the sidecar's own subtree
// below the budget cgroup.
func (p *Provider) budgetNestedContained(ctx context.Context, group aggregateGroup, sidecarID, nestedID, identity string) error {
	rel, inode, err := parseNestedIdentity(nestedID, identity)
	if err != nil {
		return err
	}
	if !containerIDPattern.MatchString(sidecarID) {
		return fmt.Errorf("invalid sidecar id %q", sidecarID)
	}
	out, err := p.budgetGroupExec(ctx, group, budgetInodeScript, strconv.FormatUint(inode, 10))
	if err != nil {
		return err
	}
	want := budgetCgroupMount + "/" + sidecarID + rel
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		if strings.TrimSpace(line) == want {
			return nil
		}
	}
	return fmt.Errorf("nested container %s cgroup (inode %d) not found below the budget cgroup", nestedID, inode)
}

const aggregateMarkerName = "aggregate-cgroup.json"

func readAggregateMarker(dir string) (aggregateGroup, error) {
	data, err := os.ReadFile(filepath.Join(dir, aggregateMarkerName))
	if err != nil {
		return aggregateGroup{}, err
	}
	var group aggregateGroup
	err = json.Unmarshal(data, &group)
	return group, err
}

func writeAggregateMarker(dir string, group aggregateGroup) error {
	return publishAggregateMarker(dir, group, true)
}

func publishAggregateMarker(dir string, group aggregateGroup, replace bool) error {
	marker, err := json.Marshal(group)
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".aggregate-cgroup-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, writeErr := f.Write(marker)
	if err := errors.Join(writeErr, f.Close()); err != nil {
		return err
	}
	target := filepath.Join(dir, aggregateMarkerName)
	if !replace {
		return os.Link(f.Name(), target)
	}
	return os.Rename(f.Name(), target)
}

func validBudgetGroup(group aggregateGroup) bool {
	if !budgetContainerNamePattern.MatchString(group.Container) {
		return false
	}
	if group.Parent == "" && group.RelativePath == "" {
		return true // persisted before the container was started
	}
	id, ok := strings.CutPrefix(group.Parent, budgetCgroupParent+"/")
	return ok && containerIDPattern.MatchString(id) && group.RelativePath == strings.TrimPrefix(group.Parent, "/")
}
