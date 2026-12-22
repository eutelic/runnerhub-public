//go:build !localtest

package cireconcile

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/githubrunner"
	"github.com/eutelic/runnerhub/internal/store"
)

// seedPermissionQuarantines creates one worker and one long permission
// quarantine per run, as left behind by an installation without Actions: read.
func seedPermissionQuarantines(t *testing.T, st *store.SQLite, now time.Time, repository string, runIDs []int64) map[int64]githubrunner.WorkflowRunMetadata {
	t.Helper()
	ctx := context.Background()
	runs := map[int64]githubrunner.WorkflowRunMetadata{}
	for i, runID := range runIDs {
		started := now.Add(-time.Duration(len(runIDs)-i) * time.Hour)
		if err := st.UpsertWorker(ctx, core.Worker{
			ID: fmt.Sprintf("worker-%d", runID), Repository: repository, WorkflowRunID: runID, WorkflowRunAttempt: 1,
			StartedAt: started, CompletedAt: started.Add(time.Minute),
		}); err != nil {
			t.Fatal(err)
		}
		if err := st.UpsertCIWorkflowRunQuarantine(ctx, store.CIWorkflowRunQuarantine{
			Repository: repository, RunID: runID, FailureCount: 4, Reason: permissionDeniedReason,
			LastFailureAt: now.Add(-time.Hour), RetryAfter: now.Add(4 * 24 * time.Hour),
		}); err != nil {
			t.Fatal(err)
		}
		runs[runID] = githubrunner.WorkflowRunMetadata{
			ID: runID, Attempt: 1, Name: "build", Path: ".github/workflows/build.yml",
			Event: "push", Status: "completed", Conclusion: "success", HeadBranch: "main",
			HeadSHA: fmt.Sprintf("sha-%d", runID), HeadTreeSHA: fmt.Sprintf("tree-%d", runID), CreatedAt: started.Add(-time.Minute),
		}
	}
	return runs
}

func quarantineDue(t *testing.T, st *store.SQLite, repository string, runID int64, now time.Time) (due, exists bool) {
	t.Helper()
	record, err := st.GetCIWorkflowRunQuarantine(context.Background(), repository, runID)
	if errors.Is(err, store.ErrNotFound) {
		return false, false
	}
	if err != nil {
		t.Fatal(err)
	}
	return !now.Before(record.RetryAfter), true
}

// After a permission grant, one canary proves access and the rest of the
// repository's quarantines drain newest first within the per-pass budget,
// instead of waiting days for their backoff.
func TestPermissionQuarantinesDrainOnceAccessIsRestored(t *testing.T) {
	ctx := context.Background()
	st, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	now := time.Date(2026, 12, 6, 18, 0, 0, 0, time.UTC)
	const repository = "eutelic/runnerhub"
	runIDs := []int64{101, 102, 103, 104, 105, 106, 107, 108}
	gh := &quarantineTestGitHub{
		fakeGitHub: fakeGitHub{runs: seedPermissionQuarantines(t, st, now, repository, runIDs)},
		runErrors:  map[int64]error{},
		runCalls:   map[int64]int{},
	}
	status := NewStatus(30 * 24 * time.Hour)
	rec := &Reconciler{Store: st, GitHub: gh, Lookback: 30 * 24 * time.Hour, Now: func() time.Time { return now }, Status: status}
	pass := func() {
		t.Helper()
		if err := rec.Once(ctx); err != nil {
			t.Fatal(err)
		}
		now = now.Add(time.Minute)
	}

	// Pass 1: nothing is readable yet, so only the newest run is released as
	// a canary and no GitHub request is made in this pass.
	pass()
	if len(gh.runCalls) != 0 {
		t.Fatalf("pass 1 fetched runs: %v", gh.runCalls)
	}
	if due, _ := quarantineDue(t, st, repository, 108, now); !due {
		t.Fatal("newest run was not released as a canary")
	}
	if due, _ := quarantineDue(t, st, repository, 107, now); due {
		t.Fatal("more than one run released before access was proven")
	}
	if got := status.Snapshot().BlockedRunsFor(repository)[permissionDeniedReason]; got != len(runIDs) {
		t.Fatalf("blocked runs=%d want %d", got, len(runIDs))
	}

	// Pass 2: the canary is read successfully, which releases the next
	// PermissionRecoveryRunsPerPass runs, newest first.
	pass()
	if gh.runCalls[108] != 1 {
		t.Fatalf("canary calls=%d", gh.runCalls[108])
	}
	if _, exists := quarantineDue(t, st, repository, 108, now); exists {
		t.Fatal("successful canary kept its quarantine")
	}
	for _, runID := range []int64{107, 106, 105, 104, 103} {
		if due, _ := quarantineDue(t, st, repository, runID, now); !due {
			t.Fatalf("run %d not released after access was proven", runID)
		}
	}
	for _, runID := range []int64{102, 101} {
		if due, _ := quarantineDue(t, st, repository, runID, now); due {
			t.Fatalf("run %d released beyond the per-pass budget", runID)
		}
	}

	// Passes 3 and 4 drain the remainder; every run is read exactly once.
	pass()
	pass()
	for _, runID := range runIDs {
		if gh.runCalls[runID] != 1 {
			t.Fatalf("run %d calls=%d want 1 (all calls %v)", runID, gh.runCalls[runID], gh.runCalls)
		}
		if _, exists := quarantineDue(t, st, repository, runID, now); exists {
			t.Fatalf("run %d still quarantined", runID)
		}
	}
	if got := status.Snapshot().BlockedRunsFor(repository); got != nil {
		t.Fatalf("blocked runs after recovery=%v", got)
	}
	runs, err := st.ListCIWorkflowRuns(ctx, repository, now.Add(-30*24*time.Hour), now)
	if err != nil {
		t.Fatal(err)
	}
	if len(runs) != len(runIDs) {
		t.Fatalf("persisted runs=%d want %d", len(runs), len(runIDs))
	}
}

// While access is still missing, recovery costs one canary request per
// probe interval and the canary keeps backing off.
func TestPermissionQuarantineCanaryWhileStillDenied(t *testing.T) {
	ctx := context.Background()
	st, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	now := time.Date(2026, 12, 6, 18, 0, 0, 0, time.UTC)
	const repository = "eutelic/runnerhub"
	runIDs := []int64{201, 202, 203}
	denied := map[int64]error{}
	for _, runID := range runIDs {
		denied[runID] = fmt.Errorf("github api GET /repos/%s/actions/runs/%d returned 403: Resource not accessible by integration", repository, runID)
	}
	gh := &quarantineTestGitHub{
		fakeGitHub: fakeGitHub{runs: seedPermissionQuarantines(t, st, now, repository, runIDs)},
		runErrors:  denied,
		runCalls:   map[int64]int{},
	}
	rec := &Reconciler{Store: st, GitHub: gh, Lookback: 30 * 24 * time.Hour, Now: func() time.Time { return now }}
	start := now
	for i := 0; i < 5; i++ {
		if err := rec.Once(ctx); err != nil {
			t.Fatal(err)
		}
		now = now.Add(time.Minute)
	}
	if gh.runCalls[203] != 1 || gh.runCalls[202] != 0 || gh.runCalls[201] != 0 {
		t.Fatalf("calls within one probe interval=%v, want a single canary on the newest run", gh.runCalls)
	}
	record, err := st.GetCIWorkflowRunQuarantine(ctx, repository, 203)
	if err != nil {
		t.Fatal(err)
	}
	if record.FailureCount != 5 || !record.RetryAfter.After(now.Add(24*time.Hour)) {
		t.Fatalf("denied canary must keep backing off: %+v", record)
	}

	// After the probe interval a second canary is released and read.
	now = start.Add(PermissionProbeInterval)
	for i := 0; i < 2; i++ {
		if err := rec.Once(ctx); err != nil {
			t.Fatal(err)
		}
		now = now.Add(time.Minute)
	}
	if total := gh.runCalls[201] + gh.runCalls[202] + gh.runCalls[203]; total != 2 {
		t.Fatalf("calls after second probe=%v, want 2 in total", gh.runCalls)
	}
}

// Canaries share the per-pass budget, so many blocked repositories cannot
// trigger a burst of reads in the next pass.
func TestPermissionCanariesShareThePerPassBudget(t *testing.T) {
	ctx := context.Background()
	st, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	now := time.Date(2026, 12, 6, 18, 0, 0, 0, time.UTC)
	runs := map[int64]githubrunner.WorkflowRunMetadata{}
	var repositories []string
	for i := 0; i < 8; i++ {
		repository := fmt.Sprintf("eutelic/repo-%d", i)
		repositories = append(repositories, repository)
		for id, run := range seedPermissionQuarantines(t, st, now, repository, []int64{int64(300 + i)}) {
			runs[id] = run
		}
	}
	gh := &quarantineTestGitHub{fakeGitHub: fakeGitHub{runs: runs}, runErrors: map[int64]error{}, runCalls: map[int64]int{}}
	rec := &Reconciler{Store: st, GitHub: gh, Lookback: 30 * 24 * time.Hour, Now: func() time.Time { return now }}
	if err := rec.Once(ctx); err != nil {
		t.Fatal(err)
	}
	released := 0
	for i, repository := range repositories {
		due, _ := quarantineDue(t, st, repository, int64(300+i), now)
		if due {
			released++
		}
		// Equal last-release times fall back to name order.
		if want := i < PermissionRecoveryRunsPerPass; due != want {
			t.Fatalf("%s released=%v want %v", repository, due, want)
		}
	}
	if released != PermissionRecoveryRunsPerPass {
		t.Fatalf("canaries released=%d want %d", released, PermissionRecoveryRunsPerPass)
	}

	// The next pass reads those canaries; the waiting repositories get their
	// turn in the same pass because they were released least recently.
	now = now.Add(time.Minute)
	if err := rec.Once(ctx); err != nil {
		t.Fatal(err)
	}
	if len(gh.runCalls) != PermissionRecoveryRunsPerPass {
		t.Fatalf("reads after first canary batch=%v", gh.runCalls)
	}
	for i := PermissionRecoveryRunsPerPass; i < len(repositories); i++ {
		if due, _ := quarantineDue(t, st, repositories[i], int64(300+i), now); !due {
			t.Fatalf("%s starved behind repositories that were already served", repositories[i])
		}
	}
}

type attemptDeniedGitHub struct {
	*quarantineTestGitHub
	attemptErr error
}

func (f attemptDeniedGitHub) GetWorkflowRunAttempt(context.Context, core.GitHubScope, int64, int) (githubrunner.WorkflowRunMetadata, error) {
	return githubrunner.WorkflowRunMetadata{}, f.attemptErr
}

// A readable latest run must not reset the backoff of a run whose attempt
// metadata is still denied.
func TestReleasedRunKeepsFailureCountWhenAttemptReadIsDenied(t *testing.T) {
	ctx := context.Background()
	st, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	now := time.Date(2026, 12, 6, 18, 0, 0, 0, time.UTC)
	const repository = "eutelic/runnerhub"
	runs := seedPermissionQuarantines(t, st, now, repository, []int64{401})
	latest := runs[401]
	latest.Attempt = 2 // the worker ran attempt 1, so its attempt is read separately
	runs[401] = latest
	base := &quarantineTestGitHub{fakeGitHub: fakeGitHub{runs: runs}, runErrors: map[int64]error{}, runCalls: map[int64]int{}}
	gh := attemptDeniedGitHub{quarantineTestGitHub: base,
		attemptErr: errors.New("github api GET /repos/eutelic/runnerhub/actions/runs/401/attempts/1 returned 403: Resource not accessible by integration")}
	rec := &Reconciler{Store: st, GitHub: gh, Lookback: 30 * 24 * time.Hour, Now: func() time.Time { return now }}
	if err := rec.Once(ctx); err != nil { // canary release
		t.Fatal(err)
	}
	now = now.Add(time.Minute)
	if err := rec.Once(ctx); err != nil {
		t.Fatal(err)
	}
	if base.runCalls[401] != 1 {
		t.Fatalf("latest run reads=%d", base.runCalls[401])
	}
	record, err := st.GetCIWorkflowRunQuarantine(ctx, repository, 401)
	if err != nil {
		t.Fatalf("denied attempt lost its quarantine: %v", err)
	}
	if record.FailureCount != 5 {
		t.Fatalf("failure count=%d want 5 (seeded 4 plus this denial)", record.FailureCount)
	}
}

// A rate limit stops further metadata reads and releases for the pass.
func TestRateLimitStopsMetadataReadsAndReleases(t *testing.T) {
	ctx := context.Background()
	st, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	now := time.Date(2026, 12, 6, 18, 0, 0, 0, time.UTC)
	runs := seedPermissionQuarantines(t, st, now, "eutelic/blocked", []int64{501})
	limited := map[int64]error{}
	for _, runID := range []int64{601, 602, 603} {
		started := now.Add(-time.Duration(runID-600) * time.Minute)
		if err := st.UpsertWorker(ctx, core.Worker{
			ID: fmt.Sprintf("fresh-%d", runID), Repository: "eutelic/runnerhub", WorkflowRunID: runID, WorkflowRunAttempt: 1,
			StartedAt: started.Add(-time.Minute), CompletedAt: started,
		}); err != nil {
			t.Fatal(err)
		}
		limited[runID] = fmt.Errorf("github api GET /repos/eutelic/runnerhub/actions/runs/%d returned 403: API rate limit exceeded", runID)
	}
	gh := &quarantineTestGitHub{fakeGitHub: fakeGitHub{runs: runs}, runErrors: limited, runCalls: map[int64]int{}}
	rec := &Reconciler{Store: st, GitHub: gh, Lookback: 30 * 24 * time.Hour, Now: func() time.Time { return now }}
	if err := rec.Once(ctx); err == nil {
		t.Fatal("expected the rate-limited pass to report an error")
	}
	if total := gh.runCalls[601] + gh.runCalls[602] + gh.runCalls[603]; total != 1 {
		t.Fatalf("reads after a rate limit=%v, want 1", gh.runCalls)
	}
	if due, _ := quarantineDue(t, st, "eutelic/blocked", 501, now); due {
		t.Fatal("a rate-limited pass released a permission quarantine")
	}
	if _, err := st.GetCIWorkflowRunQuarantine(ctx, "eutelic/runnerhub", 601); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("rate limit must not quarantine a run: %v", err)
	}
}

type countingGitHub struct {
	fakeGitHub
	limitedOwner string
	calls        map[string]int
}

func (f *countingGitHub) count(scope core.GitHubScope, method string) error {
	f.calls[scope.Owner+":"+method]++
	if scope.Owner == f.limitedOwner {
		return errors.New("github api returned 429: API rate limit exceeded")
	}
	return nil
}

func (f *countingGitHub) GetPullRequest(ctx context.Context, scope core.GitHubScope, number int) (githubrunner.PullRequestMetadata, error) {
	if err := f.count(scope, "pr"); err != nil {
		return githubrunner.PullRequestMetadata{}, err
	}
	return f.fakeGitHub.GetPullRequest(ctx, scope, number)
}

func (f *countingGitHub) GetRepositoryFile(ctx context.Context, scope core.GitHubScope, path, ref string) (githubrunner.RepositoryFile, error) {
	if err := f.count(scope, "file"); err != nil {
		return githubrunner.RepositoryFile{}, err
	}
	return f.fakeGitHub.GetRepositoryFile(ctx, scope, path, ref)
}

// After a rate limit, every later read for that account fails fast, while
// other accounts (other installations) keep working.
func TestRateLimitGateDefersOnlyTheLimitedAccount(t *testing.T) {
	ctx := context.Background()
	inner := &countingGitHub{limitedOwner: "acme", calls: map[string]int{}}
	gate := newRateLimitGate(inner)
	acme := core.GitHubScope{Kind: core.ScopeRepository, Owner: "acme", Repository: "one"}
	other := core.GitHubScope{Kind: core.ScopeRepository, Owner: "other", Repository: "two"}

	if _, err := gate.GetPullRequest(ctx, acme, 1); err == nil || errors.Is(err, errGitHubDeferred) {
		t.Fatalf("first limited call must reach GitHub and return its error: %v", err)
	}
	if _, err := gate.GetRepositoryFile(ctx, acme, ".github/workflows/ci.yml", "sha"); !errors.Is(err, errGitHubDeferred) {
		t.Fatalf("later read for the limited account=%v, want deferred", err)
	}
	if inner.calls["acme:file"] != 0 {
		t.Fatalf("deferred read reached GitHub: %v", inner.calls)
	}
	if !gate.limitedRepository("ACME/one") || gate.limitedRepository("other/two") {
		t.Fatal("limited account tracking is wrong")
	}
	_, _ = gate.GetRepositoryFile(ctx, other, ".github/workflows/ci.yml", "sha")
	if inner.calls["other:file"] != 1 {
		t.Fatalf("unrelated account was deferred: %v", inner.calls)
	}
	if permanentWorkflowRunMetadataFailure(errGitHubDeferred) != "" || githubRateLimited(errGitHubDeferred) {
		t.Fatal("a deferred read must stay retryable and must not count as a new rate limit")
	}

	joined := errors.Join(errors.New("real"), fmt.Errorf("wrapped: %w", errGitHubDeferred), errors.Join(errGitHubDeferred))
	rest, deferred := dropDeferred(joined)
	if deferred != 2 || rest == nil || rest.Error() != "real" {
		t.Fatalf("dropDeferred=%v,%d", rest, deferred)
	}
}

// One release slot is kept for a waiting canary even while a readable
// repository still has a backlog.
func TestReadableBacklogLeavesASlotForCanaries(t *testing.T) {
	ctx := context.Background()
	st, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	now := time.Date(2026, 12, 6, 18, 0, 0, 0, time.UTC)
	runs := seedPermissionQuarantines(t, st, now, "eutelic/busy", []int64{901, 902, 903, 904, 905, 906, 907, 908})
	for id, run := range seedPermissionQuarantines(t, st, now, "eutelic/waiting", []int64{950}) {
		runs[id] = run
	}
	// A fresh, unquarantined run proves eutelic/busy is readable this pass.
	if err := st.UpsertWorker(ctx, core.Worker{
		ID: "fresh", Repository: "eutelic/busy", WorkflowRunID: 999, WorkflowRunAttempt: 1,
		StartedAt: now.Add(-2 * time.Minute), CompletedAt: now.Add(-time.Minute),
	}); err != nil {
		t.Fatal(err)
	}
	fresh := runs[908]
	fresh.ID, fresh.HeadSHA, fresh.HeadTreeSHA = 999, "sha-999", "tree-999"
	runs[999] = fresh
	gh := &quarantineTestGitHub{fakeGitHub: fakeGitHub{runs: runs}, runErrors: map[int64]error{}, runCalls: map[int64]int{}}
	rec := &Reconciler{Store: st, GitHub: gh, Lookback: 30 * 24 * time.Hour, Now: func() time.Time { return now }}
	if err := rec.Once(ctx); err != nil {
		t.Fatal(err)
	}
	busy := 0
	for _, runID := range []int64{901, 902, 903, 904, 905, 906, 907, 908} {
		if due, _ := quarantineDue(t, st, "eutelic/busy", runID, now); due {
			busy++
		}
	}
	if busy != PermissionRecoveryRunsPerPass-1 {
		t.Fatalf("readable repository released %d, want %d", busy, PermissionRecoveryRunsPerPass-1)
	}
	if due, _ := quarantineDue(t, st, "eutelic/waiting", 950, now); !due {
		t.Fatal("waiting repository did not get its reserved canary slot")
	}
}

// The quarantine outcome is decided per run: a worker that resolves first
// must not clear the record before a sibling attempt is denied again.
func TestQuarantineClearedPerRunNotPerWorker(t *testing.T) {
	ctx := context.Background()
	st, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	now := time.Date(2026, 12, 6, 18, 0, 0, 0, time.UTC)
	const repository = "eutelic/runnerhub"
	runs := seedPermissionQuarantines(t, st, now, repository, []int64{701})
	latest := runs[701]
	latest.Attempt = 2
	runs[701] = latest
	// Make the seeded quarantine due now.
	if err := st.UpsertCIWorkflowRunQuarantine(ctx, store.CIWorkflowRunQuarantine{
		Repository: repository, RunID: 701, FailureCount: 4, Reason: permissionDeniedReason,
		LastFailureAt: now.Add(-2 * time.Hour), RetryAfter: now.Add(-time.Hour),
	}); err != nil {
		t.Fatal(err)
	}
	// Candidates are processed in completion order. attempt-2 completes before
	// the seeded worker-701 (attempt 1), so the readable worker resolves
	// fully before its sibling's attempt read is denied.
	if err := st.UpsertWorker(ctx, core.Worker{
		ID: "attempt-2", Repository: repository, WorkflowRunID: 701, WorkflowRunAttempt: 2,
		StartedAt: now.Add(-3 * time.Hour), CompletedAt: now.Add(-3*time.Hour + time.Minute),
	}); err != nil {
		t.Fatal(err)
	}
	base := &quarantineTestGitHub{fakeGitHub: fakeGitHub{runs: runs}, runErrors: map[int64]error{}, runCalls: map[int64]int{}}
	gh := attemptDeniedGitHub{quarantineTestGitHub: base,
		attemptErr: errors.New("github api GET /repos/eutelic/runnerhub/actions/runs/701/attempts/1 returned 403: Resource not accessible by integration")}
	status := NewStatus(30 * 24 * time.Hour)
	rec := &Reconciler{Store: st, GitHub: gh, Lookback: 30 * 24 * time.Hour, Now: func() time.Time { return now }, Status: status}
	if err := rec.Once(ctx); err != nil {
		t.Fatal(err)
	}
	record, err := st.GetCIWorkflowRunQuarantine(ctx, repository, 701)
	if err != nil {
		t.Fatalf("denied sibling attempt lost the quarantine: %v", err)
	}
	if record.FailureCount != 5 {
		t.Fatalf("failure count=%d want 5", record.FailureCount)
	}
	// Only the denied attempt's worker was skipped; attempt 2 was analyzed
	// before the run was quarantined again.
	blocked := status.Snapshot().BlockedWorkersFor(repository)
	if _, ok := blocked["worker-701"]; !ok || len(blocked) != 1 {
		t.Fatalf("blocked workers=%v, want only worker-701", blocked)
	}
}

// A run that reads successfully but whose legacy worker cannot be matched to
// an attempt still clears its quarantine.
func TestInconclusiveAttemptMatchStillClearsRecoveredQuarantine(t *testing.T) {
	ctx := context.Background()
	st, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	now := time.Date(2026, 12, 6, 18, 0, 0, 0, time.UTC)
	const repository = "eutelic/runnerhub"
	runs := seedPermissionQuarantines(t, st, now, repository, []int64{801})
	latest := runs[801]
	latest.Attempt = 2
	runs[801] = latest
	if err := st.UpsertCIWorkflowRunQuarantine(ctx, store.CIWorkflowRunQuarantine{
		Repository: repository, RunID: 801, FailureCount: 3, Reason: permissionDeniedReason,
		LastFailureAt: now.Add(-2 * time.Hour), RetryAfter: now.Add(-time.Hour),
	}); err != nil {
		t.Fatal(err)
	}
	// A legacy worker without an attempt or runner name cannot be matched.
	if err := st.UpsertWorker(ctx, core.Worker{
		ID: "worker-801", Repository: repository, WorkflowRunID: 801,
		StartedAt: now.Add(-2 * time.Hour), CompletedAt: now.Add(-2*time.Hour + time.Minute),
	}); err != nil {
		t.Fatal(err)
	}
	gh := &quarantineTestGitHub{fakeGitHub: fakeGitHub{runs: runs}, runErrors: map[int64]error{}, runCalls: map[int64]int{}}
	rec := &Reconciler{Store: st, GitHub: gh, Lookback: 30 * 24 * time.Hour, Now: func() time.Time { return now }}
	if err := rec.Once(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := st.GetCIWorkflowRunQuarantine(ctx, repository, 801); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("recovered run kept a stale quarantine: %v", err)
	}
}

// Blocked runs are counted once per run even when several workers were
// skipped, and the snapshot is a copy that later passes cannot mutate.
func TestStatusCountsDistinctBlockedRuns(t *testing.T) {
	status := NewStatus(time.Hour)
	blocked := map[string]map[string]BlockedWorker{"eutelic/runnerhub": {
		"a": {RunID: 1, Reason: permissionDeniedReason},
		"b": {RunID: 1, Reason: permissionDeniedReason},
		"c": {RunID: 2, Reason: "run_not_found"},
	}}
	status.recordBlocked(blocked)
	blocked["eutelic/runnerhub"]["d"] = BlockedWorker{RunID: 3, Reason: permissionDeniedReason}
	snapshot := status.Snapshot()
	runs := snapshot.BlockedRunsFor("EUTELIC/runnerhub")
	if runs[permissionDeniedReason] != 1 || runs["run_not_found"] != 1 || len(runs) != 2 {
		t.Fatalf("blocked runs=%v", runs)
	}
	if workers := snapshot.BlockedWorkersFor("eutelic/runnerhub"); len(workers) != 3 {
		t.Fatalf("blocked workers=%v", workers)
	}
	if len(snapshot.BlockedRunsFor("eutelic/other")) != 0 {
		t.Fatal("unrelated repository reported blocked runs")
	}
}

// A transient failure on a sibling attempt leaves the run unsettled, so a
// successful latest-run read must not delete its quarantine and reset the
// failure count.
func TestTransientAttemptFailureKeepsQuarantine(t *testing.T) {
	ctx := context.Background()
	st, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	now := time.Date(2026, 12, 6, 18, 0, 0, 0, time.UTC)
	const repository = "eutelic/runnerhub"
	runs := seedPermissionQuarantines(t, st, now, repository, []int64{601})
	latest := runs[601]
	latest.Attempt = 2
	runs[601] = latest
	if err := st.UpsertCIWorkflowRunQuarantine(ctx, store.CIWorkflowRunQuarantine{
		Repository: repository, RunID: 601, FailureCount: 4, Reason: permissionDeniedReason,
		LastFailureAt: now.Add(-2 * time.Hour), RetryAfter: now.Add(-time.Hour),
	}); err != nil {
		t.Fatal(err)
	}
	base := &quarantineTestGitHub{fakeGitHub: fakeGitHub{runs: runs}, runErrors: map[int64]error{}, runCalls: map[int64]int{}}
	gh := attemptDeniedGitHub{quarantineTestGitHub: base,
		attemptErr: errors.New("github api GET /repos/eutelic/runnerhub/actions/runs/601/attempts/1 returned 429: API rate limit exceeded")}
	rec := &Reconciler{Store: st, GitHub: gh, Lookback: 30 * 24 * time.Hour, Now: func() time.Time { return now }}
	if err := rec.Once(ctx); err == nil || !retryGitHubAPIError(err) {
		t.Fatalf("rate-limited pass returned %v, want a retryable rate-limit error", err)
	}
	record, err := st.GetCIWorkflowRunQuarantine(ctx, repository, 601)
	if err != nil {
		t.Fatalf("unsettled run lost its quarantine: %v", err)
	}
	if record.FailureCount != 4 {
		t.Fatalf("failure count=%d want 4 (unchanged by a rate limit)", record.FailureCount)
	}
}

// Rate limits are classified the same way by the gate and the quarantine,
// so a rate-limited 403 that mentions permissions is never parked.
func TestRateLimitedForbiddenIsNotAPermissionDenial(t *testing.T) {
	limited := errors.New("github api GET /repos/a/b/actions/runs/1 returned 403: You have exceeded a secondary rate limit; permission to retry later")
	if !githubRateLimited(limited) {
		t.Fatal("gate does not see the rate limit")
	}
	if reason := permanentWorkflowRunMetadataFailure(limited); reason != "" {
		t.Fatalf("rate-limited 403 classified as %q", reason)
	}
	if reason := permanentWorkflowRunMetadataFailure(fmt.Errorf("wrapped: %w", errGitHubDeferred)); reason != "" {
		t.Fatalf("deferred read classified as %q", reason)
	}
	denied := errors.New("github api GET /repos/a/b/actions/runs/1 returned 403: Resource not accessible by integration")
	if reason := permanentWorkflowRunMetadataFailure(denied); reason != permissionDeniedReason {
		t.Fatalf("permission denial classified as %q", reason)
	}
}

// The gate remembers the first rate limit per account and the pass reports
// it, so Run backs off even when the read that hit it swallowed its error.
func TestGateReportsFirstRateLimitPerAccount(t *testing.T) {
	ctx := context.Background()
	inner := &countingGitHub{limitedOwner: "acme", calls: map[string]int{}}
	gate := newRateLimitGate(inner)
	acme := core.GitHubScope{Kind: core.ScopeRepository, Owner: "acme", Repository: "one"}
	_, _ = gate.GetRepositoryFile(ctx, acme, ".github/workflows/ci.yml", "sha")
	_, _ = gate.GetPullRequest(ctx, acme, 2)
	limits := gate.rateLimitErrors()
	if len(limits) != 1 || !retryGitHubAPIError(limits[0]) {
		t.Fatalf("rate limit errors=%v", limits)
	}
}

type workflowSourceBackend struct {
	fakeGitHub
	denied bool
	calls  map[string]int
}

func (b *workflowSourceBackend) GetRepositoryFile(ctx context.Context, scope core.GitHubScope, path, ref string) (githubrunner.RepositoryFile, error) {
	b.calls[scope.Repository]++
	if scope.Repository == "one" && b.denied {
		return githubrunner.RepositoryFile{}, errors.New(`github api GET /private/path returned 403: {"message":"Resource not accessible by integration"}`)
	}
	return b.fakeGitHub.GetRepositoryFile(ctx, scope, path, ref)
}

func TestWorkflowSourceDenialRecoversNextPass(t *testing.T) {
	ctx := context.Background()
	st, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	now := time.Now().UTC()
	for i, repo := range []string{"acme/one", "acme/one", "acme/two"} {
		id := int64(i + 1)
		run := store.CIWorkflowRun{Repository: repo, RunID: id, Attempt: 1, HeadSHA: fmt.Sprint(id), HeadTreeSHA: "tree", Event: "push", Path: ".github/workflows/ci.yml", CreatedAt: now.Add(-time.Hour)}
		if err := st.UpsertCIWorkflowRun(ctx, run); err != nil {
			t.Fatal(err)
		}
		w := core.Worker{ID: fmt.Sprint(id), Repository: repo, WorkflowRunID: id, WorkflowRunAttempt: 1, JobName: "validate", HostID: "host", Isolation: core.IsolationContainerDinD, StartedAt: now.Add(-time.Hour), CompletedAt: now.Add(-time.Minute)}
		if err := st.UpsertWorker(ctx, w); err != nil {
			t.Fatal(err)
		}
	}
	backend := &workflowSourceBackend{denied: true, calls: map[string]int{}}
	r := &Reconciler{Store: st, GitHub: backend, Status: NewStatus(0), Now: func() time.Time { return now }}
	err = r.Once(ctx)
	if backend.calls["one"] != 1 || backend.calls["two"] != 1 {
		t.Fatalf("workflow reads: %v", backend.calls)
	}
	if err == nil || strings.Count(err.Error(), "returned 403") != 1 || !retryGitHubAPIError(err) {
		t.Fatalf("expected one retryable denial: %v", err)
	}
	if msg := r.Status.Snapshot().LastError; !strings.Contains(msg, "Contents") || strings.Contains(msg, "private") {
		t.Fatalf("unexpected status: %q", msg)
	}
	for _, id := range []string{"1", "2"} {
		w, err := st.GetWorker(ctx, id)
		if err != nil || w.ValidationExclusionReason != "" {
			t.Fatalf("worker %s incorrectly excluded: %s, %v", id, w.ValidationExclusionReason, err)
		}
	}
	check := func(repo string, want int) {
		t.Helper()
		runs, err := st.ListCIWorkflowRuns(ctx, repo, now.Add(-24*time.Hour), now)
		if err != nil {
			t.Fatal(err)
		}
		count := 0
		for _, run := range runs {
			if run.WorkflowStructure != nil {
				count++
			}
		}
		if count != want {
			t.Fatalf("%s structures = %d, want %d", repo, count, want)
		}
	}
	check("acme/one", 0)
	check("acme/two", 1)
	backend.denied = false
	if err := r.Once(ctx); err != nil {
		t.Fatal(err)
	}
	check("acme/one", 2)
	if r.Status.Snapshot().LastError != "" {
		t.Fatal("stale analyzer failure")
	}
}

func TestWorkflowAccessDeniedRequiresIntegrationDenial(t *testing.T) {
	for _, msg := range []string{
		"github api returned 403: forbidden",
		"github api returned 404: not found",
		"github api returned 500: Resource not accessible by integration",
		"github api returned 403: Resource not accessible by integration, secondary rate limit",
	} {
		if workflowAccessDenied(errors.New(msg)) {
			t.Errorf("unexpected repository-wide denial for %q", msg)
		}
	}
	if !workflowAccessDenied(errors.New("github api returned 403: Resource not accessible by integration")) {
		t.Fatal("plain-text integration denial missed")
	}
}
