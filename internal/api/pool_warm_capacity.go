package api

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/scheduler"
)

type poolWarmStatus struct {
	WarmSlots         int    `json:"warmSlots"`
	WarmAllowed       bool   `json:"warmAllowed"`
	WarmBlockedReason string `json:"warmBlockedReason,omitempty"`
	MaxIdleAgeSeconds int    `json:"maxIdleAgeSeconds,omitempty"`
}

func warmStatus(pool core.RunnerPool, pools []core.RunnerPool, hosts []core.Host, workers []core.Worker, demand map[string]scheduler.AdmissionDemand, paused bool, now time.Time) poolWarmStatus {
	var reason string
	switch {
	case paused:
		reason = "RunnerHub maintenance has paused new admissions"
	case pool.WarmLimit() == 0:
		reason = "Warm reserve is disabled"
	case pool.ScaleSetDisabled:
		reason = "Scale set is disabled"
	default:
		reason = scheduler.WarmBlockedReason(pool, pools, hosts, workers, demand, now)
	}
	allowed := reason == ""
	if pool.MinIdle == 0 {
		reason = ""
	}
	// A full reserve must stop new creates without lowering the desired
	// count. Replenish a warm slot only after the worker becomes busy.
	slots := pool.WarmLimit()
	for _, worker := range workers {
		if worker.Warm && worker.PoolID == pool.ID && worker.State != core.WorkerBusy && scheduler.CountsTowardPoolConcurrency(worker.State) {
			slots--
		}
	}
	return poolWarmStatus{WarmAllowed: allowed, WarmBlockedReason: reason, WarmSlots: max(0, slots), MaxIdleAgeSeconds: pool.IdleLifetimeSeconds()}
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
		a.Resources == b.Resources &&
		a.MinIdle == b.MinIdle &&
		a.MaxConcurrency == b.MaxConcurrency &&
		a.MaxIdleAgeSeconds == b.MaxIdleAgeSeconds &&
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
	status := warmStatus(pool, pools, hosts, workers, demand, false, now)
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
