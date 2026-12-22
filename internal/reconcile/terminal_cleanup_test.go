package reconcile

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/agent"
	"github.com/eutelic/runnerhub/internal/agenthub"
	"github.com/eutelic/runnerhub/internal/api"
	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/githubrunner"
	"github.com/eutelic/runnerhub/internal/provider"
	"github.com/eutelic/runnerhub/internal/scheduler"
	"github.com/eutelic/runnerhub/internal/store"
)

func TestUnrelatedEmptyAgentResultDoesNotReleaseProviderReservation(t *testing.T) {
	ctx := context.Background()
	st, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	worker := core.Worker{
		ID: "pending-delete", HostID: "compute", ProviderID: "docker",
		ProviderHandle: "still-running", State: core.WorkerCleanupPending,
		CleanupOutcome: core.CleanupOutcomePending,
	}
	if err := st.UpsertWorker(ctx, worker); err != nil {
		t.Fatal(err)
	}
	svc := &api.Service{Store: st}
	if err := svc.HandleAgentResult(ctx, worker.HostID, agent.CommandResult{
		CommandID: "unrelated-command", WorkerID: worker.ID, OK: true,
	}); err != nil {
		t.Fatal(err)
	}
	got, err := st.GetWorker(ctx, worker.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.State != core.WorkerCleanupPending || got.ProviderHandle != worker.ProviderHandle ||
		!scheduler.OccupiesHostResources(got) || got.CleanupOutcome != core.CleanupOutcomePending {
		t.Fatalf("unverified result must not confirm physical deletion: %+v", got)
	}
}

// A durable delete for another host is not proof that this host removed the worker.
// This also covers results delivered directly to the service outside the hub's
// normal host-scoped acknowledgement path.
func TestForeignHostDeleteResultDoesNotReleaseProviderReservation(t *testing.T) {
	ctx := context.Background()
	st, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	worker := core.Worker{
		ID: "pending-delete", HostID: "compute", ProviderID: "docker",
		ProviderHandle: "still-running", State: core.WorkerCleanupPending,
		CleanupOutcome: core.CleanupOutcomePending,
	}
	prior := worker
	prior.HostID = "other-host"
	if err := st.UpsertHost(ctx, core.Host{ID: prior.HostID}); err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertWorker(ctx, prior); err != nil {
		t.Fatal(err)
	}
	hub, err := agenthub.New(st, "1234567890123456", "12345678901234567890123456789012")
	if err != nil {
		t.Fatal(err)
	}
	handle := provider.WorkerHandle{ProviderID: prior.ProviderHandle, HostID: prior.HostID}
	if err := hub.Enqueue(prior.HostID, agent.Command{
		Type: agent.CommandDelete, WorkerID: prior.ID, Provider: prior.ProviderID, Handle: &handle,
	}); err != nil {
		t.Fatal(err)
	}
	commands := hub.Next("other-host")
	if len(commands) != 1 {
		t.Fatalf("expected durable foreign-host delete command, got %+v", commands)
	}
	if err := st.UpsertWorker(ctx, worker); err != nil {
		t.Fatal(err)
	}
	svc := &api.Service{Store: st}
	if err := svc.HandleAgentResult(ctx, worker.HostID, agent.CommandResult{
		CommandID: commands[0].ID, WorkerID: worker.ID, OK: true,
	}); err != nil {
		t.Fatal(err)
	}
	got, err := st.GetWorker(ctx, worker.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.State != core.WorkerCleanupPending || got.ProviderHandle != worker.ProviderHandle ||
		!scheduler.OccupiesHostResources(got) || got.CleanupOutcome != core.CleanupOutcomePending {
		t.Fatalf("foreign-host delete result must not confirm physical removal: %+v", got)
	}
}

// A real delete acknowledgement for a different worker on the same host must
// not release this worker's reservation even if the result names this worker.
func TestOtherWorkerDeleteResultDoesNotReleaseProviderReservation(t *testing.T) {
	ctx := context.Background()
	st, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	worker := core.Worker{
		ID: "pending-delete", HostID: "compute", ProviderID: "docker",
		ProviderHandle: "still-running", State: core.WorkerCleanupPending,
		CleanupOutcome: core.CleanupOutcomePending,
	}
	prior := worker
	prior.ID, prior.ProviderHandle = "other-worker", "different-container"
	if err := st.UpsertHost(ctx, core.Host{ID: prior.HostID}); err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertWorker(ctx, prior); err != nil {
		t.Fatal(err)
	}
	hub, err := agenthub.New(st, "1234567890123456", "12345678901234567890123456789012")
	if err != nil {
		t.Fatal(err)
	}
	handle := provider.WorkerHandle{ProviderID: prior.ProviderHandle, HostID: prior.HostID}
	if err := hub.Enqueue(prior.HostID, agent.Command{
		Type: agent.CommandDelete, WorkerID: prior.ID, Provider: prior.ProviderID, Handle: &handle,
	}); err != nil {
		t.Fatal(err)
	}
	commands := hub.Next(worker.HostID)
	if len(commands) != 1 {
		t.Fatalf("expected durable delete for another worker, got %+v", commands)
	}
	if err := st.UpsertWorker(ctx, worker); err != nil {
		t.Fatal(err)
	}
	svc := &api.Service{Store: st}
	if err := svc.HandleAgentResult(ctx, worker.HostID, agent.CommandResult{
		CommandID: commands[0].ID, WorkerID: worker.ID, OK: true,
	}); err != nil {
		t.Fatal(err)
	}
	got, err := st.GetWorker(ctx, worker.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.State != core.WorkerCleanupPending || got.ProviderHandle != worker.ProviderHandle ||
		!scheduler.OccupiesHostResources(got) || got.CleanupOutcome != core.CleanupOutcomePending {
		t.Fatalf("another worker's delete must not confirm physical removal: %+v", got)
	}
}

// A delete from a different provider must not release the current reservation.
func TestOtherProviderDeleteResultDoesNotReleaseProviderReservation(t *testing.T) {
	ctx := context.Background()
	st, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	worker := core.Worker{
		ID: "pending-delete", HostID: "compute", ProviderID: "docker",
		ProviderHandle: "still-running", State: core.WorkerCleanupPending,
		CleanupOutcome: core.CleanupOutcomePending,
	}
	prior := worker
	prior.ProviderID = "truenas"
	if err := st.UpsertHost(ctx, core.Host{ID: prior.HostID}); err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertWorker(ctx, prior); err != nil {
		t.Fatal(err)
	}
	hub, err := agenthub.New(st, "1234567890123456", "12345678901234567890123456789012")
	if err != nil {
		t.Fatal(err)
	}
	handle := provider.WorkerHandle{ProviderID: prior.ProviderHandle, HostID: prior.HostID}
	if err := hub.Enqueue(prior.HostID, agent.Command{
		Type: agent.CommandDelete, WorkerID: prior.ID, Provider: prior.ProviderID, Handle: &handle,
	}); err != nil {
		t.Fatal(err)
	}
	commands := hub.Next(worker.HostID)
	if len(commands) != 1 {
		t.Fatalf("expected durable delete for another provider, got %+v", commands)
	}
	if err := st.UpsertWorker(ctx, worker); err != nil {
		t.Fatal(err)
	}
	svc := &api.Service{Store: st}
	if err := svc.HandleAgentResult(ctx, worker.HostID, agent.CommandResult{
		CommandID: commands[0].ID, WorkerID: worker.ID, OK: true,
	}); err != nil {
		t.Fatal(err)
	}
	got, err := st.GetWorker(ctx, worker.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.State != core.WorkerCleanupPending || got.ProviderHandle != worker.ProviderHandle ||
		!scheduler.OccupiesHostResources(got) || got.CleanupOutcome != core.CleanupOutcomePending {
		t.Fatalf("another provider's delete must not confirm physical removal: %+v", got)
	}
}

// A delayed delete for an older container must not release the replacement's reservation.
func TestStaleProviderHandleDeleteDoesNotReleaseReservation(t *testing.T) {
	ctx := context.Background()
	st, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	worker := core.Worker{ID: "pending-delete", HostID: "compute", ProviderID: "docker", ProviderHandle: "replacement-container", State: core.WorkerCleanupPending, CleanupOutcome: core.CleanupOutcomePending}
	prior := worker
	prior.ProviderHandle = "old-container"
	if err := st.UpsertHost(ctx, core.Host{ID: prior.HostID}); err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertWorker(ctx, prior); err != nil {
		t.Fatal(err)
	}
	hub, err := agenthub.New(st, "1234567890123456", "12345678901234567890123456789012")
	if err != nil {
		t.Fatal(err)
	}
	handle := provider.WorkerHandle{ProviderID: prior.ProviderHandle, HostID: prior.HostID}
	if err := hub.Enqueue(prior.HostID, agent.Command{
		Type: agent.CommandDelete, WorkerID: prior.ID, Provider: prior.ProviderID, Handle: &handle,
	}); err != nil {
		t.Fatal(err)
	}
	commands := hub.Next(worker.HostID)
	if len(commands) != 1 {
		t.Fatalf("expected stale delete command, got %+v", commands)
	}
	if err := st.UpsertWorker(ctx, worker); err != nil {
		t.Fatal(err)
	}
	svc := &api.Service{Store: st}
	if err := svc.HandleAgentResult(ctx, worker.HostID, agent.CommandResult{CommandID: commands[0].ID, WorkerID: worker.ID, OK: true}); err != nil {
		t.Fatal(err)
	}
	got, err := st.GetWorker(ctx, worker.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.State != core.WorkerCleanupPending || got.ProviderHandle != worker.ProviderHandle || !scheduler.OccupiesHostResources(got) || got.CleanupOutcome != core.CleanupOutcomePending {
		t.Fatalf("stale resource deletion released replacement reservation: %+v", got)
	}
}

// A late failed delete for a stale handle or different provider must only
// record its audit result and never overwrite the current cleanup state or push backoff.
func TestStaleFailedDeleteDoesNotOverwriteCleanupStateOrPushBackoff(t *testing.T) {
	for _, tc := range []struct {
		name     string
		provider string
		handle   string
	}{
		{"stale container handle", "docker", "old-container"},
		{"other provider", "truenas", "replacement-container"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			st, err := store.OpenSQLite(":memory:")
			if err != nil {
				t.Fatal(err)
			}
			defer st.Close()
			worker := core.Worker{
				ID: "pending-delete", HostID: "compute", ProviderID: "docker",
				ProviderHandle: "replacement-container", State: core.WorkerCleanupPending,
				JobResult: "succeeded", CleanupOutcome: core.CleanupOutcomePending,
			}
			prior := worker
			prior.ProviderID, prior.ProviderHandle = tc.provider, tc.handle
			if err := st.UpsertHost(ctx, core.Host{ID: prior.HostID}); err != nil {
				t.Fatal(err)
			}
			if err := st.UpsertWorker(ctx, prior); err != nil {
				t.Fatal(err)
			}
			hub, err := agenthub.New(st, "1234567890123456", "12345678901234567890123456789012")
			if err != nil {
				t.Fatal(err)
			}
			handle := provider.WorkerHandle{ProviderID: prior.ProviderHandle, HostID: prior.HostID}
			if err := hub.Enqueue(prior.HostID, agent.Command{
				Type: agent.CommandDelete, WorkerID: prior.ID, Provider: prior.ProviderID, Handle: &handle,
			}); err != nil {
				t.Fatal(err)
			}
			commands := hub.Next(worker.HostID)
			if len(commands) != 1 {
				t.Fatalf("expected stale delete command, got %+v", commands)
			}
			if err := st.UpsertWorker(ctx, worker); err != nil {
				t.Fatal(err)
			}
			svc := &api.Service{Store: st}
			if err := svc.HandleAgentResult(ctx, worker.HostID, agent.CommandResult{
				CommandID: commands[0].ID, WorkerID: worker.ID, OK: false, SafeError: "stale container missing",
			}); err != nil {
				t.Fatal(err)
			}
			got, err := st.GetWorker(ctx, worker.ID)
			if err != nil {
				t.Fatal(err)
			}
			if got.State != core.WorkerCleanupPending || got.ProviderHandle != worker.ProviderHandle ||
				got.CleanupOutcome != core.CleanupOutcomePending || got.CleanupError != "" ||
				got.CleanupRetry != nil || got.JobResult != "succeeded" {
				t.Fatalf("stale failed delete mutated current worker cleanup state: %+v", got)
			}
			events, err := st.ListAudit(ctx, 20)
			if err != nil {
				t.Fatal(err)
			}
			recorded := false
			for _, e := range events {
				if e.Action == "provider_delete_result" && e.ResourceID == worker.ID && e.Result == "agent_reported_failure" {
					recorded = true
				}
			}
			if !recorded {
				t.Fatalf("expected provider_delete_result audit event, got %+v", events)
			}
		})
	}
}

func TestTerminalDinDCleanupProceedsWhenGitHubDeregistrationFails(t *testing.T) {
	for _, state := range []core.WorkerState{core.WorkerCompleted, core.WorkerFailed, core.WorkerCleanupPending, core.WorkerDeleting} {
		t.Run(string(state), func(t *testing.T) {
			ctx := context.Background()
			st, err := store.OpenSQLite(":memory:")
			if err != nil {
				t.Fatal(err)
			}
			defer st.Close()
			hub, err := agenthub.New(st, "1234567890123456", "12345678901234567890123456789012")
			if err != nil {
				t.Fatal(err)
			}
			svc := &api.Service{Store: st, Hub: hub}
			hub.SetResultHandler(svc.HandleAgentResult)
			worker := core.Worker{
				ID: "publisher-worker", HostID: "compute", ProviderID: "docker", ProviderHandle: "runner-container",
				Isolation: core.IsolationContainerDinD, State: state, GitHubRunnerID: 101,
			}
			if err := st.UpsertWorker(ctx, worker); err != nil {
				t.Fatal(err)
			}

			githubErr := errors.New("GitHub deregistration unavailable")
			var commands []agent.Command
			github := &provisioningTimeoutRunnerSpy{onFirstDelete: func(context.Context) error {
				commands = hub.Next(worker.HostID)
				return githubErr
			}}
			now := time.Now()
			if err := st.UpsertHost(ctx, core.Host{
				ID: worker.HostID, State: core.HostOffline, LastSeenAt: now.Add(-time.Hour),
			}); err != nil {
				t.Fatal(err)
			}
			r := &Reconciler{Store: st, Hub: hub, GitHub: github, Now: func() time.Time { return now }}
			if err := r.reconcileWorker(ctx, &worker, nil); err != nil {
				t.Fatal(err)
			}
			if len(commands) != 1 || commands[0].Type != agent.CommandDelete || commands[0].WorkerID != worker.ID ||
				commands[0].Handle == nil || commands[0].Handle.ProviderID != worker.ProviderHandle {
				t.Fatalf("expected exact provider delete already queued at GitHub deregistration, got %+v", commands)
			}
			pending, err := st.GetWorker(ctx, worker.ID)
			if err != nil {
				t.Fatal(err)
			}
			if !scheduler.OccupiesHostResources(pending) || pending.GitHubDeregistered {
				t.Fatalf("cleanup must retain the reservation until the agent confirms removal: %+v", pending)
			}
			if (state == core.WorkerCompleted || state == core.WorkerFailed) && pending.CleanupOutcome != core.CleanupOutcomePending {
				t.Fatalf("reconciler-queued cleanup must record outcome pending, got %q", pending.CleanupOutcome)
			}
			if err := hub.HandleResult(ctx, worker.HostID, agent.CommandResult{CommandID: commands[0].ID, WorkerID: worker.ID, OK: true}); err != nil {
				t.Fatal(err)
			}
			pending, err = st.GetWorker(ctx, worker.ID)
			if err != nil {
				t.Fatal(err)
			}
			if pending.State != core.WorkerDeleted || pending.ProviderHandle != "" || scheduler.OccupiesHostResources(pending) || pending.GitHubDeregistrationRetry == nil {
				t.Fatalf("provider acknowledgement must release capacity and leave GitHub cleanup retryable: %+v", pending)
			}
			if pending.CleanupOutcome != core.CleanupOutcomeRemoved {
				t.Fatalf("confirmed provider deletion must record outcome removed, got %q", pending.CleanupOutcome)
			}
			if _, err := st.ArchiveHost(ctx, worker.HostID, "", now); err != nil {
				t.Fatalf("provider acknowledgement should unblock host archiving: %v", err)
			}
			now = pending.GitHubDeregistrationRetry.NextAttemptAt
			for i := 0; i < 2; i++ {
				if err := r.Once(ctx); err != nil {
					t.Fatal(err)
				}
			}
			deleted, err := st.GetWorker(ctx, worker.ID)
			if err != nil {
				t.Fatal(err)
			}
			if deleted.State != core.WorkerDeleted || !deleted.GitHubDeregistered || github.deleteCalls != 2 {
				t.Fatalf("expected successful GitHub retry and final deletion, got %d attempts and %+v", github.deleteCalls, deleted)
			}
			if queued := hub.Next(worker.HostID); len(queued) != 0 {
				t.Fatalf("provider cleanup was already acknowledged, got commands %+v", queued)
			}
		})
	}
}

func TestTerminalCleanupRecordsGitHubNotFoundBeforeProviderAcknowledgement(t *testing.T) {
	ctx := context.Background()
	st, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	hub, err := agenthub.New(st, "1234567890123456", "12345678901234567890123456789012")
	if err != nil {
		t.Fatal(err)
	}
	svc := &api.Service{Store: st, Hub: hub}
	hub.SetResultHandler(svc.HandleAgentResult)
	worker := core.Worker{
		ID: "worker", HostID: "compute", ProviderID: "docker", ProviderHandle: "runner-container",
		State: core.WorkerCleanupPending, GitHubRunnerID: 102,
	}
	if err := st.UpsertHost(ctx, core.Host{ID: worker.HostID}); err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertWorker(ctx, worker); err != nil {
		t.Fatal(err)
	}
	github := &provisioningTimeoutRunnerSpy{onFirstDelete: func(context.Context) error {
		return githubrunner.ErrNotFound
	}}
	r := &Reconciler{Store: st, Hub: hub, GitHub: github, Now: time.Now}
	for i := 0; i < 2; i++ {
		if err := r.Once(ctx); err != nil {
			t.Fatal(err)
		}
	}
	pending, err := st.GetWorker(ctx, worker.ID)
	if err != nil {
		t.Fatal(err)
	}
	if pending.State != core.WorkerCleanupPending || !pending.GitHubDeregistered ||
		!scheduler.OccupiesHostResources(pending) || github.deleteCalls != 1 {
		t.Fatalf("GitHub removal should be recorded while provider cleanup remains pending, got %d attempts and %+v", github.deleteCalls, pending)
	}
	commands := hub.Next(worker.HostID)
	if len(commands) != 1 || commands[0].Type != agent.CommandDelete {
		t.Fatalf("expected one provider delete, got %+v", commands)
	}
	if err := hub.HandleResult(ctx, worker.HostID, agent.CommandResult{CommandID: commands[0].ID, WorkerID: worker.ID, OK: true}); err != nil {
		t.Fatal(err)
	}
	deleted, err := st.GetWorker(ctx, worker.ID)
	if err != nil {
		t.Fatal(err)
	}
	if deleted.State != core.WorkerDeleted || deleted.ProviderHandle != "" || scheduler.OccupiesHostResources(deleted) {
		t.Fatalf("provider acknowledgement should finish cleanup and release capacity, got %+v", deleted)
	}
}

type deregistrationBackend struct {
	githubrunner.Backend
	calls        []int64
	deleteRunner func(context.Context) error
}

func (b *deregistrationBackend) DeleteRunner(ctx context.Context, _ core.GitHubScope, id int64) error {
	b.calls = append(b.calls, id)
	return b.deleteRunner(ctx)
}

func TestGitHubDeregistrationPersistsBackoffAcrossRestartAndHostArchive(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "runnerhub.db")
	st, err := store.OpenSQLite(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if st != nil {
			_ = st.Close()
		}
	}()
	if _, ok := any(st).(deletedGitHubRetryReader); !ok {
		t.Skip("requires the persistent SQLite store")
	}
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	worker := core.Worker{
		ID: "pending", HostID: "offline", State: core.WorkerCleanupPending,
		GitHubRunnerID: 42, CleanupOutcome: core.CleanupOutcomeRemoved,
	}
	legacy := core.Worker{ID: "legacy", HostID: worker.HostID, State: core.WorkerDeleted, GitHubRunnerID: 43}
	for _, entry := range []core.Worker{worker, legacy} {
		if err := st.UpsertWorker(ctx, entry); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.UpsertHost(ctx, core.Host{ID: worker.HostID, State: core.HostOffline, LastSeenAt: now.Add(-time.Hour)}); err != nil {
		t.Fatal(err)
	}
	githubErr := errors.New("GitHub returned 403")
	backend := &deregistrationBackend{deleteRunner: func(context.Context) error { return githubErr }}
	r := &Reconciler{Store: st, GitHub: backend, Now: func() time.Time { return now }}
	tick := func() core.Worker {
		t.Helper()
		if err := r.Once(ctx); err != nil {
			t.Fatal(err)
		}
		got, err := st.GetWorker(ctx, worker.ID)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	got := tick()
	if got.State != core.WorkerDeleted || got.CleanupOutcome != core.CleanupOutcomeRemoved || got.GitHubDeregistrationRetry == nil {
		t.Fatalf("expected provider cleanup to finish independently: %+v", got)
	}
	deletedAt := got.UpdatedAt
	if host, err := st.ArchiveHost(ctx, worker.HostID, "", now); err != nil || host.State != core.HostArchived {
		t.Fatalf("archive during deregistration outage: host=%+v err=%v", host, err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	st, err = store.OpenSQLite(path)
	if err != nil {
		t.Fatal(err)
	}
	r = &Reconciler{Store: st, GitHub: backend, Now: func() time.Time { return now }}

	for i, delay := range []time.Duration{
		30 * time.Second, time.Minute, 2 * time.Minute, 4 * time.Minute,
		8 * time.Minute, 16 * time.Minute, 30 * time.Minute, 30 * time.Minute,
	} {
		attempt := i + 1
		retry := got.GitHubDeregistrationRetry
		if retry == nil || !retry.Failed || retry.Attempts != attempt || !retry.NextAttemptAt.Equal(now.Add(delay)) {
			t.Fatalf("attempt %d: expected a failed retry after %s, got %+v", attempt, delay, retry)
		}
		now = retry.NextAttemptAt.Add(-time.Second)
		tick()
		if len(backend.calls) != attempt {
			t.Fatalf("attempt %d: called GitHub before deadline: %v", attempt, backend.calls)
		}
		now = retry.NextAttemptAt
		if attempt == 8 {
			backend.deleteRunner = func(context.Context) error { return githubrunner.ErrNotFound }
		}
		got = tick()
	}
	tick()
	if len(backend.calls) != 9 || slices.Contains(backend.calls, legacy.GitHubRunnerID) ||
		got.GitHubDeregistrationRetry != nil || !got.GitHubDeregistered ||
		got.State != core.WorkerDeleted || !got.UpdatedAt.Equal(deletedAt) {
		t.Fatalf("recovery changed provider state, revisited legacy records, or left retries: calls=%v worker=%+v", backend.calls, got)
	}
	events, err := st.ListAudit(ctx, 100)
	if err != nil {
		t.Fatal(err)
	}
	var outcomes []string
	for _, event := range events {
		if event.Action == "github_runner_deregistration" || event.Action == "reconcile" {
			outcomes = append(outcomes, event.Result)
		}
	}
	if !slices.Equal(outcomes, []string{"recovered", "retry_scheduled"}) {
		t.Fatalf("expected one failure and one recovery audit, got %v", outcomes)
	}
}

func TestGitHubDeregistrationPreservesConcurrentProviderAcknowledgement(t *testing.T) {
	ctx := context.Background()
	st, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	hub, err := agenthub.New(st, "1234567890123456", "12345678901234567890123456789012")
	if err != nil {
		t.Fatal(err)
	}
	hub.SetResultHandler((&api.Service{Store: st, Hub: hub}).HandleAgentResult)
	worker := core.Worker{
		ID: "worker", HostID: "offline", ProviderID: "docker", ProviderHandle: "resource",
		State: core.WorkerCleanupPending, GitHubRunnerID: 42,
	}
	if err := st.UpsertHost(ctx, core.Host{ID: worker.HostID}); err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertWorker(ctx, worker); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	r := &Reconciler{Store: st, Hub: hub, Now: func() time.Time { return now }}
	r.GitHub = &deregistrationBackend{deleteRunner: func(ctx context.Context) error {
		commands := hub.Next(worker.HostID)
		if len(commands) != 1 || commands[0].Type != agent.CommandDelete {
			t.Fatalf("expected exactly one provider delete while GitHub request is in progress: %+v", commands)
		}
		if err := hub.HandleResult(ctx, worker.HostID, agent.CommandResult{CommandID: commands[0].ID, WorkerID: worker.ID, OK: true}); err != nil {
			t.Fatal(err)
		}
		concurrent := &Reconciler{Store: st, Hub: hub, GitHub: r.GitHub, Now: r.Now}
		return concurrent.Once(ctx)
	}}
	if err := r.Once(ctx); err != nil {
		t.Fatal(err)
	}
	got, err := st.GetWorker(ctx, worker.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.State != core.WorkerDeleted || got.ProviderHandle != "" || got.CleanupOutcome != core.CleanupOutcomeRemoved ||
		!got.GitHubDeregistered || got.GitHubDeregistrationRetry != nil || len(r.GitHub.(*deregistrationBackend).calls) != 1 {
		t.Fatalf("expected one GitHub attempt and both removals recorded: %+v", got)
	}
}

func TestProviderAcknowledgementRetriesCASAfterConcurrentGitHubRemoval(t *testing.T) {
	ctx := context.Background()
	st, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	worker := core.Worker{
		ID: "worker", HostID: "host", ProviderID: "docker", ProviderHandle: "resource",
		State: core.WorkerCleanupPending, GitHubRunnerID: 42,
	}
	if err := st.UpsertHost(ctx, core.Host{ID: worker.HostID}); err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertWorker(ctx, worker); err != nil {
		t.Fatal(err)
	}
	hub, err := agenthub.New(st, "1234567890123456", "12345678901234567890123456789012")
	if err != nil {
		t.Fatal(err)
	}
	backend := &provisioningTimeoutRunnerSpy{}
	r := &Reconciler{Store: st, GitHub: backend, Hub: hub}
	wrapped := &provisioningTimeoutCASStore{Store: st}
	wrapped.beforeCAS = func(ctx context.Context) error {
		wrapped.beforeCAS = nil
		return r.Once(ctx)
	}
	resultStore := struct {
		*provisioningTimeoutCASStore
		store.ProviderDeleteResultRecorder
	}{wrapped, st}
	hub.SetResultHandler((&api.Service{Store: resultStore, Hub: hub}).HandleAgentResult)
	handle := provider.WorkerHandle{ProviderID: worker.ProviderHandle, HostID: worker.HostID}
	if err := hub.Enqueue(worker.HostID, agent.Command{
		Type: agent.CommandDelete, WorkerID: worker.ID, Provider: worker.ProviderID, Handle: &handle,
	}); err != nil {
		t.Fatal(err)
	}
	commands := hub.Next(worker.HostID)
	if len(commands) != 1 {
		t.Fatalf("expected one provider delete: %+v", commands)
	}
	if err := hub.HandleResult(ctx, worker.HostID, agent.CommandResult{
		CommandID: commands[0].ID, WorkerID: worker.ID, OK: true,
	}); err != nil {
		t.Fatal(err)
	}
	got, err := st.GetWorker(ctx, worker.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.State != core.WorkerDeleted || got.ProviderHandle != "" ||
		!got.GitHubDeregistered || got.GitHubDeregistrationRetry != nil ||
		got.CleanupOutcome != core.CleanupOutcomeRemoved || backend.deleteCalls != 1 {
		t.Fatalf("the acknowledgement overwrote GitHub cleanup: %+v", got)
	}
}

// A successful durable command that is not a delete must not release capacity.
func TestNonDeleteCommandResultDoesNotReleaseProviderReservation(t *testing.T) {
	ctx := context.Background()
	st, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	worker := core.Worker{ID: "pending-delete", HostID: "compute", ProviderID: "docker", ProviderHandle: "running-container", State: core.WorkerCleanupPending, CleanupOutcome: core.CleanupOutcomePending}
	if err := st.UpsertWorker(ctx, worker); err != nil {
		t.Fatal(err)
	}
	hub, err := agenthub.New(st, "1234567890123456", "12345678901234567890123456789012")
	if err != nil {
		t.Fatal(err)
	}
	if err := hub.Enqueue(worker.HostID, agent.Command{Type: agent.CommandInspect, WorkerID: worker.ID, Provider: worker.ProviderID}); err != nil {
		t.Fatal(err)
	}
	commands := hub.Next(worker.HostID)
	if len(commands) != 1 {
		t.Fatalf("expected durable inspect command, got %+v", commands)
	}
	svc := &api.Service{Store: st}
	if err := svc.HandleAgentResult(ctx, worker.HostID, agent.CommandResult{CommandID: commands[0].ID, WorkerID: worker.ID, OK: true}); err != nil {
		t.Fatal(err)
	}
	got, err := st.GetWorker(ctx, worker.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.State != core.WorkerCleanupPending || got.ProviderHandle != worker.ProviderHandle || !scheduler.OccupiesHostResources(got) || got.CleanupOutcome != core.CleanupOutcomePending {
		t.Fatalf("non-delete command released provider reservation: %+v", got)
	}
}
