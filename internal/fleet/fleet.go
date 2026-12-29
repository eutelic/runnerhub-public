package fleet

import (
	"fmt"
	"slices"
	"sort"
	"strings"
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
	HostBlocker       string `json:"hostBlocker,omitempty"`
	MaintenancePaused bool   `json:"maintenancePaused,omitempty"`
	PoolID            string `json:"poolId"`
	OnlineHosts       int    `json:"onlineHosts"`
	scheduler.PoolWorkerCounts
	CapacityLimit int      `json:"capacityLimit"`
	Healthy       bool     `json:"healthy"`
	Reasons       []string `json:"reasons,omitempty"`
	// HostNotes name hosts that briefly get no new workers while another host
	// still serves the pool. They do not make the pool unhealthy.
	HostNotes []string `json:"hostNotes,omitempty"`
}

// closedHost says why no host accepts the pool's workers, whether or not the
// pool is at its limit. It looks only at hosts that could run them, so an
// unrelated online host does not hide that the right one is offline.
func closedHost(pool core.RunnerPool, hosts []core.Host, now time.Time) string {
	blocker := "incompatible"
	if !slices.ContainsFunc(hosts, func(h core.Host) bool { return h.State != core.HostArchived }) {
		return "no-hosts"
	}
	// With several causes, name one that ends by itself first, then a fault,
	// then what someone chose. A host closed on purpose must not hide a crash.
	order := []string{"runner-start-retry", "sleeping", "scheduled", "offline", "runner-refused", "cleanup-full", "draining", "disabled", "incompatible"}
	for _, host := range hosts {
		if host.State == core.HostArchived {
			continue
		}
		open := host
		open.State, open.SchedulingDisabled, open.Unavailable, open.HeldRunners, open.PendingLostCleanup = core.HostOnline, false, nil, nil, nil
		open.RunnerStartRetries = nil
		if scheduler.HostRejectionReason(open, pool, core.Resources{}) != "" {
			continue
		}
		cause := "offline"
		switch {
		case host.Sleep != nil:
			cause = "sleeping"
		case !hasFreshHeartbeat(host, now) || host.State == core.HostOffline:
			cause = "offline"
		case host.State == core.HostDraining:
			cause = "draining"
		case host.LostCleanupFull():
			cause = "cleanup-full"
		case host.SchedulingDisabled:
			cause = "disabled"
		case host.Unavailable != nil:
			cause = "scheduled"
		case host.HeldRunners[pool.Isolation] != "":
			cause = "runner-refused"
		case scheduler.RunnerStartRetryReason(host, pool) != "":
			cause = "runner-start-retry"
		}
		if slices.Index(order, cause) < slices.Index(order, blocker) {
			blocker = cause
		}
	}
	return blocker
}

func PoolHealth(pool core.RunnerPool, hosts []core.Host, workers []core.Worker, now time.Time) Health {
	h := Health{PoolID: pool.ID}
	eligible := scheduler.HostsWithFreshCapacity(hosts, now)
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
	if h.OnlineHosts > 0 {
		for _, host := range eligible {
			reason := scheduler.RunnerStartRetryReason(host, pool)
			host.RunnerStartRetries = nil
			// A host that is closed for another reason will not retry.
			if reason != "" && scheduler.HostRejectionReason(host, pool, core.Resources{}) == "" {
				h.HostNotes = append(h.HostNotes, host.Name+": "+reason)
			}
		}
	}
	if h.OnlineHosts == 0 {
		h.HostBlocker = capacity.ResourceBlocker
		if capacity.CompatibleHosts == 0 && !strings.HasPrefix(capacity.Bottleneck, "invalid") {
			h.HostBlocker = closedHost(pool, hosts, now)
		}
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
	return clampCapacityLimit(pool, scheduler.SummarizeCapacity(pool, scheduler.HostsWithFreshCapacity(hosts, now), workers).CapacityLimit)
}

func hasFreshHeartbeat(host core.Host, now time.Time) bool {
	return !host.LastSeenAt.IsZero() && now.Sub(host.LastSeenAt) < time.Minute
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
