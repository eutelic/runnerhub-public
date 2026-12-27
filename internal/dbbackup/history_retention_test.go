//go:build !localtest && unix

package dbbackup

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/store"
)

// A snapshot from before a history sweep brings the deleted records back, and
// sweeping the restored database deletes the same ones again.
func TestRestoreBringsBackDeletedHistory(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "runnerhub.db")
	st := openTestStore(t, path)
	at := time.Now().UTC().AddDate(0, 0, -1)
	for i := range store.KeptPoolWorkers + 5 {
		if err := st.UpsertWorker(ctx, core.Worker{ID: fmt.Sprintf("w%02d", i), PoolID: "p", State: core.WorkerDeleted, FailureReason: "kept text", CreatedAt: at, UpdatedAt: at}); err != nil {
			t.Fatal(err)
		}
	}
	// The five first saved are the oldest. Move the clock instead of the records.
	sweep := func(st *store.SQLite) {
		t.Helper()
		res, err := st.PruneRetention(ctx, time.Now().AddDate(0, 0, 200), store.RetentionOptions{HistoryRetention: store.MinHistoryRetention})
		if err != nil || res.History.Deleted["workers"] != 5 {
			t.Fatalf("%+v %v", res.History, err)
		}
	}
	workers := func(st *store.SQLite, want int, oldest error) {
		t.Helper()
		all, err := st.ListWorkers(ctx)
		if err != nil || len(all) != want {
			t.Fatalf("%d workers, want %d: %v", len(all), want, err)
		}
		if w, err := st.GetWorker(ctx, "w00"); !errors.Is(err, oldest) || (err == nil && w.FailureReason != "kept text") {
			t.Fatalf("%+v %v", w, err)
		}
	}
	before := snapshotOf(t, path)
	sweep(st)
	workers(st, store.KeptPoolWorkers, store.ErrNotFound)
	after := snapshotOf(t, path)
	st.Close()

	for _, c := range []struct {
		snap   string
		want   int
		oldest error
	}{{before, store.KeptPoolWorkers + 5, nil}, {after, store.KeptPoolWorkers, store.ErrNotFound}, {before, store.KeptPoolWorkers + 5, nil}} {
		if _, err := Restore(ctx, path, c.snap); err != nil {
			t.Fatal(err)
		}
		restored := openTestStore(t, path)
		workers(restored, c.want, c.oldest)
		if c.oldest == nil {
			sweep(restored)
			workers(restored, store.KeptPoolWorkers, store.ErrNotFound)
		}
		restored.Close()
	}
}
