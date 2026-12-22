package reconcile

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/agent"
	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/provider"
	"github.com/eutelic/runnerhub/internal/store"
	"github.com/eutelic/runnerhub/internal/store/storetest"
)

// outage is a control plane that listened for a day, then stopped for 3 hours
// with a job running on each of two hosts.
func outage(t *testing.T) (*store.SQLite, *Reconciler, *time.Time) {
	t.Helper()
	st, hub, _ := newTestHub(t)
	now := time.Now().UTC()
	stopped := now.Add(-3 * time.Hour)
	storetest.Listened(t, st, stopped, 24*time.Hour)
	for _, id := range []string{"A", "B"} {
		if err := st.UpsertHost(t.Context(), core.Host{ID: id, Provider: "docker", State: core.HostOnline, LastSeenAt: stopped}); err != nil {
			t.Fatal(err)
		}
		if err := st.UpsertWorker(t.Context(), core.Worker{ID: "w-" + id, HostID: id, ProviderID: "docker", ProviderHandle: "c-" + id,
			State: core.WorkerBusy, JobID: "1", StartedAt: stopped.Add(-time.Hour), UpdatedAt: stopped}); err != nil {
			t.Fatal(err)
		}
	}
	clock := &now
	return st, &Reconciler{Store: st, Hub: hub, Now: func() time.Time { return *clock }}, clock
}

func pass(t *testing.T, r *Reconciler) {
	t.Helper()
	if err := r.Once(t.Context()); err != nil {
		t.Fatal(err)
	}
}

func wantWorker(t *testing.T, st *store.SQLite, id string, state core.WorkerState, quarantined int) core.Worker {
	t.Helper()
	w, err := st.GetWorker(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	h, err := st.GetHost(t.Context(), w.HostID)
	if err != nil {
		t.Fatal(err)
	}
	if w.State != state || len(h.PendingLostCleanup) != quarantined {
		t.Fatalf("%s is %s (%q) with %d quarantined, want %s with %d", id, w.State, w.FailureReason, len(h.PendingLostCleanup), state, quarantined)
	}
	return w
}

func TestDowntimeDoesNotLoseHosts(t *testing.T) {
	st, r, clock := outage(t)
	restarted := *clock
	pass(t, r) // before the API has recorded that it is listening
	storetest.Listened(t, st, *clock, 0)
	pass(t, r)
	wantWorker(t, st, "w-A", core.WorkerBusy, 0)
	wantWorker(t, st, "w-B", core.WorkerBusy, 0)

	// A returns, and its container ended during the outage. That is noticed now.
	if err := r.Hub.Heartbeat(t.Context(), agent.Heartbeat{HostID: "A", Capabilities: provider.Capabilities{Provider: "docker"}}); err != nil {
		t.Fatal(err)
	}
	commands := r.Hub.Next("A")
	if len(commands) != 1 || commands[0].Type != agent.CommandInspect {
		t.Fatalf("commands for the returning host: %+v", commands)
	}
	if err := r.Hub.HandleResult(t.Context(), "A", agent.CommandResult{CommandID: commands[0].ID, WorkerID: "w-A", OK: true, State: &provider.WorkerState{State: core.WorkerDeleted}}); err != nil {
		t.Fatal(err)
	}
	if w := wantWorker(t, st, "w-A", core.WorkerCleanupPending, 0); !w.ProviderGoneBeforeCleanup {
		t.Fatalf("missing container was not recorded: %+v", w)
	}

	// B never returns. Quick restarts meanwhile do not delay its release.
	for up := time.Duration(0); up < DefaultHostLostAfter; up += 4 * time.Minute {
		*clock = restarted.Add(up)
		storetest.Listened(t, st, *clock, 0)
	}
	*clock = restarted.Add(DefaultHostLostAfter - time.Minute)
	pass(t, r)
	wantWorker(t, st, "w-B", core.WorkerBusy, 0)
	*clock = restarted.Add(DefaultHostLostAfter)
	pass(t, r)
	if w := wantWorker(t, st, "w-B", core.WorkerDeleted, 1); w.FailureReason != core.HostLostReason {
		t.Fatalf("reason %q", w.FailureReason)
	}
}

// A create whose result was still on its way when the control plane stopped
// may have started a runner that has a job by now.
func TestDowntimeDoesNotTimeOutProvisioning(t *testing.T) {
	st, r, clock := outage(t)
	if err := st.UpsertWorker(t.Context(), core.Worker{ID: "new", HostID: "A", State: core.WorkerProvisioning, UpdatedAt: clock.Add(-3 * time.Hour)}); err != nil {
		t.Fatal(err)
	}
	storetest.Listened(t, st, *clock, 0)
	pass(t, r)
	wantWorker(t, st, "new", core.WorkerProvisioning, 0)
	*clock = clock.Add(11 * time.Minute)
	storetest.Listened(t, st, *clock, 0) // a third gap: 11 minutes without a note
	pass(t, r)
	wantWorker(t, st, "new", core.WorkerProvisioning, 0)
	*clock = clock.Add(11 * time.Minute)
	storetest.Listened(t, st, *clock, 11*time.Minute)
	pass(t, r)
	wantWorker(t, st, "new", core.WorkerFailed, 0)
}

// A finished job's worker waits for the result of its create, so that a
// container nobody has named yet is not left behind.
func TestDowntimeDoesNotEndTheCreateWait(t *testing.T) {
	st, r, _, _ := timedOutCreate(t)
	now := time.Now().UTC()
	w, err := st.GetWorker(t.Context(), "w")
	if err != nil {
		t.Fatal(err)
	}
	w.State, w.FailureReason, w.JobID, w.JobResult, w.UpdatedAt = core.WorkerCompleted, "", "123", "succeeded", now
	if err := st.UpsertWorker(t.Context(), w); err != nil {
		t.Fatal(err)
	}
	r.Now = func() time.Time { return now.Add(time.Second) }
	pass(t, r)
	r.Now = func() time.Time { return now.Add(3 * time.Hour) }
	storetest.Listened(t, st, r.Now(), 0)
	pass(t, r)
	wantWorker(t, st, "w", core.WorkerCleanupPending, 0)
}

// Unreadable listening time must not release anything, nor stop the pass.
type unreadableListening struct{ *store.SQLite }

func (unreadableListening) ListeningSince(context.Context, time.Time) (time.Time, error) {
	return time.Time{}, errors.New("read failed")
}

func TestUnreadableListeningTimeLosesNothing(t *testing.T) {
	st, r, clock := outage(t)
	storetest.Listened(t, st, *clock, 24*time.Hour)
	r.Store = unreadableListening{st}
	pass(t, r)
	wantWorker(t, st, "w-A", core.WorkerBusy, 0)
}

type countingListening struct {
	store.ListeningStore
	calls chan time.Time
}

func (c countingListening) NoteListening(_ context.Context, now time.Time) error {
	c.calls <- now
	return errors.New("write failed")
}

func TestTrackListeningNotesAtOnceAndStops(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	calls, done := make(chan time.Time), make(chan struct{})
	go func() { defer close(done); TrackListening(ctx, countingListening{calls: calls}) }()
	<-calls // a failed write is not fatal
	cancel()
	<-done
}
