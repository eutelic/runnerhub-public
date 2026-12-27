package docker

import (
	"bytes"
	"errors"
	"log"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/agent"
	"github.com/eutelic/runnerhub/internal/agenthub"
	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/provider"
	"github.com/eutelic/runnerhub/internal/scheduler"
	"github.com/eutelic/runnerhub/internal/store"
)

func newIsolatedTest(t *testing.T) (*Provider, *egressDocker) {
	t.Helper()
	p, d := newEgressTest(t)
	p.cfg.IsolateWorkers = true
	return p, d
}

func TestIsolatedWorkerLifecycle(t *testing.T) {
	for _, isolation := range []core.IsolationMode{core.IsolationContainerTrusted, core.IsolationContainerDinD} {
		t.Run(string(isolation), func(t *testing.T) {
			p, d := newIsolatedTest(t)
			name := p.workerNetworkName("w1")
			h, err := p.Create(t.Context(), egressSpec(isolation, ""))
			if err != nil {
				t.Fatal(err)
			}
			create := d.index("network create", "--ipv6=false", "io.runnerhub.worker=w1", "driver.mtu=1450", name)
			runner := d.index("role=runner", "--network "+name)
			if create < 0 || runner < create {
				t.Fatalf("network=%d runner=%d: %v", create, runner, d.calls)
			}
			// The runner keeps Docker's resolver; only the inner daemon needs the
			// addresses that a container on the default bridge would get.
			if strings.Contains(strings.Join(d.calls[runner], " "), "--dns") {
				t.Fatalf("runner DNS changed: %v", d.calls[runner])
			}
			if isolation == core.IsolationContainerDinD {
				sidecar := d.calls[d.index("role=dind", "--network container:"+h.ProviderID, "dockerd")]
				var dns []string
				for _, arg := range sidecar {
					if strings.HasPrefix(arg, "--dns") {
						dns = append(dns, arg)
					}
				}
				if !slices.Equal(dns, []string{"--dns=192.168.1.1"}) {
					t.Fatalf("inner daemon DNS: %v", dns)
				}
			}
			if i := d.index("role=egress-firewall"); i >= 0 {
				t.Fatalf("an open worker changed the firewall: %v", d.calls[i])
			}

			p.cfg.IsolateWorkers = false // Turning it off must not strand the network.
			d.calls = nil
			if err := p.Delete(t.Context(), h); err != nil {
				t.Fatal(err)
			}
			if container, network := d.index("rm -f -v "+h.ProviderID), d.index("network rm "+name); container < 0 || network < container {
				t.Fatalf("container=%d network=%d: %v", container, network, d.calls)
			}
			if _, err := os.Stat(p.workerStateDir("w1")); !os.IsNotExist(err) || len(d.networks) != 1 {
				t.Fatalf("left behind: state=%v networks=%v", err, d.networks)
			}
		})
	}
}

func TestIsolatedWorkerNeverFallsBackToTheSharedBridge(t *testing.T) {
	foreign := func(d *egressDocker, name string) { d.networks[name] = dockerNetwork{Driver: "bridge"} }
	exhausted := func(d *egressDocker, _ string) {
		d.networkAdd = errors.New("all predefined address pools have been fully subnetted")
	}
	for _, isolation := range []core.IsolationMode{core.IsolationContainerTrusted, core.IsolationContainerDinD} {
		for want, breakIt := range map[string]func(*egressDocker, string){"default-address-pools": exhausted, "belongs to something else": foreign} {
			p, d := newIsolatedTest(t)
			breakIt(d, p.workerNetworkName("w1"))
			networks := len(d.networks)
			if _, err := p.Create(t.Context(), egressSpec(isolation, "")); err == nil || !strings.Contains(err.Error(), want) {
				t.Fatalf("%s: err=%v, want %q", isolation, err, want)
			}
			if i := d.index("role=runner", "--pull"); i >= 0 {
				t.Fatalf("%s: a runner started anyway: %v", isolation, d.calls[i])
			}
			if len(d.networks) != networks {
				t.Fatalf("%s: networks changed: %v", isolation, d.networks)
			}
			if _, err := os.Stat(p.workerStateDir("w1")); !os.IsNotExist(err) {
				t.Fatalf("%s: worker state left behind: %v", isolation, err)
			}
		}
	}
}

func TestIsolatedWorkerNetworkRemovalIsRetried(t *testing.T) {
	p, d := newIsolatedTest(t)
	h, err := p.Create(t.Context(), egressSpec(core.IsolationContainerTrusted, ""))
	if err != nil {
		t.Fatal(err)
	}
	d.networkRm = errors.New("daemon busy")
	if err := p.Delete(t.Context(), h); err == nil {
		t.Fatal("delete reported success while the network remains")
	}
	d.networkRm = nil
	if err := p.Delete(t.Context(), h); err != nil || len(d.networks) != 1 {
		t.Fatalf("retry: err=%v networks=%v", err, d.networks)
	}
}

func TestSweepRemovesOnlyNetworksWithoutAWorker(t *testing.T) {
	p, d := newIsolatedTest(t)
	if _, err := p.Create(t.Context(), egressSpec(core.IsolationContainerTrusted, "")); err != nil {
		t.Fatal(err)
	}
	labels := func(worker string) map[string]string {
		return map[string]string{workerNetworkLabel: p.egressOwner(), "io.runnerhub.worker": worker}
	}
	late, renamed := p.workerNetworkName("late"), "someone-elses"
	d.networks[late] = dockerNetwork{Driver: "bridge", Labels: labels("late")}
	d.networks[renamed] = dockerNetwork{Driver: "bridge", Labels: labels("other")}
	p.cfg.IsolateWorkers = false // An older agent, or one with the setting off, may have left it.
	p.sweepWorkerNetworks(t.Context())
	if _, ok := d.networks[late]; ok {
		t.Fatal("the network of a removed worker is still there")
	}
	if _, ok := d.networks[p.workerNetworkName("w1")]; !ok {
		t.Fatal("removed the network of a live worker")
	}
	if _, ok := d.networks[renamed]; !ok {
		t.Fatal("removed a network whose name RunnerHub did not choose")
	}
	d.calls = nil
	p.sweepWorkerNetworks(t.Context())
	if len(d.calls) != 0 {
		t.Fatalf("swept again at once: %v", d.calls)
	}
}

func TestInternetOnlyWorkerIsUnchangedByIsolation(t *testing.T) {
	p, d := newIsolatedTest(t)
	if _, err := p.Create(t.Context(), egressSpec(core.IsolationContainerDinD, core.EgressInternetOnly)); err != nil {
		t.Fatal(err)
	}
	if d.index("role=runner", "--network "+p.egressNames("w1").network) < 0 || d.index("dockerd", "--dns-search=. --dns=1.1.1.1 --dns=8.8.8.8") < 0 ||
		d.index("network create", workerNetworkLabel) >= 0 {
		t.Fatalf("calls: %v", d.calls)
	}
}

// waitForProbe waits for the background probe that networksExhausted started.
func waitForProbe(t *testing.T, p *Provider) {
	t.Helper()
	for range 500 {
		p.egress.mu.Lock()
		probing := p.egress.probingNetwork
		p.egress.mu.Unlock()
		if !probing {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("the network probe did not end")
}

func (d *egressDocker) setNetworkAdd(err error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.networkAdd = err
}

// Jobs go to another host while Docker has no network for the next worker, and
// the host comes back by itself.
func TestHostWithoutFreeNetworksIsAvoidedUntilOneIsFree(t *testing.T) {
	db, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	hub, err := agenthub.New(db, "0123456789abcdef", "0123456789abcdef0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	p, d := newIsolatedTest(t)
	now := time.Unix(100000, 0)
	p.egress.now = func() time.Time { return now }
	d.networks["someone-elses"] = dockerNetwork{Driver: "bridge"}
	report := func() provider.Capabilities {
		t.Helper()
		caps, err := p.Capabilities(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		caps.Capacity = core.Resources{CPUMillis: 8000, MemoryBytes: 16 << 30, DiskBytes: 100 << 30}
		waitForProbe(t, p)
		return caps
	}
	enroll := func(name string, caps provider.Capabilities) string {
		t.Helper()
		host, err := hub.Enroll(t.Context(), "0123456789abcdef", agent.EnrollRequest{Name: name, Provider: "docker", Capabilities: caps})
		if err != nil {
			t.Fatal(err)
		}
		return host.HostID
	}
	isolated, other := enroll("isolated", report()), enroll("other", report())
	if _, err := db.UpdateHost(t.Context(), isolated, func(h *core.Host) error { h.Priority = 10; return nil }); err != nil {
		t.Fatal(err)
	}
	pool := core.RunnerPool{ID: "p", Name: "p", Scope: core.GitHubScope{Kind: core.ScopeRepository, Owner: "acme", Repository: "app"}, RunnerGroupID: 1,
		Isolation: core.IsolationContainerTrusted, MaxConcurrency: 4, Resources: core.Resources{CPUMillis: 1000, MemoryBytes: 1 << 30}}
	placed := func(step, want string) {
		t.Helper()
		if err := hub.Heartbeat(t.Context(), agent.Heartbeat{HostID: isolated, Capabilities: report()}); err != nil {
			t.Fatal(err)
		}
		got, err := scheduler.Scheduler{Store: db}.SelectHost(t.Context(), pool)
		if err != nil || got.Host.ID != want {
			t.Fatalf("%s: placed on %s, want %s (isolated=%s other=%s) err=%v", step, got.Host.ID, want, isolated, other, err)
		}
	}
	probes := func() (n int) {
		for _, call := range d.calls {
			if joined := strings.Join(call, " "); strings.HasPrefix(joined, "network create ") && strings.Contains(joined, networkProbeWorker) {
				n++
			}
		}
		return n
	}
	fail := func() {
		t.Helper()
		if _, err := p.Create(t.Context(), egressSpec(core.IsolationContainerTrusted, "")); err == nil {
			t.Fatal("create succeeded")
		}
	}
	placed("free networks", isolated)
	if probes() != 0 {
		t.Fatalf("probed a healthy host: %v", d.calls)
	}

	d.setNetworkAdd(errors.New("all predefined address pools have been fully subnetted"))
	fail()
	placed("full", other)
	placed("still full", other)
	if probes() != 1 {
		t.Fatalf("%d probes within %s", probes(), networkProbeInterval)
	}
	now = now.Add(networkProbeInterval)
	placed("still full after a probe", other)

	d.setNetworkAdd(nil)
	now = now.Add(networkProbeMaxInterval)
	report() // This heartbeat starts the probe and the next one carries its result.
	placed("a network is free again", isolated)

	// One failure while a network is free costs one probe, not a waiting time.
	now = now.Add(time.Second)
	p.egress.setExhausted(true)
	report()
	placed("a single failure", isolated)

	if _, ok := d.networks["someone-elses"]; !ok || len(d.networks) != 2 {
		t.Fatalf("networks: %v", d.networks)
	}
}

func TestFullHostKeepsJobsThatNeedNoNetwork(t *testing.T) {
	p, d := newEgressTest(t) // Workers are not isolated from each other.
	p.checkEgress(t.Context())
	d.setNetworkAdd(errors.New("all predefined address pools have been fully subnetted"))
	if _, err := p.Create(t.Context(), egressSpec(core.IsolationContainerTrusted, core.EgressInternetOnly)); err == nil {
		t.Fatal("create succeeded")
	}
	caps, err := p.Capabilities(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	waitForProbe(t, p)
	if caps.Labels[core.EgressUnavailableReasonTag] != egressPoolsExhausted || caps.Features[egressFeature] {
		t.Fatalf("restricted pools are still placed here: %v", caps.Labels)
	}
	if reason := caps.Labels[core.WorkerNetworkUnavailableTag]; reason != "" {
		t.Fatalf("open workers need no network, yet: %q", reason)
	}
}

// A name that other software uses would otherwise look like a full host forever.
func TestNetworkProbeReportsWhyItFails(t *testing.T) {
	for _, tc := range []struct {
		name, err, reason, logged string
		foreign                   bool
	}{
		{"full", "all predefined address pools have been fully subnetted", egressPoolsExhausted, "fully subnetted", false},
		{"another error", "daemon is shutting down", egressPoolsExhausted, "daemon is shutting down", false},
		{"name taken", "network already exists", egressProbeNameTaken, "belongs to something else", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, d := newIsolatedTest(t)
			p.egress.setExhausted(true)
			d.setNetworkAdd(errors.New(tc.err))
			if tc.foreign {
				d.networks[p.workerNetworkName(networkProbeWorker)] = dockerNetwork{Driver: "bridge"}
			}
			var logged bytes.Buffer
			log.SetOutput(&logged)
			defer log.SetOutput(os.Stderr)
			if p.egress.claimNetworkProbe() {
				p.probeNetwork(t.Context())
			}
			caps, err := p.Capabilities(t.Context())
			if err != nil || caps.Labels[core.WorkerNetworkUnavailableTag] != tc.reason || !strings.Contains(logged.String(), tc.logged) {
				t.Fatalf("reason=%q err=%v log=%s", caps.Labels[core.WorkerNetworkUnavailableTag], err, &logged)
			}
		})
	}
}

func TestFullHostIsProbedLessOften(t *testing.T) {
	p, d := newIsolatedTest(t)
	now := time.Unix(1000, 0)
	p.egress.now = func() time.Time { return now }
	p.egress.setExhausted(true)
	d.setNetworkAdd(errors.New("all predefined address pools have been fully subnetted"))
	wait := func() time.Duration {
		t.Helper()
		if !p.egress.claimNetworkProbe() {
			t.Fatal("not probed")
		}
		p.probeNetwork(t.Context())
		for start := now; ; now = now.Add(time.Second) {
			if p.egress.claimNetworkProbe() {
				p.egress.probingNetwork, p.egress.networkProbed = false, time.Time{}
				return now.Sub(start)
			}
			if now.Sub(start) > time.Hour {
				t.Fatal("never probed again")
			}
		}
	}
	for i, want := range []time.Duration{30 * time.Second, time.Minute, 2 * time.Minute, 4 * time.Minute, 4 * time.Minute} {
		if got := wait(); got != want {
			t.Fatalf("pause %d is %s, want %s", i, got, want)
		}
	}
	// A host that recovered starts again with the short pause.
	d.setNetworkAdd(nil)
	p.egress.claimNetworkProbe()
	p.probeNetwork(t.Context())
	p.egress.setExhausted(true)
	d.setNetworkAdd(errors.New("all predefined address pools have been fully subnetted"))
	p.egress.networkProbed = time.Time{}
	if got := wait(); got != networkProbeInterval {
		t.Fatalf("pause after a recovery is %s", got)
	}
}

func TestNetworkProbeResult(t *testing.T) {
	for _, tc := range []struct {
		name   string
		during func(*Provider, *egressDocker)
		full   bool
		left   int
		swept  int
	}{
		{"works", func(*Provider, *egressDocker) {}, false, 1, 1},
		// A worker may take the last network while the probe still runs.
		{"another worker failed meanwhile", func(p *Provider, _ *egressDocker) {
			p.egress.now = func() time.Time { return time.Unix(2, 0) }
			p.egress.setExhausted(true)
		}, true, 1, 1},
		{"cannot be removed", func(_ *Provider, d *egressDocker) { d.networkRm = errors.New("daemon busy") }, true, 2, 1},
		{"name used by other software", func(p *Provider, d *egressDocker) {
			d.networks[p.workerNetworkName(networkProbeWorker)] = dockerNetwork{Driver: "bridge"}
			d.setNetworkAdd(errors.New("network already exists"))
		}, true, 2, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, d := newIsolatedTest(t)
			p.egress.now = func() time.Time { return time.Unix(1, 0) }
			p.egress.setExhausted(true)
			if !p.egress.claimNetworkProbe() || p.egress.claimNetworkProbe() {
				t.Fatal("want exactly one probe at a time")
			}
			tc.during(p, d)
			p.probeNetwork(t.Context())
			if (p.egress.exhausted() != "") != tc.full || len(d.networks) != tc.left {
				t.Fatalf("full=%q networks=%v", p.egress.exhausted(), d.networks)
			}
			// The sweep removes what an interrupted probe left behind, and only that.
			d.networkRm = nil
			p.sweepWorkerNetworks(t.Context())
			if len(d.networks) != tc.swept {
				t.Fatalf("left behind: %v", d.networks)
			}
		})
	}
}
