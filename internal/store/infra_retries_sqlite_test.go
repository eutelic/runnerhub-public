//go:build !localtest

package store

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/core"
)

func TestInfraRetriesAreClaimedOnceAndDurable(t *testing.T) {
	ctx, path := context.Background(), filepath.Join(t.TempDir(), "db")
	st, err := OpenSQLite(path)
	if err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, 12, 22, 0, 0, 0, 0, time.UTC)
	newer := InfraRetry{ID: "b", Kind: InfraRetryRerun, State: "sending", CreatedAt: at.Add(time.Hour), UpdatedAt: at.Add(time.Hour)}
	older := InfraRetry{ID: "a", Kind: InfraRetryLoss, State: "watching", CreatedAt: at, UpdatedAt: at}
	for _, a := range []InfraRetry{newer, older} {
		if ok, err := st.ClaimInfraRetry(ctx, a); err != nil || !ok {
			t.Fatalf("claim %s: %v %v", a.ID, ok, err)
		}
	}
	again := newer
	again.State = "overwritten"
	if ok, err := st.ClaimInfraRetry(ctx, again); err != nil || ok {
		t.Fatalf("second claim: %v %v", ok, err)
	}
	older.State = "skipped"
	if err := st.UpdateInfraRetry(ctx, older); err != nil {
		t.Fatal(err)
	}
	if err := st.UpdateInfraRetry(ctx, InfraRetry{ID: "missing"}); err == nil {
		t.Fatal("updating a missing action succeeded")
	}
	_ = st.Close()
	if st, err = OpenSQLite(path); err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	got, err := st.ListInfraRetries(ctx)
	if err != nil || len(got) != 2 || got[0].ID != "a" || got[0].State != "skipped" || got[1].State != "sending" {
		t.Fatalf("got %+v %v", got, err)
	}
	if err := st.DeleteInfraRetry(ctx, "a"); err != nil {
		t.Fatal(err)
	}
	if got, _ = st.ListInfraRetries(ctx); len(got) != 1 {
		t.Fatalf("after delete: %+v", got)
	}
}

func TestListInfraRetryEventsReturnsOnlyTheWatchdogs(t *testing.T) {
	ctx := context.Background()
	st, err := OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	for _, e := range []core.AuditEvent{{Actor: InfraRetryActor, Action: "1"}, {Actor: "admin", Action: "2"}, {Actor: InfraRetryActor, Action: "3"}, {Actor: InfraRetryActor, Action: "4"}} {
		if err := st.AppendAudit(ctx, e); err != nil {
			t.Fatal(err)
		}
	}
	got, err := st.ListInfraRetryEvents(ctx, 2)
	if err != nil || len(got) != 2 || got[0].Action != "4" || got[1].Action != "3" {
		t.Fatalf("got %+v %v", got, err)
	}
}
