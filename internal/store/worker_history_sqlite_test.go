//go:build !localtest

package store

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/eutelic/runnerhub/internal/core"
)

func TestSQLiteWorkerHistoryFilteringAndPaging(t *testing.T) {
	s, err := OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx := context.Background()
	now := time.Now().UTC()
	workers := []core.Worker{
		{ID: "worker-a", Repository: "eutelic/runnerhub", PoolID: "standard", HostID: "h1",
			State: core.WorkerDeleted, JobResult: "failure", JobName: "Compile_%", WorkflowRunID: 0,
			FailureReason: "disk full", UpdatedAt: now.Add(-2 * time.Minute)},
		{ID: "worker-b", Repository: "eutelic/runnerhub", PoolID: "publisher", HostID: "h2",
			State: core.WorkerBusy, JobName: "Publish", WorkflowRunID: 1245, UpdatedAt: now.Add(-time.Minute)},
		{ID: "worker-c", Repository: "another/repo", PoolID: "standard", HostID: "h1",
			State: core.WorkerCompleted, JobResult: "success", JobName: "Verify", UpdatedAt: now},
		{ID: "worker-d", Scope: core.GitHubScope{Owner: "Eutelic", Repository: "RunnerHub"},
			PoolID: "standard", HostID: "h1", State: core.WorkerFailed,
			FailureReason: "registration timeout", UpdatedAt: now.Add(time.Minute)},
	}
	for _, w := range workers {
		if err := s.UpsertWorker(ctx, w); err != nil {
			t.Fatal(err)
		}
	}
	all, err := s.QueryWorkerHistory(ctx, WorkerHistoryQuery{Limit: 2, Offset: 0})
	if err != nil {
		t.Fatal(err)
	}
	if all.Total != 4 || len(all.Items) != 2 || !all.HasMore {
		t.Fatalf("first page: %+v", all)
	}
	next, err := s.QueryWorkerHistory(ctx, WorkerHistoryQuery{Limit: 2, Offset: 2})
	if err != nil {
		t.Fatal(err)
	}
	if next.Total != 4 || len(next.Items) != 2 || next.HasMore {
		t.Fatalf("last page: %+v", next)
	}
	byRepo, err := s.QueryWorkerHistory(ctx, WorkerHistoryQuery{Limit: 10, Repository: "eutelic/runnerhub"})
	if err != nil {
		t.Fatal(err)
	}
	if byRepo.Total != 3 {
		t.Fatalf("repository fallback and case folding: %+v", byRepo)
	}
	failed, err := s.QueryWorkerHistory(ctx, WorkerHistoryQuery{Limit: 10, State: "failed"})
	if err != nil {
		t.Fatal(err)
	}
	if failed.Total != 2 {
		t.Fatalf("cleaned failed jobs not included: %+v", failed)
	}
	run, err := s.QueryWorkerHistory(ctx, WorkerHistoryQuery{Limit: 10, Search: "1245"})
	if err != nil {
		t.Fatal(err)
	}
	if run.Total != 1 || run.Items[0].ID != "worker-b" {
		t.Fatalf("run ID search: %+v", run)
	}
	for _, search := range []string{"_", "%"} {
		matched, err := s.QueryWorkerHistory(ctx, WorkerHistoryQuery{Limit: 10, Search: search})
		if err != nil {
			t.Fatal(err)
		}
		if matched.Total != 1 || matched.Items[0].ID != "worker-a" {
			t.Fatalf("wildcard %q must match literally: %+v", search, matched)
		}
	}
	missing, err := s.QueryWorkerHistory(ctx, WorkerHistoryQuery{Limit: 10, Search: "0"})
	if err != nil {
		t.Fatal(err)
	}
	if missing.Total != 0 {
		t.Fatalf("missing workflow run IDs matched zero: %+v", missing)
	}
	beyond, err := s.QueryWorkerHistory(ctx, WorkerHistoryQuery{Limit: 10, Offset: 10})
	if err != nil {
		t.Fatal(err)
	}
	if beyond.Total != 4 || beyond.Items == nil || len(beyond.Items) != 0 || beyond.HasMore {
		t.Fatalf("empty page: %+v", beyond)
	}
	_, err = s.QueryWorkerHistory(ctx, WorkerHistoryQuery{Limit: 101})
	if err == nil {
		t.Fatal("unbounded history page was accepted")
	}
}

func TestSQLiteWorkerHistoryUTCDateBounds(t *testing.T) {
	s, err := OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx := context.Background()
	for _, w := range []core.Worker{
		{ID: "old", State: core.WorkerCompleted, UpdatedAt: time.Date(2026, 10, 31, 23, 59, 59, 0, time.UTC)},
		{ID: "first", State: core.WorkerCompleted, UpdatedAt: time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)},
		{ID: "last", State: core.WorkerCompleted, UpdatedAt: time.Date(2026, 11, 2, 23, 59, 59, 0, time.UTC)},
		{ID: "new", State: core.WorkerCompleted, UpdatedAt: time.Date(2026, 11, 3, 0, 0, 0, 0, time.UTC)},
		// A missing updatedAt should fall back to the visible createdAt.
		{ID: "created-only", State: core.WorkerRequested, CreatedAt: time.Date(2026, 11, 2, 8, 0, 0, 0, time.UTC)},
		// An offset-bearing RFC3339 timestamp is normalized to UTC.
		{ID: "offset", State: core.WorkerCompleted, UpdatedAt: time.Date(2026, 11, 2, 23, 30, 0, 0, time.FixedZone("EST", -5*3600))},
	} {
		if err := s.UpsertWorker(ctx, w); err != nil {
			t.Fatal(err)
		}
	}
	page, err := s.QueryWorkerHistory(ctx, WorkerHistoryQuery{Limit: 25, From: "2026-11-01", To: "2026-11-02"})
	if err != nil {
		t.Fatal(err)
	}
	ids := map[string]bool{}
	for _, w := range page.Items {
		ids[w.ID] = true
	}
	for _, id := range []string{"first", "last", "created-only"} {
		if !ids[id] {
			t.Errorf("missing in UTC date window: %s", id)
		}
	}
	for _, id := range []string{"old", "new", "offset"} {
		if ids[id] {
			t.Errorf("outside UTC date window: %s", id)
		}
	}
	if page.Total != 3 {
		t.Fatalf("UTC date window: %+v", page)
	}
}

func TestSQLiteHistorySearchFindsGitHubJobID(t *testing.T) {
	s, err := OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.UpsertWorker(context.Background(), core.Worker{
		ID: "work-job-id", JobName: "Build", JobID: "984321654", State: core.WorkerDeleted,
		UpdatedAt: time.Date(2026, 11, 2, 0, 0, 0, 0, time.UTC),
	}); err != nil {
		t.Fatal(err)
	}
	matches, err := s.QueryWorkerHistory(context.Background(), WorkerHistoryQuery{
		Limit: 10, Search: "984321654",
	})
	if err != nil {
		t.Fatal(err)
	}
	if matches.Total != 1 || matches.Items[0].ID != "work-job-id" {
		t.Fatalf("GitHub job id search failed: %+v", matches)
	}
}

func TestBrokerAndRESTJobHistory(t *testing.T) {
	st, err := OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	w := core.Worker{ID: "worker", JobID: "b387886f-cb09-491b-b4ff-cf4442a90482", GitHubJobID: "984321654", State: core.WorkerDeleted}
	if err := st.UpsertWorker(t.Context(), w); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{w.JobID, w.GitHubJobID} {
		page, err := st.QueryWorkerHistory(t.Context(), WorkerHistoryQuery{JobID: id, Limit: 10})
		if err != nil || page.Total != 1 || page.Items[0].JobID != w.JobID || page.Items[0].GitHubJobID != w.GitHubJobID {
			t.Fatalf("history for %q: %+v %v", id, page, err)
		}
		rows, err := st.ListWorkersByJobID(t.Context(), id, 10)
		if err != nil || len(rows) != 1 || rows[0].ID != w.ID {
			t.Fatalf("timeline for %q: %+v %v", id, rows, err)
		}
	}
}

// The search first compares the raw record text. That must never hide a worker
// that the comparison of the single values would find.
func TestHistoryFiltersFindEveryValue(t *testing.T) {
	s, err := OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx := context.Background()
	w := core.Worker{ID: "Worker-A1", RunnerName: "hub-Pool_7", Repository: "Acme/app.js", JobName: `Test "x" <b> & \d 100% é`,
		FailureReason: "exit\tcode 1; it's done", JobID: "8842", GitHubJobID: "991177", WorkflowRunID: 555555555555, State: core.WorkerDeleted}
	scoped := core.Worker{ID: "w2", Scope: core.GitHubScope{Owner: "Contoso", Repository: "Site"}, State: core.WorkerBusy}
	for _, worker := range []core.Worker{w, scoped} {
		if err := s.UpsertWorker(ctx, worker); err != nil {
			t.Fatal(err)
		}
	}
	find := func(q WorkerHistoryQuery, id string) {
		t.Helper()
		q.Limit = 10
		page, err := s.QueryWorkerHistory(ctx, q)
		if err != nil {
			t.Fatal(err)
		}
		if page.Total != len(page.Items) || !slices.ContainsFunc(page.Items, func(w core.Worker) bool { return w.ID == id }) {
			t.Errorf("%+v did not find %s: total %d", q, id, page.Total)
		}
	}
	substrings := func(id string, values ...string) {
		t.Helper()
		for _, value := range values {
			for i := range value {
				for j := i + 1; j <= len(value); j++ {
					if part := value[i:j]; utf8.ValidString(part) && strings.TrimSpace(part) != "" {
						find(WorkerHistoryQuery{Search: part}, id)
					}
				}
			}
		}
	}
	substrings(w.ID, w.ID, w.RunnerName, w.Repository, w.JobName, w.FailureReason, w.JobID, w.GitHubJobID, "555555555555")
	substrings(scoped.ID, "Contoso/Site")

	for i, tc := range []struct {
		worker  core.Worker
		filters []string
	}{
		{core.Worker{State: core.WorkerDeleted, JobResult: "Success"}, []string{"succeeded", "completed", "success", "deleted", "DELETED"}},
		{core.Worker{State: core.WorkerDeleted, JobResult: "succeeded"}, []string{"succeeded", "completed"}},
		{core.Worker{State: core.WorkerDeleted, JobResult: "cancelled"}, []string{"canceled", "cancelled"}},
		{core.Worker{State: core.WorkerDeleted, JobResult: "failure"}, []string{"failed", "failure"}},
		{core.Worker{State: core.WorkerDeleted, FailureReason: "no space"}, []string{"failed"}},
		{core.Worker{State: core.WorkerFailed}, []string{"failed"}},
		{core.Worker{State: core.WorkerCleanupPending, JobResult: "idle-removed"}, []string{"cleanup_pending", "idle-removed"}},
	} {
		tc.worker.ID = fmt.Sprintf("state-%d", i)
		if err := s.UpsertWorker(ctx, tc.worker); err != nil {
			t.Fatal(err)
		}
		for _, state := range tc.filters {
			find(WorkerHistoryQuery{State: state}, tc.worker.ID)
		}
	}
}

func TestHistorySearchPagesAndCounts(t *testing.T) {
	s, err := OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx := context.Background()
	for i := range 25 {
		if err := s.UpsertWorker(ctx, core.Worker{ID: fmt.Sprintf("w-%02d", i), JobName: []string{"build", "test"}[i%2], State: core.WorkerDeleted}); err != nil {
			t.Fatal(err)
		}
	}
	var got []string
	for offset := 0; offset < 20; offset += 5 {
		page, err := s.QueryWorkerHistory(ctx, WorkerHistoryQuery{Limit: 5, Offset: offset, Search: "build"})
		if err != nil {
			t.Fatal(err)
		}
		if page.Total != 13 || page.HasMore != (offset+5 < 13) || page.Items == nil {
			t.Fatalf("offset %d: %+v", offset, page)
		}
		for _, w := range page.Items {
			got = append(got, w.ID)
		}
	}
	var want []string
	for i := 24; i >= 0; i -= 2 {
		want = append(want, fmt.Sprintf("w-%02d", i))
	}
	if !slices.Equal(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

func TestWorkerPagesAndHostHistoryUseIndexes(t *testing.T) {
	s, err := OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for query, want := range map[string]struct {
		index string
		args  []any
	}{
		workersPageQuery:       {"SEARCH workers USING INDEX sqlite_autoindex_workers_1 (id>?)", []any{"", 10}},
		poolWorkersPageQuery:   {"idx_workers_pool_history", []any{"", "p", 10}},
		recentHostWorkersQuery: {"idx_workers_host_history", []any{"h", 10}},
	} {
		rows, err := s.db.Query("EXPLAIN QUERY PLAN "+query, want.args...)
		if err != nil {
			t.Fatal(err)
		}
		var plan strings.Builder
		for rows.Next() {
			var id, parent, unused int
			var detail string
			if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
				t.Fatal(err)
			}
			plan.WriteString(detail + "\n")
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(plan.String(), want.index) {
			t.Errorf("%s\nplan: %s", query, plan.String())
		}
	}
}
