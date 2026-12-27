//go:build !localtest

package store

import (
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/agent"
	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/provider"
)

func TestPruneRetentionAgeAndRowCapRollsUpProviderDeleteSummary(t *testing.T) {
	ctx := t.Context()
	s, err := OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	base := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	insertAudit := func(action, result, detail string, at time.Time) {
		t.Helper()
		if err := s.AppendAudit(ctx, core.AuditEvent{
			Actor:        "agent:h1",
			Action:       action,
			ResourceType: "worker",
			ResourceID:   "w1",
			Result:       result,
			SafeDetail:   detail,
			CreatedAt:    at,
		}); err != nil {
			t.Fatal(err)
		}
	}
	insertDeleteResult := func(id string, at time.Time) {
		t.Helper()
		if _, err := s.db.ExecContext(ctx, `INSERT INTO provider_delete_results(command_id,observed_at) VALUES(?,?)`, id, at.UTC().Format(time.RFC3339Nano)); err != nil {
			t.Fatal(err)
		}
	}

	// Old rows (> 90 days) that should be pruned by age.
	old1 := base.Add(-100 * 24 * time.Hour)
	old2 := base.Add(-95 * 24 * time.Hour)
	insertAudit("provider_delete_result", "agent_reported_success", "agent_duration_ns=1000", old1)
	insertAudit("provider_delete_result", "agent_reported_failure", "agent_duration_ns=2000", old2)
	insertAudit("reconcile", "error", "old error", old1)
	insertDeleteResult("cmd-old-1", old1)
	insertDeleteResult("cmd-old-2", old2)

	// Recent rows (< 90 days) that should survive age pruning.
	new1 := base.Add(-10 * 24 * time.Hour)
	new2 := base.Add(-5 * 24 * time.Hour)
	new3 := base.Add(-1 * 24 * time.Hour)
	insertAudit("provider_delete_result", "agent_reported_success", "agent_duration_ns=4000", new1)
	insertAudit("reconcile", "ok", "recent-1", new2)
	insertAudit("provider_delete_result", "agent_reported_failure", "agent_duration_ns=8000", new3)
	insertDeleteResult("cmd-new-1", new1)
	insertDeleteResult("cmd-new-2", new2)
	insertDeleteResult("cmd-new-3", new3)

	res, err := s.PruneRetention(ctx, base, RetentionOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if res.AuditEventsDeleted != 3 || res.ProviderDeleteResultsDeleted != 2 {
		t.Fatalf("age prune counts = %+v, want 3 audit / 2 delete results", res)
	}

	summary, err := s.ProviderDeleteSummary(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if summary.Reports != 4 || summary.Failures != 2 || summary.Measured != 4 || summary.DurationTotalNanos != 15000 {
		t.Fatalf("summary after age prune = %+v", summary)
	}
	if summary.FirstObservedAt == nil || !summary.FirstObservedAt.Equal(old1) {
		t.Fatalf("FirstObservedAt = %v, want %v", summary.FirstObservedAt, old1)
	}
	if summary.LastObservedAt == nil || !summary.LastObservedAt.Equal(new3) {
		t.Fatalf("LastObservedAt = %v, want %v", summary.LastObservedAt, new3)
	}

	// Now enforce a tight global audit row cap (1 non-delete row) and delete-result cap (2 rows).
	// provider_delete_result audit rows are excluded from AuditMaxRows so WorkerLifecycleEvidence
	// keeps them for the full DeleteResultRetention window.
	insertAudit("reconcile", "ok", "recent-2", new3)
	res, err = s.PruneRetention(ctx, base, RetentionOptions{
		AuditRetention:        365 * 24 * time.Hour,
		AuditMaxRows:          1,
		DeleteResultRetention: 365 * 24 * time.Hour,
		DeleteResultMaxRows:   2,
		BatchSize:             1,
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.AuditEventsDeleted != 1 || res.ProviderDeleteResultsDeleted != 1 {
		t.Fatalf("cap prune counts = %+v, want 1 audit / 1 delete result", res)
	}

	evidence, err := s.ReadWorkerLifecycle(ctx, "w1", "h1")
	if err != nil {
		t.Fatal(err)
	}
	if len(evidence.DeleteReports) != 2 {
		t.Fatalf("expected 2 surviving provider_delete_result rows for WorkerLifecycle, got %d", len(evidence.DeleteReports))
	}

	summary, err = s.ProviderDeleteSummary(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if summary.Reports != 4 || summary.Failures != 2 || summary.Measured != 4 || summary.DurationTotalNanos != 15000 {
		t.Fatalf("summary after cap prune = %+v", summary)
	}
	if summary.FirstObservedAt == nil || !summary.FirstObservedAt.Equal(old1) {
		t.Fatalf("FirstObservedAt after cap prune = %v, want %v", summary.FirstObservedAt, old1)
	}
	if summary.LastObservedAt == nil || !summary.LastObservedAt.Equal(new3) {
		t.Fatalf("LastObservedAt after cap prune = %v, want %v", summary.LastObservedAt, new3)
	}
}

func TestPruneRetentionBatchedAndSkipsMalformedCreatedAt(t *testing.T) {
	ctx := t.Context()
	s, err := OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	old := now.Add(-100 * 24 * time.Hour)
	for i := 0; i < 5; i++ {
		if err := s.AppendAudit(ctx, core.AuditEvent{
			Actor:        "agent:h1",
			Action:       "provider_delete_result",
			ResourceType: "worker",
			ResourceID:   "w1",
			Result:       "agent_reported_success",
			SafeDetail:   "agent_duration_ns=100",
			CreatedAt:    old,
		}); err != nil {
			t.Fatal(err)
		}
	}
	// An entirely malformed batch must still be removed, without adding
	// failures or measurements. SQLite accepts date-only strings, Go does not.
	for _, stamp := range []string{"0000-not-a-timestamp", "2000-01-01", "2001-02-29T00:00:00Z"} {
		if _, err := s.db.ExecContext(ctx, `INSERT INTO audit_events(actor,action,resource_type,resource_id,result,safe_detail,created_at)
VALUES('agent:h1','provider_delete_result','worker','w1','agent_reported_failure','agent_duration_ns=50',?)`, stamp); err != nil {
			t.Fatal(err)
		}
	}
	before, err := s.ProviderDeleteSummary(ctx)
	if err != nil {
		t.Fatal(err)
	}
	res, err := s.PruneRetention(ctx, now, RetentionOptions{BatchSize: 2})
	if err != nil {
		t.Fatal(err)
	}
	if res.AuditEventsDeleted != 8 {
		t.Fatalf("AuditEventsDeleted = %d, want 8", res.AuditEventsDeleted)
	}

	summary, err := s.ProviderDeleteSummary(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(summary, before) || summary.Reports != 5 || summary.Failures != 0 || summary.Measured != 5 || summary.DurationTotalNanos != 500 {
		t.Fatalf("before = %+v, after = %+v", before, summary)
	}
	if summary.FirstObservedAt == nil || !summary.FirstObservedAt.Equal(old) {
		t.Fatalf("FirstObservedAt = %v, want %v", summary.FirstObservedAt, old)
	}
}

func TestLifecycleIndexesUsedByQueryPlanner(t *testing.T) {
	ctx := t.Context()
	s, err := OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	cases := []struct {
		name      string
		query     string
		args      []any
		wantIndex string
	}{
		{
			name:      "ack prune delete",
			query:     `EXPLAIN QUERY PLAN DELETE FROM agent_commands WHERE acked_at IS NOT NULL AND acked_at < ?`,
			args:      []any{"2026-12-20T00:00:00.000000000Z"},
			wantIndex: "idx_agent_commands_acked_at",
		},
		{
			name:      "deleted workers with expired creates",
			query:     "EXPLAIN QUERY PLAN " + unconfirmedDeletedQuery,
			wantIndex: "idx_workers_unconfirmed_create",
		},
		{
			name:      "archive host workers scan",
			query:     `EXPLAIN QUERY PLAN ` + hostArchiveNonDeletedWorkersQuery,
			args:      []any{"h1"},
			wantIndex: "idx_workers_host_non_deleted",
		},
		{
			name:      "provider_delete_results age prune",
			query:     `EXPLAIN QUERY PLAN DELETE FROM provider_delete_results WHERE observed_at < ?`,
			args:      []any{"2026-12-20T00:00:00.000000000Z"},
			wantIndex: "idx_provider_delete_results_observed_at",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rows, err := s.db.QueryContext(ctx, tc.query, tc.args...)
			if err != nil {
				t.Fatal(err)
			}
			defer rows.Close()
			var details []string
			found := false
			for rows.Next() {
				var id, parent, unused int
				var detail string
				if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
					t.Fatal(err)
				}
				details = append(details, detail)
				if strings.Contains(detail, tc.wantIndex) {
					found = true
				}
			}
			if err := rows.Err(); err != nil {
				t.Fatal(err)
			}
			if !found {
				t.Fatalf("expected index %q in query plan, got:\n%s", tc.wantIndex, strings.Join(details, "\n"))
			}
		})
	}
}

func TestArchiveHostIgnoresDeletedHistory(t *testing.T) {
	ctx := t.Context()
	s, err := OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	if err := s.UpsertHost(ctx, core.Host{
		ID:         "h1",
		Name:       "host-1",
		State:      core.HostOffline,
		LastSeenAt: now.Add(-2 * time.Hour),
	}); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 200; i++ {
		if err := s.UpsertWorker(ctx, core.Worker{
			ID:     fmt.Sprintf("del-%03d", i),
			HostID: "h1",
			State:  core.WorkerDeleted,
		}); err != nil {
			t.Fatal(err)
		}
	}
	// Non-deleted worker on another host must not block h1.
	if err := s.UpsertWorker(ctx, core.Worker{
		ID:     "live-other",
		HostID: "h2",
		State:  core.WorkerReady,
	}); err != nil {
		t.Fatal(err)
	}

	archived, err := s.ArchiveHost(ctx, "h1", "", now)
	if err != nil || archived.State != core.HostArchived {
		t.Fatalf("expected ArchiveHost to succeed, got %+v, %v", archived, err)
	}
}

func TestRetentionPreservesUnacknowledgedDeleteClaims(t *testing.T) {
	for _, rule := range []string{"age", "cap"} {
		t.Run(rule, func(t *testing.T) {
			ctx := t.Context()
			s, err := OpenSQLite(":memory:")
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			now := time.Now().UTC()
			event := core.AuditEvent{Action: "provider_delete_result", Result: "agent_reported_success"}
			if err := s.UpsertHost(ctx, core.Host{ID: "host", Provider: "docker"}); err != nil {
				t.Fatal(err)
			}
			for _, id := range []string{"lost", "new"} {
				w := core.Worker{ID: id, HostID: "host", ProviderID: "docker", ProviderHandle: "container-" + id, State: core.WorkerCleanupPending}
				if err := s.UpsertWorker(ctx, w); err != nil {
					t.Fatal(err)
				}
				handle := provider.WorkerHandle{HostID: w.HostID, ProviderID: w.ProviderHandle}
				if err := s.EnqueueCommand(ctx, "host", agent.Command{ID: id, WorkerID: id, Type: agent.CommandDelete, Provider: w.ProviderID, Handle: &handle, CreatedAt: now}); err != nil {
					t.Fatal(err)
				}
				if inserted, err := s.RecordProviderDeleteResult(ctx, id, "host", id, event); err != nil || !inserted {
					t.Fatalf("claim %s: %t, %v", id, inserted, err)
				}
			}
			if err := s.AckCommand(ctx, "new", now); err != nil {
				t.Fatal(err)
			}
			if _, err := s.db.ExecContext(ctx, "UPDATE provider_delete_results SET observed_at=? WHERE command_id='lost'", now.Add(-24*time.Hour).Format(time.RFC3339Nano)); err != nil {
				t.Fatal(err)
			}
			opts := RetentionOptions{BatchSize: 1}
			if rule == "age" {
				opts.DeleteResultRetention = time.Hour
			} else {
				opts.DeleteResultMaxRows = 1
			}
			if _, err := s.PruneRetention(ctx, now, opts); err != nil {
				t.Fatal(err)
			}
			if inserted, err := s.RecordProviderDeleteResult(ctx, "lost", "host", "lost", event); err != nil || inserted {
				t.Errorf("replayed claim inserted=%t, err=%v", inserted, err)
			}
			if got, err := s.ProviderDeleteSummary(ctx); err != nil || got.Reports != 2 {
				t.Fatalf("summary = %+v, %v", got, err)
			}
			if err := s.AckCommand(ctx, "lost", now); err != nil {
				t.Fatal(err)
			}
			if res, err := s.PruneRetention(ctx, now, opts); err != nil || res.ProviderDeleteResultsDeleted != 1 {
				t.Fatalf("after ACK: %+v, %v", res, err)
			}
			if inserted, err := s.RecordProviderDeleteResult(ctx, "lost", "host", "lost", event); err != nil || inserted {
				t.Fatalf("late callback reclaimed acknowledged command: %t, %v", inserted, err)
			}
		})
	}
}

func TestProviderDeleteRollupOrdersFractionalSeconds(t *testing.T) {
	ctx := t.Context()
	s, err := OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	first, last := base.Add(100*time.Millisecond), base.Add(110*time.Millisecond+time.Nanosecond)
	for _, at := range []time.Time{last, first} {
		if err := s.AppendAudit(ctx, core.AuditEvent{Action: "provider_delete_result", CreatedAt: at}); err != nil {
			t.Fatal(err)
		}
	}
	res, err := s.PruneRetention(ctx, base.Add(100*24*time.Hour), RetentionOptions{})
	if err != nil || res.AuditEventsDeleted != 2 {
		t.Fatalf("prune = %+v, %v", res, err)
	}
	got, err := s.ProviderDeleteSummary(ctx)
	if err != nil || got.FirstObservedAt == nil || !got.FirstObservedAt.Equal(first) || got.LastObservedAt == nil || !got.LastObservedAt.Equal(last) {
		t.Fatalf("rollup = %+v, %v", got, err)
	}
}

func TestProviderDeleteSummaryDuringPruning(t *testing.T) {
	ctx := t.Context()
	s, err := OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	now := time.Now().UTC()
	const reports = 100
	for range reports {
		if err := s.AppendAudit(ctx, core.AuditEvent{Action: "provider_delete_result", CreatedAt: now.Add(-100 * 24 * time.Hour)}); err != nil {
			t.Fatal(err)
		}
	}
	done := make(chan error, 1)
	go func() {
		res, err := s.PruneRetention(ctx, now, RetentionOptions{BatchSize: 1})
		if err == nil && res.AuditEventsDeleted != reports {
			err = fmt.Errorf("pruned %d reports", res.AuditEventsDeleted)
		}
		done <- err
	}()
	for {
		got, err := s.ProviderDeleteSummary(ctx)
		if err != nil || got.Reports != reports {
			<-done
			t.Fatalf("summary during pruning = %+v, %v", got, err)
		}
		select {
		case err := <-done:
			if err != nil {
				t.Fatal(err)
			}
			return
		default:
		}
	}
}

// Records written while the clock was a year ahead must not push out new ones.
func TestRowLimitsIgnoreFutureDates(t *testing.T) {
	ctx := t.Context()
	s, err := OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	now := time.Now().UTC().Truncate(time.Second)
	for i, at := range []time.Time{now.Add(-3 * time.Hour), now.AddDate(1, 0, -1), now.AddDate(1, 0, 0), now.Add(-2 * time.Hour), now.Add(-time.Hour), now.Add(time.Minute)} {
		id := fmt.Sprint(i)
		if _, err := s.db.ExecContext(ctx, `INSERT INTO provider_delete_results(command_id,observed_at) VALUES(?,?)`, id, at.Format(time.RFC3339Nano)); err != nil {
			t.Fatal(err)
		}
		if err := s.UpsertWorker(ctx, core.Worker{ID: id, State: core.WorkerDeleted, JobDiagnostics: &core.JobDiagnostics{RunnerLog: "tail", CapturedAt: at}}); err != nil {
			t.Fatal(err)
		}
	}
	left := func(query string) (out string) {
		t.Helper()
		if err := s.db.QueryRowContext(ctx, query).Scan(&out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	for _, tc := range []struct {
		rows                 int
		results, diagnostics string
	}{{5, "1,2,3,4,5", "0,2,3,4,5"}, {4, "2,3,4,5", "0,3,4,5"}, {3, "3,4,5", "3,4,5"}, {2, "4,5", "4,5"}} {
		if _, err := s.PruneRetention(ctx, now, RetentionOptions{DeleteResultMaxRows: tc.rows, JobDiagnosticsMaxRows: tc.rows}); err != nil {
			t.Fatal(err)
		}
		if got := left(`SELECT group_concat(command_id) FROM (SELECT command_id FROM provider_delete_results ORDER BY command_id)`); got != tc.results {
			t.Errorf("limit %d: delete results %s, want %s", tc.rows, got, tc.results)
		}
		if got := left(`SELECT group_concat(id) FROM (SELECT id FROM workers WHERE json_extract(data,'$.jobDiagnostics') IS NOT NULL ORDER BY id)`); got != tc.diagnostics {
			t.Errorf("limit %d: diagnostics %s, want %s", tc.rows, got, tc.diagnostics)
		}
	}
}
