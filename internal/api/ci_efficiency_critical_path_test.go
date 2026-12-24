package api

import (
	"maps"
	"slices"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/ciaudit"
	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/store"
)

func wholeJobFinding(worker core.Worker, detector string) ciaudit.Finding {
	return ciaudit.Finding{
		JobID: worker.ID, DetectorID: detector, Class: ciaudit.EvidenceDependencyProven,
		AnalysisVersion: ciaudit.AnalyzerVersion,
		Interval:        ciaudit.Interval{Start: worker.StartedAt, End: worker.CompletedAt},
	}
}

func efficiencyWithFindings(t *testing.T, workers []core.Worker, runs []store.CIWorkflowRun, now time.Time, findings ...ciaudit.Finding) (ciEfficiencyResponse, map[string]ciEfficiencyFindingDetail) {
	t.Helper()
	response := summarizeCIEfficiencyAt("eutelic/runnerhub", "30d", 30*24*time.Hour, now, workers, nil, findings, true)
	attachWorkflowEvidence(&response, runs, runs, workers)
	if response.CriticalPath == nil {
		t.Fatal("critical path summary is missing")
	}
	byJob := map[string]ciEfficiencyFindingDetail{}
	for _, finding := range response.Findings {
		byJob[finding.JobID] = finding
	}
	return response, byJob
}

func latencyIs(finding ciEfficiencyFindingDetail, seconds float64) bool {
	return finding.CriticalPathSavingsSeconds != nil && *finding.CriticalPathSavingsSeconds == seconds && finding.CriticalPathUnavailable == ""
}

// Fixture: plan 10s, then test (linux 100s, darwin 120s) beside lint 30s.
func TestCIEfficiencySeparatesComputeFromPipelineSavings(t *testing.T) {
	workers, runs, now := evidenceFixture(t)
	linux, darwin, lint := workers[1], workers[2], workers[3]

	t.Run("off the critical path saves compute only", func(t *testing.T) {
		got, byJob := efficiencyWithFindings(t, workers, runs, now, wholeJobFinding(lint, "dependency-unaffected"))
		if !latencyIs(byJob[lint.ID], 0) || byJob[lint.ID].EstimatedSavings.RunnerSeconds != 30 {
			t.Fatalf("finding = %+v", byJob[lint.ID])
		}
		path := got.CriticalPath
		if path.Findings != 1 || path.MeasuredFindings != 1 || path.Runs != 1 || path.MeasuredRuns != 1 ||
			path.SavingsSeconds == nil || *path.SavingsSeconds != 0 || got.Waste.ProvablyAvoidable.RunnerSeconds != 30 {
			t.Fatalf("critical path = %+v", path)
		}
		// A job proven avoidable that does not shorten the run is a measured zero.
		recent := got.ExecutionPaths.Recent[0]
		if recent.CriticalPathSavingsSeconds == nil || *recent.CriticalPathSavingsSeconds != 0 {
			t.Fatalf("path = %+v", recent)
		}
	})

	t.Run("matrix legs shorten only down to the slowest remaining leg", func(t *testing.T) {
		got, byJob := efficiencyWithFindings(t, workers, runs, now, wholeJobFinding(darwin, "dependency-unaffected"))
		if !latencyIs(byJob[darwin.ID], 20) || *got.CriticalPath.SavingsSeconds != 20 {
			t.Fatalf("finding = %+v, path = %+v", byJob[darwin.ID], got.CriticalPath)
		}
		recent := got.ExecutionPaths.Recent[0]
		if recent.CriticalPathSavingsSeconds == nil || *recent.CriticalPathSavingsSeconds != 20 || len(recent.AvoidableJobIDs) != 0 {
			t.Fatalf("path = %+v", recent)
		}
	})

	t.Run("parallel jobs are removed together", func(t *testing.T) {
		got, byJob := efficiencyWithFindings(t, workers, runs, now,
			wholeJobFinding(linux, "dependency-unaffected"), wholeJobFinding(darwin, "dependency-unaffected"),
			wholeJobFinding(darwin, "duplicate-probe"))
		// Alone the legs save 0s and 20s; together they save 90s once, even
		// with two findings on one execution.
		if !latencyIs(byJob[linux.ID], 0) || *got.CriticalPath.SavingsSeconds != 90 ||
			got.CriticalPath.Findings != 3 || got.CriticalPath.MeasuredRuns != 1 {
			t.Fatalf("path = %+v", got.CriticalPath)
		}
	})

	t.Run("unmeasured findings keep their compute savings and say why", func(t *testing.T) {
		partial := wholeJobFinding(lint, "dependency-unaffected")
		partial.Interval.Start = partial.Interval.Start.Add(time.Second)
		for reason, tc := range map[string]struct {
			finding ciaudit.Finding
			runs    []store.CIWorkflowRun
		}{
			ciLatencyPartialJob:    {partial, runs},
			ciLatencyObsoleteRun:   {wholeJobFinding(lint, "superseded-validation"), runs},
			ciLatencyRunUnrecorded: {wholeJobFinding(lint, "dependency-unaffected"), nil},
			ciLatencyNoNeedsGraph: {wholeJobFinding(lint, "dependency-unaffected"),
				[]store.CIWorkflowRun{{Repository: lint.Repository, RunID: 500, Attempt: 1, Event: "pull_request"}}},
		} {
			got, byJob := efficiencyWithFindings(t, workers, tc.runs, now, tc.finding)
			finding := byJob[lint.ID]
			if finding.CriticalPathSavingsSeconds != nil || finding.CriticalPathUnavailable != reason || finding.EstimatedSavings == nil {
				t.Errorf("%s: finding = %+v", reason, finding)
			}
			path := got.CriticalPath
			if path.Findings != 1 || path.MeasuredFindings != 0 || path.Runs != 1 || path.MeasuredRuns != 0 ||
				path.SavingsSeconds != nil || !maps.Equal(path.Unmeasured, map[string]int{reason: 1}) {
				t.Errorf("%s: critical path = %+v", reason, path)
			}
		}
	})

	t.Run("an incomplete attempt is not measured", func(t *testing.T) {
		got, byJob := efficiencyWithFindings(t, workers[1:], runs, now, wholeJobFinding(lint, "dependency-unaffected"))
		if byJob[lint.ID].CriticalPathUnavailable != ciLatencyTimingIncomplete || got.CriticalPath.SavingsSeconds != nil {
			t.Fatalf("finding = %+v", byJob[lint.ID])
		}
	})

	t.Run("potential savings claim no latency", func(t *testing.T) {
		potential := wholeJobFinding(darwin, "duplicate-artifact-build")
		potential.Class = ciaudit.EvidenceHighConfidence
		got, byJob := efficiencyWithFindings(t, workers, runs, now, potential)
		if byJob[darwin.ID].CriticalPathSavingsSeconds != nil || byJob[darwin.ID].CriticalPathUnavailable != "" ||
			got.CriticalPath.Findings != 0 || got.CriticalPath.SavingsSeconds != nil {
			t.Fatalf("finding = %+v, path = %+v", byJob[darwin.ID], got.CriticalPath)
		}
	})
}

// Obsolete work is a property of the run attempt: once a newer run or a merge
// made it moot, no finding on it shortens a pipeline anyone waits for.
func TestCIEfficiencyObsoleteRunClaimsNoPipelineSavings(t *testing.T) {
	for _, detector := range []string{"post-merge-validation", "superseded-validation"} {
		t.Run(detector, func(t *testing.T) {
			workers, runs, now := evidenceFixture(t)
			plan, linux, darwin, lint := workers[0], workers[1], workers[2], workers[3]
			got, _ := efficiencyWithFindings(t, workers, runs, now,
				wholeJobFinding(linux, detector), wholeJobFinding(plan, detector),
				wholeJobFinding(darwin, "equivalent-validation"), wholeJobFinding(lint, "equivalent-validation"),
				// One execution can carry both kinds.
				wholeJobFinding(linux, "equivalent-validation"))
			path := got.CriticalPath
			if path.Findings != 5 || path.MeasuredFindings != 0 || path.MeasuredRuns != 0 || path.SavingsSeconds != nil ||
				!maps.Equal(path.Unmeasured, map[string]int{ciLatencyObsoleteRun: 5}) {
				t.Fatalf("critical path = %+v", path)
			}
			for _, finding := range got.Findings {
				if finding.CriticalPathSavingsSeconds != nil || finding.CriticalPathUnavailable != ciLatencyObsoleteRun {
					t.Fatalf("finding = %+v", finding)
				}
			}
			if recent := got.ExecutionPaths.Recent[0]; recent.CriticalPathSavingsSeconds != nil || len(recent.AvoidableJobIDs) != 0 {
				t.Fatalf("path = %+v", recent)
			}
		})
	}
}

// The saving comes from the darwin matrix leg, not from lint.
func TestCIEfficiencyPathNamesPartlyAvoidableJobs(t *testing.T) {
	workers, runs, now := evidenceFixture(t)
	got, _ := efficiencyWithFindings(t, workers, runs, now,
		wholeJobFinding(workers[2], "dependency-unaffected"), wholeJobFinding(workers[3], "dependency-unaffected"))
	recent := got.ExecutionPaths.Recent[0]
	if recent.CriticalPathSavingsSeconds == nil || *recent.CriticalPathSavingsSeconds != 20 ||
		!slices.Equal(recent.AvoidableJobIDs, []string{"lint"}) || !slices.Equal(recent.PartlyAvoidableJobIDs, []string{"test"}) {
		t.Fatalf("path = %+v", recent)
	}
}
