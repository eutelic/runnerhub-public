package ciaudit

import (
	"reflect"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/core"
)

func TestFindingSavingsOnlyCountsSupportedEvidence(t *testing.T) {
	start := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	job := JobExecution{ID: "w1", StartedAt: start, CompletedAt: start.Add(100 * time.Second),
		Resources: core.Resources{CPUMillis: 2000, MemoryBytes: 1 << 30}}
	cases := []struct {
		name     string
		class    EvidenceClass
		interval Interval
		seconds  float64
		kind     string
		severity string
	}{
		{name: "confirmed tail", class: EvidenceConfirmed, interval: Interval{start.Add(60 * time.Second), start.Add(100 * time.Second)}, seconds: 40, kind: "provable", severity: SeverityHigh},
		{name: "interval clipped to execution", class: EvidenceInputEquivalent, interval: Interval{start.Add(-time.Hour), start.Add(time.Hour)}, seconds: 100, kind: "provable", severity: SeverityHigh},
		{name: "high confidence is potential", class: EvidenceHighConfidence, interval: Interval{start, start.Add(10 * time.Second)}, seconds: 10, kind: "potential", severity: SeverityMedium},
		{name: "heuristic never counts", class: EvidenceHeuristic, interval: Interval{start, start.Add(10 * time.Second)}, severity: SeverityLow},
		{name: "unknown never counts", class: EvidenceUnknown, interval: Interval{start, start.Add(10 * time.Second)}, severity: SeverityInfo},
		{name: "no overlap", class: EvidenceConfirmed, interval: Interval{start.Add(-time.Hour), start.Add(-time.Minute)}, kind: "provable", severity: SeverityHigh},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			finding := Finding{JobID: "w1", DetectorID: "d", Class: tc.class, AnalysisVersion: AnalyzerVersion, Interval: tc.interval}
			totals, ok := FindingSavings(job, finding)
			if ok != (tc.seconds > 0) || totals.RunnerSeconds != tc.seconds {
				t.Fatalf("savings=%+v ok=%v want %v seconds", totals, ok, tc.seconds)
			}
			if ok && totals.AllocatedCPUSeconds != tc.seconds*2 {
				t.Fatalf("cpu seconds=%v", totals.AllocatedCPUSeconds)
			}
			if SavingsKind(tc.class) != tc.kind || SeverityForClass(tc.class) != tc.severity {
				t.Fatalf("kind=%q severity=%q", SavingsKind(tc.class), SeverityForClass(tc.class))
			}
		})
	}
	other := Finding{JobID: "w2", Class: EvidenceConfirmed, Interval: Interval{start, start.Add(time.Second)}}
	if _, ok := FindingSavings(job, other); ok {
		t.Fatal("finding for another job was measured")
	}
}

func TestFindingAndAdvisoryIDsAreStable(t *testing.T) {
	finding := Finding{JobID: "w1", DetectorID: "superseded-validation", AnalysisVersion: AnalyzerVersion}
	a := FindingID("Eutelic/RunnerHub", finding)
	finding.Evidence = []string{"changed evidence does not change identity"}
	if b := FindingID("eutelic/runnerhub", finding); a != b || len(a) != 20 {
		t.Fatalf("ids differ or malformed: %q %q", a, b)
	}
	finding.DetectorID = "post-merge-validation"
	if FindingID("eutelic/runnerhub", finding) == a {
		t.Fatal("different detector produced the same id")
	}
	advisory := WorkflowAdvisory{DetectorID: AdvisorySetupCacheDisabled, JobID: "core", Subject: "actions/setup-go"}
	x := AdvisoryID("eutelic/runnerhub", ".github/workflows/ci.yml", advisory)
	advisory.Evidence = []string{"step 3"}
	if y := AdvisoryID("EUTELIC/runnerhub", ".github/workflows/ci.yml", advisory); x != y {
		t.Fatalf("advisory id changed: %q %q", x, y)
	}
}

func TestMatchExecutionGraph(t *testing.T) {
	graph := []WorkflowTimingJob{
		{ID: "plan", Name: "plan"},
		{ID: "build", Name: "build", Needs: []string{"plan"}, Expansions: 2},
		{ID: "publish", Name: "Publish", Needs: []string{"build"}},
	}
	cases := []struct {
		name      string
		durations map[string]float64
		ok        bool
		want      map[string]float64
	}{
		{name: "matrix node takes slowest expansion", ok: true,
			durations: map[string]float64{"plan": 5, "build (darwin)": 30, "build (windows)": 50, "Publish": 10},
			want:      map[string]float64{"plan": 5, "build": 50, "publish": 10}},
		{name: "missing matrix expansion",
			durations: map[string]float64{"plan": 5, "build (darwin)": 30, "Publish": 10}},
		{name: "extra matrix expansion",
			durations: map[string]float64{"plan": 5, "build (a)": 1, "build (b)": 1, "build (c)": 1, "Publish": 10}},
		{name: "unmatched job",
			durations: map[string]float64{"plan": 5, "build (a)": 1, "build (b)": 1, "Publish": 10, "surprise": 1}},
		{name: "matrix name without values is not an expansion",
			durations: map[string]float64{"plan": 5, "build": 1, "build (b)": 1, "Publish": 10}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			jobs, nodes, ok := MatchExecutionGraph(graph, tc.durations)
			if ok != tc.ok {
				t.Fatalf("ok=%v want %v (jobs=%+v)", ok, tc.ok, jobs)
			}
			if !ok {
				return
			}
			got := map[string]float64{}
			for _, job := range jobs {
				got[job.ID] = job.DurationSeconds
			}
			if !reflect.DeepEqual(got, tc.want) || nodes["build (windows)"] != "build" {
				t.Fatalf("durations=%v nodes=%v", got, nodes)
			}
			report, err := AnalyzeCriticalPath(jobs, map[string]bool{"build": true})
			if err != nil || report.TotalSeconds != 65 || report.PotentialSavingsSeconds != 50 {
				t.Fatalf("critical path=%+v err=%v", report, err)
			}
		})
	}
}

func TestAttemptJobDurationsFailsClosed(t *testing.T) {
	start := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	ok := core.Worker{JobID: "1", JobName: "a", JobResult: "success", StartedAt: start, CompletedAt: start.Add(time.Minute)}
	cases := map[string]func(core.Worker) core.Worker{
		"cancelled":     func(w core.Worker) core.Worker { w.JobResult = "cancelled"; return w },
		"no job id":     func(w core.Worker) core.Worker { w.JobID = ""; return w },
		"not completed": func(w core.Worker) core.Worker { w.CompletedAt = time.Time{}; return w },
	}
	if got, valid := AttemptJobDurations([]core.Worker{ok}); !valid || got["a"] != 60 {
		t.Fatalf("valid attempt rejected: %v", got)
	}
	for name, mutate := range cases {
		if _, valid := AttemptJobDurations([]core.Worker{mutate(ok)}); valid {
			t.Fatalf("%s attempt was accepted", name)
		}
	}
}
