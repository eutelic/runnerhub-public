//go:build !localtest

package store

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func testOperation(id string) Operation {
	now := time.Now().UTC()
	return Operation{
		ID: id, Kind: "host-bootstrap", Target: "compute", Actor: "admin",
		State: "queued", Step: "request-accepted", Detail: "Request accepted",
		StartedAt: now, UpdatedAt: now, LastProgressAt: now,
		Events: []OperationEvent{{State: "queued", Step: "request-accepted", At: now}},
	}
}

func TestOperationPersistenceAndDeduplication(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "runnerhub.sqlite")
	st, err := OpenSQLite(path)
	if err != nil {
		t.Fatal(err)
	}
	first := testOperation("op-one")
	got, reused, err := st.StartOperation(ctx, first)
	if err != nil || reused || got.ID != "op-one" {
		t.Fatalf("first=%+v reused=%v err=%v", got, reused, err)
	}
	second := testOperation("op-two")
	got, reused, err = st.StartOperation(ctx, second)
	if err != nil || !reused || got.ID != "op-one" {
		t.Fatalf("second=%+v reused=%v err=%v", got, reused, err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}

	reopened, err := OpenSQLite(path)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	loaded, err := reopened.GetOperation(ctx, "op-one")
	if err != nil || loaded.State != "unknown" || loaded.Step != "server-restarted" {
		t.Fatalf("restarted operation must be unknown: %+v err=%v", loaded, err)
	}
	if len(loaded.Events) != 2 {
		t.Fatalf("restart lost event history: %+v", loaded.Events)
	}
	got, reused, err = reopened.StartOperation(ctx, second)
	if err != nil || reused || got.ID != "op-two" {
		t.Fatalf("new after restart=%+v reused=%v err=%v", got, reused, err)
	}
	got, reused, err = reopened.StartOperation(ctx, testOperation("op-three"))
	if err != nil || !reused || got.ID != "op-two" {
		t.Fatalf("duplicate after restart=%+v reused=%v err=%v", got, reused, err)
	}
	second.State = "succeeded"
	second.Step = "agent-ready"
	second.UpdatedAt = time.Now().UTC()
	if err := reopened.UpdateOperation(ctx, second); err != nil {
		t.Fatal(err)
	}
	third := testOperation("op-three")
	got, reused, err = reopened.StartOperation(ctx, third)
	if err != nil || reused || got.ID != "op-three" {
		t.Fatalf("after completion=%+v reused=%v err=%v", got, reused, err)
	}
}

func TestStaleOperationBecomesUnknownButRetainsHistory(t *testing.T) {
	ctx := context.Background()
	st, err := OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	op := testOperation("op-stale")
	if _, _, err := st.StartOperation(ctx, op); err != nil {
		t.Fatal(err)
	}
	op.UpdatedAt = time.Now().Add(-13 * time.Minute).UTC()
	if err := st.UpdateOperation(ctx, op); err != nil {
		t.Fatal(err)
	}
	loaded, err := st.GetOperation(ctx, op.ID)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.State != "unknown" || loaded.Step != "outcome-unknown" || loaded.EndedAt == nil {
		t.Fatalf("stale=%+v", loaded)
	}
	if len(loaded.Events) != 2 || loaded.Events[0].Step != "request-accepted" {
		t.Fatalf("history was lost: %+v", loaded.Events)
	}
	if !strings.Contains(loaded.Detail, "Verify the host") {
		t.Fatalf("detail=%q", loaded.Detail)
	}
	next := testOperation("op-next")
	got, reused, err := st.StartOperation(ctx, next)
	if err != nil || reused || got.ID != "op-next" {
		t.Fatalf("next=%+v reused=%v err=%v", got, reused, err)
	}
}

func TestListOperationsOrdersByTimeNotText(t *testing.T) {
	ctx := context.Background()
	st, err := OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	// Rows written by earlier releases in variable-width RFC3339Nano, where
	// text order disagrees with time order within one millisecond.
	for _, r := range []struct{ id, at string }{
		{"op-old", "2026-12-05T10:00:00.12Z"},
		{"op-mid", "2026-12-05T10:00:00.1201Z"},
		{"op-new", "2026-12-05T10:00:00.123Z"},
		// 30 characters like the canonical layout, but 15:00:00 UTC.
		{"op-offset", "2026-12-05T10:00:00.1234-05:00"},
	} {
		at, _ := time.Parse(time.RFC3339Nano, r.at)
		raw, _ := json.Marshal(Operation{ID: r.id, Kind: OperationKindDeployerInstall, Target: r.id, State: "succeeded", Step: "done", StartedAt: at, UpdatedAt: at})
		if _, err := st.db.ExecContext(ctx, `INSERT INTO operations(id,kind,target,state,data,updated_at) VALUES(?,?,?,?,?,?)`,
			r.id, OperationKindDeployerInstall, r.id, "succeeded", raw, r.at); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.migrateOperations(ctx); err != nil {
		t.Fatal(err)
	}
	got, err := st.ListOperations(ctx, 4)
	if err != nil || len(got) != 4 || got[0].ID != "op-offset" || got[1].ID != "op-new" || got[2].ID != "op-mid" || got[3].ID != "op-old" {
		t.Fatalf("operations = %+v, %v", got, err)
	}
	var stored string
	for id, want := range map[string]string{
		"op-old":    "2026-12-05T10:00:00.120000000Z",
		"op-offset": "2026-12-05T15:00:00.123400000Z",
	} {
		if err := st.db.QueryRowContext(ctx, `SELECT updated_at FROM operations WHERE id=?`, id).Scan(&stored); err != nil || stored != want {
			t.Fatalf("normalized %s updated_at = %q, %v, want %q", id, stored, err, want)
		}
	}
	// New writes use the same fixed width.
	now := time.Date(2026, 12, 5, 11, 0, 0, 5, time.FixedZone("EST", -5*3600))
	if _, _, err := st.StartOperation(ctx, Operation{ID: "op-fresh", Kind: OperationKindDeployerInstall, Target: "fresh", State: "succeeded", Step: "done", StartedAt: now, UpdatedAt: now}); err != nil {
		t.Fatal(err)
	}
	if err := st.db.QueryRowContext(ctx, `SELECT updated_at FROM operations WHERE id='op-fresh'`).Scan(&stored); err != nil || stored != "2026-12-05T16:00:00.000000005Z" {
		t.Fatalf("new updated_at = %q, %v", stored, err)
	}
}

func TestNormalizeOperationTimesKeepsConcurrentNewerWrite(t *testing.T) {
	ctx := context.Background()
	st, err := OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if _, err := st.db.ExecContext(ctx, `INSERT INTO operations(id,kind,target,state,data,updated_at) VALUES('op-1','k','t','succeeded','{}','2026-12-05T10:00:00.12Z')`); err != nil {
		t.Fatal(err)
	}
	fixed, err := st.legacyOperationTimes(ctx)
	if err != nil || fixed["op-1"] != [2]string{"2026-12-05T10:00:00.12Z", "2026-12-05T10:00:00.120000000Z"} {
		t.Fatalf("scan = %v, %v", fixed, err)
	}
	// Another writer updates the row between the migration's scan and rewrite.
	newer := operationTime(time.Date(2026, 12, 5, 11, 0, 0, 0, time.UTC))
	if _, err := st.db.ExecContext(ctx, `UPDATE operations SET updated_at=? WHERE id='op-1'`, newer); err != nil {
		t.Fatal(err)
	}
	if err := st.rewriteOperationTimes(ctx, fixed); err != nil {
		t.Fatal(err)
	}
	var stored string
	if err := st.db.QueryRowContext(ctx, `SELECT updated_at FROM operations WHERE id='op-1'`).Scan(&stored); err != nil || stored != newer {
		t.Fatalf("updated_at = %q, %v; the newer write was overwritten", stored, err)
	}
}
