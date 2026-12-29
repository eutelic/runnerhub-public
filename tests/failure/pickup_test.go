//go:build failuretest

package failure

import (
	"syscall"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/core"
)

func (f *fleet) startsWithin(j *fakeJob, d time.Duration) {
	f.t.Helper()
	deadline := time.Now().Add(d)
	for f.gh.countJobs([]*fakeJob{j}, jobRunning) == 0 {
		if time.Now().After(deadline) {
			f.t.Fatalf("job not running within %v\n%s", d, f.describe())
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func (f *fleet) pickupWithin(j *fakeJob, d time.Duration) {
	f.t.Helper()
	f.startsWithin(j, d)
	f.gh.finish(j)
	f.completed([]*fakeJob{j})
	f.idle()
	if n := f.listener.unexpectedExits(); n != 0 {
		f.t.Errorf("listener exited %d times\n%s", n, f.describe())
	}
}

func TestPickupAfterIncompleteAssignment(t *testing.T) {
	for _, kind := range []string{"missing message", "missing statistics"} {
		t.Run(kind, func(t *testing.T) {
			f := newFleet(t, 1)
			f.gh.view(func() {
				f.gh.silentAssignment = kind == "missing message"
				f.gh.omitAssignedStats = kind == "missing statistics"
			})
			f.pickupWithin(f.gh.enqueue(1)[0], 10*time.Second)
			f.gh.view(func() {
				if f.gh.statsReads != 1 || f.gh.registered != 1 {
					t.Errorf("stats reads=%d registrations=%d", f.gh.statsReads, f.gh.registered)
				}
			})
		})
	}
}

func TestPickupAfterSilentAssignment(t *testing.T) {
	f := newFleet(t, 1)
	f.eventually("first poll", func() bool {
		var polling bool
		f.gh.view(func() { polling = f.gh.capacity == 1 })
		return polling
	})
	// GitHub assigned directly. Neither an offer nor a new message arrives.
	var j *fakeJob
	f.gh.view(func() {
		j = f.gh.enqueueLocked(1)[0]
		j.state = jobAssigned
	})
	f.pickupWithin(j, 75*time.Second)
}

func TestPickupAfterZeroCapacityPoll(t *testing.T) {
	f := newFleet(t, 1)
	f.listener.stop(syscall.SIGTERM)
	host := f.machines[0]
	id := host.hostID()
	host.partition()
	f.eventually("host offline", func() bool { return f.cp.host(id).State == core.HostOffline })
	f.gh.view(func() {
		f.gh.capacity = -1
		f.gh.pollHold = 50 * time.Second
	})
	f.listener.start()
	f.eventually("zero capacity poll", func() bool {
		var polling bool
		f.gh.view(func() { polling = f.gh.capacity == 0 })
		return polling
	})
	j := f.gh.enqueue(1)[0]
	host.startAgent()
	f.pickupWithin(j, 22*time.Second)
}

// One host is full. The job that waits for a second host must not wait for
// the poll that advertised only the first.
func TestPickupAfterSecondHostReturns(t *testing.T) {
	f := newFleet(t, 1, 1)
	f.listener.stop(syscall.SIGTERM)
	second := f.machines[1]
	id := second.hostID()
	second.partition()
	f.eventually("second host offline", func() bool { return f.cp.host(id).State == core.HostOffline })
	f.gh.view(func() { f.gh.pollHold = 50 * time.Second })
	f.listener.start()
	first := f.gh.enqueue(1)
	f.running(first, 1)
	waiting := f.gh.enqueue(1)[0]
	second.startAgent()
	f.startsWithin(waiting, 25*time.Second)
	f.gh.finish(first[0], waiting)
	f.completed([]*fakeJob{first[0], waiting})
	f.idle()
}

// A runner that always crashes is retried with a pause, not every 10 seconds.
func TestCrashingRunnerPausesReplacement(t *testing.T) {
	f := newFleet(t, 1)
	f.gh.view(func() { f.gh.pollHold = 50 * time.Second })
	host := f.machines[0]
	host.mu.Lock()
	host.failStarts = 1000
	host.mu.Unlock()
	f.gh.enqueue(1)
	f.eventually("three failed starts", func() bool { return host.creates() == 3 })
	time.Sleep(25 * time.Second)
	if n := host.creates(); n != 3 {
		t.Errorf("created %d containers during the pause, want 3", n)
	}
}

func TestPickupAfterRunnerDiesDuringLongPoll(t *testing.T) {
	f := newFleet(t, 1)
	f.gh.view(func() { f.gh.pollHold = 50 * time.Second })
	host := f.machines[0]
	host.mu.Lock()
	host.failStarts = 1
	host.mu.Unlock()
	f.pickupWithin(f.gh.enqueue(1)[0], 25*time.Second)
	if got := host.creates(); got != 2 {
		t.Errorf("created %d containers, want failed runner and one replacement", got)
	}
}

// A queue token can expire while polling, acquiring or acknowledging.
// Retry the same offer through each refresh and a transient service error.
func TestPickupAfterBrokerRetries(t *testing.T) {
	f := newFleet(t, 1)
	f.listener.stop(syscall.SIGTERM)
	f.gh.view(func() {
		f.gh.failures = map[string][]int{
			"GET /svc/queue": {401, 503},
			"POST /svc/_apis/runtime/runnerscalesets/1/acquirejobs": {401, 503},
			"DELETE /svc/queue/1": {401},
		}
	})
	j := f.gh.enqueue(1)[0]
	f.listener.start()
	f.pickupWithin(j, 15*time.Second)
	f.gh.view(func() {
		if f.gh.refreshes != 3 || f.gh.registered != 1 {
			t.Errorf("session refreshes=%d registrations=%d", f.gh.refreshes, f.gh.registered)
		}
	})
}

// GitHub cancels the assignment before the runner connects, then offers
// the same workflow job again. The first attempt named no runner.
func TestPickupAfterRequeueBeforeStart(t *testing.T) {
	f := newFleet(t, 1)
	f.listener.stop(syscall.SIGTERM)
	j := f.gh.enqueue(1)[0]
	requeue := func() {
		f.cp.admission.Store(nil)
		f.gh.view(func() {
			if j.state != jobAssigned {
				t.Errorf("job state before requeue: %s", j.state)
			}
			f.gh.completeLocked(j, "canceled")
			j.state, j.result = jobQueued, ""
		})
	}
	f.cp.admission.Store(&requeue)
	f.listener.start()
	f.pickupWithin(j, 25*time.Second)
	f.wantResults([]*fakeJob{j}, "succeeded")
}

// The larger host fails every create, for example because its disk is full.
// After three failures the job must go to the working host.
func TestPickupBesideHostWithFailingCreates(t *testing.T) {
	f := newFleet(t, 8, 1)
	f.gh.view(func() { f.gh.pollHold = 50 * time.Second })
	broken := f.machines[0]
	broken.mu.Lock()
	broken.failCreates = true
	broken.mu.Unlock()
	f.pickupWithin(f.gh.enqueue(1)[0], 45*time.Second)
	if n := broken.creates(); n != 3 {
		t.Errorf("%d attempts on the broken host, want 3", n)
	}
}

// A short problem while several jobs start is one failure, not a reason to
// pause the only host.
func TestPickupAfterShortCreateFailure(t *testing.T) {
	f := newFleet(t, 8)
	f.gh.view(func() { f.gh.pollHold = 50 * time.Second })
	host := f.machines[0]
	fail := func(on bool) {
		host.mu.Lock()
		defer host.mu.Unlock()
		host.failCreates = on
	}
	fail(true)
	jobs := f.gh.enqueue(4)
	f.eventually("four failed creates", func() bool { return host.creates() >= 4 })
	fail(false)
	for _, j := range jobs {
		f.startsWithin(j, 40*time.Second)
	}
	f.gh.finish(jobs...)
	f.completed(jobs)
	f.idle()
}

// An agent that is updated or restarted while it creates a worker gives the
// command back, so the job does not wait for the one-minute lease to end.
func TestPickupAfterAgentRestartsDuringCreate(t *testing.T) {
	f := newFleet(t, 1)
	host := f.machines[0]
	slow := func(d time.Duration) {
		host.mu.Lock()
		defer host.mu.Unlock()
		host.slowCreates = d
	}
	slow(time.Minute)
	job := f.gh.enqueue(1)[0]
	f.eventually("the create command to arrive", func() bool {
		host.mu.Lock()
		defer host.mu.Unlock()
		return host.received == 1
	})
	host.partition()
	slow(0)
	host.startAgent()
	f.pickupWithin(job, 20*time.Second)
	if n := host.creates(); n != 1 {
		t.Errorf("created %d containers for 1 job", n)
	}
}
