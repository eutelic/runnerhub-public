package scheduler

import (
	"slices"
	"sort"
	"time"

	"github.com/eutelic/runnerhub/internal/core"
)

// AdmissionDiagnostics evaluates each pool against the same live worker ledger
// and listener turns. It never reserves a slot or advances a turn.
type AdmissionDiagnostics struct {
	placementSnapshot
	pools    []core.RunnerPool
	demand   map[string]AdmissionDemand
	workers  map[string]AdmissionWorkers
	fairness bool
	now      time.Time
}

type AdmissionWorkers struct {
	Running         int `json:"running"`
	Ready           int `json:"ready"`
	Starting        int `json:"starting"`
	CleanupReserved int `json:"cleanupReserved"`
}

type AdmissionDomain struct {
	Domain   string         `json:"domain"`
	HostIDs  []string       `json:"hostIds"`
	Capacity core.Resources `json:"capacity"`
	Reserved core.Resources `json:"reserved"`
	// Residual CPU is measured against EffectiveCPUMillis, like admission.
	Residual           core.Resources     `json:"residual"`
	EffectiveCPUMillis int64              `json:"effectiveCpuMillis"`
	CPUOvercommitState CPUOvercommitState `json:"cpuOvercommitState"`
}

type PoolAdmission struct {
	Scope           core.GitHubScope  `json:"scope"`
	ListenerState   string            `json:"listenerState"`
	Fairness        bool              `json:"fairness"`
	Target          *int              `json:"target"`
	Unmet           *int              `json:"unmet"`
	MaxConcurrency  int               `json:"maxConcurrency"`
	Workers         AdmissionWorkers  `json:"workers"`
	EligibleDomains []AdmissionDomain `json:"eligibleDomains"`
	WaitReason      string            `json:"waitReason"`
	// WaitDetail names the hosts behind a host_waking or wake_blocked reason.
	WaitDetail string `json:"waitDetail,omitempty"`
}

func NewAdmissionDiagnostics(pools []core.RunnerPool, hosts []core.Host, workers []core.Worker, demand map[string]AdmissionDemand, fairness bool, now time.Time) AdmissionDiagnostics {
	counts := make(map[string]AdmissionWorkers)
	for _, w := range workers {
		row := counts[w.PoolID]
		switch {
		case w.State == core.WorkerBusy:
			row.Running++
		case w.State == core.WorkerReady:
			row.Ready++
		case CountsTowardPoolConcurrency(w.State):
			row.Starting++
		case OccupiesHostResources(w):
			row.CleanupReserved++
		}
		counts[w.PoolID] = row
	}
	return AdmissionDiagnostics{
		placementSnapshot: freshPlacementSnapshot(hosts, workers, now),
		pools:             pools, demand: demand, workers: counts, fairness: fairness, now: now,
	}
}

func (d AdmissionDiagnostics) ForPool(pool core.RunnerPool, listenerState string) *PoolAdmission {
	if pool.ScaleSetDisabled || (pool.Scope.Kind != core.ScopeRepository && pool.Scope.Kind != core.ScopeOrganization) {
		return nil
	}
	row := &PoolAdmission{
		Scope: pool.Scope, ListenerState: listenerState, Fairness: d.fairness,
		MaxConcurrency: pool.MaxConcurrency, Workers: d.workers[pool.ID],
		EligibleDomains: d.eligibleDomains(pool), WaitReason: "none",
	}
	// Listeners withdraw their target when satisfied or when statistics
	// disappear. A missing report cannot establish a zero GitHub queue.
	if intent, ok := d.demand[pool.ID]; ok {
		unmet := max(0, intent.Target-d.active[pool.ID])
		row.Target, row.Unmet = &intent.Target, &unmet
		if unmet > 0 {
			row.WaitReason = d.waitReason(pool, row, intent)
		}
	}
	return row
}

func (d AdmissionDiagnostics) waitReason(pool core.RunnerPool, row *PoolAdmission, intent AdmissionDemand) string {
	switch {
	case row.ListenerState != "ready":
		return "missing_listener"
	case pool.MaxConcurrency > 0 && d.active[pool.ID] >= pool.MaxConcurrency:
		return "pool_concurrency"
	case len(row.EligibleDomains) == 0:
		return d.closedHostReason(pool)
	}
	choices, err := d.rank(pool)
	if err != nil {
		return "eligible_compute_exhausted"
	}
	if d.fairness {
		if _, err := d.selectFairHost(pool, choices, d.pools, d.demand, intent.WaitingSince, d.now); err != nil {
			return "higher_priority_reservation"
		}
	}
	return "none"
}

// A draining, disabled or scheduled-off host with a fresh heartbeat that would
// otherwise accept the pool is a temporary operator pause, not a mismatch. So is
// one whose runner GitHub refuses until it is updated.
// A host that only waits to start runners again comes first, because it opens
// by itself within a minute.
// Paused hosts contribute no domain capacity, so test against their own.
func (d AdmissionDiagnostics) closedHostReason(pool core.RunnerPool) string {
	reason := "host_incompatible"
	if validatePlacementRequest(pool) != nil {
		return reason
	}
	for _, h := range d.hosts {
		paused := h.SchedulingDisabled || h.Unavailable != nil || h.State == core.HostDraining || heldRunnerReason(h, pool) != ""
		if !paused || d.now.Sub(h.LastSeenAt) >= time.Minute {
			continue
		}
		h.RunnerStartRetries = nil
		if HostRejectionReasonWithCapacity(h, pool, core.Resources{}, h.Capacity) == "" {
			return "runner_start_retry"
		}
		h.SchedulingDisabled, h.Unavailable, h.HeldRunners, h.State = false, nil, nil, core.HostOnline
		if HostRejectionReasonWithCapacity(h, pool, core.Resources{}, h.Capacity) == "" {
			reason = "host_unavailable"
		}
	}
	return reason
}

// Test compatibility on an empty domain to distinguish permanent mismatches
// from temporary exhaustion. Keep each physical budget once even if multiple
// agents support this pool, and charge reservations from every pool and alias.
func (d AdmissionDiagnostics) eligibleDomains(pool core.RunnerPool) []AdmissionDomain {
	rows := []AdmissionDomain{}
	if validatePlacementRequest(pool) != nil {
		return rows
	}
	byDomain := make(map[string]int)
	for _, h := range d.hosts {
		key := PlacementDomainKey(h)
		account := d.domains[key]
		if HostRejectionReasonWithCapacity(h, pool, core.Resources{}, account.Capacity) != "" {
			continue
		}
		i, ok := byDomain[key]
		if !ok {
			i = len(rows)
			byDomain[key] = i
			c, r := account.Capacity, account.Reserved
			rows = append(rows, AdmissionDomain{
				Domain: key, Capacity: c, Reserved: r,
				EffectiveCPUMillis: account.EffectiveCPUMillis, CPUOvercommitState: account.CPUOvercommitState,
				Residual: core.Resources{
					CPUMillis:   nonnegativeHeadroom(account.EffectiveCPUMillis, r.CPUMillis),
					MemoryBytes: nonnegativeHeadroom(c.MemoryBytes, r.MemoryBytes),
					DiskBytes:   nonnegativeHeadroom(c.DiskBytes, r.DiskBytes),
					GPUs:        int(nonnegativeHeadroom(int64(c.GPUs), int64(r.GPUs))),
				},
			})
		}
		rows[i].HostIDs = append(rows[i].HostIDs, h.ID)
	}
	for i := range rows {
		slices.Sort(rows[i].HostIDs)
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].Domain < rows[j].Domain })
	return rows
}
