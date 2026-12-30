package api

import (
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/eutelic/runnerhub/internal/core"
)

type sharedPoolDemand struct {
	RunningJobs     int `json:"runningJobs"`
	StartingRunners int `json:"startingRunners"`
	// AvailableJobs is GitHub's count of jobs waiting for this scale set, or
	// null if its listener has not reported one recently.
	AvailableJobs *int `json:"availableJobs"`
}

// sharedPoolWait summarizes started jobs. A percentile is null without samples.
type sharedPoolWait struct {
	StartedJobs int         `json:"startedJobs"`
	QueueWait   latencyStat `json:"queueWait"`
	// ListenerOverhead is the time from GitHub's assignment to the listener
	// until RunnerHub admitted a worker, including any wait for capacity.
	ListenerOverhead latencyStat `json:"listenerOverhead"`
	JobHours         float64     `json:"jobHours"`
}

type sharedPoolRepository struct {
	Repository  string         `json:"repository"`
	RunningJobs int            `json:"runningJobs"`
	SharedSince *time.Time     `json:"sharedSince"`
	Before      sharedPoolWait `json:"before"`
	After       sharedPoolWait `json:"after"`
}

type sharedPoolUsage struct {
	PoolID               string                 `json:"poolId"`
	PoolName             string                 `json:"poolName"`
	Organization         string                 `json:"organization"`
	Label                string                 `json:"label"`
	Disabled             bool                   `json:"disabled"`
	EligibleRepositories int                    `json:"eligibleRepositories"`
	MaxConcurrency       int                    `json:"maxConcurrency"`
	Demand               sharedPoolDemand       `json:"demand"`
	Before               sharedPoolWait         `json:"before"`
	After                sharedPoolWait         `json:"after"`
	Repositories         []sharedPoolRepository `json:"repositories"`
}

type sharedPoolUsageResponse struct {
	GeneratedAt time.Time         `json:"generatedAt"`
	Window      string            `json:"window"`
	Pools       []sharedPoolUsage `json:"pools"`
	Limitations []string          `json:"limitations"`
}

const sharedUsageHistory = 90 * 24 * time.Hour

func (s *Service) organizationPoolUsage(w http.ResponseWriter, r *http.Request) {
	name := firstNonEmpty(r.URL.Query().Get("window"), "7d")
	windows, err := parseLatencyWindows(name)
	if err != nil {
		problem(w, http.StatusBadRequest, err)
		return
	}
	var window time.Duration
	for _, known := range latencyWindows {
		if known.Name == windows[0] {
			window = known.Duration
		}
	}
	now := time.Now().UTC()
	pools, err := s.Store.ListPools(r.Context())
	if err != nil {
		problem(w, http.StatusInternalServerError, err)
		return
	}
	workers, err := s.listWorkersForReport(r.Context(), now.Add(-sharedUsageHistory-workerWindowSkewMargin))
	if err != nil {
		problem(w, http.StatusInternalServerError, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, sharedPoolUsageResponse{
		GeneratedAt: now, Window: windows[0], Pools: summarizeSharedPools(pools, workers, s.scaleSetStatusSnapshot(), now, window),
		Limitations: []string{
			"Before counts a repository's jobs on its dedicated pools of the same kind, in the window that ends when it first ran a job on the shared pool. Jobs on dedicated pools after that are in neither group.",
			"The comparison looks back at most 90 days and does not correct for a different workload, host or concurrency limit.",
			"Wait times use GitHub's queue time. Jobs without one count in startedJobs but not in samples.",
		},
	})
}

func summarizeSharedPools(pools []core.RunnerPool, workers []core.Worker, statuses map[string]scaleSetStatusResponse, now time.Time, window time.Duration) []sharedPoolUsage {
	byID := make(map[string]core.RunnerPool, len(pools))
	for _, p := range pools {
		byID[p.ID] = p
	}
	byRepository := map[string][]core.Worker{}
	for _, wk := range workers {
		if repo := latencyWorkerRepository(wk); repo != "" {
			byRepository[repo] = append(byRepository[repo], wk)
		}
	}
	out := []sharedPoolUsage{}
	for _, shared := range pools {
		if shared.Scope.Kind != core.ScopeOrganization || shared.EffectiveTrust() != core.TrustTrusted {
			continue
		}
		activity := measurePoolActivity(shared.ID, workers)
		usage := sharedPoolUsage{
			PoolID: shared.ID, PoolName: shared.Name, Organization: shared.Scope.Owner, Label: poolEffectiveLabels(shared)[0],
			Disabled: shared.ScaleSetDisabled, MaxConcurrency: shared.MaxConcurrency,
			Demand:       sharedPoolDemand{RunningJobs: activity.running, StartingRunners: activity.starting},
			Repositories: []sharedPoolRepository{},
		}
		if !shared.ScaleSetDisabled {
			usage.EligibleRepositories = len(shared.AllowedRepositories)
		}
		if jobs := freshListenerJobs(shared, statuses[shared.ID], now); jobs != nil {
			usage.Demand.AvailableJobs = &jobs.Available
		}
		var allBefore, allAfter []core.Worker
		for _, repo := range shared.AllowedRepositories {
			row, before, after := compareSharedRepository(shared, repo, byRepository[strings.ToLower(repo)], byID, now, window)
			usage.Repositories = append(usage.Repositories, row)
			allBefore, allAfter = append(allBefore, before...), append(allAfter, after...)
		}
		usage.Before, usage.After = summarizeSharedWait(allBefore, now), summarizeSharedWait(allAfter, now)
		sort.Slice(usage.Repositories, func(i, j int) bool {
			return usage.Repositories[i].Repository < usage.Repositories[j].Repository
		})
		out = append(out, usage)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].PoolID < out[j].PoolID })
	return out
}

func compareSharedRepository(shared core.RunnerPool, repo string, workers []core.Worker, pools map[string]core.RunnerPool, now time.Time, window time.Duration) (row sharedPoolRepository, before, after []core.Worker) {
	row.Repository = repo
	moved := now
	for _, wk := range workers {
		if wk.PoolID != shared.ID {
			continue
		}
		if wk.State == core.WorkerBusy {
			row.RunningJobs++
		}
		if start := queueStart(wk); !start.IsZero() && !start.After(moved) {
			moved = start
			row.SharedSince = &start
		}
	}
	for _, wk := range workers {
		start := queueStart(wk)
		if start.IsZero() || start.After(now) {
			continue
		}
		switch {
		case wk.PoolID == shared.ID:
			if !start.Before(now.Add(-window)) {
				after = append(after, wk)
			}
		case start.Before(moved) && !start.Before(moved.Add(-window)) && sameWorkloadClass(shared, pools[wk.PoolID]):
			before = append(before, wk)
		}
	}
	row.Before, row.After = summarizeSharedWait(before, now), summarizeSharedWait(after, now)
	return row, before, after
}

func summarizeSharedWait(workers []core.Worker, now time.Time) sharedPoolWait {
	jobs := make([]latencyJob, 0, len(workers))
	var busy time.Duration
	for _, wk := range workers {
		jobs = append(jobs, latencyJobFromWorker(wk))
		if start := queueStart(wk); wk.CompletedAt.After(start) {
			busy += wk.CompletedAt.Sub(start)
		}
	}
	summary := summarizeLatencyWindow(jobs, now, 2*sharedUsageHistory)
	return sharedPoolWait{
		StartedJobs: summary.StartedJobs, QueueWait: summary.QueueToStart,
		ListenerOverhead: summary.Stages["acquired_to_created"], JobHours: busy.Hours(),
	}
}
