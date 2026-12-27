package reconcile

import (
	"context"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/githubrunner"
	"github.com/eutelic/runnerhub/internal/store"
	"github.com/eutelic/runnerhub/internal/store/storetest"
)

func TestReconcilerDedupesRepeatedGitHubRunnerMismatchAudit(t *testing.T) {
	ctx := context.Background()
	st, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	if err := st.UpsertWorker(ctx, core.Worker{
		ID:             "w1",
		HostID:         "h1",
		State:          core.WorkerReady,
		RunnerName:     "runner-a",
		GitHubRunnerID: 99,
		UpdatedAt:      now,
	}); err != nil {
		t.Fatal(err)
	}

	runnerName := "runner-other"
	r := &Reconciler{
		Store: st,
		Now:   func() time.Time { return now },
		GitHub: runnerPollHook{
			getRunner: func() (githubrunner.Runner, error) {
				return githubrunner.Runner{ID: 99, Name: runnerName}, nil
			},
		},
	}

	// Three consecutive ticks past the ready poll interval with the same mismatch
	// should produce only 1 audit event.
	for i := 0; i < 3; i++ {
		if err := r.Once(ctx); err != nil {
			t.Fatal(err)
		}
		now = now.Add(3 * time.Minute)
	}
	events, err := st.ListAudit(ctx, 50)
	if err != nil {
		t.Fatal(err)
	}
	count := 0
	for _, e := range events {
		if e.Action == "reconcile" && e.ResourceID == "w1" && e.Result == "error" {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("mismatch audit count = %d, want 1", count)
	}

	// Clearing the error (matching runner) and then mismatching again should
	// record a fresh audit event.
	runnerName = "runner-a"
	if err := r.Once(ctx); err != nil {
		t.Fatal(err)
	}
	now = now.Add(3 * time.Minute)
	runnerName = "runner-other"
	if err := r.Once(ctx); err != nil {
		t.Fatal(err)
	}
	events, err = st.ListAudit(ctx, 50)
	if err != nil {
		t.Fatal(err)
	}
	count = 0
	for _, e := range events {
		if e.Action == "reconcile" && e.ResourceID == "w1" && e.Result == "error" {
			count++
		}
	}
	if count != 2 {
		t.Fatalf("mismatch audit count after recovery+recurrence = %d, want 2", count)
	}

	// Transitioning to deleted drops the tracked error entry.
	if err := st.UpsertWorker(ctx, core.Worker{
		ID:        "w1",
		HostID:    "h1",
		State:     core.WorkerDeleted,
		UpdatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	if err := r.Once(ctx); err != nil {
		t.Fatal(err)
	}
	r.githubPollMu.Lock()
	_, tracked := r.lastWorkerAuditDetail["w1"]
	r.githubPollMu.Unlock()
	if tracked {
		t.Fatal("expected lastWorkerAuditDetail entry for deleted worker to be dropped")
	}
}

func TestReconcilerDedupesRepeatedGitHubRunnerMismatchAuditOn15sTicks(t *testing.T) {
	ctx := context.Background()
	st, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	if err := st.UpsertWorker(ctx, core.Worker{
		ID:             "w1",
		HostID:         "h1",
		State:          core.WorkerReady,
		RunnerName:     "runner-a",
		GitHubRunnerID: 99,
		UpdatedAt:      now,
	}); err != nil {
		t.Fatal(err)
	}

	r := &Reconciler{
		Store: st,
		Now:   func() time.Time { return now },
		GitHub: runnerPollHook{
			getRunner: func() (githubrunner.Runner, error) {
				return githubrunner.Runner{ID: 99, Name: "runner-other"}, nil
			},
		},
	}

	// 20 ticks at 15s (5 minutes, spanning multiple 2m poll intervals):
	// non-poll ticks must not clear the remembered error.
	for i := 0; i < 20; i++ {
		if err := r.Once(ctx); err != nil {
			t.Fatal(err)
		}
		now = now.Add(15 * time.Second)
	}
	events, err := st.ListAudit(ctx, 50)
	if err != nil {
		t.Fatal(err)
	}
	count := 0
	for _, e := range events {
		if e.Action == "reconcile" && e.ResourceID == "w1" && e.Result == "error" {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("mismatch audit count over 15s ticks = %d, want 1", count)
	}
}

func TestReconcilerRunsRetentionPrune(t *testing.T) {
	ctx := context.Background()
	st, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	if err := st.AppendAudit(ctx, core.AuditEvent{
		Actor:        "test",
		Action:       "old_event",
		ResourceType: "system",
		Result:       "ok",
		CreatedAt:    now.Add(-91 * 24 * time.Hour),
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.AppendAudit(ctx, core.AuditEvent{
		Actor:        "test",
		Action:       "new_event",
		ResourceType: "system",
		Result:       "ok",
		CreatedAt:    now.Add(-1 * time.Hour),
	}); err != nil {
		t.Fatal(err)
	}

	storetest.Listened(t, st, now, store.HistoryListening)
	r := &Reconciler{Store: st, Now: func() time.Time { return now }}
	if err := r.Once(ctx); err != nil {
		t.Fatal(err)
	}
	events, err := st.ListAudit(ctx, 50)
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 1 || events[0].Action != "new_event" {
		t.Fatalf("expected only new_event after retention prune, got %+v", events)
	}
}
