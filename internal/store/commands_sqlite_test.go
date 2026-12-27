//go:build !localtest

package store

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/agent"
	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/provider"
	"github.com/eutelic/runnerhub/internal/store/storetest"
)

func TestCommandTimestampMigrationPreservesNanosecondOrdering(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "queue.db")
	s, err := OpenSQLite(path)
	if err != nil {
		t.Fatal(err)
	}
	second := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	fraction := second.Add(time.Nanosecond)
	for _, row := range []struct {
		id string
		at time.Time
	}{
		{"later", fraction},
		{"earlier", second},
	} {
		raw := row.at.Format(time.RFC3339Nano)
		_, err := s.db.ExecContext(ctx, `INSERT INTO agent_commands
(id,host_id,worker_id,command_type,payload,created_at,lease_until) VALUES(?,'h',?,'delete',?,?,?)`,
			row.id, row.id, `{"id":"`+row.id+`"}`, raw, raw)
		if err != nil {
			t.Fatal(err)
		}
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = OpenSQLite(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	commands, err := s.LeaseCommands(ctx, "h", second, second.Add(time.Minute), 20)
	if err != nil || len(commands) != 1 || commands[0].ID != "earlier" {
		t.Fatalf("whole-second lease boundary: %+v, %v", commands, err)
	}
	record, err := s.GetCommand(ctx, "later")
	if err != nil || !record.LeaseUntil.Equal(fraction) {
		t.Fatalf("fractional lease = %+v, %v", record, err)
	}
	commands, err = s.LeaseCommands(ctx, "h", second.Add(time.Minute), second.Add(2*time.Minute), 20)
	if err != nil || len(commands) != 2 || commands[0].ID != "earlier" || commands[1].ID != "later" {
		t.Fatalf("creation order: %+v, %v", commands, err)
	}
}

func TestExpireUndeliveredCreateAtomically(t *testing.T) {
	ctx := t.Context()
	s, err := OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	now := time.Now().UTC()
	create := func(id string) {
		t.Helper()
		worker := core.Worker{ID: id, HostID: id + "-host", State: core.WorkerProvisioning}
		cmd := agent.Command{ID: id, WorkerID: id, Type: agent.CommandCreate, CreatedAt: now,
			Spec: &provider.WorkerSpec{WorkerID: id, JITConfig: "enc:v1:payload"}}
		if err := s.CreateWorkerWithCommand(ctx, worker, cmd); err != nil {
			t.Fatal(err)
		}
	}
	create("offline")
	create("delivered")
	delivered, err := s.LeaseCommands(ctx, "delivered-host", now, now.Add(time.Minute), 1)
	if err != nil || len(delivered) != 1 {
		t.Fatalf("lease: %+v, %v", delivered, err)
	}
	deadline := now.Add(undeliveredCreateTTL)
	if err := s.ExpireUndeliveredCreates(ctx, deadline.Add(-time.Nanosecond)); err != nil {
		t.Fatal(err)
	}
	assertCreateExpiryState(t, s, "offline", false)
	if _, err := s.db.ExecContext(ctx, `CREATE TRIGGER fail_scrub BEFORE UPDATE OF payload ON agent_commands
WHEN OLD.id='offline' BEGIN SELECT RAISE(ABORT,'injected scrub failure'); END`); err != nil {
		t.Fatal(err)
	}
	if err := s.ExpireUndeliveredCreates(ctx, deadline); err == nil {
		t.Fatal("expected scrub failure")
	}
	assertCreateExpiryState(t, s, "offline", false)
	if _, err := s.db.ExecContext(ctx, `DROP TRIGGER fail_scrub`); err != nil {
		t.Fatal(err)
	}
	commands, err := s.LeaseCommands(ctx, "offline-host", deadline, deadline.Add(time.Minute), 1)
	if err != nil || len(commands) != 0 {
		t.Fatalf("expired create leased: %+v, %v", commands, err)
	}
	assertCreateExpiryState(t, s, "offline", true)
	assertCreateExpiryState(t, s, "delivered", false)

	// The next reconciliation pass must still be able to compare-and-swap
	// the updated worker before proceeding with GitHub deregistration.
	failed, err := s.GetWorker(ctx, "offline")
	if err != nil {
		t.Fatal(err)
	}
	cleanup := failed
	cleanup.State = core.WorkerCleanupPending
	if updated, err := s.UpdateWorkerIfUnchanged(ctx, failed, cleanup); err != nil || !updated {
		t.Fatalf("transition expired reservation: %t, %v", updated, err)
	}
}

func assertCreateExpiryState(t *testing.T, s *SQLite, id string, expired bool) {
	t.Helper()
	ctx := context.Background()
	worker, err := s.GetWorker(ctx, id)
	if err != nil || (worker.State == core.WorkerFailed) != expired {
		t.Fatalf("worker %s state %q, error %v", id, worker.State, err)
	}
	record, err := s.GetCommand(ctx, id)
	if err != nil || record.Expired != expired || (!record.AckedAt.IsZero()) != expired || (record.Command.Spec == nil) != expired {
		t.Fatalf("command %s expiry=%t, error %v", id, !record.AckedAt.IsZero(), err)
	}
}

func TestCommandTimestampMigrationMixedNullsAcrossRestarts(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mixed.db")
	db, err := OpenSQLite(path)
	if err != nil {
		t.Fatal(err)
	}
	const whole = "2026-12-10T12:00:00Z"
	const padded = "2026-12-10T12:00:00.000000000Z"
	const fraction = "2026-12-10T12:00:00.123456789Z"
	cases := []struct {
		id, created, wantCreated       string
		lease, ack, wantLease, wantAck any
	}{
		{"pending", whole, padded, nil, nil, nil, nil},
		{"leased", fraction, fraction, whole, nil, padded, nil},
		{"acked", fraction, fraction, nil, whole, nil, padded},
		{"mixed", whole, padded, fraction, whole, fraction, padded},
		{"canonical", fraction, fraction, nil, nil, nil, nil},
	}
	for _, tc := range cases {
		_, err := db.db.ExecContext(t.Context(), `INSERT INTO agent_commands
(id,host_id,worker_id,command_type,payload,created_at,lease_until,acked_at)
VALUES(?,'host',?,'delete','{}',?,?,?)`, tc.id, tc.id, tc.created, tc.lease, tc.ack)
		if err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	for pass := 1; pass <= 2; pass++ {
		db, err := OpenSQLite(path)
		if err != nil {
			t.Fatal(err)
		}
		for _, tc := range cases {
			var created string
			var lease, ack any
			err := db.db.QueryRowContext(t.Context(), "SELECT created_at,lease_until,acked_at FROM agent_commands WHERE id=?", tc.id).Scan(&created, &lease, &ack)
			if err != nil || created != tc.wantCreated || lease != tc.wantLease || ack != tc.wantAck {
				t.Errorf("open %d, %s: created=%v lease=%v ack=%v err=%v", pass, tc.id, created, lease, ack, err)
			}
		}
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestLeaseCommandsPrioritizesMutationsOverInspectAndFilters(t *testing.T) {
	ctx := t.Context()
	s, err := OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	base := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	enqueue := func(id, workerID string, typ agent.CommandType, at time.Time) {
		t.Helper()
		cmd := agent.Command{ID: id, WorkerID: workerID, Type: typ, CreatedAt: at}
		if typ == agent.CommandDelete {
			seedDeletableWorker(t, s, "host-1", workerID, &cmd)
		}
		if err := s.EnqueueCommand(ctx, "host-1", cmd); err != nil {
			t.Fatal(err)
		}
	}

	// Enqueue inspects earlier than create/delete.
	enqueue("insp-1", "w-insp-1", agent.CommandInspect, base)
	enqueue("insp-2", "w-insp-2", agent.CommandInspect, base.Add(time.Second))
	enqueue("insp-3", "w-insp-3", agent.CommandInspect, base.Add(2*time.Second))
	enqueue("create-1", "w-create-1", agent.CommandCreate, base.Add(3*time.Second))
	enqueue("delete-1", "w-delete-1", agent.CommandDelete, base.Add(4*time.Second))

	// Limit 1 must return the oldest non-inspect command first, ahead of inspects.
	first, err := s.LeaseCommands(ctx, "host-1", base.Add(5*time.Second), base.Add(time.Minute), 1)
	if err != nil || len(first) != 1 || first[0].ID != "create-1" {
		t.Fatalf("first lease=%+v err=%v, want create-1", first, err)
	}

	// Filtered inspect_only must skip delete-1 and lease only inspects.
	inspectOnly, err := s.LeaseCommandsFiltered(ctx, "host-1", base.Add(5*time.Second), base.Add(time.Minute), CommandLeaseFilter{
		Limit:       2,
		InspectOnly: true,
	})
	if err != nil || len(inspectOnly) != 2 || inspectOnly[0].ID != "insp-1" || inspectOnly[1].ID != "insp-2" {
		t.Fatalf("inspect_only lease=%+v err=%v", inspectOnly, err)
	}

	// Filtered lease with MaxMutations=1 returns delete-1 plus remaining insp-3.
	mixed, err := s.LeaseCommandsFiltered(ctx, "host-1", base.Add(5*time.Second), base.Add(time.Minute), CommandLeaseFilter{
		Limit:        5,
		MaxMutations: 1,
	})
	if err != nil || len(mixed) != 2 || mixed[0].ID != "delete-1" || mixed[1].ID != "insp-3" {
		t.Fatalf("mixed lease=%+v err=%v", mixed, err)
	}
}

func TestExpireLeasedCreateScrubsPayloadButRequiresArchiveAcknowledgment(t *testing.T) {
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
	worker := core.Worker{ID: "w1", HostID: "h1", State: core.WorkerProvisioning}
	cmd := agent.Command{
		ID:        "cmd-w1",
		WorkerID:  "w1",
		Type:      agent.CommandCreate,
		CreatedAt: now,
		Spec:      &provider.WorkerSpec{WorkerID: "w1", JITConfig: "enc:v1:secret"},
	}
	if err := s.CreateWorkerWithCommand(ctx, worker, cmd); err != nil {
		t.Fatal(err)
	}

	// Simulate agent leasing the create command (attempts=1), then losing power.
	leased, err := s.LeaseCommands(ctx, "h1", now, now.Add(time.Minute), 1)
	if err != nil || len(leased) != 1 {
		t.Fatalf("lease: %+v, %v", leased, err)
	}

	// Reconciler times out provisioning and transitions handle-less worker to deleted.
	worker.State = core.WorkerDeleted
	if err := s.UpsertWorker(ctx, worker); err != nil {
		t.Fatal(err)
	}

	// Active lease + grace window must not be scrubbed prematurely.
	if err := s.ExpireUndeliveredCreates(ctx, now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	rec, err := s.GetCommand(ctx, "cmd-w1")
	if err != nil {
		t.Fatal(err)
	}
	if !rec.AckedAt.IsZero() || rec.Command.Spec == nil {
		t.Fatalf("expected active-grace leased create to stay unacked, got %+v", rec)
	}

	if _, err := s.ArchiveHost(ctx, "h1", "", now); err == nil {
		t.Fatal("expected ArchiveHost to fail while leased create is unacked")
	}

	afterGrace := now.Add(time.Minute + deletedCreateGrace)
	if err := s.ExpireUndeliveredCreates(ctx, afterGrace); err != nil {
		t.Fatal(err)
	}

	rec, err = s.GetCommand(ctx, "cmd-w1")
	if err != nil {
		t.Fatal(err)
	}
	if !rec.Expired || rec.AckedAt.IsZero() || !rec.LeaseUntil.IsZero() || rec.Command.Spec != nil {
		t.Fatalf("expected scrubbed acked command, got %+v", rec)
	}

	// Expiry removed the command blocker. The unverified resource still
	// requires an explicit decision before returning the host's capacity.
	if _, err := s.ArchiveHost(ctx, "h1", "", afterGrace); err == nil {
		t.Fatal("plain archive abandoned an unconfirmed create")
	}
	archived, report, err := s.ForceArchiveHost(ctx, "h1", "", "admin", afterGrace)
	if err != nil || archived.State != core.HostArchived || report.CommandsExpired != 0 ||
		len(archived.PendingLostCleanup) != 1 || archived.PendingLostCleanup[0].WorkerID != worker.ID {
		t.Fatalf("expected archived history without a pending command, got %+v, %+v, %v", archived, report, err)
	}
}

func TestCreateExpiryMarkerMigrationAndRestart(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "commands.db")
	open := func() *SQLite {
		t.Helper()
		s, err := OpenSQLite(path)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	s := open()
	// Restore the pre-migration schema with an ordinary scrubbed ACK and
	// a pending create old enough to expire on the first sweep.
	if _, err := s.db.ExecContext(ctx, `
ALTER TABLE agent_commands DROP COLUMN expired;
INSERT INTO agent_commands(id,host_id,worker_id,command_type,payload,created_at,acked_at) VALUES
('acked','host','one','create','{}','2026-01-01T00:00:00Z','2026-01-01T00:01:00Z'),
('pending','host','two','create','{}','2026-01-01T00:00:00Z',NULL)`); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s = open()
	if err := s.ExpireUndeliveredCreates(ctx, time.Date(2026, 1, 1, 1, 0, 0, 0, time.UTC)); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s = open()
	defer s.Close()
	for id, expired := range map[string]bool{"acked": false, "pending": true} {
		rec, err := s.GetCommand(ctx, id)
		if err != nil || rec.AckedAt.IsZero() || rec.Expired != expired {
			t.Errorf("%s after restart: ack=%v expired=%t err=%v", id, rec.AckedAt, rec.Expired, err)
		}
	}
}

// Before lost-host quarantine, lease expiry scrubbed the payload of a timed-out
// create. Retention can remove the last evidence that it ever reached an agent.
func TestMigrateUnconfirmedCreatesSurvivesCommandRetention(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "old.db")
	st, err := OpenSQLite(path)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	stamp := now.Format(commandTimestampLayout)
	for _, h := range []core.Host{
		{ID: "A", State: core.HostOffline, LastSeenAt: now.Add(-3 * time.Hour)},
		{ID: "old", State: core.HostArchived},
	} {
		if err := st.UpsertHost(ctx, h); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := st.db.ExecContext(ctx, "DROP INDEX idx_workers_unconfirmed_create"); err != nil {
		t.Fatal(err)
	}
	for _, row := range []struct {
		id, host, outcome string
		attempts, expired int
	}{
		{"lost", "A", "", 1, 1},
		{"acked", "A", "", 1, 0},
		{"undelivered", "A", "", 0, 1},
		{"removed", "A", core.CleanupOutcomeRemoved, 1, 1},
		{"archived", "old", "", 1, 1},
	} {
		w := core.Worker{ID: row.id, HostID: row.host, ProviderID: "proxmox", State: core.WorkerDeleted, CleanupOutcome: row.outcome}
		if err := st.UpsertWorker(ctx, w); err != nil {
			t.Fatal(err)
		}
		if _, err := st.db.ExecContext(ctx, `INSERT INTO agent_commands
(id,host_id,worker_id,command_type,payload,created_at,attempts,acked_at,expired)
VALUES(?,?,?,'create','{}',?,?,?,?)`, row.id, row.host, row.id, stamp, row.attempts, stamp, row.expired); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	st, err = OpenSQLite(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.AckCommand(ctx, "acked", now.Add(25*time.Hour)); err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string]error{"lost": nil, "acked": ErrNotFound, "undelivered": ErrNotFound, "removed": ErrNotFound, "archived": ErrNotFound} {
		if _, err := st.GetCommand(ctx, id); err != want {
			t.Errorf("command %s: %v, want %v", id, err, want)
		}
	}
	// Earlier versions pruned an open create too.
	if _, err := st.db.ExecContext(ctx, "DELETE FROM agent_commands WHERE id='lost'"); err != nil {
		t.Fatal(err)
	}
	workers, err := st.ListDeletedWorkersWithUnconfirmedCreate(ctx)
	if err != nil || len(workers) != 1 || workers[0].ID != "lost" || !workers[0].UnconfirmedCreate {
		t.Fatalf("reservations after upgrade and pruning: %+v, %v", workers, err)
	}
	storetest.Listened(t, st, now, 4*time.Hour)
	res, err := st.ReleaseLostHostWorker(ctx, LostWorkerRelease{Before: workers[0], Now: now, LostBefore: now.Add(-2 * time.Hour)})
	if err != nil || !res.Saved || !res.Quarantined || res.Worker.UnconfirmedCreate {
		t.Fatalf("transfer to quarantine: %+v, %v", res, err)
	}
}

// seedDeletableWorker stores a host and a cleanup-pending worker so a delete
// command for workerID passes deleteAllowed, and fills in its provider handle.
func seedDeletableWorker(t *testing.T, s *SQLite, hostID, workerID string, cmd *agent.Command) {
	t.Helper()
	ctx := t.Context()
	if _, err := s.GetHost(ctx, hostID); err != nil {
		if err := s.UpsertHost(ctx, core.Host{ID: hostID, Provider: "docker"}); err != nil {
			t.Fatal(err)
		}
	}
	w := core.Worker{ID: workerID, HostID: hostID, ProviderID: "docker", ProviderHandle: "container-" + workerID, State: core.WorkerCleanupPending}
	if err := s.UpsertWorker(ctx, w); err != nil {
		t.Fatal(err)
	}
	cmd.Provider = w.ProviderID
	cmd.Handle = &provider.WorkerHandle{HostID: hostID, ProviderID: w.ProviderHandle}
}
