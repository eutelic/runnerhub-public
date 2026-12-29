package scheduler

import (
	"slices"
	"strings"

	"github.com/eutelic/runnerhub/internal/core"
)

// HostAccounting is the scheduler's view of a physical placement domain.
// Each agent in a shared domain reports the same totals; callers must not sum
// them across agents. Terminal workers retain reservations until provider cleanup.
type HostAccounting struct {
	Domain string `json:"domain"`
	// DomainSource is "configured" when an admin or agent set a placement
	// domain, or "host" when the host is its own domain.
	DomainSource string         `json:"domainSource"`
	Capacity     core.Resources `json:"capacity"`
	// CapacityHostIDs are the agents whose heartbeats supplied Capacity. With
	// more than one, each resource is the lowest value reported. It is empty,
	// and Capacity zero, while no agent in the domain is schedulable.
	CapacityHostIDs []string       `json:"capacityHostIds"`
	Reserved        core.Resources `json:"reserved"`
	ActiveWorkers   int            `json:"activeWorkers"`
	BusyWorkers     int            `json:"busyWorkers"`
	// EffectiveCPUMillis is what placement may reserve in total right now;
	// Capacity stays physical. They differ only while overcommit is active.
	EffectiveCPUMillis int64 `json:"effectiveCpuMillis"`
	// CPUOvercommitPercent is the domain's configured factor.
	CPUOvercommitPercent int                `json:"cpuOvercommitPercent"`
	CPUOvercommitState   CPUOvercommitState `json:"cpuOvercommitState"`
	// machineCPUMillis caps a single job. Fairness claims never reduce it.
	machineCPUMillis int64
	// The part of Reserved that won't be freed by finishing current work.
	quarantined core.Resources
}

func placementAccounting(hosts []core.Host, workers []core.Worker) (map[string]core.Host, map[string]HostAccounting) {
	byID := make(map[string]core.Host, len(hosts))
	domains := make(map[string]HostAccounting)
	capacities := make(map[string]bool)
	for _, h := range hosts {
		byID[h.ID] = h
		if h.State != core.HostArchived {
			// Quarantined lost-worker resources stay reserved whether or not the
			// host is currently schedulable (offline, draining or disabled).
			reserveLostCleanup(domains, h)
		}
		if !schedulableHost(h) {
			continue
		}
		key := PlacementDomainKey(h)
		row := domains[key]
		row.Domain = key
		if capacities[key] {
			row.Capacity = minimumResources(row.Capacity, h.Capacity)
		} else {
			row.Capacity = h.Capacity
		}
		capacities[key] = true
		row.CapacityHostIDs = append(row.CapacityHostIDs, h.ID)
		domains[key] = row
	}
	applyCPUOvercommit(domains, hosts)
	for _, worker := range workers {
		key := PlacementDomainForWorker(byID, worker.HostID)
		row := domains[key]
		row.Domain = key
		if OccupiesHostResources(worker) {
			cost := EffectiveWorkerResources(worker)
			row.Reserved = addReservationsSaturating(row.Reserved, cost)
			if !worker.HostLostAt.IsZero() {
				// A full quarantine leaves its overflow on the worker.
				row.quarantined = addReservationsSaturating(row.quarantined, cost)
			}
		}
		if CountsTowardPoolConcurrency(worker.State) {
			row.ActiveWorkers++
		}
		if worker.State == core.WorkerBusy {
			row.BusyWorkers++
		}
		domains[key] = row
	}
	return byID, domains
}

// SummarizeHosts exposes the same ledger used for admission without duplicating
// placement, DinD, overflow, or terminal-cleanup rules in dashboard JavaScript.
func SummarizeHosts(hosts []core.Host, workers []core.Worker) map[string]HostAccounting {
	byID, domains := placementAccounting(hosts, workers)
	result := make(map[string]HostAccounting, len(hosts))
	for _, h := range hosts {
		key := PlacementDomainForWorker(byID, h.ID)
		row := domains[key]
		row.Domain, row.DomainSource = key, "host"
		if strings.HasPrefix(key, "domain:") {
			row.DomainSource = "configured"
		}
		row.CapacityHostIDs = slices.Sorted(slices.Values(row.CapacityHostIDs))
		if row.CapacityHostIDs == nil {
			row.CapacityHostIDs = []string{}
		}
		result[h.ID] = row
	}
	return result
}

func reserveLostCleanup(domains map[string]HostAccounting, h core.Host) {
	if len(h.PendingLostCleanup) == 0 {
		return
	}
	key := PlacementDomainKey(h)
	row := domains[key]
	row.Domain = key
	for _, item := range h.PendingLostCleanup {
		row.Reserved = addReservationsSaturating(row.Reserved, EffectiveWorkerResources(core.Worker{
			ProviderID:         item.ProviderID,
			Resources:          item.Resources,
			Isolation:          item.Isolation,
			AggregateResources: item.AggregateResources,
		}))
	}
	// All host quarantines are counted before any worker reservations.
	row.quarantined = row.Reserved
	domains[key] = row
}

// PoolWorkerCounts partitions live workers without claiming a legacy or
// ambiguous ready record is available for work.
type PoolWorkerCounts struct {
	ActiveWorkers       int            `json:"activeWorkers"`
	BusyWorkers         int            `json:"busyWorkers"`
	ProvisioningWorkers int            `json:"provisioningWorkers"`
	ReadyIdleWorkers    int            `json:"readyIdleWorkers"`
	UnconfirmedWorkers  int            `json:"unconfirmedWorkers"`
	ReadyIdleReserved   core.Resources `json:"readyIdleReserved"`
}

func CountPoolWorkers(id string, workers []core.Worker) PoolWorkerCounts {
	var counts PoolWorkerCounts
	for _, w := range workers {
		if w.PoolID != id || !CountsTowardPoolConcurrency(w.State) {
			continue
		}
		counts.ActiveWorkers++
		switch {
		case w.State == core.WorkerBusy:
			counts.BusyWorkers++
		case w.ReadyIdle():
			counts.ReadyIdleWorkers++
			counts.ReadyIdleReserved = addReservationsSaturating(counts.ReadyIdleReserved, EffectiveWorkerResources(w))
		case w.State == core.WorkerReady || w.HasJobEvidence():
			counts.UnconfirmedWorkers++
		default:
			counts.ProvisioningWorkers++
		}
	}
	return counts
}
