//go:build !localtest

package store

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/core"
)

func TestWorkerRecordWithoutJobDiagnosticsIsUnchanged(t *testing.T) {
	w := core.Worker{ID: "w1", State: core.WorkerFailed, ProviderDiagnostics: "startup"}
	want, err := json.Marshal(w)
	if err != nil {
		t.Fatal(err)
	}
	got, err := marshal(w)
	if err != nil || string(got) != string(want) {
		t.Fatalf("stored worker changed:\n%s\n%s\n%v", got, want, err)
	}
}

func TestPruneRetentionClearsJobDiagnostics(t *testing.T) {
	ctx := t.Context()
	s, err := OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	days := []int{40, 20, 15, 13, 3, 2, 1}
	for i, age := range days {
		w := core.Worker{ID: fmt.Sprint("w", i), State: core.WorkerDeleted, FailureReason: "kept",
			JobDiagnostics: &core.JobDiagnostics{Trigger: core.JobDiagnosticsOOMKilled, RunnerLog: "tail", CapturedAt: now.AddDate(0, 0, -age)}}
		if err := s.UpsertWorker(ctx, w); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.UpsertWorker(ctx, core.Worker{ID: "none", State: core.WorkerDeleted}); err != nil {
		t.Fatal(err)
	}
	updatedAt := func() (out string) {
		t.Helper()
		if err := s.db.QueryRowContext(ctx, `SELECT group_concat(id||updated_at) FROM (SELECT id,updated_at FROM workers ORDER BY id)`).Scan(&out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	before := updatedAt()
	check := func(opts RetentionOptions, cleared int64, firstKept int) {
		t.Helper()
		res, err := s.PruneRetention(ctx, now, opts)
		if err != nil || res.JobDiagnosticsCleared != cleared {
			t.Fatalf("cleared %d, want %d: %v", res.JobDiagnosticsCleared, cleared, err)
		}
		for i := range days {
			w, err := s.GetWorker(ctx, fmt.Sprint("w", i))
			if err != nil || w.FailureReason != "kept" || (w.JobDiagnostics != nil) != (i >= firstKept) {
				t.Fatalf("worker %d: %+v, %v", i, w.JobDiagnostics, err)
			}
			if w.JobDiagnostics != nil && w.JobDiagnostics.RunnerLog != "tail" {
				t.Fatalf("worker %d lost its log", i)
			}
		}
	}
	check(RetentionOptions{}, 3, 3)
	check(RetentionOptions{}, 0, 3)
	check(RetentionOptions{JobDiagnosticsRetention: -1, JobDiagnosticsMaxRows: 2}, 2, 5)
	if after := updatedAt(); after != before {
		t.Fatal("pruning changed the worker history order")
	}
	// A cleared worker must still accept conditional updates.
	w, err := s.GetWorker(ctx, "w0")
	if err != nil {
		t.Fatal(err)
	}
	next := w
	next.CleanupError = "x"
	if saved, err := s.UpdateWorkerIfUnchanged(ctx, w, next); err != nil || !saved {
		t.Fatalf("update after pruning: %t, %v", saved, err)
	}
}

func TestPruneRetentionSweepsAreIndependent(t *testing.T) {
	ctx := t.Context()
	s, err := OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	old := now.AddDate(-1, 0, 0)
	if err := s.UpsertWorker(ctx, core.Worker{ID: "w", JobDiagnostics: &core.JobDiagnostics{Trigger: core.JobDiagnosticsOOMKilled, CapturedAt: old}}); err != nil {
		t.Fatal(err)
	}
	if err := s.AppendAudit(ctx, core.AuditEvent{Actor: "a", Action: "b", CreatedAt: old}); err != nil {
		t.Fatal(err)
	}
	fail := func(name, on string) {
		t.Helper()
		if _, err := s.db.ExecContext(ctx, `CREATE TRIGGER `+name+` BEFORE `+on+` BEGIN SELECT RAISE(ABORT,'`+name+` is broken'); END`); err != nil {
			t.Fatal(err)
		}
	}
	fail("captures", "UPDATE ON workers")
	res, err := s.PruneRetention(ctx, now, RetentionOptions{})
	if err == nil || !strings.Contains(err.Error(), "captures is broken") || res.AuditEventsDeleted != 1 {
		t.Fatalf("audit sweep: %+v, %v", res, err)
	}
	if err := s.AppendAudit(ctx, core.AuditEvent{Actor: "a", Action: "b", CreatedAt: old}); err != nil {
		t.Fatal(err)
	}
	fail("audits", "DELETE ON audit_events")
	if _, err := s.PruneRetention(ctx, now, RetentionOptions{}); err == nil || !strings.Contains(err.Error(), "captures is broken") || !strings.Contains(err.Error(), "audits is broken") {
		t.Fatalf("both errors must be reported: %v", err)
	}
}
