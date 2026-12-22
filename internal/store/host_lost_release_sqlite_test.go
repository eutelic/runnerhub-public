//go:build !localtest

package store

import (
	"context"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/agent"
	"github.com/eutelic/runnerhub/internal/core"
)

func lostReleaseFixture(t *testing.T) (*SQLite, LostWorkerRelease) {
	t.Helper()
	ctx := context.Background()
	st, err := OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	now := time.Now().UTC()
	if err := st.UpsertHost(ctx, core.Host{ID: "A", Name: "a", State: core.HostOffline, LastSeenAt: now.Add(-3 * time.Hour)}); err != nil {
		t.Fatal(err)
	}
	w := core.Worker{ID: "w", HostID: "A", ProviderID: "proxmox", ProviderHandle: "104", State: core.WorkerReady}
	if err := st.UpsertWorker(ctx, w); err != nil {
		t.Fatal(err)
	}
	if err := st.EnqueueCommand(ctx, "A", agent.Command{ID: "c1", WorkerID: "w", Type: agent.CommandInspect, CreatedAt: now}); err != nil {
		t.Fatal(err)
	}
	return st, LostWorkerRelease{
		Before: w, Now: now, LostBefore: now.Add(-2 * time.Hour),
	}
}

// Finding 1: a failing host write rolls back the worker deletion and the
// command expiry, so a crash never leaves a released worker without its entry.
func TestReleaseLostHostWorkerIsAtomic(t *testing.T) {
	ctx := context.Background()
	st, rel := lostReleaseFixture(t)
	if _, err := st.db.Exec(`CREATE TRIGGER fail_host BEFORE UPDATE ON hosts BEGIN SELECT RAISE(ABORT,'boom'); END`); err != nil {
		t.Fatal(err)
	}
	if res, err := st.ReleaseLostHostWorker(ctx, rel); err == nil || res.Saved {
		t.Fatalf("expected failure, res=%+v err=%v", res, err)
	}
	if w, _ := st.GetWorker(ctx, "w"); w.State != core.WorkerReady {
		t.Fatalf("worker deletion must roll back with the host write: %+v", w)
	}
	var pending int
	if err := st.db.QueryRow(`SELECT COUNT(*) FROM agent_commands WHERE host_id='A' AND acked_at IS NULL`).Scan(&pending); err != nil || pending != 1 {
		t.Fatalf("command expiry must roll back: pending=%d err=%v", pending, err)
	}
	if _, err := st.db.Exec(`DROP TRIGGER fail_host`); err != nil {
		t.Fatal(err)
	}
	res, err := st.ReleaseLostHostWorker(ctx, rel)
	if err != nil || !res.Saved || res.CommandsExpired != 1 {
		t.Fatalf("retry after the fault must commit everything: %+v err=%v", res, err)
	}
	if h, _ := st.GetHost(ctx, "A"); len(h.PendingLostCleanup) != 1 {
		t.Fatalf("entry missing: %+v", h)
	}
	// A replay is a no-op, not a duplicate entry.
	if res, _ := st.ReleaseLostHostWorker(ctx, rel); res.Saved {
		t.Fatalf("replay must not save: %+v", res)
	}
	if h, _ := st.GetHost(ctx, "A"); len(h.PendingLostCleanup) != 1 {
		t.Fatalf("duplicate entry: %+v", h)
	}
}

func TestQuarantineSurvivesReopenAndStaleUpsert(t *testing.T) {
	ctx := context.Background()
	st, rel := lostReleaseFixture(t)
	if res, err := st.ReleaseLostHostWorker(ctx, rel); err != nil || !res.Saved {
		t.Fatalf("%+v %v", res, err)
	}
	stale := core.Host{ID: "A", Name: "a", State: core.HostOnline, LastSeenAt: time.Now().UTC()}
	if err := st.UpsertHost(ctx, stale); err != nil {
		t.Fatal(err)
	}
	h, _ := st.GetHost(ctx, "A")
	if len(h.PendingLostCleanup) != 1 || h.PendingLostCleanup[0].ProviderHandle != "104" {
		t.Fatalf("stale upsert lost the quarantine: %+v", h.PendingLostCleanup)
	}
}
