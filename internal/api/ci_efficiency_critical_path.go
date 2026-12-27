package api

import (
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/eutelic/runnerhub/internal/ciaudit"
	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/store"
)

// Reasons why a provably avoidable finding has no pipeline latency figure.
// Its compute savings stay valid; only the critical path effect is unknown
// or not claimed.
const (
	ciLatencyPartialJob       = "finding-covers-part-of-job"
	ciLatencyObsoleteRun      = "obsolete-run"
	ciLatencyRunUnrecorded    = "workflow-run-not-recorded"
	ciLatencyNoNeedsGraph     = "no-verified-needs-graph"
	ciLatencyTimingIncomplete = "incomplete-job-timing"
)

// ciEfficiencyCriticalPath is the critical path effect of the provably avoidable
// findings, reported apart from their compute savings. SavingsSeconds sums,
// over measured run attempts, how much shorter each attempt's execution
// critical path would be with all of its avoidable executions removed
// together. Per-finding figures therefore do not add up to it: two parallel
// jobs can each save nothing alone and still shorten the run together.
type ciEfficiencyCriticalPath struct {
	Findings         int `json:"findings"`
	MeasuredFindings int `json:"measuredFindings"`
	// Runs counts run attempts that contain at least one such finding.
	Runs           int            `json:"runs"`
	MeasuredRuns   int            `json:"measuredRuns"`
	SavingsSeconds *float64       `json:"savingsSeconds,omitempty"`
	Unmeasured     map[string]int `json:"unmeasured,omitempty"`
}

type ciRunAttempt struct {
	runID   int64
	attempt int
}

// ciRunTiming is one run attempt's measured needs graph. It exists only when
// the stored graph and path agree with the current job ledger.
type ciRunTiming struct {
	jobs      []ciaudit.CriticalJob
	nodeByID  map[string]string
	durations map[string]float64
	seconds   float64
}

// ciRunTimings measures run attempts on demand. Workers are grouped by run
// once so that each attempt only inspects its own run.
type ciRunTimings struct {
	runs    map[ciRunAttempt]store.CIWorkflowRun
	workers map[int64][]core.Worker
	cache   map[ciRunAttempt]*ciRunTiming
	reasons map[ciRunAttempt]string
}

func newCIRunTimings(runs []store.CIWorkflowRun, workers []core.Worker) *ciRunTimings {
	timings := &ciRunTimings{
		runs:    make(map[ciRunAttempt]store.CIWorkflowRun, len(runs)),
		workers: map[int64][]core.Worker{},
		cache:   map[ciRunAttempt]*ciRunTiming{},
		reasons: map[ciRunAttempt]string{},
	}
	for _, run := range runs {
		timings.runs[ciRunAttempt{run.RunID, run.Attempt}] = run
	}
	for _, worker := range workers {
		timings.workers[worker.WorkflowRunID] = append(timings.workers[worker.WorkflowRunID], worker)
	}
	return timings
}

// get returns the attempt's timing, or the reason it cannot be measured.
func (t *ciRunTimings) get(key ciRunAttempt) (*ciRunTiming, string) {
	if timing, ok := t.cache[key]; ok {
		return timing, t.reasons[key]
	}
	var timing *ciRunTiming
	var reason string
	if run, ok := t.runs[key]; ok {
		timing, reason = measureRunTiming(run, t.workers[key.runID])
	} else {
		reason = ciLatencyRunUnrecorded
	}
	t.cache[key], t.reasons[key] = timing, reason
	return timing, reason
}

// measureRunTiming joins an attempt's stored needs graph to its job ledger.
// runWorkers holds every known execution of the run, across attempts.
func measureRunTiming(run store.CIWorkflowRun, runWorkers []core.Worker) (*ciRunTiming, string) {
	if len(run.ExecutionGraph) == 0 || run.ExecutionPath == nil {
		return nil, ciLatencyNoNeedsGraph
	}
	// Retry metadata may arrive after the path was persisted. As in the
	// reconciler, even an incomplete retry can claim a measured REST job.
	var attempt []core.Worker
	otherJobs := make(map[int64]bool)
	seenWorkers := make(map[string]bool)
	for _, worker := range runWorkers {
		if worker.WorkflowRunAttempt != run.Attempt {
			if id, ok := restJobNumber(worker); ok {
				otherJobs[id] = true
			}
			continue
		}
		if worker.ID == "" || seenWorkers[worker.ID] {
			return nil, ciLatencyTimingIncomplete
		}
		seenWorkers[worker.ID] = true
		attempt = append(attempt, worker)
	}
	for _, worker := range attempt {
		if id, ok := restJobNumber(worker); ok && otherJobs[id] {
			return nil, ciLatencyTimingIncomplete
		}
	}
	byName, ok := ciaudit.AttemptJobDurations(attempt)
	if !ok {
		return nil, ciLatencyTimingIncomplete
	}
	jobs, nodeByName, ok := ciaudit.MatchExecutionGraph(run.ExecutionGraph, byName)
	if !ok {
		return nil, ciLatencyTimingIncomplete
	}
	report, err := ciaudit.AnalyzeCriticalPath(jobs, nil)
	// The API displays the persisted path alongside these savings. A later
	// worker correction can invalidate that baseline between reconciliations.
	path := run.ExecutionPath
	if err != nil || path.JobCount != len(jobs) || path.Seconds != report.TotalSeconds || !slices.Equal(path.JobIDs, report.Path) {
		return nil, ciLatencyTimingIncomplete
	}
	timing := &ciRunTiming{
		jobs: jobs, seconds: report.TotalSeconds,
		nodeByID: make(map[string]string, len(attempt)), durations: make(map[string]float64, len(attempt)),
	}
	for _, worker := range attempt {
		name := strings.TrimSpace(worker.JobName)
		timing.nodeByID[worker.ID], timing.durations[worker.ID] = nodeByName[name], byName[name]
	}
	return timing, ""
}

func restJobNumber(worker core.Worker) (int64, bool) {
	id, err := strconv.ParseInt(strings.TrimSpace(worker.RESTJobID()), 10, 64)
	return id, err == nil && id > 0
}

// ciPathRemoval is the effect on the execution critical path of executions
// that do not run. Queueing is not modelled.
type ciPathRemoval struct {
	seconds float64
	// emptied nodes have no execution left; partial matrix nodes keep some.
	emptied []string
	partial []string
}

// without returns how much shorter the critical path is when the given
// executions do not run. A matrix node lasts as long as its slowest remaining
// leg, and a removed node still passes its prerequisites through to its
// dependents.
func (t *ciRunTiming) without(removed map[string]bool) (ciPathRemoval, bool) {
	remaining := make(map[string]float64, len(t.jobs))
	kept := make(map[string]bool, len(t.jobs))
	touched := make(map[string]bool, len(removed))
	for id, node := range t.nodeByID {
		if removed[id] {
			touched[node] = true
			continue
		}
		kept[node] = true
		remaining[node] = max(remaining[node], t.durations[id])
	}
	jobs := slices.Clone(t.jobs)
	empty := map[string]bool{}
	for i := range jobs {
		if !touched[jobs[i].ID] {
			continue
		}
		jobs[i].DurationSeconds = remaining[jobs[i].ID]
		if !kept[jobs[i].ID] {
			empty[jobs[i].ID] = true
		}
	}
	report, err := ciaudit.AnalyzeCriticalPath(jobs, empty)
	if err != nil {
		return ciPathRemoval{}, false
	}
	removal := ciPathRemoval{seconds: max(0, t.seconds-report.OptimizedSeconds)}
	for node := range touched {
		if empty[node] {
			removal.emptied = append(removal.emptied, node)
		} else {
			removal.partial = append(removal.partial, node)
		}
	}
	sort.Strings(removal.emptied)
	sort.Strings(removal.partial)
	return removal, true
}

// obsoleteRunAttempts returns the run attempts that a merge or a newer run
// made moot. Cancelling obsolete work frees runners, but nobody is waiting for
// that pipeline to finish, whatever else was found on it.
func obsoleteRunAttempts(findings []ciEfficiencyFindingDetail) map[ciRunAttempt]bool {
	obsolete := map[ciRunAttempt]bool{}
	for _, finding := range findings {
		switch finding.DetectorID {
		case "post-merge-validation", "superseded-validation":
			if finding.WorkflowRunID > 0 {
				obsolete[ciRunAttempt{finding.WorkflowRunID, finding.WorkflowRunAttempt}] = true
			}
		}
	}
	return obsolete
}

// latencyExclusion reports why a provable finding on a live run cannot shorten
// its pipeline, independently of timing evidence.
func latencyExclusion(finding ciEfficiencyFindingDetail, workers []core.Worker) string {
	for _, worker := range workers {
		if worker.ID == finding.JobID && worker.WorkflowRunAttempt == finding.WorkflowRunAttempt {
			if finding.Interval.Start.After(worker.StartedAt) || finding.Interval.End.Before(worker.CompletedAt) {
				return ciLatencyPartialJob
			}
			return ""
		}
	}
	return ciLatencyTimingIncomplete
}

// attributeCriticalPath records each provable finding's own latency effect on
// it and returns the joint effect per run attempt for the whole window.
func attributeCriticalPath(timings *ciRunTimings, findings []ciEfficiencyFindingDetail) *ciEfficiencyCriticalPath {
	summary := &ciEfficiencyCriticalPath{Unmeasured: map[string]int{}}
	runs := map[ciRunAttempt]bool{}
	removed := map[ciRunAttempt]map[string]bool{}
	// Sum runs in finding order so identical requests report identical totals.
	var measured []ciRunAttempt
	obsolete := obsoleteRunAttempts(findings)
	for i := range findings {
		finding := &findings[i]
		if ciaudit.SavingsKind(finding.Class) != "provable" || finding.EstimatedSavings == nil {
			continue
		}
		summary.Findings++
		key := ciRunAttempt{finding.WorkflowRunID, finding.WorkflowRunAttempt}
		if key.runID > 0 {
			runs[key] = true
		}
		var saved float64
		reason := ciLatencyObsoleteRun
		if !obsolete[key] {
			saved, reason = findingLatency(timings, key, *finding)
		}
		if reason != "" {
			finding.CriticalPathUnavailable = reason
			summary.Unmeasured[reason]++
			continue
		}
		finding.CriticalPathSavingsSeconds = &saved
		summary.MeasuredFindings++
		if removed[key] == nil {
			removed[key] = map[string]bool{}
			measured = append(measured, key)
		}
		removed[key][finding.JobID] = true
	}
	summary.Runs = len(runs)
	var total float64
	for _, key := range measured {
		timing, reason := timings.get(key)
		if reason != "" {
			continue
		}
		if removal, ok := timing.without(removed[key]); ok {
			summary.MeasuredRuns++
			total += removal.seconds
		}
	}
	if summary.MeasuredRuns > 0 {
		summary.SavingsSeconds = &total
	}
	return summary
}

func findingLatency(timings *ciRunTimings, key ciRunAttempt, finding ciEfficiencyFindingDetail) (float64, string) {
	if reason := latencyExclusion(finding, timings.workers[key.runID]); reason != "" {
		return 0, reason
	}
	timing, reason := timings.get(key)
	if reason != "" {
		return 0, reason
	}
	if _, ok := timing.durations[finding.JobID]; !ok {
		return 0, ciLatencyTimingIncomplete
	}
	removal, ok := timing.without(map[string]bool{finding.JobID: true})
	if !ok {
		return 0, ciLatencyTimingIncomplete
	}
	return removal.seconds, ""
}

// pathSavings computes how much shorter a measured execution path would be if
// executions proven fully avoidable had not run. It reports nothing unless the
// run's graph, every job duration, and at least one whole-job provable finding
// are available, so compute savings are never presented as latency savings.
func pathSavings(timings *ciRunTimings, key ciRunAttempt, findings []ciEfficiencyFindingDetail) (*float64, ciPathRemoval) {
	timing, reason := timings.get(key)
	if reason != "" || obsoleteRunAttempts(findings)[key] {
		return nil, ciPathRemoval{}
	}
	removed := map[string]bool{}
	for _, finding := range findings {
		if ciaudit.SavingsKind(finding.Class) != "provable" ||
			latencyExclusion(finding, timings.workers[key.runID]) != "" {
			continue
		}
		if _, ok := timing.durations[finding.JobID]; ok {
			removed[finding.JobID] = true
		}
	}
	if len(removed) == 0 {
		return nil, ciPathRemoval{}
	}
	removal, ok := timing.without(removed)
	// A partly avoidable matrix that does not shorten the run says nothing
	// about which jobs could be skipped.
	if !ok || (removal.seconds == 0 && len(removal.emptied) == 0) {
		return nil, ciPathRemoval{}
	}
	return &removal.seconds, removal
}
