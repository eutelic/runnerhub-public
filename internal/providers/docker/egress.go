package docker

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/images"
	"github.com/eutelic/runnerhub/internal/provider"
)

// Internet-only egress (#521).
//
// Each restricted worker gets its own bridge network. The DinD sidecar and
// everything nested in it share the runner's network namespace, so all of the
// worker's traffic enters the host through that one bridge, and a filter keyed
// on the bridge covers it wherever it came from inside the worker.
//
// The filter sits in the raw table's PREROUTING chain rather than DOCKER-USER:
//
//   - DOCKER-USER only sees forwarded packets. Traffic to the host itself (its
//     LAN address, the bridge gateway, the control plane) goes through INPUT.
//   - An earlier ACCEPT in FORWARD, such as the one Tailscale inserts, skips
//     DOCKER-USER. A raw PREROUTING drop is final and runs before every filter
//     rule, whichever firewall backend Docker uses.
//   - It sees the destination the job asked for, before any port mapping, so
//     an allowlist entry means exactly what it says.
//
// A bridge per worker also avoids com.docker.network.bridge.enable_icc=false,
// which makes Docker turn on bridge-nf-call-iptables for the whole machine and
// can cut off bridged virtual machines.
//
// The agent has no access to the host's network namespace, so a short-lived
// helper container runs the host's own iptables.
const (
	egressMarker = "egress.json"
	// egressLostMarker marks a worker that was stopped because its rules could
	// not be restored, so that it is reported as failed whatever its exit code.
	egressLostMarker = "egress-lost"
	egressHelperID   = "egress-helper.cid"
	// egressLateNetwork records that Docker may still create a network whose
	// worker is gone. Its modification time is when that was last possible.
	egressLateNetwork = "egress-network-pending"
	// egressIncident exists from the interruption of a running worker until the
	// host can enforce the rules again.
	egressIncident      = "egress-workers-stopped"
	egressLabel         = "io.runnerhub.egress"
	egressAllowLabel    = "io.runnerhub.egress-allow"
	egressNetworkPrefix = "runnerhub-egress-"
	egressBridgePrefix  = "rhe"
	egressChainPrefix   = "RH-EGRESS-"
	egressFeature       = "egressInternetOnly"
	egressHelperTimeout = 2 * time.Minute
	// A check may first have to pull the helper image.
	egressCheckTimeout  = 10 * time.Minute
	egressHelperRemoval = 10 * time.Second
	egressLockTimeout   = 3 * time.Minute
	// Bounds the network calls of one step, so that a stalled Docker daemon
	// cannot keep the firewall lock.
	egressNetworkTimeout = 45 * time.Second

	// Rules of running workers are re-applied this often, because a firewall
	// reload on the host can drop them.
	egressReapplyInterval = time.Minute
	egressCheckInterval   = 10 * time.Minute
	// The controller repeats its request with every heartbeat.
	egressRequestLifetime = 5 * time.Minute
	// A result nobody refreshes stops counting as proof.
	egressResultLifetime = 25 * time.Minute

	// Workers are stopped after this many failed restores in a row, about one
	// a minute. Until then their rules may be missing.
	egressRestoreAttempts = 3
	egressLogInterval     = 15 * time.Minute
	egressParallelStops   = 8
	// How long a stalled daemon may take to finish an abandoned network create.
	egressLateNetworkWait = time.Hour

	// The probe's rules match no bridge. Validate refuses a blank worker ID,
	// so no worker can share its chain.
	egressProbeWorker = ""
)

// Reasons that do not come from the firewall helper.
const (
	egressPoolsExhausted    = "docker_address_pools_exhausted"
	egressProbeNameTaken    = "docker_test_network_name_taken"
	egressRecordsUnreadable = "worker_records_unreadable"
)

// egressBlocked lists every IPv4 range that is not public unicast.
var egressBlocked = []string{
	"0.0.0.0/8",
	"10.0.0.0/8",
	"100.64.0.0/10",
	"127.0.0.0/8",
	"169.254.0.0/16",
	"172.16.0.0/12",
	"192.0.0.0/24",
	"192.168.0.0/16",
	"198.18.0.0/15",
	"224.0.0.0/4",
	"240.0.0.0/4",
}

var defaultEgressDNS = []string{"1.1.1.1", "8.8.8.8"}

var egressFailurePattern = regexp.MustCompile(`runnerhub-egress-failure=([a-z0-9_]+)`)
var egressRestoredPattern = regexp.MustCompile(`runnerhub-egress-restored=(\S+)`)
var egressLeftoverPattern = regexp.MustCompile(`runnerhub-egress-leftover=([a-z0-9]+)`)
var egressMTUPattern = regexp.MustCompile(`^[1-9][0-9]{2,4}$`)

// egressScript runs under the host's /bin/sh. Its arguments are the owner's
// chain prefix followed by one (chain, bridge, IPv4 rules) triple per worker.
//
// Every chain is replaced and moved to the front of PREROUTING in one
// iptables-restore transaction, so re-applying a running worker's rules never
// leaves a gap. IPv6 is dropped entirely when the host has it. Afterwards the
// script removes chains with the owner's prefix whose bridge is gone. It never
// touches any other rule.
//
// It prints every chain that was not attached before, and the tools that could
// not remove leftovers. A leftover matches no traffic, so it is not a failure.
// Shell functions called before || run without set -e, so remove_stale checks
// each command itself.
const egressScript = `set -eu
PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin:/run/current-system/sw/bin
fail() { echo "runnerhub-egress-failure=$1"; exit 1; }
tools="iptables"
if [ -e /proc/net/if_inet6 ]; then tools="iptables ip6tables"; fi
for t in $tools; do
  command -v "$t" >/dev/null 2>&1 && command -v "$t-restore" >/dev/null 2>&1 || fail "${t}_not_found_on_host"
  "$t" -w 10 -t raw -S PREROUTING >/dev/null || fail "${t}_raw_table_unavailable"
done
install_chain() {
  jump="PREROUTING -i $3 -j $2"
  old=""
  if "$1" -w 10 -t raw -C $jump 2>/dev/null; then old="-D $jump"; fi
  printf '*raw\n:%s - [0:0]\n%s\n%s\n-I PREROUTING 1 -i %s -j %s\nCOMMIT\n' "$2" "$4" "$old" "$3" "$2" |
    "$1-restore" -w 10 --noflush || fail "${1}_rules_rejected"
  "$1" -w 10 -t raw -C $jump || fail "${1}_rules_not_active"
  [ -n "$old" ] || echo "runnerhub-egress-restored=$2"
}
remove_stale() {
  rules="$("$1" -w 10 -t raw -S)" || return 1
  for chain in $(printf '%s\n' "$rules" | sed -n "s/^-N \($2[0-9a-f]*\)\$/\1/p"); do
    jumps="$(printf '%s\n' "$rules" | sed -n "s/^-A PREROUTING -i \([a-z0-9]*\) -j $chain\$/\1/p")"
    live=""
    for bridge in $jumps; do
      if grep -q "^ *$bridge:" /proc/net/dev; then live=1; fi
    done
    [ -z "$live" ] || continue
    for bridge in $jumps; do "$1" -w 10 -t raw -D PREROUTING -i "$bridge" -j "$chain" || return 1; done
    "$1" -w 10 -t raw -F "$chain" || return 1
    "$1" -w 10 -t raw -X "$chain" || return 1
  done
}
owner="$1"
shift
while [ "$#" -gt 0 ]; do
  install_chain iptables "$1" "$2" "$3"
  case "$tools" in *ip6tables*) install_chain ip6tables "$1" "$2" "-A $1 -j DROP" ;; esac
  shift 3
done
for t in $tools; do remove_stale "$t" "$owner" || echo "runnerhub-egress-leftover=$t"; done`

// egressWorker is the durable record in a restricted worker's state directory.
// It is written before the network exists, so cleanup always finds it.
type egressWorker struct {
	Worker string   `json:"worker"`
	Allow  []string `json:"allow,omitempty"`
}

type egressNames struct{ network, bridge, chain string }

// egressLock serializes this agent's firewall changes. A check can hold it for
// minutes, so creates and deletes wait only as long as their context allows and
// never longer than egressLockTimeout, because the controller keeps renewing
// their lease. Enrollment and heartbeats do not wait at all.
type egressLock chan struct{}

var errEgressBusy = errors.New("internet-only egress rules are being changed")

func (l egressLock) lock(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, egressLockTimeout)
	defer cancel()
	select {
	case l <- struct{}{}:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("%w: %w", errEgressBusy, ctx.Err())
	}
}

func (l egressLock) tryLock() bool {
	select {
	case l <- struct{}{}:
		return true
	default:
		return false
	}
}

func (l egressLock) unlock() { <-l }

type egressState struct {
	firewall egressLock

	// mu guards the fields below and is never held during a Docker call.
	mu               sync.Mutex
	checking         bool
	requestedAt      time.Time
	lastCheck        time.Time // paces checks; only checkEgress moves it
	leftoverSince    time.Time // when rules may have been left behind, or zero
	supported        bool
	reason           string
	checkedAt        time.Time // when supported and reason were last updated
	failedRestores   int
	isolation        string          // a core.EgressIsolation value, or empty
	stoppedWorkers   bool            // a running worker was interrupted since the host last worked
	incident         string          // file that keeps stoppedWorkers across restarts
	starts           map[string]bool // creates in progress by safe worker ID, and whether they were canceled
	exhaustedAt      time.Time       // when Docker last had no free address pool, or zero
	networkProbed    time.Time       // when the last probe for one started
	networkProbeWait time.Duration   // until the next probe, or zero for the shortest
	exhaustedReason  string          // what the last probe found
	probingNetwork   bool
	loggedAt         map[string]time.Time
	now              func() time.Time
}

func newEgressState(stateDir string) *egressState {
	e := &egressState{firewall: make(egressLock, 1), loggedAt: map[string]time.Time{}, starts: map[string]bool{}, now: time.Now}
	e.incident = filepath.Join(stateDir, egressIncident)
	// After a restart the stopped workers may be gone, but not the incident.
	if _, err := os.Lstat(e.incident); err == nil {
		e.stoppedWorkers, e.isolation = true, core.EgressIsolationStopped
	}
	return e
}

var errEgressStartCanceled = errors.New("internet-only egress was lost while the worker was starting")

// beginStart registers a create whose rules were just installed. An emergency
// stop cancels it before looking for containers, and the create asks
// startAllowed after starting its last one. So either the stop finds the
// container, or the create fails and removes it.
func (e *egressState) beginStart(worker string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.starts[safeID(worker)] = false
}

func (e *egressState) cancelStart(worker string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if _, starting := e.starts[safeID(worker)]; starting {
		e.starts[safeID(worker)] = true
	}
}

func (e *egressState) startAllowed(worker string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.starts[safeID(worker)] {
		return errEgressStartCanceled
	}
	return nil
}

func (e *egressState) endStart(worker string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	delete(e.starts, safeID(worker))
}

// logSometimes logs a condition that lasts, without repeating it every minute.
func (e *egressState) logSometimes(key, format string, args ...any) {
	e.mu.Lock()
	last, logged := e.loggedAt[key]
	due := !logged || e.now().Sub(last) >= egressLogInterval
	if due {
		e.loggedAt[key] = e.now()
	}
	e.mu.Unlock()
	if due {
		log.Printf(format, args...)
	}
}

func publicIPv4(addr netip.Addr) bool {
	return !slices.ContainsFunc(egressBlocked, func(cidr string) bool { return netip.MustParsePrefix(cidr).Contains(addr) })
}

// parseEgressDNS rejects addresses that no allowlist can make usable. A server
// on a private network is checked against each pool in checkEgressDNS.
func parseEgressDNS(servers []string) ([]string, error) {
	if len(servers) == 0 {
		return defaultEgressDNS, nil
	}
	for _, server := range servers {
		addr, err := netip.ParseAddr(server)
		if err != nil || !addr.Is4() {
			return nil, fmt.Errorf("egress DNS server %q must be an IPv4 address", server)
		}
		if addr.IsLoopback() || addr.IsLinkLocalUnicast() || addr.IsUnspecified() || addr.IsMulticast() || addr == netip.AddrFrom4([4]byte{255, 255, 255, 255}) {
			return nil, fmt.Errorf("egress DNS server %q is not reachable from a worker", server)
		}
	}
	return servers, nil
}

// checkEgressDNS fails a create whose workers could not resolve any name, or
// only after a timeout on every lookup.
func (p *Provider) checkEgressDNS(allow []core.EgressDestination) error {
	for _, server := range p.cfg.EgressDNS {
		addr, err := netip.ParseAddr(server)
		if err != nil {
			return err
		}
		// A broader entry does not open the Docker host, which may well be the
		// resolver, so only the exact one is sure to work.
		exact := core.EgressDestination{Prefix: netip.PrefixFrom(addr, 32), Port: 53}
		if !publicIPv4(addr) && !slices.Contains(allow, exact) {
			return fmt.Errorf("egress DNS server %s is private; add exactly %s to the pool's egress allowlist", server, exact)
		}
	}
	return nil
}

// requireSupported accepts the one non-default egress policy this provider
// enforces and applies the shared launch gate to everything else.
func requireSupported(s provider.WorkerSpec) error {
	if s.EgressPolicy == core.EgressInternetOnly {
		if _, err := core.ParseEgressAllow(s.EgressAllow); err != nil {
			return err
		}
		s.EgressPolicy, s.EgressAllow = "", nil
	}
	return s.RequireTrusted()
}

// egressOwner scopes names to one agent, even when several share a daemon.
func (p *Provider) egressOwner() string { return p.probeSuffix()[:6] }

func (p *Provider) egressNames(workerID string) egressNames {
	sum := sha256.Sum256([]byte(p.probeSuffix() + "\x00" + workerID))
	id := fmt.Sprintf("%x", sum[:])[:11]
	return egressNames{
		network: egressNetworkPrefix + id,
		bridge:  egressBridgePrefix + id,
		chain:   egressChainPrefix + p.egressOwner() + "-" + id,
	}
}

// egressRules renders the IPv4 filter for one worker. RETURN hands a packet
// back to the host's own rules, so a profile never permits what the host
// blocks. Only an exact address with a port can open the Docker host itself; a
// broader exception, such as the whole LAN, does not include it.
func egressRules(chain string, allow []core.EgressDestination) string {
	var exact, broad []string
	for _, d := range allow {
		dst := "-A " + chain + " -d " + d.Prefix.String()
		if d.Port == 0 {
			broad = append(broad, dst+" -j RETURN")
			continue
		}
		rules := &broad
		if d.Prefix.IsSingleIP() {
			rules = &exact
		}
		for _, proto := range []string{"tcp", "udp"} {
			*rules = append(*rules, fmt.Sprintf("%s -p %s -m %s --dport %d -j RETURN", dst, proto, proto, d.Port))
		}
	}
	// The host can also have public addresses.
	rules := append(exact, "-A "+chain+" -m addrtype --dst-type LOCAL -j DROP")
	rules = append(rules, broad...)
	for _, cidr := range egressBlocked {
		rules = append(rules, "-A "+chain+" -d "+cidr+" -j DROP")
	}
	return strings.Join(rules, "\n")
}

func (p *Provider) egressHelperImage() (string, error) {
	// Prefer the runner image: every Docker host already has it.
	for _, image := range append(append([]string(nil), p.cfg.AllowedImages...), p.cfg.DinDImage) {
		if images.ValidatePinned(image) == nil {
			return image, nil
		}
	}
	return "", errors.New("runnerhub-egress-failure=no_pinned_helper_image")
}

// applyEgressRules installs the rules of the given workers and removes this
// agent's leftovers. It returns the chains that were not attached before. The
// caller holds egress.firewall.
func (p *Provider) applyEgressRules(ctx context.Context, timeout time.Duration, workers []egressWorker) ([]string, error) {
	image, err := p.egressHelperImage()
	if err != nil {
		return nil, err
	}
	var id [8]byte
	if _, err := rand.Read(id[:]); err != nil {
		return nil, err
	}
	name := fmt.Sprintf("runnerhub-egress-helper-%x", id)
	pull := "missing"
	if p.cfg.PullPolicy == "never" {
		pull = "never"
	}
	// Docker writes the container's ID here after creating it and before
	// starting it. The firewall lock makes one name enough.
	cidFile := filepath.Join(p.cfg.StateDir, egressHelperID)
	if err := os.Remove(cidFile); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("prepare firewall helper: %w", err)
	}
	defer os.Remove(cidFile)
	args := []string{
		"run", "--rm", "--pull", pull, "--name", name, "--cidfile", cidFile,
		"--label", "io.runnerhub.role=egress-firewall",
		"--network", "host", "--userns", "host", "--user", "0:0",
		"--cap-drop", "ALL", "--cap-add", "NET_ADMIN", "--cap-add", "NET_RAW", "--cap-add", "SYS_CHROOT",
		"--security-opt", "no-new-privileges", "--security-opt", "label=disable",
		"--mount", "type=bind,src=/,dst=/host,readonly",
		// iptables takes its lock in /run.
		"--mount", "type=bind,src=/run,dst=/host/run",
		"--entrypoint", "chroot", image,
		"/host", "/bin/sh", "-c", egressScript, "runnerhub-egress", egressChainPrefix + p.egressOwner() + "-",
	}
	for _, w := range workers {
		allow, err := core.ParseEgressAllow(w.Allow)
		if err != nil {
			return nil, err
		}
		names := p.egressNames(w.Worker)
		args = append(args, names.chain, names.bridge, egressRules(names.chain, allow))
	}
	helper, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	out, err := p.run.Run(helper, p.cfg.DockerBinary, args...)
	if err != nil {
		if helper.Err() != nil {
			p.removeEgressHelper(ctx, name)
			// Without an ID it never started, for example because its image was
			// still being pulled. "docker rm -f" does not tell the difference.
			if id, err := os.ReadFile(cidFile); len(id) > 0 || err != nil && !errors.Is(err, os.ErrNotExist) {
				p.egress.setLeftovers(true)
			}
		}
		return nil, err
	}
	if m := egressLeftoverPattern.FindStringSubmatch(out); m != nil {
		p.egress.logSometimes("leftover", "docker: %s could not remove unused internet-only rules; will retry: %s", m[1], sanitizeDiagnostics(out))
		p.egress.setLeftovers(true)
	} else {
		p.egress.setLeftovers(false)
	}
	var missing []string
	for _, m := range egressRestoredPattern.FindAllStringSubmatch(out, -1) {
		missing = append(missing, m[1])
	}
	return missing, nil
}

// removeEgressHelper stops a helper that ran out of time. Ending the Docker
// client leaves its container running, which could still change rules.
func (p *Provider) removeEgressHelper(ctx context.Context, name string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), egressHelperRemoval)
	defer cancel()
	if _, err := p.run.Run(ctx, p.cfg.DockerBinary, "rm", "-f", "-v", name); err != nil && !isNoSuchContainer(err) {
		log.Printf("docker: remove timed-out firewall helper %s: %s", name, sanitizeDiagnostics(err.Error()))
	}
}

// prepareEgress returns the network arguments for the worker's runner
// container; an open pool's worker has some only while workers are isolated from
// each other. Any error must fail the create.
func (p *Provider) prepareEgress(ctx context.Context, s provider.WorkerSpec, secretDir string) ([]string, error) {
	if s.EgressPolicy != core.EgressInternetOnly {
		return p.prepareWorkerNetwork(ctx, s, secretDir)
	}
	allow, err := core.ParseEgressAllow(s.EgressAllow)
	if err != nil {
		return nil, err
	}
	if err := p.checkEgressDNS(allow); err != nil {
		return nil, err
	}
	if err := p.egress.firewall.lock(ctx); err != nil {
		return nil, fmt.Errorf("enforce internet-only egress: %w", err)
	}
	defer p.egress.firewall.unlock()
	record := egressWorker{Worker: s.WorkerID, Allow: s.EgressAllow}
	if err := writeEgressMarker(secretDir, record); err != nil {
		return nil, fmt.Errorf("record internet-only egress: %w", err)
	}
	names := p.egressNames(s.WorkerID)
	if err := p.ensureEgressNetwork(ctx, names, record); err != nil {
		if addressPoolsExhausted(err) {
			// The scheduler must stop choosing this host, not retry on it.
			p.egress.setExhausted(true)
		}
		return nil, fmt.Errorf("create internet-only network: %w", err)
	}
	if _, err := p.applyEgressRules(ctx, egressHelperTimeout, []egressWorker{record}); err != nil {
		// Stop advertising the capability, so the pool is not placed here
		// again until a later check succeeds.
		p.egress.set(false, egressFailureReason(err))
		return nil, fmt.Errorf("enforce internet-only egress: %w", err)
	}
	p.egress.beginStart(s.WorkerID)
	// Docker would otherwise copy the host's search domains, which name the LAN
	// or tailnet and would be sent to a public resolver.
	args := []string{"--network", names.network, "--dns-search", "."}
	for _, server := range p.cfg.EgressDNS {
		args = append(args, "--dns", server)
	}
	return args, nil
}

// prepareDinDStart publishes the cleanup record before anything exists that a
// failed startup would have to remove.
func (p *Provider) prepareDinDStart(ctx context.Context, startup *dindStartup, s provider.WorkerSpec, secretDir string) ([]string, error) {
	if err := startup.publish(); err != nil {
		return nil, err
	}
	return p.prepareEgress(ctx, s, secretDir)
}

// dindDNSArgs gives nested containers the same resolvers. The inner daemon
// would otherwise see only Docker's loopback resolver, which it cannot pass on.
func (p *Provider) dindDNSArgs(ctx context.Context, s provider.WorkerSpec) ([]string, error) {
	var args []string
	servers := p.cfg.EgressDNS
	if s.EgressPolicy == core.EgressInternetOnly {
		args = append(args, "--dns-search=.")
	} else {
		if !p.cfg.IsolateWorkers {
			return nil, nil
		}
		var err error
		if servers, err = p.sharedBridgeDNS(ctx, s.Image); err != nil {
			return nil, err
		}
	}
	for _, server := range servers {
		args = append(args, "--dns="+server)
	}
	return args, nil
}

type dockerNetwork struct {
	Driver     string            `json:"Driver"`
	EnableIPv6 bool              `json:"EnableIPv6"`
	Labels     map[string]string `json:"Labels"`
	Options    map[string]string `json:"Options"`
}

func (p *Provider) inspectNetwork(ctx context.Context, name string) (n dockerNetwork, found bool, err error) {
	out, err := p.run.Run(ctx, p.cfg.DockerBinary, "network", "inspect", name, "--format", "{{json .}}")
	if isNoSuchNetwork(err) {
		return n, false, nil
	}
	if err != nil {
		return n, false, err
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &n); err != nil {
		return n, false, fmt.Errorf("unexpected Docker network inspect output for %s", name)
	}
	return n, true, nil
}

func isNoSuchNetwork(err error) bool {
	if err == nil {
		return false
	}
	detail := strings.ToLower(err.Error())
	return strings.Contains(detail, "no such network") || strings.Contains(detail, "network") && strings.Contains(detail, "not found")
}

// addressPoolsExhausted recognizes the wording of old and new Docker releases:
// "all predefined address pools have been fully subnetted" and "could not find
// an available, non-overlapping IPv4 address pool among the defaults ...".
func addressPoolsExhausted(err error) bool {
	detail := strings.ToLower(err.Error())
	return strings.Contains(detail, "predefined address pools") ||
		strings.Contains(detail, "non-overlapping") && strings.Contains(detail, "address pool")
}

func (p *Provider) ownsEgressNetwork(n dockerNetwork, workerID string) bool {
	return n.Labels[egressLabel] == p.egressOwner() && n.Labels["io.runnerhub.worker"] == workerID
}

func (p *Provider) ensureEgressNetwork(ctx context.Context, names egressNames, record egressWorker) error {
	ctx, cancel := context.WithTimeout(ctx, egressNetworkTimeout)
	defer cancel()
	allow := strings.Join(record.Allow, ",")
	n, found, err := p.inspectNetwork(ctx, names.network)
	if err != nil {
		return err
	}
	if !found {
		args := []string{
			"network", "create", "--driver", "bridge", "--ipv6=false",
			"--label", egressLabel + "=" + p.egressOwner(),
			"--label", "io.runnerhub.worker=" + record.Worker,
			// A second copy of the record, in case the file cannot be read.
			"--label", egressAllowLabel + "=" + allow,
			"--opt", "com.docker.network.bridge.name=" + names.bridge,
		}
		args = append(args, p.defaultBridgeMTUArgs(ctx)...)
		if _, err := p.run.Run(ctx, p.cfg.DockerBinary, append(args, names.network)...); err != nil {
			if ctx.Err() != nil {
				p.expectLateNetwork()
			}
			return err
		}
		if n, found, err = p.inspectNetwork(ctx, names.network); err != nil {
			return err
		}
	}
	// The rules match on the bridge name, so prove that the network uses it.
	if !found || !p.ownsEgressNetwork(n, record.Worker) || n.Labels[egressAllowLabel] != allow || n.Driver != "bridge" || n.EnableIPv6 ||
		n.Options["com.docker.network.bridge.name"] != names.bridge {
		return fmt.Errorf("network %s does not have the expected owner and settings", names.network)
	}
	return nil
}

// defaultBridgeMTUArgs copies the daemon's MTU, which user-defined networks do
// not inherit.
func (p *Provider) defaultBridgeMTUArgs(ctx context.Context) []string {
	bridge, ok, err := p.inspectNetwork(ctx, "bridge")
	if mtu := bridge.Options["com.docker.network.driver.mtu"]; err == nil && ok && egressMTUPattern.MatchString(mtu) {
		return []string{"--opt", "com.docker.network.driver.mtu=" + mtu}
	}
	return nil
}

// expectLateNetwork makes background checks look for a network that Docker may
// create after its worker's cleanup found none. The record survives a restart.
func (p *Provider) expectLateNetwork() {
	path, now := filepath.Join(p.cfg.StateDir, egressLateNetwork), p.egress.now()
	if err := errors.Join(os.WriteFile(path, nil, 0o600), os.Chtimes(path, now, now)); err != nil {
		log.Printf("docker: a late internet-only network may be left behind: %v", err)
	}
}

func (p *Provider) lateNetworkExpected() bool {
	_, err := os.Lstat(filepath.Join(p.cfg.StateDir, egressLateNetwork))
	return err == nil
}

// lateNetworksSwept forgets the record once no abandoned create can be running.
func (p *Provider) lateNetworksSwept() {
	path := filepath.Join(p.cfg.StateDir, egressLateNetwork)
	if info, err := os.Lstat(path); err == nil && p.egress.now().Sub(info.ModTime()) >= egressLateNetworkWait {
		_ = os.Remove(path)
	}
}

// releaseEgress removes a worker's network and then its rules. It runs after
// the worker's containers are gone. An open worker has no rules, and a network
// only if workers were isolated from each other. Docker refuses to remove a
// network in use, so rules never outlive their protection.
func (p *Provider) releaseEgress(ctx context.Context, stateDir string) error {
	if err := p.releaseWorkerNetwork(ctx, stateDir); err != nil {
		return err
	}
	if !hasEgressMarker(stateDir) {
		return nil
	}
	if err := p.egress.firewall.lock(ctx); err != nil {
		return fmt.Errorf("release internet-only egress: %w", err)
	}
	defer p.egress.firewall.unlock()
	if err := p.releaseEgressNetwork(ctx, stateDir); err != nil {
		return err
	}
	if _, err := p.applyEgressRules(ctx, egressHelperTimeout, nil); err != nil {
		// With the bridge gone these rules match nothing, and the next check
		// that succeeds removes them. Do not hold the worker's cleanup for it.
		log.Printf("docker: remove internet-only rules: %s", sanitizeDiagnostics(err.Error()))
		p.egress.set(false, egressFailureReason(err))
		p.egress.setLeftovers(true)
	}
	return os.Remove(filepath.Join(stateDir, egressMarker))
}

// releaseEgressLater is releaseEgress for heartbeats. It does not wait for a
// firewall change, and leaves the rules to the next background check.
func (p *Provider) releaseEgressLater(ctx context.Context, stateDir string) error {
	if err := p.releaseWorkerNetwork(ctx, stateDir); err != nil {
		return err
	}
	if !hasEgressMarker(stateDir) {
		return nil
	}
	if !p.egress.firewall.tryLock() {
		return errEgressBusy
	}
	defer p.egress.firewall.unlock()
	if err := p.releaseEgressNetwork(ctx, stateDir); err != nil {
		return err
	}
	p.egress.setLeftovers(true)
	return os.Remove(filepath.Join(stateDir, egressMarker))
}

// releaseEgressNetwork finds the network through the worker's record or, if
// that cannot be read, through the network's labels.
func (p *Provider) releaseEgressNetwork(ctx context.Context, stateDir string) error {
	ctx, cancel := context.WithTimeout(ctx, egressNetworkTimeout)
	defer cancel()
	record, err := readEgressMarker(stateDir)
	if err == nil {
		return p.removeEgressNetwork(ctx, p.egressNames(record.Worker).network, record.Worker)
	}
	p.logUnreadableRecord(stateDir, err)
	networks, err := p.egressNetworks(ctx)
	if err != nil {
		return err
	}
	for _, w := range networks {
		if safeID(w.Worker) != filepath.Base(stateDir) {
			continue
		}
		if err := p.removeEgressNetwork(ctx, p.egressNames(w.Worker).network, w.Worker); err != nil {
			return err
		}
	}
	return nil
}

func (p *Provider) logUnreadableRecord(stateDir string, err error) {
	p.egress.logSometimes("record:"+stateDir, "docker: cannot read the internet-only record in %s; using its network's labels: %v", stateDir, err)
}

func (p *Provider) removeEgressNetwork(ctx context.Context, network, workerID string) error {
	n, found, err := p.inspectNetwork(ctx, network)
	if err != nil {
		return fmt.Errorf("inspect internet-only network: %w", err)
	}
	if !found || !p.ownsEgressNetwork(n, workerID) {
		return nil
	}
	if _, err := p.run.Run(ctx, p.cfg.DockerBinary, "network", "rm", network); err != nil && !isNoSuchNetwork(err) {
		return fmt.Errorf("remove internet-only network: %w", err)
	}
	p.egress.setExhausted(false)
	return nil
}

// egressCapability reports the last check's result and starts a new check when
// one is due. It never waits for it: enrollment and heartbeats call this.
func (p *Provider) egressCapability() egressStatus {
	p.startEgressCheck()
	return p.egress.status()
}

// RequestEgressCheck tells the agent that a pool needs internet-only egress on
// this host. It returns at once; a later heartbeat carries the result.
func (p *Provider) RequestEgressCheck() {
	p.egress.mu.Lock()
	p.egress.requestedAt = p.egress.now()
	p.egress.mu.Unlock()
	p.startEgressCheck()
}

func (p *Provider) startEgressCheck() {
	if !p.claimEgressCheck() {
		return
	}
	go func() {
		// Not tied to the caller: a heartbeat's context ends with its session.
		ctx, cancel := context.WithTimeout(context.Background(), egressCheckTimeout)
		defer cancel()
		p.checkEgress(ctx)
		p.egress.mu.Lock()
		p.egress.checking = false
		p.egress.mu.Unlock()
	}()
}

// claimEgressCheck reports whether the caller should run a check now: every
// minute while there are restricted workers or isolation was lost, and every
// ten minutes while a pool asks for it. Leftover rules match no traffic, so
// after ten minutes of trying they are retried only at the slower pace. A host
// that needs none of this is never checked.
func (p *Provider) claimEgressCheck() bool {
	e := p.egress
	e.mu.Lock()
	defer e.mu.Unlock()
	now := e.now()
	age := now.Sub(e.lastCheck)
	if e.checking || !e.lastCheck.IsZero() && age < egressReapplyInterval {
		return false
	}
	slow := e.lastCheck.IsZero() || age >= egressCheckInterval
	requested := slow && now.Sub(e.requestedAt) < egressRequestLifetime
	leftovers := !e.leftoverSince.IsZero() && (slow || now.Sub(e.leftoverSince) < egressCheckInterval)
	late := slow && p.lateNetworkExpected()
	if !requested && !leftovers && !late && e.isolation == "" {
		// An unreadable directory could belong to a running worker.
		if dirs, err := p.egressStateDirs(); err == nil && len(dirs) == 0 {
			return false
		}
	}
	e.checking = true
	return true
}

// checkEgress proves that this host can enforce internet-only egress by
// installing and removing the rules of a probe that has no bridge. The same
// step re-applies the rules of running workers and removes leftovers. Workers
// whose rules cannot be restored are stopped after a few attempts.
func (p *Provider) checkEgress(ctx context.Context) {
	workers, unidentified, stop := p.restoreAndRecordEgress(ctx)
	if !stop {
		return
	}
	// Stopping can take a while and changes no rules, so creates and deletes
	// need not wait for it. Checks never overlap.
	interrupted, err := p.stopUnprotectedWorkers(ctx, workers)
	if err != nil {
		log.Printf("docker: stop workers without internet-only rules; will retry: %s", sanitizeDiagnostics(err.Error()))
	}
	// A worker that cannot be identified was not stopped either.
	p.egress.recordStop(interrupted, errors.Join(err, unidentified))
}

// restoreAndRecordEgress publishes the result before it lets go of the
// firewall. Otherwise an older success could replace the failure of a create
// that ran in between. It reports whether the workers must be stopped.
func (p *Provider) restoreAndRecordEgress(ctx context.Context) (workers []egressWorker, unidentified error, stop bool) {
	if p.egress.firewall.lock(ctx) != nil {
		return nil, nil, false // Nothing was checked, so the next heartbeat starts over.
	}
	defer p.egress.firewall.unlock()
	workers, unidentified, err := p.restoreEgress(ctx)

	unprotected := err != nil && len(workers) > 0
	reason := ""
	switch {
	case err != nil:
		reason = egressFailureReason(err)
	case unidentified != nil:
		reason, err = egressRecordsUnreadable, unidentified
	}
	if err != nil && (p.egress.status().reason != reason || unprotected) {
		log.Printf("docker: internet-only egress unavailable (%s; restricted workers=%d): %s", reason, len(workers), sanitizeDiagnostics(err.Error()))
	}
	return workers, unidentified, p.egress.recordRestore(reason, unprotected, unidentified != nil)
}

// restoreEgress re-applies every known worker's rules. A worker that cannot be
// identified is reported apart, because the others are still protected.
func (p *Provider) restoreEgress(ctx context.Context) (workers []egressWorker, unidentified, err error) {
	workers, unidentified = p.restrictedWorkers(ctx)
	timeout := egressCheckTimeout
	if len(workers) > 0 {
		timeout = egressHelperTimeout // They may be open until this ends.
	}
	probe := egressWorker{Worker: egressProbeWorker, Allow: []string{"10.0.0.1:443"}}
	missing, err := p.applyEgressRules(ctx, timeout, slices.Concat(workers, []egressWorker{probe}))
	for _, w := range workers {
		if slices.Contains(missing, p.egressNames(w.Worker).chain) {
			log.Printf("docker: internet-only rules of worker %s were missing and have been restored; something removed them, such as a firewall reload, and its network was open until now", w.Worker)
		}
	}
	return workers, unidentified, err
}

// stopUnprotectedWorkers stops workers by the exact containers they own and
// reports whether any running worker was interrupted, now or earlier.
func (p *Provider) stopUnprotectedWorkers(ctx context.Context, workers []egressWorker) (bool, error) {
	var (
		wg          sync.WaitGroup
		mu          sync.Mutex
		interrupted bool
		result      error
	)
	slots := make(chan struct{}, egressParallelStops)
	for _, w := range workers {
		slots <- struct{}{}
		wg.Go(func() {
			defer func() { <-slots }()
			ok, err := p.stopUnprotectedWorker(ctx, w)
			mu.Lock()
			defer mu.Unlock()
			interrupted = interrupted || ok
			result = errors.Join(result, err)
		})
	}
	wg.Wait()
	return interrupted, result
}

// stopUnprotectedWorker marks a worker whose runner is still running before it
// stops it, so that Inspect reports it as failed even if the stop does not
// work, and the control plane then deletes it. One whose job already ended
// keeps its own result. The first result is true for a worker that this or an
// earlier attempt interrupted, even if the stop's outcome is unknown: its job is
// reported as failed, and the worker may be deleted before the next attempt.
func (p *Provider) stopUnprotectedWorker(ctx context.Context, w egressWorker) (bool, error) {
	p.egress.cancelStart(w.Worker) // Before looking for its containers.
	name := workerContainerName(w.Worker)
	sidecar, result := p.findOwnedWorkerContainer(ctx, name+"-dind", w.Worker, "dind")
	runner, err := p.findOwnedWorkerContainer(ctx, name, w.Worker, "runner")
	result = errors.Join(result, err)
	running := false
	if runner != "" {
		state, err := p.inspectContainer(ctx, runner)
		if err != nil && !isNoSuchContainer(err) {
			result = errors.Join(result, err)
		}
		running = err == nil && state.Running
	}
	marker := filepath.Join(p.workerStateDir(safeID(w.Worker)), egressLostMarker)
	interrupted := p.egressLost(safeID(w.Worker))
	if running {
		log.Printf("docker: stopping worker %s because its internet-only rules could not be restored", w.Worker)
		if err := os.WriteFile(marker, nil, 0o600); err != nil && !errors.Is(err, os.ErrNotExist) {
			result = errors.Join(result, err)
		}
	}
	if running {
		// The control plane may delete this worker, and the agent restart, before
		// the other stops end. recordStop removes the file if nothing was
		// interrupted, and retries a failed write.
		if err := os.WriteFile(p.egress.incident, nil, 0o600); err != nil {
			log.Printf("docker: save the internet-only incident; will retry: %v", err)
		}
	}
	// One container per call: Docker joins the errors of several, so a missing
	// one could hide that another did not stop. A sidecar shares its runner's
	// network, so it goes first.
	stop := func(id string) error {
		_, err := p.run.Run(ctx, p.cfg.DockerBinary, "stop", "-t", "10", id)
		return err
	}
	if sidecar != "" {
		if err := stop(sidecar); err != nil && !isNoSuchContainer(err) {
			result = errors.Join(result, err)
		}
	}
	if !running {
		return interrupted, result
	}
	err = stop(runner)
	if isNoSuchContainer(err) {
		// It was deleted in the meantime, so nothing was interrupted here.
		if !interrupted {
			_ = os.Remove(marker)
		}
		return interrupted, result
	}
	return true, errors.Join(result, err)
}

// egressLost reports whether the worker was stopped because its rules could not
// be restored.
func (p *Provider) egressLost(stateWorker string) bool {
	if stateWorker == "" {
		return false
	}
	_, err := os.Lstat(filepath.Join(p.workerStateDir(stateWorker), egressLostMarker))
	return err == nil
}

// egressStatus is one consistent view of the state.
type egressStatus struct {
	supported bool
	reason    string
	isolation string
}

func (e *egressState) status() egressStatus {
	e.mu.Lock()
	defer e.mu.Unlock()
	status := egressStatus{e.supported, e.reason, e.isolation}
	switch {
	case e.checkedAt.IsZero() || e.now().Sub(e.checkedAt) > egressResultLifetime:
		status.supported, status.reason = false, core.EgressNotChecked
	case e.supported && !e.exhaustedAt.IsZero():
		status.supported, status.reason = false, e.exhaustedReason
	}
	return status
}

// set records what the last firewall change proved. The caller holds firewall,
// so results are published in the order in which they were obtained.
func (e *egressState) set(supported bool, reason string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.supported, e.reason, e.checkedAt = supported, reason, e.now()
}

// setLeftovers records that rules may have been left behind, or that every
// leftover is gone.
func (e *egressState) setLeftovers(left bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if !left {
		e.leftoverSince = time.Time{}
	} else if e.leftoverSince.IsZero() {
		e.leftoverSince = e.now()
	}
}

// setExhausted records that Docker had no free address pool for a worker's
// network, or that it has one again. Until then no worker that needs a network
// is placed here; see networksExhausted.
func (e *egressState) setExhausted(exhausted bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if !exhausted {
		e.exhaustedAt, e.networkProbeWait = time.Time{}, 0
		return
	}
	e.exhaustedAt, e.exhaustedReason = e.now(), egressPoolsExhausted
}

// exhausted returns why there is no network for the next worker, or nothing.
func (e *egressState) exhausted() string {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.exhaustedAt.IsZero() {
		return ""
	}
	return e.exhaustedReason
}

// recordRestore publishes a check's whole result at once; an empty reason means
// success. The caller holds firewall. It reports whether enough restores failed
// in a row that the unprotected workers must be stopped.
func (e *egressState) recordRestore(reason string, unprotected, unidentified bool) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	now, ok := e.now(), reason == ""
	e.supported, e.reason, e.checkedAt, e.lastCheck = ok, reason, now, now
	if ok {
		e.failedRestores, e.isolation, e.stoppedWorkers = 0, "", false
		e.saveIncident()
		return false
	}
	if unprotected {
		e.failedRestores++
	} else if !e.stoppedWorkers {
		e.failedRestores = 0
	}
	e.saveIncident() // Again, in case the disk was full.
	stop := unprotected && e.failedRestores >= egressRestoreAttempts
	switch {
	case stop:
		// recordStop decides. Until then the last answer stands.
	case unprotected || unidentified:
		e.isolation = core.EgressIsolationUnprotected
	case e.stoppedWorkers:
		// The incident lasts until the host works again.
		e.isolation = core.EgressIsolationStopped
	default:
		e.isolation = ""
	}
	return stop
}

// saveIncident makes the file match stoppedWorkers. The caller holds mu.
func (e *egressState) saveIncident() {
	var err error
	if e.stoppedWorkers {
		err = os.WriteFile(e.incident, nil, 0o600)
	} else if err = os.Remove(e.incident); errors.Is(err, os.ErrNotExist) {
		err = nil
	}
	if err != nil {
		log.Printf("docker: save the internet-only incident; will retry: %v", err)
	}
}

// recordStop publishes what became of the workers that had to be stopped. If
// all of them had already ended, nothing is unprotected and no job was failed.
func (e *egressState) recordStop(interrupted bool, err error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.stoppedWorkers = e.stoppedWorkers || interrupted
	e.saveIncident()
	switch {
	case err != nil:
		e.isolation = core.EgressIsolationUnprotected
	case e.stoppedWorkers:
		e.isolation = core.EgressIsolationStopped
	default:
		e.isolation = ""
	}
}

// egressFailureReason publishes only fixed codes, never helper output.
func egressFailureReason(err error) string {
	if m := egressFailurePattern.FindStringSubmatch(err.Error()); m != nil {
		return m[1]
	}
	return "firewall_helper_failed"
}

// egressNetworks lists this agent's networks with the record in their labels.
func (p *Provider) egressNetworks(ctx context.Context) ([]egressWorker, error) {
	out, err := p.run.Run(ctx, p.cfg.DockerBinary, "network", "ls", "--filter", "label="+egressLabel+"="+p.egressOwner(),
		"--format", `{{.Name}}|{{.Label "`+egressAllowLabel+`"}}|{{.Label "io.runnerhub.worker"}}`)
	if err != nil {
		return nil, fmt.Errorf("list internet-only networks: %w", err)
	}
	var workers []egressWorker
	for _, line := range strings.Split(out, "\n") {
		fields := strings.SplitN(strings.TrimSpace(line), "|", 3)
		if len(fields) != 3 || fields[2] == "" || fields[0] != p.egressNames(fields[2]).network {
			continue
		}
		w := egressWorker{Worker: fields[2]}
		if fields[1] != "" {
			w.Allow = strings.Split(fields[1], ",")
		}
		if _, err := core.ParseEgressAllow(w.Allow); err != nil {
			w.Allow = nil // Too strict is safe.
		}
		workers = append(workers, w)
	}
	return workers, nil
}

// restrictedWorkers returns every worker whose rules must exist, and removes
// this agent's networks whose worker state is gone. That is best effort: Docker
// keeps a network that still has a container. The error means that a worker may
// exist that is not in the list.
func (p *Provider) restrictedWorkers(ctx context.Context) ([]egressWorker, error) {
	ctx, cancel := context.WithTimeout(ctx, egressNetworkTimeout)
	defer cancel()
	networks, listErr := p.egressNetworks(ctx)
	dirs, err := p.egressStateDirs()
	if err != nil {
		return networks, errors.Join(err, listErr)
	}
	if listErr != nil {
		p.egress.logSometimes("networks", "docker: %s", sanitizeDiagnostics(listErr.Error()))
	}
	swept := listErr == nil
	byDir := map[string]egressWorker{}
	for _, w := range networks {
		byDir[safeID(w.Worker)] = w
		if slices.Contains(dirs, safeID(w.Worker)) {
			continue
		}
		if err := p.removeEgressNetwork(ctx, p.egressNames(w.Worker).network, w.Worker); err != nil {
			swept = false
			p.egress.logSometimes("sweep:"+w.Worker, "docker: remove unused internet-only network: %s", sanitizeDiagnostics(err.Error()))
		}
	}
	if swept {
		p.lateNetworksSwept()
	}
	var workers []egressWorker
	var unidentified error
	for _, dir := range dirs {
		record, err := readEgressMarker(p.workerStateDir(dir))
		if err == nil {
			workers = append(workers, record)
			continue
		}
		p.logUnreadableRecord(p.workerStateDir(dir), err)
		if labeled, ok := byDir[dir]; ok {
			workers = append(workers, labeled)
		} else if listErr != nil {
			unidentified = errors.Join(unidentified, fmt.Errorf("restricted worker in %s: %w", dir, err))
		}
		// Otherwise its network was never created, so it has no containers.
	}
	return workers, unidentified
}

// egressStateDirs names the state directories of restricted workers.
func (p *Provider) egressStateDirs() ([]string, error) {
	entries, err := os.ReadDir(filepath.Join(p.cfg.StateDir, "workers"))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var dirs []string
	for _, entry := range entries {
		if hasEgressMarker(p.workerStateDir(entry.Name())) {
			dirs = append(dirs, entry.Name())
		}
	}
	return dirs, nil
}

// hasEgressMarker also reports a record that exists but cannot be read.
func hasEgressMarker(dir string) bool { return hasMarker(dir, egressMarker) }

func hasMarker(dir, name string) bool {
	_, err := os.Lstat(filepath.Join(dir, name))
	return err == nil || !errors.Is(err, os.ErrNotExist) && !errors.Is(err, syscall.ENOTDIR)
}

func readEgressMarker(dir string) (egressWorker, error) {
	var record egressWorker
	data, err := os.ReadFile(filepath.Join(dir, egressMarker))
	if err != nil {
		return record, err
	}
	if err := json.Unmarshal(data, &record); err != nil || safeID(record.Worker) != filepath.Base(dir) {
		return record, errors.New("invalid internet-only egress record")
	}
	if _, err := core.ParseEgressAllow(record.Allow); err != nil {
		return record, err
	}
	return record, nil
}

func writeEgressMarker(dir string, record egressWorker) error {
	data, err := json.Marshal(record)
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".egress-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(data)
	if err := errors.Join(err, f.Sync(), f.Close()); err != nil {
		return err
	}
	if err := os.Rename(f.Name(), filepath.Join(dir, egressMarker)); err != nil {
		return err
	}
	return syncAggregateDirectory(dir)
}
