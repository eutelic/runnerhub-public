package api

import (
	"errors"
	"net/http"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/eutelic/runnerhub/internal/core"
)

// Queue-to-start latency is derived only from persisted worker lifecycle
// timestamps. A stage boundary that was never recorded is reported as missing,
// never as a zero-second delay. A measured zero remains a valid sample.

const (
	latencyAnalysisVersion = "queue-latency-v1"
	maxLatencyGroups       = 200
)

type latencyStageDefinition struct {
	ID     string `json:"id"`
	From   string `json:"from"`
	To     string `json:"to"`
	Source string `json:"source"`
}

// latencyStages are ordered boundaries on one job's path from GitHub queueing
// to job start. The boundary times are, in order: queued, acquired, created,
// registered, started.
var latencyStages = []latencyStageDefinition{
	{ID: "queued_to_acquired", From: "github_queued", To: "listener_acquired",
		Source: "GitHub job created_at or listener queueTime to GitHub scaleSetAssignTime"},
	{ID: "acquired_to_created", From: "listener_acquired", To: "worker_created",
		Source: "scaleSetAssignTime to RunnerHub worker admission (includes capacity wait and JIT generation)"},
	{ID: "created_to_registered", From: "worker_created", To: "runner_registered",
		Source: "RunnerHub worker admission to first observation of the runner online before a job"},
	{ID: "registered_to_started", From: "runner_registered", To: "job_started",
		Source: "runner registration to verified GitHub started_at when available, otherwise the recorded worker start"},
}

var latencyWindows = []struct {
	Name     string
	Duration time.Duration
}{
	{"7d", 7 * 24 * time.Hour},
	{"30d", 30 * 24 * time.Hour},
	{"90d", 90 * 24 * time.Hour},
}

type latencyStat struct {
	Samples         int      `json:"samples"`
	CoveragePercent float64  `json:"coveragePercent"`
	MeanSeconds     *float64 `json:"meanSeconds"`
	P50Seconds      *float64 `json:"p50Seconds"`
	P90Seconds      *float64 `json:"p90Seconds"`
	P95Seconds      *float64 `json:"p95Seconds"`
	P99Seconds      *float64 `json:"p99Seconds"`
}

type latencyBottleneck struct {
	Stage        string  `json:"stage"`
	TotalSeconds float64 `json:"totalSeconds"`
	SharePercent float64 `json:"sharePercent"`
	Jobs         int     `json:"jobs"`
	Basis        string  `json:"basis"`
}

type latencyWindowSummary struct {
	WindowStart time.Time `json:"windowStart"`
	WindowEnd   time.Time `json:"windowEnd"`
	// StartedJobs is the denominator: jobs whose recorded start falls in the window.
	StartedJobs int `json:"startedJobs"`
	// CompleteJobs have every stage boundary recorded and consistent.
	CompleteJobs    int     `json:"completeJobs"`
	CoveragePercent float64 `json:"coveragePercent"`
	// InvalidJobs have a GitHub queued time after the job start (clock skew).
	InvalidJobs int `json:"invalidJobs"`
	// WarmWorkerJobs started on a worker created before the job was acquired.
	WarmWorkerJobs int                    `json:"warmWorkerJobs"`
	QueueToStart   latencyStat            `json:"queueToStart"`
	Stages         map[string]latencyStat `json:"stages"`
	Missing        map[string]int         `json:"missing"`
	Bottleneck     *latencyBottleneck     `json:"bottleneck"`
}

type latencyGroup struct {
	PoolID     string                          `json:"poolId,omitempty"`
	PoolName   string                          `json:"poolName,omitempty"`
	Repository string                          `json:"repository,omitempty"`
	Windows    map[string]latencyWindowSummary `json:"windows"`
}

type latencyResponse struct {
	AnalysisVersion string                          `json:"analysisVersion"`
	GeneratedAt     time.Time                       `json:"generatedAt"`
	Pool            string                          `json:"pool,omitempty"`
	Repository      string                          `json:"repository,omitempty"`
	Windows         []string                        `json:"windows"`
	Stages          []latencyStageDefinition        `json:"stages"`
	Overall         map[string]latencyWindowSummary `json:"overall"`
	Pools           []latencyGroup                  `json:"pools"`
	Repositories    []latencyGroup                  `json:"repositories"`
	Truncated       bool                            `json:"truncated,omitempty"`
	Limitations     []string                        `json:"limitations"`
}

// latencyJob is one started job's lifecycle evidence. Indexes 0..4 are the
// stage boundaries; a zero time is a missing boundary.
type latencyJob struct {
	started    time.Time
	estimated  bool // started is an estimate, so it only selects the window
	boundaries [5]time.Time
}

func latencyJobFromWorker(worker core.Worker) latencyJob {
	job := latencyJob{started: queueStart(worker), estimated: hasEstimatedQueueStart(worker)}
	registered := time.Time{}
	if worker.RegistrationObserved {
		registered = worker.RegisteredAt
	}
	job.boundaries = [5]time.Time{worker.QueuedAt, worker.AcquiredAt, worker.CreatedAt, registered, job.started}
	return job
}

// latencyJobOutcome holds the per-job measurements. The effective time of each
// boundary is the latest of itself and every earlier boundary, so work that
// finished before the job needed it (a pre-warmed worker) contributes a
// measured zero rather than a negative or double-counted delay.
type latencyJobOutcome struct {
	invalid       bool
	total         *float64
	stages        [4]*float64
	missing       [5]bool
	complete      bool
	warmWorkerJob bool
}

func measureLatencyJob(job latencyJob) latencyJobOutcome {
	var out latencyJobOutcome
	b := job.boundaries
	started := b[4]
	if !b[0].IsZero() && b[0].After(started) {
		out.invalid = true
		return out
	}
	b = discardInconsistentLatencyBoundaries(b)
	for i := range b {
		out.missing[i] = b[i].IsZero()
	}
	if job.estimated {
		// The start is unknown, and so are the stages up to it.
		out.missing[4] = true
		b[4] = time.Time{}
	}
	if !b[0].IsZero() && !job.estimated {
		total := started.Sub(b[0]).Seconds()
		out.total = &total
	}
	effective := b[0]
	for i := 1; i < 5 && !b[0].IsZero(); i++ {
		if b[i].IsZero() {
			break
		}
		next := effective
		if b[i].After(next) {
			next = b[i]
		}
		value := next.Sub(effective).Seconds()
		out.stages[i-1] = &value
		effective = next
	}
	out.complete = out.stages[3] != nil
	out.warmWorkerJob = !b[1].IsZero() && !b[2].IsZero() && b[2].Before(b[1])
	return out
}

// discardInconsistentLatencyBoundaries treats impossible intermediate
// boundaries as missing evidence rather than clamping them into a value.
func discardInconsistentLatencyBoundaries(b [5]time.Time) [5]time.Time {
	// A boundary after the job start cannot lie on this job's queue path.
	for i := 1; i < 4; i++ {
		if b[i].After(b[4]) {
			b[i] = time.Time{}
		}
	}
	// GitHub acquisition cannot precede GitHub queueing, and registration
	// cannot precede worker admission.
	if !b[0].IsZero() && !b[1].IsZero() && b[1].Before(b[0]) {
		b[1] = time.Time{}
	}
	if !b[2].IsZero() && !b[3].IsZero() && b[3].Before(b[2]) {
		b[3] = time.Time{}
	}
	return b
}

func latencyStatFor(samples []float64, denominator int) latencyStat {
	stat := latencyStat{Samples: len(samples), CoveragePercent: percentOf(len(samples), denominator)}
	if len(samples) == 0 {
		return stat
	}
	values := append([]float64(nil), samples...)
	sort.Float64s(values)
	rank := func(q float64) *float64 {
		v := percentileNearestRank(values, q)
		return &v
	}
	sum := 0.0
	for _, v := range values {
		sum += v
	}
	mean := sum / float64(len(values))
	stat.MeanSeconds = &mean
	stat.P50Seconds = rank(0.50)
	stat.P90Seconds = rank(0.90)
	stat.P95Seconds = rank(0.95)
	stat.P99Seconds = rank(0.99)
	return stat
}

var latencyBoundaryNames = [5]string{"github_queued", "listener_acquired", "worker_created", "runner_registered", "job_started"}

func summarizeLatencyWindow(jobs []latencyJob, now time.Time, window time.Duration) latencyWindowSummary {
	start := now.Add(-window)
	summary := latencyWindowSummary{WindowStart: start, WindowEnd: now, Stages: map[string]latencyStat{}, Missing: map[string]int{}}
	total := []float64{}
	stages := make([][]float64, len(latencyStages))
	var completeTotals [4]float64
	for _, job := range jobs {
		if job.started.Before(start) || job.started.After(now) {
			continue
		}
		summary.StartedJobs++
		outcome := measureLatencyJob(job)
		if outcome.invalid {
			summary.InvalidJobs++
			continue
		}
		for i, missing := range outcome.missing {
			if missing {
				summary.Missing[latencyBoundaryNames[i]]++
			}
		}
		if outcome.total != nil {
			total = append(total, *outcome.total)
		}
		for i, value := range outcome.stages {
			if value != nil {
				stages[i] = append(stages[i], *value)
			}
		}
		if outcome.warmWorkerJob {
			summary.WarmWorkerJobs++
		}
		if outcome.complete {
			summary.CompleteJobs++
			for i, value := range outcome.stages {
				completeTotals[i] += *value
			}
		}
	}
	summary.CoveragePercent = percentOf(summary.CompleteJobs, summary.StartedJobs)
	summary.QueueToStart = latencyStatFor(total, summary.StartedJobs)
	for i, stage := range latencyStages {
		summary.Stages[stage.ID] = latencyStatFor(stages[i], summary.StartedJobs)
	}
	summary.Bottleneck = latencyBottleneckFor(completeTotals, summary.CompleteJobs)
	return summary
}

// latencyBottleneckFor attributes queue-to-start time across complete jobs
// only, so every stage is compared over the same set of jobs.
func latencyBottleneckFor(totals [4]float64, jobs int) *latencyBottleneck {
	if jobs == 0 {
		return nil
	}
	sum, best := 0.0, 0
	for i, value := range totals {
		sum += value
		if value > totals[best] {
			best = i
		}
	}
	if sum <= 0 {
		return nil
	}
	return &latencyBottleneck{
		Stage: latencyStages[best].ID, TotalSeconds: totals[best], SharePercent: totals[best] / sum * 100,
		Jobs: jobs, Basis: "largest share of summed queue-to-start time across complete jobs",
	}
}

func summarizeLatencyWindows(jobs []latencyJob, now time.Time, windows []string) map[string]latencyWindowSummary {
	out := make(map[string]latencyWindowSummary, len(windows))
	for _, window := range latencyWindows {
		for _, name := range windows {
			if name == window.Name {
				out[name] = summarizeLatencyWindow(jobs, now, window.Duration)
			}
		}
	}
	return out
}

func latencyWorkerRepository(worker core.Worker) string {
	if repository := strings.TrimSpace(worker.Repository); repository != "" {
		return strings.ToLower(repository)
	}
	if worker.Scope.Kind == core.ScopeRepository && worker.Scope.Owner != "" && worker.Scope.Repository != "" {
		return strings.ToLower(worker.Scope.Owner + "/" + worker.Scope.Repository)
	}
	return ""
}

func parseLatencyWindows(raw string) ([]string, error) {
	raw = strings.ToLower(strings.TrimSpace(raw))
	if raw == "" {
		return []string{"7d", "30d", "90d"}, nil
	}
	for _, window := range latencyWindows {
		if raw == window.Name {
			return []string{raw}, nil
		}
	}
	return nil, errors.New("window must be one of 7d, 30d, or 90d")
}

type latencyGroupAccumulator struct {
	group latencyGroup
	jobs  []latencyJob
}

func buildLatencyGroups(groups map[string]*latencyGroupAccumulator, now time.Time, windows []string) ([]latencyGroup, bool) {
	items := make([]*latencyGroupAccumulator, 0, len(groups))
	for _, item := range groups {
		items = append(items, item)
	}
	sort.Slice(items, func(i, j int) bool {
		if len(items[i].jobs) != len(items[j].jobs) {
			return len(items[i].jobs) > len(items[j].jobs)
		}
		return items[i].group.PoolID+items[i].group.Repository < items[j].group.PoolID+items[j].group.Repository
	})
	truncated := len(items) > maxLatencyGroups
	if truncated {
		items = items[:maxLatencyGroups]
	}
	out := make([]latencyGroup, 0, len(items))
	for _, item := range items {
		item.group.Windows = summarizeLatencyWindows(item.jobs, now, windows)
		out = append(out, item.group)
	}
	return out, truncated
}

func latencyWindowStart(now time.Time, windows []string) time.Time {
	oldest := now
	for _, window := range latencyWindows {
		if start := now.Add(-window.Duration); start.Before(oldest) && slices.Contains(windows, window.Name) {
			oldest = start
		}
	}
	return oldest
}

func summarizeLatency(workers []core.Worker, pools []core.RunnerPool, now time.Time, poolFilter, repositoryFilter string, windows []string) latencyResponse {
	now = now.UTC()
	poolNames := make(map[string]string, len(pools))
	for _, pool := range pools {
		poolNames[pool.ID] = pool.Name
	}
	repositoryFilter = strings.ToLower(strings.TrimSpace(repositoryFilter))
	// Rank and cap groups only after excluding starts outside every requested window.
	oldest := latencyWindowStart(now, windows)
	all := []latencyJob{}
	byPool := map[string]*latencyGroupAccumulator{}
	byRepository := map[string]*latencyGroupAccumulator{}
	for _, worker := range workers {
		job := latencyJobFromWorker(worker)
		if job.started.IsZero() || job.started.Before(oldest) || job.started.After(now) {
			continue
		}
		repository := latencyWorkerRepository(worker)
		if (poolFilter != "" && worker.PoolID != poolFilter) || (repositoryFilter != "" && repository != repositoryFilter) {
			continue
		}
		all = append(all, job)
		if worker.PoolID != "" {
			if byPool[worker.PoolID] == nil {
				byPool[worker.PoolID] = &latencyGroupAccumulator{group: latencyGroup{PoolID: worker.PoolID, PoolName: poolNames[worker.PoolID]}}
			}
			byPool[worker.PoolID].jobs = append(byPool[worker.PoolID].jobs, job)
		}
		if repository != "" {
			if byRepository[repository] == nil {
				byRepository[repository] = &latencyGroupAccumulator{group: latencyGroup{Repository: repository}}
			}
			byRepository[repository].jobs = append(byRepository[repository].jobs, job)
		}
	}
	response := latencyResponse{
		AnalysisVersion: latencyAnalysisVersion, GeneratedAt: now, Pool: poolFilter, Repository: repositoryFilter,
		Windows: windows, Stages: latencyStages, Overall: summarizeLatencyWindows(all, now, windows),
		Limitations: []string{
			"Only jobs with a recorded start are counted; jobs that never started are not in the denominator.",
			"listener_acquired is recorded from GitHub's scaleSetAssignTime only by listeners that include it; older records report it as missing.",
			"runner_registered counts only registrations RunnerHub observed before the job started; registration inferred at job start is reported as missing.",
			"A start that RunnerHub estimated is counted in startedJobs and reported as missing. Queue-to-start and the last stage leave the job out.",
			"GitHub timestamps and RunnerHub timestamps come from different clocks; a queued time after the start is counted in invalidJobs.",
		},
	}
	var poolsTruncated, repositoriesTruncated bool
	response.Pools, poolsTruncated = buildLatencyGroups(byPool, now, windows)
	response.Repositories, repositoriesTruncated = buildLatencyGroups(byRepository, now, windows)
	response.Truncated = poolsTruncated || repositoriesTruncated
	return response
}

func (s *Service) latency(w http.ResponseWriter, r *http.Request) {
	windows, err := parseLatencyWindows(r.URL.Query().Get("window"))
	if err != nil {
		problem(w, http.StatusBadRequest, err)
		return
	}
	poolFilter := strings.TrimSpace(r.URL.Query().Get("pool"))
	repositoryFilter := strings.TrimSpace(r.URL.Query().Get("repository"))
	if repositoryFilter != "" {
		owner, repo, ok := strings.Cut(repositoryFilter, "/")
		if !ok || owner == "" || repo == "" || strings.Contains(repo, "/") {
			problem(w, http.StatusBadRequest, errors.New("repository must be in owner/repository format"))
			return
		}
	}
	now := time.Now().UTC()
	// Read a superset of the requested windows. The effective start can
	// precede StartedAt, and summarizeLatency applies the requested cutoff.
	cutoff := latencyWindowStart(now, windows).Add(-workerWindowSkewMargin)
	workers, err := s.listWorkersForReport(r.Context(), cutoff)
	if err != nil {
		problem(w, http.StatusInternalServerError, err)
		return
	}
	pools, err := s.Store.ListPools(r.Context())
	if err != nil {
		problem(w, http.StatusInternalServerError, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, summarizeLatency(workers, pools, now, poolFilter, repositoryFilter, windows))
}
