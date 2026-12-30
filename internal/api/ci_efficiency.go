package api

import (
	"errors"
	"math"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/eutelic/runnerhub/internal/ciaudit"
	"github.com/eutelic/runnerhub/internal/cireconcile"
	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/scheduler"
	"github.com/eutelic/runnerhub/internal/store"
	"github.com/eutelic/runnerhub/internal/telemetry"
)

type ciEfficiencyCoverage struct {
	Optimizer       map[string]ciOptimizerCoverage `json:"optimizer"`
	ExecutionLedger bool                           `json:"executionLedger"`
	WasteFindings   bool                           `json:"wasteFindings"`
	ExecutionJobs   int                            `json:"executionJobs"`
	// EstimatedStartJobs are the ExecutionJobs whose start is an estimate. Their
	// runtime counts, but their queue time does not.
	EstimatedStartJobs                int            `json:"estimatedStartJobs,omitempty"`
	QueueSamples                      int            `json:"queueSamples"`
	QueueCoveragePercent              float64        `json:"queueCoveragePercent"`
	ValidationIdentityJobs            int            `json:"validationIdentityJobs"`
	ValidationIdentityCoveragePercent float64        `json:"validationIdentityCoveragePercent"`
	ValidationExcludedJobs            int            `json:"validationExcludedJobs"`
	ValidationPendingJobs             int            `json:"validationPendingJobs"`
	ValidationExclusions              map[string]int `json:"validationExclusions,omitempty"`
	FindingsWindowStart               *time.Time     `json:"findingsWindowStart,omitempty"`
	FindingsLookbackSeconds           int64          `json:"findingsLookbackSeconds,omitempty"`
	AnalysisWindowComplete            bool           `json:"analysisWindowComplete"`
	Detail                            string         `json:"detail,omitempty"`
	// Gaps names each blind spot in the analysis, blocking ones first, with
	// the operator action that closes it.
	Gaps []ciEfficiencyGap `json:"gaps,omitempty"`
}

type ciEfficiencyAnalyzerStatus struct {
	State           string     `json:"state"`
	AnalysisVersion string     `json:"analysisVersion"`
	LastAttemptAt   *time.Time `json:"lastAttemptAt,omitempty"`
	LastSuccessAt   *time.Time `json:"lastSuccessAt,omitempty"`
	LastError       string     `json:"lastError,omitempty"`
	LookbackSeconds int64      `json:"lookbackSeconds,omitempty"`
	// BlockedRuns counts this repository's workflow runs the latest pass
	// skipped, by quarantine reason, across the analyzer lookback. A healthy
	// pass can still skip every run. Coverage gaps count only the skipped
	// workers that have jobs in the selected window.
	BlockedRuns map[string]int `json:"blockedRuns,omitempty"`
	// blockedWorkers are the workers the latest pass skipped, by worker ID.
	blockedWorkers map[string]cireconcile.BlockedWorker
}

type ciEfficiencyQueueSummary struct {
	Samples    int      `json:"samples"`
	P50Seconds *float64 `json:"p50Seconds"`
	P95Seconds *float64 `json:"p95Seconds"`
}

type ciEfficiencyQueue struct {
	Overall       ciEfficiencyQueueSummary            `json:"overall"`
	ByRunnerClass map[string]ciEfficiencyQueueSummary `json:"byRunnerClass"`
}

type ciEfficiencyWaste struct {
	Findings                 int                    `json:"findings"`
	Confirmed                ciaudit.ResourceTotals `json:"confirmed"`
	ProvablyAvoidable        ciaudit.ResourceTotals `json:"provablyAvoidable"`
	PotentialSavings         ciaudit.ResourceTotals `json:"potentialSavings"`
	ConfirmedPercent         float64                `json:"confirmedPercent"`
	ProvablyAvoidablePercent float64                `json:"provablyAvoidablePercent"`
	PotentialSavingsPercent  float64                `json:"potentialSavingsPercent"`
}

// ciEfficiencyFindingDetail is one persisted runtime finding. EstimatedSavings
// is the measured runner time inside the finding interval and is present only
// when the evidence class supports counting it; otherwise SavingsUnavailable
// explains why.
type ciEfficiencyFindingDetail struct {
	ID                 string                  `json:"id"`
	JobID              string                  `json:"jobId"`
	WorkflowRef        string                  `json:"workflowRef,omitempty"`
	WorkflowRunID      int64                   `json:"workflowRunId,omitempty"`
	WorkflowRunAttempt int                     `json:"workflowRunAttempt,omitempty"`
	DetectorID         string                  `json:"detectorId"`
	Class              ciaudit.EvidenceClass   `json:"class"`
	Severity           string                  `json:"severity"`
	Interval           ciaudit.Interval        `json:"interval"`
	Evidence           []string                `json:"evidence,omitempty"`
	EvidenceURL        string                  `json:"evidenceUrl,omitempty"`
	SuggestedFix       string                  `json:"suggestedFix,omitempty"`
	EstimatedSavings   *ciaudit.ResourceTotals `json:"estimatedSavings,omitempty"`
	SavingsKind        string                  `json:"savingsKind,omitempty"`
	SavingsUnavailable string                  `json:"savingsUnavailable,omitempty"`
	// CriticalPathSavingsSeconds is how much shorter the run attempt's
	// execution critical path would be without this execution alone, with
	// queueing excluded. Zero means the execution is not on that path; queue
	// effects are not measured, so it does not prove the run would finish no
	// sooner. It is set only on provably avoidable findings; otherwise
	// CriticalPathUnavailable names why.
	CriticalPathSavingsSeconds *float64 `json:"criticalPathSavingsSeconds,omitempty"`
	CriticalPathUnavailable    string   `json:"criticalPathUnavailable,omitempty"`
	// PatchAdvisoryID is the advisory whose patch addresses this finding.
	PatchAdvisoryID  string `json:"patchAdvisoryId,omitempty"`
	PatchUnavailable string `json:"patchUnavailable,omitempty"`
}

type ciEfficiencyExecutionPath struct {
	RunID       int64  `json:"runId"`
	Attempt     int    `json:"attempt"`
	EvidenceURL string `json:"evidenceUrl,omitempty"`
	store.CIExecutionPath
	// CriticalPathSavingsSeconds is the latency reduction from skipping jobs
	// proven fully avoidable. It is separate from compute savings and absent
	// when no such job exists or the run's timing evidence is incomplete.
	CriticalPathSavingsSeconds *float64 `json:"criticalPathSavingsSeconds,omitempty"`
	AvoidableJobIDs            []string `json:"avoidableJobIds,omitempty"`
	// PartlyAvoidableJobIDs are matrix jobs with some avoidable legs, which
	// can account for part or all of the saving.
	PartlyAvoidableJobIDs []string `json:"partlyAvoidableJobIds,omitempty"`
}

type ciEfficiencyExecutionPaths struct {
	ObservedAttempts int                         `json:"observedAttempts"`
	MeasuredAttempts int                         `json:"measuredAttempts"`
	Recent           []ciEfficiencyExecutionPath `json:"recent,omitempty"`
}

type ciEfficiencyResponse struct {
	AnalysisVersion string                      `json:"analysisVersion"`
	Repository      string                      `json:"repository"`
	Window          string                      `json:"window"`
	WindowStart     time.Time                   `json:"windowStart"`
	WindowEnd       time.Time                   `json:"windowEnd"`
	Jobs            int                         `json:"jobs"`
	Execution       ciaudit.ResourceTotals      `json:"execution"`
	Waste           ciEfficiencyWaste           `json:"waste"`
	Queue           ciEfficiencyQueue           `json:"queue"`
	Coverage        ciEfficiencyCoverage        `json:"coverage"`
	Analyzer        ciEfficiencyAnalyzerStatus  `json:"analyzer"`
	ExecutionPaths  *ciEfficiencyExecutionPaths `json:"executionPaths,omitempty"`
	Findings        []ciEfficiencyFindingDetail `json:"findings,omitempty"`
	// CriticalPath is the execution critical path counterpart of Waste.ProvablyAvoidable,
	// present only when workflow metadata is persisted.
	CriticalPath *ciEfficiencyCriticalPath `json:"criticalPath,omitempty"`
	// Workflows and Advisories are present only when workflow metadata is
	// persisted; nil means static workflow analysis is unavailable.
	Workflows  *ciEfficiencyWorkflowCoverage `json:"workflows,omitempty"`
	Advisories []ciEfficiencyAdvisory        `json:"advisories,omitempty"`
	// Realized compares runs before and after a fix that landed in the window.
	Realized []ciRealizedSavings `json:"realizedSavings,omitempty"`
	// Hotspots rank workflow jobs by measured runner time. They need no
	// GitHub metadata, so they stay useful while coverage gaps are open.
	Hotspots []ciEfficiencyHotspot `json:"hotspots,omitempty"`
	// Rightsizing is present only when hosts could be read to bound the
	// pool recommendation.
	Rightsizing []ciEfficiencyRightsizing `json:"rightsizing,omitempty"`
}

func parseCIEfficiencyWindow(raw string) (string, time.Duration, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "30d":
		return "30d", 30 * 24 * time.Hour, nil
	case "7d":
		return "7d", 7 * 24 * time.Hour, nil
	case "90d":
		return "90d", 90 * 24 * time.Hour, nil
	default:
		return "", 0, errors.New("window must be one of 7d, 30d, or 90d")
	}
}

func (s *Service) ciEfficiency(w http.ResponseWriter, r *http.Request) {
	windowName, window, err := parseCIEfficiencyWindow(r.URL.Query().Get("window"))
	if err != nil {
		problem(w, http.StatusBadRequest, err)
		return
	}
	owner := strings.TrimSpace(r.PathValue("owner"))
	repo := strings.TrimSpace(r.PathValue("repo"))
	if owner == "" || repo == "" {
		problem(w, http.StatusBadRequest, errors.New("repository owner and name are required"))
		return
	}
	now := time.Now().UTC()
	// summarizeCIEfficiencyAtWithAnalyzer only counts completed/failed workers
	// whose terminal timestamp is after now-window (or non-deleted active
	// workers), and criticalPathSavings matches runs in [now-window, now].
	// Because row updated_at >= terminal timestamp for all writes, windowing at
	// window+24h returns a strict superset with byte-identical output.
	// Right-sizing recommendations learn from the same history as the pool
	// recommender (telemetry.ResourceHistoryMaxAge), so load the longer of the
	// two once; every summary below filters to the selected window itself.
	history := window
	if history < telemetry.ResourceHistoryMaxAge {
		history = telemetry.ResourceHistoryMaxAge
	}
	workers, err := s.listWorkersForReport(r.Context(), now.Add(-history-workerWindowSkewMargin))
	if err != nil {
		problem(w, http.StatusInternalServerError, err)
		return
	}
	pools, err := s.Store.ListPools(r.Context())
	if err != nil {
		problem(w, http.StatusInternalServerError, err)
		return
	}
	var findings []ciaudit.Finding
	findingsAvailable := false
	if findingStore, ok := s.Store.(store.CIFindingStore); ok {
		findingsAvailable = true
		findings, err = findingStore.ListCIFindings(r.Context(), owner+"/"+repo, now.Add(-window), now)
		if err != nil {
			problem(w, http.StatusInternalServerError, err)
			return
		}
	}
	analyzer, findingsLookback := ciAnalyzerStatus(s.CIReconcilerStatus, ciaudit.AnalyzerVersion, owner+"/"+repo)
	response := summarizeCIEfficiencyAtWithAnalyzer(owner+"/"+repo, windowName, window, now, workers, pools, findings, findingsAvailable, analyzer, findingsLookback)
	if metadata, ok := s.Store.(store.CIMetadataStore); ok {
		runs, err := metadata.ListCIWorkflowRuns(r.Context(), owner+"/"+repo, now.Add(-window), now)
		if err != nil {
			problem(w, http.StatusInternalServerError, err)
			return
		}
		// Jobs completing in the window can belong to older runs (re-runs);
		// optimizer coverage is keyed by job, so look those runs up as well.
		coverageRuns, err := metadata.ListCIWorkflowRuns(r.Context(), owner+"/"+repo, now.Add(-window-store.CIWorkflowRunRerunWindow), now)
		if err != nil {
			problem(w, http.StatusInternalServerError, err)
			return
		}
		attachWorkflowEvidence(&response, runs, coverageRuns, workers)
	}
	hosts, err := s.Store.ListHosts(r.Context())
	if err != nil {
		problem(w, http.StatusInternalServerError, err)
		return
	}
	hosts = scheduler.HostsWithFreshCapacity(hosts, now)
	repoJobs := repositoryJobsInWindow(response.Repository, response.WindowStart, now, workers)
	response.Rightsizing = summarizeRightsizing(repoJobs, pools, func(pool core.RunnerPool) telemetry.ResourceRecommendation {
		return sizingForDisplay(pool, workers, hosts, scheduler.PoolHostsNotReporting(hosts, pool, now))
	})
	writeJSON(w, http.StatusOK, response)
}

func attachWorkflowEvidence(response *ciEfficiencyResponse, runs, coverageRuns []store.CIWorkflowRun, workers []core.Worker) {
	repoWorkers := make([]core.Worker, 0, len(workers))
	for _, worker := range workers {
		if strings.EqualFold(strings.TrimSpace(worker.Repository), response.Repository) {
			repoWorkers = append(repoWorkers, worker)
		}
	}
	// Findings can belong to older runs that were re-run inside the window.
	timings := newCIRunTimings(coverageRuns, repoWorkers)
	response.ExecutionPaths = summarizeExecutionPaths(response.Repository, runs, timings, response.Findings)
	response.CriticalPath = attributeCriticalPath(timings, response.Findings)
	response.Coverage.Optimizer = summarizeOptimizerCoverage(coverageRuns, repoWorkers, response.WindowStart, response.WindowEnd)
	coverage, latest := summarizeWorkflowCoverage(response.Repository, runs)
	response.Workflows = coverage
	response.Advisories = buildWorkflowAdvisories(response.Repository, latest, runs, response.Findings)
	linkFindingPatches(response.Findings, response.Advisories, coverageRuns)
	response.Realized = measureRealizedSavings(response.Repository, latest, runs, repoWorkers, response.Findings)
	repoJobs := repositoryJobsInWindow(response.Repository, response.WindowStart, response.WindowEnd, repoWorkers)
	// coverageRuns includes older runs re-run inside the window, so their
	// jobs are not misreported as missing metadata.
	if gap := workflowMetadataGap(repoJobs, coverageRuns, hasGap(response.Coverage.Gaps, ciGapActionsPermission)); gap != nil {
		response.Coverage.Gaps = append(response.Coverage.Gaps, *gap)
		finalizeCIEfficiencyGaps(response)
	}
}

// CIMetadataStore returns runs oldest first. Report the denominator for the
// entire window while bounding the number of individual paths in the response.
func summarizeExecutionPaths(repository string, runs []store.CIWorkflowRun, timings *ciRunTimings, findings []ciEfficiencyFindingDetail) *ciEfficiencyExecutionPaths {
	result := &ciEfficiencyExecutionPaths{ObservedAttempts: len(runs)}
	for i := len(runs) - 1; i >= 0; i-- {
		run := runs[i]
		if run.ExecutionPath == nil {
			continue
		}
		result.MeasuredAttempts++
		if len(result.Recent) < 5 {
			savings, removal := pathSavings(timings, ciRunAttempt{run.RunID, run.Attempt}, findings)
			result.Recent = append(result.Recent, ciEfficiencyExecutionPath{
				RunID: run.RunID, Attempt: run.Attempt, EvidenceURL: githubRunURL(repository, run.RunID, run.Attempt),
				CIExecutionPath: *run.ExecutionPath, CriticalPathSavingsSeconds: savings,
				AvoidableJobIDs: removal.emptied, PartlyAvoidableJobIDs: removal.partial,
			})
		}
	}
	return result
}

func ciAnalyzerStatus(status *cireconcile.Status, analysisVersion, repository string) (ciEfficiencyAnalyzerStatus, time.Duration) {
	if status == nil {
		return ciEfficiencyAnalyzerStatus{State: "unavailable", AnalysisVersion: analysisVersion}, 0
	}
	snapshot := status.Snapshot()
	out := ciEfficiencyAnalyzerStatus{
		State:           "pending",
		AnalysisVersion: analysisVersion,
		LastError:       snapshot.LastError,
		LookbackSeconds: int64(snapshot.Lookback / time.Second),
		BlockedRuns:     snapshot.BlockedRunsFor(repository),
		blockedWorkers:  snapshot.BlockedWorkersFor(repository),
	}
	if !snapshot.LastAttemptAt.IsZero() {
		at := snapshot.LastAttemptAt.UTC()
		out.LastAttemptAt = &at
	}
	if !snapshot.LastSuccessAt.IsZero() {
		at := snapshot.LastSuccessAt.UTC()
		out.LastSuccessAt = &at
		out.State = "healthy"
	}
	if snapshot.LastError != "" {
		out.State = "degraded"
	}
	return out, snapshot.Lookback
}

func summarizeCIEfficiencyAt(repository, windowName string, window time.Duration, now time.Time, workers []core.Worker, pools []core.RunnerPool, findings []ciaudit.Finding, findingsAvailable bool) ciEfficiencyResponse {
	return summarizeCIEfficiencyAtWithAnalyzer(repository, windowName, window, now, workers, pools, findings, findingsAvailable, ciEfficiencyAnalyzerStatus{State: "unavailable", AnalysisVersion: ciaudit.AnalyzerVersion}, 0)
}

func summarizeCIEfficiencyAtWithAnalyzer(repository, windowName string, window time.Duration, now time.Time, workers []core.Worker, pools []core.RunnerPool, findings []ciaudit.Finding, findingsAvailable bool, analyzer ciEfficiencyAnalyzerStatus, findingsLookback time.Duration) ciEfficiencyResponse {
	start := now.Add(-window)
	poolByID := make(map[string]core.RunnerPool, len(pools))
	for _, pool := range pools {
		poolByID[pool.ID] = pool
	}

	jobs := make([]ciaudit.JobExecution, 0, len(workers))
	jobByID := make(map[string]ciaudit.JobExecution, len(workers))
	repoJobs := repositoryJobsInWindow(repository, start, now, workers)
	queueAll := make([]float64, 0, len(workers))
	queueByClass := map[string][]float64{}
	validationIdentityJobs := 0
	validationExcludedJobs := 0
	validationPendingJobs := 0
	validationExclusions := map[string]int{}
	counts := ciJobCoverageCounts{}
	estimatedStarts := 0
	queueFillCutoff := now.Add(-poolQueueWindow)
	for _, entry := range repoJobs {
		worker, job := entry.worker, entry.job
		jobs = append(jobs, job)
		jobByID[job.ID] = job
		if worker.ValidationAnalysisVersion == ciaudit.AnalyzerVersion && strings.TrimSpace(worker.ValidationKey) != "" {
			validationIdentityJobs++
		} else if worker.ValidationExclusionAnalysisVersion == ciaudit.AnalyzerVersion && strings.TrimSpace(worker.ValidationExclusionReason) != "" {
			validationExcludedJobs++
			validationExclusions[strings.TrimSpace(worker.ValidationExclusionReason)]++
		} else {
			validationPendingJobs++
		}
		if worker.WorkflowRunID <= 0 {
			counts.missingRunIdentity++
		}
		if blocked, ok := analyzer.blockedWorkers[worker.ID]; ok {
			counts.noteBlocked(blocked.RunID, blocked.Reason)
		}
		if worker.Usage.Samples == 0 {
			counts.missingUsage++
		}
		if worker.StartedAtEstimated {
			estimatedStarts++
		}
		if hasEstimatedQueueStart(worker) {
			counts.queueStartEstimated++
			continue
		}
		started := queueStart(worker)
		if worker.QueuedAt.IsZero() || started.IsZero() || started.Before(worker.QueuedAt) {
			if worker.StartedAt.Before(queueFillCutoff) {
				counts.queueMissingBeyondFill++
			}
			continue
		}
		seconds := started.Sub(worker.QueuedAt).Seconds()
		queueAll = append(queueAll, seconds)
		class := ciRunnerClass(poolByID[worker.PoolID], worker.PoolID)
		queueByClass[class] = append(queueByClass[class], seconds)
	}

	currentFindings := make([]ciaudit.Finding, 0, len(findings))
	details := make([]ciEfficiencyFindingDetail, 0, len(findings))
	for _, finding := range currentAnalyzerFindings(findings) {
		job, ok := jobByID[finding.JobID]
		if !ok {
			continue
		}
		currentFindings = append(currentFindings, finding)
		details = append(details, newFindingDetail(repository, finding, job))
	}
	report := ciaudit.Summarize(jobs, currentFindings)
	byClass := make(map[string]ciEfficiencyQueueSummary, len(queueByClass))
	for class, samples := range queueByClass {
		byClass[class] = summarizeQueueSamples(samples)
	}
	counts.jobs = len(jobs)
	counts.queueSamples = len(queueAll)
	counts.validationIdentity = validationIdentityJobs
	counts.validationExcluded = validationExcludedJobs
	counts.validationPending = validationPendingJobs
	response := ciEfficiencyResponse{
		AnalysisVersion: ciaudit.AnalyzerVersion,
		Repository:      repository,
		Window:          windowName,
		WindowStart:     start,
		WindowEnd:       now,
		Jobs:            len(jobs),
		Execution:       report.Total,
		Waste: ciEfficiencyWaste{
			Findings:                 len(currentFindings),
			Confirmed:                report.ConfirmedWaste,
			ProvablyAvoidable:        report.ProvablyAvoidable,
			PotentialSavings:         report.PotentialSavings,
			ConfirmedPercent:         report.ConfirmedWastePct,
			ProvablyAvoidablePercent: report.ProvablyAvoidablePct,
			PotentialSavingsPercent:  report.PotentialSavingsPct,
		},
		Queue: ciEfficiencyQueue{
			Overall:       summarizeQueueSamples(queueAll),
			ByRunnerClass: byClass,
		},
		Coverage: buildCIEfficiencyCoverage(len(jobs), len(queueAll), validationIdentityJobs, validationExcludedJobs, validationPendingJobs, validationExclusions, now, window, findingsAvailable, analyzer, findingsLookback),
		Analyzer: analyzer,
		Findings: details,
		Hotspots: summarizeHotspots(repository, repoJobs, report.Total.RunnerSeconds),
	}
	response.Coverage.EstimatedStartJobs = estimatedStarts
	response.Coverage.Gaps = buildJobCoverageGaps(repository, counts)
	finalizeCIEfficiencyGaps(&response)
	return response
}

func ciFindingSuggestedFix(detectorID string) string {
	switch strings.TrimSpace(detectorID) {
	case "post-merge-validation":
		return "Cancel queued or running side-effect-free pull-request validation once the pull request merges."
	case "superseded-validation":
		return "Use a branch/PR concurrency group with cancel-in-progress for ordinary validation."
	case "equivalent-validation":
		return "Reuse the matching validation certificate when definition, transitive inputs, context, and freshness are identical."
	case "dependency-unaffected":
		return "Gate this job on its proven transitive input set instead of running it for unrelated changes."
	case "duplicate-artifact-build":
		return "Reuse the previously built artifact with the same semantic build identity instead of rebuilding it."
	default:
		return ""
	}
}

func ciRunnerClass(pool core.RunnerPool, fallback string) string {
	if isPublisherPool(pool) {
		return publisherScaleSetName
	}
	if name := strings.TrimSpace(pool.ScaleSetName); name != "" {
		return name
	}
	for _, label := range pool.Labels {
		label = strings.TrimSpace(label)
		if strings.EqualFold(label, "runnerhub") || strings.HasPrefix(strings.ToLower(label), "runnerhub-") {
			return label
		}
	}
	if fallback = strings.TrimSpace(fallback); fallback != "" {
		return fallback
	}
	return "unknown"
}

func summarizeQueueSamples(samples []float64) ciEfficiencyQueueSummary {
	if len(samples) == 0 {
		return ciEfficiencyQueueSummary{}
	}
	values := append([]float64(nil), samples...)
	sort.Float64s(values)
	p50 := percentileNearestRank(values, 0.50)
	p95 := percentileNearestRank(values, 0.95)
	return ciEfficiencyQueueSummary{
		Samples:    len(values),
		P50Seconds: &p50,
		P95Seconds: &p95,
	}
}

func percentileNearestRank(sorted []float64, percentile float64) float64 {
	if len(sorted) == 0 {
		return 0
	}
	rank := int(math.Ceil(percentile*float64(len(sorted)))) - 1
	if rank < 0 {
		rank = 0
	}
	if rank >= len(sorted) {
		rank = len(sorted) - 1
	}
	return sorted[rank]
}

func buildCIEfficiencyCoverage(executionJobs, queueSamples, validationIdentityJobs, validationExcludedJobs, validationPendingJobs int, validationExclusions map[string]int, now time.Time, requestedWindow time.Duration, findingsAvailable bool, analyzer ciEfficiencyAnalyzerStatus, findingsLookback time.Duration) ciEfficiencyCoverage {
	coverage := ciEfficiencyCoverage{
		Optimizer:                         emptyOptimizerCoverage(executionJobs),
		ExecutionLedger:                   true,
		WasteFindings:                     findingsAvailable,
		ExecutionJobs:                     executionJobs,
		QueueSamples:                      queueSamples,
		QueueCoveragePercent:              percentOf(queueSamples, executionJobs),
		ValidationIdentityJobs:            validationIdentityJobs,
		ValidationIdentityCoveragePercent: percentOf(validationIdentityJobs, executionJobs),
		ValidationExcludedJobs:            validationExcludedJobs,
		ValidationPendingJobs:             validationPendingJobs,
		ValidationExclusions:              validationExclusions,
	}
	if findingsLookback > 0 {
		coverage.FindingsLookbackSeconds = int64(findingsLookback / time.Second)
		if analyzer.LastSuccessAt != nil {
			start := now.Add(-findingsLookback)
			coverage.FindingsWindowStart = &start
		}
	}
	coverage.AnalysisWindowComplete = findingsAvailable && analyzer.State == "healthy" && findingsLookback >= requestedWindow
	coverage.Detail = ciEfficiencyCoverageDetail(findingsAvailable, coverage.AnalysisWindowComplete, analyzer.State)
	return coverage
}

func percentOf(samples, total int) float64 {
	if samples <= 0 || total <= 0 {
		return 0
	}
	return float64(samples) / float64(total) * 100
}

func ciEfficiencyCoverageDetail(findingsAvailable, analysisWindowComplete bool, analyzerState string) string {
	if !findingsAvailable {
		return "execution metrics are live; this store does not provide persisted deterministic waste findings"
	}
	if analyzerState == "degraded" {
		return "the deterministic analyzer is degraded; existing findings may be stale, so zero findings does not imply zero avoidable work"
	}
	if analyzerState == "pending" {
		return "the deterministic analyzer has not completed a reconciliation pass yet; zero findings is not meaningful"
	}
	if !analysisWindowComplete {
		return "persisted deterministic findings cover a shorter or unknown interval than the selected execution window; zero findings does not imply zero avoidable work"
	}
	return "the findings window covers the selected period, but detector eligibility remains conservative; zero findings means no waste was proven by supported detectors"
}

// Old measurements can veto a conflicting claim but cannot establish savings
// under a newer classifier. The stale-snapshot-publication detector is retired:
// nothing emits it any more and rows persisted by older analyzers are dropped
// here regardless of version.
func currentAnalyzerFindings(findings []ciaudit.Finding) []ciaudit.Finding {
	type key struct{ job, detector string }
	intervals := map[key]ciaudit.Interval{}
	conflict := map[key]bool{}
	for _, f := range findings {
		if f.Class != ciaudit.EvidenceConfirmed {
			continue
		}
		k := key{f.JobID, f.DetectorID}
		if prior, ok := intervals[k]; ok && (!prior.Start.Equal(f.Interval.Start) || !prior.End.Equal(f.Interval.End)) {
			conflict[k] = true
		}
		intervals[k] = f.Interval
	}
	var current []ciaudit.Finding
	for _, f := range findings {
		if f.AnalysisVersion == ciaudit.AnalyzerVersion && !conflict[key{f.JobID, f.DetectorID}] && f.DetectorID != "stale-snapshot-publication" {
			current = append(current, f)
		}
	}
	return current
}
