package api

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/scheduler"
	"github.com/eutelic/runnerhub/internal/warm"
)

type poolWarmStatus struct {
	WarmSlots         int    `json:"warmSlots"`
	WarmAllowed       bool   `json:"warmAllowed"`
	WarmBlockedReason string `json:"warmBlockedReason,omitempty"`
	MaxIdleAgeSeconds int    `json:"maxIdleAgeSeconds,omitempty"`
	// Both are present only on pools with the adaptive policy. The listener
	// keeps WarmTarget runners instead of its configured minimum.
	WarmTarget *int           `json:"warmTarget,omitempty"`
	Adaptive   *warm.Decision `json:"adaptive,omitempty"`
}

// retireRunner names one worker and its GitHub registration. The listener acts
// only if both still match.
type retireRunner struct {
	WorkerID       string `json:"workerId"`
	GitHubRunnerID int64  `json:"githubRunnerId"`
}

// runnersToRetire lists the pool's idle runners on hosts whose schedule or
// maintenance window keeps new work off them. Only the listener removes them,
// because GitHub may assign one a job at any moment.
func runnersToRetire(pool core.RunnerPool, hosts []core.Host, workers []core.Worker) []retireRunner {
	closed := make(map[string]bool)
	for _, host := range hosts {
		if host.Unavailable != nil {
			closed[host.ID] = true
		}
	}
	var out []retireRunner
	for _, worker := range workers {
		if worker.PoolID == pool.ID && closed[worker.HostID] && worker.ReadyIdle() {
			out = append(out, retireRunner{WorkerID: worker.ID, GitHubRunnerID: worker.GitHubRunnerID})
		}
	}
	return out
}

func warmStatus(pool core.RunnerPool, pools []core.RunnerPool, hosts []core.Host, workers []core.Worker, demand map[string]scheduler.AdmissionDemand, paused bool, now time.Time) poolWarmStatus {
	var reason string
	switch {
	case paused:
		reason = "RunnerHub maintenance has paused new admissions"
	case pool.WarmCeiling() == 0:
		reason = "Warm reserve is disabled"
	case pool.ScaleSetDisabled:
		reason = "Scale set is disabled"
	default:
		reason = scheduler.WarmBlockedReason(pool, pools, hosts, workers, demand, now)
	}
	allowed := reason == ""
	if pool.MinIdle == 0 && pool.AdaptiveWarmMax == 0 {
		reason = ""
	}
	// A full reserve must stop new creates without lowering the desired
	// count. Replenish a warm slot only after the worker becomes busy.
	slots := pool.WarmLimit() - unusedWarmWorkers(pool.ID, workers)
	return poolWarmStatus{WarmAllowed: allowed, WarmBlockedReason: reason, WarmSlots: max(0, slots), MaxIdleAgeSeconds: pool.IdleLifetimeSeconds()}
}

// unusedWarmWorkers counts the durable reserve, including runners still starting.
func unusedWarmWorkers(poolID string, workers []core.Worker) int {
	count := 0
	for _, worker := range workers {
		if worker.Warm && worker.PoolID == poolID && worker.State != core.WorkerBusy && scheduler.CountsTowardPoolConcurrency(worker.State) {
			count++
		}
	}
	return count
}

func (s *Service) warmDemandSnapshot(now time.Time) map[string]scheduler.AdmissionDemand {
	s.workerScheduleMu.Lock()
	defer s.workerScheduleMu.Unlock()
	return s.liveAdmissionDemand(now)
}

func warmAdmissionPoolUnchanged(a, b core.RunnerPool) bool {
	return a.ID == b.ID &&
		a.Scope == b.Scope &&
		a.Isolation == b.Isolation &&
		a.EffectiveTrust() == b.EffectiveTrust() &&
		a.EgressPolicy == b.EgressPolicy &&
		slices.Equal(a.EgressAllow, b.EgressAllow) &&
		a.Resources == b.Resources &&
		a.MinIdle == b.MinIdle &&
		a.MaxConcurrency == b.MaxConcurrency &&
		a.MaxIdleAgeSeconds == b.MaxIdleAgeSeconds &&
		a.AdaptiveWarmMax == b.AdaptiveWarmMax &&
		a.RunnerGroupID == b.RunnerGroupID &&
		a.ScaleSetDisabled == b.ScaleSetDisabled &&
		sameStringMap(a.HostSelector, b.HostSelector)
}

// Called with workerScheduleMu held so a fresh competing intent cannot enter
// between the contention check and the worker reservation.
func (s *Service) selectWarmHost(ctx context.Context, pool core.RunnerPool, now time.Time) (scheduler.Decision, error) {
	hosts, workers, err := s.Store.PlacementSnapshot(ctx)
	if err != nil {
		return scheduler.Decision{}, err
	}
	pools, err := s.Store.ListPools(ctx)
	if err != nil {
		return scheduler.Decision{}, err
	}
	if !slices.ContainsFunc(pools, func(current core.RunnerPool) bool { return warmAdmissionPoolUnchanged(pool, current) }) {
		return scheduler.Decision{}, errors.New("pool changed before warm admission")
	}
	demand := s.liveAdmissionDemand(now)
	status := s.poolWarmStatusFromMemory(pool, pools, hosts, workers, demand, false, now)
	if !status.WarmAllowed {
		reason := status.WarmBlockedReason
		if reason == "" {
			reason = "warm reserve is disabled"
		}
		return scheduler.Decision{}, errors.New(reason)
	}
	if status.WarmSlots == 0 {
		return scheduler.Decision{}, errors.New("warm reserve is full")
	}
	// This selector excludes stale agents even when fair admission is off.
	return s.Scheduler.SelectAdmissionHost(ctx, pool, demand, false, now)
}
