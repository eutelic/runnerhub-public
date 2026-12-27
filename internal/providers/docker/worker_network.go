package docker

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/eutelic/runnerhub/internal/provider"
)

// Worker networks (RUNNERHUB_DOCKER_ISOLATE_WORKERS).
//
// An open worker normally joins Docker's default bridge, where it can reach the
// containers of other jobs. With this setting it gets a bridge network of its
// own, and Docker's own rules drop traffic between bridges. RunnerHub adds no
// rules, so the internet, the LAN and the host stay reachable. Internet-only
// workers always have their own bridge; see egress.go.
const (
	// workerNetworkMarker is an empty file in the worker's state directory. It
	// is written before the network exists, so cleanup always finds it.
	workerNetworkMarker = "worker-network"
	workerNetworkPrefix = "runnerhub-worker-"
	workerNetworkLabel  = "io.runnerhub.worker-network"
	// Finds networks that Docker created after it stopped answering a create, or
	// that an older agent left behind.
	workerNetworkSweepInterval = 10 * time.Minute

	// The probe's network has the name and labels of a worker's, so that the
	// sweep also finds one that a stopped agent left behind. Worker IDs from the
	// control plane start with "worker-".
	networkProbeWorker = "network-probe"
	// A probe takes the free address pool that it finds for a moment, so a host
	// that stays full is probed less and less often.
	networkProbeInterval    = 30 * time.Second
	networkProbeMaxInterval = 4 * time.Minute
)

func (p *Provider) workerNetworkName(stateWorker string) string {
	sum := sha256.Sum256([]byte(p.probeSuffix() + "\x00" + stateWorker))
	return workerNetworkPrefix + fmt.Sprintf("%x", sum[:])[:11]
}

// prepareWorkerNetwork returns the network arguments for an open worker's
// runner container, or nothing while the setting is off. Any error must fail
// the create: a worker on the shared bridge would not be isolated.
func (p *Provider) prepareWorkerNetwork(ctx context.Context, s provider.WorkerSpec, stateDir string) ([]string, error) {
	if !p.cfg.IsolateWorkers {
		return nil, nil
	}
	ctx, cancel := context.WithTimeout(ctx, egressNetworkTimeout)
	defer cancel()
	if err := os.WriteFile(filepath.Join(stateDir, workerNetworkMarker), nil, 0o600); err != nil {
		return nil, fmt.Errorf("record worker network: %w", err)
	}
	name := p.workerNetworkName(safeID(s.WorkerID))
	n, found, err := p.inspectNetwork(ctx, name)
	if err != nil {
		return nil, fmt.Errorf("inspect worker network: %w", err)
	}
	if found && n.Labels[workerNetworkLabel] != p.egressOwner() {
		return nil, fmt.Errorf("network %s belongs to something else", name)
	}
	if !found {
		if _, err := p.run.Run(ctx, p.cfg.DockerBinary, p.workerNetworkArgs(s.WorkerID, name, p.defaultBridgeMTUArgs(ctx)...)...); err != nil {
			if addressPoolsExhausted(err) {
				// The scheduler must stop choosing this host, not retry on it.
				p.egress.setExhausted(true)
				return nil, fmt.Errorf("create worker network: Docker has no free address pool; add default-address-pools to its configuration: %w", err)
			}
			return nil, fmt.Errorf("create worker network: %w", err)
		}
	}
	return []string{"--network", name}, nil
}

// releaseWorkerNetwork removes a worker's own network after its containers are
// gone. It follows the marker, not the setting, so turning the setting off does
// not leave the networks of running workers behind.
func (p *Provider) releaseWorkerNetwork(ctx context.Context, stateDir string) error {
	if !hasMarker(stateDir, workerNetworkMarker) {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, egressNetworkTimeout)
	defer cancel()
	removed, err := p.removeOwnNetwork(ctx, p.workerNetworkName(filepath.Base(stateDir)))
	if err != nil {
		return err
	}
	if removed {
		p.egress.setExhausted(false)
	}
	return os.Remove(filepath.Join(stateDir, workerNetworkMarker))
}

// networksExhausted says why Docker cannot give the next worker a network of its
// own, or nothing if it can. While it cannot, it also starts the next probe, so
// the host comes back by itself. It does not wait: heartbeats call this.
func (p *Provider) networksExhausted() string {
	if p.egress.claimNetworkProbe() {
		go func() {
			// Not tied to the caller: a heartbeat's context ends with its session.
			ctx, cancel := context.WithTimeout(context.Background(), egressNetworkTimeout)
			defer cancel()
			p.probeNetwork(ctx)
		}()
	}
	return p.egress.exhausted()
}

// claimNetworkProbe reports whether the caller should probe now. A new failure
// is probed at once, because a network may be free again already.
func (e *egressState) claimNetworkProbe() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	now := e.now()
	if e.exhaustedAt.IsZero() || e.probingNetwork || !e.exhaustedAt.After(e.networkProbed) && now.Sub(e.networkProbed) < max(e.networkProbeWait, networkProbeInterval) {
		return false
	}
	e.probingNetwork, e.networkProbed = true, now
	return true
}

// probeNetwork creates and removes a network. The host has room again only if
// that works and no worker failed for want of one in the meantime.
func (p *Provider) probeNetwork(ctx context.Context) {
	name := p.workerNetworkName(networkProbeWorker)
	_, err := p.run.Run(ctx, p.cfg.DockerBinary, p.workerNetworkArgs(networkProbeWorker, name)...)
	// Docker can finish a create that timed out here, so remove it in any case.
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), egressNetworkTimeout)
	defer cancel()
	reason := egressPoolsExhausted
	if err != nil {
		if n, found, _ := p.inspectNetwork(cleanup, name); found && n.Labels[workerNetworkLabel] != p.egressOwner() {
			reason = egressProbeNameTaken
			err = fmt.Errorf("network %s belongs to something else; remove or rename it: %w", name, err)
		}
		p.egress.logSometimes("network-probe:"+reason, "docker: create a test network: %s", sanitizeDiagnostics(err.Error()))
	}
	if _, rmErr := p.removeOwnNetwork(cleanup, name); rmErr != nil {
		p.egress.logSometimes("network-probe-removal", "docker: remove the test network; will retry: %s", sanitizeDiagnostics(rmErr.Error()))
		err = errors.Join(err, rmErr) // It still holds the pool that it found.
	}
	e := p.egress
	e.mu.Lock()
	defer e.mu.Unlock()
	e.probingNetwork = false
	if err == nil && !e.exhaustedAt.After(e.networkProbed) {
		e.exhaustedAt, e.networkProbeWait = time.Time{}, 0
		return
	}
	e.exhaustedReason = reason
	e.networkProbeWait = min(max(2*e.networkProbeWait, networkProbeInterval), networkProbeMaxInterval)
}

func (p *Provider) workerNetworkArgs(workerID, name string, extra ...string) []string {
	args := []string{
		"network", "create", "--driver", "bridge", "--ipv6=false",
		"--label", workerNetworkLabel + "=" + p.egressOwner(),
		"--label", "io.runnerhub.worker=" + workerID,
	}
	return append(append(args, extra...), name)
}

// removeOwnNetwork leaves a network of the same name alone if it is not this
// agent's. It reports whether there was one to remove.
func (p *Provider) removeOwnNetwork(ctx context.Context, name string) (bool, error) {
	n, found, err := p.inspectNetwork(ctx, name)
	if err != nil {
		return false, fmt.Errorf("inspect worker network: %w", err)
	}
	if !found || n.Labels[workerNetworkLabel] != p.egressOwner() {
		return false, nil
	}
	if _, err := p.run.Run(ctx, p.cfg.DockerBinary, "network", "rm", name); err != nil && !isNoSuchNetwork(err) {
		return false, fmt.Errorf("remove worker network: %w", err)
	}
	return true, nil
}

// sweepWorkerNetworks removes this agent's networks whose worker is gone. It
// also runs while the setting is off, because an agent from before the setting
// deletes a worker without its network. Docker refuses to remove a network that
// still has a running container.
func (p *Provider) sweepWorkerNetworks(ctx context.Context) {
	last, now := p.networksSwept.Load(), time.Now().UnixNano()
	if now-last < int64(workerNetworkSweepInterval) || !p.networksSwept.CompareAndSwap(last, now) {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, dindCleanupTimeout)
	defer cancel()
	out, err := p.run.Run(ctx, p.cfg.DockerBinary, "network", "ls", "--filter", "label="+workerNetworkLabel+"="+p.egressOwner(),
		"--format", `{{.Name}}|{{.Label "io.runnerhub.worker"}}`)
	if err != nil {
		p.egress.logSometimes("worker-networks", "docker: list worker networks: %s", sanitizeDiagnostics(err.Error()))
		return
	}
	for _, line := range strings.Split(out, "\n") {
		name, worker, _ := strings.Cut(strings.TrimSpace(line), "|")
		if worker == "" || name != p.workerNetworkName(safeID(worker)) {
			continue
		}
		if hasMarker(p.workerStateDir(safeID(worker)), workerNetworkMarker) {
			continue
		}
		if _, err := p.run.Run(ctx, p.cfg.DockerBinary, "network", "rm", name); err != nil && !isNoSuchNetwork(err) {
			p.egress.logSometimes("sweep:"+worker, "docker: remove unused worker network: %s", sanitizeDiagnostics(err.Error()))
		}
	}
}

// sharedBridgeDNS returns the IPv4 resolvers that a container on the default
// bridge gets. On a network of its own the worker sees only Docker's loopback
// resolver, which the inner daemon cannot pass on, so nested containers would
// lose names that only the LAN's resolver knows.
func (p *Provider) sharedBridgeDNS(ctx context.Context, image string) ([]string, error) {
	pull := "missing" // The worker's own steps have just refreshed it.
	if p.cfg.PullPolicy == "never" {
		pull = "never"
	}
	out, err := p.run.Run(ctx, p.cfg.DockerBinary, "run", "--rm", "--pull", pull, "--network", "bridge", "--entrypoint", "cat", image, "/etc/resolv.conf")
	if err != nil {
		return nil, fmt.Errorf("read the default bridge's DNS servers: %w", err)
	}
	var servers []string
	for _, line := range strings.Split(out, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 || fields[0] != "nameserver" {
			continue
		}
		if addr, err := netip.ParseAddr(fields[1]); err == nil && addr.Is4() && !addr.IsLoopback() {
			servers = append(servers, addr.String())
		}
	}
	return servers, nil
}
