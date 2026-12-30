package core

import (
	"testing"
	"time"
)

func TestHoldFailedStartsRequiresThreeRecentUnexplainedExits(t *testing.T) {
	now := time.Now().UTC()
	zero := 0
	exit := func(ago time.Duration) Worker {
		at := now.Add(-ago)
		return Worker{HostID: "host", PoolID: "pool", Image: "image", Isolation: IsolationContainerDinD,
			GitHubRunnerID: 1, RegistrationStartedAt: at.Add(-4 * time.Second), FailedAt: at, ProviderExitCode: &zero}
	}
	held := func(workers ...Worker) bool {
		hosts := []Host{{ID: "host"}}
		HoldFailedStarts(hosts, workers, now)
		return len(hosts[0].RunnerStartRetries) != 0
	}
	crash, killed := 1, 137
	first, second, last := exit(610*time.Second), exit(55*time.Second), exit(40*time.Second)
	if !held(second, last, first) {
		t.Fatal("lost the start of the ten-minute window during the retry delay")
	}
	crashed := last
	crashed.ProviderExitCode = &crash
	if !held(first, second, crashed) {
		t.Fatal("a runner that exits with an error did not count")
	}
	notCreated := func(ago time.Duration) Worker {
		at := now.Add(-ago)
		return Worker{HostID: "host", PoolID: "pool", Image: "ignored", Isolation: IsolationMicroVM, CreateFailed: true, FailedAt: at}
	}
	if !held(notCreated(20*time.Second), notCreated(10*time.Second), notCreated(0)) || held(notCreated(20*time.Second), notCreated(0)) {
		t.Fatal("want a delay after three failed creates")
	}
	if held(notCreated(20*time.Second), notCreated(3*time.Second), notCreated(time.Second), notCreated(0)) {
		t.Fatal("several failures at the same moment counted as several attempts")
	}
	if !held(notCreated(8*time.Minute), notCreated(4*time.Minute), notCreated(0)) {
		t.Fatal("creates that take minutes to fail did not count")
	}
	hanging := notCreated(time.Second)
	hanging.ImagePullTimedOut = true
	registeredLater := hanging
	registeredLater.CreateFailed, registeredLater.FailedAt, registeredLater.RegisteredAt = false, time.Time{}, now
	if !held(hanging) || held(hanging, registeredLater) {
		t.Fatal("one image download that timed out must cause a delay until a runner registers")
	}
	for name, change := range map[string]func(*Worker){
		"job":             func(w *Worker) { w.JobID = "job" },
		"refusal":         func(w *Worker) { w.RefusedRunnerVersion = "2.337.0" },
		"unrelated exit":  func(w *Worker) { w.ProviderExitCode = nil },
		"killed":          func(w *Worker) { w.ProviderExitCode = &killed },
		"slow failure":    func(w *Worker) { w.RegistrationStartedAt = now.Add(-3 * time.Minute) },
		"future":          func(w *Worker) { w.FailedAt = now.Add(time.Second) },
		"other host":      func(w *Worker) { w.HostID = "other" },
		"other isolation": func(w *Worker) { w.Isolation = IsolationContainerTrusted },
	} {
		w := last
		change(&w)
		if held(first, second, w) {
			t.Errorf("%s counted toward a delay", name)
		}
	}
	registered := last
	registered.RegisteredAt = now.Add(-50 * time.Second)
	if held(last, first, registered, second) {
		t.Fatal("a successful registration did not clear earlier exits")
	}
}

func TestRunnerStartLoopsFollowRetriesAcrossSlowCreates(t *testing.T) {
	now := time.Now().UTC()
	var workers []Worker
	for i := range 3 {
		at := now.Add(-time.Minute - time.Duration(i)*9*time.Minute)
		workers = append(workers, Worker{HostID: "host", PoolID: "pool", CreatedAt: at.Add(-8 * time.Minute),
			FailedAt: at, CreateFailed: true, ImagePullTimedOut: true})
	}
	loops := RunnerStartLoops(workers, now)
	if len(loops) != 1 || !loops[0].Since.Equal(workers[2].FailedAt) || loops[0].Latest != &workers[0] {
		t.Fatalf("lost a slow retry between pauses: %+v", loops)
	}
	// A successful registration should clear the warning. Waiting for a
	// replacement image to download must not resolve and reopen it each time.
	retry := Worker{HostID: "host", PoolID: "pool", CreatedAt: now, State: WorkerProvisioning}
	if len(RunnerStartLoops(append(workers, retry), now.Add(7*time.Minute))) != 1 {
		t.Fatal("lost an ongoing retry while its image was still downloading")
	}
	retry.HostID = "other"
	if len(RunnerStartLoops(append(workers, retry), now.Add(7*time.Minute))) != 0 {
		t.Fatal("an unrelated download extended the alert")
	}
	if len(RunnerStartLoops(workers[:1], now)) != 0 || len(RunnerStartLoops(workers, now.Add(10*time.Minute))) != 0 {
		t.Fatal("one pause or an old loop is not ongoing trouble")
	}
}
