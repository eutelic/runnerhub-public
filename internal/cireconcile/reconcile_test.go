package cireconcile

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/ciaudit"
	"github.com/eutelic/runnerhub/internal/ciaudit/workflowparser"
	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/githubrunner"
	"github.com/eutelic/runnerhub/internal/images"
	"github.com/eutelic/runnerhub/internal/store"
)

type fakeGitHub struct {
	runs     map[int64]githubrunner.WorkflowRunMetadata
	attempts map[string]githubrunner.WorkflowRunMetadata
	jobs     map[string][]githubrunner.WorkflowJob
	prs      map[int]githubrunner.PullRequestMetadata
	files    map[string]githubrunner.RepositoryFile
}

func (f fakeGitHub) GetWorkflowRun(_ context.Context, _ core.GitHubScope, runID int64) (githubrunner.WorkflowRunMetadata, error) {
	run, ok := f.runs[runID]
	if !ok {
		return githubrunner.WorkflowRunMetadata{}, fmt.Errorf("run %d not found", runID)
	}
	return run, nil
}

func (f fakeGitHub) GetWorkflowRunAttempt(_ context.Context, _ core.GitHubScope, runID int64, attempt int) (githubrunner.WorkflowRunMetadata, error) {
	run, ok := f.attempts[fmt.Sprintf("%d:%d", runID, attempt)]
	if !ok {
		return githubrunner.WorkflowRunMetadata{}, fmt.Errorf("run %d attempt %d not found", runID, attempt)
	}
	return run, nil
}

func (f fakeGitHub) ListWorkflowJobsAttempt(_ context.Context, _ core.GitHubScope, runID int64, attempt int) ([]githubrunner.WorkflowJob, error) {
	return append([]githubrunner.WorkflowJob(nil), f.jobs[fmt.Sprintf("%d:%d", runID, attempt)]...), nil
}

func (f fakeGitHub) GetPullRequest(_ context.Context, _ core.GitHubScope, number int) (githubrunner.PullRequestMetadata, error) {
	pr, ok := f.prs[number]
	if !ok {
		return githubrunner.PullRequestMetadata{}, fmt.Errorf("PR %d not found", number)
	}
	return pr, nil
}

func (f fakeGitHub) GetRepositoryFile(_ context.Context, _ core.GitHubScope, path, ref string) (githubrunner.RepositoryFile, error) {
	file, ok := f.files[ref+":"+path]
	if !ok {
		// Legacy reconciliation fixtures predate workflow-source classification.
		// Give them explicit conservative source evidence by workflow path.
		source := `name: test
on: [push]
jobs:
  validate:
    runs-on: ubuntu-latest
    steps:
      - run: go test ./...
`
		if path == ".github/workflows/build.yml" {
			source = `name: build
on: [push]
jobs:
  build:
    runs-on: ubuntu-latest
    steps:
      - uses: vendor/unknown-action@0123456789012345678901234567890123456789
`
		}
		if path == ".github/workflows/publish-images.yml" {
			source = `name: images
on: [push]
jobs:
  publish:
    runs-on: ubuntu-latest
    steps:
      - uses: docker/build-push-action@0123456789012345678901234567890123456789
        with:
          push: true
          tags: example/app:latest
`
		}
		return githubrunner.RepositoryFile{SHA: "fixture-" + ref, Content: []byte(source)}, nil
	}
	return file, nil
}

type noCallGitHub struct{}

func (noCallGitHub) GetWorkflowRun(context.Context, core.GitHubScope, int64) (githubrunner.WorkflowRunMetadata, error) {
	return githubrunner.WorkflowRunMetadata{}, errors.New("unexpected GetWorkflowRun call")
}
func (noCallGitHub) GetWorkflowRunAttempt(context.Context, core.GitHubScope, int64, int) (githubrunner.WorkflowRunMetadata, error) {
	return githubrunner.WorkflowRunMetadata{}, errors.New("unexpected GetWorkflowRunAttempt call")
}
func (noCallGitHub) ListWorkflowJobsAttempt(context.Context, core.GitHubScope, int64, int) ([]githubrunner.WorkflowJob, error) {
	return nil, errors.New("unexpected ListWorkflowJobsAttempt call")
}
func (noCallGitHub) GetPullRequest(context.Context, core.GitHubScope, int) (githubrunner.PullRequestMetadata, error) {
	return githubrunner.PullRequestMetadata{}, errors.New("unexpected GetPullRequest call")
}
func (noCallGitHub) GetRepositoryFile(context.Context, core.GitHubScope, string, string) (githubrunner.RepositoryFile, error) {
	return githubrunner.RepositoryFile{}, errors.New("unexpected GetRepositoryFile call")
}

func TestReconcilePersistsAttemptsAndDeterministicFindings(t *testing.T) {
	ctx := context.Background()
	st, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	now := time.Date(2026, 9, 22, 12, 0, 0, 0, time.UTC)
	oldCreated := time.Date(2026, 9, 22, 10, 0, 0, 0, time.UTC)
	newCreated := time.Date(2026, 9, 22, 10, 15, 0, 0, time.UTC)
	mergedAt := time.Date(2026, 9, 22, 10, 20, 0, 0, time.UTC)
	publishCreated := time.Date(2026, 9, 22, 11, 0, 0, 0, time.UTC)
	publishMerged := time.Date(2026, 9, 22, 11, 10, 0, 0, time.UTC)

	workers := []core.Worker{
		{ID: "old", Repository: "eutelic/runnerhub", WorkflowRunID: 100, JobID: "101", RunnerName: "runner-old", StartedAt: oldCreated.Add(time.Minute), CompletedAt: oldCreated.Add(30 * time.Minute), Resources: core.Resources{CPUMillis: 1000, MemoryBytes: 1 << 30}},
		{ID: "new", Repository: "eutelic/runnerhub", WorkflowRunID: 200, JobID: "201", RunnerName: "runner-new", StartedAt: newCreated.Add(time.Minute), CompletedAt: newCreated.Add(25 * time.Minute), Resources: core.Resources{CPUMillis: 1000, MemoryBytes: 1 << 30}},
		{ID: "publish", Repository: "eutelic/runnerhub", WorkflowRunID: 300, JobID: "301", RunnerName: "runner-publish", StartedAt: publishCreated.Add(time.Minute), CompletedAt: publishCreated.Add(30 * time.Minute), Resources: core.Resources{CPUMillis: 1000, MemoryBytes: 1 << 30}},
	}
	for _, worker := range workers {
		if err := st.UpsertWorker(ctx, worker); err != nil {
			t.Fatal(err)
		}
	}

	run := func(id int64, name, sha string, created time.Time, pr int) githubrunner.WorkflowRunMetadata {
		return githubrunner.WorkflowRunMetadata{
			ID: id, Attempt: 1, Name: name, Path: ".github/workflows/" + name + ".yml",
			Event: "pull_request", Status: "completed", Conclusion: "success",
			HeadBranch: "feature", HeadSHA: sha, HeadTreeSHA: "tree-" + sha, CreatedAt: created, PullRequestNumbers: []int{pr},
		}
	}
	oldRun := run(100, "ci", "aaa", oldCreated, 5)
	newRun := run(200, "ci", "bbb", newCreated, 5)
	publishRun := run(300, "publish-images", "ccc", publishCreated, 6)
	gh := fakeGitHub{
		runs:     map[int64]githubrunner.WorkflowRunMetadata{100: oldRun, 200: newRun, 300: publishRun},
		attempts: map[string]githubrunner.WorkflowRunMetadata{"100:1": oldRun, "200:1": newRun, "300:1": publishRun},
		jobs: map[string][]githubrunner.WorkflowJob{
			"100:1": {{ID: 101, Name: "core", RunnerName: "runner-old"}},
			"200:1": {{ID: 201, Name: "core", RunnerName: "runner-new"}},
			"300:1": {{ID: 301, Name: "publish", RunnerName: "runner-publish"}},
		},
		prs: map[int]githubrunner.PullRequestMetadata{
			5: {Number: 5, State: "closed", MergedAt: mergedAt, HeadRef: "feature", HeadSHA: "bbb", BaseRef: "main"},
			6: {Number: 6, State: "closed", MergedAt: publishMerged, HeadRef: "feature", HeadSHA: "ccc", BaseRef: "main"},
		},
	}

	rec := &Reconciler{Store: st, GitHub: gh, Lookback: 24 * time.Hour, Now: func() time.Time { return now }}
	if err := rec.Once(ctx); err != nil {
		t.Fatal(err)
	}

	gotOld, err := st.GetWorker(ctx, "old")
	if err != nil {
		t.Fatal(err)
	}
	if gotOld.WorkflowRunAttempt != 1 {
		t.Fatalf("old workflow attempt=%d want 1", gotOld.WorkflowRunAttempt)
	}

	runs, err := st.ListCIWorkflowRuns(ctx, "eutelic/runnerhub", now.Add(-24*time.Hour), now)
	if err != nil {
		t.Fatal(err)
	}
	if len(runs) != 3 {
		t.Fatalf("stored runs=%d want 3", len(runs))
	}
	for _, stored := range runs {
		// Workflow sources fetched for classification also yield the static
		// structure model persisted with the run.
		if stored.WorkflowStructure == nil || stored.WorkflowStructure.Version != ciaudit.WorkflowStructureVersion ||
			len(stored.WorkflowStructure.Jobs) != 1 {
			t.Fatalf("run %d structure=%+v", stored.RunID, stored.WorkflowStructure)
		}
	}

	findings, err := st.ListCIFindings(ctx, "eutelic/runnerhub", now.Add(-24*time.Hour), now)
	if err != nil {
		t.Fatal(err)
	}
	counts := map[string]int{}
	for _, finding := range findings {
		counts[finding.JobID+":"+finding.DetectorID]++
		if finding.JobID == "publish" {
			t.Fatalf("publish workflow must not produce confirmed waste: %+v", finding)
		}
	}
	if counts["old:post-merge-validation"] != 1 || counts["old:superseded-validation"] != 1 {
		t.Fatalf("old findings=%v", counts)
	}
	if counts["new:post-merge-validation"] != 1 {
		t.Fatalf("new findings=%v", counts)
	}
	if len(findings) != 3 {
		t.Fatalf("findings=%+v", findings)
	}

	// Completed run/PR metadata is immutable and persisted. A later pass should
	// not need GitHub at all for the same executions.
	cached := &Reconciler{Store: st, GitHub: noCallGitHub{}, Lookback: 24 * time.Hour, Now: func() time.Time { return now }}
	if err := cached.Once(ctx); err != nil {
		t.Fatalf("cached reconciliation unexpectedly called GitHub: %v", err)
	}
}

func TestReconcileFailedWorkerUsesGitHubCompletionTime(t *testing.T) {
	ctx := context.Background()
	st, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	now := time.Date(2026, 9, 22, 12, 0, 0, 0, time.UTC)
	started := now.Add(-2 * time.Hour)
	failedAt := started.Add(20 * time.Minute)
	mergedAt := started.Add(10 * time.Minute)
	worker := core.Worker{
		ID: "failed", Repository: "eutelic/runnerhub", WorkflowRunID: 400, JobID: "401",
		RunnerName: "runner-failed", StartedAt: started, FailedAt: failedAt,
		Resources: core.Resources{CPUMillis: 1000, MemoryBytes: 1 << 30},
	}
	if err := st.UpsertWorker(ctx, worker); err != nil {
		t.Fatal(err)
	}
	run := githubrunner.WorkflowRunMetadata{
		ID: 400, Attempt: 1, Name: "ci", Path: ".github/workflows/ci.yml",
		Event: "pull_request", Status: "completed", Conclusion: "failure",
		HeadBranch: "feature", HeadSHA: "ddd", HeadTreeSHA: "tree-ddd", CreatedAt: started.Add(-time.Minute),
		PullRequestNumbers: []int{9},
	}
	gh := fakeGitHub{
		runs:     map[int64]githubrunner.WorkflowRunMetadata{400: run},
		attempts: map[string]githubrunner.WorkflowRunMetadata{"400:1": run},
		jobs: map[string][]githubrunner.WorkflowJob{
			"400:1": {{ID: 401, Name: "core", RunnerName: "runner-failed", StartedAt: started, CompletedAt: failedAt}},
		},
		prs: map[int]githubrunner.PullRequestMetadata{
			9: {Number: 9, State: "closed", MergedAt: mergedAt, HeadRef: "feature", HeadSHA: "ddd", BaseRef: "main"},
		},
	}
	rec := &Reconciler{Store: st, GitHub: gh, Lookback: 24 * time.Hour, Now: func() time.Time { return now }}
	if err := rec.Once(ctx); err != nil {
		t.Fatal(err)
	}
	got, err := st.GetWorker(ctx, "failed")
	if err != nil {
		t.Fatal(err)
	}
	if got.WorkflowRunAttempt != 1 || !got.CompletedAt.Equal(failedAt) {
		t.Fatalf("worker=%+v", got)
	}
	findings, err := st.ListCIFindings(ctx, "eutelic/runnerhub", now.Add(-24*time.Hour), now)
	if err != nil {
		t.Fatal(err)
	}
	if len(findings) != 1 || findings[0].DetectorID != "post-merge-validation" {
		t.Fatalf("findings=%+v", findings)
	}
}

func TestReconcilePersistsValidationCoverageExclusions(t *testing.T) {
	ctx := context.Background()
	st, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	now := time.Date(2026, 9, 24, 19, 0, 0, 0, time.UTC)
	workers := []core.Worker{
		{
			ID: "dind", HostID: "host-1", Repository: "eutelic/runnerhub",
			WorkflowRunID: 700, WorkflowRunAttempt: 1, JobID: "7001", JobName: "test",
			GitHubRunnerOS: "linux", Isolation: core.IsolationContainerDinD, Image: images.DefaultRunnerImage,
			StartedAt: now.Add(-20 * time.Minute), CompletedAt: now.Add(-19 * time.Minute), JobResult: "success",
		},
		{
			ID: "unclassified", HostID: "host-1", Repository: "eutelic/runnerhub",
			WorkflowRunID: 701, WorkflowRunAttempt: 1, JobID: "7002", JobName: "build",
			GitHubRunnerOS: "linux", Isolation: core.IsolationContainerTrusted, Image: images.DefaultRunnerImage,
			StartedAt: now.Add(-10 * time.Minute), CompletedAt: now.Add(-9 * time.Minute), JobResult: "success",
		},
	}
	for _, worker := range workers {
		if err := st.UpsertWorker(ctx, worker); err != nil {
			t.Fatal(err)
		}
	}

	run := func(id int64, name, sha string, created time.Time) githubrunner.WorkflowRunMetadata {
		return githubrunner.WorkflowRunMetadata{
			ID: id, Attempt: 1, Name: name, Path: ".github/workflows/" + name + ".yml",
			Event: "push", Status: "completed", Conclusion: "success",
			HeadBranch: "main", HeadSHA: sha, HeadTreeSHA: "tree-" + sha, CreatedAt: created,
		}
	}
	gh := fakeGitHub{
		runs: map[int64]githubrunner.WorkflowRunMetadata{
			700: run(700, "ci", "dind-sha", now.Add(-21*time.Minute)),
			701: run(701, "build", "build-sha", now.Add(-11*time.Minute)),
		},
	}
	rec := &Reconciler{Store: st, GitHub: gh, Lookback: 24 * time.Hour, Now: func() time.Time { return now }}
	if err := rec.Once(ctx); err != nil {
		t.Fatal(err)
	}

	dind, err := st.GetWorker(ctx, "dind")
	if err != nil {
		t.Fatal(err)
	}
	if dind.ValidationExclusionAnalysisVersion == "" || dind.ValidationExclusionReason != validationExclusionUnsupportedIsolation {
		t.Fatalf("dind exclusion=%+v", dind)
	}
	unclassified, err := st.GetWorker(ctx, "unclassified")
	if err != nil {
		t.Fatal(err)
	}
	if unclassified.ValidationExclusionAnalysisVersion == "" || unclassified.ValidationExclusionReason != validationExclusionWorkflowUnclassified {
		t.Fatalf("unclassified exclusion=%+v", unclassified)
	}
}

func TestReconcileDetectsEquivalentValidationAcrossDifferentCommitSHAs(t *testing.T) {
	st := reconcileSameTreeRuns(t, "push", "push")
	ctx := context.Background()
	now := time.Date(2026, 9, 23, 13, 0, 0, 0, time.UTC)

	first, err := st.GetWorker(ctx, "first-job")
	if err != nil {
		t.Fatal(err)
	}
	second, err := st.GetWorker(ctx, "second-job")
	if err != nil {
		t.Fatal(err)
	}
	if first.ValidationKey == "" || first.ValidationKey != second.ValidationKey {
		t.Fatalf("validation keys differ: first=%q second=%q", first.ValidationKey, second.ValidationKey)
	}
	if first.ValidationInputHash == "" || first.ValidationInputHash != second.ValidationInputHash {
		t.Fatalf("input hashes differ: first=%q second=%q", first.ValidationInputHash, second.ValidationInputHash)
	}

	findings, err := st.ListCIFindings(ctx, "eutelic/runnerhub", now.Add(-24*time.Hour), now)
	if err != nil {
		t.Fatal(err)
	}
	foundEquivalent := false
	for _, finding := range findings {
		if finding.JobID == "second-job" && finding.DetectorID == "equivalent-validation" {
			foundEquivalent = true
			if finding.Class != "input-equivalent" {
				t.Fatalf("equivalent finding class=%q", finding.Class)
			}
		}
	}
	if !foundEquivalent {
		t.Fatalf("expected equivalent validation finding, got %+v", findings)
	}
}

// Only GitHub's own success makes a job proof for a later one. The runner
// listener reports it as "succeeded".
func TestReconcileCertifiesOnlyExplicitSuccess(t *testing.T) {
	now := time.Date(2026, 9, 23, 13, 0, 0, 0, time.UTC)
	for result, want := range map[string]bool{
		"succeeded": true, "success": true,
		"completed": false, "": false, "failed": false, "failure": false, "canceled": false, "cancelled": false,
	} {
		t.Run("result "+result, func(t *testing.T) {
			st := reconcileSameTreeRuns(t, "push", "push", func(_ *store.SQLite, workers []core.Worker) {
				workers[0].JobResult = result
				if !want {
					workers[1].JobResult = "failed" // Leaves no certificate of its own.
				}
			})
			second, err := st.GetWorker(t.Context(), "second-job")
			if err != nil || second.ValidationKey == "" {
				t.Fatalf("second job = %+v, %v", second, err)
			}
			certificate, err := st.GetCIValidationCertificate(t.Context(), "eutelic/runnerhub", second.ValidationKey)
			if want && (err != nil || certificate.Result != "success") || !want && !errors.Is(err, store.ErrNotFound) {
				t.Errorf("certificate = %+v, %v", certificate, err)
			}
			findings, err := st.ListCIFindings(t.Context(), "eutelic/runnerhub", now.Add(-24*time.Hour), now)
			if err != nil {
				t.Fatal(err)
			}
			found := slices.ContainsFunc(findings, func(finding ciaudit.Finding) bool {
				return finding.JobID == "second-job" && finding.DetectorID == "equivalent-validation"
			})
			if found != want {
				t.Errorf("equivalent finding = %v, want %v: %+v", found, want, findings)
			}
		})
	}
}

// A failed job was not equal to the one that passed, and an estimated start
// would overstate the saved time.
func TestReconcileReportsOnlyMeasuredSuccessAsAvoidable(t *testing.T) {
	now := time.Date(2026, 9, 23, 13, 0, 0, 0, time.UTC)
	for name, tc := range map[string]struct {
		second func(*core.Worker)
		want   bool
	}{
		"succeeded":       {func(w *core.Worker) { w.JobResult = "succeeded" }, true},
		"failed":          {func(w *core.Worker) { w.JobResult = "failed" }, false},
		"cancelled":       {func(w *core.Worker) { w.JobResult = "canceled" }, false},
		"no result":       {func(w *core.Worker) { w.JobResult = "completed" }, false},
		"estimated start": {func(w *core.Worker) { w.StartedAtEstimated = true }, false},
	} {
		t.Run(name, func(t *testing.T) {
			st := reconcileSameTreeRuns(t, "push", "push", func(_ *store.SQLite, workers []core.Worker) { tc.second(&workers[1]) })
			findings, err := st.ListCIFindings(t.Context(), "eutelic/runnerhub", now.Add(-24*time.Hour), now)
			if err != nil {
				t.Fatal(err)
			}
			if found := slices.ContainsFunc(findings, func(f ciaudit.Finding) bool { return f.DetectorID == "equivalent-validation" }); found != tc.want {
				t.Errorf("equivalent finding = %v, want %v: %+v", found, tc.want, findings)
			}
		})
	}
}

// A pull_request run tests a merge with its base, not the head tree, so it must
// neither issue nor match a certificate, whichever run comes first.
func TestReconcileDoesNotCompareRunsWithUnverifiedCheckout(t *testing.T) {
	for _, events := range [][2]string{
		{"pull_request", "push"},
		{"push", "pull_request"},
		{"pull_request", "pull_request"},
		{"pull_request_target", "push"},
		{"push", "pull_request_review"},
	} {
		t.Run(events[0]+" then "+events[1], func(t *testing.T) {
			st := reconcileSameTreeRuns(t, events[0], events[1])
			ctx := context.Background()
			now := time.Date(2026, 9, 23, 13, 0, 0, 0, time.UTC)
			for i, id := range []string{"first-job", "second-job"} {
				worker, err := st.GetWorker(ctx, id)
				if err != nil {
					t.Fatal(err)
				}
				if events[i] == "push" {
					if worker.ValidationKey == "" {
						t.Fatalf("push job has no identity: %+v", worker)
					}
				} else if worker.ValidationKey != "" || worker.ValidationExclusionReason != validationExclusionUnverifiedCheckout ||
					worker.ValidationExclusionAnalysisVersion != ciaudit.AnalyzerVersion {
					t.Fatalf("%s job key=%q exclusion=%q", events[i], worker.ValidationKey, worker.ValidationExclusionReason)
				}
			}
			findings, err := st.ListCIFindings(ctx, "eutelic/runnerhub", now.Add(-24*time.Hour), now)
			if err != nil {
				t.Fatal(err)
			}
			for _, finding := range findings {
				if finding.DetectorID == "equivalent-validation" {
					t.Fatalf("unexpected finding: %+v", finding)
				}
			}
		})
	}
}

// The second job may have tested newer code of the named ref.
func TestReconcileDoesNotReuseMovableCheckout(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 9, 23, 13, 0, 0, 0, time.UTC)
	const checkout = "actions/checkout@d23441a48e516b6c34aea4fa41551a30e30af803\n"
	for _, tc := range []struct {
		with     string
		excluded string
		findings int
	}{
		{"ref: release", validationExclusionMovableCheckout, 0},
		{"repository: other/project", validationExclusionMovableCheckout, 0},
		{"ref: d23441a48e516b6c34aea4fa41551a30e30af803", "", 1},
	} {
		t.Run(tc.with, func(t *testing.T) {
			workflow := strings.Replace(sameTreeWorkflow, checkout, checkout+"        with:\n          "+tc.with+"\n", 1)
			st := reconcileSameTreeWorkflow(t, workflow, "push", "push")
			worker, err := st.GetWorker(ctx, "second-job")
			if err != nil || worker.ValidationExclusionReason != tc.excluded || (worker.ValidationKey == "") != (tc.excluded != "") {
				t.Fatalf("exclusion = %q, key = %q, err = %v", worker.ValidationExclusionReason, worker.ValidationKey, err)
			}
			findings, err := st.ListCIFindings(ctx, "eutelic/runnerhub", now.Add(-24*time.Hour), now)
			if err != nil {
				t.Fatal(err)
			}
			count := 0
			for _, finding := range findings {
				if finding.DetectorID == "equivalent-validation" {
					count++
				}
			}
			if count != tc.findings {
				t.Fatalf("findings = %+v, want %d equivalent-validation", findings, tc.findings)
			}
		})
	}
}

// An upgraded control plane may hold a worker identity and a certificate that
// an earlier analyzer derived from a head tree. Neither may be used.
func TestReconcileIgnoresPreUpgradeIdentityAndCertificate(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 9, 23, 13, 0, 0, 0, time.UTC)
	for _, event := range []string{"pull_request", "push"} {
		t.Run(event, func(t *testing.T) {
			source := reconcileSameTreeRuns(t, "push", "push")
			worker, err := source.GetWorker(ctx, "second-job")
			if err != nil {
				t.Fatal(err)
			}
			old := ciaudit.ValidationIdentity{AnalyzerVersion: "ci-efficiency-v3",
				DefinitionHash: worker.ValidationDefinitionHash, InputHash: worker.ValidationInputHash,
				ContextHash: worker.ValidationContextHash, Freshness: ciaudit.FreshnessContentAddressed}
			oldKey, err := old.Key()
			if err != nil {
				t.Fatal(err)
			}
			worker.ValidationAnalysisVersion, worker.ValidationKey = old.AnalyzerVersion, oldKey

			st := reconcileSameTreeRuns(t, event, event, func(st *store.SQLite, workers []core.Worker) {
				workers[1].ValidationAnalysisVersion = worker.ValidationAnalysisVersion
				workers[1].ValidationDefinitionHash = worker.ValidationDefinitionHash
				workers[1].ValidationInputHash = worker.ValidationInputHash
				workers[1].ValidationContextHash = worker.ValidationContextHash
				workers[1].ValidationFreshness = worker.ValidationFreshness
				workers[1].ValidationKey = oldKey
				workers[0].JobResult = "failure" // Only the old certificate could match.
				if err := st.UpsertCIValidationCertificate(ctx, "eutelic/runnerhub", ciaudit.ValidationCertificate{
					Key: oldKey, Result: "success", CompletedAt: now.Add(-time.Hour),
					DefinitionHash: old.DefinitionHash, InputHash: old.InputHash, ContextHash: old.ContextHash,
					Freshness: old.Freshness,
				}); err != nil {
					t.Fatal(err)
				}
			})
			findings, err := st.ListCIFindings(ctx, "eutelic/runnerhub", now.Add(-24*time.Hour), now)
			if err != nil {
				t.Fatal(err)
			}
			for _, finding := range findings {
				if finding.DetectorID == "equivalent-validation" {
					t.Fatalf("pre-upgrade certificate was used: %+v", finding)
				}
			}
			got, err := st.GetWorker(ctx, "second-job")
			if err != nil {
				t.Fatal(err)
			}
			if event == "push" {
				if got.ValidationAnalysisVersion != ciaudit.AnalyzerVersion || got.ValidationKey == oldKey {
					t.Fatalf("identity was not recomputed: %+v", got)
				}
			} else if got.ValidationExclusionReason != validationExclusionUnverifiedCheckout {
				t.Fatalf("exclusion=%q", got.ValidationExclusionReason)
			}
		})
	}
}

// A restored or edited row can hold a current identity on a pull_request job.
func TestReconcileIgnoresCurrentIdentityForUnverifiedCheckout(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 9, 23, 13, 0, 0, 0, time.UTC)
	source := reconcileSameTreeRuns(t, "push", "push")
	cached, err := source.GetWorker(ctx, "second-job")
	if err != nil {
		t.Fatal(err)
	}

	st := reconcileSameTreeRuns(t, "pull_request", "pull_request", func(st *store.SQLite, workers []core.Worker) {
		workers[1].ValidationAnalysisVersion = cached.ValidationAnalysisVersion
		workers[1].ValidationDefinitionHash = cached.ValidationDefinitionHash
		workers[1].ValidationInputHash = cached.ValidationInputHash
		workers[1].ValidationContextHash = cached.ValidationContextHash
		workers[1].ValidationFreshness = cached.ValidationFreshness
		workers[1].ValidationKey = cached.ValidationKey
		workers[1].ValidationWorkflowBlobSHA = cached.ValidationWorkflowBlobSHA
		if err := st.UpsertCIValidationCertificate(ctx, "eutelic/runnerhub", ciaudit.ValidationCertificate{
			Key: cached.ValidationKey, Result: "success", CompletedAt: now.Add(-time.Hour),
			DefinitionHash: cached.ValidationDefinitionHash, InputHash: cached.ValidationInputHash,
			ContextHash: cached.ValidationContextHash, Freshness: ciaudit.FreshnessClass(cached.ValidationFreshness),
		}); err != nil {
			t.Fatal(err)
		}
	})

	findings, err := st.ListCIFindings(ctx, "eutelic/runnerhub", now.Add(-24*time.Hour), now)
	if err != nil {
		t.Fatal(err)
	}
	for _, finding := range findings {
		if finding.DetectorID == "equivalent-validation" {
			t.Fatalf("cached identity was used: %+v", finding)
		}
	}
	got, err := st.GetWorker(ctx, "second-job")
	if err != nil {
		t.Fatal(err)
	}
	if got.ValidationExclusionReason != validationExclusionUnverifiedCheckout {
		t.Fatalf("exclusion=%q", got.ValidationExclusionReason)
	}
	if got.ValidationAnalysisVersion+got.ValidationDefinitionHash+got.ValidationInputHash+got.ValidationContextHash+
		got.ValidationFreshness+got.ValidationKey+got.ValidationWorkflowBlobSHA != "" {
		t.Fatalf("identity fields not cleared: %+v", got)
	}
}

func TestChecksOutHeadTree(t *testing.T) {
	for event, want := range map[string]bool{
		"push": true, "merge_group": true, "workflow_dispatch": true, "schedule": true,
		" Push ": true, "MERGE_GROUP": true,
		"": false, "unknown": false, "workflow_run": false, "release": false,
		"pull_request": false, "pull_request_target": false, "pull_request_review": false,
		" Pull_Request ": false,
	} {
		if got := checksOutHeadTree(event); got != want {
			t.Errorf("checksOutHeadTree(%q)=%t, want %t", event, got, want)
		}
	}
}

const sameTreeWorkflow = `name: ci
on:
  push:
  pull_request:
permissions:
  contents: read
jobs:
  test:
    runs-on: runnerhub
    steps:
      - uses: actions/checkout@d23441a48e516b6c34aea4fa41551a30e30af803
      - run: go test ./...
`

// reconcileSameTreeRuns reconciles two runs of one job over the same head tree.
func reconcileSameTreeRuns(t *testing.T, firstEvent, secondEvent string, seed ...func(*store.SQLite, []core.Worker)) *store.SQLite {
	t.Helper()
	return reconcileSameTreeWorkflow(t, sameTreeWorkflow, firstEvent, secondEvent, seed...)
}

func reconcileSameTreeWorkflow(t *testing.T, workflow, firstEvent, secondEvent string, seed ...func(*store.SQLite, []core.Worker)) *store.SQLite {
	t.Helper()
	ctx := context.Background()
	st, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })

	now := time.Date(2026, 9, 23, 13, 0, 0, 0, time.UTC)
	if err := st.UpsertHost(ctx, core.Host{
		ID: "host-1", Name: "host-1", State: core.HostOnline, Architecture: "amd64",
	}); err != nil {
		t.Fatal(err)
	}

	firstStart := now.Add(-30 * time.Minute)
	secondStart := now.Add(-10 * time.Minute)
	workers := []core.Worker{
		{
			ID: "first-job", HostID: "host-1", Repository: "eutelic/runnerhub",
			WorkflowRunID: 501, WorkflowRunAttempt: 1, JobID: "5001", JobName: "test",
			GitHubRunnerOS: "linux", Isolation: core.IsolationContainerTrusted, Image: images.DefaultRunnerImage,
			StartedAt: firstStart, CompletedAt: firstStart.Add(2 * time.Minute), JobResult: "success",
			Resources: core.Resources{CPUMillis: 1000, MemoryBytes: 1 << 30},
		},
		{
			ID: "second-job", HostID: "host-1", Repository: "eutelic/runnerhub",
			WorkflowRunID: 502, WorkflowRunAttempt: 1, JobID: "5002", JobName: "test",
			GitHubRunnerOS: "linux", Isolation: core.IsolationContainerTrusted, Image: images.DefaultRunnerImage,
			StartedAt: secondStart, CompletedAt: secondStart.Add(2 * time.Minute), JobResult: "success",
			Resources: core.Resources{CPUMillis: 1000, MemoryBytes: 1 << 30},
		},
	}
	for _, prepare := range seed {
		prepare(st, workers)
	}
	for _, worker := range workers {
		if err := st.UpsertWorker(ctx, worker); err != nil {
			t.Fatal(err)
		}
	}

	firstRun := githubrunner.WorkflowRunMetadata{
		ID: 501, Attempt: 1, Name: "ci", Path: ".github/workflows/ci.yml",
		Event: firstEvent, Status: "completed", Conclusion: "success",
		HeadBranch: "feature", HeadSHA: "commit-first", HeadTreeSHA: "same-tree",
		CreatedAt: firstStart.Add(-time.Minute), PullRequestNumbers: []int{21},
	}
	secondRun := githubrunner.WorkflowRunMetadata{
		ID: 502, Attempt: 1, Name: "ci", Path: ".github/workflows/ci.yml",
		Event: secondEvent, Status: "completed", Conclusion: "success",
		HeadBranch: "main", HeadSHA: "commit-second", HeadTreeSHA: "same-tree",
		CreatedAt: secondStart.Add(-time.Minute), PullRequestNumbers: []int{21},
	}
	gh := fakeGitHub{
		runs:     map[int64]githubrunner.WorkflowRunMetadata{501: firstRun, 502: secondRun},
		attempts: map[string]githubrunner.WorkflowRunMetadata{"501:1": firstRun, "502:1": secondRun},
		prs: map[int]githubrunner.PullRequestMetadata{
			21: {Number: 21, State: "open", HeadRef: "feature", HeadSHA: "commit-first", BaseRef: "main"},
		},
		files: map[string]githubrunner.RepositoryFile{
			"commit-first:.github/workflows/ci.yml":  {SHA: "workflow-blob", Content: []byte(workflow)},
			"commit-second:.github/workflows/ci.yml": {SHA: "workflow-blob", Content: []byte(workflow)},
		},
	}

	rec := &Reconciler{Store: st, GitHub: gh, Lookback: 24 * time.Hour, Now: func() time.Time { return now }}
	if err := rec.Once(ctx); err != nil {
		t.Fatal(err)
	}
	return st
}

func TestReconcileDoesNotReuseWhenWorkflowReadsGitHubSHA(t *testing.T) {
	ctx := context.Background()
	st, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	now := time.Date(2026, 9, 23, 14, 0, 0, 0, time.UTC)
	if err := st.UpsertHost(ctx, core.Host{
		ID: "host-1", Name: "host-1", State: core.HostOnline, Architecture: "amd64",
	}); err != nil {
		t.Fatal(err)
	}
	for _, worker := range []core.Worker{
		{
			ID: "first", HostID: "host-1", Repository: "eutelic/runnerhub",
			WorkflowRunID: 601, WorkflowRunAttempt: 1, JobID: "6001", JobName: "test",
			GitHubRunnerOS: "linux", Isolation: core.IsolationContainerTrusted, Image: images.DefaultRunnerImage,
			StartedAt: now.Add(-30 * time.Minute), CompletedAt: now.Add(-29 * time.Minute), JobResult: "success",
		},
		{
			ID: "second", HostID: "host-1", Repository: "eutelic/runnerhub",
			WorkflowRunID: 602, WorkflowRunAttempt: 1, JobID: "6002", JobName: "test",
			GitHubRunnerOS: "linux", Isolation: core.IsolationContainerTrusted, Image: images.DefaultRunnerImage,
			StartedAt: now.Add(-10 * time.Minute), CompletedAt: now.Add(-9 * time.Minute), JobResult: "success",
		},
	} {
		if err := st.UpsertWorker(ctx, worker); err != nil {
			t.Fatal(err)
		}
	}

	const workflow = `name: ci
on: [push]
jobs:
  test:
    runs-on: runnerhub
    steps:
      - uses: actions/checkout@d23441a48e516b6c34aea4fa41551a30e30af803
        with:
          ref: ${{ github.sha }}
      - run: go test ./...
`
	run := func(id int64, sha string, created time.Time) githubrunner.WorkflowRunMetadata {
		return githubrunner.WorkflowRunMetadata{
			ID: id, Attempt: 1, Name: "ci", Path: ".github/workflows/ci.yml",
			Event: "push", Status: "completed", Conclusion: "success",
			HeadBranch: "main", HeadSHA: sha, HeadTreeSHA: "same-tree", CreatedAt: created,
		}
	}
	firstRun := run(601, "commit-one", now.Add(-31*time.Minute))
	secondRun := run(602, "commit-two", now.Add(-11*time.Minute))
	gh := fakeGitHub{
		runs:     map[int64]githubrunner.WorkflowRunMetadata{601: firstRun, 602: secondRun},
		attempts: map[string]githubrunner.WorkflowRunMetadata{"601:1": firstRun, "602:1": secondRun},
		files: map[string]githubrunner.RepositoryFile{
			"commit-one:.github/workflows/ci.yml": {SHA: "workflow-blob", Content: []byte(workflow)},
			"commit-two:.github/workflows/ci.yml": {SHA: "workflow-blob", Content: []byte(workflow)},
		},
	}
	rec := &Reconciler{Store: st, GitHub: gh, Lookback: 24 * time.Hour, Now: func() time.Time { return now }}
	if err := rec.Once(ctx); err != nil {
		t.Fatal(err)
	}
	first, _ := st.GetWorker(ctx, "first")
	second, _ := st.GetWorker(ctx, "second")
	if first.ValidationKey == "" || second.ValidationKey == "" || first.ValidationKey == second.ValidationKey {
		t.Fatalf("github.sha must separate identities: first=%q second=%q", first.ValidationKey, second.ValidationKey)
	}
	findings, err := st.ListCIFindings(ctx, "eutelic/runnerhub", now.Add(-24*time.Hour), now)
	if err != nil {
		t.Fatal(err)
	}
	for _, finding := range findings {
		if finding.DetectorID == "equivalent-validation" {
			t.Fatalf("unexpected equivalent finding: %+v", finding)
		}
	}
}

func TestGitHubMetadataRetryBackoffAvoidsAPIRateLimitLoop(t *testing.T) {
	limited := errors.New("github api GET /repos/eutelic/runnerhub/actions/runs/42 returned 403: API rate limit exceeded for installation ID")
	got := []time.Duration{}
	for n := 1; n <= 7; n++ {
		got = append(got, githubMetadataRetryDelay(limited, n, time.Minute))
	}
	want := []time.Duration{5 * time.Minute, 10 * time.Minute, 20 * time.Minute,
		40 * time.Minute, time.Hour, time.Hour, time.Hour}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("rate limit retry %d = %v, want %v", i+1, got[i], want[i])
		}
	}
	forbidden := errors.New("github api GET /repos/eutelic/runnerhub/actions/runs/42 returned 403: Resource not accessible by integration")
	if d := githubMetadataRetryDelay(forbidden, 1, time.Minute); d != 30*time.Minute {
		t.Fatalf("permission-denied cooldown = %v, want 30m", d)
	}
	if d := githubMetadataRetryDelay(errors.New("database read error"), 3, time.Minute); d != time.Minute {
		t.Fatalf("non-GitHub errors should retain normal interval; got %v", d)
	}
	if retryGitHubAPIError(nil) {
		t.Fatal("nil error must not trigger a cooldown")
	}
	if d := githubMetadataRetryDelay(limited, 1, 8*time.Minute); d != 8*time.Minute {
		t.Fatalf("configured minimum interval ignored: %v", d)
	}
}

func TestFindWorkerAttemptUsesExactJobIDAcrossReruns(t *testing.T) {
	reconciler := Reconciler{GitHub: fakeGitHub{jobs: map[string][]githubrunner.WorkflowJob{
		"7:1": {{ID: 41, RunnerName: "reused-runner"}},
		"7:2": {{ID: 42, RunnerName: "reused-runner"}},
	}}}
	scope := core.GitHubScope{Owner: "eutelic", Repository: "runnerhub"}
	metadata := githubrunner.WorkflowRunMetadata{Attempt: 2}
	cache := make(map[string][]githubrunner.WorkflowJob)
	for _, tc := range []struct {
		name        string
		jobID       string
		wantAttempt int
		wantJobID   int64
	}{
		{name: "strong match after earlier runner match", jobID: "42", wantAttempt: 2, wantJobID: 42},
		{name: "known ID missing", jobID: "43"},
		{name: "runner name is ambiguous across attempts"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			worker := core.Worker{WorkflowRunID: 7, JobID: tc.jobID, RunnerName: "reused-runner"}
			attempt, job, err := reconciler.findWorkerAttempt(context.Background(), scope, worker, metadata, cache)
			var jobID int64
			if job != nil {
				jobID = job.ID
			}
			if err != nil || attempt != tc.wantAttempt || jobID != tc.wantJobID {
				t.Fatalf("attempt=%d job=%d err=%v", attempt, jobID, err)
			}
		})
	}
}

func TestReconcileReplaysLocalCompositeFromExactCommit(t *testing.T) {
	const repo = "eutelic/runnerhub"
	const workflowPath = ".github/workflows/ci.yml"
	const workflow = `on: push
jobs:
  test:
    runs-on: ubuntu-latest
    steps:
      - uses: actions/checkout@0123456789012345678901234567890123456789
      - uses: ./.github/actions/test
`
	ctx := context.Background()
	st, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	now := time.Now().UTC()
	head := strings.Repeat("a", 40)
	run := store.CIWorkflowRun{
		Repository: repo, RunID: 7, Attempt: 1, HeadSHA: head, HeadTreeSHA: "tree",
		Path: workflowPath, Event: "push", CreatedAt: now.Add(-time.Hour),
	}
	if err := st.UpsertCIWorkflowRun(ctx, run); err != nil {
		t.Fatal(err)
	}
	worker := core.Worker{
		ID: "local-composite", Repository: repo, WorkflowRunID: 7, WorkflowRunAttempt: 1,
		JobName: "test", GitHubRunnerOS: "linux", HostID: "host-1",
		Isolation: core.IsolationContainerDinD, StartedAt: now.Add(-time.Hour), CompletedAt: now.Add(-time.Minute),
	}
	if err := st.UpsertWorker(ctx, worker); err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	rec := &Reconciler{
		Store: st, EvidenceDir: root, Now: func() time.Time { return now },
		GitHub: fakeGitHub{files: map[string]githubrunner.RepositoryFile{
			head + ":" + workflowPath: {Content: []byte(workflow)},
		}},
	}
	checkExclusion := func(want string) {
		t.Helper()
		if err := rec.Once(ctx); err != nil {
			t.Fatal(err)
		}
		got, err := st.GetWorker(ctx, worker.ID)
		if err != nil || got.ValidationExclusionReason != want {
			t.Fatalf("exclusion = %q, err = %v, want %q", got.ValidationExclusionReason, err, want)
		}
	}
	checkExclusion(validationExclusionWorkflowUnclassified)

	writeSnapshot := func(commit string) {
		t.Helper()
		for name, data := range map[string]string{
			workflowPath:                      workflow,
			".github/actions/test/action.yml": "runs:\n  using: composite\n  steps:\n    - run: go test ./...\n      shell: bash\n",
		} {
			filename := filepath.Join(root, repo, "commits", commit, name)
			if err := os.MkdirAll(filepath.Dir(filename), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filename, []byte(data), 0600); err != nil {
				t.Fatal(err)
			}
		}
	}
	rec.GitHub = noCallGitHub{}
	writeSnapshot(strings.Repeat("b", 40))
	checkExclusion(validationExclusionWorkflowUnclassified)
	writeSnapshot(head)
	checkExclusion(validationExclusionUnsupportedIsolation)
}

func TestReconcileReusesStoredRunForRerunOfOlderRun(t *testing.T) {
	const repo = "eutelic/runnerhub"
	ctx := context.Background()
	st, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	now := time.Now().UTC()
	// Created before the reconciler lookback; attempt 2 ran within it.
	run := store.CIWorkflowRun{Repository: repo, RunID: 88, Attempt: 2, HeadSHA: strings.Repeat("a", 40), HeadTreeSHA: "tree",
		Path: ".github/workflows/ci.yml", Event: "push", CreatedAt: now.Add(-72 * time.Hour),
		OptimizerCoverage: map[string]core.CIOptimizerCoverage{"rerun-worker": core.CIOptimizerGo}}
	if err := st.UpsertCIWorkflowRun(ctx, run); err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertWorker(ctx, core.Worker{ID: "rerun-worker", Repository: repo, WorkflowRunID: 88, WorkflowRunAttempt: 2,
		JobName: "test", JobResult: "success", StartedAt: now.Add(-2 * time.Hour), CompletedAt: now.Add(-time.Hour)}); err != nil {
		t.Fatal(err)
	}
	// GitHub returns valid metadata, so a refetch would overwrite the row.
	meta := githubrunner.WorkflowRunMetadata{ID: 88, Attempt: 2, HeadSHA: run.HeadSHA, HeadTreeSHA: "tree",
		Path: run.Path, Event: "push", CreatedAt: run.CreatedAt}
	rec := &Reconciler{Store: st, Lookback: 24 * time.Hour, Now: func() time.Time { return now },
		GitHub: fakeGitHub{runs: map[int64]githubrunner.WorkflowRunMetadata{88: meta},
			attempts: map[string]githubrunner.WorkflowRunMetadata{"88:2": meta}}}
	_ = rec.Once(ctx) // Workflow source is unavailable; only run metadata reuse matters here.
	stored, err := st.ListCIWorkflowRuns(ctx, repo, now.Add(-96*time.Hour), now)
	if err != nil || len(stored) != 1 || stored[0].OptimizerCoverage["rerun-worker"] != core.CIOptimizerGo || stored[0].HeadTreeSHA != "tree" {
		t.Fatalf("stored run was refetched or reset: %+v, %v", stored, err)
	}
}

func TestBrokerAttemptSeparatesRESTIdentity(t *testing.T) {
	const broker = "b387886f-cb09-491b-b4ff-cf4442a90482"
	scope := core.GitHubScope{Kind: core.ScopeRepository, Owner: "acme", Repository: "app"}
	for _, tc := range []struct {
		name, firstRunner, secondJob string
		want                         bool
	}{
		{"unique", "old", "smoke", true}, {"ambiguous across reruns", "runner", "smoke", false}, {"different job", "old", "another", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := Reconciler{GitHub: fakeGitHub{jobs: map[string][]githubrunner.WorkflowJob{
				"7:1": {{ID: 41, RunnerName: tc.firstRunner, Name: "other"}},
				"7:2": {{ID: 42, RunnerName: "runner", Name: tc.secondJob}},
			}}}
			w := core.Worker{JobID: broker, JobName: "smoke", RunnerName: "runner", WorkflowRunID: 7}
			attempt, job, err := r.findWorkerAttempt(t.Context(), scope, w, githubrunner.WorkflowRunMetadata{Attempt: 2}, map[string][]githubrunner.WorkflowJob{})
			if err != nil {
				t.Fatal(err)
			}
			if !tc.want {
				if attempt != 0 || job != nil {
					t.Fatal("attributed an ambiguous assignment")
				}
				return
			}
			if attempt != 2 || job == nil || !applyWorkerAttempt(&w, attempt, job) || w.GitHubJobID != "42" || w.JobID != broker || w.RESTJobID() != "42" {
				t.Fatalf("incorrect assignment: %+v", w)
			}
			if applyWorkerAttempt(&w, attempt, job) {
				t.Fatal("replay changed assignment")
			}
		})
	}
}

func TestBrokerAttemptRejectsConflictingPinnedRESTJob(t *testing.T) {
	worker := core.Worker{WorkflowRunID: 7, JobID: "b387886f-cb09-491b-b4ff-cf4442a90482", GitHubJobID: "42", JobName: "smoke", RunnerName: "runner"}
	for _, job := range []githubrunner.WorkflowJob{{ID: 42, Name: "smoke", RunnerName: "different"}, {ID: 42, Name: "other", RunnerName: "runner"}} {
		r := Reconciler{GitHub: fakeGitHub{jobs: map[string][]githubrunner.WorkflowJob{"7:1": {job}}}}
		attempt, matched, err := r.findWorkerAttempt(t.Context(), core.GitHubScope{Owner: "acme", Repository: "app"}, worker, githubrunner.WorkflowRunMetadata{Attempt: 1}, map[string][]githubrunner.WorkflowJob{})
		if err != nil || attempt != 0 || matched != nil {
			t.Fatalf("conflicting job attributed: attempt=%d match=%+v err=%v", attempt, matched, err)
		}
	}
}

func TestCachedWorkerIdentityRequiresImplicitConditionAnalysis(t *testing.T) {
	for _, tc := range []struct {
		version string
		want    bool
	}{
		{"ci-efficiency-v1", false}, // Could omit context referenced by an unwrapped if condition.
		{"ci-efficiency-v3", false}, // Used the head tree for pull_request runs.
		{"ci-efficiency-v4", false}, // Accepted checkouts of a ref that can move.
		{ciaudit.AnalyzerVersion, true},
	} {
		id := ciaudit.ValidationIdentity{AnalyzerVersion: tc.version, DefinitionHash: "definition",
			InputHash: "input", ContextHash: "context", Freshness: ciaudit.FreshnessContentAddressed}
		key, err := id.Key()
		if err != nil {
			t.Fatal(err)
		}
		_, ok := cachedWorkerIdentity(core.Worker{
			ValidationAnalysisVersion: tc.version, ValidationDefinitionHash: id.DefinitionHash,
			ValidationInputHash: id.InputHash, ValidationContextHash: id.ContextHash,
			ValidationFreshness: string(id.Freshness), ValidationKey: key,
		})
		if ok != tc.want {
			t.Errorf("cached identity version %s accepted=%t, want %t", tc.version, ok, tc.want)
		}
	}
}

func TestReconcileKeepsPerWorkerMetadataExclusionSeparateFromRunClassification(t *testing.T) {
	const repo = "eutelic/runnerhub"
	ctx := context.Background()
	st, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	now := time.Date(2026, 9, 24, 19, 0, 0, 0, time.UTC)
	if err := st.UpsertHost(ctx, core.Host{
		ID: "host-1", Name: "host-1", State: core.HostOnline, Architecture: "amd64",
	}); err != nil {
		t.Fatal(err)
	}

	mergedAt := now.Add(-15 * time.Minute)
	workers := []core.Worker{
		{
			ID: "job-complete", HostID: "host-1", Repository: repo,
			WorkflowRunID: 800, WorkflowRunAttempt: 1, JobID: "8001", JobName: "test",
			GitHubRunnerOS: "linux", Isolation: core.IsolationContainerTrusted, Image: images.DefaultRunnerImage,
			StartedAt: now.Add(-12 * time.Minute), CompletedAt: now.Add(-10 * time.Minute), JobResult: "success",
			Resources: core.Resources{CPUMillis: 1000, MemoryBytes: 1 << 30},
		},
		{
			// Completes last in the run and lacks per-worker metadata, including a
			// pre-existing per-worker exclusion.
			ID: "job-missing-metadata", Repository: repo,
			WorkflowRunID: 800, WorkflowRunAttempt: 1, JobID: "8002",
			StartedAt: now.Add(-11 * time.Minute), CompletedAt: now.Add(-5 * time.Minute), JobResult: "success",
			ValidationExclusionAnalysisVersion: ciaudit.AnalyzerVersion,
			ValidationExclusionReason:          validationExclusionMissingMetadata,
			Resources:                          core.Resources{CPUMillis: 1000, MemoryBytes: 1 << 30},
		},
	}
	for _, worker := range workers {
		if err := st.UpsertWorker(ctx, worker); err != nil {
			t.Fatal(err)
		}
	}

	const workflow = `name: ci
on: [pull_request]
jobs:
  test:
    runs-on: runnerhub
    steps:
      - uses: actions/checkout@d23441a48e516b6c34aea4fa41551a30e30af803
      - run: go test ./...
`
	runMeta := githubrunner.WorkflowRunMetadata{
		ID: 800, Attempt: 1, Name: "ci", Path: ".github/workflows/ci.yml",
		Event: "pull_request", Status: "completed", Conclusion: "success",
		HeadBranch: "feature", HeadSHA: strings.Repeat("a", 40), HeadTreeSHA: "tree-a",
		CreatedAt: now.Add(-20 * time.Minute), PullRequestNumbers: []int{42},
	}
	gh := fakeGitHub{
		runs:     map[int64]githubrunner.WorkflowRunMetadata{800: runMeta},
		attempts: map[string]githubrunner.WorkflowRunMetadata{"800:1": runMeta},
		prs: map[int]githubrunner.PullRequestMetadata{
			42: {Number: 42, State: "closed", MergedAt: mergedAt, HeadRef: "feature", HeadSHA: runMeta.HeadSHA, BaseRef: "main"},
		},
		files: map[string]githubrunner.RepositoryFile{
			runMeta.HeadSHA + ":.github/workflows/ci.yml": {SHA: "blob-a", Content: []byte(workflow)},
		},
	}

	rec := &Reconciler{Store: st, GitHub: gh, Lookback: 24 * time.Hour, Now: func() time.Time { return now }}
	if err := rec.Once(ctx); err != nil {
		t.Fatal(err)
	}

	checkState := func(pass string) {
		t.Helper()
		runs, err := st.ListCIWorkflowRuns(ctx, repo, now.Add(-24*time.Hour), now)
		if err != nil || len(runs) != 1 {
			t.Fatalf("%s: runs=%+v err=%v", pass, runs, err)
		}
		if runs[0].Classification == nil || runs[0].Classification.Purpose != workflowparser.PurposeValidation || !runs[0].Classification.OrdinaryValidation {
			t.Fatalf("%s: expected run classification validation, got %+v", pass, runs[0].Classification)
		}
		complete, err := st.GetWorker(ctx, "job-complete")
		if err != nil {
			t.Fatal(err)
		}
		// A pull_request run gets no identity, but must keep its own reason.
		if complete.ValidationKey != "" || complete.ValidationExclusionReason != validationExclusionUnverifiedCheckout {
			t.Fatalf("%s: complete worker poisoned: %+v", pass, complete)
		}
		excluded, err := st.GetWorker(ctx, "job-missing-metadata")
		if err != nil {
			t.Fatal(err)
		}
		if excluded.ValidationExclusionReason != validationExclusionMissingMetadata || excluded.ValidationKey != "" {
			t.Fatalf("%s: excluded worker=%+v", pass, excluded)
		}
		findings, err := st.ListCIFindings(ctx, repo, now.Add(-24*time.Hour), now)
		if err != nil {
			t.Fatal(err)
		}
		if len(findings) != 2 {
			t.Fatalf("%s: expected 2 post-merge findings, got %+v", pass, findings)
		}
	}

	checkState("initial pass")

	// Cached pass must rely on stored run classification without letting the
	// excluded worker poison the run or call GitHub.
	rec.GitHub = noCallGitHub{}
	if err := rec.Once(ctx); err != nil {
		t.Fatalf("cached pass unexpectedly failed: %v", err)
	}
	checkState("cached pass")
}

func TestMatchedJobReplacesEstimatedStart(t *testing.T) {
	end := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	job := githubrunner.WorkflowJob{ID: 42, Name: "smoke", RunnerName: "runner", StartedAt: end.Add(-time.Minute), CompletedAt: end}
	for _, estimated := range []bool{true, false} {
		w := core.Worker{JobID: "42", JobName: "smoke", JobResult: "success", RunnerName: "runner", WorkflowRunID: 7, WorkflowRunAttempt: 1,
			CreatedAt: end.Add(-5 * time.Minute), StartedAt: end.Add(-3 * time.Minute), StartedAtEstimated: estimated, CompletedAt: end}
		want := w.StartedAt
		if estimated {
			want = job.StartedAt
		}
		if changed := applyWorkerAttempt(&w, 1, &job); changed != estimated || !w.StartedAt.Equal(want) || w.StartedAtEstimated {
			t.Errorf("estimated=%v: changed=%v start %v, want %v", estimated, changed, w.StartedAt, want)
		}
	}
}
