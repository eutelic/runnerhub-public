package core

import (
	"strings"
	"testing"
	"time"
)

var refusalNow = time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)

const oldImage, newImage = "ghcr.io/actions/actions-runner:2.337.0", "ghcr.io/actions/actions-runner:2.339.1"

// refusedRun is a worker that GitHub refused, already cleaned up.
func refusedRun(image string, ago time.Duration) Worker {
	return Worker{PoolID: "a", HostID: "h", Image: image, Isolation: IsolationContainerTrusted, State: WorkerDeleted, RefusedRunnerVersion: "2.337.0",
		CreatedAt: refusalNow.Add(-ago - 10*time.Second), FailedAt: refusalNow.Add(-ago)}
}

func refusedRuns(ago time.Duration) []Worker {
	return []Worker{refusedRun(oldImage, ago), refusedRun(oldImage, ago+time.Second), refusedRun(oldImage, ago+2*time.Second)}
}

func blockedAt(workers []Worker, image string, now time.Time) string {
	return RunnerRefusals(workers, now)[RunnerImageSource(image)].Blocked(now)
}

func TestRunnerRefusalsHoldOneImage(t *testing.T) {
	workers := refusedRuns(time.Minute)
	if got := blockedAt(workers[:2], oldImage, refusalNow); got != "" {
		t.Fatalf("two refusals already hold the image: %s", got)
	}
	workers[0].PoolID = "b" // Pools share the image.
	if got := blockedAt(workers, oldImage, refusalNow); !strings.Contains(got, "2.337.0") || !strings.Contains(got, "next test at 26 Dec 12:29 UTC") {
		t.Fatalf("%q, want a hold with the next test's date and time", got)
	}
	if got := blockedAt(workers, newImage, refusalNow); got != "" {
		t.Fatalf("another image is held: %s", got)
	}
}

func TestRunnerRefusalRetriesWithOneWorker(t *testing.T) {
	workers := refusedRuns(RunnerRefusalRetry)
	if got := blockedAt(workers, oldImage, refusalNow); got != "" {
		t.Fatalf("no retry after %s: %s", RunnerRefusalRetry, got)
	}
	test := Worker{Image: oldImage, Isolation: IsolationContainerTrusted, State: WorkerRegistering, CreatedAt: refusalNow.Add(-2 * time.Minute),
		RegistrationStartedAt: refusalNow.Add(-100 * time.Second), ProviderSeenAt: refusalNow.Add(-90 * time.Second)}
	with := func(change func(*Worker)) []Worker {
		w := test
		change(&w)
		return append(workers[:3:3], w)
	}
	if got := blockedAt(with(func(*Worker) {}), oldImage, refusalNow); !strings.Contains(got, "one worker is testing") {
		t.Fatalf("a second worker may start during the test: %q", got)
	}
	if got := blockedAt(append(workers[:3:3], refusedRun(oldImage, time.Second)), oldImage, refusalNow); !strings.Contains(got, "next test at") {
		t.Fatalf("a failed test does not restart the wait: %q", got)
	}
	for name, tc := range map[string]struct {
		change   func(*Worker)
		accepted bool
	}{
		"alive":        {func(w *Worker) { w.State, w.ProviderSeenAt = WorkerReady, refusalNow }, true},
		"job started":  {func(w *Worker) { w.State, w.StartedAt = WorkerBusy, refusalNow }, true},
		"retired idle": {func(w *Worker) { w.State, w.JobResult, w.CompletedAt = WorkerDeleted, "idle-removed", refusalNow }, true},
		// An older agent reports a refusal as a clean exit. Seen late, it looks like
		// a runner that lived long.
		"late clean exit": {func(w *Worker) { w.State, w.ProviderSeenAt, w.CompletedAt = WorkerDeleted, refusalNow, refusalNow }, false},
	} {
		if got := RunnerRefusals(with(tc.change), refusalNow); (len(got) == 0) != tc.accepted {
			t.Errorf("%s: %+v, want accepted=%t", name, got, tc.accepted)
		}
	}
}

// Refusals recorded while the clock was a month ahead must not hold the image
// for a month once it is corrected, or hide newer refusals.
func TestRunnerRefusalsIgnoreTheFuture(t *testing.T) {
	future := refusedRuns(-30 * 24 * time.Hour)
	accepted := Worker{Image: oldImage, Isolation: IsolationContainerTrusted, State: WorkerDeleted, JobResult: "succeeded", CreatedAt: refusalNow.Add(24 * time.Hour)}
	future = append(future, accepted)
	if got := RunnerRefusals(future, refusalNow); len(got) != 0 {
		t.Fatalf("future refusals count: %+v", got)
	}
	if got := blockedAt(append(future, refusedRuns(time.Minute)...), oldImage, refusalNow); !strings.Contains(got, "26 Dec 12:29") {
		t.Fatalf("new refusals do not hold: %q", got)
	}
}

// One outdated host must not hold a pool that has a good one.
func TestHoldRefusedRunnersSkipsOnlyThatHost(t *testing.T) {
	workers := refusedRuns(time.Minute)
	for i := range workers {
		workers[i].HostID, workers[i].Isolation = "old", IsolationHostPersistent
	}
	workers = append(workers, Worker{HostID: "good", Isolation: IsolationHostPersistent, State: WorkerBusy, StartedAt: refusalNow, CreatedAt: refusalNow.Add(-time.Hour)})
	hosts := []Host{{ID: "good"}, {ID: "old"}}
	HoldRefusedRunners(hosts, workers, refusalNow)
	if len(hosts[0].HeldRunners) != 0 || len(hosts[1].HeldRunners) != 1 || !strings.Contains(hosts[1].HeldRunners[IsolationHostPersistent], "the runner on this host") {
		t.Fatalf("good=%v old=%v", hosts[0].HeldRunners, hosts[1].HeldRunners)
	}
	HoldRefusedRunners(hosts, workers, refusalNow.Add(RunnerRefusalRetry))
	if len(hosts[1].HeldRunners) != 0 {
		t.Fatalf("no retry: %v", hosts[1].HeldRunners)
	}
	// An image is held for its pools, not on the host.
	HoldRefusedRunners(hosts, refusedRuns(time.Minute), refusalNow)
	if len(hosts[0].HeldRunners)+len(hosts[1].HeldRunners) != 0 {
		t.Fatalf("an image holds a host: %+v", hosts)
	}
}

// A job whose result is missing counts as success, so it also shows that GitHub
// accepted the runner. A recorded refusal stays one, whatever else is known.
func TestMissingResultAndRunnerRefusal(t *testing.T) {
	ended := Worker{Image: oldImage, Isolation: IsolationContainerTrusted, State: WorkerDeleted, JobID: "1",
		CreatedAt: refusalNow.Add(-30 * time.Second), CompletedAt: refusalNow}
	for _, result := range []string{"", "completed", "succeeded"} {
		ended.JobResult = result
		if got := RunnerRefusals(append(refusedRuns(time.Minute), ended), refusalNow); len(got) != 0 {
			t.Errorf("result %q: a runner that did a job counts as refused: %+v", result, got)
		}
		refused := ended
		refused.RefusedRunnerVersion, refused.FailedAt = "2.337.0", refusalNow
		if got := blockedAt(append(refusedRuns(time.Minute)[:2], refused), oldImage, refusalNow); got == "" {
			t.Errorf("result %q: a refused runner counts as accepted", result)
		}
	}
}
