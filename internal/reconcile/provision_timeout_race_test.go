package reconcile

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/agent"
	"github.com/eutelic/runnerhub/internal/agenthub"
	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/githubrunner"
	"github.com/eutelic/runnerhub/internal/store"
	"github.com/eutelic/runnerhub/internal/store/storetest"
)

// Simulate an agent result committed after Once read its worker snapshot,
// immediately before the timeout attempts to persist its stale observation.
type provisioningTimeoutCASStore struct {
	store.Store
	beforeCAS func(context.Context) error
	afterCAS  func(context.Context) error
	failCAS   error
}

func (s *provisioningTimeoutCASStore) UpdateWorkerIfUnchanged(ctx context.Context, before, after core.Worker) (bool, error) {
	if s.beforeCAS != nil {
		if err := s.beforeCAS(ctx); err != nil {
			return false, err
		}
	}
	if s.failCAS != nil {
		return false, s.failCAS
	}
	saved, err := s.Store.UpdateWorkerIfUnchanged(ctx, before, after)
	if err != nil || !saved || s.afterCAS == nil {
		return saved, err
	}
	if err := s.afterCAS(ctx); err != nil {
		return false, err
	}
	return saved, nil
}

type provisioningTimeoutRunnerSpy struct {
	githubrunner.Backend
	deleteCalls   int
	deleteErrOnce bool
	onFirstDelete func(context.Context) error
}

func (s *provisioningTimeoutRunnerSpy) DeleteRunner(ctx context.Context, _ core.GitHubScope, _ int64) error {
	s.deleteCalls++
	if s.deleteCalls == 1 && s.onFirstDelete != nil {
		if err := s.onFirstDelete(ctx); err != nil {
			return err
		}
	}
	if s.deleteErrOnce && s.deleteCalls == 1 {
		return errors.New("temporary GitHub deletion failure")
	}
	return nil
}

func TestProvisionTimeoutDoesNotOverwriteConcurrentAgentCreate(t *testing.T) {
	ctx := context.Background()
	st, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	now := time.Date(2026, 11, 18, 15, 0, 0, 0, time.UTC)
	original := core.Worker{
		ID: "late-create", State: core.WorkerProvisioning,
		RunnerName: "runner-late", GitHubRunnerID: 77,
		UpdatedAt: now.Add(-11 * time.Minute),
	}
	if err := st.UpsertWorker(ctx, original); err != nil {
		t.Fatal(err)
	}

	casCalls := 0
	wrapped := &provisioningTimeoutCASStore{Store: st}
	wrapped.beforeCAS = func(ctx context.Context) error {
		casCalls++
		late := original
		late.ProviderHandle = "docker-created-after-snapshot"
		late.HostID = "compute"
		late.UpdatedAt = now
		return st.UpsertWorker(ctx, late)
	}
	github := &provisioningTimeoutRunnerSpy{}
	r := &Reconciler{Store: wrapped, GitHub: github, Now: func() time.Time { return now }}
	if err := r.Once(ctx); err != nil {
		t.Fatal(err)
	}
	got, err := st.GetWorker(ctx, original.ID)
	if err != nil {
		t.Fatal(err)
	}
	if casCalls != 1 {
		t.Fatalf("CAS attempts=%d, want 1", casCalls)
	}
	if got.State != core.WorkerProvisioning || got.ProviderHandle != "docker-created-after-snapshot" ||
		got.HostID != "compute" || !got.UpdatedAt.Equal(now) {
		t.Fatalf("timeout clobbered the newly observed provider handle: %+v", got)
	}
	if github.deleteCalls != 0 {
		t.Fatalf("timeout did not commit but deleted %d GitHub registrations", github.deleteCalls)
	}
}

func TestProvisionTimeoutCommitsBeforeDeletingGitHubRegistration(t *testing.T) {
	ctx := context.Background()
	st, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	now := time.Date(2026, 11, 18, 15, 0, 0, 0, time.UTC)
	original := core.Worker{
		ID: "timed-out", State: core.WorkerProvisioning,
		RunnerName: "runner-expired", GitHubRunnerID: 78,
		UpdatedAt: now.Add(-11 * time.Minute),
	}
	if err := st.UpsertWorker(ctx, original); err != nil {
		t.Fatal(err)
	}

	github := &provisioningTimeoutRunnerSpy{}
	storetest.Listened(t, st, now, time.Hour)
	r := &Reconciler{Store: st, GitHub: github, Now: func() time.Time { return now }}
	if err := r.Once(ctx); err != nil {
		t.Fatal(err)
	}
	got, err := st.GetWorker(ctx, original.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.State != core.WorkerFailed || got.FailedAt.IsZero() ||
		got.FailureReason != "provisioning timed out before provider handle was recorded" {
		t.Fatalf("timeout did not record a failed worker: %+v", got)
	}
	if github.deleteCalls != 1 {
		t.Fatalf("committed timeout deleted %d GitHub registrations, want 1", github.deleteCalls)
	}
}

func TestProvisionTimeoutStoreErrorLeavesRegistrationAndWorkerUntouched(t *testing.T) {
	ctx := context.Background()
	st, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	now := time.Date(2026, 11, 18, 15, 0, 0, 0, time.UTC)
	original := core.Worker{
		ID: "failed-cas", State: core.WorkerProvisioning,
		RunnerName: "runner-failed-cas", GitHubRunnerID: 88,
		UpdatedAt: now.Add(-11 * time.Minute),
	}
	if err := st.UpsertWorker(ctx, original); err != nil {
		t.Fatal(err)
	}
	sentinel := errors.New("database unavailable")
	wrapped := &provisioningTimeoutCASStore{Store: st, failCAS: sentinel}
	github := &provisioningTimeoutRunnerSpy{}
	r := &Reconciler{Store: wrapped, GitHub: github, Now: func() time.Time { return now }}
	current := original
	if err := r.reconcileWorker(ctx, &current, nil); !errors.Is(err, sentinel) {
		t.Fatalf("timeout error = %v, want store error", err)
	}
	got, err := st.GetWorker(ctx, original.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.State != core.WorkerProvisioning || got.GitHubRunnerID != 88 || !got.FailedAt.IsZero() {
		t.Fatalf("database write failure changed worker: %+v", got)
	}
	if github.deleteCalls != 0 {
		t.Fatalf("database write failed but deleted %d GitHub runners", github.deleteCalls)
	}
}

func TestProvisionTimeoutRetriesFailedGitHubRegistrationDeletion(t *testing.T) {
	ctx := context.Background()
	st, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	now := time.Date(2026, 11, 18, 15, 0, 0, 0, time.UTC)
	original := core.Worker{
		ID: "github-delete-retry", State: core.WorkerProvisioning,
		RunnerName: "runner-delete-retry", GitHubRunnerID: 89,
		UpdatedAt: now.Add(-11 * time.Minute),
	}
	if err := st.UpsertWorker(ctx, original); err != nil {
		t.Fatal(err)
	}
	github := &provisioningTimeoutRunnerSpy{deleteErrOnce: true}
	storetest.Listened(t, st, now, time.Hour)
	r := &Reconciler{Store: st, GitHub: github, Now: func() time.Time { return now }}
	if err := r.Once(ctx); err != nil {
		t.Fatal(err)
	}
	got, err := st.GetWorker(ctx, original.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.State != core.WorkerFailed || github.deleteCalls != 1 {
		t.Fatalf("first tick state=%s, deletions=%d; want failed and one attempt", got.State, github.deleteCalls)
	}
	now = got.GitHubDeregistrationRetry.NextAttemptAt
	if err := r.Once(ctx); err != nil {
		t.Fatal(err)
	}
	got, err = st.GetWorker(ctx, original.ID)
	if err != nil {
		t.Fatal(err)
	}
	if github.deleteCalls != 2 || got.State != core.WorkerDeleted {
		t.Fatalf("deletion retry count=%d, worker state=%s; want 2 and deleted", github.deleteCalls, got.State)
	}
}

// The actual authenticated late-create command handler is independently covered
// by the agent lifecycle tests. Simulate its durable cleanup-pending result at
// both interleavings around the reconciler's GitHub deregistration, then prove
// the next pass queues deletion of the exact physical provider handle.
func TestProvisionTimeoutRetainsLateCreateAndQueuesPhysicalCleanup(t *testing.T) {
	for _, when := range []string{"after-cas", "during-github-delete", "after-github-delete"} {
		t.Run(when, func(t *testing.T) {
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
			now := time.Date(2026, 11, 18, 15, 0, 0, 0, time.UTC)
			original := core.Worker{
				ID: "late-create-cleanup", State: core.WorkerProvisioning,
				HostID: "compute", ProviderID: "docker",
				RunnerName: "runner-late-cleanup", GitHubRunnerID: 90,
				UpdatedAt: now.Add(-11 * time.Minute),
			}
			if err := st.UpsertHost(ctx, core.Host{ID: original.HostID}); err != nil {
				t.Fatal(err)
			}
			if err := st.UpsertWorker(ctx, original); err != nil {
				t.Fatal(err)
			}
			lateResult := func(ctx context.Context) error {
				worker, err := st.GetWorker(ctx, original.ID)
				if err != nil {
					return err
				}
				if worker.State != core.WorkerFailed {
					return errors.New("late-create result was delivered before timeout committed")
				}
				worker.State = core.WorkerCleanupPending
				worker.ProviderHandle = "docker-late-physical-resource"
				worker.UpdatedAt = now.Add(time.Second)
				return st.UpsertWorker(ctx, worker)
			}
			wrapped := &provisioningTimeoutCASStore{Store: st}
			github := &provisioningTimeoutRunnerSpy{}
			if when == "after-cas" {
				wrapped.afterCAS = lateResult
			} else if when == "during-github-delete" {
				github.onFirstDelete = lateResult
			}
			r := &Reconciler{Store: wrapped, Hub: hub, GitHub: github, Now: func() time.Time { return now }}
			if err := r.Once(ctx); err != nil {
				t.Fatal(err)
			}
			if when == "after-github-delete" {
				if err := lateResult(ctx); err != nil {
					t.Fatal(err)
				}
			}
			got, err := st.GetWorker(ctx, original.ID)
			if err != nil {
				t.Fatal(err)
			}
			if got.State != core.WorkerCleanupPending || got.ProviderHandle != "docker-late-physical-resource" {
				t.Fatalf("late create handle lost after timeout: %+v", got)
			}
			if err := r.Once(ctx); err != nil {
				t.Fatal(err)
			}
			commands := hub.Next("compute")
			if len(commands) != 1 || commands[0].Type != agent.CommandDelete ||
				commands[0].WorkerID != original.ID || commands[0].Handle == nil ||
				commands[0].Handle.ProviderID != got.ProviderHandle {
				t.Fatalf("physical provider cleanup was not queued for late handle: %+v", commands)
			}
		})
	}
}

func TestTerminalCleanupCASPreservesLateProviderHandle(t *testing.T) {
	for _, initialState := range []core.WorkerState{core.WorkerFailed, core.WorkerCleanupPending} {
		t.Run(string(initialState), func(t *testing.T) {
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
			now := time.Date(2026, 11, 18, 15, 0, 0, 0, time.UTC)
			original := core.Worker{
				ID: "late-terminal-provider", State: initialState,
				HostID: "compute", ProviderID: "docker",
				UpdatedAt: now.Add(-time.Minute),
			}
			if err := st.UpsertHost(ctx, core.Host{ID: original.HostID}); err != nil {
				t.Fatal(err)
			}
			if err := st.UpsertWorker(ctx, original); err != nil {
				t.Fatal(err)
			}
			casCalls := 0
			wrapped := &provisioningTimeoutCASStore{Store: st}
			wrapped.beforeCAS = func(ctx context.Context) error {
				casCalls++
				late := original
				late.State = core.WorkerCleanupPending
				late.ProviderHandle = "docker-created-during-terminal-cleanup"
				late.UpdatedAt = now
				return st.UpsertWorker(ctx, late)
			}
			r := &Reconciler{Store: wrapped, Hub: hub, Now: func() time.Time { return now }}
			if err := r.Once(ctx); err != nil {
				t.Fatal(err)
			}
			got, err := st.GetWorker(ctx, original.ID)
			if err != nil {
				t.Fatal(err)
			}
			if casCalls != 1 || got.State != core.WorkerCleanupPending ||
				got.ProviderHandle != "docker-created-during-terminal-cleanup" {
				t.Fatalf("terminal CAS clobbered newly reported provider resource: calls=%d worker=%+v", casCalls, got)
			}
			if err := r.Once(ctx); err != nil {
				t.Fatal(err)
			}
			commands := hub.Next("compute")
			if len(commands) != 1 || commands[0].Type != agent.CommandDelete ||
				commands[0].WorkerID != original.ID || commands[0].Handle == nil ||
				commands[0].Handle.ProviderID != got.ProviderHandle {
				t.Fatalf("late provider resource was not scheduled for exact cleanup: %+v", commands)
			}
		})
	}
}
