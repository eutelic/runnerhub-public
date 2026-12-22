//go:build !localtest

package store

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/agent"
	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/provider"
)

func TestWorkerTimelineRecordsSurviveRestart(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "runnerhub.sqlite")
	st, err := OpenSQLite(path)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Millisecond)
	if err := st.UpsertHost(ctx, core.Host{ID: "h1"}); err != nil {
		t.Fatal(err)
	}
	for _, w := range []core.Worker{
		{ID: "w-old", HostID: "h1", JobID: "42", State: core.WorkerDeleted, UpdatedAt: now.Add(-time.Hour)},
		{ID: "w-new", HostID: "h1", JobID: "42", State: core.WorkerCleanupPending, ProviderID: "docker", ProviderHandle: "c"},
		{ID: "w-other", HostID: "h1", JobID: "420", State: core.WorkerBusy},
	} {
		if err := st.UpsertWorker(ctx, w); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range []struct {
		host string
		cmd  agent.Command
	}{
		{"h1", agent.Command{ID: "c1", WorkerID: "w-new", Type: agent.CommandCreate, CreatedAt: now}},
		{"h2", agent.Command{ID: "c-wrong-host", WorkerID: "w-new", Type: agent.CommandCreate, CreatedAt: now}},
		{"h1", agent.Command{ID: "c2", WorkerID: "w-new", Type: agent.CommandDelete, Provider: "docker", Handle: &provider.WorkerHandle{HostID: "h1", ProviderID: "c"}, CreatedAt: now.Add(time.Minute)}},
	} {
		if err := st.EnqueueCommand(ctx, c.host, c.cmd); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.AckCommand(ctx, "c1", now.Add(30*time.Second)); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < MaxWorkerTimelineAuditEvents+5; i++ {
		if err := st.AppendAudit(ctx, core.AuditEvent{Actor: "agent:h1", Action: "scale_event", ResourceType: "worker",
			ResourceID: "w-new", Result: "ok", SafeDetail: "busy", CreatedAt: now.Add(time.Duration(i) * time.Second)}); err != nil {
			t.Fatal(err)
		}
	}
	// Events for another resource type sharing the ID must not appear.
	if err := st.AppendAudit(ctx, core.AuditEvent{Actor: "x", Action: "drain_host", ResourceType: "host", ResourceID: "w-new", Result: "ok"}); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}

	reopened, err := OpenSQLite(path)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	records, err := reopened.ReadWorkerTimelineRecords(ctx, "w-new", "h1")
	if err != nil {
		t.Fatal(err)
	}
	if len(records.Commands) != 2 || records.Commands[0].Type != "create" || !records.Commands[0].QueuedAt.Equal(now) ||
		records.Commands[0].ResultReportedAt == nil || !records.Commands[0].ResultReportedAt.Equal(now.Add(30*time.Second)) ||
		records.Commands[1].Type != "delete" || records.Commands[1].ResultReportedAt != nil {
		t.Fatalf("unexpected commands %+v", records.Commands)
	}
	if !records.Truncated || len(records.Audit) != MaxWorkerTimelineAuditEvents {
		t.Fatalf("expected bounded audit history, got %d truncated=%v", len(records.Audit), records.Truncated)
	}
	for i := 1; i < len(records.Audit); i++ {
		if records.Audit[i].ID <= records.Audit[i-1].ID || records.Audit[i].ResourceType != "worker" {
			t.Fatalf("audit events must be oldest-first worker events: %+v", records.Audit[i])
		}
	}
	// The newest event must be retained when older ones are dropped.
	if last := records.Audit[len(records.Audit)-1]; !last.CreatedAt.Equal(now.Add(time.Duration(MaxWorkerTimelineAuditEvents+4) * time.Second)) {
		t.Fatalf("newest event dropped: %v", last.CreatedAt)
	}

	workers, err := reopened.ListWorkersByJobID(ctx, "42", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(workers) != 2 || workers[0].ID != "w-new" || workers[1].ID != "w-old" {
		t.Fatalf("job lookup must include deleted attempts newest first and exclude other jobs: %+v", workers)
	}
	if none, err := reopened.ListWorkersByJobID(ctx, "missing", 10); err != nil || len(none) != 0 {
		t.Fatalf("missing job: %v %+v", err, none)
	}
}

func TestMaintenanceDrainOperationSurvivesRestartAndExpiry(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "runnerhub.sqlite")
	st, err := OpenSQLite(path)
	if err != nil {
		t.Fatal(err)
	}
	old := time.Now().UTC().Add(-time.Hour)
	drain := testOperation("op-mnt-1")
	drain.Kind, drain.Target, drain.State, drain.Step = OperationKindMaintenanceDrain, "runner-admission", "waiting", "draining-workers"
	drain.UpdatedAt = old
	install := testOperation("op-install")
	install.Kind, install.Target, install.State = OperationKindDeployerInstall, "runnerhub-deployer", "working"
	for _, op := range []Operation{drain, install} {
		if _, _, err := st.StartOperation(ctx, op); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := OpenSQLite(path)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	gotDrain, err := reopened.GetOperation(ctx, "op-mnt-1")
	if err != nil {
		t.Fatal(err)
	}
	if gotDrain.State != "waiting" || gotDrain.EndedAt != nil {
		t.Fatalf("durable drain must stay active across restart and expiry: %+v", gotDrain)
	}
	gotInstall, err := reopened.GetOperation(ctx, "op-install")
	if err != nil {
		t.Fatal(err)
	}
	if gotInstall.State != "unknown" || gotInstall.Step != "server-restarted" ||
		gotInstall.Detail != interruptedOperationDetail(OperationKindDeployerInstall) {
		t.Fatalf("process-bound operation must be marked interrupted: %+v", gotInstall)
	}
	// Direct SQL check: the expiry sweep must not touch the durable drain row.
	var state string
	if err := reopened.db.QueryRowContext(ctx, `SELECT state FROM operations WHERE id='op-mnt-1'`).Scan(&state); err != nil && err != sql.ErrNoRows {
		t.Fatal(err)
	}
	if state != "waiting" {
		t.Fatalf("drain row state %q", state)
	}
}

func TestWorkerTimelineRetainsNewestAuditByEventTime(t *testing.T) {
	ctx := context.Background()
	st, err := OpenSQLite(filepath.Join(t.TempDir(), "timeline.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	appendEvent := func(action string, at time.Time) {
		t.Helper()
		if err := st.AppendAudit(ctx, core.AuditEvent{
			ResourceType: "worker", ResourceID: "w", Action: action, CreatedAt: at,
		}); err != nil {
			t.Fatal(err)
		}
	}
	// The earliest inserts are the newest events. Equal instants retain insertion order.
	at := base.Add(120*time.Millisecond + time.Nanosecond)
	appendEvent("first", at.In(time.FixedZone("west", -5*60*60)))
	appendEvent("second", at)
	appendEvent("earlier", at.Add(-time.Nanosecond))
	for i := 0; i < MaxWorkerTimelineAuditEvents-3; i++ {
		appendEvent("whole-second", base)
	}
	appendEvent("late-arrival", base.Add(-time.Nanosecond))

	records, err := st.ReadWorkerTimelineRecords(ctx, "w", "h")
	if err != nil {
		t.Fatal(err)
	}
	if !records.Truncated || len(records.Audit) != MaxWorkerTimelineAuditEvents {
		t.Fatalf("got %d events, truncated=%v", len(records.Audit), records.Truncated)
	}
	for i, event := range records.Audit {
		want := "whole-second"
		if j := i - (MaxWorkerTimelineAuditEvents - 3); j >= 0 {
			want = []string{"earlier", "first", "second"}[j]
		}
		if event.Action != want {
			t.Fatalf("event %d = %q, want %q", i, event.Action, want)
		}
	}
}

func TestListWorkersByJobIDLimitsAfterSubsecondOrdering(t *testing.T) {
	ctx := context.Background()
	st, err := OpenSQLite(filepath.Join(t.TempDir(), "timeline.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	for id, fraction := range map[string]string{"z": "", "y": ".12", "a": ".120000001", "b": ".120000001"} {
		if err := st.UpsertWorker(ctx, core.Worker{ID: id, JobID: "42"}); err != nil {
			t.Fatal(err)
		}
		// UpsertWorker stamps the storage column using the wall clock.
		if _, err := st.db.ExecContext(ctx, "UPDATE workers SET updated_at=? WHERE id=?", "2026-01-01T00:00:00"+fraction+"Z", id); err != nil {
			t.Fatal(err)
		}
	}
	got, err := st.ListWorkersByJobID(ctx, "42", 2)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].ID != "b" || got[1].ID != "a" {
		t.Fatalf("want newest attempts b, a in descending ID order, got %+v", got)
	}
}
