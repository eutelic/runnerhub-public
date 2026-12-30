package api

import (
	"errors"
	"fmt"
	cachepkg "github.com/eutelic/runnerhub/internal/cache"
	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/fleet"
	"github.com/eutelic/runnerhub/internal/githubrunner"
	"github.com/eutelic/runnerhub/internal/images"
	"github.com/eutelic/runnerhub/internal/scheduler"
	"github.com/eutelic/runnerhub/internal/store"
	"github.com/eutelic/runnerhub/internal/telemetry"
	"io"
	"net/http"
	"slices"
	"time"
)

func (s *Service) poolHealth(w http.ResponseWriter, r *http.Request) {
	p, err := s.Store.GetPool(r.Context(), r.PathValue("id"))
	if err != nil {
		problem(w, 404, err)
		return
	}
	hosts, workers, err := s.Store.PlacementSnapshot(r.Context())
	if err != nil {
		problem(w, 500, err)
		return
	}
	now := time.Now().UTC()
	health := fleet.PoolHealth(p, hosts, workers, now)
	maintenance, err := s.maintenanceState(r.Context())
	if err != nil {
		problem(w, 503, err)
		return
	}
	if maintenance.Paused {
		health.MaintenancePaused = true
		health.Healthy = false
		health.Reasons = append(health.Reasons,
			"RunnerHub maintenance: new CI admissions paused for self-redeployment")
		// Keep currently admitted jobs visible; do not advertise spare
		// physical slots during the global maintenance gate.
		health.CapacityLimit = min(health.CapacityLimit, health.ActiveWorkers)
	}
	if p.ScaleSetDisabled {
		health.Healthy = false
		health.Reasons = append(health.Reasons, "scale set is disabled")
		health.CapacityLimit = min(health.CapacityLimit, health.ActiveWorkers)
	}
	demand := s.warmDemandSnapshot(now)
	var pools []core.RunnerPool
	if len(demand) > 0 && !maintenance.Paused {
		pools, err = s.Store.ListPools(r.Context())
	}
	status := s.poolWarmStatus(r.Context(), p, pools, hosts, workers, demand, maintenance.Paused, now)
	if err != nil {
		status.WarmAllowed = false
		status.WarmBlockedReason = "RunnerHub could not check competing pool demand"
		status.WarmTarget, status.Adaptive = nil, nil
	}
	refusals, err := s.runnerRefusals(r.Context(), now)
	if err != nil {
		problem(w, 500, err)
		return
	}
	applyRunnerRefusal(p, refusals, &health, &status, now)
	writeJSON(w, 200, struct {
		fleet.Health
		poolWarmStatus
		AdmissionFairness bool `json:"admissionFairness,omitempty"`
		// The listener retires these runners if GitHub confirms they have no job.
		RetireRunners         []retireRunner `json:"retireRunners,omitempty"`
		OutdatedEgressWorkers []string       `json:"outdatedEgressWorkers,omitempty"`
	}{
		Health: health, AdmissionFairness: s.AdmissionFairness, OutdatedEgressWorkers: outdatedEgressWorkers(p, workers),
		poolWarmStatus: status,
		RetireRunners:  runnersToRetire(p, hosts, workers),
	})
}
func (s *Service) runtimeHealth(w http.ResponseWriter, r *http.Request) {
	pools, err := s.Store.ListPools(r.Context())
	if err != nil {
		problem(w, 500, err)
		return
	}
	workers, err := s.listPoolHistory(r.Context(), pools, 24*time.Hour)
	if err != nil {
		problem(w, 500, err)
		return
	}
	health := fleet.RuntimeHealthByPool(pools, workers, time.Now().UTC())
	byID := make(map[string]core.RunnerPool, len(pools))
	for _, p := range pools {
		byID[p.ID] = p
	}
	// The dashboard pools table reads runtime health, so routing conflicts
	// are attached here as well as in the batch pool health payload.
	type runtimeHealthView struct {
		fleet.RuntimeHealth
		RoutingConflicts []string `json:"routingConflicts,omitempty"`
		// These stay if the listener is too old to retire them.
		OutdatedEgressWorkers []string `json:"outdatedEgressWorkers,omitempty"`
		RepositoryNote        string   `json:"repositoryNote,omitempty"`
		// Repositories of the pool by what GitHub says about their fork pull requests.
		ForkWorkflows map[githubrunner.ForkWorkflows][]string `json:"forkWorkflows,omitempty"`
	}
	restricted := slices.ContainsFunc(pools, core.RunnerPool.RestrictsEgress)
	out := make([]runtimeHealthView, 0, len(health))
	for _, h := range health {
		note := ""
		if restricted { // Otherwise there is nothing to follow.
			note = s.repositoryNote(byID[h.PoolID])
		}
		out = append(out, runtimeHealthView{RuntimeHealth: h, RoutingConflicts: poolRoutingConflicts(byID[h.PoolID], pools),
			OutdatedEgressWorkers: outdatedEgressWorkers(byID[h.PoolID], workers), RepositoryNote: note,
			ForkWorkflows: s.poolForkWorkflows(byID[h.PoolID])})
	}
	writeJSON(w, 200, out)
}

type poolLatencySummary struct {
	Queue               string            `json:"queue"`
	Provision           string            `json:"provision"`
	Registration        string            `json:"registration"`
	Execution           string            `json:"execution"`
	Cleanup             string            `json:"cleanup"`
	QueueSamples        uint64            `json:"queueSamples"`
	ProvisionSamples    int               `json:"provisionSamples"`
	RegistrationSamples int               `json:"registrationSamples"`
	ExecutionSamples    int               `json:"executionSamples"`
	CleanupSamples      int               `json:"cleanupSamples"`
	RecentQueue         poolQueueEvidence `json:"recentQueue"`
}
type durationAccumulator struct {
	total   time.Duration
	samples int
}

func (d *durationAccumulator) add(start, end time.Time) {
	if start.IsZero() || end.IsZero() || !end.After(start) {
		return
	}
	d.total += end.Sub(start)
	d.samples++
}
func (d durationAccumulator) average() time.Duration {
	if d.samples == 0 {
		return 0
	}
	return d.total / time.Duration(d.samples)
}
func boundedSampleCount(v uint64) (int64, bool) {
	if v > uint64((1<<63)-1) {
		return 0, false
	}
	return int64(v), true
} // #nosec G115 -- conversion is guarded by an explicit MaxInt64 bound
func averageDuration(total time.Duration, samples uint64) time.Duration {
	n, ok := boundedSampleCount(samples)
	if !ok || n == 0 {
		return 0
	}
	return total / time.Duration(n)
}
func rollingAverage(current, sample int64, samples uint64) int64 {
	n, ok := boundedSampleCount(samples)
	if !ok || n >= int64((1<<63)-1) {
		return current
	}
	return current + (sample-current)/(n+1)
}
func summarizePoolLatencies(poolID string, workers []core.Worker, metrics *telemetry.Metrics) poolLatencySummary {
	return summarizePoolLatenciesAt(poolID, workers, metrics, time.Now().UTC())
}
func summarizePoolLatenciesAt(poolID string, workers []core.Worker, metrics *telemetry.Metrics, now time.Time) poolLatencySummary {
	var provision, registration, execution, cleanup durationAccumulator
	for _, wk := range workers {
		if wk.PoolID != poolID {
			continue
		}
		provision.add(wk.CreatedAt, wk.RegistrationStartedAt)
		registration.add(wk.RegistrationStartedAt, wk.RegisteredAt)
		execution.add(wk.StartedAt, wk.CompletedAt)
		terminal := wk.CompletedAt
		if terminal.IsZero() {
			terminal = wk.FailedAt
		}
		if wk.State == core.WorkerDeleted {
			cleanup.add(terminal, wk.UpdatedAt)
		}
	}
	queue := telemetry.PoolSnapshot{}
	if metrics != nil {
		queue = metrics.PoolSnapshot(poolID)
	}
	queueAvg := time.Duration(0)
	if queue.QueueSamples > 0 {
		queueAvg = averageDuration(queue.QueueTotal, queue.QueueSamples)
	}
	return poolLatencySummary{
		Queue: queueAvg.String(), Provision: provision.average().String(), Registration: registration.average().String(),
		Execution: execution.average().String(), Cleanup: cleanup.average().String(), QueueSamples: queue.QueueSamples,
		ProvisionSamples: provision.samples, RegistrationSamples: registration.samples, ExecutionSamples: execution.samples, CleanupSamples: cleanup.samples,
		RecentQueue: summarizeRecentPoolQueue(poolID, workers, now),
	}
}

const hostsNotReporting = "No matching hosts are reporting. Keep the current settings and check the agents under Compute → Hosts."

func sizingForDisplay(p core.RunnerPool, workers []core.Worker, hosts []core.Host, silent bool) telemetry.ResourceRecommendation {
	rec := cappedResourceRecommendation(p, workers, hosts)
	if silent {
		rec.Ready, rec.Recommended, rec.Reason = false, p.Resources, hostsNotReporting
	}
	return rec
}

func (s *Service) computePoolRecommendation(p core.RunnerPool, hosts []core.Host, workers, sizing []core.Worker, now time.Time) map[string]any {
	hosts = scheduler.HostsWithFreshCapacity(hosts, now)
	capacity := scheduler.SummarizeCapacity(p, hosts, workers)
	util := 0.0
	if capacity.ActiveWorkers > 0 {
		util = float64(capacity.BusyWorkers) / float64(capacity.ActiveWorkers)
	}
	latencies := summarizePoolLatenciesAt(p.ID, workers, s.Metrics, now)
	queueSnap := telemetry.PoolSnapshot{}
	if s.Metrics != nil {
		queueSnap = s.Metrics.PoolSnapshot(p.ID)
	}
	avgQueue := time.Duration(0)
	if queueSnap.QueueSamples > 0 {
		avgQueue = averageDuration(queueSnap.QueueTotal, queueSnap.QueueSamples)
	}
	recommended := telemetry.RecommendConcurrency(avgQueue, util, p.MaxConcurrency)
	if recommended > capacity.CapacityLimit {
		recommended = capacity.CapacityLimit
	}
	if recommended < capacity.ActiveWorkers {
		recommended = capacity.ActiveWorkers
	}
	silent := scheduler.PoolHostsNotReporting(hosts, p, now)
	if silent {
		capacity.Reason = hostsNotReporting
		recommended = p.MaxConcurrency
	}
	return map[string]any{
		"hostsNotReporting": silent,
		"current":           p.MaxConcurrency, "recommended": recommended, "averageQueue": avgQueue.String(), "utilization": util,
		"latencies": latencies, "capacity": capacity, "resourceSizing": sizingForDisplay(p, sizing, hosts, silent), "autoTuneResources": p.AutoTuneResources,
	}
}
func (s *Service) poolRecommendation(w http.ResponseWriter, r *http.Request) {
	p, err := s.Store.GetPool(r.Context(), r.PathValue("id"))
	if err != nil {
		problem(w, 404, err)
		return
	}
	workers, err := s.listPoolHistory(r.Context(), []core.RunnerPool{p}, poolQueueWindow)
	if err != nil {
		problem(w, 500, err)
		return
	}
	// Before listing the hosts: a slow read would make them look silent.
	s.refreshWarmHistory(r.Context(), time.Now(), p)
	hosts, err := s.Store.ListHosts(r.Context())
	if err != nil {
		problem(w, 500, err)
		return
	}
	pools := []core.RunnerPool{p}
	if p.WarmCeiling() > 0 {
		pools, err = s.Store.ListPools(r.Context())
		if err != nil {
			problem(w, 500, err)
			return
		}
	}
	sizing, err := s.listSizingHistory(r.Context(), p)
	if err != nil {
		problem(w, 500, err)
		return
	}
	compute := s.poolRecommendationView(r, pools, hosts, workers)
	writeJSON(w, 200, compute(p, sizing))
}
func (s *Service) poolRecommendationsAll(w http.ResponseWriter, r *http.Request) {
	pools, err := s.Store.ListPools(r.Context())
	if err != nil {
		problem(w, http.StatusInternalServerError, err)
		return
	}
	workers, err := s.listPoolHistory(r.Context(), pools, poolQueueWindow)
	if err != nil {
		problem(w, http.StatusInternalServerError, err)
		return
	}
	// Before listing the hosts: a slow read would make them look silent.
	s.refreshWarmHistory(r.Context(), time.Now(), pools...)
	hosts, err := s.Store.ListHosts(r.Context())
	if err != nil {
		problem(w, http.StatusInternalServerError, err)
		return
	}
	compute := s.poolRecommendationView(r, pools, hosts, workers)
	out := make(map[string]any, len(pools))
	for _, p := range pools {
		sizing, err := s.listSizingHistory(r.Context(), p)
		if err != nil {
			problem(w, http.StatusInternalServerError, err)
			return
		}
		out[p.ID] = compute(p, sizing)
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Service) poolRecommendationView(r *http.Request, pools []core.RunnerPool, hosts []core.Host, workers []core.Worker) func(core.RunnerPool, []core.Worker) map[string]any {
	now := time.Now().UTC()
	demand := s.warmDemandSnapshot(now)
	maintenance, maintenanceErr := s.maintenanceState(r.Context())
	canEdit := s.canEditWarmSettings(r)
	refusals := core.RunnerRefusals(workers, now)
	return func(p core.RunnerPool, sizing []core.Worker) map[string]any {
		item := s.computePoolRecommendation(p, hosts, workers, sizing, now)
		item["canEditWarmSettings"] = canEdit
		item["admissionFairness"] = s.AdmissionFairness
		if p.MinIdle > 0 || p.AdaptiveWarmMax > 0 {
			status := s.poolWarmStatusFromMemory(p, pools, hosts, workers, demand, maintenance.Paused, now)
			if maintenanceErr != nil {
				status.WarmAllowed = false
				status.WarmBlockedReason = "RunnerHub maintenance status unavailable"
				status.WarmTarget, status.Adaptive = nil, nil
			}
			applyRunnerRefusal(p, refusals, &fleet.Health{}, &status, now)
			item["warmStatus"] = status
			item["warmUsage"] = summarizeWarmUsage(p.ID, workers, now)
		}
		return item
	}
}
func (s *Service) poolSecurity(w http.ResponseWriter, r *http.Request) {
	p, err := s.Store.GetPool(r.Context(), r.PathValue("id"))
	if err != nil {
		problem(w, 404, err)
		return
	}
	posture, err := s.inspectSecurity(r.Context(), p)
	if err != nil {
		problem(w, 502, err)
		return
	}
	if p.EffectiveTrust() == core.TrustUntrusted {
		posture.Safe = false
		posture.Reasons = append(posture.Reasons, core.ErrUntrustedIsolation.Error())
	}
	writeJSON(w, 200, posture)
}
func (s *Service) versions(w http.ResponseWriter, r *http.Request) {
	hosts, err := s.Store.ListHosts(r.Context())
	if err != nil {
		problem(w, 500, err)
		return
	}
	workers, err := s.listNonDeletedWorkers(r.Context())
	if err != nil {
		problem(w, 500, err)
		return
	}
	pools, _ := s.Store.ListPools(r.Context())
	runners, err := s.runnerVersions(r.Context(), pools, hosts, time.Now().UTC())
	if err != nil {
		problem(w, 500, err)
		return
	}
	writeJSON(w, 200, map[string]any{
		"fleet":   fleet.Versions(hosts, workers),
		"images":  images.Inventory(pools, workers),
		"agents":  fleet.AgentVersions(hosts, s.ControlPlaneRevision, s.AgentUpdateTargetRevision),
		"runners": runners,
	})
}
func (s *Service) costEstimate(w http.ResponseWriter, r *http.Request) {
	var in telemetry.CostInput
	if !decode(w, r, &in) {
		return
	}
	writeJSON(w, 200, telemetry.EstimateCost(in))
}
func (s *Service) cachePut(w http.ResponseWriter, r *http.Request) {
	if s.Cache == nil {
		problem(w, 503, errors.New("cache is not configured"))
		return
	}
	// Entries can be gigabytes, so lift the server's ReadTimeout. The client is
	// authenticated by now.
	_ = http.NewResponseController(w).SetReadDeadline(time.Time{})
	key, n, err := s.Cache.Put(r.Body)
	if errors.Is(err, cachepkg.ErrTooLarge) {
		problem(w, http.StatusRequestEntityTooLarge, err)
		return
	}
	if err != nil {
		problem(w, 500, err)
		return
	}
	writeJSON(w, 201, map[string]any{"key": key, "bytes": n})
}
func (s *Service) cacheGet(w http.ResponseWriter, r *http.Request) {
	if s.Cache == nil {
		problem(w, 503, errors.New("cache is not configured"))
		return
	}
	f, err := s.Cache.Open(r.PathValue("key"))
	if err != nil {
		problem(w, 404, err)
		return
	}
	defer f.Close()
	w.Header().Set("Content-Type", "application/octet-stream")
	_, _ = io.Copy(w, f)
}
func (s *Service) cacheDelete(w http.ResponseWriter, r *http.Request) {
	if s.Cache == nil {
		problem(w, 503, errors.New("cache is not configured"))
		return
	}
	if err := s.Cache.Remove(r.PathValue("key")); err != nil {
		problem(w, 400, err)
		return
	}
	w.WriteHeader(204)
}
func (s *Service) pools(w http.ResponseWriter, r *http.Request) {
	v, err := s.Store.ListPools(r.Context())
	if err != nil {
		problem(w, 500, err)
		return
	}
	writeJSON(w, 200, v)
}

// POST is an upsert. An operator must not overwrite an existing admin
// reserve by posting the same ID with zero or omitted warm settings.
func (s *Service) authorizePoolWarmUpsert(r *http.Request, p core.RunnerPool) (core.RunnerPool, bool, error) {
	before, err := s.Store.GetPool(r.Context(), p.ID)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return core.RunnerPool{}, false, errors.New("cannot verify prior warm settings")
	}
	exists := err == nil
	if s.canEditWarmSettings(r) {
		return before, exists, nil
	}
	if p.MinIdle != before.MinIdle || p.MaxIdleAgeSeconds != before.MaxIdleAgeSeconds || p.AdaptiveWarmMax != before.AdaptiveWarmMax {
		return core.RunnerPool{}, false, errors.New("admin role required to update warm runner settings")
	}
	return before, exists, nil
}

func (s *Service) createPool(w http.ResponseWriter, r *http.Request) {
	s.poolMutationMu.Lock()
	defer s.poolMutationMu.Unlock()
	var p core.RunnerPool
	if !decode(w, r, &p) {
		return
	}
	p.Image = images.ReplaceRetired(p.Image)
	// Trusted organization pools need the owner session and shared-pool
	// checks. Untrusted pools are always staged disabled and never register.
	if p.Scope.Kind == core.ScopeOrganization && p.EffectiveTrust() != core.TrustUntrusted {
		problem(w, http.StatusForbidden, errors.New("use organization-pools to configure an organization pool"))
		return
	}
	if p.ID == "" {
		p.ID = "pool-" + randomID()
	}
	before, exists, err := s.authorizePoolWarmUpsert(r, p)
	if err != nil {
		problem(w, http.StatusForbidden, err)
		return
	}
	if err := s.keepPoolEgress(r, before, &p); err != nil {
		problem(w, http.StatusForbidden, err)
		return
	}
	// An omitted weight keeps the stored one: clients that predate it post
	// the whole pool without it.
	if p.AdmissionWeight == 0 {
		p.AdmissionWeight = before.AdmissionWeight
	} else if err := setAdmissionWeight(&p, p.AdmissionWeight); err != nil {
		problem(w, 400, err)
		return
	}
	if p.AdmissionTurnSize() != before.AdmissionTurnSize() && !s.canEditWarmSettings(r) {
		problem(w, http.StatusForbidden, errAdmissionWeightAdmin)
		return
	}
	if exists {
		err = core.ValidateRunnerPoolUpdate(before, p)
	} else {
		err = core.ValidateRunnerPool(p)
	}
	if err != nil {
		problem(w, 400, err)
		return
	}
	if err := s.Policy.ValidatePool(p); err != nil {
		problem(w, 403, err)
		return
	}
	stagePool(&p)
	pools, err := s.Store.ListPools(r.Context())
	if err != nil {
		problem(w, http.StatusInternalServerError, err)
		return
	}
	if err := checkPoolBinding(p, pools); err != nil {
		problem(w, 409, err)
		return
	}
	notice, ok := s.checkRepositoryPool(w, r, &p, pools)
	if !ok {
		return
	}
	if err := s.savePool(r.Context(), p); err != nil {
		problem(w, 500, err)
		return
	}
	_ = s.Store.AppendAudit(r.Context(), core.AuditEvent{Actor: actor(r.Context()), Action: "create_pool", ResourceType: "pool", ResourceID: p.ID, Result: "ok", SafeDetail: fmt.Sprintf("admissionWeight=%d ", p.AdmissionTurnSize()) + egressAuditDetail(p)})
	writeJSON(w, 201, savedPool{p, notice})
}
