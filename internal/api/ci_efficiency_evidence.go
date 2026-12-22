package api

import (
	"fmt"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/eutelic/runnerhub/internal/ciaudit"
	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/store"
)

const savingsUnavailableStatic = "static workflow configuration alone does not measure avoidable runner time"

// ciEfficiencyAdvisory is a static workflow observation joined with any
// runtime measurement that can be attributed to it.
type ciEfficiencyAdvisory struct {
	ID                 string                  `json:"id"`
	DetectorID         string                  `json:"detectorId"`
	Severity           string                  `json:"severity"`
	Class              ciaudit.EvidenceClass   `json:"class"`
	WorkflowPath       string                  `json:"workflowPath"`
	HeadSHA            string                  `json:"headSha,omitempty"`
	JobID              string                  `json:"jobId,omitempty"`
	Subject            string                  `json:"subject,omitempty"`
	Evidence           []string                `json:"evidence"`
	EvidenceURL        string                  `json:"evidenceUrl,omitempty"`
	SuggestedFix       string                  `json:"suggestedFix,omitempty"`
	MeasuredSavings    *ciaudit.ResourceTotals `json:"measuredSavings,omitempty"`
	SavingsBasis       string                  `json:"savingsBasis,omitempty"`
	SavingsUnavailable string                  `json:"savingsUnavailable,omitempty"`
}

type ciEfficiencyWorkflow struct {
	Path                  string                       `json:"path"`
	RunID                 int64                        `json:"runId"`
	HeadSHA               string                       `json:"headSha,omitempty"`
	EvidenceURL           string                       `json:"evidenceUrl,omitempty"`
	Triggers              []string                     `json:"triggers,omitempty"`
	Concurrency           *ciaudit.WorkflowConcurrency `json:"concurrency,omitempty"`
	Jobs                  int                          `json:"jobs"`
	ExpandedJobs          *int                         `json:"expandedJobs,omitempty"`
	MatrixJobs            int                          `json:"matrixJobs"`
	DynamicMatrixJobs     int                          `json:"dynamicMatrixJobs"`
	ReusableWorkflowCalls []string                     `json:"reusableWorkflowCalls,omitempty"`
	NeedsDepth            int                          `json:"needsDepth"`
	CriticalPathModelled  bool                         `json:"criticalPathModelled"`
}

type ciEfficiencyWorkflowCoverage struct {
	ObservedWorkflows int                    `json:"observedWorkflows"`
	AnalyzedWorkflows int                    `json:"analyzedWorkflows"`
	Detail            string                 `json:"detail,omitempty"`
	Workflows         []ciEfficiencyWorkflow `json:"workflows,omitempty"`
}

func githubRunURL(repository string, runID int64, attempt int) string {
	if runID <= 0 || strings.Count(repository, "/") != 1 {
		return ""
	}
	link := fmt.Sprintf("https://github.com/%s/actions/runs/%d", repository, runID)
	if attempt > 1 {
		link += "/attempts/" + strconv.Itoa(attempt)
	}
	return link
}

func githubJobURL(repository string, runID int64, attempt int, githubJobID string) string {
	if id, err := strconv.ParseInt(strings.TrimSpace(githubJobID), 10, 64); err == nil && id > 0 && runID > 0 && strings.Count(repository, "/") == 1 {
		return fmt.Sprintf("https://github.com/%s/actions/runs/%d/job/%d", repository, runID, id)
	}
	return githubRunURL(repository, runID, attempt)
}

func githubBlobURL(repository, sha, path string) string {
	if strings.TrimSpace(sha) == "" || strings.TrimSpace(path) == "" || strings.Count(repository, "/") != 1 {
		return ""
	}
	return "https://github.com/" + repository + "/blob/" + url.PathEscape(sha) + "/" + strings.TrimPrefix(path, "/")
}

// newFindingDetail decorates a persisted runtime finding. Savings are measured
// from the finding's interval only for classes that support counting them.
func newFindingDetail(repository string, finding ciaudit.Finding, job ciaudit.JobExecution) ciEfficiencyFindingDetail {
	detail := ciEfficiencyFindingDetail{
		ID: ciaudit.FindingID(repository, finding), JobID: finding.JobID,
		WorkflowRef: job.WorkflowRef, WorkflowRunID: job.WorkflowRunID, WorkflowRunAttempt: job.RunAttempt,
		DetectorID: finding.DetectorID, Class: finding.Class, Severity: ciaudit.SeverityForClass(finding.Class),
		Interval: finding.Interval, Evidence: append([]string(nil), finding.Evidence...),
		EvidenceURL:  githubJobURL(repository, job.WorkflowRunID, job.RunAttempt, job.GitHubJobID),
		SuggestedFix: ciFindingSuggestedFix(finding.DetectorID),
	}
	if savings, ok := ciaudit.FindingSavings(job, finding); ok {
		detail.EstimatedSavings = &savings
		detail.SavingsKind = ciaudit.SavingsKind(finding.Class)
	} else {
		detail.SavingsUnavailable = "the evidence class or interval does not support counting savings"
	}
	return detail
}

// latestStructuredRuns selects, per workflow path, the newest run attempt
// that carries a current static structure.
func latestStructuredRuns(runs []store.CIWorkflowRun) (map[string]store.CIWorkflowRun, int) {
	observed := map[string]bool{}
	latest := map[string]store.CIWorkflowRun{}
	for _, run := range runs {
		path := strings.TrimSpace(run.Path)
		if path == "" {
			continue
		}
		observed[path] = true
		if run.WorkflowStructure == nil || run.WorkflowStructure.Version != ciaudit.WorkflowStructureVersion {
			continue
		}
		if previous, ok := latest[path]; !ok || run.CreatedAt.After(previous.CreatedAt) {
			latest[path] = run
		}
	}
	return latest, len(observed)
}

func summarizeWorkflowCoverage(repository string, runs []store.CIWorkflowRun) (*ciEfficiencyWorkflowCoverage, map[string]store.CIWorkflowRun) {
	latest, observed := latestStructuredRuns(runs)
	coverage := &ciEfficiencyWorkflowCoverage{ObservedWorkflows: observed, AnalyzedWorkflows: len(latest)}
	paths := make([]string, 0, len(latest))
	for path := range latest {
		paths = append(paths, path)
	}
	sort.Strings(paths)
	for _, path := range paths {
		coverage.Workflows = append(coverage.Workflows, workflowSummary(repository, latest[path]))
	}
	switch {
	case observed == 0:
		coverage.Detail = "no workflow runs with metadata were observed in this window"
	case len(latest) < observed:
		coverage.Detail = "some workflow files have not been fetched and parsed yet; their static advisories are unavailable, not absent"
	}
	return coverage, latest
}

func workflowSummary(repository string, run store.CIWorkflowRun) ciEfficiencyWorkflow {
	structure := run.WorkflowStructure
	out := ciEfficiencyWorkflow{
		Path: run.Path, RunID: run.RunID, HeadSHA: run.HeadSHA,
		EvidenceURL: githubBlobURL(repository, run.HeadSHA, run.Path),
		Triggers:    structure.Triggers, Concurrency: structure.Concurrency,
		Jobs: len(structure.Jobs), ExpandedJobs: structure.ExpandedJobs, NeedsDepth: structure.NeedsDepth,
		CriticalPathModelled: len(run.ExecutionGraph) > 0,
	}
	for _, job := range structure.Jobs {
		if job.MatrixExpansions != nil {
			out.MatrixJobs++
		}
		if job.MatrixDynamic {
			out.MatrixJobs++
			out.DynamicMatrixJobs++
		}
		if job.ReusableWorkflow != "" {
			out.ReusableWorkflowCalls = append(out.ReusableWorkflowCalls, job.ReusableWorkflow)
		}
	}
	return out
}

// buildWorkflowAdvisories converts static advisories into findings. The only
// savings attached are those already measured by runtime detectors for the
// same workflow file in the selected window.
func buildWorkflowAdvisories(repository string, latest map[string]store.CIWorkflowRun, runs []store.CIWorkflowRun, findings []ciEfficiencyFindingDetail) []ciEfficiencyAdvisory {
	supersededByPath := measuredSupersededSavings(runs, findings)
	paths := make([]string, 0, len(latest))
	for path := range latest {
		paths = append(paths, path)
	}
	sort.Strings(paths)
	var out []ciEfficiencyAdvisory
	for _, path := range paths {
		run := latest[path]
		for _, advisory := range run.WorkflowStructure.Advisories {
			item := ciEfficiencyAdvisory{
				ID: ciaudit.AdvisoryID(repository, path, advisory), DetectorID: advisory.DetectorID,
				Severity: advisory.Severity, Class: ciaudit.EvidenceHeuristic, WorkflowPath: path, HeadSHA: run.HeadSHA,
				JobID: advisory.JobID, Subject: advisory.Subject, Evidence: append([]string(nil), advisory.Evidence...),
				EvidenceURL: githubBlobURL(repository, run.HeadSHA, path), SuggestedFix: ciAdvisorySuggestedFix(advisory.DetectorID),
				SavingsUnavailable: savingsUnavailableStatic,
			}
			if measured, ok := supersededByPath[path]; ok && advisory.DetectorID == ciaudit.AdvisoryConcurrencyMissing {
				totals := measured.totals
				item.MeasuredSavings = &totals
				item.SavingsUnavailable = ""
				item.Severity = ciaudit.SeverityMedium
				item.SavingsBasis = fmt.Sprintf("%d superseded-validation finding(s) for this workflow measured runner time after a newer run started", measured.findings)
			}
			out = append(out, item)
		}
	}
	return out
}

type measuredSavings struct {
	findings int
	totals   ciaudit.ResourceTotals
}

func measuredSupersededSavings(runs []store.CIWorkflowRun, findings []ciEfficiencyFindingDetail) map[string]measuredSavings {
	type attempt struct {
		runID  int64
		number int
	}
	pathByRun := map[attempt]string{}
	for _, run := range runs {
		if path := strings.TrimSpace(run.Path); path != "" {
			pathByRun[attempt{run.RunID, run.Attempt}] = path
		}
	}
	// Different analyzer versions can report the same superseded interval.
	// Count it once, withholding the job if its identity or measurements disagree.
	selected := make(map[string]int)
	for i, finding := range findings {
		if finding.DetectorID != "superseded-validation" || finding.EstimatedSavings == nil {
			continue
		}
		previous, seen := selected[finding.JobID]
		if !seen {
			selected[finding.JobID] = i
		} else if previous >= 0 {
			prior := findings[previous]
			if prior.WorkflowRunID != finding.WorkflowRunID || prior.WorkflowRunAttempt != finding.WorkflowRunAttempt ||
				*prior.EstimatedSavings != *finding.EstimatedSavings {
				selected[finding.JobID] = -1
			}
		}
	}
	out := map[string]measuredSavings{}
	for i, finding := range findings {
		if index, ok := selected[finding.JobID]; !ok || index != i {
			continue
		}
		path, ok := pathByRun[attempt{finding.WorkflowRunID, finding.WorkflowRunAttempt}]
		if !ok {
			continue
		}
		current := out[path]
		current.findings++
		current.totals = addResourceTotals(current.totals, *finding.EstimatedSavings)
		out[path] = current
	}
	return out
}

func addResourceTotals(a, b ciaudit.ResourceTotals) ciaudit.ResourceTotals {
	return ciaudit.ResourceTotals{
		RunnerSeconds:          a.RunnerSeconds + b.RunnerSeconds,
		AllocatedCPUSeconds:    a.AllocatedCPUSeconds + b.AllocatedCPUSeconds,
		AllocatedRAMGiBSeconds: a.AllocatedRAMGiBSeconds + b.AllocatedRAMGiBSeconds,
		EstimatedCPUSeconds:    a.EstimatedCPUSeconds + b.EstimatedCPUSeconds,
		EstimatedRAMGiBSeconds: a.EstimatedRAMGiBSeconds + b.EstimatedRAMGiBSeconds,
	}
}

func ciAdvisorySuggestedFix(detectorID string) string {
	switch detectorID {
	case ciaudit.AdvisoryConcurrencyMissing:
		return "Add a concurrency group keyed on the pull request with cancel-in-progress: true for side-effect-free validation."
	case ciaudit.AdvisorySetupCacheDisabled:
		return "Re-enable the setup action's dependency cache unless the job intentionally measures a cold toolchain."
	case ciaudit.AdvisorySetupCacheNotConfigured:
		return "Set the setup action's cache input (or add actions/cache) so dependencies are restored between runs."
	default:
		return ""
	}
}

// criticalPathSavings computes how much shorter a measured execution path
// would be if jobs proven fully avoidable had not run. It reports nothing
// unless the run's graph, every job duration, and at least one whole-job
// provable finding are available, so compute savings are never presented as
// latency savings.
func criticalPathSavings(run store.CIWorkflowRun, workers []core.Worker, findings []ciEfficiencyFindingDetail) (*float64, []string) {
	if len(run.ExecutionGraph) == 0 || run.ExecutionPath == nil {
		return nil, nil
	}
	// Retry metadata may arrive after the path was persisted. As in the
	// reconciler, even an incomplete retry can claim a measured REST job.
	var attempt []core.Worker
	otherJobs := make(map[int64]bool)
	seenWorkers := make(map[string]bool)
	for _, worker := range workers {
		if worker.WorkflowRunID != run.RunID {
			continue
		}
		if worker.WorkflowRunAttempt != run.Attempt {
			if id, err := strconv.ParseInt(strings.TrimSpace(worker.RESTJobID()), 10, 64); err == nil && id > 0 {
				otherJobs[id] = true
			}
			continue
		}
		if worker.ID == "" || seenWorkers[worker.ID] {
			return nil, nil
		}
		seenWorkers[worker.ID] = true
		attempt = append(attempt, worker)
	}
	for _, worker := range attempt {
		if id, err := strconv.ParseInt(strings.TrimSpace(worker.RESTJobID()), 10, 64); err == nil && otherJobs[id] {
			return nil, nil
		}
	}
	durations, ok := ciaudit.AttemptJobDurations(attempt)
	if !ok {
		return nil, nil
	}
	jobs, nodeByName, ok := ciaudit.MatchExecutionGraph(run.ExecutionGraph, durations)
	if !ok {
		return nil, nil
	}
	removable := avoidableNodes(attempt, nodeByName, findings)
	if len(removable) == 0 {
		return nil, nil
	}
	report, err := ciaudit.AnalyzeCriticalPath(jobs, removable)
	// The API displays the persisted path alongside these savings. A later
	// worker correction can invalidate that baseline between reconciliations.
	path := run.ExecutionPath
	if err != nil || path.JobCount != len(jobs) || path.Seconds != report.TotalSeconds || !slices.Equal(path.JobIDs, report.Path) {
		return nil, nil
	}
	ids := make([]string, 0, len(removable))
	for id := range removable {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return &report.PotentialSavingsSeconds, ids
}

// avoidableNodes returns graph nodes whose every execution is covered end to
// end by a provable finding.
func avoidableNodes(workers []core.Worker, nodeByName map[string]string, findings []ciEfficiencyFindingDetail) map[string]bool {
	covered := map[string]bool{}
	for _, finding := range findings {
		if ciaudit.SavingsKind(finding.Class) == "provable" {
			for _, worker := range workers {
				if worker.ID == finding.JobID && !finding.Interval.Start.After(worker.StartedAt) && !finding.Interval.End.Before(worker.CompletedAt) {
					covered[worker.ID] = true
				}
			}
		}
	}
	executions := map[string]int{}
	avoidable := map[string]int{}
	for _, worker := range workers {
		node, ok := nodeByName[strings.TrimSpace(worker.JobName)]
		if !ok {
			continue
		}
		executions[node]++
		if covered[worker.ID] {
			avoidable[node]++
		}
	}
	out := map[string]bool{}
	for node, count := range executions {
		if count > 0 && avoidable[node] == count {
			out[node] = true
		}
	}
	return out
}
