package api

import (
	"strings"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/ciaudit"
	"github.com/eutelic/runnerhub/internal/ciaudit/workflowparser"
	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/store"
)

const evidenceWorkflow = `name: ci
on: [push, pull_request]
jobs:
  plan:
    runs-on: runnerhub
    steps: [{run: echo plan}]
  test:
    needs: plan
    runs-on: runnerhub
    strategy:
      matrix:
        goos: [linux, darwin]
    steps:
      - uses: actions/setup-go@3d3c42e5aac5ba805825da76410c181273ba90b1
        with:
          cache: false
      - run: go test ./...
  lint:
    needs: plan
    runs-on: runnerhub
    steps: [{run: go vet ./...}]
`

func evidenceFixture(t *testing.T) ([]core.Worker, []store.CIWorkflowRun, time.Time) {
	t.Helper()
	structure, err := workflowparser.AnalyzeStructure([]byte(evidenceWorkflow))
	if err != nil {
		t.Fatal(err)
	}
	graph, err := workflowparser.ExecutionGraph([]byte(evidenceWorkflow))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	start := now.Add(-time.Hour)
	worker := func(id, githubJob, name string, offset, seconds int) core.Worker {
		return core.Worker{ID: id, Repository: "eutelic/runnerhub", WorkflowRunID: 500, WorkflowRunAttempt: 1,
			JobID: githubJob, JobName: name, JobResult: "success",
			StartedAt:   start.Add(time.Duration(offset) * time.Second),
			CompletedAt: start.Add(time.Duration(offset+seconds) * time.Second),
			Resources:   core.Resources{CPUMillis: 1000, MemoryBytes: 1 << 30}}
	}
	workers := []core.Worker{
		worker("w-plan", "11", "plan", 0, 10),
		worker("w-linux", "12", "test (linux)", 10, 100),
		worker("w-darwin", "13", "test (darwin)", 10, 120),
		worker("w-lint", "14", "lint", 10, 30),
	}
	runs := []store.CIWorkflowRun{{
		Repository: "eutelic/runnerhub", RunID: 500, Attempt: 1, Path: ".github/workflows/ci.yml",
		Event: "push", HeadSHA: "abc123", CreatedAt: start,
		ExecutionGraph: graph, ExecutionPath: &store.CIExecutionPath{JobCount: 3, JobIDs: []string{"plan", "test"}, Seconds: 130},
		WorkflowStructure: &structure,
		// Legacy detector coverage counts only for savings-eligible runs.
		ClassificationVersion: ciaudit.AnalyzerVersion,
		Classification: &workflowparser.WorkflowClassification{Purpose: workflowparser.PurposeValidation, Confidence: "high",
			OrdinaryValidation: true, Evidence: []string{"recognized test command"}},
	}, {
		Repository: "eutelic/runnerhub", RunID: 400, Attempt: 1, Path: ".github/workflows/release.yml",
		Event: "push", HeadSHA: "abc123", CreatedAt: start,
	}}
	return workers, runs, now
}

func TestCIEfficiencyFindingsCarryIdentitySeveritySavingsAndLinks(t *testing.T) {
	workers, runs, now := evidenceFixture(t)
	findings := []ciaudit.Finding{
		{JobID: "w-linux", DetectorID: "equivalent-validation", Class: ciaudit.EvidenceInputEquivalent, AnalysisVersion: ciaudit.AnalyzerVersion,
			Interval: ciaudit.Interval{Start: workers[1].StartedAt, End: workers[1].CompletedAt}},
		{JobID: "w-darwin", DetectorID: "equivalent-validation", Class: ciaudit.EvidenceInputEquivalent, AnalysisVersion: ciaudit.AnalyzerVersion,
			Interval: ciaudit.Interval{Start: workers[2].StartedAt, End: workers[2].CompletedAt}},
		{JobID: "w-lint", DetectorID: "heuristic-probe", Class: ciaudit.EvidenceHeuristic, AnalysisVersion: ciaudit.AnalyzerVersion,
			Interval: ciaudit.Interval{Start: workers[3].StartedAt, End: workers[3].CompletedAt}},
	}
	response := summarizeCIEfficiencyAt("eutelic/runnerhub", "30d", 30*24*time.Hour, now, workers, nil, findings, true)
	attachWorkflowEvidence(&response, runs, runs, workers)

	byJob := map[string]ciEfficiencyFindingDetail{}
	for _, finding := range response.Findings {
		byJob[finding.JobID] = finding
	}
	linux := byJob["w-linux"]
	if linux.ID != ciaudit.FindingID("eutelic/runnerhub", findings[0]) || linux.Severity != ciaudit.SeverityHigh ||
		linux.SavingsKind != "provable" || linux.EstimatedSavings == nil || linux.EstimatedSavings.RunnerSeconds != 100 ||
		linux.EvidenceURL != "https://github.com/eutelic/runnerhub/actions/runs/500/job/12" {
		t.Fatalf("provable finding detail=%+v", linux)
	}
	lint := byJob["w-lint"]
	if lint.EstimatedSavings != nil || lint.SavingsUnavailable == "" || lint.Severity != ciaudit.SeverityLow {
		t.Fatalf("heuristic finding claimed savings: %+v", lint)
	}

	paths := response.ExecutionPaths
	if paths == nil || len(paths.Recent) != 1 {
		t.Fatalf("execution paths=%+v", paths)
	}
	recent := paths.Recent[0]
	// plan 10 + slowest test 120 = 130; skipping the fully avoidable matrix
	// leaves plan 10 + lint 30 = 40, so latency improves by 90 seconds.
	if recent.CriticalPathSavingsSeconds == nil || *recent.CriticalPathSavingsSeconds != 90 ||
		len(recent.AvoidableJobIDs) != 1 || recent.AvoidableJobIDs[0] != "test" ||
		recent.EvidenceURL != "https://github.com/eutelic/runnerhub/actions/runs/500" {
		t.Fatalf("critical-path savings=%+v", recent)
	}

	workflows := response.Workflows
	if workflows == nil || workflows.ObservedWorkflows != 2 || workflows.AnalyzedWorkflows != 1 ||
		!strings.Contains(workflows.Detail, "unavailable") || len(workflows.Workflows) != 1 {
		t.Fatalf("workflow coverage=%+v", workflows)
	}
	ci := workflows.Workflows[0]
	if ci.ExpandedJobs == nil || *ci.ExpandedJobs != 4 || ci.MatrixJobs != 1 || ci.NeedsDepth != 2 || !ci.CriticalPathModelled {
		t.Fatalf("workflow summary=%+v", ci)
	}

	detectors := map[string]ciEfficiencyAdvisory{}
	for _, advisory := range response.Advisories {
		detectors[advisory.DetectorID] = advisory
	}
	concurrency := detectors[ciaudit.AdvisoryConcurrencyMissing]
	if concurrency.ID == "" || concurrency.MeasuredSavings != nil || concurrency.SavingsUnavailable == "" ||
		concurrency.Class != ciaudit.EvidenceHeuristic ||
		concurrency.EvidenceURL != "https://github.com/eutelic/runnerhub/blob/abc123/.github/workflows/ci.yml" {
		t.Fatalf("unmeasured concurrency advisory=%+v", concurrency)
	}
	if cache := detectors[ciaudit.AdvisorySetupCacheDisabled]; cache.JobID != "test" || cache.MeasuredSavings != nil {
		t.Fatalf("cache advisory=%+v", cache)
	}
}

func TestConcurrencyAdvisoryUsesOnlyMeasuredSupersededSavings(t *testing.T) {
	workers, runs, now := evidenceFixture(t)
	findings := []ciaudit.Finding{{
		JobID: "w-lint", DetectorID: "superseded-validation", Class: ciaudit.EvidenceConfirmed, AnalysisVersion: ciaudit.AnalyzerVersion,
		Interval: ciaudit.Interval{Start: workers[3].CompletedAt.Add(-20 * time.Second), End: workers[3].CompletedAt},
	}}
	response := summarizeCIEfficiencyAt("eutelic/runnerhub", "30d", 30*24*time.Hour, now, workers, nil, findings, true)
	attachWorkflowEvidence(&response, runs, runs, workers)
	for _, advisory := range response.Advisories {
		if advisory.DetectorID != ciaudit.AdvisoryConcurrencyMissing {
			continue
		}
		if advisory.MeasuredSavings == nil || advisory.MeasuredSavings.RunnerSeconds != 20 ||
			advisory.Severity != ciaudit.SeverityMedium || advisory.SavingsUnavailable != "" ||
			!strings.Contains(advisory.SavingsBasis, "1 superseded-validation") {
			t.Fatalf("measured concurrency advisory=%+v", advisory)
		}
		// A partial-interval finding is not whole-job avoidable, so no
		// critical-path saving is claimed.
		if response.ExecutionPaths.Recent[0].CriticalPathSavingsSeconds != nil {
			t.Fatalf("partial finding produced critical-path savings: %+v", response.ExecutionPaths.Recent[0])
		}
		return
	}
	t.Fatal("concurrency advisory missing")
}

func TestCriticalPathSavingsRequiresCurrentMeasurement(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*store.CIWorkflowRun, []core.Worker)
	}{
		{"corrected duration", func(_ *store.CIWorkflowRun, workers []core.Worker) {
			workers[2].CompletedAt = workers[2].CompletedAt.Add(-15 * time.Second)
		}},
		{"different path at same duration", func(run *store.CIWorkflowRun, _ []core.Worker) {
			run.ExecutionPath.JobIDs = []string{"plan", "lint"}
		}},
		{"different graph size", func(run *store.CIWorkflowRun, _ []core.Worker) {
			run.ExecutionPath.JobCount++
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			workers, runs, _ := evidenceFixture(t)
			tc.change(&runs[0], workers)
			findings := matrixFindings(workers)
			if savings, ids := criticalPathSavings(runs[0], workers, findings); savings != nil || len(ids) > 0 {
				t.Fatalf("conflicting measurement yielded savings %v for %v", savings, ids)
			}
		})
	}
}

func matrixFindings(workers []core.Worker) []ciEfficiencyFindingDetail {
	var findings []ciEfficiencyFindingDetail
	for _, worker := range workers[1:3] {
		findings = append(findings, ciEfficiencyFindingDetail{
			JobID: worker.ID, WorkflowRunID: worker.WorkflowRunID, WorkflowRunAttempt: worker.WorkflowRunAttempt,
			Class:    ciaudit.EvidenceInputEquivalent,
			Interval: ciaudit.Interval{Start: worker.StartedAt, End: worker.CompletedAt},
		})
	}
	return findings
}

func TestCriticalPathSavingsRechecksAttemptIdentity(t *testing.T) {
	workers, runs, _ := evidenceFixture(t)
	run := runs[0]
	findings := matrixFindings(workers)
	retry := workers[1]
	retry.ID, retry.WorkflowRunAttempt, retry.JobID = "w-retry", 2, "112"
	workers = append(workers, retry)
	if savings, _ := criticalPathSavings(run, workers, findings); savings == nil || *savings != 90 {
		t.Fatal("independent retry invalidated first attempt")
	}
	// An incomplete retry can still contradict a previously persisted path.
	workers[4].CompletedAt = time.Time{}
	workers[4].JobID = "012"
	if savings, ids := criticalPathSavings(run, workers, findings); savings != nil || len(ids) != 0 {
		t.Fatalf("REST job claimed by two attempts produced avoidable nodes %v", ids)
	}
	workers[4].JobID, workers[4].GitHubJobID = "12345678-abcd-1234-abcd-123456789abc", " 12 "
	if savings, _ := criticalPathSavings(run, workers, findings); savings != nil {
		t.Fatal("whitespace masked a conflicting retry claim")
	}
	workers = workers[:4]
	workers[2].ID = workers[1].ID
	if savings, ids := criticalPathSavings(run, workers, matrixFindings(workers)[1:]); savings != nil || len(ids) != 0 {
		t.Fatalf("duplicate worker identity produced avoidable nodes %v", ids)
	}
}

func TestConcurrencyAdvisoryCountsEachExecutionOnce(t *testing.T) {
	workers, runs, now := evidenceFixture(t)
	// The findings store keys each detector result by analysis version.
	job, _ := ciaudit.ExecutionFromWorker(workers[3])
	current, ok := ciaudit.SupersededFinding(job, workers[3].CompletedAt.Add(-20*time.Second), true)
	if !ok {
		t.Fatal("missing superseded finding")
	}
	previous := current
	previous.AnalysisVersion = "earlier-version"
	for _, tc := range []struct {
		name   string
		offset time.Duration
		want   float64
	}{
		{"replayed measurement", 0, 20},
		{"conflicting measurement", -10 * time.Second, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			old := previous
			old.Interval.Start = old.Interval.Start.Add(tc.offset)
			response := summarizeCIEfficiencyAt("eutelic/runnerhub", "30d", 30*24*time.Hour, now, workers, nil, []ciaudit.Finding{old, current}, true)
			got := measuredSupersededSavings(runs, response.Findings)[runs[0].Path]
			if got.totals.RunnerSeconds != tc.want || got.findings > 1 {
				t.Fatalf("superseded savings = %+v", got)
			}
		})
	}
}

func TestSupersededSavingsRejectsConflictingRunIdentity(t *testing.T) {
	runs := []store.CIWorkflowRun{
		{RunID: 10, Attempt: 1, Path: "ci.yml"},
		{RunID: 11, Attempt: 1, Path: "release.yml"},
		{RunID: 10, Attempt: 2, Path: "ci.yml"},
	}
	first := ciEfficiencyFindingDetail{DetectorID: "superseded-validation", JobID: "w1", WorkflowRunID: 10, WorkflowRunAttempt: 1, EstimatedSavings: &ciaudit.ResourceTotals{RunnerSeconds: 20}}
	for _, run := range runs[1:] {
		other := first
		other.WorkflowRunID, other.WorkflowRunAttempt = run.RunID, run.Attempt
		for _, findings := range [][]ciEfficiencyFindingDetail{{first, other}, {other, first, other}} {
			if got := measuredSupersededSavings(runs, findings); len(got) != 0 {
				t.Errorf("conflicting run %d attempt %d yielded %+v", run.RunID, run.Attempt, got)
			}
		}
	}
}

func criticalPathSavings(run store.CIWorkflowRun, workers []core.Worker, findings []ciEfficiencyFindingDetail) (*float64, []string) {
	savings, removal := pathSavings(newCIRunTimings([]store.CIWorkflowRun{run}, workers), ciRunAttempt{run.RunID, run.Attempt}, findings)
	return savings, removal.emptied
}
