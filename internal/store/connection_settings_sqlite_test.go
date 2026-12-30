//go:build !localtest

package store

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/core"
)

// The driver drops a connection whose query was interrupted.
func TestCancelledQueryKeepsConnectionSettings(t *testing.T) {
	for _, options := range []string{"", "?_pragma=cache_size(-4000)"} {
		st, err := OpenSQLite(filepath.Join(t.TempDir(), "runnerhub.db") + options)
		if err != nil {
			t.Fatal(err)
		}
		defer st.Close()
		if _, err := st.db.Exec("CREATE TEMP TABLE first_connection(id)"); err != nil {
			t.Fatal(err)
		}
		// On a busy computer the time can run out before the query starts, which
		// leaves the connection alone. Then try again with more time.
		replaced := false
		for wait := 20 * time.Millisecond; !replaced && wait < 6*time.Second; wait *= 2 {
			ctx, cancel := context.WithTimeout(context.Background(), wait)
			_, err = st.db.ExecContext(ctx, "WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n) SELECT count(*) FROM n")
			cancel()
			if err == nil {
				t.Fatal("the endless query was not cancelled")
			}
			_, err = st.db.Exec("SELECT * FROM first_connection")
			replaced = err != nil
		}
		if !replaced {
			t.Fatal("the connection was not replaced, so this test shows nothing")
		}
		for name, want := range map[string]string{"busy_timeout": "5000", "foreign_keys": "1", "synchronous": "1", "journal_mode": "wal"} {
			var got string
			if err := st.db.QueryRow("PRAGMA " + name).Scan(&got); err != nil {
				t.Fatal(err)
			}
			if got != want {
				t.Errorf("options %q: %s = %s after a cancelled query, want %s", options, name, got, want)
			}
		}
	}
}

func queryPlan(t *testing.T, st *SQLite, query string, args ...any) string {
	t.Helper()
	rows, err := st.db.Query("EXPLAIN QUERY PLAN "+query, args...)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var plan []string
	for rows.Next() {
		var id, parent, unused int
		var detail string
		if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatal(err)
		}
		plan = append(plan, detail)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return strings.Join(plan, "\n")
}

func TestHistoryLookupsUseIndexes(t *testing.T) {
	st, err := OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	plan := queryPlan(t, st, recentPoolWorkersQuery, "pool", 5)
	if !strings.Contains(plan, "idx_workers_pool_history") || strings.Contains(plan, "TEMP B-TREE") {
		t.Errorf("pool history:\n%s", plan)
	}
	plan = queryPlan(t, st, scanPoolWorkersQuery, "pool", "2026")
	if !strings.Contains(plan, "idx_workers_pool_history") || strings.Contains(plan, "TEMP B-TREE") {
		t.Errorf("pool scan:\n%s", plan)
	}
	plan = queryPlan(t, st, latestHostRunnersQuery, "pool")
	if !strings.Contains(plan, "idx_workers_host_isolation_runner") || strings.Contains(plan, "TEMP B-TREE") || strings.Contains(plan, "SCAN w") {
		t.Errorf("host runners:\n%s", plan)
	}
	plan = queryPlan(t, st, workersByJobIDQuery, "1", "1", 5)
	if !strings.Contains(plan, "idx_workers_job_id") || !strings.Contains(plan, "idx_workers_github_job_id") || strings.Contains(plan, "SCAN") {
		t.Errorf("job lookup:\n%s", plan)
	}
}

func TestListRecentPoolWorkers(t *testing.T) {
	ctx := context.Background()
	st, err := OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	for _, w := range []core.Worker{
		{ID: "oldest", PoolID: "a", State: core.WorkerDeleted}, {ID: "other", PoolID: "b"},
		{ID: "newer", PoolID: "a", State: core.WorkerDeleted}, {ID: "newest", PoolID: "a"},
	} {
		if err := st.UpsertWorker(ctx, w); err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Millisecond)
	}
	got, err := st.ListRecentPoolWorkers(ctx, "a", 2)
	if err != nil || len(got) != 2 || got[0].ID != "newest" || got[1].ID != "newer" {
		t.Fatalf("%+v, %v", got, err)
	}
	for _, test := range []struct {
		cutoff time.Time
		visits int
		want   string
	}{{time.Time{}, 9, "newest newer oldest"}, {time.Time{}, 2, "newest newer"}, {time.Now().Add(time.Hour), 9, ""}} {
		var seen []string
		err := st.ScanPoolWorkers(ctx, "a", test.cutoff, func(w core.Worker, updated time.Time) bool {
			if time.Since(updated) > time.Minute {
				t.Errorf("%s updated at %v", w.ID, updated)
			}
			seen = append(seen, w.ID)
			return len(seen) < test.visits
		})
		if err != nil || strings.Join(seen, " ") != test.want {
			t.Errorf("visited %v, %v, want %q", seen, err, test.want)
		}
	}
	if _, err := st.db.Exec("UPDATE workers SET updated_at='unreadable' WHERE id='newer'"); err != nil {
		t.Fatal(err)
	}
	var seen []string
	if err := st.ScanPoolWorkers(ctx, "a", time.Time{}, func(w core.Worker, updated time.Time) bool {
		seen = append(seen, w.ID)
		return time.Since(updated) < time.Minute
	}); err != nil || strings.Join(seen, " ") != "newer newest oldest" {
		t.Errorf("with an unreadable time: visited %v, %v", seen, err)
	}
}

func TestWorkerReportsReadCommittedHistoryDuringWrite(t *testing.T) {
	st, err := OpenSQLite(filepath.Join(t.TempDir(), "runnerhub.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := st.UpsertWorker(ctx, core.Worker{ID: "worker", JobID: "123", State: core.WorkerDeleted}); err != nil {
		t.Fatal(err)
	}
	tx, err := st.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, "DELETE FROM workers"); err != nil {
		t.Fatal(err)
	}
	page, err := st.QueryWorkerHistory(ctx, WorkerHistoryQuery{JobID: "123", Limit: 10})
	if err != nil || page.Total != 1 {
		t.Fatalf("history during write: total=%d err=%v", page.Total, err)
	}
	workers, err := st.ListWorkersForReport(ctx, time.Time{})
	if err != nil || len(workers) != 1 {
		t.Fatalf("report during write: count=%d err=%v", len(workers), err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	page, err = st.QueryWorkerHistory(ctx, WorkerHistoryQuery{Limit: 10})
	if err != nil || page.Total != 0 {
		t.Fatalf("history after commit: total=%d err=%v", page.Total, err)
	}
}

// Admission reads the recent workers before each new job.
func TestLongReportHoldsUpNeitherDecisionsNorWrites(t *testing.T) {
	st, err := OpenSQLite(filepath.Join(t.TempDir(), "runnerhub.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	report, err := st.reports.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer report.Rollback()
	if err := st.UpsertWorker(ctx, core.Worker{ID: "worker", State: core.WorkerDeleted, UpdatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	workers, err := st.ListWorkersForWindow(ctx, time.Time{})
	if err != nil || len(workers) != 1 {
		t.Fatalf("a decision during a report: count=%d err=%v", len(workers), err)
	}
}
