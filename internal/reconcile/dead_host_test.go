package reconcile

import (
	"context"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/eutelic/runnerhub/internal/agent"
	"github.com/eutelic/runnerhub/internal/agenthub"
	"github.com/eutelic/runnerhub/internal/api"
	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/provider"
	"github.com/eutelic/runnerhub/internal/scheduler"
	"github.com/eutelic/runnerhub/internal/store"
	"github.com/eutelic/runnerhub/internal/store/storetest"
)

func newTestHub(t *testing.T) (*store.SQLite, *agenthub.Hub, *api.Service) {
	t.Helper()
	st, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	hub, err := agenthub.New(st, "1234567890123456", "12345678901234567890123456789012")
	if err != nil {
		t.Fatal(err)
	}
	svc := &api.Service{Store: st, Hub: hub}
	hub.SetResultHandler(svc.HandleAgentResult)
	return st, hub, svc
}

func countAudit(t *testing.T, st store.Store, action string) int {
	t.Helper()
	events, err := st.ListAudit(context.Background(), 100000)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, e := range events {
		if e.Action == action {
			n++
		}
	}
	return n
}

// A host that never returns must not strand its workers: live and cleanup
// workers are released, undeliverable commands expire, and the host archives.
func TestDeadHostWorkersAreReleasedAndHostBecomesArchivable(t *testing.T) {
	ctx := context.Background()
	st, hub, _ := newTestHub(t)
	now := time.Now().UTC()
	for _, h := range []core.Host{
		{ID: "A", Name: "box", Provider: "docker", State: core.HostOffline, LastSeenAt: now.Add(-3 * time.Hour)},
		{ID: "B", Name: "box", Provider: "docker", State: core.HostOnline, LastSeenAt: now},
		{ID: "flaky", Name: "other", Provider: "docker", State: core.HostOffline, LastSeenAt: now.Add(-20 * time.Minute)},
	} {
		if err := st.UpsertHost(ctx, h); err != nil {
			t.Fatal(err)
		}
	}
	ready := core.Worker{ID: "w-ready", HostID: "A", PoolID: "p", ProviderID: "docker", ProviderHandle: "c1", State: core.WorkerReady}
	busy := core.Worker{ID: "w-busy", HostID: "A", PoolID: "p", ProviderID: "docker", ProviderHandle: "c2", State: core.WorkerBusy, StartedAt: now.Add(-4 * time.Hour)}
	cleanup := core.Worker{ID: "w-clean", HostID: "A", PoolID: "p", ProviderID: "docker", ProviderHandle: "c3", State: core.WorkerCleanupPending,
		FailureReason: "original job failure", CleanupOutcome: core.CleanupOutcomePending, GitHubRunnerID: 9}
	recent := core.Worker{ID: "w-recent", HostID: "flaky", PoolID: "p", ProviderID: "docker", ProviderHandle: "c4", State: core.WorkerReady}
	for _, w := range []core.Worker{ready, busy, cleanup, recent} {
		if err := st.UpsertWorker(ctx, w); err != nil {
			t.Fatal(err)
		}
	}
	if err := hub.Enqueue("A", agent.Command{Type: agent.CommandDelete, WorkerID: cleanup.ID,
		Provider: cleanup.ProviderID, Handle: &provider.WorkerHandle{HostID: cleanup.HostID, ProviderID: cleanup.ProviderHandle}}); err != nil {
		t.Fatal(err)
	}

	storetest.Listened(t, st, now, 4*time.Hour)
	r := &Reconciler{Store: st, Hub: hub, Now: func() time.Time { return now }}
	if err := r.Once(ctx); err != nil {
		t.Fatal(err)
	}

	for _, id := range []string{"w-ready", "w-busy", "w-clean"} {
		got, _ := st.GetWorker(ctx, id)
		if got.State != core.WorkerDeleted || got.CleanupOutcome != core.CleanupOutcomeUnverified || got.HostLostAt.IsZero() ||
			scheduler.OccupiesHostResources(got) || scheduler.CountsTowardPoolConcurrency(got.State) {
			t.Fatalf("%s must be released as lost: %+v", id, got)
		}
	}
	if got, _ := st.GetWorker(ctx, "w-busy"); got.FailureReason != core.HostLostReason {
		t.Fatalf("busy worker needs a lost reason: %+v", got)
	}
	got, _ := st.GetWorker(ctx, "w-clean")
	if got.FailureReason != "original job failure" || got.GitHubDeregistrationRetry == nil {
		t.Fatalf("original failure and GitHub duty must be preserved: %+v", got)
	}
	// Never release capacity of a host that may still be running its workers.
	if got, _ := st.GetWorker(ctx, "w-recent"); got.State != core.WorkerReady || got.ProviderHandle != "c4" {
		t.Fatalf("a recently seen host's worker must be untouched: %+v", got)
	}
	if cmds := hub.Next("A"); len(cmds) != 0 {
		t.Fatalf("expired commands must not be delivered: %+v", cmds)
	}
	if _, err := st.ArchiveHost(ctx, "A", "B", now); err == nil {
		t.Fatal("plain archive released unresolved quarantine")
	}
	if h, _, err := st.ForceArchiveHost(ctx, "A", "B", "admin", now); err != nil || len(h.PendingLostCleanup) != 3 {
		t.Fatalf("forced merge must retain all three historical entries: %+v err=%v", h, err)
	}
	// A second tick is idempotent and writes no further lost-worker audit.
	before := countAudit(t, st, "worker_host_lost")
	if err := r.Once(ctx); err != nil {
		t.Fatal(err)
	}
	if after := countAudit(t, st, "worker_host_lost"); after != before || before != 3 {
		t.Fatalf("lost audit rows: before=%d after=%d", before, after)
	}
}

func TestHostLostThresholdIsConfigurableWithSafeFloor(t *testing.T) {
	if (&Reconciler{}).hostLostAfter() != DefaultHostLostAfter {
		t.Fatal("default threshold")
	}
	if (&Reconciler{HostLostAfter: time.Minute}).hostLostAfter() != MinHostLostAfter {
		t.Fatal("threshold must have a floor")
	}
	if (&Reconciler{HostLostAfter: 6 * time.Hour}).hostLostAfter() != 6*time.Hour {
		t.Fatal("configured threshold ignored")
	}
}

// A provider delete that always fails must back off exponentially, stay
// bounded in the audit ledger, and never touch a successful job's outcome.
func TestFailedProviderDeleteBacksOffAndPreservesJobOutcome(t *testing.T) {
	synctest.Test(t, exerciseDeleteBackoff)
}

func exerciseDeleteBackoff(t *testing.T) {
	ctx := context.Background()
	st, hub, _ := newTestHub(t)
	now := time.Now().UTC()
	if err := st.UpsertHost(ctx, core.Host{ID: "h", State: core.HostOnline, LastSeenAt: now}); err != nil {
		t.Fatal(err)
	}
	completed := now.Add(-time.Minute)
	if err := st.UpsertWorker(ctx, core.Worker{ID: "w", HostID: "h", PoolID: "p", ProviderID: "docker", ProviderHandle: "c",
		State: core.WorkerCompleted, JobResult: "success", CompletedAt: completed}); err != nil {
		t.Fatal(err)
	}
	r := &Reconciler{Store: st, Hub: hub, HostStaleAfter: 24 * time.Hour}

	var intervals []time.Duration
	for attempt := 1; attempt <= 10; attempt++ {
		if err := r.Once(ctx); err != nil {
			t.Fatal(err)
		}
		cmds := hub.Next("h")
		if len(cmds) != 1 || cmds[0].Type != agent.CommandDelete {
			t.Fatalf("attempt %d: want one due delete, got %+v", attempt, cmds)
		}
		if err := hub.HandleResult(ctx, "h", agent.CommandResult{CommandID: cmds[0].ID, WorkerID: "w", OK: false, SafeError: "device or resource busy"}); err != nil {
			t.Fatal(err)
		}
		w, _ := st.GetWorker(ctx, "w")
		if w.State != core.WorkerCleanupPending || w.CleanupOutcome != core.CleanupOutcomeFailed || !strings.HasPrefix(w.CleanupError, "something on the host is still in use") ||
			w.CleanupRetry == nil || w.CleanupRetry.Attempts != attempt {
			t.Fatalf("attempt %d: %+v", attempt, w)
		}
		if w.JobResult != "success" || !w.FailedAt.IsZero() || w.FailureReason != "" || !w.CompletedAt.Equal(completed) {
			t.Fatalf("attempt %d rewrote the job outcome: %+v", attempt, w)
		}
		due := w.CleanupRetry.NextAttemptAt
		intervals = append(intervals, due.Sub(w.UpdatedAt))

		// Ticks before the backoff elapses must not enqueue another delete.
		time.Sleep(time.Until(due.Add(-time.Second)))
		if err := r.Once(ctx); err != nil {
			t.Fatal(err)
		}
		if cmds := hub.Next("h"); len(cmds) != 0 {
			t.Fatalf("attempt %d: delete retried before backoff elapsed: %+v", attempt, cmds)
		}
		time.Sleep(time.Until(due))
	}
	for i, got := range intervals {
		if want := api.CleanupRetryBackoff(i + 1); got != want {
			t.Fatalf("interval %d = %s, want %s", i+1, got, want)
		}
		if i > 0 && got < intervals[i-1] {
			t.Fatalf("backoff must not shrink: %v", intervals)
		}
	}
	if last := intervals[len(intervals)-1]; last != 30*time.Minute {
		t.Fatalf("backoff must cap at 30m, got %s", last)
	}
	// Identical repeated failures are audited once, not per attempt.
	if n := countAudit(t, st, "command_result"); n != 1 {
		t.Fatalf("command_result audit rows = %d, want 1", n)
	}
	if n := countAudit(t, st, "cleanup_worker"); n > 1 {
		t.Fatalf("cleanup_worker audit rows = %d, want at most 1", n)
	}

	// The persisted schedule survives a restart (new reconciler, same store) and
	// a success clears the error and retry while keeping the job outcome.
	r2 := &Reconciler{Store: st, Hub: hub, HostStaleAfter: 24 * time.Hour}
	if err := r2.Once(ctx); err != nil {
		t.Fatal(err)
	}
	cmds := hub.Next("h")
	if len(cmds) != 1 {
		t.Fatalf("due retry after restart: %+v", cmds)
	}
	if err := hub.HandleResult(ctx, "h", agent.CommandResult{CommandID: cmds[0].ID, WorkerID: "w", OK: true}); err != nil {
		t.Fatal(err)
	}
	w, _ := st.GetWorker(ctx, "w")
	if w.State != core.WorkerDeleted || w.CleanupOutcome != core.CleanupOutcomeRemoved || w.CleanupError != "" || w.CleanupRetry != nil ||
		w.JobResult != "success" || !w.FailedAt.IsZero() {
		t.Fatalf("recovered cleanup: %+v", w)
	}
}

type reconnectHookStore struct {
	*store.SQLite
	onListHosts func()
}

func (s *reconnectHookStore) ListHosts(ctx context.Context) ([]core.Host, error) {
	hosts, err := s.SQLite.ListHosts(ctx)
	if err == nil && s.onListHosts != nil {
		hook := s.onListHosts
		s.onListHosts = nil
		hook()
	}
	return hosts, err
}

func TestLostHostReconnectBetweenListAndMarkDoesNotLoseWorkerOrExpireNewCreate(t *testing.T) {
	ctx := context.Background()
	st, hub, _ := newTestHub(t)
	now := time.Now().UTC()
	if err := st.UpsertHost(ctx, core.Host{
		ID: "A", Name: "box", Provider: "docker", State: core.HostOffline, LastSeenAt: now.Add(-3 * time.Hour),
	}); err != nil {
		t.Fatal(err)
	}
	w := core.Worker{ID: "w-ready", HostID: "A", PoolID: "p", ProviderID: "docker", ProviderHandle: "c1", State: core.WorkerReady}
	if err := st.UpsertWorker(ctx, w); err != nil {
		t.Fatal(err)
	}

	hooked := &reconnectHookStore{
		SQLite: st,
		onListHosts: func() {
			// Host A reconnects and receives a new CommandCreate right after ListHosts.
			if err := hub.Heartbeat(ctx, agent.Heartbeat{HostID: "A", Capabilities: provider.Capabilities{Provider: "docker"}}); err != nil {
				t.Errorf("heartbeat: %v", err)
			}
			newWorker := core.Worker{ID: "w-new", HostID: "A", PoolID: "p", ProviderID: "docker", State: core.WorkerProvisioning}
			if err := hub.EnqueueWorkerCreate(ctx, newWorker, provider.WorkerSpec{WorkerID: "w-new"}); err != nil {
				t.Errorf("enqueue create: %v", err)
			}
		},
	}
	r := &Reconciler{Store: hooked, Hub: hub, Now: func() time.Time { return now }}
	if err := r.releaseLostHostWorkers(ctx, []core.Worker{w}); err != nil {
		t.Fatal(err)
	}

	got, _ := st.GetWorker(ctx, "w-ready")
	if got.State != core.WorkerReady || got.CleanupOutcome != "" || !got.HostLostAt.IsZero() {
		t.Fatalf("worker on reconnected host must not be marked lost: %+v", got)
	}
	cmds := hub.Next("A")
	if len(cmds) != 1 || cmds[0].Type != agent.CommandCreate || cmds[0].WorkerID != "w-new" {
		t.Fatalf("new CommandCreate on returning host must not be expired: %+v", cmds)
	}
}
