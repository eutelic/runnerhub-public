package scheduler

import (
	"math"

	"github.com/eutelic/runnerhub/internal/core"
)

// CPUOvercommitState explains a domain's EffectiveCPUMillis.
type CPUOvercommitState string

const (
	CPUOvercommitOff    CPUOvercommitState = "off"
	CPUOvercommitActive CPUOvercommitState = "active"
	// CPUOvercommitSaturated: the machine is busy, so new work is limited to
	// physical CPU until use drops.
	CPUOvercommitSaturated CPUOvercommitState = "saturated"
	// CPUOvercommitNoTelemetry: a schedulable agent does not report CPU use.
	CPUOvercommitNoTelemetry CPUOvercommitState = "no_telemetry"
)

// applyCPUOvercommit sets each domain's effective CPU. Agents in one domain
// share a machine, so factors are never combined: the lowest factor of any
// unarchived agent wins, even while that agent is offline. Every schedulable
// agent must report CPU use, and the busiest reading decides. An agent that
// reports it is also new enough to apply WorkerSpec.CPUWeight.
func applyCPUOvercommit(domains map[string]HostAccounting, hosts []core.Host) {
	type reading struct {
		percent                        int
		schedulable, silent, saturated bool
	}
	readings := make(map[string]reading, len(domains))
	for _, h := range hosts {
		if h.State == core.HostArchived {
			continue
		}
		key := PlacementDomainKey(h)
		r, ok := readings[key]
		if !ok || h.CPUOvercommit() < r.percent {
			r.percent = h.CPUOvercommit()
		}
		if schedulableHost(h) {
			r.schedulable = true
			if busy := core.ValidCPUBusyPercent(h.CPUBusyPercent); busy == nil {
				r.silent = true
			} else {
				r.saturated = r.saturated || h.CPUSaturated || *busy >= core.CPUSaturationPercent
			}
		}
		readings[key] = r
	}
	for key, r := range readings {
		row := domains[key]
		row.Domain = key
		row.machineCPUMillis = row.Capacity.CPUMillis
		row.EffectiveCPUMillis = row.Capacity.CPUMillis
		row.CPUOvercommitPercent = r.percent
		switch {
		case r.percent <= core.DefaultCPUOvercommitPercent:
			row.CPUOvercommitState = CPUOvercommitOff
		case !r.schedulable || r.silent:
			row.CPUOvercommitState = CPUOvercommitNoTelemetry
		case r.saturated:
			row.CPUOvercommitState = CPUOvercommitSaturated
		default:
			row.CPUOvercommitState = CPUOvercommitActive
			row.EffectiveCPUMillis = scaleCPU(row.Capacity.CPUMillis, r.percent)
		}
		domains[key] = row
	}
}

func scaleCPU(physical int64, percent int) int64 {
	if physical <= 0 || physical > math.MaxInt64/int64(percent) {
		return physical
	}
	return physical * int64(percent) / 100
}

// SchedulableCapacity is Capacity with the CPU that placement may reserve now.
func (a HostAccounting) SchedulableCapacity() core.Resources {
	c := a.Capacity
	c.CPUMillis = a.EffectiveCPUMillis
	return c
}

// capacityFor returns the capacity to test req against. A job larger than the
// machine never fits, whatever the factor.
func (a HostAccounting) capacityFor(req core.Resources) core.Resources {
	if req.CPUMillis > a.machineCPUMillis {
		return a.Capacity
	}
	return a.SchedulableCapacity()
}

// RejectionReason explains why h cannot take pool's next worker given the
// domain's reservations, or returns "".
func (a HostAccounting) RejectionReason(h core.Host, pool core.RunnerPool) string {
	return hostRejectionReasonWithCapacity(h, pool, a.Reserved, a.capacityFor(EffectivePoolResources(h, pool)))
}

// CPUOvercommitConfigured reports whether pool's jobs may share overcommitted
// CPU on a host that is not archived. Hosts that are offline or paused count:
// jobs may have run there when their usage was recorded.
func CPUOvercommitConfigured(hosts []core.Host, pool core.RunnerPool) bool {
	_, domains := placementAccounting(hosts, nil)
	for _, h := range hosts {
		if h.State != core.HostArchived && domains[PlacementDomainKey(h)].CPUOvercommitPercent > core.DefaultCPUOvercommitPercent &&
			matchTags(h.Tags, pool.HostSelector) && supportsIsolation(h, pool.Isolation) && specializedHostRejectionReason(h, pool) == "" {
			return true
		}
	}
	return false
}

// WorkerCPUWeight returns the cgroup weight for a job placed by d, or 0 to keep
// the default when its placement domain does not overcommit. Weight is 10 per requested core and
// never above the default of 100, so contended jobs share CPU by size and none
// outranks the agent or a host service.
func WorkerCPUWeight(d Decision, pool core.RunnerPool) int {
	if d.cpuOvercommitPercent <= core.DefaultCPUOvercommitPercent || pool.Resources.CPUMillis <= 0 || pool.EffectiveTrust() != core.TrustTrusted {
		return 0
	}
	return int(min(100, max(1, pool.Resources.CPUMillis/100)))
}
