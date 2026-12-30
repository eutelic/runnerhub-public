package docker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/hostinfo"
	"github.com/eutelic/runnerhub/internal/images"
	"github.com/eutelic/runnerhub/internal/provider"
	"github.com/eutelic/runnerhub/internal/publicerr"
)

const (
	workerContainerPrefix = "runnerhub-"
	workerCleanupPrefix   = "worker:"
	maxDiagnosticsBytes   = 4096
	runnerUID             = 1001
	runnerGID             = 1001
	dindSocketDir         = "/run/runnerhub-docker"
	dindSocketPath        = dindSocketDir + "/docker.sock"
)

var detachedContainerIDPattern = regexp.MustCompile(`^[0-9a-f]{64}$`)
var dockerBytePattern = regexp.MustCompile(`(?i)^([0-9]+(?:\.[0-9]+)?)\s*([kmgt]?i?b)$`)
var workerStateNamePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,47}$`)

type secretPattern struct {
	re   *regexp.Regexp
	repl string
}

var diagnosticSecretPatterns = []secretPattern{
	{publicerr.SignedLink, "${1}[REDACTED]"},
	{regexp.MustCompile(`(?i)(authorization\s*:\s*(?:bearer|token|basic)\s+)\S+`), "$1[REDACTED]"},
	{regexp.MustCompile(`(?i)(bearer\s+)[A-Za-z0-9._~+/=-]+`), "$1[REDACTED]"},
	{regexp.MustCompile(`(?i)(github_pat_|gh[pousr]_)[A-Za-z0-9_]{12,}`), "$1[REDACTED]"},
	{regexp.MustCompile(`(?i)(vcp_)[A-Za-z0-9_-]{12,}`), "$1[REDACTED]"},
	{regexp.MustCompile(`\beyJ[A-Za-z0-9_-]{20,}\.[A-Za-z0-9_-]{20,}\.[A-Za-z0-9_-]{10,}\b`), "[REDACTED-JWT]"},
	{regexp.MustCompile(`(?i)((?:token|secret|password|jitconfig)\s*[=:]\s*)\S+`), "$1[REDACTED]"},
	{regexp.MustCompile(`[A-Za-z0-9_-]{96,}`), "[REDACTED-LONG-TOKEN]"},
}

type CommandRunner interface {
	Run(context.Context, string, ...string) (string, error)
}

type execRunner struct{}

func (execRunner) Run(ctx context.Context, name string, args ...string) (string, error) {
	b, err := exec.CommandContext(ctx, name, args...).CombinedOutput()
	if err != nil {
		return string(b), fmt.Errorf("%s: %w: %s", name, err, sanitize(string(b)))
	}
	return string(b), nil
}

type Config struct {
	DockerBinary           string
	PortProbeImage         string
	StateDir               string
	CgroupRoot             string
	AllowedImages          []string
	HostID                 string
	DefaultWorkdirBytes    int64
	PullPolicy             string
	DinDImage              string
	AllowPrivilegedWorkers bool
	// BudgetContainers opts cgroupfs hosts whose agent cannot write the host
	// cgroup hierarchy into per-worker budget containers
	// (RUNNERHUB_DOCKER_BUDGET_CONTAINER). Off keeps legacy x2 accounting.
	BudgetContainers bool
	// EgressDNS lists the IPv4 resolvers of internet-only workers, which cannot
	// reach a resolver on the LAN (RUNNERHUB_EGRESS_DNS).
	EgressDNS []string
	// IsolateWorkers gives every open worker a bridge network of its own, so
	// that jobs cannot reach each other's containers
	// (RUNNERHUB_DOCKER_ISOLATE_WORKERS).
	IsolateWorkers bool
	RegistryMirror RegistryMirrorConfig
}

type Provider struct {
	pulls         sync.Map // pinned image reference to *imagePull
	cfg           Config
	run           CommandRunner
	allowed       map[string]struct{}
	aggregate     *aggregateState
	egress        *egressState
	resourceAudit *resourceAuditCache
	mirror        registryMirrorState
	networksSwept atomic.Int64 // when unused worker networks were last removed
	// Overridden by tests of the job diagnostics path.
	stream       streamFunc
	redactJobLog func(raw string, known []string) (string, bool, error)
}

func New(cfg Config) (*Provider, error) {
	p, err := newWithRunner(cfg, execRunner{})
	if err == nil {
		p.resourceAudit = &resourceAuditCache{}
	}
	return p, err
}

func newWithRunner(cfg Config, r CommandRunner) (*Provider, error) {
	if cfg.DockerBinary == "" {
		cfg.DockerBinary = "docker"
	}
	if cfg.StateDir == "" {
		cfg.StateDir = "/var/lib/runnerhub"
	}
	if cfg.CgroupRoot == "" {
		cfg.CgroupRoot = "/sys/fs/cgroup"
	}
	if cfg.DefaultWorkdirBytes <= 0 {
		cfg.DefaultWorkdirBytes = 20 << 30
	}
	if len(cfg.AllowedImages) == 0 {
		cfg.AllowedImages = []string{images.DefaultRunnerImage}
	}
	if cfg.PullPolicy == "" {
		cfg.PullPolicy = "always"
	}
	if cfg.DinDImage == "" {
		cfg.DinDImage = images.DefaultDinDImage
	}
	switch cfg.PullPolicy {
	case "always", "missing", "never":
	default:
		return nil, fmt.Errorf("unsupported Docker pull policy %q; expected always, missing, or never", cfg.PullPolicy)
	}
	if cfg.AllowPrivilegedWorkers {
		if err := images.ValidatePinned(cfg.DinDImage); err != nil {
			return nil, fmt.Errorf("Docker-in-Docker image must be digest-pinned when privileged workers are enabled: %w", err)
		}
	}
	dns, err := parseEgressDNS(cfg.EgressDNS)
	if err != nil {
		return nil, err
	}
	cfg.EgressDNS = dns
	if err := cfg.RegistryMirror.normalize(cfg.AllowPrivilegedWorkers); err != nil {
		return nil, err
	}
	a := map[string]struct{}{}
	allowed := make([]string, 0, len(cfg.AllowedImages))
	for _, i := range cfg.AllowedImages {
		i = images.ReplaceRetired(i)
		allowed = append(allowed, i)
		a[i] = struct{}{}
	}
	cfg.AllowedImages = allowed
	return &Provider{cfg: cfg, run: r, allowed: a, aggregate: newAggregateState(), egress: newEgressState(cfg.StateDir), stream: streamCommand, redactJobLog: redactJobLog}, nil
}

func (p *Provider) Capabilities(ctx context.Context) (provider.Capabilities, error) {
	if _, err := p.run.Run(ctx, p.cfg.DockerBinary, "version", "--format", "{{.Server.Version}}"); err != nil {
		return provider.Capabilities{}, err
	}
	p.retryDinDStartupCleanup(ctx)
	p.maintainRegistryMirror(ctx)
	p.sweepWorkerNetworks(ctx)
	isolationModes := []core.IsolationMode{core.IsolationContainerTrusted}
	features := map[string]bool{
		"ephemeral":        true,
		"publishedPorts":   false,
		"dockerSocket":     false,
		"dockerInDocker":   false,
		"containerActions": false,
		"resourceUsage":    true,
	}
	labels := map[string]string{
		"isolation.container-trusted": "true",
	}
	aggregate, version, driver, reason := p.aggregateResourceGroupCapabilities(ctx)
	if p.cfg.AllowPrivilegedWorkers {
		isolationModes = append(isolationModes, core.IsolationContainerDinD)
		features["dockerInDocker"] = true
		features["containerActions"] = true
		labels["isolation.container-dind"] = "true"
		if version == "2" {
			features["cgroupV2"] = true
			labels["docker.cgroup-version"] = version
		}
		if driver != "" {
			labels["docker.cgroup-driver"] = driver
		}
		if aggregate {
			features[aggregateResourceFeature] = true
			if p.aggregateBudgetMode() {
				labels["docker.aggregate-mode"] = budgetContainerDriver
			}
		} else if reason != "" {
			labels["docker.aggregate-fallback-reason"] = reason
		}
		if p.cfg.RegistryMirror.Enabled {
			labels["docker.registry-mirror"], _ = p.registryMirrorStatus()
		}
	}
	if reason := p.networksExhausted(); reason != "" && p.cfg.IsolateWorkers {
		labels[core.WorkerNetworkUnavailableTag] = reason
	}
	egress := p.egressCapability()
	if egress.supported {
		features[egressFeature] = true
	} else {
		labels[core.EgressUnavailableReasonTag] = egress.reason
	}
	if egress.isolation != "" {
		labels[core.EgressIsolationTag] = egress.isolation
	}
	return provider.Capabilities{
		Provider:       "docker",
		OS:             runtime.GOOS,
		Architecture:   runtime.GOARCH,
		Capacity:       hostinfo.Capacity(p.cfg.StateDir),
		IsolationModes: isolationModes,
		Features:       features,
		Labels:         labels,
		ResourceAudit:  p.resourceAudit.snapshot(ctx, p.collectResourceAudit),
	}, nil
}

func (p *Provider) Validate(_ context.Context, s provider.WorkerSpec) error {
	if err := requireSupported(s); err != nil {
		return err
	}
	if strings.TrimSpace(s.WorkerID) == "" || strings.TrimSpace(s.PoolID) == "" || strings.TrimSpace(s.RunnerName) == "" || s.JITConfig == "" {
		return errors.New("worker id, pool id, runner name and jit config are required")
	}
	switch s.Isolation {
	case core.IsolationContainerTrusted:
	case core.IsolationContainerDinD:
		if !p.cfg.AllowPrivilegedWorkers {
			return errors.New("container-dind requires host RUNNERHUB_ALLOW_PRIVILEGED_WORKERS=true")
		}
	default:
		return fmt.Errorf("docker provider supports %s and %s", core.IsolationContainerTrusted, core.IsolationContainerDinD)
	}
	if _, ok := p.allowed[s.Image]; !ok {
		return fmt.Errorf("image %q is not allowlisted", s.Image)
	}
	if !core.NonNegative(s.Resources) {
		return errors.New("resource requests cannot be negative")
	}
	if s.AggregateResources && s.Isolation != core.IsolationContainerDinD {
		return errors.New("aggregate resource groups are only supported for container-dind workers")
	}
	return nil
}

func secureJITSecretForRunner(path string, uid, gid int) error {
	if err := os.Chown(path, uid, gid); err != nil {
		// Keep unit tests and non-root developer environments usable. Production
		// RunnerHub images run the agent as root; a non-root caller cannot safely
		// change ownership, so retain a read-only fallback there.
		if os.Geteuid() != 0 {
			if chmodErr := os.Chmod(path, 0o444); chmodErr != nil {
				return fmt.Errorf("set JIT secret fallback mode after chown failure: %w", chmodErr)
			}
			return nil
		}
		return fmt.Errorf("set JIT secret owner to %d:%d: %w", uid, gid, err)
	}
	if err := os.Chmod(path, 0o400); err != nil {
		return fmt.Errorf("set JIT secret mode: %w", err)
	}
	info, err := os.Stat(path)
	if err != nil {
		return fmt.Errorf("verify JIT secret: %w", err)
	}
	if got := info.Mode().Perm(); got != 0o400 {
		return fmt.Errorf("verify JIT secret mode: got %04o, want 0400", got)
	}
	return nil
}

func writeJITSecret(path string, data []byte) error {
	// The production Docker agent runs as root while the official Actions runner
	// image normally runs as UID/GID 1001. TrueNAS/ZFS ACL inheritance can narrow
	// create-mode bits, so explicitly hand ownership to the runner. DinD workers
	// re-normalize this ownership after asking the selected image for its actual
	// runner UID/GID.
	if err := os.WriteFile(path, data, 0o600); err != nil {
		return err
	}
	return secureJITSecretForRunner(path, runnerUID, runnerGID)
}

func secureDinDSocketDir(path string, uid, gid int) error {
	if err := os.Chown(path, uid, gid); err != nil {
		// Unit tests and non-root development runners may not be allowed to
		// change ownership. The production agent runs as root; locally, keeping
		// the directory owner-accessible is sufficient for command-shape tests.
		if os.Geteuid() != 0 {
			if chmodErr := os.Chmod(path, 0o700); chmodErr != nil {
				return fmt.Errorf("set DinD socket directory fallback mode after chown failure: %w", chmodErr)
			}
			return nil
		}
		return fmt.Errorf("set DinD socket directory owner to %d:%d: %w", uid, gid, err)
	}
	if err := os.Chmod(path, 0o770); err != nil {
		return fmt.Errorf("set DinD socket directory mode: %w", err)
	}
	return nil
}

func (p *Provider) workerStateDir(stateWorker string) string {
	return filepath.Join(p.cfg.StateDir, "workers", stateWorker)
}

// CountLocalWorkers counts the containers of any RunnerHub worker on this Docker
// daemon, running or not.
func (p *Provider) CountLocalWorkers(ctx context.Context) (int, error) {
	out, err := p.run.Run(ctx, p.cfg.DockerBinary, "ps", "-a", "--filter", "label=io.runnerhub.worker", "--format", "{{.ID}}")
	if err != nil {
		return 0, err
	}
	return len(strings.Fields(out)), nil
}

func (p *Provider) Create(ctx context.Context, s provider.WorkerSpec) (provider.WorkerHandle, error) {
	if err := requireSupported(s); err != nil {
		return provider.WorkerHandle{}, err
	}
	return p.create(ctx, s)
}

func (p *Provider) create(ctx context.Context, s provider.WorkerSpec) (provider.WorkerHandle, error) {
	stateWorker := safeID(s.WorkerID)
	secretDir := p.workerStateDir(stateWorker)
	var cleanup provider.WorkerHandle
	if s.Isolation == core.IsolationContainerDinD && strings.TrimSpace(s.WorkerID) != "" {
		group, _ := readAggregateMarker(secretDir)
		if group.Driver == budgetContainerDriver || group.Driver == "systemd" || (s.AggregateResources && p.cfg.BudgetContainers) {
			cleanup = provider.WorkerHandle{ProviderID: workerCleanupPrefix + s.WorkerID, HostID: p.cfg.HostID}
		}
		if !s.AggregateResources {
			switch group.Driver {
			case budgetContainerDriver:
				return cleanup, errors.New("worker has a budget container but aggregate resources were not requested")
			case "systemd":
				return cleanup, errors.New("worker has a systemd resource group but aggregate resources were not requested")
			}
		}
	}
	var startup *dindStartup
	if s.Isolation == core.IsolationContainerDinD && p.cfg.AllowPrivilegedWorkers && strings.TrimSpace(s.WorkerID) != "" {
		dir, err := p.openDinDStartup(ctx, true)
		if err != nil {
			return cleanup, err
		}
		defer dir.Close()
		startup, err = p.beginDinDStartup(ctx, dir, s.WorkerID)
		if err != nil {
			if startup != nil {
				cleanup.ProviderID = startup.cleanupID()
				cleanup.HostID = p.cfg.HostID
			}
			return cleanup, err
		}
	}
	id, err := p.createWorker(ctx, s, secretDir, cleanup.ProviderID != "", startup)
	if startup != nil && startup.published {
		if err == nil {
			err = startup.clear()
		}
		if err != nil {
			rollback, cancel := context.WithTimeout(context.WithoutCancel(ctx), dindCleanupTimeout)
			defer cancel()
			if cleanupErr := p.cleanupDinDStartup(rollback, startup); cleanupErr != nil {
				return provider.WorkerHandle{ProviderID: startup.cleanupID(), HostID: p.cfg.HostID}, errors.Join(err, cleanupErr)
			}
			if !startup.Replay {
				return provider.WorkerHandle{}, err
			}
		}
	}
	if err != nil {
		if id != "" {
			cleanup = provider.WorkerHandle{ProviderID: id, HostID: p.cfg.HostID}
		}
		if cleanup.ProviderID == "" && s.Isolation == core.IsolationContainerDinD && s.AggregateResources {
			group, _ := p.workerAggregateGroup(stateWorker)
			if errors.Is(err, errSystemdCleanupPending) || group.Driver == "systemd" {
				cleanup = provider.WorkerHandle{ProviderID: workerCleanupPrefix + s.WorkerID, HostID: p.cfg.HostID}
			}
		}
		return cleanup, err
	}
	return provider.WorkerHandle{ProviderID: id, HostID: p.cfg.HostID}, nil
}

func (p *Provider) createWorker(ctx context.Context, s provider.WorkerSpec, secretDir string, keepForDelete bool, startup *dindStartup) (string, error) {
	if s.Image == "" {
		s.Image = images.DefaultRunnerImage
	}
	// A control plane that hasn't been updated yet still asks for the old image.
	s.Image = images.ReplaceRetired(s.Image)
	if err := p.Validate(ctx, s); err != nil {
		return "", err
	}
	if err := p.prepareWorkerImages(ctx, s); err != nil {
		// A redelivery may already own containers from a lost create reply.
		if _, statErr := os.Stat(secretDir); !os.IsNotExist(statErr) {
			return workerCleanupPrefix + s.WorkerID, err
		}
		return "", err
	}
	if err := os.MkdirAll(secretDir, 0o700); err != nil {
		return "", err
	}
	jitPath := filepath.Join(secretDir, "jitconfig")
	if err := writeJITSecret(jitPath, []byte(s.JITConfig)); err != nil {
		if !keepForDelete && (startup == nil || !startup.Replay) {
			_ = os.RemoveAll(secretDir)
		}
		return "", err
	}

	defer p.egress.endStart(s.WorkerID)
	if s.Isolation == core.IsolationContainerTrusted {
		return p.createTrustedWorker(ctx, s, secretDir, jitPath)
	}
	id, err := p.createDinDWorker(ctx, s, secretDir, jitPath, keepForDelete, startup)
	if err != nil {
		return "", err
	}
	if startup != nil {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		if err := p.commitDinDStartup(ctx, secretDir, id); err != nil {
			return "", err
		}
	}
	return id, nil
}

// trustedWorkerStartError retains the underlying daemon error for errors.Is/As
// without copying a JIT configuration that a daemon may echo into diagnostics.
type trustedWorkerStartError struct {
	name      string
	cause     error
	jitConfig string
}

func (e *trustedWorkerStartError) Error() string {
	message := e.cause.Error()
	if e.jitConfig != "" {
		message = strings.ReplaceAll(message, e.jitConfig, "[REDACTED]")
		// Docker may JSON-escape a daemon payload before returning it.
		// Redact that representation as well without losing error identity.
		escaped, _ := json.Marshal(e.jitConfig)
		if len(escaped) > 2 {
			message = strings.ReplaceAll(message, string(escaped[1:len(escaped)-1]), "[REDACTED]")
		}
	}
	return fmt.Sprintf("start trusted Docker worker %q: %s", e.name, sanitizeDiagnostics(message))
}

func (e *trustedWorkerStartError) Unwrap() error { return e.cause }

func (p *Provider) createTrustedWorker(ctx context.Context, s provider.WorkerSpec, secretDir, jitPath string) (string, error) {
	name := workerContainerName(s.WorkerID)
	network, err := p.prepareEgress(ctx, s, secretDir)
	if err != nil {
		rollback, cancel := context.WithTimeout(context.WithoutCancel(ctx), dindCleanupTimeout)
		defer cancel()
		p.discardWorkerState(rollback, secretDir)
		return workerCleanupPrefix + s.WorkerID, err
	}
	// Blocks sudo. DinD workers leave it out: their jobs already control a
	// privileged daemon, so it would only break steps such as sudo apt-get.
	args := append(p.runnerArgs(s, name, jitPath), "--security-opt", "no-new-privileges")
	args = append(args, network...)
	size := s.Resources.DiskBytes
	if size <= 0 {
		size = p.cfg.DefaultWorkdirBytes
	}
	args = append(args,
		"--tmpfs", "/home/runner/_work:rw,exec,nosuid,nodev,mode=0770,uid=1001,gid=1001,size="+strconv.FormatInt(size, 10),
		s.Image,
		"/bin/bash", "-lc", `exec /home/runner/run.sh --jitconfig "$(cat /run/runnerhub/jitconfig)"`,
	)
	var out string
	if err = p.egress.startAllowed(s.WorkerID); err == nil {
		out, err = p.run.Run(ctx, p.cfg.DockerBinary, args...)
		if isContainerNameConflict(err) && p.removeUnstartedContainer(ctx, name, s.WorkerID, "runner") {
			if err = p.egress.startAllowed(s.WorkerID); err == nil {
				out, err = p.run.Run(ctx, p.cfg.DockerBinary, args...)
			}
		}
	}
	rollback, cancel := context.WithTimeout(context.WithoutCancel(ctx), dindCleanupTimeout)
	defer cancel()
	id := detachedContainerIDFromOutput(out)
	if err != nil || id == "" {
		var findErr error
		id, findErr = p.findOwnedWorkerContainer(rollback, name, s.WorkerID, "runner")
		if id == "" {
			err = errors.Join(err, findErr, ctx.Err(), errors.New("inspect returned no valid container id for owned runner"))
		}
	}
	if id != "" {
		err = ctx.Err()
		if err == nil {
			err = os.WriteFile(filepath.Join(secretDir, "provider-id"), []byte(id), 0o600)
		}
		if err == nil {
			err = p.egress.startAllowed(s.WorkerID)
		}
		if err == nil {
			return id, nil
		}
		err = errors.Join(err, p.removeWorkerContainer(rollback, id))
	}
	// A cancelled Docker client can exit before the daemon publishes the container.
	// Preserve a retry target even when inspection found nothing.
	p.discardWorkerState(rollback, secretDir)
	return workerCleanupPrefix + s.WorkerID, &trustedWorkerStartError{name: name, cause: err, jitConfig: s.JITConfig}
}

func (p *Provider) createDinDWorker(ctx context.Context, s provider.WorkerSpec, secretDir, jitPath string, keepForDelete bool, startup *dindStartup) (string, error) {
	var createdGroup aggregateGroup
	var prepareErr error
	defer func() {
		// Let Delete verify worker containers before cleaning up any durable
		// aggregate marker or pending systemd record.
		if startup.published || startup.Replay || keepForDelete || createdGroup.Driver == "systemd" || errors.Is(prepareErr, errSystemdCleanupPending) {
			return
		}
		if createdGroup.Parent != "" {
			rollback, cancel := context.WithTimeout(context.WithoutCancel(ctx), dindCleanupTimeout)
			defer cancel()
			_ = p.cleanupAggregateGroup(rollback, createdGroup)
			p.aggregate.mu.Lock()
			delete(p.aggregate.cpu, safeID(s.WorkerID))
			p.aggregate.mu.Unlock()
		}
		_ = os.RemoveAll(secretDir)
	}()

	workDir := filepath.Join(secretDir, "work")
	runDir := filepath.Join(secretDir, "dind-run")
	externalsDir := filepath.Join(secretDir, "dind-externals")
	for _, dir := range []string{workDir, runDir, externalsDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return "", err
		}
	}

	createdGroup, prepareErr = p.prepareAggregateResourceGroup(ctx, s, secretDir)
	if prepareErr != nil {
		return "", prepareErr
	}
	runnerDockerGroup, err := p.prepareDinDPaths(ctx, s.Image, jitPath, workDir, runDir, externalsDir)
	if err != nil {
		return "", err
	}

	network, err := p.prepareDinDStart(ctx, startup, s, secretDir)
	if err != nil {
		return "", err
	}
	dns, err := p.dindDNSArgs(ctx, s)
	if err != nil {
		return "", err
	}
	name := workerContainerName(s.WorkerID)
	mirror := p.registryMirrorForWorker(ctx, s, secretDir)
	runnerArgs := append(p.runnerArgs(s, name, jitPath), mirror.runner...)
	runnerArgs = append(runnerArgs, network...)
	runnerBootstrap := `set -eu
while [ ! -f /run/runnerhub-docker/ready ]; do sleep 0.1; done
attempts="${RUNNER_WAIT_FOR_DOCKER_IN_SECONDS:-120}"
i=0
while [ "$i" -lt "$attempts" ]; do
  if docker info >/dev/null 2>&1; then
    exec /home/runner/run.sh --jitconfig "$(cat /run/runnerhub/jitconfig)"
  fi
  i=$((i+1))
  sleep 1
done
echo "RunnerHub DinD readiness failed in runner process" >&2
id >&2 || true
ls -ldn /run/runnerhub-docker >&2 || true
stat -c '%n mode=%a uid=%u gid=%g type=%F' /run/runnerhub-docker/docker.sock >&2 || true
docker info >&2 || true
exit 1`
	runnerArgs = append(runnerArgs,
		"--label", dindStartupLabel+"="+startup.Token,
		"--group-add", runnerDockerGroup,
		"--mount", "type=bind,src="+workDir+",dst=/home/runner/_work",
		"--mount", "type=bind,src="+runDir+",dst="+dindSocketDir,
		"--env", "DOCKER_HOST=unix://"+dindSocketPath,
		"--env", "RUNNER_WAIT_FOR_DOCKER_IN_SECONDS=120",
		s.Image,
		"/bin/bash", "-lc", runnerBootstrap,
	)
	runnerID, err := p.startDinDContainer(ctx, startup, name, "runner", "", runnerArgs)
	if err != nil {
		return "", err
	}

	dindName := name + "-dind"
	dindArgs := []string{
		"run", "-d",
		"--pull", p.workerPullPolicy(p.cfg.DinDImage),
		"--name", dindName,
		"--label", "io.runnerhub.worker=" + s.WorkerID,
		"--label", "io.runnerhub.pool=" + s.PoolID,
		"--label", "io.runnerhub.role=dind",
		"--label", dindStartupLabel + "=" + startup.Token,
		"--label", "io.runnerhub.parent=" + runnerID,
		"--privileged",
		"--network", "container:" + runnerID,
		"--mount", "type=bind,src=" + workDir + ",dst=/home/runner/_work",
		"--mount", "type=bind,src=" + runDir + ",dst=" + dindSocketDir,
		"--mount", "type=bind,src=" + externalsDir + ",dst=/home/runner/externals,readonly",
	}
	dindArgs = append(dindArgs, aggregateSidecarArgs(createdGroup)...)
	if createdGroup.Parent == "" {
		dindArgs = append(dindArgs, cpuSharesArgs(s.CPUWeight)...)
	}
	// Keep individual container ceilings as a defensive bound. On verified
	// aggregate-capable hosts the shared parent cgroup is the authoritative
	// logical-worker CPU/RAM budget; on legacy hosts the scheduler conservatively
	// reserves one full envelope for each outer container.
	if s.Resources.CPUMillis > 0 {
		dindArgs = append(dindArgs, "--cpus", strconv.FormatFloat(float64(s.Resources.CPUMillis)/1000, 'f', 3, 64))
	}
	if s.Resources.MemoryBytes > 0 {
		dindArgs = append(dindArgs, "--memory", strconv.FormatInt(s.Resources.MemoryBytes, 10))
	}
	dindArgs = append(dindArgs, mirror.sidecar...)
	dindArgs = append(dindArgs,
		p.cfg.DinDImage,
		"dockerd",
		"--host=unix://"+dindSocketPath,
		"--group="+runnerDockerGroup,
	)
	dindArgs = append(dindArgs, dns...)
	dindArgs = append(dindArgs, mirror.daemon...)
	dindArgs = append(dindArgs, "--registry-mirror=https://mirror.gcr.io")
	dindID, err := p.startDinDContainer(ctx, startup, dindName, "dind", runnerID, dindArgs)
	if err != nil {
		return "", fmt.Errorf("start Docker-in-Docker sidecar: %w", err)
	}

	if createdGroup.Parent != "" {
		if err := p.verifyAggregatePlacement(ctx, createdGroup, runnerID, dindID); err != nil {
			p.disableAggregateResourceGroups()
			return "", err
		}
	}

	return runnerID, p.egress.startAllowed(s.WorkerID)
}

func (p *Provider) prepareDinDPaths(ctx context.Context, image, jitPath, workDir, runDir, externalsDir string) (string, error) {
	// The inner Docker daemon must see the same work and runner-externals paths
	// that the runner passes when launching container actions. Initialize those
	// directories using the selected runner image and capture both the runner's
	// primary identity and the supplementary Docker group used for socket access.
	initScript := `set -eu
uid="$(id -u runner)"
gid="$(id -g runner)"
docker_gid="$(getent group docker | cut -d: -f3)"
test -n "$docker_gid"
case " $(id -G runner) " in
  *" $docker_gid "*) ;;
  *) echo "runner is not a member of docker gid $docker_gid" >&2; exit 1 ;;
esac
chown "$uid:$gid" /home/runner/_work
cp -a /home/runner/externals/. /runnerhub-externals/
printf '%s:%s:%s' "$uid" "$gid" "$docker_gid"`
	identityOut, err := p.run.Run(ctx, p.cfg.DockerBinary,
		"run", "--rm", "--pull", p.workerPullPolicy(image), "--user", "0", "--entrypoint", "/bin/bash",
		"--mount", "type=bind,src="+workDir+",dst=/home/runner/_work",
		"--mount", "type=bind,src="+externalsDir+",dst=/runnerhub-externals",
		image, "-lc", initScript,
	)
	if err != nil {
		return "", fmt.Errorf("initialize Docker-in-Docker worker paths: %w", err)
	}
	identityFields := strings.Fields(identityOut)
	if len(identityFields) == 0 {
		return "", errors.New("runner image returned no runner identity")
	}
	identity := strings.Split(identityFields[len(identityFields)-1], ":")
	if len(identity) != 3 {
		return "", fmt.Errorf("runner image returned invalid runner identity %q", sanitize(identityFields[len(identityFields)-1]))
	}
	runnerUID, err := strconv.Atoi(identity[0])
	if err != nil || runnerUID < 0 {
		return "", fmt.Errorf("runner image returned invalid runner uid %q", sanitize(identity[0]))
	}
	runnerPrimaryGID, err := strconv.Atoi(identity[1])
	if err != nil || runnerPrimaryGID < 0 {
		return "", fmt.Errorf("runner image returned invalid runner primary gid %q", sanitize(identity[1]))
	}
	runnerDockerGID, err := strconv.Atoi(identity[2])
	if err != nil || runnerDockerGID < 0 {
		return "", fmt.Errorf("runner image returned invalid docker gid %q", sanitize(identity[2]))
	}
	if err := secureJITSecretForRunner(jitPath, runnerUID, runnerPrimaryGID); err != nil {
		return "", fmt.Errorf("normalize Docker-in-Docker JIT secret ownership: %w", err)
	}
	if err := secureDinDSocketDir(runDir, runnerUID, runnerDockerGID); err != nil {
		return "", fmt.Errorf("normalize Docker-in-Docker socket directory: %w", err)
	}
	runnerDockerGroup := strconv.Itoa(runnerDockerGID)

	// Validate the exact mount topology as the image's default runner user before
	// starting the long-lived worker. This catches host ACL/user-namespace and
	// mount-shadowing problems without ever putting the JIT payload in argv.
	if _, err := p.run.Run(ctx, p.cfg.DockerBinary,
		"run", "--rm", "--pull", p.workerPullPolicy(image),
		"--group-add", runnerDockerGroup,
		"--mount", "type=bind,src="+jitPath+",dst=/run/runnerhub/jitconfig,readonly",
		"--mount", "type=bind,src="+runDir+",dst="+dindSocketDir,
		image, "/bin/bash", "-lc",
		"test -r /run/runnerhub/jitconfig && test -s /run/runnerhub/jitconfig && cat /run/runnerhub/jitconfig >/dev/null && touch /run/runnerhub-docker/.runnerhub-access-test && rm /run/runnerhub-docker/.runnerhub-access-test",
	); err != nil {
		return "", fmt.Errorf("preflight Docker-in-Docker JIT mount: %w", err)
	}
	return runnerDockerGroup, nil
}

func (p *Provider) runnerArgs(s provider.WorkerSpec, name, jitPath string) []string {
	args := []string{
		"run", "-d",
		"--pull", p.workerPullPolicy(s.Image),
		"--name", name,
		"--label", "io.runnerhub.worker=" + s.WorkerID,
		"--label", "io.runnerhub.pool=" + s.PoolID,
		"--label", "io.runnerhub.role=runner",
		"--label", "io.runnerhub.runner-name=" + s.RunnerName,
		"--mount", "type=bind,src=" + jitPath + ",dst=/run/runnerhub/jitconfig,readonly",
	}
	if parent := p.workerCgroupParent(safeID(s.WorkerID)); parent != "" {
		args = append(args, "--cgroup-parent", parent)
	} else {
		args = append(args, cpuSharesArgs(s.CPUWeight)...)
	}
	if s.Resources.CPUMillis > 0 {
		args = append(args, "--cpus", strconv.FormatFloat(float64(s.Resources.CPUMillis)/1000, 'f', 3, 64))
	}
	if s.Resources.MemoryBytes > 0 {
		args = append(args, "--memory", strconv.FormatInt(s.Resources.MemoryBytes, 10))
	}
	return args
}

func workerContainerName(workerID string) string { return workerContainerPrefix + safeID(workerID) }

func (p *Provider) resolveRunContainerID(ctx context.Context, name, out string) (string, error) {
	if id := detachedContainerIDFromOutput(out); id != "" {
		return id, nil
	}
	// Docker can emit a single warning or diagnostic line instead of an ID.
	// Never persist arbitrary daemon output as a container identifier: resolve
	// the exact named container through inspect in that case.
	id, err := p.findExact(ctx, name)
	if err != nil {
		return "", fmt.Errorf("resolve Docker container id for %q: %w", name, err)
	}
	id = strings.TrimSpace(id)
	if !detachedContainerIDPattern.MatchString(id) {
		return "", fmt.Errorf("docker created %q but inspect returned no valid container id", name)
	}
	return id, nil
}

func (p *Provider) findExact(ctx context.Context, name string) (string, error) {
	out, err := p.run.Run(ctx, p.cfg.DockerBinary, "inspect", name, "--format", "{{.ID}}")
	if err != nil {
		if isNoSuchContainer(err) {
			return "", nil
		}
		return "", err
	}
	return strings.TrimSpace(out), nil
}

func (p *Provider) Inspect(ctx context.Context, h provider.WorkerHandle) (provider.WorkerState, error) {
	if strings.TrimSpace(h.ProviderID) == "" {
		return provider.WorkerState{}, errors.New("container id required")
	}
	state, err := p.inspectContainer(ctx, h.ProviderID)
	if err != nil {
		if isNoSuchContainer(err) {
			return provider.WorkerState{State: core.WorkerDeleted, SafeDetail: "container absent"}, nil
		}
		return provider.WorkerState{}, err
	}
	_, stateWorker := p.workerIdentityForHandle(ctx, h.ProviderID)
	if p.egressLost(stateWorker) {
		return provider.WorkerState{State: core.WorkerFailed, SafeDetail: "network isolation lost: the internet-only firewall rules could not be restored, so the worker was stopped"}, nil
	}
	var agg aggregateInspection
	if stateWorker != "" && p.workerCgroupParent(stateWorker) != "" {
		if agg = p.inspectAggregate(ctx, h.ProviderID, stateWorker, state.Running); agg.failed != nil {
			return *agg.failed, nil
		}
	}
	aggregateUsage, aggregateOOM := agg.usage, agg.oom
	if state.Running {
		sidecar, err := p.findSidecarByParent(ctx, h.ProviderID)
		if err != nil {
			return provider.WorkerState{}, err
		}
		if p.handleUsesDinD(h.ProviderID) || sidecar != "" {
			if sidecar == "" {
				return provider.WorkerState{State: core.WorkerFailed, OOMKilled: aggregateOOM, SafeDetail: "Docker-in-Docker sidecar absent", Usage: aggregateUsage}, nil
			}
			dindState, err := p.inspectContainer(ctx, sidecar)
			if err != nil {
				if isNoSuchContainer(err) {
					// The sidecar vanished between listing and inspection: this is a
					// confirmed absence, not an unobservable worker.
					return provider.WorkerState{State: core.WorkerFailed, OOMKilled: aggregateOOM, SafeDetail: "Docker-in-Docker sidecar absent", Usage: aggregateUsage}, nil
				}
				return provider.WorkerState{}, err
			}
			if !dindState.Running {
				code := dindState.ExitCode
				return provider.WorkerState{State: core.WorkerFailed, ExitCode: &code, OOMKilled: dindState.OOMKilled || aggregateOOM, SafeDetail: "Docker-in-Docker sidecar exited", Diagnostics: p.collectDiagnostics(ctx, sidecar), Usage: aggregateUsage}, nil
			}
		}
		if aggregateUsage != nil {
			return provider.WorkerState{State: core.WorkerReady, OOMKilled: aggregateOOM, SafeDetail: "container running; aggregate worker cgroup enforced", Usage: aggregateUsage}, nil
		}
		if agg.unavailable {
			// Usage is telemetry: never fail a running worker over it, and do
			// not substitute per-container stats for a total-worker sample.
			return provider.WorkerState{State: core.WorkerReady, SafeDetail: aggregateUnavailableDetail(agg.degraded)}, nil
		}
		usage, _ := p.containerUsage(ctx, h.ProviderID, sidecar)
		return provider.WorkerState{State: core.WorkerReady, SafeDetail: "container running", Usage: usage}, nil
	}
	return p.inspectExited(ctx, h, state, aggregateUsage, aggregateOOM), nil
}

// inspectExited says how a runner container that no longer runs has ended.
func (p *Provider) inspectExited(ctx context.Context, h provider.WorkerHandle, state containerState, aggregateUsage *provider.WorkerUsage, aggregateOOM bool) provider.WorkerState {
	code := state.ExitCode
	// Docker can report an OOM kill of a child even when the runner exits zero.
	oomKilled := state.OOMKilled || aggregateOOM
	// The start script exits 0 after GitHub refused the runner's version, so only
	// the runner's own output shows it. That text is not kept.
	output := p.runnerOutput(ctx, h.ProviderID)
	if version, refused := core.DetectDeprecatedRunner(output); refused {
		return provider.WorkerState{State: core.WorkerFailed, ExitCode: &code, OOMKilled: oomKilled, SafeDetail: core.DeprecatedRunnerDetail(version), Usage: aggregateUsage}
	}
	if reason := runnerStartupFailure(output); reason != "" && !oomKilled {
		return provider.WorkerState{State: core.WorkerFailed, ExitCode: &code, SafeDetail: reason, Usage: aggregateUsage}
	}
	detail := "container exited"
	if oomKilled {
		detail += "; OOM killed"
	}
	if msg := sanitize(state.Error); msg != "" {
		detail += "; docker error: " + msg
	}
	if state.Status == "exited" && state.ExitCode == 0 && !oomKilled {
		return provider.WorkerState{State: core.WorkerCompleted, ExitCode: &code, OOMKilled: false, SafeDetail: "container exited successfully", Usage: aggregateUsage}
	}
	diagnostics := p.collectDiagnostics(ctx, h.ProviderID)
	return provider.WorkerState{State: core.WorkerFailed, ExitCode: &code, OOMKilled: oomKilled, SafeDetail: detail, Diagnostics: diagnostics, Usage: aggregateUsage}
}

type containerState struct {
	Running   bool   `json:"Running"`
	ExitCode  int    `json:"ExitCode"`
	Status    string `json:"Status"`
	OOMKilled bool   `json:"OOMKilled"`
	Error     string `json:"Error"`
}

func (p *Provider) containerUsage(ctx context.Context, runnerID, sidecarID string) (*provider.WorkerUsage, error) {
	ids := []string{strings.TrimSpace(runnerID)}
	if id := strings.TrimSpace(sidecarID); id != "" {
		ids = append(ids, id)
	}
	args := []string{"stats", "--no-stream", "--format", "{{.CPUPerc}}|{{.MemUsage}}"}
	args = append(args, ids...)
	out, err := p.run.Run(ctx, p.cfg.DockerBinary, args...)
	if err != nil {
		return nil, err
	}
	usage := &provider.WorkerUsage{}
	seen := 0
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		parts := strings.SplitN(line, "|", 2)
		if len(parts) != 2 {
			continue
		}
		cpuText := strings.TrimSpace(strings.TrimSuffix(parts[0], "%"))
		cpu, err := strconv.ParseFloat(cpuText, 64)
		if err != nil || cpu < 0 {
			continue
		}
		memText := strings.TrimSpace(strings.SplitN(parts[1], "/", 2)[0])
		mem, err := parseDockerBytes(memText)
		if err != nil {
			continue
		}
		cpuMillis := int64(cpu*10 + 0.5)
		usage.CPUMillis += cpuMillis
		usage.MemoryBytes += mem
		if cpuMillis > usage.EnvelopeCPUMillis {
			usage.EnvelopeCPUMillis = cpuMillis
		}
		if mem > usage.EnvelopeMemoryBytes {
			usage.EnvelopeMemoryBytes = mem
		}
		seen++
	}
	if seen == 0 {
		return nil, errors.New("docker stats returned no parseable usage")
	}
	return usage, nil
}

func parseDockerBytes(value string) (int64, error) {
	m := dockerBytePattern.FindStringSubmatch(strings.TrimSpace(value))
	if len(m) != 3 {
		return 0, fmt.Errorf("unsupported docker byte value %q", value)
	}
	n, err := strconv.ParseFloat(m[1], 64)
	if err != nil || n < 0 {
		return 0, fmt.Errorf("invalid docker byte value %q", value)
	}
	unit := strings.ToLower(m[2])
	multipliers := map[string]float64{
		"b":   1,
		"kb":  1000,
		"mb":  1000 * 1000,
		"gb":  1000 * 1000 * 1000,
		"tb":  1000 * 1000 * 1000 * 1000,
		"kib": 1 << 10,
		"mib": 1 << 20,
		"gib": 1 << 30,
		"tib": 1 << 40,
	}
	mult, ok := multipliers[unit]
	if !ok {
		return 0, fmt.Errorf("unsupported docker byte unit %q", unit)
	}
	return int64(n*mult + 0.5), nil
}

func (p *Provider) collectDiagnostics(ctx context.Context, id string) string {
	if strings.TrimSpace(id) == "" {
		return ""
	}
	out, _ := p.run.Run(ctx, p.cfg.DockerBinary, "logs", "--tail", "80", id)
	return sanitizeDiagnostics(out)
}

func redactSecrets(s string, patterns []secretPattern) string {
	for _, pattern := range patterns {
		s = pattern.re.ReplaceAllString(s, pattern.repl)
	}
	return s
}

func sanitizeDiagnostics(s string) string {
	s = strings.ReplaceAll(s, "\x00", "")
	lines := strings.Split(s, "\n")
	safeLines := make([]string, 0, len(lines))
	for _, line := range lines {
		lower := strings.ToLower(line)
		if strings.Contains(lower, "running job:") ||
			strings.Contains(lower, "runner.worker") ||
			strings.Contains(lower, "job execution started") {
			safeLines = append(safeLines, "[job output omitted]")
			break
		}
		safeLines = append(safeLines, line)
	}
	s = strings.TrimSpace(redactSecrets(strings.Join(safeLines, "\n"), diagnosticSecretPatterns))
	if len(s) > maxDiagnosticsBytes {
		s = "[truncated]\n" + s[len(s)-maxDiagnosticsBytes:]
	}
	return s
}

func (p *Provider) inspectContainer(ctx context.Context, id string) (containerState, error) {
	out, err := p.run.Run(ctx, p.cfg.DockerBinary, "inspect", id, "--format", "{{json .State}}")
	if err != nil {
		return containerState{}, err
	}
	var st containerState
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &st); err != nil {
		return containerState{}, err
	}
	return st, nil
}

func (p *Provider) handleUsesDinD(providerID string) bool {
	stateWorker := p.stateWorkerForHandle(providerID)
	if stateWorker == "" {
		return false
	}
	_, err := os.Stat(filepath.Join(p.workerStateDir(stateWorker), "dind-mode"))
	return err == nil
}

func (p *Provider) findSidecarByParent(ctx context.Context, providerID string) (string, error) {
	out, err := p.run.Run(ctx, p.cfg.DockerBinary, "ps", "-a", "--filter", "label=io.runnerhub.parent="+providerID, "--format", "{{.ID}}")
	if err != nil {
		return "", err
	}
	ids := strings.Fields(out)
	switch len(ids) {
	case 0:
		return "", nil
	case 1:
		return ids[0], nil
	default:
		return "", fmt.Errorf("multiple Docker-in-Docker sidecars claim runner %q", providerID)
	}
}

func (p *Provider) Stop(ctx context.Context, h provider.WorkerHandle) error {
	if id, ok := strings.CutPrefix(h.ProviderID, dindCleanupPrefix); ok {
		return p.deleteDinDStartup(ctx, id)
	}
	if h.ProviderID == "" {
		return nil
	}
	workerID, stateWorker := p.workerIdentityForHandle(ctx, h.ProviderID)
	sidecarID, err := p.findSidecarByParent(ctx, h.ProviderID)
	if err != nil {
		return fmt.Errorf("find Docker-in-Docker sidecar before stop: %w", err)
	}

	// DinD sidecars use --network container:<runner>, so stop the dependent
	// sidecar before the runner whose network namespace it shares.
	sidecarTarget := sidecarID
	if sidecarTarget == "" && stateWorker != "" {
		sidecarTarget, err = p.findOwnedWorkerContainer(ctx, workerContainerPrefix+stateWorker+"-dind", workerID, "dind")
		if err != nil {
			return err
		}
	}
	if sidecarTarget != "" {
		_, sidecarErr := p.run.Run(ctx, p.cfg.DockerBinary, "stop", "--time", "10", sidecarTarget)
		if sidecarErr != nil && !isNoSuchContainer(sidecarErr) {
			return sidecarErr
		}
	}

	_, runnerErr := p.run.Run(ctx, p.cfg.DockerBinary, "stop", "--time", "10", h.ProviderID)
	if isNoSuchContainer(runnerErr) {
		runnerErr = nil
	}
	return runnerErr
}

func (p *Provider) Delete(ctx context.Context, h provider.WorkerHandle) error {
	if id, ok := strings.CutPrefix(h.ProviderID, dindCleanupPrefix); ok {
		return p.deleteDinDStartup(ctx, id)
	}
	if workerID, ok := strings.CutPrefix(h.ProviderID, workerCleanupPrefix); ok && workerID != "" {
		return p.deleteIncompleteWorker(ctx, workerID)
	}
	workerID, stateWorker := p.workerIdentityForHandle(ctx, h.ProviderID)
	sidecarID := ""
	if h.ProviderID != "" {
		var err error
		sidecarID, err = p.findSidecarByParent(ctx, h.ProviderID)
		if err != nil {
			return fmt.Errorf("find Docker-in-Docker sidecar before delete: %w", err)
		}
	}
	if workerID == "" && sidecarID != "" {
		// The runner and local state are gone; the sidecar still carries the
		// worker label needed to release the budget container.
		workerID, stateWorker = p.workerIdentityForHandle(ctx, sidecarID)
	}
	group, _ := p.workerAggregateGroup(stateWorker)
	if p.cfg.BudgetContainers || group.Driver == budgetContainerDriver || group.Driver == "systemd" {
		// Keep the identity available if group cleanup must be retried
		// after removing the containers that carry the worker label.
		if err := p.rememberWorkerIdentity(stateWorker, h.ProviderID); err != nil {
			return err
		}
	}

	if sidecarID == "" && stateWorker != "" {
		var err error
		sidecarID, err = p.findOwnedWorkerContainer(ctx, workerContainerPrefix+stateWorker+"-dind", workerID, "dind")
		if err != nil {
			return err
		}
	}
	// Delete the sidecar first because it joins the runner's network namespace.
	if err := p.removeWorkerContainer(ctx, sidecarID); err != nil {
		return err
	}

	if err := p.removeWorkerContainer(ctx, h.ProviderID); err != nil {
		return err
	}
	if stateWorker != "" {
		if err := p.cleanupWorkerAggregate(ctx, workerID, stateWorker, true, true); err != nil {
			// Keep local state so the retried delete can find the group.
			return err
		}
		if err := p.releaseEgress(ctx, p.workerStateDir(stateWorker)); err != nil {
			return err
		}
		_ = os.RemoveAll(p.workerStateDir(stateWorker))
	}
	return nil
}

// deleteIncompleteWorker uses the worker identity when Create could not
// return a runner ID. Containers are removed only after verifying ownership.
func (p *Provider) deleteIncompleteWorker(ctx context.Context, workerID string) error {
	stateWorker := safeID(workerID)
	name := workerContainerPrefix + stateWorker
	for _, target := range []struct{ name, role string }{{name + "-dind", "dind"}, {name, "runner"}} {
		id, err := p.findOwnedWorkerContainer(ctx, target.name, workerID, target.role)
		if err != nil {
			return err
		}
		if err := p.removeWorkerContainer(ctx, id); err != nil {
			return err
		}
	}
	// A missing marker can mean a previous Delete already finished.
	// A failed systemd preparation may still have a pending record.
	if err := p.cleanupWorkerAggregate(ctx, workerID, stateWorker, false, true); err != nil {
		return err
	}
	if err := p.releaseEgress(ctx, p.workerStateDir(stateWorker)); err != nil {
		return err
	}
	return os.RemoveAll(p.workerStateDir(stateWorker))
}

// discardWorkerState drops the state of a failed create, unless its network
// still has to be removed: then Delete needs the record.
func (p *Provider) discardWorkerState(ctx context.Context, secretDir string) {
	if err := p.releaseEgress(ctx, secretDir); err != nil {
		log.Printf("docker: worker network cleanup pending: %s", sanitizeDiagnostics(err.Error()))
		return
	}
	_ = os.RemoveAll(secretDir)
}

func (p *Provider) findOwnedWorkerContainer(ctx context.Context, name, workerID, role string) (string, error) {
	const format = `{{.Id}}|{{index .Config.Labels "io.runnerhub.role"}}|{{index .Config.Labels "io.runnerhub.worker"}}`
	out, err := p.run.Run(ctx, p.cfg.DockerBinary, "inspect", name, "--format", format)
	if isNoSuchContainer(err) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("inspect %s before cleanup: %w", name, err)
	}
	fields := strings.SplitN(strings.TrimSpace(out), "|", 3)
	if len(fields) != 3 || !detachedContainerIDPattern.MatchString(fields[0]) {
		return "", fmt.Errorf("unexpected Docker inspect output for %s", name)
	}
	if fields[1] != role || fields[2] != workerID {
		return "", nil
	}
	return fields[0], nil
}

func isContainerNameConflict(err error) bool {
	if err == nil {
		return false
	}
	detail := strings.ToLower(err.Error())
	return strings.Contains(detail, "container name") && strings.Contains(detail, "already in use")
}

// removeUnstartedContainer removes what is left of an earlier create of the
// same worker that stopped between creating the container and starting it.
// Nothing would ever start that container. Docker reserves the name before it
// shows the container, so look for a few seconds.
func (p *Provider) removeUnstartedContainer(ctx context.Context, name, workerID, role string) bool {
	for range 10 {
		id, err := p.findOwnedWorkerContainer(ctx, name, workerID, role)
		if err != nil {
			return false
		}
		if id != "" {
			status, err := p.run.Run(ctx, p.cfg.DockerBinary, "inspect", id, "--format", "{{.State.Status}}")
			if err != nil || strings.TrimSpace(status) != "created" {
				return false
			}
			// Without -f, Docker refuses if the container has started since.
			_, err = p.run.Run(ctx, p.cfg.DockerBinary, "rm", "-v", id)
			return err == nil || isNoSuchContainer(err)
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(500 * time.Millisecond):
		}
	}
	return false
}

func (p *Provider) removeWorkerContainer(ctx context.Context, id string) error {
	if id == "" {
		return nil
	}
	// Removing anonymous volumes also releases the sidecar's build data.
	_, err := p.run.Run(ctx, p.cfg.DockerBinary, "rm", "-f", "-v", id)
	if isNoSuchContainer(err) {
		return nil
	}
	return err
}

func (p *Provider) workerIdentityForHandle(ctx context.Context, providerID string) (workerID, stateWorker string) {
	if providerID == "" {
		return "", ""
	}
	if out, err := p.run.Run(ctx, p.cfg.DockerBinary, "inspect", providerID, "--format", `{{index .Config.Labels "io.runnerhub.worker"}}`); err == nil {
		if id := strings.TrimSpace(out); id != "" {
			return id, safeID(id)
		}
	}
	// Local state maps the provider ID to the canonical directory name. Use
	// that name verbatim for paths and as the fallback label value.
	stateWorker = p.stateWorkerForHandle(providerID)
	return stateWorker, stateWorker
}

// rememberWorkerIdentity records the provider ID in the worker's state directory
// so Delete can find it after both containers have been removed.
func (p *Provider) rememberWorkerIdentity(stateWorker, providerID string) error {
	if stateWorker == "" || providerID == "" || p.stateWorkerForHandle(providerID) != "" {
		return nil
	}
	dir := p.workerStateDir(stateWorker)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("record worker identity before delete: %w", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "provider-id"), []byte(providerID), 0o600); err != nil {
		return fmt.Errorf("record worker identity before delete: %w", err)
	}
	return nil
}

func (p *Provider) stateWorkerForHandle(providerID string) string {
	entries, err := os.ReadDir(filepath.Join(p.cfg.StateDir, "workers"))
	if err != nil {
		return ""
	}
	for _, entry := range entries {
		if !entry.IsDir() || !workerStateNamePattern.MatchString(entry.Name()) {
			continue
		}
		b, err := os.ReadFile(filepath.Join(p.cfg.StateDir, "workers", entry.Name(), "provider-id"))
		if err == nil && strings.TrimSpace(string(b)) == providerID {
			return entry.Name()
		}
	}
	return ""
}

// safeID derives a name from a raw worker ID. Truncation can leave a trailing
// hyphen, so keep the result verbatim wherever it has already been stored.
func safeID(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(s) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' {
			b.WriteRune(r)
		}
	}
	v := strings.Trim(b.String(), "-")
	if len(v) > 48 {
		v = v[:48]
	}
	if v == "" {
		v = "worker"
	}
	return v
}

func sanitize(s string) string {
	if len(s) > 512 {
		s = s[:512]
	}
	return strings.ReplaceAll(s, "\n", " ")
}
