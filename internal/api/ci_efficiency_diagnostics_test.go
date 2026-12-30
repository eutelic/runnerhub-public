package api

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/ciaudit"
	"github.com/eutelic/runnerhub/internal/cireconcile"
	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/store"
	"github.com/eutelic/runnerhub/internal/telemetry"
)

func gapByCode(gaps []ciEfficiencyGap, code string) (ciEfficiencyGap, bool) {
	for _, gap := range gaps {
		if gap.Code == code {
			return gap, true
		}
	}
	return ciEfficiencyGap{}, false
}

// A reconciliation pass that quarantines every run still succeeds. The
// report must say the analysis is blind instead of "no waste was proven".
func TestCIEfficiencyGapsExplainPermissionBlockedAnalysis(t *testing.T) {
	now := time.Date(2026, 12, 6, 4, 0, 0, 0, time.UTC)
	lastSuccess := now.Add(-time.Minute)
	analyzer := ciEfficiencyAnalyzerStatus{
		State: "healthy", AnalysisVersion: ciaudit.AnalyzerVersion, LastSuccessAt: &lastSuccess,
		BlockedRuns: map[string]int{"permission_denied": 3, "run_not_found": 1},
		blockedWorkers: map[string]cireconcile.BlockedWorker{
			"recent":      {RunID: 10, Reason: "permission_denied"},
			"old":         {RunID: 11, Reason: "permission_denied"},
			"out-of-repo": {RunID: 99, Reason: "permission_denied"},
			"gone":        {RunID: 12, Reason: "run_not_found"},
		},
	}
	workers := []core.Worker{
		{
			ID: "recent", Repository: "eutelic/runnerhub", WorkflowRunID: 10,
			StartedAt: now.Add(-time.Hour), CompletedAt: now.Add(-50 * time.Minute),
			Resources: core.Resources{CPUMillis: 4000, MemoryBytes: 4 << 30},
			Usage:     core.ResourceUsageSummary{Samples: 3, AverageCPUMillis: 1000, AverageMemoryBytes: 1 << 30},
		},
		{
			ID: "old", Repository: "eutelic/runnerhub", WorkflowRunID: 11,
			StartedAt: now.Add(-10 * 24 * time.Hour), CompletedAt: now.Add(-10*24*time.Hour + 10*time.Minute),
			Resources: core.Resources{CPUMillis: 4000, MemoryBytes: 4 << 30},
		},
		{
			ID: "gone", Repository: "eutelic/runnerhub", WorkflowRunID: 12,
			StartedAt: now.Add(-2 * time.Hour), CompletedAt: now.Add(-110 * time.Minute),
			Resources: core.Resources{CPUMillis: 4000, MemoryBytes: 4 << 30},
			Usage:     core.ResourceUsageSummary{Samples: 1},
		},
	}
	got := summarizeCIEfficiencyAtWithAnalyzer("eutelic/runnerhub", "30d", 30*24*time.Hour, now, workers, nil, nil, true, analyzer, 30*24*time.Hour)

	permission, ok := gapByCode(got.Coverage.Gaps, ciGapActionsPermission)
	if !ok {
		t.Fatalf("missing permission gap: %+v", got.Coverage.Gaps)
	}
	// Run 99 was blocked but has no job in this window, so it is not counted;
	// two of three window jobs are blocked, which is partial, not blocking.
	if permission.Severity != ciGapPartial || permission.Runs != 2 || permission.Jobs != 2 || !strings.Contains(permission.Remediation, "Actions: read for eutelic/runnerhub") {
		t.Fatalf("permission gap=%+v", permission)
	}
	if gap, ok := gapByCode(got.Coverage.Gaps, ciGapRunsUnavailable); !ok || gap.Runs != 1 || gap.Jobs != 1 || gap.Severity != ciGapPartial {
		t.Fatalf("run-not-found gap=%+v ok=%v", gap, ok)
	}
	queue, ok := gapByCode(got.Coverage.Gaps, ciGapQueueTimingMissing)
	if !ok || queue.Severity != ciGapBlocking || queue.Jobs != 3 || !strings.Contains(queue.Detail, "1 of them started more than 7 days ago") {
		t.Fatalf("queue gap=%+v ok=%v", queue, ok)
	}
	if !strings.Contains(queue.Remediation, ciGapActionsPermission) {
		t.Fatalf("queue gap should point at the permission root cause: %q", queue.Remediation)
	}
	if validation, ok := gapByCode(got.Coverage.Gaps, ciGapValidationIdentityMissed); !ok || validation.Severity != ciGapBlocking || validation.Jobs != 3 {
		t.Fatalf("validation gap=%+v ok=%v", validation, ok)
	}
	if usage, ok := gapByCode(got.Coverage.Gaps, ciGapUsageSamplesMissing); !ok || usage.Jobs != 1 {
		t.Fatalf("usage gap=%+v ok=%v", usage, ok)
	}
	if !strings.Contains(got.Coverage.Detail, "blocking coverage gap") || strings.Contains(got.Coverage.Detail, "no waste was proven") {
		t.Fatalf("coverage detail hides blocking gaps: %q", got.Coverage.Detail)
	}
	for i := 1; i < len(got.Coverage.Gaps); i++ {
		if got.Coverage.Gaps[i-1].Severity != ciGapBlocking && got.Coverage.Gaps[i].Severity == ciGapBlocking {
			t.Fatalf("blocking gaps must sort first: %+v", got.Coverage.Gaps)
		}
	}
}

// A run blocked weeks ago must not make a later window look blind.
func TestHistoricalBlockedRunOutsideWindowAddsNoGap(t *testing.T) {
	now := time.Date(2026, 12, 6, 4, 0, 0, 0, time.UTC)
	lastSuccess := now.Add(-time.Minute)
	analyzer := ciEfficiencyAnalyzerStatus{
		State: "healthy", AnalysisVersion: ciaudit.AnalyzerVersion, LastSuccessAt: &lastSuccess,
		BlockedRuns: map[string]int{"permission_denied": 1},
		// The skipped worker is outside the window; the window's job shares
		// its run ID (another attempt) but was analyzed from stored metadata.
		blockedWorkers: map[string]cireconcile.BlockedWorker{"old-attempt": {RunID: 10, Reason: "permission_denied"}},
	}
	workers := []core.Worker{{
		ID: "job", Repository: "eutelic/runnerhub", WorkflowRunID: 10, WorkflowRunAttempt: 1,
		QueuedAt: now.Add(-61 * time.Minute), StartedAt: now.Add(-time.Hour), CompletedAt: now.Add(-50 * time.Minute),
		Usage:                     core.ResourceUsageSummary{Samples: 1},
		ValidationAnalysisVersion: ciaudit.AnalyzerVersion, ValidationKey: "key",
	}}
	got := summarizeCIEfficiencyAtWithAnalyzer("eutelic/runnerhub", "7d", 7*24*time.Hour, now, workers, nil, nil, true, analyzer, 30*24*time.Hour)
	if len(got.Coverage.Gaps) != 0 {
		t.Fatalf("historical blocked run produced gaps: %+v", got.Coverage.Gaps)
	}
	if got.Analyzer.BlockedRuns["permission_denied"] != 1 {
		t.Fatalf("analyzer totals must still report the blocked run: %+v", got.Analyzer.BlockedRuns)
	}
}

func TestCIEfficiencyGapsAbsentWhenCoverageIsComplete(t *testing.T) {
	now := time.Date(2026, 12, 6, 4, 0, 0, 0, time.UTC)
	lastSuccess := now.Add(-time.Minute)
	analyzer := ciEfficiencyAnalyzerStatus{State: "healthy", AnalysisVersion: ciaudit.AnalyzerVersion, LastSuccessAt: &lastSuccess}
	workers := []core.Worker{{
		ID: "job", Repository: "eutelic/runnerhub", WorkflowRunID: 10, WorkflowRunAttempt: 1,
		QueuedAt: now.Add(-61 * time.Minute), StartedAt: now.Add(-time.Hour), CompletedAt: now.Add(-50 * time.Minute),
		Resources:                 core.Resources{CPUMillis: 1000, MemoryBytes: 1 << 30},
		Usage:                     core.ResourceUsageSummary{Samples: 2, AverageCPUMillis: 500, AverageMemoryBytes: 1 << 29},
		ValidationAnalysisVersion: ciaudit.AnalyzerVersion, ValidationKey: "key",
	}}
	got := summarizeCIEfficiencyAtWithAnalyzer("eutelic/runnerhub", "30d", 30*24*time.Hour, now, workers, nil, nil, true, analyzer, 30*24*time.Hour)
	if len(got.Coverage.Gaps) != 0 {
		t.Fatalf("unexpected gaps: %+v", got.Coverage.Gaps)
	}
	if got.Coverage.Detail != ciEfficiencyCoverageDetail(true, true, "healthy") {
		t.Fatalf("detail=%q", got.Coverage.Detail)
	}

	// Workflow metadata exists for the run, so no metadata gap is added.
	runs := []store.CIWorkflowRun{{Repository: "eutelic/runnerhub", RunID: 10, Attempt: 1}}
	attachWorkflowEvidence(&got, runs, runs, workers)
	if len(got.Coverage.Gaps) != 0 {
		t.Fatalf("metadata gap for a persisted run: %+v", got.Coverage.Gaps)
	}
}

// A blocking gap that only hides queue latency must not claim waste
// detection is blind.
func TestQueueOnlyBlockingGapKeepsFindingsDetail(t *testing.T) {
	now := time.Date(2026, 12, 6, 4, 0, 0, 0, time.UTC)
	lastSuccess := now.Add(-time.Minute)
	analyzer := ciEfficiencyAnalyzerStatus{State: "healthy", AnalysisVersion: ciaudit.AnalyzerVersion, LastSuccessAt: &lastSuccess}
	workers := []core.Worker{{
		ID: "job", Repository: "eutelic/runnerhub", WorkflowRunID: 10,
		StartedAt: now.Add(-time.Hour), CompletedAt: now.Add(-50 * time.Minute),
		Usage:                     core.ResourceUsageSummary{Samples: 1},
		ValidationAnalysisVersion: ciaudit.AnalyzerVersion, ValidationKey: "key",
	}}
	got := summarizeCIEfficiencyAtWithAnalyzer("eutelic/runnerhub", "30d", 30*24*time.Hour, now, workers, nil, nil, true, analyzer, 30*24*time.Hour)
	if len(got.Coverage.Gaps) != 1 || got.Coverage.Gaps[0].Code != ciGapQueueTimingMissing || got.Coverage.Gaps[0].Severity != ciGapBlocking {
		t.Fatalf("gaps=%+v", got.Coverage.Gaps)
	}
	if !strings.HasPrefix(got.Coverage.Detail, ciEfficiencyCoverageDetail(true, true, "healthy")) || !strings.Contains(got.Coverage.Detail, "outside waste detection") {
		t.Fatalf("detail=%q", got.Coverage.Detail)
	}
}

func TestWorkflowMetadataGapCountsJobsWithoutPersistedRuns(t *testing.T) {
	now := time.Date(2026, 12, 6, 4, 0, 0, 0, time.UTC)
	workers := []core.Worker{
		{ID: "a", Repository: "eutelic/runnerhub", WorkflowRunID: 1, StartedAt: now.Add(-time.Hour), CompletedAt: now.Add(-50 * time.Minute)},
		{ID: "b", Repository: "eutelic/runnerhub", WorkflowRunID: 2, StartedAt: now.Add(-time.Hour), CompletedAt: now.Add(-50 * time.Minute)},
		{ID: "c", Repository: "eutelic/runnerhub", StartedAt: now.Add(-time.Hour), CompletedAt: now.Add(-50 * time.Minute)},
	}
	jobs := repositoryJobsInWindow("eutelic/runnerhub", now.Add(-24*time.Hour), now, workers)
	// Worker attempts are unresolved (0), so even a known run ID counts as
	// missing until the attempt is known.
	gap := workflowMetadataGap(jobs, []store.CIWorkflowRun{{RunID: 1, Attempt: 1}}, false)
	if gap == nil || gap.Jobs != 2 {
		t.Fatalf("unresolved attempts must count as missing: %+v", gap)
	}
	for i := range jobs {
		jobs[i].worker.WorkflowRunAttempt = 2
	}
	// Attempt 1 of run 1 is stored, but the jobs ran attempt 2.
	gap = workflowMetadataGap(jobs, []store.CIWorkflowRun{{RunID: 1, Attempt: 1}, {RunID: 2, Attempt: 2}}, false)
	if gap == nil || gap.Jobs != 1 || gap.Severity != ciGapPartial || !strings.Contains(gap.Detail, "1 of 2") {
		t.Fatalf("attempt-level metadata gap=%+v", gap)
	}
	if gap := workflowMetadataGap(jobs, []store.CIWorkflowRun{{RunID: 1, Attempt: 2}, {RunID: 2, Attempt: 2}}, false); gap != nil {
		t.Fatalf("all attempts stored, unexpected gap=%+v", gap)
	}
	gap = workflowMetadataGap(jobs, nil, true)
	if gap == nil || gap.Severity != ciGapBlocking || !strings.Contains(gap.Remediation, ciGapActionsPermission) {
		t.Fatalf("blocked metadata gap=%+v", gap)
	}
}

func TestSummarizeHotspotsRanksWorkflowJobsByRunnerTime(t *testing.T) {
	now := time.Date(2026, 12, 6, 4, 0, 0, 0, time.UTC)
	job := func(id, ref, name, result string, minutes int, cpu, avg int64) core.Worker {
		w := core.Worker{
			ID: id, Repository: "eutelic/runnerhub", WorkflowRef: ref, JobName: name, JobResult: result,
			StartedAt: now.Add(-2 * time.Hour), CompletedAt: now.Add(-2*time.Hour + time.Duration(minutes)*time.Minute),
			Resources: core.Resources{CPUMillis: cpu},
		}
		if avg > 0 {
			w.Usage = core.ResourceUsageSummary{Samples: 1, AverageCPUMillis: avg}
		}
		return w
	}
	ci := "eutelic/runnerhub/.github/workflows/ci.yml@refs/heads/main"
	pr := "eutelic/runnerhub/.github/workflows/ci.yml@refs/pull/3/merge"
	workers := []core.Worker{
		job("t1", ci, "test", "succeeded", 10, 4000, 1000),
		job("t2", pr, "test", "failure", 20, 4000, 1000),
		job("t3", pr, "test", "cancelled", 30, 4000, 0),
		job("l1", ci, "lint", "succeeded", 5, 2000, 0),
	}
	jobs := repositoryJobsInWindow("eutelic/runnerhub", now.Add(-24*time.Hour), now, workers)
	hotspots := summarizeHotspots("eutelic/runnerhub", jobs, 65*60)
	if len(hotspots) != 2 {
		t.Fatalf("hotspots=%+v", hotspots)
	}
	top := hotspots[0]
	if top.Workflow != ".github/workflows/ci.yml" || top.JobName != "test" || top.Jobs != 3 {
		t.Fatalf("top hotspot=%+v", top)
	}
	if top.RunnerSeconds != 3600 || top.P50DurationSeconds != 1200 || top.P95DurationSeconds != 1800 {
		t.Fatalf("top hotspot timing=%+v", top)
	}
	if top.FailedJobs != 1 || top.FailedRunnerSeconds != 1200 || top.CancelledJobs != 1 {
		t.Fatalf("top hotspot results=%+v", top)
	}
	if top.CPUUtilizationPercent == nil || *top.CPUUtilizationPercent != 25 {
		t.Fatalf("utilization must use sampled jobs only: %v", top.CPUUtilizationPercent)
	}
	if math.Abs(top.SharePercent-3600.0/3900*100) > 1e-9 {
		t.Fatalf("share=%v", top.SharePercent)
	}
	if hotspots[1].JobName != "lint" || hotspots[1].CPUUtilizationPercent != nil {
		t.Fatalf("second hotspot=%+v", hotspots[1])
	}
}

func TestWorkflowPathFromRef(t *testing.T) {
	for ref, want := range map[string]string{
		"eutelic/runnerhub/.github/workflows/ci.yml@refs/heads/main": ".github/workflows/ci.yml",
		"Eutelic/RunnerHub/.github/workflows/ci.yml@refs/heads/main": ".github/workflows/ci.yml",
		".github/workflows/release.yml":                              ".github/workflows/release.yml",
		"":                                                           "unknown",
	} {
		if got := workflowPathFromRef("eutelic/runnerhub", ref); got != want {
			t.Fatalf("workflowPathFromRef(%q)=%q want %q", ref, got, want)
		}
	}
}

func TestSummarizeRightsizingReportsReleasableAllocation(t *testing.T) {
	now := time.Date(2026, 12, 6, 4, 0, 0, 0, time.UTC)
	pools := []core.RunnerPool{{ID: "pool", ScaleSetName: "runnerhub", Resources: core.Resources{CPUMillis: 4000, MemoryBytes: 4 << 30}, AutoTuneResources: false}}
	workers := []core.Worker{
		{
			ID: "a", PoolID: "pool", Repository: "eutelic/runnerhub",
			StartedAt: now.Add(-time.Hour), CompletedAt: now.Add(-time.Hour + 100*time.Second),
			Resources: core.Resources{CPUMillis: 4000, MemoryBytes: 4 << 30},
			Usage:     core.ResourceUsageSummary{Samples: 4, AverageCPUMillis: 1000, AverageMemoryBytes: 1 << 30},
		},
		{
			ID: "unknown-pool", PoolID: "gone", Repository: "eutelic/runnerhub",
			StartedAt: now.Add(-time.Hour), CompletedAt: now.Add(-50 * time.Minute),
		},
	}
	jobs := repositoryJobsInWindow("eutelic/runnerhub", now.Add(-24*time.Hour), now, workers)
	ready := telemetry.ResourceRecommendation{Ready: true, Current: pools[0].Resources, Recommended: core.Resources{CPUMillis: 1500, MemoryBytes: 2 << 30}}
	got := summarizeRightsizing(jobs, pools, func(core.RunnerPool) telemetry.ResourceRecommendation { return ready })
	if len(got) != 1 {
		t.Fatalf("rightsizing=%+v", got)
	}
	entry := got[0]
	if entry.RunnerClass != "runnerhub" || entry.Jobs != 1 || entry.SampledJobs != 1 {
		t.Fatalf("entry=%+v", entry)
	}
	if entry.CPUUtilizationPercent == nil || *entry.CPUUtilizationPercent != 25 || entry.MemoryUtilizationPercent == nil || *entry.MemoryUtilizationPercent != 25 {
		t.Fatalf("utilization cpu=%v memory=%v", entry.CPUUtilizationPercent, entry.MemoryUtilizationPercent)
	}
	if entry.ReleasableAllocation == nil || entry.ReleasableAllocation.AllocatedCPUSeconds != 250 || entry.ReleasableAllocation.AllocatedRAMGiBSeconds != 200 {
		t.Fatalf("releasable=%+v", entry.ReleasableAllocation)
	}

	// Jobs that ran at 8 cores before the pool shrank to 4 count only the
	// reduction still available from the current size.
	jobs[0].job.Resources = core.Resources{CPUMillis: 8000, MemoryBytes: 8 << 30}
	resized := summarizeRightsizing(jobs, pools, func(core.RunnerPool) telemetry.ResourceRecommendation { return ready })
	if r := resized[0].ReleasableAllocation; r == nil || r.AllocatedCPUSeconds != 250 || r.AllocatedRAMGiBSeconds != 200 {
		t.Fatalf("releasable must use the current pool size as baseline: %+v", r)
	}
	atCurrent := summarizeRightsizing(jobs, pools, func(core.RunnerPool) telemetry.ResourceRecommendation {
		return telemetry.ResourceRecommendation{Ready: true, Current: pools[0].Resources, Recommended: pools[0].Resources}
	})
	if atCurrent[0].ReleasableAllocation != nil {
		t.Fatalf("a recommendation equal to the current size frees nothing: %+v", atCurrent[0].ReleasableAllocation)
	}

	notReady := summarizeRightsizing(jobs, pools, func(core.RunnerPool) telemetry.ResourceRecommendation {
		return telemetry.ResourceRecommendation{Current: pools[0].Resources, Recommended: core.Resources{CPUMillis: 500}}
	})
	if notReady[0].ReleasableAllocation != nil {
		t.Fatalf("an unready recommendation must not claim releasable allocation: %+v", notReady[0].ReleasableAllocation)
	}
}

// A short report window must not hide a recommendation the pool recommender
// already makes from older samples.
func TestCIEfficiencyRightsizingUsesPoolRecommenderHistory(t *testing.T) {
	ctx := context.Background()
	st, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	now := time.Now().UTC()
	pool := core.RunnerPool{ID: "pool", ScaleSetName: "runnerhub", Isolation: core.IsolationContainerTrusted, Resources: core.Resources{CPUMillis: 8000, MemoryBytes: 8 << 30}}
	if err := st.UpsertPool(ctx, pool); err != nil {
		t.Fatal(err)
	}
	// 26 well-sampled jobs: the recommender downsizes only from 25.
	for i := 0; i < 26; i++ {
		done := now.Add(-20*24*time.Hour + time.Duration(i)*time.Hour)
		if err := st.UpsertWorker(ctx, core.Worker{
			// Deleted rows outside the report window are only loaded by the
			// longer sizing history, which is what this test exercises.
			ID: fmt.Sprintf("old-%d", i), PoolID: "pool", Repository: "eutelic/other", State: core.WorkerDeleted, JobResult: "success",
			StartedAt: done.Add(-10 * time.Minute), CompletedAt: done, UpdatedAt: done,
			Resources: pool.Resources,
			Usage: core.ResourceUsageSummary{Samples: 4, AverageCPUMillis: 500, PeakCPUMillis: 900, PeakMemoryBytes: 1 << 30,
				PeakEnvelopeCPUMillis: 900, PeakEnvelopeMemoryBytes: 1 << 30, UpdatedAt: done},
		}); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.UpsertWorker(ctx, core.Worker{
		ID: "recent", PoolID: "pool", Repository: "eutelic/runnerhub", State: core.WorkerCompleted, JobResult: "success",
		StartedAt: now.Add(-2 * time.Hour), CompletedAt: now.Add(-time.Hour), Resources: pool.Resources,
	}); err != nil {
		t.Fatal(err)
	}
	all, err := st.ListWorkers(ctx)
	if err != nil {
		t.Fatal(err)
	}
	want := cappedResourceRecommendation(pool, all, nil)
	if !want.Ready {
		t.Fatalf("fixture must make the pool recommender ready: %+v", want)
	}

	svc := &Service{Store: updatedAtWindowStore{SQLite: st}}
	rr := httptest.NewRecorder()
	svc.Handler().ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/api/v1/repositories/eutelic/runnerhub/ci-efficiency?window=7d", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
	}
	var got ciEfficiencyResponse
	if err := json.NewDecoder(rr.Body).Decode(&got); err != nil {
		t.Fatal(err)
	}
	if len(got.Rightsizing) != 1 {
		t.Fatalf("rightsizing=%+v", got.Rightsizing)
	}
	rec := got.Rightsizing[0].Recommendation
	if !rec.Ready || rec.Recommended != want.Recommended || rec.Confidence != want.Confidence {
		t.Fatalf("7d recommendation=%+v want %+v", rec, want)
	}
	if got.Rightsizing[0].Jobs != 1 || got.Rightsizing[0].ReleasableAllocation == nil {
		t.Fatalf("repository usage must stay windowed: %+v", got.Rightsizing[0])
	}

	if err := st.UpsertHost(ctx, core.Host{ID: "old", Provider: "docker", State: core.HostOnline, LastSeenAt: now.Add(-time.Minute), Capacity: core.Resources{CPUMillis: 500, MemoryBytes: 8 << 30}}); err != nil {
		t.Fatal(err)
	}
	rr = httptest.NewRecorder()
	svc.Handler().ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/api/v1/repositories/eutelic/runnerhub/ci-efficiency?window=7d", nil))
	var silent ciEfficiencyResponse
	if err := json.NewDecoder(rr.Body).Decode(&silent); err != nil || len(silent.Rightsizing) != 1 {
		t.Fatalf("missing rightsizing for silent host: %v", err)
	}
	rec = silent.Rightsizing[0].Recommendation
	if rec.Ready || rec.Reason != hostsNotReporting || rec.Recommended != pool.Resources || silent.Rightsizing[0].ReleasableAllocation != nil {
		t.Fatalf("should retain current size: %+v", rec)
	}
}

// updatedAtWindowStore applies the SQLite window rule (all non-deleted
// workers plus deleted workers updated since the cutoff) to each worker's
// UpdatedAt field. The real query reads a row timestamp that upserts set to
// the current time, so in tests it would never exclude an old worker.
type updatedAtWindowStore struct {
	*store.SQLite
}

func (s updatedAtWindowStore) ListWorkersForWindow(ctx context.Context, cutoff time.Time) ([]core.Worker, error) {
	all, err := s.SQLite.ListWorkers(ctx)
	if err != nil {
		return nil, err
	}
	out := all[:0]
	for _, worker := range all {
		if worker.State != core.WorkerDeleted || !worker.UpdatedAt.Before(cutoff) {
			out = append(out, worker)
		}
	}
	return out, nil
}
