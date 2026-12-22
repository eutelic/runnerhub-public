package reconcile

import (
	"context"
	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/store"
	"github.com/eutelic/runnerhub/internal/store/storetest"
	"testing"
	"time"
)

func TestProvisionTimeoutDefaultsToTenMinutes(t *testing.T) {
	ctx := context.Background()
	st, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	now := time.Date(2026, 8, 9, 1, 0, 0, 0, time.UTC)
	w := core.Worker{ID: "w", State: core.WorkerProvisioning, UpdatedAt: now.Add(-3 * time.Minute)}
	if err := st.UpsertWorker(ctx, w); err != nil {
		t.Fatal(err)
	}
	storetest.Listened(t, st, now, time.Hour)
	r := &Reconciler{Store: st, Now: func() time.Time { return now }}
	if err := r.Once(ctx); err != nil {
		t.Fatal(err)
	}
	got, _ := st.GetWorker(ctx, "w")
	if got.State != core.WorkerProvisioning {
		t.Fatalf("slow healthy provisioning was failed after three minutes: %s", got.State)
	}
	w.UpdatedAt = now.Add(-11 * time.Minute)
	if err := st.UpsertWorker(ctx, w); err != nil {
		t.Fatal(err)
	}
	if err := r.Once(ctx); err != nil {
		t.Fatal(err)
	}
	got, _ = st.GetWorker(ctx, "w")
	if got.State != core.WorkerFailed {
		t.Fatalf("expected timeout after eleven minutes, got %s", got.State)
	}
}
func TestProvisionTimeoutCanBeTightened(t *testing.T) {
	ctx := context.Background()
	st, _ := store.OpenSQLite(":memory:")
	defer st.Close()
	now := time.Now().UTC()
	_ = st.UpsertWorker(ctx, core.Worker{ID: "w", State: core.WorkerProvisioning, UpdatedAt: now.Add(-2 * time.Minute)})
	storetest.Listened(t, st, now, time.Hour)
	r := &Reconciler{Store: st, ProvisionTimeout: time.Minute, Now: func() time.Time { return now }}
	if err := r.Once(ctx); err != nil {
		t.Fatal(err)
	}
	got, _ := st.GetWorker(ctx, "w")
	if got.State != core.WorkerFailed {
		t.Fatalf("custom timeout not honored: %s", got.State)
	}
}

func TestOnceExpiresPollHistoryForWorkersRemovedBetweenTicks(t *testing.T) {
	st, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	now := time.Now()
	r := Reconciler{
		Store: st, Now: func() time.Time { return now },
		githubLastPoll: map[string]time.Time{
			"removed":     now.Add(-githubJobCompletionPollInterval),
			"job:removed": now.Add(-githubJobCompletionPollInterval),
			"recent":      now.Add(-time.Minute),
		},
	}
	if err := r.Once(t.Context()); err != nil {
		t.Fatal(err)
	}
	if len(r.githubLastPoll) != 1 || r.githubLastPoll["recent"].IsZero() {
		t.Fatalf("unexpected polling history: %v", r.githubLastPoll)
	}
}
