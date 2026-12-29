//go:build failuretest

package failure

import (
	"fmt"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/core"
)

// restartListener kills or stops the listener, runs during while it is down,
// and starts it again. GitHub keeps a killed listener's session until it
// expires, so the first replacement is refused as it would be in production.
func (f *fleet) restartListener(sig syscall.Signal, during func()) {
	f.t.Helper()
	f.listener.stop(sig)
	if during != nil {
		during()
	}
	f.listener.start()
	if sig == syscall.SIGKILL {
		f.eventually("GitHub to refuse a second session", func() bool { return f.listener.unexpectedExits() > 0 })
		f.gh.expireSession()
	}
}

var restartSignals = []struct {
	name string
	sig  syscall.Signal
}{{"graceful", syscall.SIGTERM}, {"killed", syscall.SIGKILL}}

// Two slots, six jobs: two run and four wait when the listener goes away.
func TestListenerRestartWithQueuedJobs(t *testing.T) {
	for _, tc := range restartSignals {
		t.Run(tc.name, func(t *testing.T) {
			f := newFleet(t, 2)
			jobs := f.gh.enqueue(6)
			f.running(jobs, 2)
			f.restartListener(tc.sig, nil)
			f.gh.finish(jobs...)
			f.completed(jobs)
			f.wantResults(jobs, "succeeded")
			f.idle()
		})
	}
}

// Jobs finish while no listener is connected. Their completions are delivered
// to the next session and must not start replacement runners.
func TestListenerRestartWhileJobsFinish(t *testing.T) {
	for _, tc := range restartSignals {
		t.Run(tc.name, func(t *testing.T) {
			f := newFleet(t, 2)
			jobs := f.gh.enqueue(2)
			f.running(jobs, 2)
			f.restartListener(tc.sig, func() {
				f.gh.finish(jobs...)
				f.completed(jobs)
			})
			f.idle()
			f.wantResults(jobs, "succeeded")
			if n := f.machines[0].creates(); n != 2 {
				t.Errorf("created %d containers for 2 jobs", n)
			}
		})
	}
}

// The listener dies after GitHub registered a runner but before the control
// plane admitted it. The next listener must remove that registration.
func TestListenerKilledDuringAdmission(t *testing.T) {
	f := newFleet(t, 2)
	reached, release := make(chan struct{}), make(chan struct{})
	hook := func() {
		f.cp.admission.Store(nil)
		close(reached)
		<-release
	}
	f.cp.admission.Store(&hook)
	jobs := f.gh.enqueue(1)
	<-reached
	f.restartListener(syscall.SIGKILL, func() { close(release) })
	f.gh.finish(jobs...)
	f.completed(jobs)
	f.wantResults(jobs, "succeeded")
	f.idle()
}

// The listener dies after GitHub made a runner for it, but before the reply. The
// next listener doesn't know the runner's ID, and must find and remove it.
func TestListenerKilledBeforeRunnerReply(t *testing.T) {
	f := newFleet(t, 1)
	killed := make(chan struct{})
	var once sync.Once
	f.gh.mu.Lock()
	f.gh.drop = func(path string) (lost bool) {
		if strings.HasSuffix(path, "/generatejitconfig") {
			once.Do(func() {
				f.listener.stop(syscall.SIGKILL)
				close(killed)
				lost = true
			})
		}
		return lost
	}
	f.gh.mu.Unlock()
	jobs := f.gh.enqueue(1)
	<-killed
	f.eventually("the runner nobody knows", func() (exists bool) {
		f.gh.view(func() { exists = len(f.gh.runners) == 1 })
		return exists
	})
	f.gh.expireSession()
	f.listener.ageRequestNotes(time.Hour)
	f.listener.start()
	f.gh.finish(jobs...)
	f.completed(jobs)
	f.wantResults(jobs, "succeeded")
	// The listener looks for lost runners whenever it handles a message.
	more := f.gh.enqueue(1)
	f.gh.finish(more...)
	f.completed(more)
	f.idle()
}

// The control plane loses all memory while jobs run and finish.
func TestControlPlaneRestartWithRunningJobs(t *testing.T) {
	f := newFleet(t, 2)
	jobs := f.gh.enqueue(5)
	f.running(jobs, 2)
	f.cp.stop()
	f.gh.finish(jobs[:2]...)
	f.completed(jobs[:2])
	time.Sleep(500 * time.Millisecond) // let the agent and listener fail against it
	f.cp.start()
	f.gh.finish(jobs...)
	f.completed(jobs)
	f.wantResults(jobs, "succeeded")
	f.idle()
}

// One of two hosts loses power with jobs running and more queued. The other
// host must run the queue, and the lost host must take work once it is back.
func TestHostLossAndRecovery(t *testing.T) {
	f := newFleet(t, 2, 2)
	jobs := f.gh.enqueue(8)
	f.running(jobs, 4)
	f.reported()
	lost := f.machines[0]
	lostID := lost.hostID()
	lost.powerOff()
	f.eventually("lost host offline", func() bool { return f.cp.host(lostID).State == core.HostOffline })
	f.gh.failLostJobs()
	f.gh.finish(jobs...)
	f.completed(jobs)
	failed, succeeded := 0, 0
	f.gh.view(func() {
		for _, j := range jobs {
			switch j.result {
			case "failed":
				failed++
			case "succeeded":
				succeeded++
			}
		}
	})
	if failed != 2 || succeeded != 6 {
		t.Errorf("failed=%d succeeded=%d, want only the 2 jobs on the lost host to fail", failed, succeeded)
	}
	lost.startAgent()
	f.eventually("host back online", func() bool { return f.cp.host(lostID).State == core.HostOnline })
	f.idle()
	if lost.hostID() != lostID {
		t.Error("the returning host enrolled as a new host")
	}
	f.recoversAt(lost)
}

// recoversAt runs one job per slot in the fleet, which needs every host.
func (f *fleet) recoversAt(m *machine) {
	f.t.Helper()
	before := m.creates()
	var slots int64
	for _, each := range f.machines {
		slots += each.slots
	}
	jobs := f.gh.enqueue(int(slots))
	f.running(jobs, int(slots))
	if m.creates() == before {
		f.t.Errorf("%s ran no job after it returned", m.name)
	}
	f.gh.finish(jobs...)
	f.completed(jobs)
	f.wantResults(jobs, "succeeded")
	f.idle()
}

// A host that stays away past the host-lost threshold gives its pool slots
// back, but its resources stay reserved until an admin confirms the cleanup.
func TestHostLostPastThreshold(t *testing.T) {
	f := newFleet(t, 1, 1)
	jobs := f.gh.enqueue(2)
	f.running(jobs, 2)
	f.reported()
	lost := f.machines[0]
	lostID := lost.hostID()
	lost.powerOff()
	f.eventually("lost host offline", func() bool { return f.cp.host(lostID).State == core.HostOffline })
	f.gh.failLostJobs()
	f.gh.finish(jobs...)
	f.completed(jobs)
	f.cp.loseForGood(lostID)
	f.eventually("workers released from the lost host", func() bool { return f.cp.live() == 0 })
	if n := len(f.cp.host(lostID).PendingLostCleanup); n != 1 {
		t.Errorf("lost host has %d quarantined workers, want 1", n)
	}
	more := f.gh.enqueue(2)
	f.gh.finish(more...)
	f.completed(more)
	f.wantResults(more, "succeeded")
}

// The agent loses its connection while its jobs keep running. They must finish
// normally and nothing may be started twice.
func TestAgentPartitionKeepsJobs(t *testing.T) {
	f := newFleet(t, 2)
	jobs := f.gh.enqueue(4)
	f.running(jobs, 2)
	f.reported()
	host := f.machines[0]
	id := host.hostID()
	host.partition()
	f.eventually("host offline", func() bool { return f.cp.host(id).State == core.HostOffline })
	f.gh.finish(jobs[:2]...)
	f.completed(jobs[:2])
	host.startAgent()
	f.gh.finish(jobs...)
	f.completed(jobs)
	f.wantResults(jobs, "succeeded")
	f.idle()
}

// The runner container exits before it registers or takes a job.
func TestRunnerDiesBeforeAssignment(t *testing.T) {
	f := newFleet(t, 2)
	f.machines[0].mu.Lock()
	f.machines[0].failStarts = 2
	f.machines[0].mu.Unlock()
	jobs := f.gh.enqueue(3)
	f.gh.finish(jobs...)
	f.completed(jobs)
	f.wantResults(jobs, "succeeded")
	f.idle()
	if n := f.machines[0].creates(); n != 5 {
		t.Errorf("created %d containers, want 3 for jobs and 2 replacements", n)
	}
	if n := f.listener.unexpectedExits(); n != 0 {
		t.Errorf("listener exited %d times", n)
	}
}

// Every message is delivered twice.
func TestDuplicateMessages(t *testing.T) {
	f := newFleet(t, 2)
	f.gh.view(func() { f.gh.duplicate = true })
	jobs := f.gh.enqueue(5)
	f.gh.finish(jobs...)
	f.completed(jobs)
	f.wantResults(jobs, "succeeded")
	f.idle()
	if n := f.machines[0].creates(); n != 5 {
		t.Errorf("created %d containers for 5 jobs", n)
	}
	if n := f.listener.unexpectedExits(); n != 0 {
		t.Errorf("listener exited %d times on duplicate messages\n%s", n, f.describe())
	}
}

// A job is cancelled after GitHub offered it and before the listener acquired
// it, so GitHub acquires only part of the batch.
func TestCancelBetweenOfferAndAcquire(t *testing.T) {
	f := newFleet(t, 3)
	f.listener.stop(syscall.SIGTERM)
	jobs := f.gh.enqueue(3)
	f.gh.view(func() {
		f.gh.beforeAcquire = func() { f.gh.cancel(jobs[1]) }
	})
	f.listener.start()
	rest := []*fakeJob{jobs[0], jobs[2]}
	f.gh.finish(rest...)
	f.completed(rest)
	f.wantResults(rest, "succeeded")
	f.wantResults(jobs[1:2], "canceled")
	f.idle()
	if n := f.listener.unexpectedExits(); n != 0 {
		t.Errorf("listener exited %d times on a partial acquisition", n)
	}
}

// Jobs are cancelled while they wait for capacity, both before and after the
// scale set holds them.
func TestCancelWhileQueued(t *testing.T) {
	f := newFleet(t, 1)
	jobs := f.gh.enqueue(4)
	f.running(jobs, 1)
	for _, j := range jobs[1:] {
		f.gh.cancel(j)
	}
	f.gh.finish(jobs...)
	f.completed(jobs)
	f.wantResults(jobs[:1], "succeeded")
	f.wantResults(jobs[1:], "canceled")
	f.idle()
	if n := f.machines[0].creates(); n != 1 {
		t.Errorf("created %d containers, want 1", n)
	}
	if n := f.listener.unexpectedExits(); n != 0 {
		t.Errorf("listener exited %d times", n)
	}
}

// A job is cancelled after its runner was requested. The idle runner must be
// retired and its registration removed.
func TestCancelAfterRunnerRequested(t *testing.T) {
	f := newFleet(t, 1)
	reached, release := make(chan struct{}), make(chan struct{})
	hook := func() {
		f.cp.admission.Store(nil)
		close(reached)
		<-release
	}
	f.cp.admission.Store(&hook)
	jobs := f.gh.enqueue(1)
	<-reached
	f.gh.cancel(jobs[0])
	close(release)
	f.eventually("idle runner registered", func() bool { return f.cp.live() == 1 })
	f.cp.advance(time.Minute) // the next GitHub registration check is due
	f.idle()
	if n := f.listener.unexpectedExits(); n != 0 {
		t.Errorf("listener exited %d times", n)
	}
}

// idleRunner leaves one runner without a job, by cancelling the job it was
// requested for, and calls onRemoval when the listener asks GitHub to remove it.
func (f *fleet) idleRunner(onRemoval *func(id int64), hook func(id int64)) {
	f.t.Helper()
	f.gh.view(func() { *onRemoval = hook })
	reached, release := make(chan struct{}), make(chan struct{})
	admission := func() {
		f.cp.admission.Store(nil)
		close(reached)
		<-release
	}
	f.cp.admission.Store(&admission)
	jobs := f.gh.enqueue(1)
	<-reached
	f.gh.cancel(jobs[0])
	close(release)
	f.eventually("idle runner registered", func() bool { return f.cp.live() == 1 })
	f.cp.advance(time.Minute) // the next GitHub registration check is due
}

// GitHub assigns a job to an idle runner that the listener is about to remove.
// The runner must keep running, with no minimum of idle runners configured.
func TestJobAssignedDuringScaleDown(t *testing.T) {
	f := newFleet(t, 1)
	job := make(chan *fakeJob, 1)
	f.idleRunner(&f.gh.beforeRemoval, func(int64) {
		j := f.gh.enqueue(1)[0]
		f.gh.view(func() { j.state = jobAssigned })
		for f.gh.countJobs([]*fakeJob{j}, jobRunning) == 0 && t.Context().Err() == nil {
			time.Sleep(time.Millisecond)
		}
		job <- j
	})
	var jobs []*fakeJob
	select {
	case j := <-job:
		jobs = append(jobs, j)
	case <-time.After(settle):
		t.Fatalf("the idle runner was not removed\n%s", f.describe())
	}
	time.Sleep(time.Second) // long enough for a stop to reach the host
	if f.machines[0].count() != 1 {
		t.Fatalf("the runner was stopped during its job\n%s", f.describe())
	}
	f.gh.finish(jobs...)
	f.completed(jobs)
	f.wantResults(jobs, "succeeded")
	f.idle()
	if n := f.listener.unexpectedExits(); n != 0 {
		t.Errorf("listener exited %d times", n)
	}
}

// A whole job runs on an idle runner just before the listener asks GitHub to
// remove it. GitHub answers that the runner is gone, while the messages about
// the job still wait. The job must be recorded, not an idle removal.
func TestJobEndsDuringScaleDown(t *testing.T) {
	for _, killed := range []bool{false, true} {
		t.Run(fmt.Sprintf("listener killed=%v", killed), func(t *testing.T) {
			f := newFleet(t, 1)
			ended := make(chan *fakeJob, 1)
			f.idleRunner(&f.gh.beforeRemoval, func(int64) {
				j := f.gh.enqueue(1)[0]
				f.gh.finish(j)
				f.gh.view(func() { j.state = jobAssigned })
				for f.gh.countJobs([]*fakeJob{j}, jobCompleted) == 0 && t.Context().Err() == nil {
					time.Sleep(time.Millisecond)
				}
				if killed {
					f.listener.stop(syscall.SIGKILL)
					f.gh.expireSession()
				}
				ended <- j
			})
			var jobs []*fakeJob
			select {
			case j := <-ended:
				jobs = append(jobs, j)
			case <-time.After(settle):
				t.Fatalf("the idle runner was not removed\n%s", f.describe())
			}
			if killed {
				f.listener.start()
			}
			f.completed(jobs)
			f.wantResults(jobs, "succeeded")
			f.idle()
			// The start was handled too late, or ignored.
			f.eventually("the job's times", func() bool {
				for _, w := range f.cp.workers() {
					if w.JobID != "" {
						return w.StartedAtEstimated && !w.StartedAt.Before(w.CreatedAt) && w.StartedAt.Before(w.CompletedAt)
					}
				}
				return false
			})
		})
	}
}

// The listener dies after GitHub removed an idle runner and before the control
// plane heard about it. The slot must be free for the next job.
func TestListenerKilledDuringScaleDown(t *testing.T) {
	f := newFleet(t, 1)
	killed := make(chan struct{})
	f.idleRunner(&f.gh.afterRemoval, func(int64) {
		f.listener.stop(syscall.SIGKILL)
		f.gh.expireSession() // GitHub frees a dead listener's session later
		close(killed)
	})
	select {
	case <-killed:
	case <-time.After(settle):
		t.Fatalf("the idle runner was not removed\n%s", f.describe())
	}
	f.listener.start()
	jobs := f.gh.enqueue(1)
	f.gh.finish(jobs...)
	f.completed(jobs)
	f.wantResults(jobs, "succeeded")
	f.idle()
}

// A host dies after its runner was requested but before that runner took a job.
// After 10 minutes, long before the host-lost threshold, the job must run on
// the other host. When the lost host returns, its container is deleted.
func TestHostLossBeforeAssignment(t *testing.T) {
	f := newFleet(t, 1, 1)
	for _, m := range f.machines {
		m.mu.Lock()
		m.stallStarts = true
		m.mu.Unlock()
	}
	jobs := f.gh.enqueue(1)
	f.eventually("a runner to be registering", func() bool {
		w := f.cp.workers()
		return len(w) == 1 && w[0].State == core.WorkerRegistering
	})
	lost, other := f.machines[0], f.machines[1]
	if lost.count() == 0 {
		lost, other = other, lost
	}
	other.mu.Lock()
	other.stallStarts = false
	// Several reconciler passes see the replacement before its container exists.
	other.slowCreates = 500 * time.Millisecond
	other.mu.Unlock()
	id := lost.hostID()
	lost.powerOff()
	f.eventually("lost host offline", func() bool { return f.cp.host(id).State == core.HostOffline })
	f.cp.loseFor(id, 10*time.Minute)
	f.gh.finish(jobs...)
	f.completed(jobs)
	f.wantResults(jobs, "succeeded")
	if n := other.creates(); n != 1 {
		t.Errorf("the other host created %d containers, want 1\n%s", n, f.describe())
	}
	if n := lost.count(); n != 1 {
		t.Errorf("the lost host has %d containers, want its leftover", n)
	}
	lost.startAgent()
	f.idle()
	if n := lost.creates(); n != 1 {
		t.Errorf("the lost host created %d containers, want 1\n%s", n, f.describe())
	}
}

// GitHub reports a job started, and then finished, before the host has reported
// that it created the container.
func TestJobRunsBeforeCreateIsReported(t *testing.T) {
	f := newFleet(t, 1)
	host, release := f.machines[0], make(chan struct{})
	host.mu.Lock()
	host.holdCreates = release
	host.mu.Unlock()
	var once sync.Once
	defer once.Do(func() { close(release) })
	jobs := f.gh.enqueue(1)
	f.gh.finish(jobs...)
	f.completed(jobs)
	f.eventually("the job's events to be accepted", func() bool {
		clean := false
		f.gh.view(func() { clean = len(f.gh.queue) == 0 })
		return clean
	})
	once.Do(func() { close(release) })
	f.wantResults(jobs, "succeeded")
	f.idle()
	if n := f.listener.unexpectedExits(); n != 0 {
		t.Errorf("listener exited %d times", n)
	}
}

// The agent stops after it created the container and before it reported that,
// and the job finishes meanwhile. The returning agent must remove the container,
// without waiting for the one-minute lease of the stopped agent.
func TestAgentLostBeforeCreateIsReported(t *testing.T) {
	f := newFleet(t, 1)
	host := f.machines[0]
	host.mu.Lock()
	host.holdCreates = make(chan struct{})
	host.mu.Unlock()
	jobs := f.gh.enqueue(1)
	f.running(jobs, 1)
	host.partition()
	f.gh.finish(jobs...)
	f.completed(jobs)
	host.mu.Lock()
	host.holdCreates = nil
	host.mu.Unlock()
	restarted := time.Now()
	host.startAgent()
	f.wantResults(jobs, "succeeded")
	f.idle()
	if d := time.Since(restarted); d > 40*time.Second {
		t.Errorf("cleaned up %v after the agent returned", d)
	}
	if n := host.creates(); n != 1 {
		t.Errorf("created %d containers for 1 job", n)
	}
	if n := f.listener.unexpectedExits(); n != 0 {
		t.Errorf("listener exited %d times", n)
	}
}
