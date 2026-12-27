package scheduler

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"sort"
	"time"

	"github.com/eutelic/runnerhub/internal/core"
)

// AdmissionDemand covers a pool's next worker. Target includes workers
// already admitted. It conveys no authority to create a worker or move a job.
type AdmissionDemand struct {
	Target       int
	WaitingSince time.Time
}

// Allow ordinary backfill before protecting headroom for an older pool that
// could fit an otherwise empty domain. The bound is on priority escalation.
// Running and cleanup reservations must still finish before the pool can run.
// Holding capacity makes every smaller job wait, so give a slot of the right
// size some time to open by itself; docs/ADMISSION_FAIRNESS.md compares values.
const admissionAge = 10 * time.Minute

// SelectAdmissionHost arbitrates against fresh listener demand using the same
// limits and placement ranking as SelectHost. Callers serialize this check
// with worker creation. The calculation makes no persistent reservations.
func (s Scheduler) SelectAdmissionHost(ctx context.Context, pool core.RunnerPool, demand map[string]AdmissionDemand, requireDemand bool, now time.Time) (Decision, error) {
	snapshot, err := s.snapshot(ctx)
	if err != nil {
		return Decision{}, err
	}
	snapshot = snapshot.withFreshHosts(now)
	choices, err := snapshot.rank(pool)
	if err != nil {
		return Decision{}, err
	}
	own := demand[pool.ID]
	if requireDemand && (pool.ScaleSetDisabled || !snapshot.needsWorker(pool, own)) {
		return Decision{}, fmt.Errorf("%w: pool has no current scale-set demand for another worker", ErrNoCapacity)
	}
	if len(demand) == 0 || (len(demand) == 1 && own.Target > 0) {
		return choices[0], nil
	}
	pools, err := s.Store.ListPools(ctx)
	if err != nil {
		return Decision{}, err
	}
	waitingSince := now
	if snapshot.needsWorker(pool, own) {
		waitingSince = own.WaitingSince
	}
	return snapshot.selectFairHost(pool, choices, pools, demand, waitingSince, now)
}

func (snapshot placementSnapshot) withFreshHosts(now time.Time) placementSnapshot {
	// Match the listener's existing capacity advertisement freshness gate.
	// Keep the full domain ledger, including reservations on stale aliases.
	snapshot.hosts = slices.Clone(snapshot.hosts)
	for i := range snapshot.hosts {
		host := &snapshot.hosts[i]
		if host.State == core.HostOnline && now.Sub(host.LastSeenAt) >= time.Minute {
			host.State = core.HostOffline
		}
	}
	return snapshot
}

func (s placementSnapshot) needsWorker(pool core.RunnerPool, demand AdmissionDemand) bool {
	active := s.active[pool.ID]
	return active < demand.Target && (pool.MaxConcurrency == 0 || active < pool.MaxConcurrency)
}

func (s placementSnapshot) selectFairHost(pool core.RunnerPool, choices []Decision, pools []core.RunnerPool, demand map[string]AdmissionDemand, waitingSince, now time.Time) (Decision, error) {
	var older []core.RunnerPool
	for _, other := range pools {
		pending := demand[other.ID]
		if other.ID == pool.ID || other.ScaleSetDisabled || !s.needsWorker(other, pending) {
			continue
		}
		if pending.WaitingSince.Before(waitingSince) || (pending.WaitingSince.Equal(waitingSince) && other.ID < pool.ID) {
			older = append(older, other)
		}
	}
	sort.Slice(older, func(i, j int) bool {
		a, b := demand[older[i].ID].WaitingSince, demand[older[j].ID].WaitingSince
		if a.Equal(b) {
			return older[i].ID < older[j].ID
		}
		return a.Before(b)
	})

	remaining := s
	remaining.domains = maps.Clone(s.domains)
	var ready []core.RunnerPool
	backfill := s
	protecting := false
olderPools:
	for _, other := range older {
		fits, err := remaining.rank(other)
		if err == nil {
			remaining.hold(other, fits[0].Host)
			ready = append(ready, other)
			continue
		}
		// Give each waiting pool the same chance to move earlier ready
		// claims as it would get when requesting admission itself. Otherwise
		// a newer pool could consume the only alternate for a flexible claim.
		if len(ready) > 0 {
			alternates, _ := backfill.rank(other)
			for _, choice := range alternates {
				if next, ok := backfill.tryBackfill(other, choice.Host, ready); ok {
					remaining = next
					ready = append(ready, other)
					continue olderPools
				}
			}
		}
		if now.Sub(demand[other.ID].WaitingSince) < admissionAge {
			continue
		}
		// Pick one stable, compatible domain that could eventually fit this
		// worker. Other domains and unclaimed resource dimensions can backfill.
		empty := remaining
		empty.domains = maps.Clone(remaining.domains)
		for key, domain := range empty.domains {
			domain.Reserved = core.Resources{}
			empty.domains[key] = domain
		}
		fits, err = empty.rank(other)
		if err == nil {
			remaining.hold(other, fits[0].Host)
			if !protecting {
				backfill.domains = maps.Clone(s.domains)
				protecting = true
			}
			backfill.hold(other, fits[0].Host)
		}
	}

	if len(ready) == 0 && !protecting {
		return choices[0], nil
	}
	blockedByAge := false
	for _, choice := range choices {
		if remaining.fits(pool, choice.Host) {
			return choice, nil
		}
		if !backfill.fits(pool, choice.Host) {
			blockedByAge = true
			continue
		}
		// A ready pool may have another compatible domain. Retry the ready
		// placements with this worker included before leaving a slot idle.
		if _, ok := backfill.tryBackfill(pool, choice.Host, ready); ok {
			return choice, nil
		}
	}
	if blockedByAge {
		return Decision{}, fmt.Errorf("%w: waiting for older pool demand to accumulate capacity", ErrNoCapacity)
	}
	return Decision{}, fmt.Errorf("%w: waiting for an older pool's admission turn", ErrNoCapacity)
}

func (s placementSnapshot) fits(pool core.RunnerPool, host core.Host) bool {
	domain := s.domains[PlacementDomainKey(host)]
	req := EffectivePoolResources(host, pool)
	return resourceFitCount(domain.capacityFor(req), domain.Reserved, req) > 0
}

func (s placementSnapshot) tryBackfill(pool core.RunnerPool, host core.Host, ready []core.RunnerPool) (placementSnapshot, bool) {
	s.domains = maps.Clone(s.domains)
	s.hold(pool, host)
	for _, other := range ready {
		fits, err := s.rank(other)
		if err != nil {
			return placementSnapshot{}, false
		}
		s.hold(other, fits[0].Host)
	}
	return s, true
}

// A claim reduces the shadow capacity for lower-priority requests. It applies
// across agent aliases and leaves the real worker ledger untouched.
func (s placementSnapshot) hold(pool core.RunnerPool, host core.Host) {
	key := PlacementDomainKey(host)
	domain := s.domains[key]
	req := EffectivePoolResources(host, pool)
	domain.EffectiveCPUMillis = nonnegativeHeadroom(domain.EffectiveCPUMillis, req.CPUMillis)
	domain.Capacity = core.Resources{
		CPUMillis:   nonnegativeHeadroom(domain.Capacity.CPUMillis, req.CPUMillis),
		MemoryBytes: nonnegativeHeadroom(domain.Capacity.MemoryBytes, req.MemoryBytes),
		DiskBytes:   nonnegativeHeadroom(domain.Capacity.DiskBytes, req.DiskBytes),
		GPUs:        int(nonnegativeHeadroom(int64(domain.Capacity.GPUs), int64(req.GPUs))),
	}
	s.domains[key] = domain
}

// WarmBlockedReason checks for competing demand across compatible physical
// placement domains. Reservations are ignored when determining overlap so an
// already full domain can still be freed for a waiting pool.
func WarmBlockedReason(pool core.RunnerPool, pools []core.RunnerPool, hosts []core.Host, workers []core.Worker, demand map[string]AdmissionDemand, now time.Time) string {
	_, domains := placementAccounting(hosts, nil)
	eligible := make(map[string]bool)
	draining := make(map[string]bool)
	for _, host := range hosts {
		key := PlacementDomainKey(host)
		if host.State == core.HostDraining {
			// A draining host that has gone silent is dead, not draining.
			if !host.LastSeenAt.After(now.Add(-time.Minute)) {
				continue
			}
			draining[key] = true
			// Also identify relevant domains with only a draining agent.
			host.State = core.HostOnline
			if HostRejectionReason(host, pool, core.Resources{}) == "" {
				return "A compatible host is draining"
			}
			continue
		}
		if host.LastSeenAt.After(now.Add(-time.Minute)) &&
			HostRejectionReasonWithCapacity(host, pool, core.Resources{}, domains[key].Capacity) == "" {
			eligible[key] = true
		}
	}
	for key := range eligible {
		if draining[key] {
			return "A shared placement domain has a draining host"
		}
	}

	if len(demand) == 0 || len(eligible) == 0 {
		return ""
	}
	snapshot := placementSnapshot{active: make(map[string]int)}
	for _, worker := range workers {
		if CountsTowardPoolConcurrency(worker.State) {
			snapshot.active[worker.PoolID]++
		}
	}
	for _, other := range pools {
		if other.ID == pool.ID || other.ScaleSetDisabled || !snapshot.needsWorker(other, demand[other.ID]) {
			continue
		}
		for _, host := range hosts {
			key := PlacementDomainKey(host)
			if eligible[key] && host.LastSeenAt.After(now.Add(-time.Minute)) &&
				HostRejectionReasonWithCapacity(host, other, core.Resources{}, domains[key].Capacity) == "" {
				return "Another runner pool is waiting for admission on a shared placement domain"
			}
		}
	}
	return ""
}
