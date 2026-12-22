package cireconcile

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/githubrunner"
	"github.com/eutelic/runnerhub/internal/images"
	"github.com/eutelic/runnerhub/internal/store"
)

type metadataCASConflictStore struct {
	*store.SQLite
	conflicts int
	attempts  int
}

func (s *metadataCASConflictStore) UpdateWorkerIfUnchanged(ctx context.Context, before, after core.Worker) (bool, error) {
	s.attempts++
	if s.attempts <= s.conflicts {
		current, err := s.SQLite.GetWorker(ctx, before.ID)
		if err != nil {
			return false, err
		}
		current.State = core.WorkerDeleted
		current.ProviderHandle = ""
		current.CleanupOutcome = core.CleanupOutcomeRemoved
		if err := s.SQLite.UpsertWorker(ctx, current); err != nil {
			return false, err
		}
		return false, nil
	}
	return s.SQLite.UpdateWorkerIfUnchanged(ctx, before, after)
}

func TestWorkerMetadataRetriesConcurrentCleanup(t *testing.T) {
	for _, tc := range []struct {
		name      string
		conflicts int
		wantError bool
	}{
		{name: "cleanup wins first compare", conflicts: 1},
		{name: "retry limit reached", conflicts: 3, wantError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			db, err := store.OpenSQLite(":memory:")
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			worker := core.Worker{ID: "worker", RunnerName: "runner", JobID: "42", State: core.WorkerCleanupPending, ProviderHandle: "container"}
			if err := db.UpsertWorker(ctx, worker); err != nil {
				t.Fatal(err)
			}
			conflicting := &metadataCASConflictStore{SQLite: db, conflicts: tc.conflicts}
			r := Reconciler{Store: conflicting}
			_, matched, err := r.updateWorkerMetadata(ctx, worker, func(current *core.Worker) bool {
				current.ValidationKey = "verified"
				return true
			})
			if tc.wantError {
				if err == nil || !strings.Contains(err.Error(), "changed concurrently") || matched {
					t.Fatalf("matched=%t error=%v, want retry exhaustion", matched, err)
				}
			} else if err != nil || !matched {
				t.Fatalf("matched=%t error=%v, want successful retry", matched, err)
			}
			got, err := db.GetWorker(ctx, worker.ID)
			if err != nil {
				t.Fatal(err)
			}
			if got.State != core.WorkerDeleted || got.ProviderHandle != "" || got.CleanupOutcome != core.CleanupOutcomeRemoved {
				t.Fatalf("concurrent cleanup was overwritten: %+v", got)
			}
			if !tc.wantError && got.ValidationKey != "verified" {
				t.Fatalf("metadata not written after retry: %+v", got)
			}
			if tc.wantError && got.ValidationKey != "" {
				t.Fatalf("metadata changed after retry exhaustion: %+v", got)
			}
		})
	}
}

type workerMetadataGitHub struct {
	fakeGitHub
	onJobs func()
	onFile func()
}

func (g workerMetadataGitHub) ListWorkflowJobsAttempt(ctx context.Context, scope core.GitHubScope, runID int64, attempt int) ([]githubrunner.WorkflowJob, error) {
	g.onJobs()
	return g.fakeGitHub.ListWorkflowJobsAttempt(ctx, scope, runID, attempt)
}

func (g workerMetadataGitHub) GetRepositoryFile(ctx context.Context, scope core.GitHubScope, path, ref string) (githubrunner.RepositoryFile, error) {
	g.onFile()
	return g.fakeGitHub.GetRepositoryFile(ctx, scope, path, ref)
}

func TestReconcileWorkerMetadataPreservesDeleteAcknowledgement(t *testing.T) {
	for _, tc := range []struct {
		name          string
		deleteOnJobs  bool
		changeJob     bool
		image         string
		wantIdentity  bool
		wantExclusion string
	}{
		{name: "attempt backfill", deleteOnJobs: true, image: images.DefaultRunnerImage, wantIdentity: true},
		{name: "validation identity", image: images.DefaultRunnerImage, wantIdentity: true},
		{name: "validation exclusion", image: "runner:latest", wantExclusion: validationExclusionUnpinnedRunnerImage},
		{name: "job changed", deleteOnJobs: true, changeJob: true, image: images.DefaultRunnerImage},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			st, err := store.OpenSQLite(":memory:")
			if err != nil {
				t.Fatal(err)
			}
			defer st.Close()

			now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
			worker := core.Worker{
				ID: "worker", HostID: "host", Repository: "eutelic/runnerhub", WorkflowRunID: 10,
				RunnerName: "runner", State: core.WorkerCompleted, ProviderHandle: "container",
				GitHubRunnerOS: "linux", Isolation: core.IsolationContainerTrusted, Image: tc.image,
				StartedAt: now.Add(-10 * time.Minute), CompletedAt: now.Add(-5 * time.Minute),
			}
			if err := st.UpsertWorker(ctx, worker); err != nil {
				t.Fatal(err)
			}
			if err := st.UpsertHost(ctx, core.Host{ID: "host", Architecture: "amd64"}); err != nil {
				t.Fatal(err)
			}

			acknowledged := false
			acknowledgeDelete := func() {
				if acknowledged {
					return
				}
				acknowledged = true
				current, err := st.GetWorker(ctx, worker.ID)
				if err != nil {
					t.Fatal(err)
				}
				current.State = core.WorkerDeleted
				current.ProviderHandle = ""
				current.CleanupOutcome = core.CleanupOutcomeRemoved
				if tc.changeJob {
					current.JobID = "99"
				}
				if err := st.UpsertWorker(ctx, current); err != nil {
					t.Fatal(err)
				}
			}
			gh := workerMetadataGitHub{
				fakeGitHub: fakeGitHub{
					runs: map[int64]githubrunner.WorkflowRunMetadata{
						10: {ID: 10, Attempt: 1, Name: "ci", Path: ".github/workflows/ci.yml", Event: "push",
							HeadSHA: "commit", HeadTreeSHA: "tree", CreatedAt: now.Add(-15 * time.Minute)},
					},
					jobs: map[string][]githubrunner.WorkflowJob{
						"10:1": {{ID: 11, Name: "validate", RunnerName: worker.RunnerName, Conclusion: "success"}},
					},
				},
				onJobs: func() {},
				onFile: func() {},
			}
			if tc.deleteOnJobs {
				gh.onJobs = acknowledgeDelete
			} else {
				gh.onFile = acknowledgeDelete
			}
			rec := &Reconciler{Store: st, GitHub: gh, Lookback: 24 * time.Hour, Now: func() time.Time { return now }}
			if err := rec.Once(ctx); err != nil {
				t.Fatal(err)
			}
			if !acknowledged {
				t.Fatal("GitHub callback did not interleave a delete acknowledgement")
			}
			got, err := st.GetWorker(ctx, worker.ID)
			if err != nil {
				t.Fatal(err)
			}
			if got.State != core.WorkerDeleted || got.ProviderHandle != "" || got.CleanupOutcome != core.CleanupOutcomeRemoved {
				t.Fatalf("delete acknowledgement was overwritten: state=%s handle=%q outcome=%q", got.State, got.ProviderHandle, got.CleanupOutcome)
			}
			if tc.changeJob {
				if got.JobID != "99" || got.WorkflowRunAttempt != 0 || got.ValidationKey != "" || got.ValidationExclusionReason != "" {
					t.Fatalf("stale CI metadata was applied to the changed job: %+v", got)
				}
				return
			}
			if got.JobID != "11" || got.WorkflowRunAttempt != 1 ||
				(got.ValidationKey != "") != tc.wantIdentity || got.ValidationExclusionReason != tc.wantExclusion {
				t.Fatalf("CI metadata was not backfilled as expected: %+v", got)
			}
		})
	}
}
