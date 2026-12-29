package docker

import (
	"bytes"
	"context"
	"errors"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/provider"
)

func restrictedWorker(t *testing.T, p *Provider, id string, allow ...string) provider.WorkerHandle {
	t.Helper()
	spec := egressSpec(core.IsolationContainerTrusted, core.EgressInternetOnly, allow...)
	spec.WorkerID = id
	h, err := p.Create(t.Context(), spec)
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func corruptRecord(t *testing.T, p *Provider, id string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(p.workerStateDir(id), egressMarker), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
}

// A restart during a restricted DinD create leaves a startup record. Recovering
// it on a heartbeat must not wait for a check that holds the firewall.
func TestHeartbeatSkipsEgressCleanupWhileFirewallIsBusy(t *testing.T) {
	p, d := newEgressTest(t)
	p.egress.checking = true // No background check in this test.
	dir, err := p.openDinDStartup(t.Context(), true)
	if err != nil {
		t.Fatal(err)
	}
	startup := &dindStartup{Worker: "w1", Token: strings.Repeat("a", 32), dir: dir.Name()}
	if err := startup.publish(); err != nil {
		t.Fatal(err)
	}
	_ = dir.Close()
	record := egressWorker{Worker: "w1"}
	state := p.workerStateDir("w1")
	if err := errors.Join(os.MkdirAll(state, 0o700), writeEgressMarker(state, record)); err != nil {
		t.Fatal(err)
	}
	if err := p.ensureEgressNetwork(t.Context(), p.egressNames("w1"), record); err != nil {
		t.Fatal(err)
	}

	if err := p.egress.firewall.lock(t.Context()); err != nil {
		t.Fatal(err)
	}
	started := time.Now()
	if _, err := p.Capabilities(t.Context()); err != nil {
		t.Fatal(err)
	}
	if waited := time.Since(started); waited > 5*time.Second {
		t.Fatalf("heartbeat waited %s for the firewall", waited)
	}
	if err := p.recoverDinDStartups(t.Context()); err != nil {
		t.Fatalf("a busy firewall is reported as a failure: %v", err)
	}
	journal := filepath.Join(startup.dir, startup.filename())
	if _, err := os.Stat(journal); err != nil || !hasEgressMarker(state) || len(d.networks) != 2 {
		t.Fatalf("cleanup was dropped: journal=%v networks=%v", err, d.networks)
	}

	p.egress.firewall.unlock()
	if _, err := p.Capabilities(t.Context()); err != nil {
		t.Fatal(err)
	}
	_, journalErr := os.Stat(journal)
	_, stateErr := os.Stat(state)
	if !os.IsNotExist(journalErr) || !os.IsNotExist(stateErr) || len(d.networks) != 1 {
		t.Fatalf("not cleaned up: journal=%v state=%v networks=%v", journalErr, stateErr, d.networks)
	}
	if d.index("role=egress-firewall") >= 0 || p.egress.leftoverSince.IsZero() {
		t.Fatal("the heartbeat must leave the rules to a background check")
	}
}

func TestEgressLockRespectsDeadlines(t *testing.T) {
	for _, isolation := range []core.IsolationMode{core.IsolationContainerTrusted, core.IsolationContainerDinD} {
		p, d := newEgressTest(t)
		h, err := p.Create(t.Context(), egressSpec(isolation, core.EgressInternetOnly))
		if err != nil {
			t.Fatal(err)
		}
		if err := p.egress.firewall.lock(t.Context()); err != nil {
			t.Fatal(err)
		}
		d.calls = nil
		expired := func() context.Context {
			ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
			t.Cleanup(cancel)
			return ctx
		}
		other := egressSpec(isolation, core.EgressInternetOnly)
		other.WorkerID = "w2"
		if _, err := p.Create(expired(), other); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("%s create: %v", isolation, err)
		}
		if _, err := os.Stat(p.workerStateDir("w2")); d.index("network create") >= 0 || !os.IsNotExist(err) {
			t.Fatalf("%s create left something behind: %v %v", isolation, err, d.calls)
		}
		if err := p.Delete(expired(), h); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("%s delete: %v", isolation, err)
		}
		if len(d.networks) != 2 || !hasEgressMarker(p.workerStateDir("w1")) {
			t.Fatalf("%s: the delete cannot be retried", isolation)
		}
		p.egress.firewall.unlock()
		if err := p.Delete(t.Context(), h); err != nil || len(d.networks) != 1 {
			t.Fatalf("%s: err=%v networks=%v", isolation, err, d.networks)
		}
	}
	// The controller keeps renewing a command's lease, so there is a limit too.
	synctest.Test(t, func(t *testing.T) {
		l := make(egressLock, 1)
		if err := l.lock(t.Context()); err != nil {
			t.Fatal(err)
		}
		started := time.Now()
		if err := l.lock(t.Context()); !errors.Is(err, errEgressBusy) || time.Since(started) != egressLockTimeout {
			t.Fatalf("err=%v after %s", err, time.Since(started))
		}
	})
}

func TestFailedRestoresStopWorkers(t *testing.T) {
	p, d := newEgressTest(t)
	now := time.Unix(100000, 0)
	p.egress.now = func() time.Time { return now }
	h, err := p.Create(t.Context(), egressSpec(core.IsolationContainerDinD, core.EgressInternetOnly))
	if err != nil {
		t.Fatal(err)
	}
	openSpec := egressSpec(core.IsolationContainerTrusted, "")
	openSpec.WorkerID = "open"
	if _, err := p.Create(t.Context(), openSpec); err != nil {
		t.Fatal(err)
	}
	// The fake gives every runner the same ID.
	if err := os.WriteFile(filepath.Join(p.workerStateDir("open"), "provider-id"), []byte(strings.Repeat("e", 64)), 0o600); err != nil {
		t.Fatal(err)
	}
	runner, sidecar := strings.Repeat("a", 64), strings.Repeat("d", 64)
	d.containers = map[string]string{
		"runnerhub-w1": runner + "|runner|w1", "runnerhub-w1-dind": sidecar + "|dind|w1",
		"runnerhub-open": strings.Repeat("e", 64) + "|runner|open",
	}
	check := func(wantReason, wantIsolation string) {
		t.Helper()
		now = now.Add(egressReapplyInterval)
		d.calls = nil
		if !p.claimEgressCheck() {
			t.Fatal("no check is due")
		}
		p.checkEgress(t.Context())
		p.egress.checking = false
		if ok, reason := p.egress.result(); ok != (wantReason == "") || reason != wantReason || p.egress.isolationState() != wantIsolation {
			t.Fatalf("supported=%t reason=%q isolation=%q", ok, reason, p.egress.isolationState())
		}
	}
	const rejected = "iptables_rules_rejected"
	broken := errors.New("exit status 1: runnerhub-egress-failure=" + rejected)

	// A success in between starts the count over.
	d.helperErr = broken
	for range egressRestoreAttempts - 1 {
		check(rejected, core.EgressIsolationUnprotected)
	}
	p.egress.checking = true
	if c, err := p.Capabilities(t.Context()); err != nil || c.Features[egressFeature] || c.Labels[core.EgressIsolationTag] != core.EgressIsolationUnprotected {
		t.Fatalf("features=%v labels=%v err=%v", c.Features, c.Labels, err)
	}
	p.egress.checking = false
	d.helperErr = nil
	check("", "")
	d.helperErr = broken
	for range egressRestoreAttempts - 1 {
		check(rejected, core.EgressIsolationUnprotected)
		if d.index("stop") >= 0 {
			t.Fatal("stopped a worker too early")
		}
	}
	check(rejected, core.EgressIsolationStopped)
	stopSidecar, stopRunner := d.index("stop -t 10 "+sidecar), d.index("stop -t 10 "+runner)
	if stopSidecar < 0 || stopRunner < stopSidecar {
		t.Fatalf("sidecar=%d runner=%d: %v", stopSidecar, stopRunner, d.calls)
	}
	if d.index("stop", strings.Repeat("e", 64)) >= 0 {
		t.Fatal("stopped an open worker")
	}
	state, err := p.Inspect(t.Context(), h)
	if err != nil || state.State != core.WorkerFailed || !strings.Contains(state.SafeDetail, "network isolation lost") {
		t.Fatalf("state=%+v err=%v", state, err)
	}

	// The incident lasts until the host works again, not until its workers go.
	if err := p.Delete(t.Context(), h); err != nil {
		t.Fatal(err)
	}
	check(rejected, core.EgressIsolationStopped)
	d.helperErr = nil
	check("", "")
}

func TestStopOfUnprotectedWorkerIsRetried(t *testing.T) {
	p, d := newEgressTest(t)
	restrictedWorker(t, p, "w1")
	// A container of the same name that belongs to something else stays.
	d.containers = map[string]string{"runnerhub-w1": strings.Repeat("b", 64) + "|runner|someone-else", "runnerhub-w1-dind": "garbage"}
	d.helperErr = errors.New("exit status 1")
	for range egressRestoreAttempts {
		p.checkEgress(t.Context())
	}
	if got := p.egress.isolationState(); got != core.EgressIsolationUnprotected || d.index("stop") >= 0 {
		t.Fatalf("isolation=%q calls=%v", got, d.calls)
	}
	// Once Docker confirms that nothing runs, no worker is unprotected, and none
	// was stopped.
	d.containers = nil
	p.checkEgress(t.Context())
	if got := p.egress.isolationState(); got != "" {
		t.Fatalf("isolation=%q", got)
	}
}

// One container that is already gone must not hide another that did not stop.
func TestFailedStopIsNotHiddenByAMissingContainer(t *testing.T) {
	p, d := newEgressTest(t)
	d.containers, d.stopErr = map[string]string{}, map[string]error{}
	ids := map[string]string{"w1": strings.Repeat("1", 64), "w2": strings.Repeat("2", 64), "w3": strings.Repeat("3", 64)}
	for worker, id := range ids {
		restrictedWorker(t, p, worker)
		d.containers["runnerhub-"+worker] = id + "|runner|" + worker
	}
	d.stopErr[ids["w1"]] = errors.New("exit status 1: Error response from daemon: No such container: " + ids["w1"])
	d.stopErr[ids["w2"]] = errors.New("exit status 1: Error response from daemon: cannot stop container: " + ids["w2"] + ": permission denied")
	d.helperErr = errors.New("exit status 1")
	for range egressRestoreAttempts {
		p.checkEgress(t.Context())
	}
	if got := p.egress.isolationState(); got != core.EgressIsolationUnprotected {
		t.Fatalf("isolation=%q although a worker still runs", got)
	}
	for _, id := range ids {
		if d.index("stop -t 10 "+id) < 0 {
			t.Fatalf("%s was not stopped: %v", id, d.calls)
		}
	}
	// The stop of the others is not forgotten when the last one ends by itself.
	d.containers, d.stopErr = nil, nil
	p.checkEgress(t.Context())
	if got := p.egress.isolationState(); got != core.EgressIsolationStopped {
		t.Fatalf("isolation=%q", got)
	}
}

// hangingDocker lets calls with the given prefix run until their context ends.
type hangingDocker struct {
	*egressDocker
	prefix string
}

func (d *hangingDocker) Run(ctx context.Context, name string, a ...string) (string, error) {
	if d.prefix != "" && strings.HasPrefix(strings.Join(a, " "), d.prefix) {
		<-ctx.Done()
		return "", ctx.Err()
	}
	return d.egressDocker.Run(ctx, name, a...)
}

// The controller renews a command's lease for as long as it runs, so a stalled
// Docker call must give up the firewall by itself.
func TestStalledNetworkCallsReleaseTheFirewall(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p, fake := newEgressTest(t)
		d := &hangingDocker{egressDocker: fake}
		p.run = d
		h := restrictedWorker(t, p, "w1")
		bounded := func(what string, call func() error) {
			t.Helper()
			started := time.Now()
			err := call()
			if took := time.Since(started); took > 2*time.Minute {
				t.Fatalf("%s took %s", what, took)
			}
			if err == nil {
				t.Fatalf("%s succeeded", what)
			}
			if !p.egress.firewall.tryLock() {
				t.Fatalf("%s kept the firewall", what)
			}
			p.egress.firewall.unlock()
		}
		for _, d.prefix = range []string{"network inspect", "network create"} {
			spec := egressSpec(core.IsolationContainerTrusted, core.EgressInternetOnly)
			spec.WorkerID = "w2"
			bounded(d.prefix, func() error { _, err := p.Create(t.Context(), spec); return err })
		}
		for _, d.prefix = range []string{"network inspect", "network rm"} {
			bounded(d.prefix, func() error { return p.Delete(t.Context(), h) })
			if !hasEgressMarker(p.workerStateDir("w1")) {
				t.Fatalf("%s: the cleanup record is gone", d.prefix)
			}
		}
		// The records in the state directories are enough to restore the rules.
		d.prefix, d.calls = "network ls", nil
		started := time.Now()
		p.checkEgress(t.Context())
		if took := time.Since(started); took > time.Minute || d.index("role=egress-firewall", p.egressNames("w1").chain) < 0 {
			t.Fatalf("after %s: %v", took, d.calls)
		}
		d.prefix = ""
		if err := p.Delete(t.Context(), h); err != nil {
			t.Fatal(err)
		}
	})
}

type runnerFunc func(context.Context, ...string) (string, error)

func (f runnerFunc) Run(ctx context.Context, _ string, a ...string) (string, error) {
	return f(ctx, a...)
}

// A create waiting for the firewall must not publish its failure before the
// older success of the check it waited for.
func TestEgressResultsArePublishedUnderTheFirewall(t *testing.T) {
	for _, helperErr := range []error{nil, errors.New("exit status 1")} {
		p, d := newEgressTest(t)
		restrictedWorker(t, p, "w1")
		d.helperErr = helperErr
		published := 0
		// recordRestore reads the clock while it publishes.
		p.egress.now = func() time.Time {
			published++
			if len(p.egress.firewall) != 1 {
				t.Error("a result was published after the firewall was released")
			}
			return time.Unix(100000, 0)
		}
		p.checkEgress(t.Context())
		if published == 0 {
			t.Fatal("nothing was published")
		}
	}
}

// failRestores loses isolation: every restore fails until workers are stopped.
func failRestores(t *testing.T, p *Provider, d *egressDocker) {
	t.Helper()
	d.helperErr = errors.New("exit status 1")
	for range egressRestoreAttempts {
		p.checkEgress(t.Context())
	}
}

// An emergency stop cannot see a container that Docker is about to start, so
// the create itself has to give up, whichever step it had reached.
func TestEmergencyStopCancelsCreatesInProgress(t *testing.T) {
	for _, tc := range []struct {
		name      string
		isolation core.IsolationMode
		at        string // the call during which isolation is lost
		remove    string // the container that this call or an earlier one started
	}{
		{"trusted, starting", core.IsolationContainerTrusted, "run -d", "a"},
		{"DinD, runner created", core.IsolationContainerDinD, "create", ""},
		{"DinD, runner starting", core.IsolationContainerDinD, "start " + strings.Repeat("a", 64), "a"},
		{"DinD, sidecar starting", core.IsolationContainerDinD, "start " + strings.Repeat("d", 64), "d"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, d := newEgressTest(t)
			lost := false
			p.run = runnerFunc(func(ctx context.Context, a ...string) (string, error) {
				if !lost && strings.HasPrefix(strings.Join(a, " "), tc.at) {
					lost = true
					failRestores(t, p, d)
				}
				return d.Run(ctx, "", a...)
			})
			if _, err := p.Create(t.Context(), egressSpec(tc.isolation, core.EgressInternetOnly)); !errors.Is(err, errEgressStartCanceled) {
				t.Fatalf("lost=%t err=%v", lost, err)
			}
			if tc.remove == "" && d.index("start "+strings.Repeat("a", 64)) >= 0 {
				t.Fatalf("a canceled worker was started: %v", d.calls)
			}
			// The fake does not list DinD containers for the startup cleanup.
			if tc.isolation == core.IsolationContainerTrusted && d.index("rm -f -v "+strings.Repeat(tc.remove, 64)) < 0 {
				t.Fatalf("the started container was not removed: %v", d.calls)
			}
			if len(p.egress.starts) != 0 {
				t.Fatalf("starts=%v", p.egress.starts)
			}
			// The next create installs its own rules and is judged by those.
			d.helperErr = nil
			spec := egressSpec(tc.isolation, core.EgressInternetOnly)
			spec.WorkerID = "w2"
			if _, err := p.Create(t.Context(), spec); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// Isolation is lost while the create looks for a container that an earlier one
// left behind. The second docker run must not happen.
func TestEmergencyStopBeforeReplacingUnstartedContainer(t *testing.T) {
	p, d := newEgressTest(t)
	left := strings.Repeat("9", 64)
	runs, removed, lost := 0, false, false
	p.run = runnerFunc(func(ctx context.Context, a ...string) (string, error) {
		call := strings.Join(a, " ")
		switch {
		case strings.HasPrefix(call, "run -d"):
			if runs++; runs == 1 {
				return "", errors.New(`Conflict. The container name "/runnerhub-w1" is already in use by container "` + left + `"`)
			}
		case strings.HasPrefix(call, "inspect "+left):
			return "created\n", nil
		case strings.HasPrefix(call, "inspect runnerhub-w1 ") && !removed:
			if !lost {
				lost = true
				failRestores(t, p, d)
			}
			return left + "|runner|w1", nil
		case call == "rm -v "+left:
			removed = true
			return "", nil
		}
		return d.Run(ctx, "", a...)
	})
	if _, err := p.Create(t.Context(), egressSpec(core.IsolationContainerTrusted, core.EgressInternetOnly)); !errors.Is(err, errEgressStartCanceled) {
		t.Fatal(err)
	}
	if !lost || !removed || runs != 1 {
		t.Fatalf("lost=%t removed=%t runs=%d", lost, removed, runs)
	}
}

func TestUnidentifiedWorkerOutranksStoppedOnes(t *testing.T) {
	p, d := newEgressTest(t)
	known := restrictedWorker(t, p, "w1")
	restrictedWorker(t, p, "w2")
	d.containers = map[string]string{"runnerhub-w1": strings.Repeat("1", 64) + "|runner|w1"}
	corruptRecord(t, p, "w2")
	d.networkLs = errors.New("daemon error")
	failRestores(t, p, d)
	d.containers = nil
	if err := p.Delete(t.Context(), known); err != nil {
		t.Fatal(err)
	}
	p.checkEgress(t.Context())
	if got := p.egress.isolationState(); got != core.EgressIsolationUnprotected {
		t.Fatalf("isolation=%q although w2 may still run", got)
	}
	// Once that one is identified and gone, the stopped worker is remembered.
	d.networkLs = nil
	if err := p.Delete(t.Context(), provider.WorkerHandle{ProviderID: workerCleanupPrefix + "w2"}); err != nil {
		t.Fatal(err)
	}
	p.checkEgress(t.Context())
	if got := p.egress.isolationState(); got != core.EgressIsolationStopped {
		t.Fatalf("isolation=%q", got)
	}
}

// Docker may stop a worker without its answer arriving. The control plane then
// deletes the failed worker, which must not end the incident.
func TestInterruptedWorkerIsRememberedAfterItsDeletion(t *testing.T) {
	p, d := newEgressTest(t)
	h := restrictedWorker(t, p, "w1")
	runner := strings.Repeat("a", 64)
	d.containers = map[string]string{"runnerhub-w1": runner + "|runner|w1"}
	d.stopErr = map[string]error{runner: context.DeadlineExceeded}
	failRestores(t, p, d)
	if state, err := p.Inspect(t.Context(), h); err != nil || state.State != core.WorkerFailed {
		t.Fatalf("state=%+v err=%v", state, err)
	}
	d.containers = nil
	if err := p.Delete(t.Context(), h); err != nil {
		t.Fatal(err)
	}
	p.checkEgress(t.Context())
	if got := p.egress.isolationState(); got != core.EgressIsolationStopped {
		t.Fatalf("isolation=%q", got)
	}
}

func TestIncidentSurvivesAnAgentRestart(t *testing.T) {
	p, d := newEgressTest(t)
	h := restrictedWorker(t, p, "w1")
	d.containers = map[string]string{"runnerhub-w1": strings.Repeat("a", 64) + "|runner|w1"}
	failRestores(t, p, d)
	d.containers = nil
	if err := p.Delete(t.Context(), h); err != nil {
		t.Fatal(err)
	}
	now := time.Unix(100000, 0)
	restart := func(want string) {
		t.Helper()
		var err error
		if p, err = newWithRunner(p.cfg, d); err != nil {
			t.Fatal(err)
		}
		p.egress.now = func() time.Time { return now }
		if got := p.egress.isolationState(); got != want {
			t.Fatalf("isolation=%q after a restart, want %q", got, want)
		}
	}
	restart(core.EgressIsolationStopped)
	if n := heartbeats(t, p, &now, 5*time.Minute); n < 4 || p.egress.isolationState() != core.EgressIsolationStopped {
		t.Fatalf("checks=%d isolation=%q while the host is still broken", n, p.egress.isolationState())
	}
	d.helperErr = nil
	heartbeats(t, p, &now, 2*time.Minute)
	if got := p.egress.isolationState(); got != "" {
		t.Fatalf("isolation=%q after a check succeeded", got)
	}
	restart("")
}

// The agent may restart while other workers are still being stopped.
func TestIncidentIsSavedBeforeWorkersAreStopped(t *testing.T) {
	p, d := newEgressTest(t)
	restrictedWorker(t, p, "w1")
	d.containers = map[string]string{"runnerhub-w1": strings.Repeat("a", 64) + "|runner|w1"}
	stops := 0
	p.run = runnerFunc(func(ctx context.Context, a ...string) (string, error) {
		if a[0] == "stop" {
			stops++
			if got := newEgressState(p.cfg.StateDir).isolation; got != core.EgressIsolationStopped {
				t.Errorf("isolation=%q after a restart during the stop", got)
			}
		}
		return d.Run(ctx, "", a...)
	})
	failRestores(t, p, d)
	if stops != 1 {
		t.Fatalf("stops=%d", stops)
	}
}

func TestIncidentIsSavedOnceTheDiskHasSpace(t *testing.T) {
	p, d := newEgressTest(t)
	h := restrictedWorker(t, p, "w1")
	d.containers = map[string]string{"runnerhub-w1": strings.Repeat("a", 64) + "|runner|w1"}
	path := p.egress.incident
	p.egress.incident = filepath.Join(p.cfg.StateDir, "missing", egressIncident)
	failRestores(t, p, d)
	d.containers = nil
	if err := p.Delete(t.Context(), h); err != nil {
		t.Fatal(err)
	}
	p.egress.incident = path
	p.checkEgress(t.Context())
	if got := newEgressState(p.cfg.StateDir).isolation; got != core.EgressIsolationStopped {
		t.Fatalf("isolation=%q after a restart", got)
	}
}

func TestWorkerDeletedDuringTheStopWasNotInterrupted(t *testing.T) {
	p, d := newEgressTest(t)
	restrictedWorker(t, p, "w1")
	runner := strings.Repeat("a", 64)
	d.containers = map[string]string{"runnerhub-w1": runner + "|runner|w1"}
	d.stopErr = map[string]error{runner: errors.New("exit status 1: Error response from daemon: No such container: " + runner)}
	failRestores(t, p, d)
	if got := p.egress.isolationState(); got != "" || p.egressLost("w1") {
		t.Fatalf("isolation=%q marked=%t", got, p.egressLost("w1"))
	}
	if got := newEgressState(p.cfg.StateDir).isolation; got != "" {
		t.Fatalf("isolation=%q after a restart", got)
	}
}

// Docker can finish a network create whose client gave up, even after the
// worker's cleanup found no network. Nothing else would ever remove it.
func TestLateNetworkIsRemoved(t *testing.T) {
	p, d := newEgressTest(t)
	now := time.Unix(100000, 0)
	p.egress.now = func() time.Time { return now }
	ctx, cancel := context.WithCancel(t.Context())
	names := p.egressNames("w1")
	p.run = runnerFunc(func(ctx context.Context, a ...string) (string, error) {
		if strings.HasPrefix(strings.Join(a, " "), "network create") {
			cancel()
			return "", ctx.Err()
		}
		return d.Run(ctx, "", a...)
	})
	if _, err := p.Create(ctx, egressSpec(core.IsolationContainerTrusted, core.EgressInternetOnly)); err == nil {
		t.Fatal("create succeeded")
	}
	if _, err := os.Stat(p.workerStateDir("w1")); !os.IsNotExist(err) {
		t.Fatalf("worker state left behind: %v", err)
	}
	p.run = d
	heartbeats(t, p, &now, 15*time.Minute)
	if err := p.ensureEgressNetwork(t.Context(), names, egressWorker{Worker: "w1"}); err != nil {
		t.Fatal(err)
	}
	// An agent restart does not lose track of it.
	p.egress = newEgressState(p.cfg.StateDir)
	p.egress.now = func() time.Time { return now }
	heartbeats(t, p, &now, 2*egressCheckInterval)
	if _, ok := d.networks[names.network]; ok {
		t.Fatal("the late network was left behind")
	}
	heartbeats(t, p, &now, egressLateNetworkWait)
	if n := heartbeats(t, p, &now, time.Hour); n != 0 {
		t.Fatalf("%d checks after the last sweep", n)
	}
}

func TestUnreadableEgressRecordAffectsOnlyItself(t *testing.T) {
	p, d := newEgressTest(t)
	bad := restrictedWorker(t, p, "w1", "192.168.1.10:5000")
	restrictedWorker(t, p, "w2")
	corruptRecord(t, p, "w1")
	d.calls = nil
	p.checkEgress(t.Context())
	// The network's labels carry the same record, allowlist included.
	if d.index("role=egress-firewall", p.egressNames("w1").chain, p.egressNames("w2").chain, "-d 192.168.1.10/32 -p tcp") < 0 {
		t.Fatalf("rules were not restored: %v", d.calls)
	}
	if ok, reason := p.egress.result(); !ok || len(d.networks) != 3 {
		t.Fatalf("reason=%q networks=%v", reason, d.networks)
	}

	// Without the labels, the others are still protected and nobody is stopped.
	d.networkLs, d.calls = errors.New("daemon error"), nil
	for range egressRestoreAttempts + 1 {
		p.checkEgress(t.Context())
	}
	if ok, reason := p.egress.result(); ok || reason != egressRecordsUnreadable || p.egress.isolationState() != core.EgressIsolationUnprotected {
		t.Fatalf("supported=%t reason=%q isolation=%q", ok, reason, p.egress.isolationState())
	}
	if d.index("role=egress-firewall", p.egressNames("w2").chain) < 0 || d.index("stop") >= 0 {
		t.Fatalf("calls=%v", d.calls)
	}
	if err := p.Delete(t.Context(), bad); err == nil {
		t.Fatal("delete forgot a network it could not look up")
	}
	d.networkLs = nil
	if err := p.Delete(t.Context(), bad); err != nil {
		t.Fatal(err)
	}
	if _, ok := d.networks[p.egressNames("w1").network]; ok || len(d.networks) != 2 {
		t.Fatalf("networks=%v", d.networks)
	}
	if _, err := os.Stat(p.workerStateDir("w1")); !os.IsNotExist(err) {
		t.Fatalf("worker state left behind: %v", err)
	}
}

func TestExhaustedAddressPoolsStopPlacement(t *testing.T) {
	p, d := newEgressTest(t)
	now := time.Unix(100000, 0)
	p.egress.now = func() time.Time { return now }
	h := restrictedWorker(t, p, "w1")
	p.checkEgress(t.Context())
	full := func(want bool) {
		t.Helper()
		ok, reason := p.egress.result()
		if ok == want || want && reason != egressPoolsExhausted {
			t.Fatalf("supported=%t reason=%q, want exhausted=%t", ok, reason, want)
		}
	}
	full(false)
	exhaust := func(message string) {
		t.Helper()
		d.networkAdd = errors.New("Error response from daemon: " + message)
		spec := egressSpec(core.IsolationContainerTrusted, core.EgressInternetOnly)
		spec.WorkerID = "w2"
		if _, err := p.Create(t.Context(), spec); err == nil {
			t.Fatal("create succeeded")
		}
	}
	exhaust("all predefined address pools have been fully subnetted") // Docker 29.8.1
	full(true)
	// A check proves the firewall, not free address space.
	p.checkEgress(t.Context())
	full(true)
	// Nor does time alone, but a network that can be created does.
	now = now.Add(egressCheckInterval)
	full(true)
	p.egress.claimNetworkProbe()
	p.probeNetwork(t.Context())
	full(true)
	d.networkAdd = nil
	now = now.Add(networkProbeInterval)
	p.egress.claimNetworkProbe()
	p.probeNetwork(t.Context())
	full(false)
	exhaust("could not find an available, non-overlapping IPv4 address pool among the defaults to assign to the network")
	full(true)
	if err := p.Delete(t.Context(), h); err != nil {
		t.Fatal(err)
	}
	full(false)
	exhaust("some other failure")
	full(false)
}

func TestPrivateEgressDNSNeedsAnException(t *testing.T) {
	for _, tc := range []struct {
		allow []string
		ok    bool
	}{{nil, false}, {[]string{"192.168.1.1:443"}, false}, {[]string{"192.168.1.1:53"}, true}, {[]string{"192.168.1.0/24", "192.168.1.1"}, false}} {
		p, d := newEgressTest(t)
		p.cfg.EgressDNS = []string{"1.1.1.1", "192.168.1.1"}
		_, err := p.Create(t.Context(), egressSpec(core.IsolationContainerTrusted, core.EgressInternetOnly, tc.allow...))
		if (err == nil) != tc.ok || !tc.ok && d.index("network create") >= 0 {
			t.Errorf("allow=%v: err=%v", tc.allow, err)
		}
	}
}

func TestEgressProbeCannotShareAWorkersChain(t *testing.T) {
	p, _ := newEgressTest(t)
	spec := egressSpec(core.IsolationContainerTrusted, core.EgressInternetOnly)
	spec.WorkerID = egressProbeWorker
	if _, err := p.Create(t.Context(), spec); err == nil {
		t.Fatal("a worker can use the probe's ID")
	}
}

// Docker 29 prints nothing and succeeds when "rm -f" finds no container, so
// only the ID file tells whether the helper can have changed any rules.
func TestTimedOutFirewallHelperIsRemoved(t *testing.T) {
	for _, tc := range []struct {
		name    string
		id      string
		rmErr   error
		started bool
	}{
		{"started", strings.Repeat("c", 64), nil, true},
		{"started, not removed", strings.Repeat("c", 64), errors.New("Error response from daemon: busy"), true},
		{"image still being pulled", "", nil, false},
		{"image still being pulled, older Docker", "", errors.New("Error: No such container: helper"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, _ := newEgressTest(t)
			stale := filepath.Join(p.cfg.StateDir, egressHelperID)
			if err := os.WriteFile(stale, []byte("stale"), 0o600); err != nil {
				t.Fatal(err)
			}
			var calls [][]string
			p.run = runnerFunc(func(ctx context.Context, a ...string) (string, error) {
				calls = append(calls, a)
				if a[0] == "rm" {
					return "", tc.rmErr
				}
				file := a[slices.Index(a, "--cidfile")+1]
				if _, err := os.Stat(file); !os.IsNotExist(err) {
					t.Errorf("Docker refuses an existing ID file: %v", err)
				}
				// The client creates the file at once and fills it later.
				if err := os.WriteFile(file, []byte(tc.id), 0o600); err != nil {
					t.Error(err)
				}
				<-ctx.Done()
				return "", ctx.Err()
			})
			if _, err := p.applyEgressRules(t.Context(), 10*time.Millisecond, nil); err == nil {
				t.Fatal("no error")
			}
			i := slices.Index(calls[0], "--name")
			if len(calls) != 2 || strings.Join(calls[1], " ") != "rm -f -v "+calls[0][i+1] {
				t.Fatalf("calls=%v", calls)
			}
			if got := !p.egress.leftoverSince.IsZero(); got != tc.started {
				t.Fatalf("cleanup scheduled=%t, want %t", got, tc.started)
			}
			if _, err := os.Stat(stale); !os.IsNotExist(err) {
				t.Fatalf("ID file left behind: %v", err)
			}
		})
	}
}

// The script runs against stand-ins for iptables, found first in its PATH.
func TestEgressScriptReportsRestoredRulesAndLeftovers(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("no sh")
	}
	bin := t.TempDir()
	tool := `#!/bin/sh
echo "$(basename "$0") $*" >>"` + bin + `/log"
case "$*" in
*"-C PREROUTING -i rhenew "*) [ -e "` + bin + `/$(basename "$0")-installed" ] ;;
*"-S PREROUTING") ;;
*" -S") printf '%s\n' '-N RH-EGRESS-own-a1' '-N RH-EGRESS-own-b2' '-N OPERATOR' '-A PREROUTING -i rhegone -j RH-EGRESS-own-a1' ;;
*"-F RH-EGRESS-own-a1") [ ! -e "` + bin + `/busy" ] ;;
esac
`
	restore := `#!/bin/sh
cat >/dev/null
touch "` + bin + `/$(basename "$0" -restore)-installed"
`
	for _, name := range []string{"iptables", "ip6tables"} {
		for file, body := range map[string]string{name: tool, name + "-restore": restore} {
			if err := os.WriteFile(filepath.Join(bin, file), []byte(body), 0o755); err != nil { //nolint:gosec // executable test stub
				t.Fatal(err)
			}
		}
	}
	script := strings.Replace(egressScript, "PATH=", "PATH="+bin+":", 1)
	if !strings.Contains(script, "\nPATH="+bin+":") {
		t.Fatal("the script would use the real iptables")
	}
	run := func() (string, string) {
		t.Helper()
		_ = os.Remove(filepath.Join(bin, "log"))
		out, err := exec.Command(sh, "-c", script, "egress", "RH-EGRESS-own-", "RH-EGRESS-own-c3", "rhenew", "-A RH-EGRESS-own-c3 -j DROP").CombinedOutput()
		if err != nil {
			t.Fatalf("%v: %s", err, out)
		}
		log, _ := os.ReadFile(filepath.Join(bin, "log"))
		return string(out), string(log)
	}
	if err := os.WriteFile(filepath.Join(bin, "busy"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	out, _ := run()
	if !strings.Contains(out, "runnerhub-egress-restored=RH-EGRESS-own-c3\n") || !strings.Contains(out, "runnerhub-egress-leftover=iptables\n") {
		t.Fatalf("a failure before the last chain is hidden:\n%s", out)
	}
	_ = os.Remove(filepath.Join(bin, "busy"))
	out, log := run()
	if out != "" {
		t.Fatalf("a clean run reported:\n%s", out)
	}
	for _, chain := range []string{"a1", "b2"} {
		if !strings.Contains(log, "iptables -w 10 -t raw -X RH-EGRESS-own-"+chain+"\n") {
			t.Fatalf("leftover %s was not removed:\n%s", chain, log)
		}
	}
	if strings.Contains(log, "OPERATOR") {
		t.Fatalf("touched another owner's chain:\n%s", log)
	}
}

func TestRestoredRulesAreLogged(t *testing.T) {
	p, d := newEgressTest(t)
	restrictedWorker(t, p, "w1")
	d.helperOut = "runnerhub-egress-restored=" + p.egressNames("w1").chain + "\nrunnerhub-egress-restored=" + p.egressNames(egressProbeWorker).chain + "\nrunnerhub-egress-leftover=iptables\n"
	var logs bytes.Buffer
	previous := log.Writer()
	log.SetOutput(&logs)
	defer log.SetOutput(previous)
	p.checkEgress(t.Context())
	if got := logs.String(); strings.Count(got, "were missing and have been restored") != 1 || !strings.Contains(got, "worker w1") {
		t.Fatalf("log: %s", got)
	}
	if ok, reason := p.egress.result(); !ok || p.egress.leftoverSince.IsZero() {
		t.Fatalf("leftovers must be retried without giving up the host: %q", reason)
	}
}

// A job that ended before the stop keeps its own result.
func TestEndedWorkerIsNotReportedAsUnprotected(t *testing.T) {
	p, d := newEgressTest(t)
	ended := restrictedWorker(t, p, "w1")
	runner := strings.Repeat("a", 64)
	d.containers = map[string]string{"runnerhub-w1": runner + "|runner|w1"}
	d.exited = map[string]bool{runner: true}
	d.helperErr = errors.New("exit status 1")
	for range egressRestoreAttempts {
		p.checkEgress(t.Context())
	}
	if d.index("stop") >= 0 {
		t.Fatalf("stopped a container that had ended: %v", d.calls)
	}
	if got := p.egress.isolationState(); got != "" {
		t.Fatalf("isolation=%q although no running worker was stopped", got)
	}
	if state, err := p.Inspect(t.Context(), ended); err != nil || state.State != core.WorkerCompleted {
		t.Fatalf("state=%+v err=%v", state, err)
	}
}

// heartbeats advances the clock and runs every check that is due, as an agent's
// heartbeats do. It returns the number of checks.
func heartbeats(t *testing.T, p *Provider, now *time.Time, d time.Duration) int {
	t.Helper()
	checks := 0
	for end := now.Add(d); now.Before(end); {
		*now = now.Add(15 * time.Second)
		if p.claimEgressCheck() {
			checks++
			p.checkEgress(t.Context())
			p.egress.checking = false
		}
	}
	return checks
}

func (d *egressDocker) helpers() int {
	n := 0
	for _, call := range d.calls {
		if strings.Contains(strings.Join(call, " "), "role=egress-firewall") {
			n++
		}
	}
	return n
}

// Every failed delete also reports that the host is broken. That must not put
// off the restores that lead to the stop.
func TestFailedDeletesDoNotPostponeRestores(t *testing.T) {
	p, d := newEgressTest(t)
	now := time.Unix(100000, 0)
	p.egress.now = func() time.Time { return now }
	const long = "long-running"
	restrictedWorker(t, p, long)
	runner := strings.Repeat("b", 64)
	d.containers = map[string]string{"runnerhub-" + long: runner + "|runner|" + long}
	var short []provider.WorkerHandle
	for _, id := range strings.Split("abcdefghij", "") {
		restrictedWorker(t, p, "short-"+id)
		short = append(short, provider.WorkerHandle{ProviderID: workerCleanupPrefix + "short-" + id})
	}
	p.checkEgress(t.Context())
	d.helperErr = errors.New("exit status 1")
	for i, h := range short {
		heartbeats(t, p, &now, 45*time.Second)
		if err := p.Delete(t.Context(), h); err != nil {
			t.Fatal(err)
		}
		if i == 1 && p.egress.isolationState() != core.EgressIsolationUnprotected {
			t.Fatalf("after %s the host still reports isolation=%q", now.Sub(time.Unix(100000, 0)), p.egress.isolationState())
		}
		if i == 4 { // 3 min 45 s
			break
		}
	}
	if d.index("stop -t 10 "+runner) < 0 || p.egress.isolationState() != core.EgressIsolationStopped {
		t.Fatalf("not stopped: failed restores=%d isolation=%q", p.egress.failedRestores, p.egress.isolationState())
	}
}

func TestIdleHostsRunNoFirewallHelpers(t *testing.T) {
	broken := errors.New("exit status 1: runnerhub-egress-failure=iptables_not_found_on_host")
	setup := func(t *testing.T) (*Provider, *egressDocker, *time.Time) {
		p, d := newEgressTest(t)
		now := time.Unix(100000, 0)
		p.egress.now = func() time.Time { return now }
		return p, d, &now
	}
	t.Run("never needed", func(t *testing.T) {
		p, d, now := setup(t)
		d.helperErr = broken
		if n := heartbeats(t, p, now, 30*time.Minute); n != 0 || d.helpers() != 0 {
			t.Fatalf("checks=%d helpers=%d", n, d.helpers())
		}
	})
	t.Run("one failed request", func(t *testing.T) {
		p, d, now := setup(t)
		d.helperErr = broken
		p.egress.requestedAt = *now
		if heartbeats(t, p, now, 30*time.Minute); d.helpers() != 1 {
			t.Fatalf("helpers=%d", d.helpers())
		}
		if ok, _ := p.egress.result(); ok {
			t.Fatal("the failure was forgotten")
		}
	})
	t.Run("a pool keeps asking", func(t *testing.T) {
		p, d, now := setup(t)
		d.helperErr = broken
		for range 30 {
			p.egress.requestedAt = *now
			heartbeats(t, p, now, time.Minute)
		}
		if d.helpers() != 3 {
			t.Fatalf("helpers=%d in 30 minutes", d.helpers())
		}
	})
	t.Run("one timed-out image pull", func(t *testing.T) {
		p, d, now := setup(t)
		d.helperErr = context.DeadlineExceeded
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if _, err := p.applyEgressRules(ctx, time.Minute, nil); err == nil {
			t.Fatal("no error")
		}
		if n := heartbeats(t, p, now, 30*time.Minute); n != 0 {
			t.Fatalf("checks=%d", n)
		}
	})
	t.Run("rules left by a release", func(t *testing.T) {
		p, d, now := setup(t)
		h := restrictedWorker(t, p, "w1")
		d.helperErr = broken
		if err := p.Delete(t.Context(), h); err != nil {
			t.Fatal(err)
		}
		if n := heartbeats(t, p, now, 10*time.Minute); n < 8 || n > 10 {
			t.Fatalf("%d checks in the first ten minutes", n)
		}
		if n := heartbeats(t, p, now, 30*time.Minute); n > 3 {
			t.Fatalf("%d checks in the next 30 minutes", n)
		}
		d.helperErr = nil
		heartbeats(t, p, now, 10*time.Minute)
		if n := heartbeats(t, p, now, 30*time.Minute); n != 0 {
			t.Fatalf("%d checks after the cleanup", n)
		}
	})
}
