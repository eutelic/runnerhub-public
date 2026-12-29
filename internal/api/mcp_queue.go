package api

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/fleet"
	"github.com/eutelic/runnerhub/internal/githubqueue"
	"github.com/eutelic/runnerhub/internal/githubrunner"
)

const (
	queuePageSize = 6
	queueJobLimit = 25
	queueCacheTTL = 20 * time.Second
)

type mcpQueueCache struct {
	mu      sync.Mutex
	entries map[string]mcpQueueRepository
	pending map[string]*mcpQueueFlight
	slots   chan struct{}
}

type mcpQueueFlight struct {
	done chan struct{}
	item mcpQueueRepository
}

type mcpQueueRepository struct {
	githubqueue.QueuedJobsReport
	ObservedAt time.Time                  `json:"observedAt"`
	Error      *githubrunner.QueueFailure `json:"error,omitempty"`
	Evidence   []mcpQueueJobEvidence      `json:"evidence,omitempty"`
}

type mcpQueueJobEvidence struct {
	JobID          int64                  `json:"jobId"`
	CandidatePools []mcpQueuePoolEvidence `json:"candidatePools"`
}

type mcpQueuePoolEvidence struct {
	PoolID        string        `json:"poolId"`
	ListenerState string        `json:"listenerState"`
	LastHeartbeat time.Time     `json:"lastHeartbeat,omitzero"`
	Capacity      *fleet.Health `json:"capacity,omitempty"`
}

type mcpQueueResponse struct {
	ObservedAt   time.Time            `json:"observedAt"`
	Repositories []mcpQueueRepository `json:"repositories"`
	TotalRepos   int                  `json:"totalRepos"`
	Complete     bool                 `json:"complete"`
	NextCursor   string               `json:"nextCursor,omitempty"`
	Limitations  []string             `json:"limitations"`
}

func (s *Service) mcpLiveQueue(w http.ResponseWriter, r *http.Request) {
	backend, ok := s.GitHub.(githubrunner.LiveQueueBackend)
	if !ok {
		problem(w, http.StatusServiceUnavailable, errors.New("RunnerHub GitHub App queue inspection is unavailable"))
		return
	}
	pools, err := s.Store.ListPools(r.Context())
	if err != nil {
		problem(w, http.StatusInternalServerError, errors.New("could not list RunnerHub repositories"))
		return
	}
	repoPools := queueRepositoryPools(pools)
	selected, total, next, status := selectQueueRepositories(repoPools, r.URL.Query().Get("repository"), r.URL.Query().Get("cursor"))
	if status != 0 {
		problem(w, status, errors.New("select a configured RunnerHub repository or continue using the returned cursor"))
		return
	}
	report := mcpQueueResponse{
		Repositories: make([]mcpQueueRepository, len(selected)), TotalRepos: total, NextCursor: next,
		Limitations: []string{
			"Each repository samples up to five runs per status and up to 100 jobs per run. Job results are capped at 25 per repository.",
			"Pool candidates match configured repository scope and requested labels. Capacity and listener state do not establish GitHub assignment or workflow eligibility.",
		},
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	var wg sync.WaitGroup
	for i, repo := range selected {
		wg.Go(func() { report.Repositories[i] = s.cachedQueueRepository(ctx, backend, repo) })
	}
	wg.Wait()

	report.ObservedAt = time.Now().UTC()
	report.Complete = next == "" && r.URL.Query().Get("cursor") == ""
	evidence := s.queuePoolEvidence(r.Context(), selected, repoPools, report.ObservedAt)
	for i, repo := range selected {
		item := &report.Repositories[i]
		report.Complete = report.Complete && item.Error == nil && !item.Truncated
		item.Evidence = matchQueueEvidence(item.Jobs, repoPools[repo], evidence)
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, report)
}

func queueRepositoryPools(pools []core.RunnerPool) map[string][]core.RunnerPool {
	out := make(map[string][]core.RunnerPool)
	for _, pool := range pools {
		var repositories []string
		switch pool.Scope.Kind {
		case core.ScopeRepository:
			repositories = []string{pool.Scope.Owner + "/" + pool.Scope.Repository}
		case core.ScopeOrganization:
			repositories = pool.AllowedRepositories
		}
		for _, repository := range repositories {
			owner, repo, ok := strings.Cut(strings.TrimSpace(repository), "/")
			if ok && strings.EqualFold(owner, pool.Scope.Owner) && validQueueRepository(owner, repo) {
				key := strings.ToLower(repository)
				out[key] = append(out[key], pool)
			}
		}
	}
	return out
}

func selectQueueRepositories(pools map[string][]core.RunnerPool, repository, cursor string) ([]string, int, string, int) {
	if repository != "" {
		if cursor != "" {
			return nil, 0, "", http.StatusBadRequest
		}
		name := strings.ToLower(strings.TrimSpace(repository))
		if _, exists := pools[name]; !exists {
			return nil, 0, "", http.StatusNotFound
		}
		return []string{name}, 1, "", 0
	}
	names := make([]string, 0, len(pools))
	for name := range pools {
		names = append(names, name)
	}
	sort.Strings(names)
	start := sort.Search(len(names), func(i int) bool { return names[i] > cursor })
	end := min(start+queuePageSize, len(names))
	next := ""
	if end < len(names) {
		next = names[end-1]
	}
	return names[start:end], len(names), next, 0
}

// Coalesce reads per repository and reuse successful evidence and short-lived
// failures across clients. The shared request outlives any one caller.
func (s *Service) cachedQueueRepository(ctx context.Context, backend githubrunner.LiveQueueBackend, name string) mcpQueueRepository {
	cache := &s.mcpQueue
	cache.mu.Lock()
	if item, ok := cache.entries[name]; ok && time.Since(item.ObservedAt) < queueCacheTTL {
		cache.mu.Unlock()
		return item
	}
	flight := cache.pending[name]
	if flight == nil {
		if cache.pending == nil {
			cache.pending = make(map[string]*mcpQueueFlight)
			cache.entries = make(map[string]mcpQueueRepository)
			cache.slots = make(chan struct{}, 4)
		}
		flight = &mcpQueueFlight{done: make(chan struct{})}
		cache.pending[name] = flight
		go cache.run(context.WithoutCancel(ctx), backend, name, flight)
	}
	cache.mu.Unlock()
	select {
	case <-flight.done:
		return flight.item
	case <-ctx.Done():
		return unavailableQueueRepository(name)
	}
}

func (c *mcpQueueCache) run(ctx context.Context, backend githubrunner.LiveQueueBackend, name string, flight *mcpQueueFlight) {
	ctx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	select {
	case c.slots <- struct{}{}:
		flight.item = readQueueRepository(ctx, backend, name)
		<-c.slots
	case <-ctx.Done():
		flight.item = unavailableQueueRepository(name)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.entries) >= 256 {
		clear(c.entries)
	}
	c.entries[name] = flight.item
	delete(c.pending, name)
	close(flight.done)
}

func readQueueRepository(ctx context.Context, backend githubrunner.LiveQueueBackend, name string) mcpQueueRepository {
	owner, repo, _ := strings.Cut(name, "/")
	report, err := backend.LiveQueue(ctx, core.GitHubScope{Kind: core.ScopeRepository, Owner: owner, Repository: repo})
	item := mcpQueueRepository{QueuedJobsReport: report, ObservedAt: time.Now().UTC()}
	item.Repository = name
	if item.Jobs == nil {
		item.Jobs = []githubqueue.QueuedJob{}
	}
	if len(item.Jobs) > queueJobLimit {
		item.Jobs = item.Jobs[:queueJobLimit]
		item.Truncated = true
	}
	if err != nil && !errors.As(err, &item.Error) {
		item.Error = unavailableQueueRepository(name).Error
	}
	return item
}

func unavailableQueueRepository(name string) mcpQueueRepository {
	return mcpQueueRepository{
		QueuedJobsReport: githubqueue.QueuedJobsReport{Repository: name, Jobs: []githubqueue.QueuedJob{}},
		ObservedAt:       time.Now().UTC(),
		Error: &githubrunner.QueueFailure{
			Code: "github-queue-unavailable", Message: "Could not finish reading this repository's queue. Retry or inspect the RunnerHub GitHub App setup.",
		},
	}
}

func (s *Service) queuePoolEvidence(ctx context.Context, repos []string, pools map[string][]core.RunnerPool, now time.Time) map[string]mcpQueuePoolEvidence {
	if len(repos) == 0 {
		return nil
	}
	hosts, workers, placementErr := s.Store.PlacementSnapshot(ctx)
	maintenance, maintenanceErr := s.maintenanceState(ctx)
	refusals, refusalErr := s.runnerRefusals(ctx, now)

	statuses := s.scaleSetStatusSnapshot()

	evidence := make(map[string]mcpQueuePoolEvidence)
	for _, repo := range repos {
		for _, pool := range pools[repo] {
			if _, exists := evidence[pool.ID]; exists {
				continue
			}
			item := queueListenerEvidence(pool, statuses[pool.ID], now)
			if placementErr == nil && maintenanceErr == nil && refusalErr == nil {
				health := fleet.PoolHealth(pool, hosts, workers, now)
				if maintenance.Paused {
					health.MaintenancePaused = true
					health.Healthy = false
					health.CapacityLimit = min(health.CapacityLimit, health.ActiveWorkers)
					health.Reasons = append(health.Reasons, "RunnerHub maintenance is pausing new workers.")
				}
				applyRunnerRefusal(pool, refusals, &health, nil, now)
				item.Capacity = &health
			}
			evidence[pool.ID] = item
		}
	}
	return evidence
}

func queueListenerEvidence(pool core.RunnerPool, status scaleSetStatusResponse, now time.Time) mcpQueuePoolEvidence {
	state := status.State
	switch {
	case pool.ScaleSetDisabled:
		state = "disabled"
	case state == "":
		state = "unknown"
	case now.Sub(status.UpdatedAt) > listenerStatusFreshness:
		state = "stale"
	}
	return mcpQueuePoolEvidence{PoolID: pool.ID, ListenerState: state, LastHeartbeat: status.UpdatedAt}
}

func matchQueueEvidence(jobs []githubqueue.QueuedJob, pools []core.RunnerPool, evidence map[string]mcpQueuePoolEvidence) []mcpQueueJobEvidence {
	result := make([]mcpQueueJobEvidence, 0, len(jobs))
	for _, job := range jobs {
		match := mcpQueueJobEvidence{JobID: job.ID, CandidatePools: []mcpQueuePoolEvidence{}}
		for _, pool := range pools {
			if queueLabelsMatch(job.Labels, pool) {
				match.CandidatePools = append(match.CandidatePools, evidence[pool.ID])
			}
		}
		result = append(result, match)
	}
	return result
}

func queueLabelsMatch(labels []string, pool core.RunnerPool) bool {
	if len(labels) == 0 {
		return false
	}
	return !slices.ContainsFunc(labels, func(label string) bool {
		return !strings.EqualFold(label, pool.ScaleSetName) &&
			!slices.ContainsFunc(pool.Labels, func(available string) bool { return strings.EqualFold(label, available) })
	})
}
