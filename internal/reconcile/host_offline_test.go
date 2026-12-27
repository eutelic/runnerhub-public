package reconcile

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"testing/synctest"
	"time"

	"github.com/eutelic/runnerhub/internal/agent"
	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/githubrunner"
	"github.com/eutelic/runnerhub/internal/provider"
	"github.com/eutelic/runnerhub/internal/scheduler"
	"github.com/eutelic/runnerhub/internal/store"
	"github.com/eutelic/runnerhub/internal/store/storetest"
)

// deadHostGH reports every runner as offline and idle unless told otherwise.
type deadHostGH struct {
	githubrunner.Backend
	status  string
	busy    bool
	name    string
	online  map[int64]bool
	getErr  error
	gone    map[int64]bool
	deletes []int64
	scopes  []core.GitHubScope // of the deletions
	// deleting runs before a deletion. Its error is the answer, and the
	// registration then stays.
	deleting func(ctx context.Context, id int64) error
}

func (g *deadHostGH) GetRunner(_ context.Context, _ core.GitHubScope, id int64) (githubrunner.Runner, error) {
	if g.getErr != nil {
		return githubrunner.Runner{}, g.getErr
	}
	if g.gone[id] {
		return githubrunner.Runner{}, githubrunner.ErrNotFound
	}
	runner := githubrunner.Runner{ID: id, Name: fmt.Sprintf("runner-%d", id), Status: "offline", Busy: g.busy}
	if g.status != "" {
		runner.Status = g.status
	}
	if g.online[id] {
		runner.Status = "online"
	}
	if g.name != "" {
		runner.Name = g.name
	}
	return runner, nil
}

func (g *deadHostGH) DeleteRunner(ctx context.Context, scope core.GitHubScope, id int64) error {
	g.deletes, g.scopes = append(g.deletes, id), append(g.scopes, scope)
	if g.deleting != nil {
		if err := g.deleting(ctx, id); err != nil {
			return err
		}
	}
	if g.gone[id] {
		return githubrunner.ErrNotFound
	}
	if g.gone == nil {
		g.gone = map[int64]bool{}
	}
	g.gone[id] = true
	return nil
}

func unassignedWorker(id int64, now time.Time) core.Worker {
	return core.Worker{ID: fmt.Sprintf("w-%d", id), HostID: "A", PoolID: "p", ProviderID: "docker", ProviderHandle: fmt.Sprintf("c-%d", id),
		RunnerName: fmt.Sprintf("runner-%d", id), GitHubRunnerID: id, GitHubRunnerOffline: true, State: core.WorkerReady,
		Resources: core.Resources{CPUMillis: 1000}, CreatedAt: now.Add(-time.Hour), RegistrationStartedAt: now.Add(-time.Hour), UpdatedAt: now.Add(-time.Hour)}
}

// deadHost is host A, last seen the given time ago by a control plane that has
// listened for a day.
func deadHost(t *testing.T, unseen time.Duration, workers ...core.Worker) (*store.SQLite, *Reconciler, *deadHostGH, *time.Time) {
	t.Helper()
	st, hub, _ := newTestHub(t)
	now := time.Now().UTC()
	storetest.Listened(t, st, now, 24*time.Hour)
	if err := st.UpsertHost(t.Context(), core.Host{ID: "A", Provider: "docker", State: core.HostOffline, LastSeenAt: now.Add(-unseen), Capacity: core.Resources{CPUMillis: 8000}}); err != nil {
		t.Fatal(err)
	}
	for _, w := range workers {
		if err := st.UpsertWorker(t.Context(), w); err != nil {
			t.Fatal(err)
		}
	}
	gh := &deadHostGH{}
	return st, &Reconciler{Store: st, Hub: hub, GitHub: gh, Now: func() time.Time { return now }}, gh, &now
}

func returns(t *testing.T, r *Reconciler) {
	t.Helper()
	if err := r.Hub.Heartbeat(t.Context(), agent.Heartbeat{HostID: "A", Capabilities: provider.Capabilities{Provider: "docker"}}); err != nil {
		t.Fatal(err)
	}
}

func wantReleased(t *testing.T, st *store.SQLite, id string) core.Worker {
	t.Helper()
	w := wantWorker(t, st, id, core.WorkerCleanupPending, 0)
	if !w.GitHubDeregistered || w.GitHubDeregistrationRetry != nil || w.ProviderHandle == "" {
		t.Fatalf("incomplete release: %+v", w)
	}
	if scheduler.CountsTowardPoolConcurrency(w.State) || !scheduler.OccupiesHostResources(w) {
		t.Fatalf("a released worker must free its pool slot and keep its host reservation: %+v", w)
	}
	return w
}

// cleansUp checks that a returned host is told to delete the one container and
// nothing else, and that nothing stays reserved.
func cleansUp(t *testing.T, st *store.SQLite, r *Reconciler, id, handle string) {
	t.Helper()
	deleted := false
	for _, c := range r.Hub.Next("A") {
		switch {
		case c.Type == agent.CommandInspect:
		case c.Type == agent.CommandDelete && c.WorkerID == id && c.Handle.ProviderID == handle && !deleted:
			deleted = true
			if err := r.Hub.HandleResult(t.Context(), "A", agent.CommandResult{CommandID: c.ID, WorkerID: id, OK: true}); err != nil {
				t.Fatal(err)
			}
		default:
			t.Fatalf("unexpected command for the returned host: %+v", c)
		}
	}
	if !deleted {
		t.Fatal("the returned host was not told to delete the leftover container")
	}
	if w := wantWorker(t, st, id, core.WorkerDeleted, 0); scheduler.OccupiesHostResources(w) {
		t.Fatalf("still reserved: %+v", w)
	}
}

func TestUnassignedWorkerOfOfflineHostIsReleased(t *testing.T) {
	for _, state := range []core.WorkerState{core.WorkerRegistering, core.WorkerReady} {
		t.Run(string(state), func(t *testing.T) {
			idle, busy := unassignedWorker(1, time.Now()), unassignedWorker(2, time.Now())
			idle.State = state
			busy.State, busy.JobID, busy.StartedAt = core.WorkerBusy, "7", time.Now().Add(-30*time.Minute)
			st, r, gh, clock := deadHost(t, 10*time.Minute, idle, busy)
			if err := r.Hub.Enqueue("A", agent.Command{ID: "c-old", Type: agent.CommandInspect, WorkerID: "w-2", Provider: "docker", Handle: &provider.WorkerHandle{HostID: "A", ProviderID: "c-2"}}); err != nil {
				t.Fatal(err)
			}
			pass(t, r)
			w := wantReleased(t, st, "w-1")
			if len(gh.deletes) != 1 || gh.deletes[0] != 1 || w.FailureReason != core.HostLostReason || countAudit(t, st, "unassigned_worker_released") != 1 {
				t.Fatalf("deletes %v, worker %+v", gh.deletes, w)
			}
			wantWorker(t, st, "w-2", core.WorkerBusy, 0)
			if c, err := st.GetCommand(t.Context(), "c-old"); err != nil || !c.AckedAt.IsZero() {
				t.Fatalf("another worker's command expired: %+v (%v)", c, err)
			}
			pass(t, r)
			if len(gh.deletes) != 1 || countAudit(t, st, "unassigned_worker_released") != 1 {
				t.Fatalf("released twice: deletes %v", gh.deletes)
			}

			// If the host stays away, both workers follow the host-lost rule.
			*clock = clock.Add(2 * time.Hour)
			storetest.Listened(t, st, *clock, 2*time.Hour)
			pass(t, r)
			wantWorker(t, st, "w-1", core.WorkerDeleted, 2)
			wantWorker(t, st, "w-2", core.WorkerDeleted, 2)
		})
	}
}

func TestHostReturningAfterReleaseDeletesLeftover(t *testing.T) {
	busy := unassignedWorker(2, time.Now())
	busy.State, busy.JobID, busy.StartedAt = core.WorkerBusy, "7", time.Now().Add(-30*time.Minute)
	st, r, _, _ := deadHost(t, 11*time.Minute, unassignedWorker(1, time.Now()), busy)
	pass(t, r)
	wantReleased(t, st, "w-1")
	returns(t, r)
	pass(t, r)
	cleansUp(t, st, r, "w-1", "c-1")
	wantWorker(t, st, "w-2", core.WorkerBusy, 0)
}

func TestUnassignedWorkerIsKept(t *testing.T) {
	now := time.Now().UTC()
	for name, tc := range map[string]struct {
		unseen  time.Duration
		deletes int
		change  func(*core.Worker, *deadHostGH)
	}{
		"host seen recently":   {unseen: 9*time.Minute + 50*time.Second},
		"job recorded":         {change: func(w *core.Worker, _ *deadHostGH) { w.JobID = "7" }},
		"job queued":           {change: func(w *core.Worker, _ *deadHostGH) { w.QueuedAt = now }},
		"online at GitHub":     {change: func(_ *core.Worker, g *deadHostGH) { g.status = "online" }},
		"unknown status":       {change: func(_ *core.Worker, g *deadHostGH) { g.status = "unknown" }},
		"busy at GitHub":       {change: func(_ *core.Worker, g *deadHostGH) { g.busy = true }},
		"another runner":       {change: func(_ *core.Worker, g *deadHostGH) { g.name = "other" }},
		"GitHub unreachable":   {change: func(_ *core.Worker, g *deadHostGH) { g.getErr = errors.New("503") }},
		"no registration":      {change: func(w *core.Worker, _ *deadHostGH) { w.GitHubRunnerID = 0 }},
		"container not known":  {change: func(w *core.Worker, _ *deadHostGH) { w.ProviderHandle = "" }},
		"deletion not allowed": {deletes: 1, change: func(_ *core.Worker, g *deadHostGH) { g.deleting = refuse }},
	} {
		t.Run(name, func(t *testing.T) {
			w := unassignedWorker(1, now)
			if tc.unseen == 0 {
				tc.unseen = time.Hour
			}
			st, r, gh, clock := deadHost(t, tc.unseen)
			if tc.change != nil {
				tc.change(&w, gh)
			}
			if err := st.UpsertWorker(t.Context(), w); err != nil {
				t.Fatal(err)
			}
			pass(t, r)
			got, err := st.GetWorker(t.Context(), w.ID)
			if err != nil || !scheduler.CountsTowardPoolConcurrency(got.State) || got.GitHubDeregistered || len(gh.deletes) != tc.deletes {
				t.Fatalf("deletes %v, worker %+v (%v)", gh.deletes, got, err)
			}
			*clock = clock.Add(2 * time.Hour)
			storetest.Listened(t, st, *clock, 2*time.Hour)
			pass(t, r)
			wantWorker(t, st, w.ID, core.WorkerDeleted, 1)
		})
	}
}

func refuse(context.Context, int64) error {
	return githubrunner.ErrRemovalRefused
}

func TestUnassignedWorkerIsKeptAfterDowntime(t *testing.T) {
	st, r, gh, clock := deadHost(t, 0, unassignedWorker(1, time.Now()))
	*clock = clock.Add(3 * time.Hour)
	storetest.Listened(t, st, *clock, 9*time.Minute)
	pass(t, r)
	wantWorker(t, st, "w-1", core.WorkerReady, 0)
	if len(gh.deletes) != 0 {
		t.Fatalf("deleted %v after listening for 9 minutes", gh.deletes)
	}
	*clock = clock.Add(2 * time.Minute)
	storetest.Listened(t, st, *clock, 2*time.Minute)
	pass(t, r)
	wantReleased(t, st, "w-1")
}

// A failed deletion is tried again, with increasing delays. A refused one is
// not, because the runner may have been given a job.
func TestFailedDeletionIsRetriedUnlessRefused(t *testing.T) {
	st, r, gh, clock := deadHost(t, 10*time.Minute, unassignedWorker(1, time.Now()))
	gh.deleting = func(context.Context, int64) error { return errors.New("502") }
	later := func(d time.Duration) {
		*clock = clock.Add(d)
		storetest.Listened(t, st, *clock, d)
		pass(t, r)
	}
	for range 8 {
		later(2 * time.Minute)
	}
	if n := len(gh.deletes); n < 3 || n > 6 {
		t.Fatalf("asked %d times in 16 minutes", n)
	}
	gh.deleting, gh.deletes = refuse, nil
	later(30 * time.Minute)
	gh.deleting = nil
	later(35 * time.Minute)
	if wantWorker(t, st, "w-1", core.WorkerReady, 0); len(gh.deletes) != 1 {
		t.Fatalf("asked again after a refusal: %v", gh.deletes)
	}
	// Seen online without a job, the runner is known to be unassigned again.
	gh.status = "online"
	later(3 * time.Minute)
	gh.status = "offline"
	later(3 * time.Minute)
	wantReleased(t, st, "w-1")
}

func TestHostReturnsDuringDeletion(t *testing.T) {
	st, r, gh, _ := deadHost(t, time.Hour, unassignedWorker(1, time.Now()))
	gh.deleting = func(context.Context, int64) error { returns(t, r); return nil }
	pass(t, r)
	// The release is refused because the host is back. Its runner has lost its
	// registration, though, so it is replaced in the next pass.
	if w := wantWorker(t, st, "w-1", core.WorkerReady, 0); !w.GitHubDeregistered || w.ReadyIdle() {
		t.Fatalf("deletion was not recorded: %+v", w)
	}
	pass(t, r)
	cleansUp(t, st, r, "w-1", "c-1")
}

// If GitHub deletes a runner that has just been given a job after all, the
// worker's job evidence wins and the host-lost rule applies.
func TestJobStartsDuringDeletion(t *testing.T) {
	st, r, gh, clock := deadHost(t, time.Hour, unassignedWorker(1, time.Now()))
	gh.deleting = func(ctx context.Context, _ int64) error {
		w, err := st.GetWorker(ctx, "w-1")
		if err != nil {
			return err
		}
		w.State, w.JobID, w.WorkflowRunID, w.StartedAt = core.WorkerBusy, "7", 8, time.Now().UTC()
		return st.UpsertWorker(ctx, w)
	}
	pass(t, r)
	pass(t, r)
	if w := wantWorker(t, st, "w-1", core.WorkerBusy, 0); w.JobID != "7" {
		t.Fatalf("job was lost: %+v", w)
	}
	*clock = clock.Add(2 * time.Hour)
	storetest.Listened(t, st, *clock, 2*time.Hour)
	pass(t, r)
	wantWorker(t, st, "w-1", core.WorkerDeleted, 1)
}

func TestJobStartsDuringRefusedDeletion(t *testing.T) {
	st, r, gh, _ := deadHost(t, time.Hour, unassignedWorker(1, time.Now()))
	gh.deleting = func(ctx context.Context, _ int64) error {
		w, err := st.GetWorker(ctx, "w-1")
		if err != nil {
			t.Fatal(err)
		}
		w.State, w.JobID, w.WorkflowRunID, w.StartedAt = core.WorkerBusy, "7", 8, time.Now().UTC()
		if err := st.UpsertWorker(ctx, w); err != nil {
			t.Fatal(err)
		}
		return githubrunner.ErrRemovalRefused
	}
	pass(t, r)
	if w := wantWorker(t, st, "w-1", core.WorkerBusy, 0); w.GitHubDeregistrationRetry != nil || w.GitHubDeregistered {
		t.Fatalf("the attempt would delay a later removal: %+v", w.GitHubDeregistrationRetry)
	}
}

// The control plane stops after GitHub deleted the registration and before the
// release is saved, or the listener deletes the registration first.
func TestRestartBetweenDeletionAndRelease(t *testing.T) {
	st, r, gh, clock := deadHost(t, time.Hour, unassignedWorker(1, time.Now()))
	gh.deleting = func(context.Context, int64) error { gh.gone = map[int64]bool{1: true}; panic("crash") }
	func() {
		defer func() { _ = recover() }()
		pass(t, r)
	}()
	if w := wantWorker(t, st, "w-1", core.WorkerReady, 0); w.GitHubDeregistered || !gh.gone[1] {
		t.Fatalf("expected an unrecorded deletion: %+v", w)
	}
	gh.deleting = nil
	restarted := &Reconciler{Store: st, Hub: r.Hub, GitHub: gh, Now: func() time.Time { return *clock }}
	pass(t, restarted)
	// The deletion was not recorded, so the runner may have run a job.
	wantWorker(t, st, "w-1", core.WorkerReady, 0)
	*clock = clock.Add(runnerGoneGrace)
	storetest.Listened(t, st, *clock, runnerGoneGrace)
	pass(t, restarted)
	if w := wantWorker(t, st, "w-1", core.WorkerCleanupPending, 0); !scheduler.OccupiesHostResources(w) {
		t.Fatalf("lost its reservation: %+v", w)
	}
	returns(t, restarted)
	pass(t, restarted)
	cleansUp(t, st, restarted, "w-1", "c-1")
}

// Runners on a dead host must not hold up a pass for long, and each must get
// its turn well before the host-lost threshold, however many there are, even
// while no deletion is answered.
func TestEveryRunnerGetsItsTurn(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const workers = 100
		st, _, _ := newTestHub(t)
		start := time.Now().UTC()
		if err := st.UpsertHost(t.Context(), core.Host{ID: "A", Provider: "docker", State: core.HostOffline, LastSeenAt: start}); err != nil {
			t.Fatal(err)
		}
		for i := range int64(workers) {
			w := unassignedWorker(i+1, start)
			w.CreatedAt = w.CreatedAt.Add(time.Duration(i) * time.Second)
			if err := st.UpsertWorker(t.Context(), w); err != nil {
				t.Fatal(err)
			}
		}
		time.Sleep(10 * time.Minute)
		gh := &countingGH{deadHostGH: deadHostGH{deleting: func(ctx context.Context, _ int64) error { <-ctx.Done(); return ctx.Err() }}}
		r := &Reconciler{Store: st, GitHub: gh}
		storetest.Listened(t, st, time.Now(), 10*time.Minute)
		tried := map[int64]int{}
		first := time.Now()
		for time.Since(first) < 100*time.Minute {
			began := time.Now()
			pass(t, r)
			if took := time.Since(began); took > unassignedReleaseBudget {
				t.Fatalf("a pass took %s", took)
			}
			for _, id := range gh.deletes {
				tried[id]++
			}
			gh.deletes = nil
			if time.Since(first) > 35*time.Minute && len(tried) < workers {
				t.Fatalf("only %d of %d runners were tried in %s", len(tried), workers, time.Since(first))
			}
			time.Sleep(15 * time.Second)
			storetest.Listened(t, st, time.Now(), 0)
		}
		attempts := 0
		for id, n := range tried {
			attempts += n
			if n < 2 {
				t.Errorf("runner %d was tried %d times in 100 minutes", id, n)
			}
		}
		// Each idle runner is polled every 2 minutes, plus once per attempt.
		if limit := workers*51 + attempts; gh.gets > limit {
			t.Errorf("%d lookups, want at most %d", gh.gets, limit)
		}
	})
}

type countingGH struct {
	deadHostGH
	gets int
}

func (g *countingGH) GetRunner(ctx context.Context, s core.GitHubScope, id int64) (githubrunner.Runner, error) {
	g.gets++
	return g.deadHostGH.GetRunner(ctx, s, id)
}

// Slow deletions for a dead host must not delay the polls of other runners.
func TestReturnedHostIsPolledDuringSlowDeletions(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now().UTC()
		st, r, gh, _ := deadHost(t, time.Hour)
		r.Now = time.Now
		if err := st.UpsertHost(t.Context(), core.Host{ID: "B", Provider: "docker", State: core.HostOnline, LastSeenAt: start}); err != nil {
			t.Fatal(err)
		}
		for id := range int64(6) {
			w := unassignedWorker(id+1, start)
			if id == 0 { // The oldest, on the host that came back.
				w.HostID, w.CreatedAt = "B", w.CreatedAt.Add(-time.Hour)
			}
			if err := st.UpsertWorker(t.Context(), w); err != nil {
				t.Fatal(err)
			}
		}
		gh.online = map[int64]bool{1: true}
		gh.deleting = func(ctx context.Context, _ int64) error { <-ctx.Done(); return ctx.Err() }
		pass(t, r)
		if len(gh.deletes) == 0 || time.Since(start) < 15*time.Second {
			t.Fatalf("the pass did not use up its time: deletes %v in %s", gh.deletes, time.Since(start))
		}
		if w := wantWorker(t, st, "w-1", core.WorkerReady, 0); w.GitHubRunnerOffline {
			t.Fatal("the returned host's runner was not polled")
		}
	})
}

// lastCheck makes GitHub's next answer to the lookup right before a deletion
// come from the hook. The regular poll in the same pass comes first.
type lastCheck struct {
	*deadHostGH
	calls int
	hook  func()
}

func (g *lastCheck) GetRunner(ctx context.Context, s core.GitHubScope, id int64) (githubrunner.Runner, error) {
	if g.calls++; g.calls == 2 {
		g.busy = true
		g.hook()
		defer func() { g.busy = false }()
	}
	return g.deadHostGH.GetRunner(ctx, s, id)
}

// failingSaves loses or fails updates that record a job.
type failingSaves struct {
	*store.SQLite
	err error
}

func (s failingSaves) UpdateWorkerIfUnchanged(ctx context.Context, before, after core.Worker) (bool, error) {
	if after.HasJobEvidence() {
		return false, s.err
	}
	return s.SQLite.UpdateWorkerIfUnchanged(ctx, before, after)
}

// GitHub reports a job in the lookup right before the deletion, and the runner
// is offline again from then on. It had a job, so the host-lost rule applies.
func TestBusyAtTheLastCheckIsNotForgotten(t *testing.T) {
	for _, tc := range []struct {
		name    string
		restart bool
		save    string
		state   core.WorkerState
	}{
		{name: "saved", state: core.WorkerBusy},
		{name: "saved, then restarted", restart: true, state: core.WorkerBusy},
		{name: "lost race", save: "race", state: core.WorkerReady},
		{name: "lost race, then restarted", save: "race", restart: true, state: core.WorkerReady},
		{name: "database error, then restarted", save: "error", restart: true, state: core.WorkerReady},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st, r, gh, clock := deadHost(t, time.Hour, unassignedWorker(1, time.Now()))
			r.GitHub = &lastCheck{deadHostGH: gh, hook: func() {
				switch tc.save {
				case "race":
					w, err := st.GetWorker(t.Context(), "w-1")
					if err != nil {
						t.Fatal(err)
					}
					w.UpdatedAt = w.UpdatedAt.Add(time.Second)
					if err := st.UpsertWorker(t.Context(), w); err != nil {
						t.Fatal(err)
					}
				case "error":
					r.Store = failingSaves{st, errors.New("disk I/O error")}
				}
			}}
			pass(t, r)
			w := wantWorker(t, st, "w-1", tc.state, 0)
			if tc.state == core.WorkerBusy && (w.StartedAt.IsZero() || w.GitHubDeregistrationRetry != nil) {
				t.Fatalf("job not recorded, or an old retry kept: %+v", w)
			}
			if tc.restart {
				r = &Reconciler{Store: st, Hub: r.Hub, GitHub: gh, Now: r.Now}
			}
			for range 9 {
				*clock = clock.Add(5 * time.Minute)
				storetest.Listened(t, st, *clock, 5*time.Minute)
				pass(t, r)
				wantWorker(t, st, "w-1", tc.state, 0)
			}
			if len(gh.deletes) != 0 {
				t.Fatalf("deleted %v", gh.deletes)
			}
			*clock = clock.Add(time.Hour)
			storetest.Listened(t, st, *clock, time.Hour)
			pass(t, r)
			wantWorker(t, st, "w-1", core.WorkerDeleted, 1)
		})
	}
}

// The regular poll sees a job but its save fails, and the runner is offline again
// by the next look.
func TestUnsavedBusyPollPreventsRelease(t *testing.T) {
	for name, err := range map[string]error{"lost race": nil, "database error": errors.New("disk I/O error")} {
		t.Run(name, func(t *testing.T) {
			st, r, gh, clock := deadHost(t, time.Hour, unassignedWorker(1, time.Now()))
			gh.busy, r.Store = true, failingSaves{st, err}
			pass(t, r)
			gh.busy, r.Store = false, st
			for range 5 {
				*clock = clock.Add(5 * time.Minute)
				storetest.Listened(t, st, *clock, 5*time.Minute)
				pass(t, r)
			}
			wantWorker(t, st, "w-1", core.WorkerReady, 0)
			if len(gh.deletes) != 0 {
				t.Fatalf("deleted %v", gh.deletes)
			}
		})
	}
}

// A shutdown during the deletion must not leave the runner waiting for the
// host-lost threshold.
func TestShutdownDuringDeletionAllowsRetry(t *testing.T) {
	st, r, gh, clock := deadHost(t, time.Hour, unassignedWorker(1, time.Now()))
	ctx, cancel := context.WithCancel(t.Context())
	gh.deleting = func(ctx context.Context, _ int64) error { cancel(); return ctx.Err() }
	_ = r.Once(ctx)
	wantWorker(t, st, "w-1", core.WorkerReady, 0)
	gh.deleting = nil
	*clock = clock.Add(time.Minute)
	storetest.Listened(t, st, *clock, time.Minute)
	pass(t, &Reconciler{Store: st, Hub: r.Hub, GitHub: gh, Now: r.Now})
	wantReleased(t, st, "w-1")
}
