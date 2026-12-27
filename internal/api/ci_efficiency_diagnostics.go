package api

import (
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/eutelic/runnerhub/internal/ciaudit"
	"github.com/eutelic/runnerhub/internal/cireconcile"
	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/store"
	"github.com/eutelic/runnerhub/internal/telemetry"
)

// Coverage gap severities. A blocking gap means a detector family could not
// run at all for the window, so zero findings carries no information.
const (
	ciGapBlocking = "blocking"
	ciGapPartial  = "partial"
)

const (
	ciGapActionsPermission        = "github-actions-permission"
	ciGapRunsUnavailable          = "workflow-runs-unavailable"
	ciGapWorkflowMetadataMissing  = "workflow-metadata-missing"
	ciGapRunIdentityMissing       = "workflow-run-identity-missing"
	ciGapQueueTimingMissing       = "queue-timing-missing"
	ciGapValidationIdentityMissed = "validation-identity-pending"
	ciGapUsageSamplesMissing      = "usage-samples-missing"
)

// ciAffectsWasteFindings marks a gap that hides runtime waste detectors.
const ciAffectsWasteFindings = "waste-findings"

// ciEfficiencyHotspotLimit bounds the hotspot list; the long tail rarely
// changes what to optimize first.
const ciEfficiencyHotspotLimit = 8

// ciEfficiencyGap explains why part of the efficiency analysis is missing and
// what an operator can do about it.
type ciEfficiencyGap struct {
	Code        string   `json:"code"`
	Severity    string   `json:"severity"`
	Jobs        int      `json:"jobs,omitempty"`
	Runs        int      `json:"runs,omitempty"`
	Affects     []string `json:"affects"`
	Detail      string   `json:"detail"`
	Remediation string   `json:"remediation,omitempty"`
}

// ciEfficiencyHotspot aggregates measured runner time for one workflow job.
// It ranks where optimization effort pays off; it is not a waste claim.
type ciEfficiencyHotspot struct {
	Workflow              string   `json:"workflow"`
	JobName               string   `json:"jobName"`
	Jobs                  int      `json:"jobs"`
	RunnerSeconds         float64  `json:"runnerSeconds"`
	SharePercent          float64  `json:"sharePercent"`
	P50DurationSeconds    float64  `json:"p50DurationSeconds"`
	P95DurationSeconds    float64  `json:"p95DurationSeconds"`
	FailedJobs            int      `json:"failedJobs,omitempty"`
	FailedRunnerSeconds   float64  `json:"failedRunnerSeconds,omitempty"`
	CancelledJobs         int      `json:"cancelledJobs,omitempty"`
	CPUUtilizationPercent *float64 `json:"cpuUtilizationPercent,omitempty"`
}

// ciEfficiencyRightsizing compares what this repository's jobs reserved in a
// pool with what they measurably used, alongside the pool's existing
// resource recommendation (which learns from every repository in the pool).
type ciEfficiencyRightsizing struct {
	PoolID                   string                           `json:"poolId"`
	RunnerClass              string                           `json:"runnerClass"`
	Jobs                     int                              `json:"jobs"`
	SampledJobs              int                              `json:"sampledJobs"`
	Allocated                core.Resources                   `json:"allocated"`
	CPUUtilizationPercent    *float64                         `json:"cpuUtilizationPercent,omitempty"`
	MemoryUtilizationPercent *float64                         `json:"memoryUtilizationPercent,omitempty"`
	AutoTuneResources        bool                             `json:"autoTuneResources"`
	Recommendation           telemetry.ResourceRecommendation `json:"recommendation"`
	// ReleasableAllocation is reserved CPU/RAM time this repository's jobs
	// would have left for other jobs under the recommended size. It is
	// scheduling capacity, not compute the jobs would have saved.
	ReleasableAllocation *ciaudit.ResourceTotals `json:"releasableAllocation,omitempty"`
}

// ciRepoJob is one of the repository's executions clipped to the window.
type ciRepoJob struct {
	worker core.Worker
	job    ciaudit.JobExecution
}

// clipExecutionToWindow projects a worker into the analysis model and clips
// it to [start, now]. It reports false when nothing of the job overlaps.
func clipExecutionToWindow(worker core.Worker, start, now time.Time) (ciaudit.JobExecution, bool) {
	job, ok := ciaudit.ExecutionFromWorker(worker)
	if !ok || !job.CompletedAt.After(start) || !job.StartedAt.Before(now) {
		return ciaudit.JobExecution{}, false
	}
	if job.StartedAt.Before(start) {
		job.StartedAt = start
	}
	if job.CompletedAt.After(now) {
		job.CompletedAt = now
	}
	return job, job.StartedAt.Before(job.CompletedAt)
}

func repositoryJobsInWindow(repository string, start, now time.Time, workers []core.Worker) []ciRepoJob {
	index := map[string]int{}
	var out []ciRepoJob
	for _, worker := range workers {
		if !strings.EqualFold(strings.TrimSpace(worker.Repository), repository) {
			continue
		}
		if job, ok := clipExecutionToWindow(worker, start, now); ok {
			if i, exists := index[job.ID]; exists {
				if job.PreferOver(out[i].job) {
					out[i] = ciRepoJob{worker: worker, job: job}
				}
				continue
			}
			index[job.ID] = len(out)
			out = append(out, ciRepoJob{worker: worker, job: job})
		}
	}
	return out
}

// workflowPathFromRef turns "owner/repo/.github/workflows/ci.yml@refs/..."
// into ".github/workflows/ci.yml".
func workflowPathFromRef(repository, ref string) string {
	ref = strings.TrimSpace(ref)
	if at := strings.LastIndex(ref, "@"); at >= 0 {
		ref = ref[:at]
	}
	prefix := repository + "/"
	if len(ref) > len(prefix) && strings.EqualFold(ref[:len(prefix)], prefix) {
		ref = ref[len(prefix):]
	}
	if ref == "" {
		return "unknown"
	}
	return ref
}

func jobResultFailed(result string) bool {
	switch strings.ToLower(strings.TrimSpace(result)) {
	case "failure", "failed":
		return true
	}
	return false
}

func jobResultCancelled(result string) bool {
	switch strings.ToLower(strings.TrimSpace(result)) {
	case "cancelled", "canceled":
		return true
	}
	return false
}

func jobSeconds(job ciaudit.JobExecution) float64 {
	return job.CompletedAt.Sub(job.StartedAt).Seconds()
}

// sampledUtilization returns estimated/allocated percentages over jobs with
// usage samples, or nil when nothing was sampled.
func sampledUtilization(jobs []ciRepoJob) (cpu, memory *float64, sampled int) {
	var allocCPU, usedCPU, allocRAM, usedRAM float64
	for _, item := range jobs {
		if item.job.Usage.Samples == 0 {
			continue
		}
		sampled++
		seconds := jobSeconds(item.job)
		allocCPU += seconds * float64(item.job.Resources.CPUMillis)
		usedCPU += seconds * float64(item.job.Usage.AverageCPUMillis)
		allocRAM += seconds * float64(item.job.Resources.MemoryBytes)
		usedRAM += seconds * float64(item.job.Usage.AverageMemoryBytes)
	}
	if allocCPU > 0 {
		value := usedCPU / allocCPU * 100
		cpu = &value
	}
	if allocRAM > 0 {
		value := usedRAM / allocRAM * 100
		memory = &value
	}
	return cpu, memory, sampled
}

func summarizeHotspots(repository string, jobs []ciRepoJob, totalRunnerSeconds float64) []ciEfficiencyHotspot {
	type key struct{ workflow, job string }
	groups := map[key][]ciRepoJob{}
	for _, item := range jobs {
		name := strings.TrimSpace(item.worker.JobName)
		if name == "" {
			name = "unknown"
		}
		k := key{workflowPathFromRef(repository, item.worker.WorkflowRef), name}
		groups[k] = append(groups[k], item)
	}
	out := make([]ciEfficiencyHotspot, 0, len(groups))
	for k, items := range groups {
		hotspot := ciEfficiencyHotspot{Workflow: k.workflow, JobName: k.job, Jobs: len(items)}
		durations := make([]float64, 0, len(items))
		for _, item := range items {
			seconds := jobSeconds(item.job)
			durations = append(durations, seconds)
			hotspot.RunnerSeconds += seconds
			if jobResultFailed(item.worker.JobResult) {
				hotspot.FailedJobs++
				hotspot.FailedRunnerSeconds += seconds
			} else if jobResultCancelled(item.worker.JobResult) {
				hotspot.CancelledJobs++
			}
		}
		sort.Float64s(durations)
		hotspot.P50DurationSeconds = percentileNearestRank(durations, 0.50)
		hotspot.P95DurationSeconds = percentileNearestRank(durations, 0.95)
		hotspot.SharePercent = percentOfFloat(hotspot.RunnerSeconds, totalRunnerSeconds)
		hotspot.CPUUtilizationPercent, _, _ = sampledUtilization(items)
		out = append(out, hotspot)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].RunnerSeconds != out[j].RunnerSeconds {
			return out[i].RunnerSeconds > out[j].RunnerSeconds
		}
		if out[i].Workflow != out[j].Workflow {
			return out[i].Workflow < out[j].Workflow
		}
		return out[i].JobName < out[j].JobName
	})
	if len(out) > ciEfficiencyHotspotLimit {
		out = out[:ciEfficiencyHotspotLimit]
	}
	return out
}

func percentOfFloat(part, total float64) float64 {
	if part <= 0 || total <= 0 {
		return 0
	}
	return part / total * 100
}

// summarizeRightsizing reports allocation efficiency for every pool that ran
// this repository's jobs. recommend is the pool-wide recommendation source,
// injected so tests need no hosts.
func summarizeRightsizing(jobs []ciRepoJob, pools []core.RunnerPool, recommend func(core.RunnerPool) telemetry.ResourceRecommendation) []ciEfficiencyRightsizing {
	poolByID := make(map[string]core.RunnerPool, len(pools))
	for _, pool := range pools {
		poolByID[pool.ID] = pool
	}
	byPool := map[string][]ciRepoJob{}
	for _, item := range jobs {
		if _, ok := poolByID[item.worker.PoolID]; ok {
			byPool[item.worker.PoolID] = append(byPool[item.worker.PoolID], item)
		}
	}
	ids := make([]string, 0, len(byPool))
	for id := range byPool {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	out := make([]ciEfficiencyRightsizing, 0, len(ids))
	for _, id := range ids {
		pool, items := poolByID[id], byPool[id]
		cpu, memory, sampled := sampledUtilization(items)
		entry := ciEfficiencyRightsizing{
			PoolID: id, RunnerClass: ciRunnerClass(pool, id), Jobs: len(items), SampledJobs: sampled,
			Allocated: pool.Resources, CPUUtilizationPercent: cpu, MemoryUtilizationPercent: memory,
			AutoTuneResources: pool.AutoTuneResources, Recommendation: recommend(pool),
		}
		entry.ReleasableAllocation = releasableAllocation(items, pool.Resources, entry.Recommendation)
		out = append(out, entry)
	}
	return out
}

// releasableAllocation estimates what this repository's window of runner
// time would have left free had each job reserved the recommended size
// instead of the pool's current size. The baseline is the current pool
// configuration, not each historical job's reservation, so a resize already
// applied is not presented as savings still available.
func releasableAllocation(jobs []ciRepoJob, current core.Resources, rec telemetry.ResourceRecommendation) *ciaudit.ResourceTotals {
	if !rec.Ready {
		return nil
	}
	cpuDelta, ramDelta := int64(0), int64(0)
	if rec.Recommended.CPUMillis > 0 && current.CPUMillis > rec.Recommended.CPUMillis {
		cpuDelta = current.CPUMillis - rec.Recommended.CPUMillis
	}
	if rec.Recommended.MemoryBytes > 0 && current.MemoryBytes > rec.Recommended.MemoryBytes {
		ramDelta = current.MemoryBytes - rec.Recommended.MemoryBytes
	}
	if cpuDelta == 0 && ramDelta == 0 {
		return nil
	}
	var totals ciaudit.ResourceTotals
	for _, item := range jobs {
		seconds := jobSeconds(item.job)
		totals.AllocatedCPUSeconds += seconds * float64(cpuDelta) / 1000
		totals.AllocatedRAMGiBSeconds += seconds * float64(ramDelta) / float64(uint64(1)<<30)
	}
	if totals.AllocatedCPUSeconds <= 0 && totals.AllocatedRAMGiBSeconds <= 0 {
		return nil
	}
	return &totals
}

// ciJobCoverageCounts are the per-job inputs to coverage gap detection.
type ciJobCoverageCounts struct {
	jobs                   int
	queueSamples           int
	queueMissingBeyondFill int
	queueStartEstimated    int
	missingRunIdentity     int
	missingUsage           int
	validationIdentity     int
	validationExcluded     int
	validationPending      int
	// blockedJobs and blockedRuns count, per quarantine reason, the jobs in
	// the selected window the latest pass skipped, and their runs.
	blockedJobs map[string]int
	blockedRuns map[string]map[int64]bool
}

// noteBlocked records a window job whose run the latest pass skipped.
func (c *ciJobCoverageCounts) noteBlocked(runID int64, reason string) {
	if c.blockedJobs == nil {
		c.blockedJobs = map[string]int{}
		c.blockedRuns = map[string]map[int64]bool{}
	}
	if c.blockedRuns[reason] == nil {
		c.blockedRuns[reason] = map[int64]bool{}
	}
	c.blockedJobs[reason]++
	c.blockedRuns[reason][runID] = true
}

func (c ciJobCoverageCounts) permissionBlocked() bool {
	return c.blockedJobs["permission_denied"] > 0
}

func buildJobCoverageGaps(repository string, counts ciJobCoverageCounts) []ciEfficiencyGap {
	var gaps []ciEfficiencyGap
	if jobs := counts.blockedJobs["permission_denied"]; jobs > 0 {
		runs := len(counts.blockedRuns["permission_denied"])
		gaps = append(gaps, ciEfficiencyGap{
			Code: ciGapActionsPermission, Severity: severityFor(jobs, counts.jobs), Jobs: jobs, Runs: runs,
			Affects: []string{ciAffectsWasteFindings, "validation-identity", "workflow-advisories", "queue-latency"},
			Detail: fmt.Sprintf("GitHub denied Actions: read for %d workflow run(s) covering %d of %d job(s) in this window. "+
				"Run metadata, pull request merge timing, workflow structure and validation identity are unavailable for those jobs, so waste detectors cannot evaluate them.", runs, jobs, counts.jobs),
			Remediation: fmt.Sprintf("Approve Actions: read for %s on the RunnerHub GitHub App installation. "+
				"RunnerHub probes one blocked run every %d minutes; once a read succeeds it rechecks the rest, %d runs per minute, newest first. Queue timestamps are retried within 30 minutes.",
				repository, int(cireconcile.PermissionProbeInterval/time.Minute), cireconcile.PermissionRecoveryRunsPerPass),
		})
	}
	reasons := make([]string, 0, len(counts.blockedJobs))
	for reason := range counts.blockedJobs {
		reasons = append(reasons, reason)
	}
	sort.Strings(reasons)
	for _, reason := range reasons {
		jobs, runs := counts.blockedJobs[reason], len(counts.blockedRuns[reason])
		if reason == "permission_denied" || jobs <= 0 {
			continue
		}
		detail := fmt.Sprintf("%d workflow run(s) covering %d job(s) in this window are quarantined (%s) and were skipped by the latest reconciliation pass.", runs, jobs, reason)
		if reason == "run_not_found" {
			detail = fmt.Sprintf("GitHub no longer returns %d workflow run(s) (deleted or past retention); their %d job(s) in this window cannot be analyzed.", runs, jobs)
		}
		gaps = append(gaps, ciEfficiencyGap{
			Code: ciGapRunsUnavailable, Severity: severityFor(jobs, counts.jobs), Jobs: jobs, Runs: runs,
			Affects: []string{ciAffectsWasteFindings, "validation-identity"}, Detail: detail,
		})
	}
	if counts.jobs == 0 {
		return gaps
	}
	afterPermission := func(fallback string) string {
		if counts.permissionBlocked() {
			return "Resolve " + ciGapActionsPermission + " first; this gap follows from it."
		}
		return fallback
	}
	if counts.missingRunIdentity > 0 {
		gaps = append(gaps, ciEfficiencyGap{
			Code: ciGapRunIdentityMissing, Severity: severityFor(counts.missingRunIdentity, counts.jobs), Jobs: counts.missingRunIdentity,
			Affects: []string{ciAffectsWasteFindings, "validation-identity", "queue-latency"},
			Detail:  fmt.Sprintf("RunnerHub recorded no GitHub workflow run ID for %d of %d job(s), so they cannot be joined to GitHub metadata.", counts.missingRunIdentity, counts.jobs),
		})
	}
	if missing := counts.jobs - counts.queueSamples; missing > 0 && percentOf(counts.queueSamples, counts.jobs) < 95 {
		detail := fmt.Sprintf("Queue latency is unmeasured for %d of %d job(s).", missing, counts.jobs)
		if counts.queueMissingBeyondFill > 0 {
			detail += fmt.Sprintf(" %d of them started more than %d days ago, outside the queue backfill window, and will stay unmeasured.",
				counts.queueMissingBeyondFill, int(poolQueueWindow/(24*time.Hour)))
		}
		if counts.queueStartEstimated > 0 {
			detail += fmt.Sprintf(" %d of them have only an estimated start.", counts.queueStartEstimated)
		}
		gaps = append(gaps, ciEfficiencyGap{
			Code: ciGapQueueTimingMissing, Severity: severityFor(missing, counts.jobs), Jobs: missing,
			Affects: []string{"queue-latency"}, Detail: detail,
			Remediation: afterPermission(fmt.Sprintf("Recent jobs are backfilled from GitHub job metadata (last %d days, up to %d runs per minute); check the RunnerHub log for \"worker queue backfill\" errors if coverage does not rise.",
				int(poolQueueWindow/(24*time.Hour)), workerQueueBackfillRuns)),
		})
	}
	if counts.validationPending > 0 {
		severity := ciGapPartial
		if counts.validationIdentity+counts.validationExcluded == 0 {
			severity = ciGapBlocking
		}
		gaps = append(gaps, ciEfficiencyGap{
			Code: ciGapValidationIdentityMissed, Severity: severity, Jobs: counts.validationPending,
			Affects: []string{ciAffectsWasteFindings},
			Detail: fmt.Sprintf("%d of %d job(s) have no validation identity or exclusion from analyzer %s; equivalent-validation and dependency-unaffected detectors skip them.",
				counts.validationPending, counts.jobs, ciaudit.AnalyzerVersion),
			Remediation: afterPermission("Identities are assigned after the reconciler reads run metadata and workflow files; a count that does not fall across passes points at a metadata gap."),
		})
	}
	if counts.missingUsage > 0 && percentOf(counts.missingUsage, counts.jobs) >= 10 {
		gaps = append(gaps, ciEfficiencyGap{
			Code: ciGapUsageSamplesMissing, Severity: ciGapPartial, Jobs: counts.missingUsage,
			Affects: []string{"estimated-usage", "rightsizing"},
			Detail: fmt.Sprintf("%d of %d job(s) have no CPU/memory usage samples (usually jobs shorter than the usage sampling interval); estimated usage and right-sizing exclude them.",
				counts.missingUsage, counts.jobs),
		})
	}
	return gaps
}

func hasGap(gaps []ciEfficiencyGap, code string) bool {
	for _, gap := range gaps {
		if gap.Code == code {
			return true
		}
	}
	return false
}

func severityFor(missing, total int) string {
	if total > 0 && missing >= total {
		return ciGapBlocking
	}
	return ciGapPartial
}

// workflowMetadataGap reports jobs whose workflow run has no persisted GitHub
// metadata, which disables every metadata-backed detector for them.
// Metadata is per run attempt; a job whose attempt is still unresolved has
// no attempt metadata yet and counts as missing.
func workflowMetadataGap(jobs []ciRepoJob, runs []store.CIWorkflowRun, permissionBlocked bool) *ciEfficiencyGap {
	type attemptKey struct {
		runID   int64
		attempt int
	}
	known := make(map[attemptKey]bool, len(runs))
	for _, run := range runs {
		known[attemptKey{run.RunID, run.Attempt}] = true
	}
	withRunID, missing := 0, 0
	for _, item := range jobs {
		if item.worker.WorkflowRunID <= 0 {
			continue
		}
		withRunID++
		if item.worker.WorkflowRunAttempt <= 0 || !known[attemptKey{item.worker.WorkflowRunID, item.worker.WorkflowRunAttempt}] {
			missing++
		}
	}
	if missing == 0 {
		return nil
	}
	gap := &ciEfficiencyGap{
		Code: ciGapWorkflowMetadataMissing, Severity: severityFor(missing, withRunID), Jobs: missing,
		Affects:     []string{ciAffectsWasteFindings, "workflow-advisories", "execution-paths"},
		Detail:      fmt.Sprintf("%d of %d job(s) with a workflow run ID have no persisted GitHub metadata for their run attempt.", missing, withRunID),
		Remediation: "The CI reconciler fetches run metadata each minute; if this does not shrink, check the audit log for ci-reconciler errors.",
	}
	if permissionBlocked {
		gap.Remediation = "Resolve " + ciGapActionsPermission + " first; this gap follows from it."
	}
	return gap
}

// finalizeCIEfficiencyGaps orders gaps (blocking first) and rewrites the
// coverage detail so a clean-looking report never hides a blind spot.
func finalizeCIEfficiencyGaps(response *ciEfficiencyResponse) {
	gaps := response.Coverage.Gaps
	sort.SliceStable(gaps, func(i, j int) bool {
		if (gaps[i].Severity == ciGapBlocking) != (gaps[j].Severity == ciGapBlocking) {
			return gaps[i].Severity == ciGapBlocking
		}
		return gaps[i].Code < gaps[j].Code
	})
	var blocking []string
	blindsFindings := false
	for _, gap := range gaps {
		if gap.Severity == ciGapBlocking {
			blocking = append(blocking, gap.Code)
			blindsFindings = blindsFindings || slices.Contains(gap.Affects, ciAffectsWasteFindings)
		}
	}
	response.Coverage.Detail = ciEfficiencyCoverageDetail(response.Coverage.WasteFindings, response.Coverage.AnalysisWindowComplete, response.Analyzer.State)
	switch {
	case blindsFindings:
		response.Coverage.Detail = fmt.Sprintf("%d blocking coverage gap(s) (%s): zero findings does not imply zero avoidable work; see coverage.gaps for remediation",
			len(blocking), strings.Join(blocking, ", "))
	case len(blocking) > 0:
		response.Coverage.Detail += fmt.Sprintf("; %d blocking coverage gap(s) outside waste detection (%s), see coverage.gaps",
			len(blocking), strings.Join(blocking, ", "))
	}
}
