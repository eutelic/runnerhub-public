package api

import (
	"fmt"
	"maps"
	"math/rand/v2"
	"slices"
	"sort"
	"strings"

	"github.com/eutelic/runnerhub/internal/ciaudit"
	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/store"
)

const (
	// Below these sizes a difference between two groups says little.
	ciRealizedMinRuns       = 20
	ciRealizedMinSuperseded = 5
	// A claim needs a difference that at most 2.5% of random splits reach.
	ciRealizedMaxChance = 0.025
	// The splits of one report share a budget of drawn runs, which bounds the
	// time. The test stays valid with fewer splits; only the chance is coarser.
	ciRealizedMaxSplits = 9999
	ciRealizedMinSplits = 999
	ciRealizedDraws     = 20_000_000
)

// ciRealizedGroup is the measured part of the pull request runs of a workflow
// that ran with, or without, a cancelling concurrency group.
type ciRealizedGroup struct {
	Runs           int `json:"runs"`
	SupersededRuns int `json:"supersededRuns"`
	// ObsoleteRunnerSeconds is runner time used after a newer run started.
	ObsoleteRunnerSeconds float64 `json:"obsoleteRunnerSeconds"`
	branches              map[string]*ciRealizedBranch
}

// ciRealizedBranch holds the runs of one pull request branch in one group. They
// are not independent: only a branch with several runs can have superseded ones.
type ciRealizedBranch struct{ runs, seconds float64 }

func (g *ciRealizedGroup) add(run store.CIWorkflowRun, seconds float64) {
	g.Runs++
	g.ObsoleteRunnerSeconds += seconds
	name := run.HeadBranch
	if name == "" {
		name = fmt.Sprintf("run:%d/%d", run.RunID, run.Attempt)
	}
	if g.branches == nil {
		g.branches = map[string]*ciRealizedBranch{}
	}
	branch := g.branches[name]
	if branch == nil {
		branch = &ciRealizedBranch{}
		g.branches[name] = branch
	}
	branch.runs++
	branch.seconds += seconds
}

// sorted returns the branches in a fixed order, so that a report is repeatable.
func (g *ciRealizedGroup) sorted() []ciRealizedBranch {
	out := make([]ciRealizedBranch, 0, len(g.branches))
	for _, name := range slices.Sorted(maps.Keys(g.branches)) {
		out = append(out, *g.branches[name])
	}
	return out
}

// ciRealizedSavings compares runs from before and after a fix landed. The
// groups come from the workflow file at each run's own commit, so it does not
// matter whether the suggested patch or an equal change was made, and an open
// pull request with the old file counts as before.
type ciRealizedSavings struct {
	AdvisoryID   string          `json:"advisoryId"`
	DetectorID   string          `json:"detectorId"`
	WorkflowPath string          `json:"workflowPath"`
	Before       ciRealizedGroup `json:"before"`
	After        ciRealizedGroup `json:"after"`
	// SavingsPerRunSeconds is the fall in mean obsolete runner time per run.
	// Chance is the share of random splits of the same runs that show at least
	// this fall (a one-sided permutation test). Both are absent, and
	// Unavailable says why, when the runs do not support a claim.
	SavingsPerRunSeconds *float64 `json:"savingsPerRunSeconds,omitempty"`
	Chance               *float64 `json:"chance,omitempty"`
	Unavailable          string   `json:"unavailable,omitempty"`
}

// measureRealizedSavings reports every workflow whose newest analyzed file no
// longer has the missing-concurrency advisory that earlier runs in the window had.
func measureRealizedSavings(repository string, latest map[string]store.CIWorkflowRun, runs []store.CIWorkflowRun, workers []core.Worker, findings []ciEfficiencyFindingDetail) []ciRealizedSavings {
	measured := map[ciRunAttempt]bool{}
	for _, worker := range workers {
		if _, ok := ciaudit.ExecutionFromWorker(worker); ok {
			measured[ciRunAttempt{worker.WorkflowRunID, worker.WorkflowRunAttempt}] = true
		}
	}
	obsolete := map[ciRunAttempt]float64{}
	for _, finding := range findings {
		if finding.DetectorID == "superseded-validation" && finding.EstimatedSavings != nil {
			obsolete[ciRunAttempt{finding.WorkflowRunID, finding.WorkflowRunAttempt}] += finding.EstimatedSavings.RunnerSeconds
		}
	}
	byPath := map[string]*ciRealizedSavings{}
	for _, run := range runs {
		path, key := strings.TrimSpace(run.Path), ciRunAttempt{run.RunID, run.Attempt}
		newest, ok := latest[path]
		if !ok || !lacksOrCancels(newest) || concurrencyAdvisory(newest) != nil {
			continue
		}
		// The superseded detector evaluates only current ordinary validation.
		if run.Event != "pull_request" || !measured[key] || !lacksOrCancels(run) || run.Classification == nil ||
			run.ClassificationVersion != ciaudit.AnalyzerVersion || !run.Classification.Classified() || !run.Classification.OrdinaryValidation {
			continue
		}
		entry := byPath[path]
		if entry == nil {
			entry = &ciRealizedSavings{DetectorID: ciaudit.AdvisoryConcurrencyMissing, WorkflowPath: path}
			byPath[path] = entry
		}
		group := &entry.After
		if advisory := concurrencyAdvisory(run); advisory != nil {
			group = &entry.Before
			entry.AdvisoryID = ciaudit.AdvisoryID(repository, path, *advisory)
		}
		seconds, superseded := obsolete[key]
		group.add(run, seconds)
		if superseded {
			group.SupersededRuns++
		}
	}
	compared := 0
	for _, entry := range byPath {
		compared += entry.Before.Runs + entry.After.Runs
	}
	var out []ciRealizedSavings
	for _, entry := range byPath {
		if entry.Before.Runs > 0 {
			entry.conclude(realizedSplits(compared))
			out = append(out, *entry)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].WorkflowPath < out[j].WorkflowPath })
	return out
}

// lacksOrCancels reports whether the stored structure can place a run in one of
// the two groups.
func lacksOrCancels(run store.CIWorkflowRun) bool {
	return run.WorkflowStructure != nil && run.WorkflowStructure.Version == ciaudit.WorkflowStructureVersion &&
		run.WorkflowStructure.HasTrigger("pull_request")
}

func concurrencyAdvisory(run store.CIWorkflowRun) *ciaudit.WorkflowAdvisory {
	for i, advisory := range run.WorkflowStructure.Advisories {
		if advisory.DetectorID == ciaudit.AdvisoryConcurrencyMissing {
			return &run.WorkflowStructure.Advisories[i]
		}
	}
	return nil
}

// realizedSplits returns the number of splits for a report on that many runs.
func realizedSplits(runs int) int {
	return min(ciRealizedMaxSplits, max(ciRealizedMinSplits, ciRealizedDraws/max(1, runs)))
}

func (s *ciRealizedSavings) conclude(splits int) {
	if s.Before.Runs < ciRealizedMinRuns || s.After.Runs < ciRealizedMinRuns || s.Before.SupersededRuns < ciRealizedMinSuperseded {
		s.Unavailable = fmt.Sprintf("too few runs: a comparison needs %d runs on each side and %d superseded runs before the change",
			ciRealizedMinRuns, ciRealizedMinSuperseded)
		return
	}
	saved := s.Before.ObsoleteRunnerSeconds/float64(s.Before.Runs) - s.After.ObsoleteRunnerSeconds/float64(s.After.Runs)
	chance, ok := chanceOfFall(s.Before.sorted(), s.After.sorted(), saved, splits)
	if !ok {
		s.Unavailable = "the difference is within the normal variation between runs"
		return
	}
	s.SavingsPerRunSeconds, s.Chance = &saved, &chance
}

// chanceOfFall is a permutation test. If the change did nothing, every split of
// the branches into groups of these sizes is equally likely, however rare
// superseded runs are and however unequal the groups. A variance estimated from
// the runs has no such guarantee: it is zero for a small group without a
// superseded run. ok is false when the chance is above the limit.
func chanceOfFall(before, after []ciRealizedBranch, saved float64, splits int) (chance float64, ok bool) {
	if saved <= 0 {
		return 0, false
	}
	all := slices.Concat(before, after)
	var total ciRealizedBranch
	for _, branch := range all {
		total.runs += branch.runs
		total.seconds += branch.seconds
	}
	// Drawing the smaller group is enough to know both.
	drawn, sign := len(after), 1.0
	if len(before) < len(after) {
		drawn, sign = len(before), -1.0
	}
	// A fixed seed gives the same answer for the same runs.
	random := rand.New(rand.NewPCG(1, 2)) // #nosec G404 -- sampling, not a secret.
	reached, allowed := 1, int(ciRealizedMaxChance*float64(splits+1))
	for range splits {
		var group ciRealizedBranch
		for i := range drawn {
			j := i + random.IntN(len(all)-i)
			all[i], all[j] = all[j], all[i]
			group.runs += all[i].runs
			group.seconds += all[i].seconds
		}
		// The tolerance keeps rounding from hiding an equal split.
		rest := (total.seconds - group.seconds) / (total.runs - group.runs)
		if sign*(rest-group.seconds/group.runs) >= saved*(1-1e-9) {
			if reached++; reached > allowed {
				return 0, false
			}
		}
	}
	return float64(reached) / float64(splits+1), true
}

// linkFindingPatches points superseded pull request findings at the patch of
// their workflow's advisory. Other findings say why they have none.
func linkFindingPatches(findings []ciEfficiencyFindingDetail, advisories []ciEfficiencyAdvisory, runs []store.CIWorkflowRun) {
	byRun := make(map[ciRunAttempt]store.CIWorkflowRun, len(runs))
	for _, run := range runs {
		byRun[ciRunAttempt{run.RunID, run.Attempt}] = run
	}
	byPath := map[string]ciEfficiencyAdvisory{}
	for _, advisory := range advisories {
		if advisory.DetectorID == ciaudit.AdvisoryConcurrencyMissing {
			byPath[advisory.WorkflowPath] = advisory
		}
	}
	for i := range findings {
		finding := &findings[i]
		run := byRun[ciRunAttempt{finding.WorkflowRunID, finding.WorkflowRunAttempt}]
		advisory, open := byPath[strings.TrimSpace(run.Path)]
		switch {
		case finding.DetectorID != "superseded-validation":
			finding.PatchUnavailable = "RunnerHub has no patch for this type of finding"
		case run.Event != "pull_request":
			finding.PatchUnavailable = "cancelling runs of a branch can be wrong, so there is a patch only for pull request runs"
		case !open:
			finding.PatchUnavailable = "the newest analyzed workflow file has no missing concurrency setting"
		case advisory.Patch == nil:
			finding.PatchUnavailable = advisory.PatchUnavailable
		default:
			finding.PatchAdvisoryID = advisory.ID
		}
	}
}
