package api

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/agent"
	"github.com/eutelic/runnerhub/internal/agenthub"
	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/provider"
	"github.com/eutelic/runnerhub/internal/store"
)

// interleavingWorkerStore lets a concurrent worker transition land after the
// result handler read the worker but before its conditional write.
type interleavingWorkerStore struct {
	*store.SQLite
	before func()
}

func (s *interleavingWorkerStore) UpdateWorkerIfUnchanged(ctx context.Context, before, after core.Worker) (bool, error) {
	if fn := s.before; fn != nil {
		s.before = nil
		fn()
	}
	return s.SQLite.UpdateWorkerIfUnchanged(ctx, before, after)
}

type inspectFailureFixture struct {
	ctx    context.Context
	st     *interleavingWorkerStore
	hub    *agenthub.Hub
	svc    *Service
	worker core.Worker
}

// newInspectFailureFixture wires the hub to the service exactly as runnerhubd
// does, so results travel through Hub.HandleResult (identity validation,
// handler, acknowledgement).
func newInspectFailureFixture(t *testing.T, state core.WorkerState) *inspectFailureFixture {
	t.Helper()
	ctx := context.Background()
	sqlite, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { sqlite.Close() })
	st := &interleavingWorkerStore{SQLite: sqlite}
	hub, err := agenthub.New(st, "enrollment-secret", "agent-secret-that-is-at-least-thirty-two-bytes")
	if err != nil {
		t.Fatal(err)
	}
	svc := &Service{Store: st, Hub: hub}
	hub.SetResultHandler(svc.HandleAgentResult)
	worker := core.Worker{
		ID:             "worker-inspect",
		HostID:         "host-1",
		ProviderID:     "docker",
		ProviderHandle: "container-789",
		State:          state,
		StartedAt:      time.Now().UTC().Add(-time.Minute),
		UpdatedAt:      time.Now().UTC(),
	}
	if err := st.UpsertHost(ctx, core.Host{ID: worker.HostID}); err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertWorker(ctx, worker); err != nil {
		t.Fatal(err)
	}
	return &inspectFailureFixture{ctx: ctx, st: st, hub: hub, svc: svc, worker: worker}
}

// deliver enqueues a command of type typ, leases it as the agent would, and
// returns res for it through the hub.
func (f *inspectFailureFixture) deliver(t *testing.T, typ agent.CommandType, res agent.CommandResult) {
	t.Helper()
	h := provider.WorkerHandle{ProviderID: f.worker.ProviderHandle, HostID: f.worker.HostID}
	if err := f.hub.Enqueue(f.worker.HostID, agent.Command{Type: typ, WorkerID: f.worker.ID, Provider: f.worker.ProviderID, Handle: &h}); err != nil {
		t.Fatal(err)
	}
	var cmd *agent.Command
	for _, c := range f.hub.Next(f.worker.HostID) {
		if c.Type == typ {
			c := c
			cmd = &c
		}
	}
	if cmd == nil {
		t.Fatalf("no %s command leased", typ)
	}
	res.CommandID = cmd.ID
	res.WorkerID = f.worker.ID
	if err := f.hub.HandleResult(f.ctx, f.worker.HostID, res); err != nil {
		t.Fatal(err)
	}
}

func (f *inspectFailureFixture) failInspect(t *testing.T) {
	t.Helper()
	f.deliver(t, agent.CommandInspect, agent.CommandResult{OK: false, SafeError: "Cannot connect to the Docker daemon"})
}

func (f *inspectFailureFixture) get(t *testing.T) core.Worker {
	t.Helper()
	got, err := f.st.GetWorker(f.ctx, f.worker.ID)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func (f *inspectFailureFixture) deletesQueued() int {
	n := 0
	for _, c := range f.hub.Next(f.worker.HostID) {
		if c.Type == agent.CommandDelete {
			n++
		}
	}
	return n
}

func TestTransientInspectFailureKeepsBusyWorkerRunning(t *testing.T) {
	f := newInspectFailureFixture(t, core.WorkerBusy)
	f.failInspect(t)

	got := f.get(t)
	if got.State != core.WorkerBusy {
		t.Fatalf("state=%s, want busy after one transient inspect failure", got.State)
	}
	if got.InspectFailures != 1 {
		t.Fatalf("inspectFailures=%d, want 1", got.InspectFailures)
	}
	if got.FailureReason != "" || !got.FailedAt.IsZero() {
		t.Fatalf("transient inspect failure recorded as worker failure: %+v", got)
	}
	// The agent is alive, but nobody saw the worker.
	if got.AgentHeardAt.IsZero() || !got.ProviderSeenAt.IsZero() {
		t.Fatalf("heard %v, seen %v; want only heard", got.AgentHeardAt, got.ProviderSeenAt)
	}
	if n := f.deletesQueued(); n != 0 {
		t.Fatalf("queued %d delete commands for a running job", n)
	}
}

func TestSuccessfulInspectResetsInspectFailureStreak(t *testing.T) {
	f := newInspectFailureFixture(t, core.WorkerBusy)
	for range maxConsecutiveInspectFailures - 1 {
		f.failInspect(t)
	}
	f.deliver(t, agent.CommandInspect, agent.CommandResult{OK: true, State: &provider.WorkerState{State: core.WorkerReady, SafeDetail: "running"}})
	if got := f.get(t); got.InspectFailures != 0 || got.State != core.WorkerBusy {
		t.Fatalf("after successful inspect: state=%s inspectFailures=%d, want busy/0", got.State, got.InspectFailures)
	}
	// The streak restarts, so one more failure must not reach the limit.
	f.failInspect(t)
	if got := f.get(t); got.State != core.WorkerBusy || got.InspectFailures != 1 {
		t.Fatalf("state=%s inspectFailures=%d, want busy/1", got.State, got.InspectFailures)
	}
}

func TestPersistentInspectFailureEventuallyFailsWorker(t *testing.T) {
	f := newInspectFailureFixture(t, core.WorkerBusy)
	for range maxConsecutiveInspectFailures {
		f.failInspect(t)
	}

	got := f.get(t)
	if got.State != core.WorkerCleanupPending {
		t.Fatalf("state=%s, want cleanup_pending after %d consecutive inspect failures", got.State, maxConsecutiveInspectFailures)
	}
	if !strings.Contains(got.FailureReason, "consecutive") || !strings.Contains(got.FailureReason, "could not reach Docker") {
		t.Fatalf("failureReason=%q, want streak count and provider error", got.FailureReason)
	}
	if n := f.deletesQueued(); n != 1 {
		t.Fatalf("queued %d delete commands, want 1", n)
	}
}

func TestInspectFailureDoesNotOverwriteConcurrentCompletion(t *testing.T) {
	f := newInspectFailureFixture(t, core.WorkerBusy)
	// GitHub-confirmed completion commits after the handler read the worker.
	f.st.before = func() {
		w, err := f.st.GetWorker(f.ctx, f.worker.ID)
		if err != nil {
			t.Fatal(err)
		}
		w.State = core.WorkerCompleted
		w.JobResult = "succeeded"
		w.CompletedAt = time.Now().UTC()
		if err := f.st.SQLite.UpsertWorker(f.ctx, w); err != nil {
			t.Fatal(err)
		}
	}
	f.failInspect(t)

	got := f.get(t)
	if got.State != core.WorkerCompleted || got.JobResult != "succeeded" {
		t.Fatalf("concurrent completion overwritten: state=%s jobResult=%q", got.State, got.JobResult)
	}
	if got.InspectFailures != 0 {
		t.Fatalf("inspectFailures=%d recorded against a completed worker", got.InspectFailures)
	}
}

func TestLateInspectFailureIgnoredForCleanupPendingWorker(t *testing.T) {
	f := newInspectFailureFixture(t, core.WorkerCleanupPending)
	f.failInspect(t)

	got := f.get(t)
	if got.State != core.WorkerCleanupPending || got.FailureReason != "" {
		t.Fatalf("late inspect failure changed cleanup-pending worker: state=%s reason=%q", got.State, got.FailureReason)
	}
}

func TestCreateFailureStillFailsWorkerImmediately(t *testing.T) {
	f := newInspectFailureFixture(t, core.WorkerProvisioning)
	f.deliver(t, agent.CommandCreate, agent.CommandResult{OK: false, SafeError: "image pull failed"})
	if got := f.get(t); got.State != core.WorkerCleanupPending && got.State != core.WorkerFailed {
		t.Fatalf("state=%s, want create failure to fail the worker", got.State)
	}
}

func TestRedeliveredInspectFailureIsCountedOnce(t *testing.T) {
	f := newInspectFailureFixture(t, core.WorkerBusy)
	h := provider.WorkerHandle{ProviderID: f.worker.ProviderHandle, HostID: f.worker.HostID}
	if err := f.hub.Enqueue(f.worker.HostID, agent.Command{Type: agent.CommandInspect, WorkerID: f.worker.ID, Provider: f.worker.ProviderID, Handle: &h}); err != nil {
		t.Fatal(err)
	}
	cmds := f.hub.Next(f.worker.HostID)
	if len(cmds) != 1 {
		t.Fatalf("leased %d commands, want 1", len(cmds))
	}
	res := agent.CommandResult{CommandID: cmds[0].ID, WorkerID: f.worker.ID, OK: false, SafeError: "Cannot connect to the Docker daemon"}
	// Simulate failed acknowledgements: the agent redelivers the same result.
	for range 5 {
		if err := f.svc.HandleAgentResult(f.ctx, f.worker.HostID, res); err != nil {
			t.Fatal(err)
		}
	}
	if got := f.get(t); got.InspectFailures != 1 || got.State != core.WorkerBusy {
		t.Fatalf("redelivered result counted: state=%s inspectFailures=%d, want busy/1", got.State, got.InspectFailures)
	}
}

// Remembering only the last counted command is enough because a second
// inspect cannot be queued while an earlier one is unacknowledged: redelivery
// of an unacked result can never interleave with a newer inspect.
func TestUnackedInspectBlocksNewerInspectFromQueueing(t *testing.T) {
	f := newInspectFailureFixture(t, core.WorkerBusy)
	h := provider.WorkerHandle{ProviderID: f.worker.ProviderHandle, HostID: f.worker.HostID}
	cmd := agent.Command{Type: agent.CommandInspect, WorkerID: f.worker.ID, Provider: f.worker.ProviderID, Handle: &h}
	if err := f.hub.Enqueue(f.worker.HostID, cmd); err != nil {
		t.Fatal(err)
	}
	first := f.hub.Next(f.worker.HostID)
	if len(first) != 1 {
		t.Fatalf("leased %d commands, want 1", len(first))
	}
	// Handled but the acknowledgement was lost.
	if err := f.svc.HandleAgentResult(f.ctx, f.worker.HostID, agent.CommandResult{CommandID: first[0].ID, WorkerID: f.worker.ID, SafeError: "Cannot connect to the Docker daemon"}); err != nil {
		t.Fatal(err)
	}
	_ = f.hub.Enqueue(f.worker.HostID, cmd)
	ids := map[string]bool{}
	for _, c := range f.hub.Next(f.worker.HostID) {
		if c.Type == agent.CommandInspect {
			ids[c.ID] = true
		}
	}
	if len(ids) > 1 || (len(ids) == 1 && !ids[first[0].ID]) {
		t.Fatalf("a newer inspect was queued while %s was unacked: %v", first[0].ID, ids)
	}
}

// A duplicate of inspect A that passed the hub's acknowledgement check before A
// was acknowledged must not be counted after a newer inspect B moved the
// dedupe marker.
func TestDelayedDuplicateAfterNewerInspectIsNotCounted(t *testing.T) {
	f := newInspectFailureFixture(t, core.WorkerBusy)
	h := provider.WorkerHandle{ProviderID: f.worker.ProviderHandle, HostID: f.worker.HostID}
	cmd := agent.Command{Type: agent.CommandInspect, WorkerID: f.worker.ID, Provider: f.worker.ProviderID, Handle: &h}
	if err := f.hub.Enqueue(f.worker.HostID, cmd); err != nil {
		t.Fatal(err)
	}
	leased := f.hub.Next(f.worker.HostID)
	if len(leased) != 1 {
		t.Fatalf("leased %d commands, want 1", len(leased))
	}
	resA := agent.CommandResult{CommandID: leased[0].ID, WorkerID: f.worker.ID, SafeError: "Cannot connect to the Docker daemon"}
	// First copy of A: handled and acknowledged through the hub.
	if err := f.hub.HandleResult(f.ctx, f.worker.HostID, resA); err != nil {
		t.Fatal(err)
	}
	// Inspect B fails and moves the dedupe marker.
	f.failInspect(t)
	if got := f.get(t); got.InspectFailures != 2 {
		t.Fatalf("inspectFailures=%d, want 2", got.InspectFailures)
	}
	// The delayed duplicate of A reaches the service after the hub's check.
	if err := f.svc.HandleAgentResult(f.ctx, f.worker.HostID, resA); err != nil {
		t.Fatal(err)
	}
	if got := f.get(t); got.InspectFailures != 2 || got.State != core.WorkerBusy {
		t.Fatalf("delayed duplicate counted: state=%s inspectFailures=%d, want busy/2", got.State, got.InspectFailures)
	}
}

func TestEarlierInspectReportsAbsentAfterDelete(t *testing.T) {
	f := newInspectFailureFixture(t, core.WorkerDeleting)
	handle := provider.WorkerHandle{ProviderID: f.worker.ProviderHandle, HostID: f.worker.HostID}
	if err := f.hub.Enqueue(f.worker.HostID, agent.Command{
		ID: "earlier", Type: agent.CommandInspect, WorkerID: f.worker.ID, Provider: f.worker.ProviderID, Handle: &handle,
	}); err != nil {
		t.Fatal(err)
	}
	f.deliver(t, agent.CommandDelete, agent.CommandResult{OK: true})
	before := f.get(t)
	if before.State != core.WorkerDeleted {
		t.Fatalf("delete left worker in %s", before.State)
	}
	cmds := f.hub.Next(f.worker.HostID)
	if len(cmds) != 1 || cmds[0].ID != "earlier" {
		t.Fatalf("expected deferred inspection, got %+v", cmds)
	}
	if err := f.hub.HandleResult(f.ctx, f.worker.HostID, agent.CommandResult{
		CommandID: "earlier", WorkerID: f.worker.ID, OK: true, State: &provider.WorkerState{State: core.WorkerDeleted},
	}); err != nil {
		t.Fatal(err)
	}
	f.failInspect(t)
	got := f.get(t)
	if got.State != core.WorkerDeleted || got.CleanupOutcome != before.CleanupOutcome || !got.UpdatedAt.Equal(before.UpdatedAt) {
		t.Fatalf("late inspect changed deleted worker: %+v", got)
	}
	rec, err := f.st.GetCommand(f.ctx, "earlier")
	if err != nil || rec.AckedAt.IsZero() {
		t.Fatalf("earlier inspect not acknowledged: %v", err)
	}
}
