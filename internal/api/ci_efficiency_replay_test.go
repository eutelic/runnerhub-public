package api

import (
	"math"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/ciaudit"
	"github.com/eutelic/runnerhub/internal/core"
)

func TestCIEfficiencyReplayBeyondFindingsLookback(t *testing.T) {
	const day = 24 * time.Hour
	workers, runs, now := evidenceFixture(t)
	// The four recent jobs consumed 260 runner seconds. Both matrix legs
	// were evaluated, but only the 100-second Linux leg was avoidable.
	runs[0].OptimizerCoverage = map[string]core.CIOptimizerCoverage{
		"w-linux": core.CIOptimizerGo, "w-darwin": core.CIOptimizerGo,
	}
	linux := workers[1]
	findings := []ciaudit.Finding{{
		JobID: linux.ID, DetectorID: "dependency-unaffected", Class: ciaudit.EvidenceDependencyProven,
		AnalysisVersion: ciaudit.AnalyzerVersion,
		Interval:        ciaudit.Interval{Start: linux.StartedAt, End: linux.CompletedAt},
	}}
	// Older execution history survives without run metadata or receipts.
	start := now.Add(-20 * day)
	workers = append(workers, core.Worker{
		ID: "historical", Repository: linux.Repository, WorkflowRunID: 300, WorkflowRunAttempt: 1,
		StartedAt: start, CompletedAt: start.Add(140 * time.Second),
	})
	analyzer := ciEfficiencyAnalyzerStatus{State: "healthy", LastSuccessAt: &now}
	for _, tc := range []struct {
		name     string
		window   time.Duration
		jobs     int
		seconds  float64
		complete bool
	}{
		{"7d", 7 * day, 4, 260, true},
		{"30d", 30 * day, 5, 400, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := summarizeCIEfficiencyAtWithAnalyzer(linux.Repository, tc.name, tc.window, now, workers, nil, findings, true, analyzer, 7*day)
			attachWorkflowEvidence(&got, runs, runs, workers)
			c := got.Coverage
			if got.Jobs != tc.jobs || c.ExecutionJobs != tc.jobs || got.Execution.RunnerSeconds != tc.seconds {
				t.Fatalf("jobs=%d ledger jobs=%d runner seconds=%v", got.Jobs, c.ExecutionJobs, got.Execution.RunnerSeconds)
			}
			if g := c.Optimizer["go-dependencies"]; g.ObservedJobs != tc.jobs || g.CoveredJobs != 2 || g.InsufficientEvidenceJobs != tc.jobs-2 || g.InsufficientReason == "" {
				t.Errorf("Go coverage = %+v", g)
			}
			if got.Waste.ProvablyAvoidable.RunnerSeconds != 100 || math.Abs(got.Waste.ProvablyAvoidablePercent-(100/tc.seconds)*100) > 1e-9 {
				t.Errorf("waste = %+v", got.Waste)
			}
			if c.AnalysisWindowComplete != tc.complete || c.FindingsWindowStart == nil || !c.FindingsWindowStart.Equal(now.Add(-7*day)) {
				t.Errorf("findings coverage = %+v", c)
			}
			if !tc.complete && (!hasGap(c.Gaps, ciGapWorkflowMetadataMissing) || !strings.Contains(c.Detail, "zero findings does not imply zero avoidable work")) {
				t.Errorf("unassessed history must remain explicit: %+v", c)
			}
		})
	}
}

func TestCIEfficiencyReplayExcludesSupersededFindings(t *testing.T) {
	workers, runs, now := evidenceFixture(t)
	var findings []ciaudit.Finding
	for _, worker := range workers[1:3] {
		findings = append(findings, ciaudit.Finding{
			JobID: worker.ID, DetectorID: "equivalent-validation", Class: ciaudit.EvidenceInputEquivalent,
			AnalysisVersion: "ci-efficiency-v1",
			Interval:        ciaudit.Interval{Start: worker.StartedAt, End: worker.CompletedAt},
		})
	}
	findings[0].AnalysisVersion = ciaudit.AnalyzerVersion
	got := summarizeCIEfficiencyAt(workers[0].Repository, "7d", 7*24*time.Hour, now, workers, nil, findings, true)
	attachWorkflowEvidence(&got, runs, runs, workers)
	if got.Waste.Findings != 1 || len(got.Findings) != 1 || got.Waste.ProvablyAvoidable.RunnerSeconds != 100 {
		t.Fatalf("stale finding counted: %+v", got.Waste)
	}
	if got.ExecutionPaths.Recent[0].CriticalPathSavingsSeconds != nil {
		t.Fatal("a stale matrix leg must not establish critical path savings")
	}
}

func TestCIEfficiencyReplayUsesOneObservationPerWorker(t *testing.T) {
	workers, _, now := evidenceFixture(t)
	job := workers[1]
	job.QueuedAt = job.StartedAt.Add(-5 * time.Second)
	earlier := job
	earlier.CompletedAt = earlier.CompletedAt.Add(-10 * time.Second)
	earlier.QueuedAt = time.Time{}
	for _, history := range [][]core.Worker{{earlier, job, job}, {job, job, earlier}} {
		got := summarizeCIEfficiencyAt(job.Repository, "7d", 7*24*time.Hour, now, history, nil, nil, true)
		if got.Jobs != 1 || got.Coverage.ExecutionJobs != 1 || got.Queue.Overall.Samples != 1 ||
			got.Coverage.ValidationPendingJobs != 1 || got.Execution.RunnerSeconds != 100 {
			t.Fatalf("jobs=%d coverage=%d queue=%d pending=%d seconds=%v", got.Jobs, got.Coverage.ExecutionJobs, got.Queue.Overall.Samples, got.Coverage.ValidationPendingJobs, got.Execution.RunnerSeconds)
		}
	}
}

func TestPriorClassifierCannotEstablishConfirmedSavings(t *testing.T) {
	for _, id := range []string{"post-merge-validation", "superseded-validation", "stale-snapshot-publication"} {
		old := ciaudit.Finding{DetectorID: id, Class: ciaudit.EvidenceConfirmed, AnalysisVersion: "ci-efficiency-v2"}
		if got := currentAnalyzerFindings([]ciaudit.Finding{old}); len(got) != 0 {
			t.Fatalf("replayed %s: %+v", id, got)
		}
	}
}

func TestCurrentAnalyzerFindingsConflictVeto(t *testing.T) {
	base := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	interval := func(startMinute, endMinute int) ciaudit.Interval {
		return ciaudit.Interval{Start: base.Add(time.Duration(startMinute) * time.Minute), End: base.Add(time.Duration(endMinute) * time.Minute)}
	}
	finding := func(version, job, detector string, class ciaudit.EvidenceClass, in ciaudit.Interval) ciaudit.Finding {
		return ciaudit.Finding{JobID: job, DetectorID: detector, Class: class, AnalysisVersion: version, Interval: in}
	}
	const old = "ci-efficiency-v2"
	current := ciaudit.AnalyzerVersion
	for _, tc := range []struct {
		name     string
		findings []ciaudit.Finding
		want     []ciaudit.Finding
	}{
		{
			name: "conflicting intervals veto the current finding",
			findings: []ciaudit.Finding{
				finding(old, "job", "post-merge-validation", ciaudit.EvidenceConfirmed, interval(1, 5)),
				finding(current, "job", "post-merge-validation", ciaudit.EvidenceConfirmed, interval(2, 5)),
			},
		},
		{
			name: "conflicting intervals veto regardless of order",
			findings: []ciaudit.Finding{
				finding(current, "job", "post-merge-validation", ciaudit.EvidenceConfirmed, interval(2, 5)),
				finding(old, "job", "post-merge-validation", ciaudit.EvidenceConfirmed, interval(1, 5)),
			},
		},
		{
			name: "equal intervals keep only the current finding",
			findings: []ciaudit.Finding{
				finding(old, "job", "post-merge-validation", ciaudit.EvidenceConfirmed, interval(1, 5)),
				finding(current, "job", "post-merge-validation", ciaudit.EvidenceConfirmed, interval(1, 5)),
			},
			want: []ciaudit.Finding{finding(current, "job", "post-merge-validation", ciaudit.EvidenceConfirmed, interval(1, 5))},
		},
		{
			name: "other job or detector is not vetoed",
			findings: []ciaudit.Finding{
				finding(old, "job", "post-merge-validation", ciaudit.EvidenceConfirmed, interval(1, 5)),
				finding(current, "other", "post-merge-validation", ciaudit.EvidenceConfirmed, interval(2, 5)),
				finding(current, "job", "superseded-validation", ciaudit.EvidenceConfirmed, interval(2, 5)),
			},
			want: []ciaudit.Finding{
				finding(current, "other", "post-merge-validation", ciaudit.EvidenceConfirmed, interval(2, 5)),
				finding(current, "job", "superseded-validation", ciaudit.EvidenceConfirmed, interval(2, 5)),
			},
		},
		{
			name: "unconfirmed old finding cannot veto",
			findings: []ciaudit.Finding{
				finding(old, "job", "dependency-unaffected", ciaudit.EvidenceDependencyProven, interval(1, 5)),
				finding(current, "job", "dependency-unaffected", ciaudit.EvidenceConfirmed, interval(2, 5)),
			},
			want: []ciaudit.Finding{finding(current, "job", "dependency-unaffected", ciaudit.EvidenceConfirmed, interval(2, 5))},
		},
		{
			name: "retired detector is dropped even at the current version",
			findings: []ciaudit.Finding{
				finding(current, "job", "stale-snapshot-publication", ciaudit.EvidenceConfirmed, interval(1, 5)),
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := currentAnalyzerFindings(tc.findings)
			if len(got) != len(tc.want) {
				t.Fatalf("got %+v want %+v", got, tc.want)
			}
			for i := range got {
				if !reflect.DeepEqual(got[i], tc.want[i]) {
					t.Fatalf("got %+v want %+v", got, tc.want)
				}
			}
		})
	}
}
