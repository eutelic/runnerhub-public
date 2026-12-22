//go:build !localtest

package store

import (
	"context"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/agent"
	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/store/storetest"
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
	storetest.Listened(t, st, now, 4*time.Hour)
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

// The release checks the listening time itself: the control plane can be
// suspended between the reconciler's check and the commit.
func TestReleaseNeedsTheControlPlaneToHaveListened(t *testing.T) {
	st, rel := lostReleaseFixture(t)
	for name, listened := range map[string]func(){
		"no record":        func() { _, _ = st.db.Exec(`DELETE FROM control_plane_listening`) },
		"just resumed":     func() { storetest.Listened(t, st, rel.Now, 0) },
		"not long enough":  func() { storetest.Listened(t, st, rel.Now, 119*time.Minute) },
		"stopped long ago": func() { storetest.Listened(t, st, rel.Now.Add(-time.Hour), 24*time.Hour) },
	} {
		_, _ = st.db.Exec(`DELETE FROM control_plane_listening`)
		listened()
		if res, err := st.ReleaseLostHostWorker(t.Context(), rel); err != nil || res.Saved || res.CommandsExpired != 0 {
			t.Errorf("%s: %+v err=%v", name, res, err)
		}
	}
	storetest.Listened(t, st, rel.Now, 2*time.Hour)
	if res, err := st.ReleaseLostHostWorker(t.Context(), rel); err != nil || !res.Saved {
		t.Errorf("after two hours: %+v err=%v", res, err)
	}
}

// Nothing is released while the record is malformed, and the next note replaces
// it, so that a dead host is still released later.
func TestMalformedListeningRecordIsReplaced(t *testing.T) {
	st, rel := lostReleaseFixture(t)
	for _, raw := range []string{"{", `{"since":"2020-01-01T00:00:00Z","last":5}`} {
		if _, err := st.db.Exec(`INSERT INTO control_plane_listening(id,data) VALUES(1,?) ON CONFLICT(id) DO UPDATE SET data=excluded.data`, []byte(raw)); err != nil {
			t.Fatal(err)
		}
		if _, err := st.ListeningSince(t.Context(), rel.Now); err == nil {
			t.Errorf("%s: read without an error", raw)
		}
		if res, err := st.ReleaseLostHostWorker(t.Context(), rel); err == nil || res.Saved {
			t.Errorf("%s: released: %+v err=%v", raw, res, err)
		}
		if err := st.NoteListening(t.Context(), rel.Now); err != nil {
			t.Fatalf("%s: %v", raw, err)
		}
		if since, err := st.ListeningSince(t.Context(), rel.Now); err != nil || !since.Equal(rel.Now) {
			t.Errorf("%s: since=%v err=%v, want a new period", raw, since, err)
		}
	}
	storetest.Listened(t, st, rel.Now, 2*time.Hour)
	if res, err := st.ReleaseLostHostWorker(t.Context(), rel); err != nil || !res.Saved {
		t.Errorf("after two hours: %+v err=%v", res, err)
	}
	_ = st.Close()
	if err := st.NoteListening(t.Context(), rel.Now); err == nil {
		t.Error("a database error was hidden")
	}
}
