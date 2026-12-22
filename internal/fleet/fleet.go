package fleet

import (
	"fmt"
	"sort"
	"time"

	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/scheduler"
)

type VersionSummary struct {
	AgentVersions  map[string]int `json:"agentVersions"`
	RunnerVersions map[string]int `json:"runnerVersions"`
	Images         map[string]int `json:"images"`
	OfflineHosts   int            `json:"offlineHosts"`
	DrainingHosts  int            `json:"drainingHosts"`
}

func Versions(hosts []core.Host, workers []core.Worker) VersionSummary {
	s := VersionSummary{AgentVersions: map[string]int{}, RunnerVersions: map[string]int{}, Images: map[string]int{}}
	for _, h := range hosts {
		if h.State == core.HostArchived {
			continue
		}
		v := h.AgentVersion
		if v == "" {
			v = "unknown"
		}
		s.AgentVersions[v]++
		if h.State == core.HostOffline {
			s.OfflineHosts++
		}
		if h.State == core.HostDraining {
			s.DrainingHosts++
		}
	}
	for _, w := range workers {
		if w.State == core.WorkerDeleted {
			continue
		}
		s.Images[w.Image]++
		v := w.GitHubRunnerVersion
		if v == "" {
			v = "unknown"
		}
		s.RunnerVersions[v]++
	}
	return s
}

type Health struct {
	PoolID      string `json:"poolId"`
	OnlineHosts int    `json:"onlineHosts"`
	scheduler.PoolWorkerCounts
	CapacityLimit int      `json:"capacityLimit"`
	Healthy       bool     `json:"healthy"`
	Reasons       []string `json:"reasons,omitempty"`
}

func PoolHealth(pool core.RunnerPool, hosts []core.Host, workers []core.Worker, now time.Time) Health {
	h := Health{PoolID: pool.ID}
	eligible := hostsWithFreshCapacity(hosts, now)
	capacity := scheduler.SummarizeCapacity(pool, eligible, workers)
	h.PoolWorkerCounts = capacity.PoolWorkerCounts
	var rejects []string
	for _, decision := range scheduler.EvaluateHosts(eligible, workers, pool) {
		if !hasFreshHeartbeat(decision.Host, now) {
			continue
		}
		if decision.Reason == "" {
			h.OnlineHosts++
		} else {
			rejects = append(rejects, decision.Host.Name+": "+decision.Reason)
		}
	}
	if h.OnlineHosts == 0 {
		if len(rejects) > 0 {
			h.Reasons = append(h.Reasons, rejects...)
		} else {
			h.Reasons = append(h.Reasons, "no recently online hosts")
		}
	}
	// MaxConcurrency == 0 means unlimited (see scheduler.rank); only a
	// positive limit can be exceeded or exhausted.
	switch {
	case pool.MaxConcurrency < 0:
		h.Reasons = append(h.Reasons, fmt.Sprintf("invalid pool max concurrency: %d", pool.MaxConcurrency))
	case pool.MaxConcurrency > 0 && h.ActiveWorkers > pool.MaxConcurrency:
		h.Reasons = append(h.Reasons, "active workers exceed pool concurrency")
	case pool.MaxConcurrency > 0 && h.ActiveWorkers == pool.MaxConcurrency:
		h.Reasons = append(h.Reasons, fmt.Sprintf("pool concurrency exhausted (%d/%d)", h.ActiveWorkers, pool.MaxConcurrency))
	}
	h.Healthy = len(h.Reasons) == 0
	h.CapacityLimit = clampCapacityLimit(pool, capacity.CapacityLimit)
	sort.Strings(h.Reasons)
	return h
}

// EligibleCapacityCeiling is a conservative per-pool upper bound that includes
// live reservations plus additional physical slots on recently seen hosts.
// It is NOT a global claim for concurrent pools that compete for the same
// unreserved physical slot; the server-side admission lock remains mandatory.
func EligibleCapacityCeiling(pool core.RunnerPool, hosts []core.Host, workers []core.Worker, now time.Time) int {
	return clampCapacityLimit(pool, scheduler.SummarizeCapacity(pool, hostsWithFreshCapacity(hosts, now), workers).CapacityLimit)
}

func hasFreshHeartbeat(host core.Host, now time.Time) bool {
	return !host.LastSeenAt.IsZero() && now.Sub(host.LastSeenAt) < time.Minute
}

func hostsWithFreshCapacity(hosts []core.Host, now time.Time) []core.Host {
	// Keep the full host identity ledger for reservation accounting.
	// Filtering stale/archived aliases out before SummarizeCapacity loses
	// placement-domain and merge mappings for workers still assigned there,
	// potentially advertising the same physical capacity twice.
	eligible := append([]core.Host(nil), hosts...)
	for i := range eligible {
		host := &eligible[i]
		if host.State == core.HostOnline && !hasFreshHeartbeat(*host, now) {
			host.State = core.HostOffline
		}
	}
	return eligible
}

func clampCapacityLimit(pool core.RunnerPool, limit int) int {
	if limit < 0 {
		limit = 0
	}
	if pool.MaxConcurrency < 0 {
		return 0
	}
	if pool.MaxConcurrency > 0 && limit > pool.MaxConcurrency {
		return pool.MaxConcurrency
	}
	return limit
}
