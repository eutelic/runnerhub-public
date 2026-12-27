package docker

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/images"
	"github.com/eutelic/runnerhub/internal/provider"
)

// egressDocker models the networks and records every call in order.
type egressDocker struct {
	mu         sync.Mutex // workers are stopped in parallel
	networks   map[string]dockerNetwork
	containers map[string]string // name to "id|role|worker"
	exited     map[string]bool   // by container ID
	calls      [][]string
	helperOut  string
	helperErr  error
	networkRm  error
	rmErr      error
	networkAdd error
	networkLs  error
	stopErr    map[string]error // by container ID
}

func (e *egressState) result() (bool, string) { s := e.status(); return s.supported, s.reason }
func (e *egressState) isolationState() string { return e.status().isolation }

func (d *egressDocker) Run(_ context.Context, _ string, a ...string) (string, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.calls = append(d.calls, a)
	joined := strings.Join(a, " ")
	switch {
	case strings.HasPrefix(joined, "network inspect "):
		n, ok := d.networks[a[2]]
		if !ok {
			return "", errors.New("Error response from daemon: network " + a[2] + " not found")
		}
		data, err := json.Marshal(n)
		return string(data), err
	case a[0] == "inspect" && d.containers[a[1]] != "":
		return d.containers[a[1]], nil
	case strings.HasPrefix(joined, "inspect ") && strings.HasSuffix(joined, "{{json .State}}"):
		data, err := json.Marshal(containerState{Running: !d.exited[a[1]], Status: map[bool]string{false: "running", true: "exited"}[d.exited[a[1]]]})
		return string(data), err
	case a[0] == "inspect" && strings.HasPrefix(a[1], "runnerhub-"):
		return "", errors.New("Error: No such object: " + a[1])
	case strings.HasPrefix(joined, "network create "):
		if d.networkAdd != nil {
			return "", d.networkAdd
		}
		n := dockerNetwork{Driver: "bridge", Labels: map[string]string{}, Options: map[string]string{}}
		for i, arg := range a {
			if arg == "--label" || arg == "--opt" {
				k, v, _ := strings.Cut(a[i+1], "=")
				map[string]map[string]string{"--label": n.Labels, "--opt": n.Options}[arg][k] = v
			}
		}
		d.networks[a[len(a)-1]] = n
	case a[0] == "stop":
		return "", d.stopErr[a[len(a)-1]]
	case d.rmErr != nil && strings.HasPrefix(joined, "rm "):
		return "", d.rmErr
	case strings.HasPrefix(joined, "network rm "):
		if d.networkRm != nil {
			return "", d.networkRm
		}
		delete(d.networks, a[2])
	case strings.HasPrefix(joined, "network ls "):
		if d.networkLs != nil {
			return "", d.networkLs
		}
		var out []string
		for name, n := range d.networks {
			if strings.Contains(joined, workerNetworkLabel) {
				if n.Labels[workerNetworkLabel] != "" {
					out = append(out, name+"|"+n.Labels["io.runnerhub.worker"])
				}
				continue
			}
			if n.Labels[egressLabel] != "" {
				out = append(out, name+"|"+n.Labels[egressAllowLabel]+"|"+n.Labels["io.runnerhub.worker"])
			}
		}
		return strings.Join(out, "\n"), nil
	case strings.Contains(joined, "role=egress-firewall"):
		return d.helperOut, d.helperErr
	case strings.HasSuffix(joined, " /etc/resolv.conf"):
		return "search lan\nnameserver 192.168.1.1\nnameserver fe80::1\nnameserver 127.0.0.53\n", nil
	case strings.Contains(joined, "--entrypoint /bin/bash"):
		return "1001:1001:123", nil
	case a[0] == "run" && a[1] == "-d", a[0] == "create":
		if strings.Contains(joined, "role=dind") {
			return strings.Repeat("d", 64), nil
		}
		return strings.Repeat("a", 64), nil
	}
	return "", nil
}

// index returns the position of the first call containing every part.
func (d *egressDocker) index(parts ...string) int {
	return slices.IndexFunc(d.calls, func(call []string) bool {
		joined := strings.Join(call, " ")
		return !slices.ContainsFunc(parts, func(part string) bool { return !strings.Contains(joined, part) })
	})
}

func newEgressTest(t *testing.T) (*Provider, *egressDocker) {
	t.Helper()
	d := &egressDocker{networks: map[string]dockerNetwork{"bridge": {Driver: "bridge", Options: map[string]string{"com.docker.network.driver.mtu": "1450"}}}}
	p, err := newWithRunner(Config{StateDir: t.TempDir(), HostID: "h", AllowedImages: []string{images.DefaultRunnerImage}, AllowPrivilegedWorkers: true}, d)
	if err != nil {
		t.Fatal(err)
	}
	return p, d
}

func egressSpec(isolation core.IsolationMode, policy string, allow ...string) provider.WorkerSpec {
	return provider.WorkerSpec{WorkerID: "w1", PoolID: "p", RunnerName: "r", JITConfig: "jit", Image: images.DefaultRunnerImage,
		Isolation: isolation, EgressPolicy: policy, EgressAllow: allow}
}

func TestEgressRules(t *testing.T) {
	allow, err := core.ParseEgressAllow([]string{"10.2.0.0/16", "10.3.0.0/24:443", "192.168.1.10:5000", "10.4.0.1"})
	if err != nil {
		t.Fatal(err)
	}
	want := `-A C -d 192.168.1.10/32 -p tcp -m tcp --dport 5000 -j RETURN
-A C -d 192.168.1.10/32 -p udp -m udp --dport 5000 -j RETURN
-A C -m addrtype --dst-type LOCAL -j DROP
-A C -d 10.2.0.0/16 -j RETURN
-A C -d 10.3.0.0/24 -p tcp -m tcp --dport 443 -j RETURN
-A C -d 10.3.0.0/24 -p udp -m udp --dport 443 -j RETURN
-A C -d 10.4.0.1/32 -j RETURN
-A C -d 0.0.0.0/8 -j DROP
-A C -d 10.0.0.0/8 -j DROP
-A C -d 100.64.0.0/10 -j DROP
-A C -d 127.0.0.0/8 -j DROP
-A C -d 169.254.0.0/16 -j DROP
-A C -d 172.16.0.0/12 -j DROP
-A C -d 192.0.0.0/24 -j DROP
-A C -d 192.168.0.0/16 -j DROP
-A C -d 198.18.0.0/15 -j DROP
-A C -d 224.0.0.0/4 -j DROP
-A C -d 240.0.0.0/4 -j DROP`
	if got := egressRules("C", allow); got != want {
		t.Fatalf("rules:\n%s\nwant:\n%s", got, want)
	}
}

func TestEgressNamesFitKernelLimitsAndAreScopedToTheAgent(t *testing.T) {
	p, _ := newEgressTest(t)
	other, err := newWithRunner(Config{StateDir: t.TempDir(), HostID: "other", AllowedImages: []string{"img"}}, &egressDocker{})
	if err != nil {
		t.Fatal(err)
	}
	a, b := p.egressNames("w1"), other.egressNames("w1")
	if len(a.bridge) > 15 || len(a.chain) > 28 {
		t.Fatalf("names too long: %+v", a)
	}
	if a.network == b.network || a.bridge == b.bridge || a.chain == b.chain || a == p.egressNames("w2") {
		t.Fatalf("names collide: %+v %+v", a, b)
	}
}

func TestEgressScriptParses(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("no sh")
	}
	if out, err := exec.Command(sh, "-n", "-c", egressScript).CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
}

func TestOpenWorkerIsUntouchedByEgress(t *testing.T) {
	for _, isolation := range []core.IsolationMode{core.IsolationContainerTrusted, core.IsolationContainerDinD} {
		p, d := newEgressTest(t)
		h, err := p.Create(t.Context(), egressSpec(isolation, ""))
		if err != nil {
			t.Fatal(err)
		}
		if err := p.Delete(t.Context(), h); err != nil {
			t.Fatal(err)
		}
		for _, call := range d.calls {
			joined := strings.Join(call, " ")
			if call[0] == "network" || strings.Contains(joined, "egress") || strings.Contains(joined, "--dns") || strings.Contains(joined, "--network runnerhub") {
				t.Errorf("%s: open worker ran %s", isolation, joined)
			}
		}
	}
}

func TestInternetOnlyTrustedWorkerLifecycle(t *testing.T) {
	p, d := newEgressTest(t)
	names := p.egressNames("w1")
	h, err := p.Create(t.Context(), egressSpec(core.IsolationContainerTrusted, core.EgressInternetOnly, "192.168.1.10:5000"))
	if err != nil {
		t.Fatal(err)
	}
	create := d.index("network create", "--ipv6=false", "bridge.name="+names.bridge, "driver.mtu=1450", names.network)
	rules := d.index("role=egress-firewall", "--network host", names.chain+" "+names.bridge, "-d 192.168.1.10/32 -p tcp")
	start := d.index("run -d", "--network "+names.network, "--dns-search . --dns 1.1.1.1 --dns 8.8.8.8")
	if create < 0 || rules < create || start < rules {
		t.Fatalf("create=%d rules=%d start=%d; the worker must start last: %v", create, rules, start, d.calls)
	}
	if strings.Contains(strings.Join(d.calls[rules], " "), "--privileged") {
		t.Fatal("the firewall helper must not be privileged")
	}

	d.calls = nil
	if err := p.Delete(t.Context(), h); err != nil {
		t.Fatal(err)
	}
	container, network, cleanup := d.index("rm -f -v "+h.ProviderID), d.index("network rm "+names.network), d.index("role=egress-firewall")
	if container < 0 || network < container || cleanup < network {
		t.Fatalf("container=%d network=%d rules=%d; rules must go last: %v", container, network, cleanup, d.calls)
	}
	if _, err := os.Stat(p.workerStateDir("w1")); !os.IsNotExist(err) {
		t.Fatalf("worker state left behind: %v", err)
	}
}

func TestInternetOnlyDinDSharesTheRestrictedNamespace(t *testing.T) {
	p, d := newEgressTest(t)
	h, err := p.Create(t.Context(), egressSpec(core.IsolationContainerDinD, core.EgressInternetOnly))
	if err != nil {
		t.Fatal(err)
	}
	rules := d.index("role=egress-firewall")
	runner := d.index("create", "role=runner", "--network "+p.egressNames("w1").network)
	sidecar := d.index("create", "role=dind", "--network container:"+h.ProviderID, "dockerd", "--dns-search=. --dns=1.1.1.1 --dns=8.8.8.8")
	if rules < 0 || runner < rules || sidecar < runner {
		t.Fatalf("rules=%d runner=%d sidecar=%d: %v", rules, runner, sidecar, d.calls)
	}
	if err := p.Delete(t.Context(), h); err != nil {
		t.Fatal(err)
	}
	if len(d.networks) != 1 {
		t.Fatalf("network left behind: %v", d.networks)
	}
}

func TestInternetOnlyCreateFailsClosed(t *testing.T) {
	for _, isolation := range []core.IsolationMode{core.IsolationContainerTrusted, core.IsolationContainerDinD} {
		for name, setup := range map[string]func(*Provider, *egressDocker){
			"rules rejected": func(_ *Provider, d *egressDocker) {
				d.helperErr = errors.New("exit status 1: runnerhub-egress-failure=iptables_rules_rejected")
			},
			"foreign network with the same name": func(p *Provider, d *egressDocker) {
				d.networks[p.egressNames("w1").network] = dockerNetwork{Driver: "bridge"}
			},
			"no pinned helper image": func(p *Provider, _ *egressDocker) {
				p.cfg.AllowedImages, p.cfg.DinDImage = []string{"img"}, "dind"
			},
		} {
			t.Run(string(isolation)+"/"+name, func(t *testing.T) {
				p, d := newEgressTest(t)
				p.egress.set(true, "")
				setup(p, d)
				if _, err := p.Create(t.Context(), egressSpec(isolation, core.EgressInternetOnly)); err == nil {
					t.Fatal("worker created without enforcement")
				}
				for _, call := range d.calls {
					if call[0] == "create" || call[0] == "start" || call[0] == "run" && call[1] == "-d" {
						t.Fatalf("started a worker container: %v", call)
					}
				}
				if _, ok := d.networks[p.egressNames("w1").network]; ok != strings.HasPrefix(name, "foreign") {
					t.Fatalf("networks=%v", d.networks)
				}
				if _, err := os.Stat(p.workerStateDir("w1")); !os.IsNotExist(err) {
					t.Fatalf("worker state left behind: %v", err)
				}
			})
		}
	}
}

func TestFailedEnforcementStopsAdvertisingTheHost(t *testing.T) {
	p, d := newEgressTest(t)
	p.checkEgress(t.Context())
	if ok, reason := p.egress.result(); !ok {
		t.Fatal(reason)
	}
	d.helperErr = errors.New("runnerhub-egress-failure=iptables_rules_rejected")
	if _, err := p.Create(t.Context(), egressSpec(core.IsolationContainerTrusted, core.EgressInternetOnly)); err == nil {
		t.Fatal("create succeeded")
	}
	if ok, reason := p.egress.result(); ok || reason != "iptables_rules_rejected" {
		t.Fatalf("supported=%t reason=%q", ok, reason)
	}
}

func TestEgressCleanupIsRetried(t *testing.T) {
	p, d := newEgressTest(t)
	h, err := p.Create(t.Context(), egressSpec(core.IsolationContainerTrusted, core.EgressInternetOnly))
	if err != nil {
		t.Fatal(err)
	}
	d.networkRm, d.calls = errors.New("network has active endpoints"), nil
	if err := p.Delete(t.Context(), h); err == nil {
		t.Fatal("delete hid a leftover network")
	}
	if d.index("role=egress-firewall") >= 0 {
		t.Fatal("removed the rules of a network still in use")
	}
	d.networkRm = nil
	if err := p.Delete(t.Context(), h); err != nil || len(d.networks) != 1 {
		t.Fatalf("err=%v networks=%v", err, d.networks)
	}
}

// The check pulls an image and changes the firewall, so it runs only for a pool
// or worker that needs it.
func TestEgressCheckRunsOnlyWhenNeeded(t *testing.T) {
	p, d := newEgressTest(t)
	now := time.Unix(100000, 0)
	p.egress.now = func() time.Time { return now }
	claim := func(step string, want bool) {
		t.Helper()
		if got := p.claimEgressCheck(); got != want {
			t.Fatalf("%s: check due=%t, want %t", step, got, want)
		}
		if want {
			p.checkEgress(t.Context())
			p.egress.checking = false
		}
	}
	claim("no restricted pool or worker", false)
	if got := p.egressCapability(); got.supported || got.reason != core.EgressNotChecked || len(d.calls) != 0 {
		t.Fatalf("status=%+v calls=%v", got, d.calls)
	}

	p.egress.requestedAt = now
	claim("requested", true)
	if ok, reason := p.egress.result(); !ok {
		t.Fatal(reason)
	}
	now = now.Add(2 * time.Minute)
	p.egress.requestedAt = now
	claim("still requested", false)
	now = now.Add(egressCheckInterval)
	p.egress.requestedAt = now
	claim("result due for renewal", true)
	now = now.Add(egressResultLifetime + time.Second)
	claim("no longer requested", false)
	if ok, reason := p.egress.result(); ok || reason != core.EgressNotChecked {
		t.Fatalf("an old result still counts: supported=%t reason=%q", ok, reason)
	}

	// Leftover rules are removed even when nothing needs the profile anymore.
	h, err := p.Create(t.Context(), egressSpec(core.IsolationContainerTrusted, core.EgressInternetOnly))
	if err != nil {
		t.Fatal(err)
	}
	d.helperErr = errors.New("exit status 1")
	if err := p.Delete(t.Context(), h); err != nil {
		t.Fatal(err)
	}
	d.helperErr = nil
	claim("cleanup retry", true)
	now = now.Add(egressReapplyInterval)
	claim("cleaned up", false)
}

func TestEgressCheckReappliesRunningWorkers(t *testing.T) {
	p, d := newEgressTest(t)
	now := time.Unix(100000, 0)
	p.egress.now = func() time.Time { return now }
	if _, err := p.Create(t.Context(), egressSpec(core.IsolationContainerTrusted, core.EgressInternetOnly)); err != nil {
		t.Fatal(err)
	}
	// A network whose worker state is gone is removed on the way.
	orphan := p.egressNames("gone")
	d.networks[orphan.network] = dockerNetwork{Driver: "bridge", Labels: map[string]string{egressLabel: p.egressOwner(), "io.runnerhub.worker": "gone"}}
	d.calls = nil
	// No request is needed: an agent restart must not leave a worker open.
	if !p.claimEgressCheck() {
		t.Fatal("a running worker's rules are not checked")
	}
	if p.claimEgressCheck() {
		t.Fatal("two checks at once")
	}
	p.checkEgress(t.Context())
	p.egress.checking = false
	if d.index("role=egress-firewall", p.egressNames("w1").chain) < 0 {
		t.Fatalf("running worker's rules were not re-applied: %v", d.calls)
	}
	if _, ok := d.networks[orphan.network]; ok || len(d.networks) != 2 {
		t.Fatalf("networks=%v", d.networks)
	}
}

type stuckHelperDocker struct{ started, release chan struct{} }

func (d stuckHelperDocker) Run(_ context.Context, _ string, a ...string) (string, error) {
	if a[0] == "run" {
		close(d.started)
		<-d.release
	}
	return "", nil
}

// Enrollment and heartbeats wait for Capabilities. A helper image that takes
// minutes to pull must not hold them up.
func TestCapabilitiesDoNotWaitForEgressCheck(t *testing.T) {
	d := stuckHelperDocker{started: make(chan struct{}), release: make(chan struct{})}
	p, err := newWithRunner(Config{StateDir: t.TempDir(), HostID: "h", AllowedImages: []string{images.DefaultRunnerImage}}, d)
	if err != nil {
		t.Fatal(err)
	}
	p.RequestEgressCheck()
	<-d.started
	capabilities := make(chan provider.Capabilities)
	go func() {
		c, err := p.Capabilities(context.Background())
		if err != nil {
			t.Error(err)
		}
		capabilities <- c
	}()
	select {
	case c := <-capabilities:
		if c.Features[egressFeature] || c.Labels[core.EgressUnavailableReasonTag] != core.EgressNotChecked {
			t.Fatalf("features=%v labels=%v", c.Features, c.Labels)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Capabilities waited for the egress check")
	}
	close(d.release)
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(time.Millisecond) {
		if ok, _ := p.egress.result(); ok {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("the background result was never published")
		}
	}
}

func TestEgressPolicyGate(t *testing.T) {
	p, _ := newEgressTest(t)
	for name, spec := range map[string]provider.WorkerSpec{
		"reserved":               egressSpec(core.IsolationContainerTrusted, "untrusted-ci"),
		"unknown":                egressSpec(core.IsolationContainerTrusted, "lan-only"),
		"allow without a policy": egressSpec(core.IsolationContainerTrusted, "", "10.0.0.1"),
		"invalid allow":          egressSpec(core.IsolationContainerTrusted, core.EgressInternetOnly, "0.0.0.0/0"),
	} {
		if _, err := p.Create(t.Context(), spec); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	untrusted := egressSpec(core.IsolationContainerTrusted, core.EgressInternetOnly)
	untrusted.TrustClass = core.TrustUntrusted
	if _, err := p.Create(t.Context(), untrusted); !errors.Is(err, core.ErrUntrustedIsolation) {
		t.Errorf("internet-only opened the untrusted gate: %v", err)
	}
	for _, server := range []string{"dns.lan", "127.0.0.53", "169.254.169.253", "0.0.0.0", "224.0.0.251", "255.255.255.255", "::1"} {
		if _, err := newWithRunner(Config{EgressDNS: []string{server}}, &egressDocker{}); err == nil {
			t.Errorf("accepted DNS server %s", server)
		}
	}
}
