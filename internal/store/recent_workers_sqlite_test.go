//go:build !localtest

package store

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/core"
)

func TestRecentWorkersForWindowUsesIndexesAndExcludesOldDeleted(t *testing.T) {
	ctx := context.Background()
	db, err := OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	cutoff := now.Add(-7 * 24 * time.Hour)

	setUpdatedAt := func(id string, at time.Time) {
		t.Helper()
		if _, err := db.db.ExecContext(ctx, `UPDATE workers SET updated_at=? WHERE id=?`, at.UTC().Format(time.RFC3339Nano), id); err != nil {
			t.Fatal(err)
		}
	}

	seed := []struct {
		worker    core.Worker
		updatedAt time.Time
		want      bool
	}{
		{core.Worker{ID: "old-live-busy", State: core.WorkerBusy}, cutoff.Add(-30 * 24 * time.Hour), true},
		{core.Worker{ID: "old-live-failed", State: core.WorkerFailed}, cutoff.Add(-10 * 24 * time.Hour), true},
		{core.Worker{ID: "old-deleted", State: core.WorkerDeleted}, cutoff.Add(-time.Second), false},
		{core.Worker{ID: "boundary-deleted", State: core.WorkerDeleted}, cutoff, true},
		{core.Worker{ID: "recent-deleted-a", State: core.WorkerDeleted}, cutoff.Add(time.Hour), true},
		{core.Worker{ID: "recent-deleted-b", State: core.WorkerDeleted}, cutoff.Add(time.Hour), true},
		{core.Worker{ID: "new-live", State: core.WorkerCompleted}, now, true},
	}

	for _, tc := range seed {
		if err := db.UpsertWorker(ctx, tc.worker); err != nil {
			t.Fatal(err)
		}
		setUpdatedAt(tc.worker.ID, tc.updatedAt)
	}

	got, err := db.ListWorkersForWindow(ctx, cutoff)
	if err != nil {
		t.Fatal(err)
	}

	wantOrder := []string{
		"new-live",
		"recent-deleted-b",
		"recent-deleted-a",
		"boundary-deleted",
		"old-live-failed",
		"old-live-busy",
	}
	if len(got) != len(wantOrder) {
		t.Fatalf("got %d workers, want %d (%v)", len(got), len(wantOrder), got)
	}
	for i, wantID := range wantOrder {
		if got[i].ID != wantID {
			t.Fatalf("order[%d]=%s, want %s", i, got[i].ID, wantID)
		}
	}

	// Verify EXPLAIN QUERY PLAN uses both indexes without scanning the full table.
	rows, err := db.db.QueryContext(ctx, "EXPLAIN QUERY PLAN "+recentWorkersWindowQuery, cutoff.UTC().Format("2006-01-02T15:04:05.000000000Z"))
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var planLines []string
	var usedNonDeleted, usedHistory bool
	for rows.Next() {
		var id, parent, unused int
		var detail string
		if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatal(err)
		}
		planLines = append(planLines, detail)
		usedNonDeleted = usedNonDeleted || strings.Contains(detail, "idx_workers_non_deleted")
		usedHistory = usedHistory || strings.Contains(detail, "idx_workers_updated_history")
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	t.Logf("EXPLAIN QUERY PLAN:\n%s", strings.Join(planLines, "\n"))
	if !usedNonDeleted || !usedHistory {
		t.Fatalf("expected both idx_workers_non_deleted and idx_workers_updated_history, got:\n%s", strings.Join(planLines, "\n"))
	}
}

func TestRecentWorkersForWindowTimestampFormatEdgeCase(t *testing.T) {
	ctx := context.Background()
	db, err := OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	// Insert deleted workers with RFC3339Nano strings around T10:00:05Z.
	// Note that in ASCII, '.' (46) < 'Z' (90), so "T10:00:05.1Z" < "T10:00:05Z".
	rows := []struct {
		id        string
		updatedAt string
	}{
		{"before", "2026-01-01T10:00:04.9Z"},
		{"exact-zero-ns", "2026-01-01T10:00:05Z"},
		{"after-100ms", "2026-01-01T10:00:05.1Z"},
		{"after-600ms", "2026-01-01T10:00:05.6Z"},
	}
	for _, r := range rows {
		if err := db.UpsertWorker(ctx, core.Worker{ID: r.id, State: core.WorkerDeleted}); err != nil {
			t.Fatal(err)
		}
		if _, err := db.db.ExecContext(ctx, `UPDATE workers SET updated_at=? WHERE id=?`, r.updatedAt, r.id); err != nil {
			t.Fatal(err)
		}
	}

	cutoffExact := time.Date(2026, 1, 1, 10, 0, 5, 0, time.UTC)
	got, err := db.ListWorkersForWindow(ctx, cutoffExact)
	if err != nil {
		t.Fatal(err)
	}
	gotIDs := map[string]bool{}
	for _, w := range got {
		gotIDs[w.ID] = true
	}
	if gotIDs["before"] {
		t.Fatalf("expected 'before' to be excluded at cutoff %v", cutoffExact)
	}
	for _, want := range []string{"exact-zero-ns", "after-100ms", "after-600ms"} {
		if !gotIDs[want] {
			t.Fatalf("expected %q to be included at cutoff %v, got %v", want, cutoffExact, gotIDs)
		}
	}

	cutoffHalf := time.Date(2026, 1, 1, 10, 0, 5, 500_000_000, time.UTC)
	gotHalf, err := db.ListWorkersForWindow(ctx, cutoffHalf)
	if err != nil {
		t.Fatal(err)
	}
	gotHalfIDs := map[string]bool{}
	for _, w := range gotHalf {
		gotHalfIDs[w.ID] = true
	}
	if gotHalfIDs["before"] || gotHalfIDs["after-100ms"] {
		t.Fatalf("expected 'before' and 'after-100ms' to be excluded at cutoff %v, got %v", cutoffHalf, gotHalfIDs)
	}
	if !gotHalfIDs["after-600ms"] {
		t.Fatalf("expected 'after-600ms' to be included at cutoff %v, got %v", cutoffHalf, gotHalfIDs)
	}
}
