//go:build failuretest

package failure

import (
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/core"
)

// The control plane is down for 3 hours, longer than the host-lost threshold,
// with two jobs running on each of two hosts. One host returns with a job still
// running and one finished. The other never returns.
func TestControlPlaneDownLongerThanHostLostThreshold(t *testing.T) {
	f := newFleet(t, 2, 2)
	jobs := f.gh.enqueue(4)
	f.running(jobs, 4)
	f.reported()
	f.eventually("the started jobs to be recorded", func() bool {
		busy := 0
		for _, w := range f.cp.workers() {
			if w.State == core.WorkerBusy && w.JobID != "" {
				busy++
			}
		}
		return busy == 4
	})
	dead := f.machines[1]
	returningID, deadID := f.machines[0].hostID(), dead.hostID()
	hostOf := map[string]string{}
	for _, w := range f.cp.workers() {
		hostOf[w.RunnerName] = w.HostID
	}
	var kept []*fakeJob
	f.gh.view(func() {
		for _, j := range jobs {
			if hostOf[j.runner] == returningID {
				kept = append(kept, j)
			}
		}
	})
	if len(kept) != 2 {
		t.Fatalf("%d jobs on the returning host, want 2", len(kept))
	}
	finished, running := kept[:1], kept[1:]

	f.cp.stop()
	f.gh.finish(finished...)
	f.completed(finished)
	dead.powerOff()
	f.cp.wasDownFor(3 * time.Hour)
	f.cp.start()

	worker := func(j *fakeJob) core.Worker {
		for _, w := range f.cp.workers() {
			if w.RunnerName == j.runner {
				return w
			}
		}
		t.Fatalf("no worker for %s", j.name)
		return core.Worker{}
	}
	// The finished job is noticed as soon as the host is back.
	f.eventually("the job that finished meanwhile to be recorded and removed", func() bool {
		w := worker(finished[0])
		return w.State == core.WorkerDeleted && w.JobResult == "succeeded"
	})
	f.eventually("the silent host to be offline", func() bool { return f.cp.host(deadID).State == core.HostOffline })
	time.Sleep(time.Second) // about ten more passes
	if w := worker(running[0]); w.State != core.WorkerBusy {
		t.Errorf("running job's worker is %s (%q)", w.State, w.FailureReason)
	}
	for _, id := range []string{returningID, deadID} {
		if n := len(f.cp.host(id).PendingLostCleanup); n != 0 {
			t.Errorf("%d workers of %s quarantined after the restart", n, f.cp.host(id).Name)
		}
	}

	// Commands can arrive before the first heartbeat, which alone marks a host
	// as seen.
	f.eventually("the returned host to be online", func() bool { return f.cp.host(returningID).State == core.HostOnline })

	// The control plane then listens for the whole threshold without hearing
	// from the dead host.
	f.cp.loseForGood(deadID)
	f.eventually("the dead host's workers to be released", func() bool { return len(f.cp.host(deadID).PendingLostCleanup) == 2 })
	if n := len(f.cp.host(returningID).PendingLostCleanup); n != 0 {
		t.Errorf("%d workers quarantined on the returned host", n)
	}
	f.gh.finish(running...)
	f.completed(kept)
	f.wantResults(kept, "succeeded")
	f.gh.failLostJobs()
	// A job assigned to a spare runner while it is being removed would be lost
	// with it, which is not what this test is about.
	f.eventually("spare runners to be removed", func() bool {
		registered := 0
		f.gh.view(func() { registered = len(f.gh.runners) })
		return registered == 0 && f.cp.live() == 0
	})

	// The returned host still has both its slots; the other host is gone.
	more := f.gh.enqueue(2)
	f.running(more, 2)
	f.gh.finish(more...)
	f.completed(more)
	f.wantResults(more, "succeeded")
	f.eventually("workers to drain", func() bool { return f.cp.live() == 0 })
}
