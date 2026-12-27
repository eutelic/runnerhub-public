//go:build !localtest

package store

import (
	"fmt"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/core"
)

func TestPlacementSnapshotHoldsHostWithRefusedRunner(t *testing.T) {
	db, err := OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	now := time.Now().UTC()
	for _, id := range []string{"good", "old"} {
		if err := db.UpsertHost(t.Context(), core.Host{ID: id, Name: id, State: core.HostOnline}); err != nil {
			t.Fatal(err)
		}
	}
	held := func() map[string]int {
		t.Helper()
		hosts, _, err := db.PlacementSnapshot(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		out := map[string]int{}
		for _, h := range hosts {
			out[h.ID] = len(h.HeldRunners)
		}
		return out
	}
	for i := range 3 {
		if got := held(); got["old"] != 0 {
			t.Fatalf("held after %d refusals", i)
		}
		at := now.Add(time.Duration(i-10) * time.Second)
		if err := db.UpsertWorker(t.Context(), core.Worker{ID: fmt.Sprint("w", i), HostID: "old", Isolation: core.IsolationHostPersistent, State: core.WorkerDeleted,
			RefusedRunnerVersion: "2.337.0", CreatedAt: at, FailedAt: at.Add(time.Second), UpdatedAt: at.Add(time.Second)}); err != nil {
			t.Fatal(err)
		}
	}
	if got := held(); got["old"] != 1 || got["good"] != 0 {
		t.Fatalf("held=%v, want only the outdated host", got)
	}
	db.Now = func() time.Time { return now.Add(core.RunnerRefusalRetry + time.Minute) }
	if got := held(); got["old"] != 0 {
		t.Fatalf("no retry: %v", got)
	}
}
