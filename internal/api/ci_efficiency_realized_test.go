package api

import (
	"fmt"
	"math/rand/v2"
	"strings"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/ciaudit"
	"github.com/eutelic/runnerhub/internal/ciaudit/workflowparser"
	"github.com/eutelic/runnerhub/internal/ciaudit/workflowpatch"
	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/store"
)

const (
	realizedJobs   = "jobs:\n  test:\n    runs-on: runnerhub\n    steps:\n      - uses: actions/checkout@3d3c42e5aac5ba805825da76410c181273ba90b1\n      - run: go test ./...\n"
	realizedBefore = "on: [pull_request, push]\n" + realizedJobs
	realizedAfter  = "on: [pull_request, push]\nconcurrency: {group: 'pr-${{ github.ref }}', cancel-in-progress: true}\n" + realizedJobs
)

type realizedFixture struct {
	t        *testing.T
	now      time.Time
	workers  []core.Worker
	runs     []store.CIWorkflowRun
	findings []ciaudit.Finding
}

// add records pull request runs of one job. A positive obsolete value makes
// every third run superseded for about that long.
func (f *realizedFixture) add(source string, count int, obsolete time.Duration) {
	f.t.Helper()
	structure, err := workflowparser.AnalyzeStructure([]byte(source))
	if err != nil {
		f.t.Fatal(err)
	}
	classification, err := workflowparser.ClassifyWorkflow([]byte(source))
	if err != nil || !classification.OrdinaryValidation {
		f.t.Fatalf("classification = %+v, %v", classification, err)
	}
	for range count {
		n := len(f.runs) + 1
		start := f.now.Add(-20*24*time.Hour + time.Duration(n)*time.Hour)
		id := fmt.Sprintf("job-%d", n)
		f.runs = append(f.runs, store.CIWorkflowRun{Repository: "acme/app", RunID: int64(n), Attempt: 1, Path: ".github/workflows/ci.yml",
			Event: "pull_request", HeadSHA: "abc", CreatedAt: start, WorkflowStructure: &structure,
			Classification: &classification, ClassificationVersion: ciaudit.AnalyzerVersion})
		end := start.Add(10 * time.Minute)
		f.workers = append(f.workers, core.Worker{ID: id, Repository: "acme/app", WorkflowRunID: int64(n), WorkflowRunAttempt: 1,
			JobID: fmt.Sprint(n), JobName: "test", StartedAt: start, CompletedAt: end})
		if obsolete > 0 && n%3 == 0 {
			f.findings = append(f.findings, ciaudit.Finding{JobID: id, DetectorID: "superseded-validation", Class: ciaudit.EvidenceConfirmed,
				AnalysisVersion: ciaudit.AnalyzerVersion, Interval: ciaudit.Interval{Start: end.Add(-obsolete - time.Duration(n)*time.Second), End: end}})
		}
	}
}

func (f *realizedFixture) response() ciEfficiencyResponse {
	response := summarizeCIEfficiencyAt("acme/app", "30d", 30*24*time.Hour, f.now, f.workers, nil, f.findings, true)
	attachWorkflowEvidence(&response, f.runs, f.runs, f.workers)
	return response
}

func newRealizedFixture(t *testing.T) *realizedFixture {
	return &realizedFixture{t: t, now: time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC)}
}

func TestRealizedSavingsAfterAnEqualChange(t *testing.T) {
	f := newRealizedFixture(t)
	f.add(realizedBefore, 30, 5*time.Minute)
	f.add(realizedAfter, 30, 0)
	// A branch with the old file still counts as before, though it ran later.
	f.add(realizedBefore, 1, 0)
	f.add(realizedAfter, 1, 0)
	got := f.response().Realized
	if len(got) != 1 {
		t.Fatalf("realized = %+v", got)
	}
	entry := got[0]
	if entry.Before.Runs != 31 || entry.Before.SupersededRuns != 10 || entry.After.Runs != 31 || entry.After.SupersededRuns != 0 {
		t.Errorf("groups = %+v / %+v", entry.Before, entry.After)
	}
	// Ten runs wasted 300 s plus 3, 6 ... 30 s: 3165 s over 31 runs.
	if entry.Before.ObsoleteRunnerSeconds != 3165 || entry.SavingsPerRunSeconds == nil || int(*entry.SavingsPerRunSeconds) != 102 ||
		entry.Chance == nil || *entry.Chance > 0.01 || entry.Unavailable != "" {
		t.Errorf("entry = %+v", entry)
	}
	if !strings.HasPrefix(entry.AdvisoryID, "cia-") {
		t.Errorf("advisory = %q", entry.AdvisoryID)
	}
}

func TestRealizedSavingsMakesNoWeakClaim(t *testing.T) {
	for _, tc := range []struct {
		name   string
		build  func(*realizedFixture)
		listed bool
		reason string
	}{
		{"small sample after", func(f *realizedFixture) {
			f.add(realizedBefore, 30, 5*time.Minute)
			f.add(realizedAfter, 19, 0)
		}, true, "too few runs"},
		{"nothing superseded before", func(f *realizedFixture) { f.add(realizedBefore, 30, 0); f.add(realizedAfter, 30, 0) }, true, "too few runs"},
		{"no improvement", func(f *realizedFixture) {
			f.add(realizedBefore, 30, 2*time.Minute)
			f.add(realizedAfter, 30, 2*time.Minute)
		}, true, "normal variation"},
		{"unclassified runs do not count", func(f *realizedFixture) {
			f.add(realizedBefore, 30, 5*time.Minute)
			f.add(realizedAfter, 30, 0)
			for i := range f.runs[30:59] {
				f.runs[30+i].Classification = nil
			}
		}, true, "too few runs"},
		{"not landed", func(f *realizedFixture) {
			f.add(realizedAfter, 30, 0)
			f.add(realizedBefore, 30, 5*time.Minute)
		}, false, ""},
		{"never missing", func(f *realizedFixture) { f.add(realizedAfter, 60, 0) }, false, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRealizedFixture(t)
			tc.build(f)
			got := f.response().Realized
			if !tc.listed {
				if len(got) != 0 {
					t.Fatalf("realized = %+v", got)
				}
				return
			}
			if len(got) != 1 || got[0].SavingsPerRunSeconds != nil || !strings.Contains(got[0].Unavailable, tc.reason) {
				t.Fatalf("realized = %+v, want reason %q", got, tc.reason)
			}
		})
	}
}

// simulateRealized counts how often random runs lead to a claim. A superseded
// run wastes between one and ten minutes. Each branch has perBranch runs, which
// are all superseded or all not.
func simulateRealized(random *rand.Rand, trials, before, after, perBranch int, rateBefore, rateAfter float64) int {
	claims, id := 0, int64(0)
	fill := func(group *ciRealizedGroup, runs int, rate float64) {
		superseded := false
		for i := range runs {
			id++
			if i%perBranch == 0 {
				superseded = random.Float64() < rate
			}
			run, seconds := store.CIWorkflowRun{RunID: id, HeadBranch: fmt.Sprint(id - int64(i%perBranch))}, 0.0
			if superseded {
				seconds = 60 + 540*random.Float64()
				group.SupersededRuns++
			}
			group.add(run, seconds)
		}
	}
	for range trials {
		var entry ciRealizedSavings
		fill(&entry.Before, before, rateBefore)
		fill(&entry.After, after, rateAfter)
		entry.conclude(realizedSplits(before + after))
		if entry.SavingsPerRunSeconds != nil {
			claims++
		}
	}
	return claims
}

func TestRealizedSavingsRarelyClaimAnEffectThatIsNotThere(t *testing.T) {
	const trials = 1000
	random := rand.New(rand.NewPCG(199, 573)) // #nosec G404 -- a repeatable simulation.
	for _, sizes := range [][2]int{{20, 20}, {60, 20}, {200, 20}, {200, 60}} {
		for _, rate := range []float64{0.10, 0.15, 0.25} {
			for _, perBranch := range []int{1, 4} {
				claims := simulateRealized(random, trials, sizes[0], sizes[1], perBranch, rate, rate)
				t.Logf("%d before, %d after, %.0f%% superseded, %d per branch: %.1f%% false claims", sizes[0], sizes[1], 100*rate, perBranch, 100*float64(claims)/trials)
				// 2.5% are expected at most. Chance alone passes 4% about once in 700.
				if claims > trials*4/100 {
					t.Errorf("%d false claims in %d trials", claims, trials)
				}
			}
		}
	}
}

func TestRealizedSavingsFindARealEffect(t *testing.T) {
	const trials = 200
	random := rand.New(rand.NewPCG(199, 573)) // #nosec G404 -- a repeatable simulation.
	for _, tc := range []struct {
		before, after int
		rate          float64
	}{{60, 40, 0.25}, {200, 60, 0.15}, {200, 100, 0.10}} {
		claims := simulateRealized(random, trials, tc.before, tc.after, 1, tc.rate, 0)
		t.Logf("%d before, %d after, %.0f%% superseded before and none after: found in %d%%", tc.before, tc.after, 100*tc.rate, 100*claims/trials)
		if claims < trials*8/10 {
			t.Errorf("found %d of %d real savings", claims, trials)
		}
	}
}

func TestRealizedSavingsStayFastForManyRuns(t *testing.T) {
	for runs, want := range map[int]int{0: 9999, 2000: 9999, 5000: 4000, 1_000_000: 999} {
		if got := realizedSplits(runs); got != want {
			t.Errorf("%d runs: %d splits, want %d", runs, got, want)
		}
	}
	random := rand.New(rand.NewPCG(199, 573)) // #nosec G404 -- a repeatable simulation.
	started := time.Now()
	if claims := simulateRealized(random, 1, 50_000, 50_000, 1, 0.25, 0.10); claims != 1 {
		t.Error("a large real saving was not found")
	}
	t.Logf("50,000 branches on each side took %s", time.Since(started))
	// The split counts above bound the work. This only catches a runaway: the race
	// detector on a busy machine alone can take 15 seconds.
	if took := time.Since(started); took > time.Minute {
		t.Errorf("took %s", took)
	}
}

func TestFindingsPointAtTheirWorkflowPatch(t *testing.T) {
	f := newRealizedFixture(t)
	f.add(realizedBefore, 6, time.Minute)
	withPatch, err := workflowparser.AnalyzeStructure([]byte(realizedBefore))
	if err != nil {
		t.Fatal(err)
	}
	workflowpatch.Attach(&withPatch, ".github/workflows/ci.yml", []byte(realizedBefore), "f")
	if reason := withPatch.Advisories[0].PatchUnavailable; !strings.Contains(reason, "blob ID") {
		t.Fatalf("reason = %q", reason)
	}
	// Runs analyzed by an older version have neither a patch nor a reason.
	response := f.response()
	if response.Advisories[0].Patch != nil || !strings.Contains(response.Advisories[0].PatchUnavailable, "before RunnerHub wrote patches") {
		t.Errorf("advisory = %+v", response.Advisories[0])
	}
	withPatch.Advisories[0].Patch, withPatch.Advisories[0].PatchUnavailable = &ciaudit.WorkflowPatch{Diff: "diff"}, ""
	f.runs[5].WorkflowStructure = &withPatch
	f.runs[2].Event = "push"
	f.findings = append(f.findings, ciaudit.Finding{JobID: "job-1", DetectorID: "equivalent-validation", Class: ciaudit.EvidenceInputEquivalent,
		AnalysisVersion: ciaudit.AnalyzerVersion, Interval: f.findings[0].Interval})
	response = f.response()
	advisory := response.Advisories[0]
	if advisory.Patch == nil || advisory.PatchUnavailable != "" {
		t.Fatalf("advisory = %+v", advisory)
	}
	for _, finding := range response.Findings {
		switch finding.JobID {
		case "job-6":
			if finding.PatchAdvisoryID != advisory.ID || finding.PatchUnavailable != "" {
				t.Errorf("superseded pull request finding = %+v", finding)
			}
		default:
			if finding.PatchAdvisoryID != "" || finding.PatchUnavailable == "" {
				t.Errorf("finding without a patch = %+v", finding)
			}
		}
	}
}
