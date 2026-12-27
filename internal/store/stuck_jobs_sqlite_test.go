//go:build !localtest

package store

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/core"
)

func TestStuckJobActionsAreClaimedOnceAndDurable(t *testing.T) {
	ctx, path := context.Background(), filepath.Join(t.TempDir(), "db")
	st, err := OpenSQLite(path)
	if err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, 12, 22, 0, 0, 0, 0, time.UTC)
	newer := StuckJobAction{ID: "b", Kind: StuckJobRerun, State: "cancelling", CreatedAt: at, UpdatedAt: at}
	// Written first, when the clock was ahead.
	older := StuckJobAction{ID: "a", Kind: StuckJobRefresh, State: "requested", CreatedAt: at.Add(time.Hour), UpdatedAt: at.Add(time.Hour)}
	for _, a := range []StuckJobAction{older, newer} {
		if ok, err := st.ClaimStuckJobAction(ctx, a); err != nil || !ok {
			t.Fatalf("claim %s: %v %v", a.ID, ok, err)
		}
	}
	again := newer
	again.State = "overwritten"
	if ok, err := st.ClaimStuckJobAction(ctx, again); err != nil || ok {
		t.Fatalf("second claim: %v %v", ok, err)
	}
	older.State = "helped"
	if err := st.UpdateStuckJobAction(ctx, older); err != nil {
		t.Fatal(err)
	}
	if err := st.UpdateStuckJobAction(ctx, StuckJobAction{ID: "missing"}); err == nil {
		t.Fatal("updating a missing action succeeded")
	}
	_ = st.Close()
	if st, err = OpenSQLite(path); err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	got, err := st.ListStuckJobActions(ctx)
	if err != nil || len(got) != 2 || got[0].ID != "a" || got[0].State != "helped" || got[1].State != "cancelling" {
		t.Fatalf("got %+v %v", got, err)
	}
	if err := st.DeleteStuckJobAction(ctx, "a"); err != nil {
		t.Fatal(err)
	}
	if got, _ = st.ListStuckJobActions(ctx); len(got) != 1 {
		t.Fatalf("after delete: %+v", got)
	}
}

func TestListStuckJobEventsReturnsOnlyTheWatchdogs(t *testing.T) {
	ctx := context.Background()
	st, err := OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	for _, e := range []core.AuditEvent{{Actor: StuckJobActor, Action: "1"}, {Actor: "admin", Action: "2"}, {Actor: StuckJobActor, Action: "3"}, {Actor: StuckJobActor, Action: "4"}} {
		if err := st.AppendAudit(ctx, e); err != nil {
			t.Fatal(err)
		}
	}
	got, err := st.ListStuckJobEvents(ctx, 2)
	if err != nil || len(got) != 2 || got[0].Action != "4" || got[1].Action != "3" {
		t.Fatalf("got %+v %v", got, err)
	}
}
