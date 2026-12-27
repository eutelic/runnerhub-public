package docker

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"log"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/images"
	"github.com/eutelic/runnerhub/internal/provider"
)

const (
	registryMirrorHost   = "runnerhub-registry-mirror"
	registryMirrorPrefix = "runnerhub-registry-mirror-"
	registryMirrorRole   = "registry-mirror"
	registryMirrorLabel  = "io.runnerhub.registry-mirror"
	registryMirrorConfig = "io.runnerhub.registry-mirror-config"
	registryMirrorCADir  = "/run/runnerhub-registry-mirror"
	// registryMirrorWorkerCA is the per-worker CA copy in the worker state directory.
	registryMirrorWorkerCA = "registry-mirror-ca.crt"

	registryMirrorHealthy     = "healthy"
	registryMirrorStarting    = "starting"
	registryMirrorUnavailable = "unavailable"
	registryMirrorLowDisk     = "low-disk-space"

	registryMirrorInterval = time.Minute
	// Covers the first image pull on a slow link.
	registryMirrorTimeout        = 5 * time.Minute
	registryMirrorInspectTimeout = 5 * time.Second

	// DefaultRegistryMirrorMaxBytes is the cache size that triggers eviction.
	DefaultRegistryMirrorMaxBytes = 20 << 30

	// The cache shares its filesystem with worker sidecars. Below the floor it
	// is emptied and no longer offered until the higher start minimum is free
	// again. A gigabit link writes about 7 GiB between two checks.
	registryMirrorFreeFloor = 10 << 30
	registryMirrorFreeStart = 15 << 30
	// Emptying a cache this small would not help a full disk.
	registryMirrorEvictMin = 64 << 20

	// Pauses between attempts that did not help last time.
	registryMirrorSpaceBackoff  = 10 * time.Minute
	registryMirrorRepairBackoff = time.Hour
)

var errRegistryMirrorLowDisk = errors.New("not enough free disk space")

// registryMirrorScript supervises the registry inside one long-lived container.
// Eviction (USR1), restarts (HUP) and crashes replace only the registry process,
// so the container keeps its IP address. Workers hold that address for their
// whole life, and a pull that has to time out on a dead address is much slower
// than one refused. Signals, unlike a marker file, also work on a full disk.
const registryMirrorScript = `evict=
trap 'kill "$pid" 2>/dev/null; exit 0' TERM INT
trap 'evict=1; kill "$pid" 2>/dev/null' USR1
trap 'kill "$pid" 2>/dev/null' HUP
while :; do
  registry serve /etc/runnerhub/config.yml &
  pid=$!
  while kill -0 "$pid" 2>/dev/null; do wait "$pid"; done
  sleep 1
  if [ -n "$evict" ]; then
    evict=
    rm -rf /var/lib/registry/docker /var/lib/registry/scheduler-state.json
  fi
done`

// The registry holds no upstream credentials, so it can only ever cache public
// images. Its unauthenticated debug listener is left out on purpose.
const registryMirrorYAML = `version: 0.1
log:
  level: error
  accesslog:
    disabled: true
storage:
  filesystem:
    rootdirectory: /var/lib/registry
  delete:
    enabled: true
http:
  addr: :5000
  tls:
    certificate: /etc/runnerhub/tls.crt
    key: /etc/runnerhub/tls.key
proxy:
  remoteurl: https://registry-1.docker.io
  ttl: 168h
`

// RegistryMirrorConfig opts a Docker host into one agent-managed pull-through
// cache of Docker Hub for its DinD workers (RUNNERHUB_DOCKER_REGISTRY_MIRROR).
type RegistryMirrorConfig struct {
	Enabled  bool
	Image    string
	MaxBytes int64
}

func (c *RegistryMirrorConfig) normalize(privileged bool) error {
	if !c.Enabled {
		return nil
	}
	if !privileged {
		log.Printf("docker: registry mirror stays off: only container-dind workers use it and privileged workers are disabled on this host")
		c.Enabled = false
		return nil
	}
	if c.Image == "" {
		c.Image = images.DefaultRegistryMirrorImage
	}
	if err := images.ValidatePinned(c.Image); err != nil {
		return fmt.Errorf("registry mirror image must be digest-pinned: %w", err)
	}
	if c.MaxBytes == 0 {
		c.MaxBytes = DefaultRegistryMirrorMaxBytes
	}
	if c.MaxBytes < 0 {
		return errors.New("registry mirror cache limit must be positive")
	}
	return nil
}

type registryMirrorState struct {
	mu         sync.Mutex
	next       time.Time
	busy       bool
	status     string
	lastError  string
	cacheBytes *int64

	// Only the single running reconcile uses these.
	diskOK     bool      // enough space was free at the last check; false until measured
	spaceRetry time.Time // no start and no space check before this time
	restarted  bool      // a stopped container was started by the previous pass
	failing    int       // consecutive passes that found the mirror broken
	repairs    int       // repair steps taken since the mirror last worked
	repairNext time.Time // no repair before this time
}

func (p *Provider) registryMirrorName() string { return registryMirrorPrefix + p.probeSuffix() }

func (p *Provider) registryMirrorDir() string {
	return filepath.Join(p.cfg.StateDir, "registry-mirror")
}

// maintainRegistryMirror runs from every heartbeat and reconciles the mirror in
// the background at most once per interval. With the feature off and no state
// left from an earlier opt-in it does nothing at all.
func (p *Provider) maintainRegistryMirror(ctx context.Context) {
	if !p.cfg.RegistryMirror.Enabled {
		if _, err := os.Lstat(p.registryMirrorDir()); err != nil {
			return
		}
	}
	m := &p.mirror
	m.mu.Lock()
	defer m.mu.Unlock()
	now := time.Now()
	if m.busy || now.Before(m.next) || ctx.Err() != nil {
		return
	}
	m.busy, m.next = true, now.Add(registryMirrorInterval)
	go func() {
		ctx, cancel := context.WithTimeout(ctx, registryMirrorTimeout)
		defer cancel()
		p.reconcileRegistryMirror(ctx)
		m.mu.Lock()
		m.busy = false
		m.mu.Unlock()
	}()
}

func (p *Provider) reconcileRegistryMirror(ctx context.Context) {
	var status string
	var size *int64
	var err error
	if p.cfg.RegistryMirror.Enabled {
		status, size, err = p.ensureRegistryMirror(ctx)
	} else {
		err = p.removeRegistryMirror(ctx)
	}
	message := ""
	if err != nil {
		status, message = registryMirrorUnavailable, sanitizeDiagnostics(err.Error())
		if errors.Is(err, errRegistryMirrorLowDisk) {
			status = registryMirrorLowDisk
		}
	}
	m := &p.mirror
	m.mu.Lock()
	defer m.mu.Unlock()
	if message != "" && message != m.lastError {
		log.Printf("docker: registry mirror unavailable, workers use the public mirror: %s", message)
	}
	m.status, m.lastError, m.cacheBytes = status, message, size
}

func (p *Provider) registryMirrorStatus() (string, *int64) {
	p.mirror.mu.Lock()
	defer p.mirror.mu.Unlock()
	if p.mirror.status == "" {
		return registryMirrorStarting, nil
	}
	return p.mirror.status, p.mirror.cacheBytes
}

type registryMirrorContainer struct {
	id, config, health string
	running            bool
	ip                 netip.Addr
}

// inspectRegistryMirror returns a zero container when none exists. A container
// that has the name but not this agent's labels is an error and is never touched.
func (p *Provider) inspectRegistryMirror(ctx context.Context) (registryMirrorContainer, error) {
	const format = `{{.Id}}|{{index .Config.Labels "io.runnerhub.role"}}|{{index .Config.Labels "` + registryMirrorLabel + `"}}|{{index .Config.Labels "` + registryMirrorConfig + `"}}|{{.State.Running}}|{{with .State.Health}}{{.Status}}{{end}}|{{with index .NetworkSettings.Networks "bridge"}}{{.IPAddress}}{{end}}`
	out, err := p.run.Run(ctx, p.cfg.DockerBinary, "inspect", "--type", "container", "--format", format, p.registryMirrorName())
	if isNoSuchContainer(err) {
		return registryMirrorContainer{}, nil
	}
	if err != nil {
		return registryMirrorContainer{}, fmt.Errorf("inspect registry mirror: %w", err)
	}
	f := strings.Split(strings.TrimSpace(out), "|")
	if len(f) != 7 || !detachedContainerIDPattern.MatchString(f[0]) {
		return registryMirrorContainer{}, errors.New("unexpected Docker inspect output for the registry mirror")
	}
	if f[1] != registryMirrorRole || f[2] != p.probeSuffix() {
		return registryMirrorContainer{}, fmt.Errorf("container %s exists but is not owned by this agent", p.registryMirrorName())
	}
	ip, _ := netip.ParseAddr(f[6])
	return registryMirrorContainer{id: f[0], config: f[3], running: f[4] == "true", health: f[5], ip: ip}, nil
}

func (p *Provider) ensureRegistryMirror(ctx context.Context) (string, *int64, error) {
	ca, err := ensureRegistryMirrorFiles(p.registryMirrorDir(), time.Now())
	if err != nil {
		return "", nil, fmt.Errorf("prepare registry mirror files: %w", err)
	}
	args := p.registryMirrorRunArgs()
	config := fmt.Sprintf("%x", sha256.Sum256([]byte(strings.Join(args, "\x00")+registryMirrorYAML+string(ca))))

	c, err := p.inspectRegistryMirror(ctx)
	if err != nil {
		return "", nil, err
	}
	// Replacing the container can change its address, so running workers lose
	// the mirror. Do that only when nothing else can work.
	if c.id != "" && c.config != config {
		if err := p.removeWorkerContainer(ctx, c.id); err != nil {
			return "", nil, fmt.Errorf("replace registry mirror: %w", err)
		}
		c = registryMirrorContainer{}
	}
	if !c.running {
		return registryMirrorStarting, nil, p.bringUpRegistryMirror(ctx, c.id, config, args)
	}
	p.mirror.restarted = false
	size, err := p.boundRegistryMirrorCache(ctx, c.id)
	if errors.Is(err, errRegistryMirrorLowDisk) {
		return "", size, err
	}
	if err != nil {
		// A cache that cannot be measured or emptied cannot be kept in bounds.
		return "", size, p.repairRegistryMirror(ctx, c.id, err)
	}
	switch c.health {
	case registryMirrorHealthy:
		p.mirror.failing, p.mirror.repairs, p.mirror.repairNext = 0, 0, time.Time{}
		return registryMirrorHealthy, size, nil
	case "unhealthy":
		return "", size, p.repairRegistryMirror(ctx, c.id, errors.New("health checks are failing"))
	default:
		return registryMirrorStarting, size, nil
	}
}

// bringUpRegistryMirror starts the stopped container id, or creates one when id
// is empty or cannot be started. Without enough free space it starts nothing.
func (p *Provider) bringUpRegistryMirror(ctx context.Context, id, config string, args []string) error {
	if err := p.checkRegistryMirrorStartSpace(ctx, id); err != nil {
		return err
	}
	if id != "" {
		if p.startRegistryMirror(ctx, id) {
			return nil
		}
		if err := p.removeWorkerContainer(ctx, id); err != nil {
			return fmt.Errorf("replace registry mirror: %w", err)
		}
	}
	p.mirror.restarted = false
	return p.createRegistryMirror(ctx, config, args)
}

// startRegistryMirror starts a stopped mirror. It reports false when the
// container must be replaced: it cannot start, or stopped again since last time.
func (p *Provider) startRegistryMirror(ctx context.Context, id string) bool {
	if p.mirror.restarted {
		return false
	}
	_, err := p.run.Run(ctx, p.cfg.DockerBinary, "start", id)
	p.mirror.restarted = err == nil
	return err == nil
}

// repairRegistryMirror escalates while the mirror stays broken: restart the
// registry, then also empty the cache and its state file (a damaged one stops
// every start), then replace the container. After that it waits before the next
// round. Each step needs two failing passes, because a busy host can fail
// probes for a while. It always returns an error, so new workers get no mirror.
func (p *Provider) repairRegistryMirror(ctx context.Context, id string, cause error) error {
	m := &p.mirror
	m.failing++
	if m.failing < 2 || time.Now().Before(m.repairNext) {
		return cause
	}
	m.failing = 0
	var step string
	var err error
	switch m.repairs {
	case 0:
		step, err = "restarted the registry in place", p.signalRegistryMirror(ctx, id, "HUP")
	case 1:
		step, err = "emptied the cache and restarted the registry in place", p.signalRegistryMirror(ctx, id, "USR1")
	default:
		step, err = "removed the container to replace it", p.removeWorkerContainer(ctx, id)
	}
	m.repairs++
	if m.repairs > 2 {
		m.repairs, m.repairNext = 0, time.Now().Add(registryMirrorRepairBackoff)
	}
	if err != nil {
		return errors.Join(cause, fmt.Errorf("repair registry mirror: %w", err))
	}
	return fmt.Errorf("%w; %s", cause, step)
}

func (p *Provider) signalRegistryMirror(ctx context.Context, id, signal string) error {
	_, err := p.run.Run(ctx, p.cfg.DockerBinary, "exec", id, "/bin/sh", "-c", "kill -"+signal+" 1")
	return err
}

// registryMirrorRunArgs is everything after the name and labels. No port is
// published: workers reach the mirror over Docker's default bridge.
func (p *Provider) registryMirrorRunArgs() []string {
	pull := "missing" // The image is pinned by digest, so a refresh cannot change it.
	if p.cfg.PullPolicy == "never" {
		pull = "never"
	}
	args := []string{
		"--pull", pull,
		"--restart", "unless-stopped",
		"--network", "bridge",
		"--read-only",
		"--cap-drop", "ALL",
		"--security-opt", "no-new-privileges",
		"--memory", "512m",
		"--cpus", "1",
		"--pids-limit", "256",
		// Name the driver: these options are invalid for some daemon defaults.
		"--log-driver", "json-file", "--log-opt", "max-size=10m", "--log-opt", "max-file=2",
		"--env", "OTEL_TRACES_EXPORTER=none",
		"--mount", "type=volume,src=" + p.registryMirrorName() + ",dst=/var/lib/registry",
	}
	for _, name := range []string{"config.yml", "tls.crt", "tls.key"} {
		args = append(args, "--mount", "type=bind,src="+filepath.Join(p.registryMirrorDir(), name)+",dst=/etc/runnerhub/"+name+",readonly")
	}
	return append(args,
		"--health-cmd", "wget -q --no-check-certificate -O /dev/null https://127.0.0.1:5000/v2/",
		"--health-interval", "10s", "--health-timeout", "5s", "--health-retries", "3",
		"--entrypoint", "/bin/sh",
		p.cfg.RegistryMirror.Image, "-c", registryMirrorScript,
	)
}

func (p *Provider) createRegistryMirror(ctx context.Context, config string, args []string) error {
	icc, err := p.run.Run(ctx, p.cfg.DockerBinary, "network", "inspect", "bridge", "--format", `{{index .Options "com.docker.network.bridge.enable_icc"}}`)
	if err != nil {
		return fmt.Errorf("inspect Docker's default bridge: %w", err)
	}
	if strings.TrimSpace(icc) == "false" {
		return errors.New("the default Docker bridge blocks traffic between containers (icc=false)")
	}
	name := p.registryMirrorName()
	owned, exists, err := p.registryMirrorVolume(ctx)
	switch {
	case err != nil:
		return err
	case exists && !owned:
		return fmt.Errorf("volume %s exists but is not owned by this agent", name)
	case !exists:
		if _, err := p.run.Run(ctx, p.cfg.DockerBinary, "volume", "create",
			"--label", "io.runnerhub.role="+registryMirrorRole,
			"--label", registryMirrorLabel+"="+p.probeSuffix(), name); err != nil {
			return fmt.Errorf("create registry mirror volume: %w", err)
		}
	}
	// The name is fixed, so a create that outlives a cancelled client is found
	// by the next reconcile instead of leaking.
	if _, err := p.run.Run(ctx, p.cfg.DockerBinary, append([]string{
		"run", "-d", "--name", name,
		"--label", "io.runnerhub.role=" + registryMirrorRole,
		"--label", registryMirrorLabel + "=" + p.probeSuffix(),
		"--label", registryMirrorConfig + "=" + config,
	}, args...)...); err != nil {
		return fmt.Errorf("start registry mirror: %w", err)
	}
	return nil
}

func (p *Provider) registryMirrorVolume(ctx context.Context) (owned, exists bool, err error) {
	out, err := p.run.Run(ctx, p.cfg.DockerBinary, "volume", "inspect", "--format", `{{.Name}}|{{index .Labels "io.runnerhub.role"}}|{{index .Labels "`+registryMirrorLabel+`"}}`, p.registryMirrorName())
	if err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "no such volume") {
			return false, false, nil
		}
		return false, false, fmt.Errorf("inspect registry mirror volume: %w", err)
	}
	want := p.registryMirrorName() + "|" + registryMirrorRole + "|" + p.probeSuffix()
	return strings.TrimSpace(out) == want, true, nil
}

// checkRegistryMirrorStartSpace runs before anything is started or created. The
// agent may not see Docker's disk from its own container, so a short-lived one
// measures it: a container's /etc/hosts is a file in Docker's data directory.
// The tmpfs keeps Docker from creating an anonymous volume for the image.
func (p *Provider) checkRegistryMirrorStartSpace(ctx context.Context, stoppedID string) error {
	m := &p.mirror
	if time.Now().Before(m.spaceRetry) {
		return fmt.Errorf("%w: not started", errRegistryMirrorLowDisk)
	}
	pull := "missing"
	if p.cfg.PullPolicy == "never" {
		pull = "never"
	}
	free, err := p.registryMirrorFreeBytes(ctx, "run", "--rm", "--pull", pull,
		"--network", "none", "--read-only", "--cap-drop", "ALL", "--tmpfs", "/var/lib/registry",
		"--entrypoint", "df", p.cfg.RegistryMirror.Image, "-Pk", "/etc/hosts")
	if err != nil {
		return err
	}
	if free >= registryMirrorFreeStart {
		return nil
	}
	m.diskOK, m.spaceRetry = false, time.Now().Add(registryMirrorSpaceBackoff)
	err = fmt.Errorf("%w: not started", errRegistryMirrorLowDisk)
	log.Printf("docker: registry mirror needs %d MiB of free disk space to start, found %d MiB", int64(registryMirrorFreeStart)>>20, free>>20)
	// An old cache must not keep holding the space that is missing.
	if rmErr := p.removeWorkerContainer(ctx, stoppedID); rmErr != nil {
		return errors.Join(err, fmt.Errorf("remove stopped registry mirror: %w", rmErr))
	}
	return errors.Join(err, p.removeRegistryMirrorVolume(ctx))
}

// removeRegistryMirrorVolume removes the cache volume if this agent owns it.
func (p *Provider) removeRegistryMirrorVolume(ctx context.Context) error {
	owned, exists, err := p.registryMirrorVolume(ctx)
	if err != nil || !exists || !owned {
		return err
	}
	if _, err := p.run.Run(ctx, p.cfg.DockerBinary, "volume", "rm", p.registryMirrorName()); err != nil {
		return fmt.Errorf("remove registry mirror volume: %w", err)
	}
	return nil
}

func (p *Provider) registryMirrorFreeBytes(ctx context.Context, args ...string) (int64, error) {
	out, err := p.run.Run(ctx, p.cfg.DockerBinary, args...)
	if err != nil {
		return 0, fmt.Errorf("measure free space for the registry mirror: %w", err)
	}
	fields := strings.Fields(lastLine(out))
	if len(fields) < 6 {
		return 0, errors.New("measure free space for the registry mirror: unexpected output")
	}
	// Count from the right: a ZFS dataset name can contain spaces.
	return parseKiB(fields[len(fields)-3])
}

func parseKiB(value string) (int64, error) {
	kib, err := strconv.ParseInt(value, 10, 64)
	if err != nil || kib < 0 || kib > 1<<50 {
		return 0, errors.New("unexpected size reported for the registry mirror")
	}
	return kib << 10, nil
}

// boundRegistryMirrorCache empties the cache once it passes the limit or the
// disk runs low. The registry expires content by age but has no size limit.
// The two checks are independent, so one failing does not disable the other.
func (p *Provider) boundRegistryMirrorCache(ctx context.Context, id string) (*int64, error) {
	size, sizeErr := p.registryMirrorCacheBytes(ctx, id)
	free, freeErr := p.registryMirrorFreeBytes(ctx, "exec", id, "df", "-Pk", "/var/lib/registry")
	m := &p.mirror
	switch {
	case freeErr != nil || free < registryMirrorFreeFloor:
		m.diskOK = false
	case free >= registryMirrorFreeStart:
		m.diskOK = true
	}
	tooBig := sizeErr == nil && size > p.cfg.RegistryMirror.MaxBytes
	diskLow := freeErr == nil && free < registryMirrorFreeFloor && (sizeErr != nil || size >= registryMirrorEvictMin)
	cache := &size
	if sizeErr != nil {
		cache = nil
	}
	if tooBig || diskLow {
		if err := p.signalRegistryMirror(ctx, id, "USR1"); err != nil {
			return cache, errors.Join(fmt.Errorf("evict registry mirror cache: %w", err), sizeErr, freeErr)
		}
		log.Printf("docker: emptied the registry mirror cache: over its size limit=%t, low disk space=%t", tooBig, diskLow)
		cache = nil
	}
	if err := errors.Join(sizeErr, freeErr); err != nil {
		return cache, err
	}
	if !m.diskOK {
		return cache, fmt.Errorf("%w: workers get the mirror once %d MiB is free", errRegistryMirrorLowDisk, int64(registryMirrorFreeStart)>>20)
	}
	return cache, nil
}

func (p *Provider) registryMirrorCacheBytes(ctx context.Context, id string) (int64, error) {
	out, err := p.run.Run(ctx, p.cfg.DockerBinary, "exec", id, "du", "-sk", "/var/lib/registry")
	if err != nil {
		return 0, fmt.Errorf("measure registry mirror cache: %w", err)
	}
	fields := strings.Fields(lastLine(out))
	if len(fields) != 2 {
		return 0, errors.New("measure registry mirror cache: unexpected output")
	}
	return parseKiB(fields[0])
}

// removeRegistryMirror undoes an earlier opt-in. The state directory goes last,
// so a failed removal is retried.
func (p *Provider) removeRegistryMirror(ctx context.Context) error {
	c, err := p.inspectRegistryMirror(ctx)
	if err != nil {
		return err
	}
	if err := p.removeWorkerContainer(ctx, c.id); err != nil {
		return fmt.Errorf("remove registry mirror: %w", err)
	}
	if err := p.removeRegistryMirrorVolume(ctx); err != nil {
		return err
	}
	return os.RemoveAll(p.registryMirrorDir())
}

// workerRegistryMirror holds the extra Docker arguments that point one DinD
// worker at the local mirror. Its zero value keeps the public mirror only.
type workerRegistryMirror struct {
	runner, sidecar, daemon []string
}

// registryMirrorForWorker checks the mirror at the moment a worker starts. Any
// doubt means the worker starts without it.
func (p *Provider) registryMirrorForWorker(ctx context.Context, s provider.WorkerSpec, workerDir string) workerRegistryMirror {
	if !p.cfg.RegistryMirror.Enabled || s.Isolation != core.IsolationContainerDinD {
		return workerRegistryMirror{}
	}
	if s.EgressPolicy != "" || p.cfg.IsolateWorkers {
		// The mirror is on the default bridge, which this worker cannot reach.
		return workerRegistryMirror{}
	}
	if status, _ := p.registryMirrorStatus(); status != registryMirrorHealthy {
		return workerRegistryMirror{}
	}
	ctx, cancel := context.WithTimeout(ctx, registryMirrorInspectTimeout)
	defer cancel()
	c, err := p.inspectRegistryMirror(ctx)
	if err != nil || !c.running || c.health != registryMirrorHealthy || !c.ip.Is4() {
		return workerRegistryMirror{}
	}
	// A privileged sidecar can write to any file mounted into it, even read-only
	// ones. Give each worker its own copy so it can only change its own trust.
	ca, err := loadRegistryMirrorCA(p.registryMirrorDir(), time.Now())
	if err != nil {
		log.Printf("docker: worker starts without the registry mirror: its CA is not usable: %s", sanitizeDiagnostics(err.Error()))
		return workerRegistryMirror{}
	}
	if err := writeRegistryMirrorFile(workerDir, registryMirrorWorkerCA, ca); err != nil {
		log.Printf("docker: worker starts without the registry mirror: %s", sanitizeDiagnostics(err.Error()))
		return workerRegistryMirror{}
	}
	return workerRegistryMirror{
		// The sidecar shares the runner's network namespace and hosts file.
		runner: []string{"--add-host", registryMirrorHost + ":" + c.ip.String()},
		// dockerd does not read certs.d for Docker Hub mirrors, so the CA is
		// added to the daemon's trust store. The CA can only vouch for
		// registryMirrorHost and its key no longer exists.
		sidecar: []string{
			"--mount", "type=bind,src=" + filepath.Join(workerDir, registryMirrorWorkerCA) + ",dst=" + registryMirrorCADir + "/ca.crt,readonly",
			"--env", "SSL_CERT_DIR=/etc/ssl/certs:" + registryMirrorCADir,
		},
		// dockerd tries mirrors in order, then Docker Hub itself.
		daemon: []string{"--registry-mirror=https://" + registryMirrorHost + ":5000"},
	}
}

// auditRegistryMirror completes the state found by the container inventory.
func (p *Provider) auditRegistryMirror(a *core.HostResourceAudit) {
	if a.RegistryMirror == nil {
		if !p.cfg.RegistryMirror.Enabled {
			return
		}
		a.RegistryMirror = &core.AuditRegistryMirror{State: "missing"}
		if slices.Contains(a.UnavailableChecks, core.AuditCheckContainers) {
			a.RegistryMirror.State = "unknown"
		}
	}
	a.RegistryMirror.Enabled = p.cfg.RegistryMirror.Enabled
	if a.RegistryMirror.Enabled {
		a.RegistryMirror.LimitBytes = p.cfg.RegistryMirror.MaxBytes
		a.RegistryMirror.Status, a.RegistryMirror.CacheBytes = p.registryMirrorStatus()
	}
}
