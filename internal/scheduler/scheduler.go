package scheduler

import (
	"context"
	"errors"
	"fmt"
	"math"
	"math/bits"
	"sort"
	"strings"
	"time"

	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/store"
)

var ErrNoCapacity = errors.New("no compatible host capacity")

type Decision struct {
	Host   core.Host      `json:"host"`
	Reason string         `json:"reason"`
	Used   core.Resources `json:"used"`
	// cpuOvercommitPercent is the factor of the host's placement domain.
	cpuOvercommitPercent int
}

type CapacitySummary struct {
	// ResourceBlocker distinguishes an oversized request from temporary
	// reservations. It describes placement only and never changes admission.
	ResourceBlocker  string `json:"-"`
	CompatibleHosts  int    `json:"compatibleHosts"`
	PlacementDomains int    `json:"placementDomains"`
	PoolWorkerCounts
	Requested core.Resources `json:"requested"`
	Capacity  core.Resources `json:"capacity"`
	Reserved  core.Resources `json:"reserved"`
	// EffectiveCPUMillis includes active CPU overcommit; Capacity is physical.
	EffectiveCPUMillis int64  `json:"effectiveCpuMillis"`
	AdditionalWorkers  int    `json:"additionalWorkers"`
	CapacityLimit      int    `json:"capacityLimit"`
	Bottleneck         string `json:"bottleneck"`
	Reason             string `json:"reason,omitempty"`
}

type Scheduler struct{ Store store.Store }

func (s Scheduler) SelectHost(ctx context.Context, pool core.RunnerPool) (Decision, error) {
	hosts, workers, err := s.Store.PlacementSnapshot(ctx)
	if err != nil {
		return Decision{}, err
	}
	choices, err := newPlacementSnapshot(hosts, workers).rank(pool)
	if err != nil {
		return Decision{}, err
	}
	return choices[0], nil
}

// SelectFreshHost is SelectHost with the same heartbeat-freshness gate that
// SelectAdmissionHost applies, for admission paths with fairness disabled.
func (s Scheduler) SelectFreshHost(ctx context.Context, pool core.RunnerPool, now time.Time) (Decision, error) {
	return s.SelectAdmissionHost(ctx, pool, nil, false, now)
}

type placementSnapshot struct {
	hosts   []core.Host
	domains map[string]HostAccounting
	active  map[string]int
}

func newPlacementSnapshot(hosts []core.Host, workers []core.Worker) placementSnapshot {
	_, domains := placementAccounting(hosts, workers)
	active := make(map[string]int)
	for _, w := range workers {
		if CountsTowardPoolConcurrency(w.State) {
			active[w.PoolID]++
		}
	}
	return placementSnapshot{hosts: hosts, domains: domains, active: active}
}

func validatePlacementRequest(pool core.RunnerPool) error {
	if pool.Resources.CPUMillis == 0 && pool.Resources.MemoryBytes == 0 && pool.Resources.DiskBytes == 0 && pool.Resources.GPUs == 0 {
		return fmt.Errorf("invalid pool resources: no positive reservation")
	}
	if pool.Resources.CPUMillis < 0 || pool.Resources.MemoryBytes < 0 || pool.Resources.DiskBytes < 0 || pool.Resources.GPUs < 0 {
		return fmt.Errorf("invalid pool resources: negative reservation")
	}
	if pool.MaxConcurrency < 0 {
		return fmt.Errorf("invalid pool max concurrency: %d", pool.MaxConcurrency)
	}
	return nil
}

func (s placementSnapshot) rank(pool core.RunnerPool) ([]Decision, error) {
	poolActive := s.active[pool.ID]
	// Validate before checking concurrency so malformed requests are never
	// reported as transient capacity shortages (which callers may retry).
	if err := validatePlacementRequest(pool); err != nil {
		return nil, err
	}
	if pool.MaxConcurrency > 0 && poolActive >= pool.MaxConcurrency {
		return nil, fmt.Errorf("%w: pool concurrency exhausted (%d/%d)", ErrNoCapacity, poolActive, pool.MaxConcurrency)
	}
	type candidate struct {
		h        core.Host
		physical bool
		used     core.Resources
		priority int
		score    int64
		percent  int
	}
	var candidates []candidate
	var rejects []string
	for _, h := range s.hosts {
		key := placementDomainKey(h)
		domain := s.domains[key]
		if reason := domain.RejectionReason(h, pool); reason != "" {
			rejects = append(rejects, h.Name+": "+reason)
			continue
		}
		req := EffectivePoolResources(h, pool)
		cap, u := domain.Capacity, domain.Reserved
		physical := nonnegativeHeadroom(cap.CPUMillis, u.CPUMillis) >= req.CPUMillis
		if !physical {
			cap.CPUMillis = domain.EffectiveCPUMillis
		}
		// A feasible candidate can still have enormous residual capacity.
		// Subtract only after checking bounds, and saturate the combined score
		// rather than allowing a large host to wrap into a negative ranking.
		cpuLeft := nonnegativeHeadroom(cap.CPUMillis, u.CPUMillis)
		memLeft := nonnegativeHeadroom(cap.MemoryBytes, u.MemoryBytes)
		cpuScore := nonnegativeHeadroom(cpuLeft, req.CPUMillis)
		memScore := nonnegativeHeadroom(memLeft, req.MemoryBytes) / (1024 * 1024)
		const maxInt64 = int64(^uint64(0) >> 1)
		score := cpuScore
		if memScore > maxInt64-score {
			score = maxInt64
		} else {
			score += memScore
		}
		candidates = append(candidates, candidate{h: h, physical: physical, used: u, priority: h.Priority, score: score, percent: domain.CPUOvercommitPercent})
	}
	if len(candidates) == 0 {
		if len(rejects) == 0 {
			return nil, fmt.Errorf("%w: no hosts registered", ErrNoCapacity)
		}
		sort.Strings(rejects)
		return nil, fmt.Errorf("%w: %s", ErrNoCapacity, strings.Join(rejects, "; "))
	}
	sort.SliceStable(candidates, func(i, j int) bool {
		// Overcommit is a last resort: use free physical CPU anywhere first.
		if candidates[i].physical != candidates[j].physical {
			return candidates[i].physical
		}
		if candidates[i].priority != candidates[j].priority {
			return candidates[i].priority > candidates[j].priority
		}
		if candidates[i].score != candidates[j].score {
			return candidates[i].score > candidates[j].score
		}
		// Stable placement independent of store iteration order on equal scores.
		return candidates[i].h.ID < candidates[j].h.ID
	})
	decisions := make([]Decision, 0, len(candidates))
	for _, c := range candidates {
		decisions = append(decisions, Decision{Host: c.h, Used: c.used, cpuOvercommitPercent: c.percent, Reason: fmt.Sprintf("best compatible host: priority=%d, residual-capacity-score=%d", c.priority, c.score)})
	}
	return decisions, nil
}

func SummarizeCapacity(pool core.RunnerPool, hosts []core.Host, workers []core.Worker) CapacitySummary {
	_, ledger := placementAccounting(hosts, workers)
	summary := CapacitySummary{Requested: pool.Resources, PoolWorkerCounts: CountPoolWorkers(pool.ID, workers)}

	// Invalid reservations must not produce misleading schedulable capacity.
	// In particular, negative requirements can inflate resourceFitCount.
	if pool.Resources.CPUMillis == 0 && pool.Resources.MemoryBytes == 0 && pool.Resources.DiskBytes == 0 && pool.Resources.GPUs == 0 {
		summary.Bottleneck = "invalid_pool_resources"
		summary.Reason = "invalid pool resources: no positive reservation"
		summary.CapacityLimit = summary.ActiveWorkers
		return summary
	}
	if pool.Resources.CPUMillis < 0 || pool.Resources.MemoryBytes < 0 || pool.Resources.DiskBytes < 0 || pool.Resources.GPUs < 0 {
		summary.Bottleneck = "invalid_pool_resources"
		summary.Reason = "invalid pool resources: negative reservation"
		summary.CapacityLimit = summary.ActiveWorkers
		return summary
	}

	if pool.MaxConcurrency < 0 {
		summary.Bottleneck = "invalid_pool_concurrency"
		summary.Reason = fmt.Sprintf("invalid pool max concurrency: %d", pool.MaxConcurrency)
		summary.CapacityLimit = summary.ActiveWorkers
		return summary
	}

	var capacityReasons []string
	var fitsEmpty, fitsAfterWork bool
	type eligibleDomain struct {
		HostAccounting
		slots       int
		reason      string
		initialized bool
	}
	domains := map[string]*eligibleDomain{}
	for _, h := range hosts {
		if !schedulableHost(h) || heldRunnerReason(h, pool) != "" || !matchTags(h.Tags, pool.HostSelector) || !supportsIsolation(h, pool.Isolation) || specializedHostRejectionReason(h, pool) != "" {
			continue
		}
		key := placementDomainKey(h)
		summary.CompatibleHosts++
		d, ok := domains[key]
		if !ok {
			d = &eligibleDomain{HostAccounting: ledger[key]}
			domains[key] = d
		}
		// Mirror SelectHost: a disk-only pool on a trusted tmpfs host has
		// no effective reservation and must not advertise infinite slots.
		req := EffectivePoolResources(h, pool)
		if req.CPUMillis == 0 && req.MemoryBytes == 0 && req.DiskBytes == 0 && req.GPUs == 0 {
			continue
		}
		capacity := d.capacityFor(req)
		slots := resourceFitCount(capacity, d.Reserved, req)
		if slots == 0 && !fitsAfterWork {
			// Finishing active work leaves lost-worker reservations in place.
			fitsAfterWork = resourceFitCount(capacity, d.quarantined, req) > 0
			fitsEmpty = fitsEmpty || resourceFitCount(capacity, core.Resources{}, req) > 0
		}
		if !d.initialized || slots > d.slots {
			d.slots = slots
			d.reason = resourceExhaustionReason(capacity, d.Reserved, req)
			d.initialized = true
		}
	}
	for _, d := range domains {
		summary.PlacementDomains++
		// Domain totals are diagnostic, but must not wrap into negative values
		// when multiple large hosts or reservations are aggregated.
		summary.Capacity = addReservationsSaturating(summary.Capacity, d.Capacity)
		summary.Reserved = addReservationsSaturating(summary.Reserved, d.Reserved)
		summary.EffectiveCPUMillis = addReservationsSaturating(core.Resources{CPUMillis: summary.EffectiveCPUMillis}, core.Resources{CPUMillis: d.EffectiveCPUMillis}).CPUMillis
		// Saturate aggregate slots: multiple very large placement domains must
		// never wrap the admission limit negative or below active workers.
		maxInt := int(^uint(0) >> 1)
		if d.slots > maxInt-summary.AdditionalWorkers {
			summary.AdditionalWorkers = maxInt
		} else {
			summary.AdditionalWorkers += d.slots
		}
		if d.slots == 0 && d.reason != "" {
			capacityReasons = append(capacityReasons, d.reason)
		}
	}
	sort.Strings(capacityReasons)
	// AdditionalWorkers is admission capacity, not raw physical slots.
	// A full pool must advertise zero new workers even when hosts have room.
	if pool.MaxConcurrency > 0 {
		remaining := pool.MaxConcurrency - summary.ActiveWorkers
		if remaining < 0 {
			remaining = 0
		}
		if summary.AdditionalWorkers > remaining {
			summary.AdditionalWorkers = remaining
		}
	}
	// Preserve the active count and saturate the advertised limit when
	// aggregate physical slots exceed the platform integer range.
	maxInt := int(^uint(0) >> 1)
	if summary.AdditionalWorkers > maxInt-summary.ActiveWorkers {
		summary.AdditionalWorkers = maxInt - summary.ActiveWorkers
	}
	summary.CapacityLimit = summary.ActiveWorkers + summary.AdditionalWorkers

	switch {
	case pool.MaxConcurrency > 0 && summary.ActiveWorkers >= pool.MaxConcurrency:
		summary.Bottleneck = "pool_concurrency"
		summary.Reason = fmt.Sprintf("pool concurrency exhausted (%d/%d)", summary.ActiveWorkers, pool.MaxConcurrency)
	case summary.CompatibleHosts == 0:
		summary.Bottleneck = "no_compatible_host"
		summary.Reason = "no compatible online hosts"
		var rejections []string
		for _, host := range hosts {
			if reason := ledger[placementDomainKey(host)].RejectionReason(host, pool); reason != "" {
				rejections = append(rejections, host.Name+": "+reason)
			}
		}
		sort.Strings(rejections)
		if len(rejections) > 0 {
			summary.Reason += ": " + strings.Join(rejections, "; ")
		}
		if core.IsAndroidEmulatorPool(pool) {
			summary.Reason = "Android emulator requires an online Linux amd64 process host with verified /dev/kvm and dedicated android-emulator tag"
		}
	case summary.AdditionalWorkers == 0:
		summary.Bottleneck = "host_resources"
		summary.Reason = strings.Join(capacityReasons, "; ")
		switch {
		case fitsAfterWork:
			summary.ResourceBlocker = "full"
		case fitsEmpty:
			summary.ResourceBlocker = "lost-worker"
		case len(capacityReasons) > 0:
			summary.ResourceBlocker = "too-large"
		}
	case pool.MaxConcurrency > 0 && pool.MaxConcurrency-summary.ActiveWorkers <= summary.AdditionalWorkers:
		summary.Bottleneck = "pool_concurrency"
		summary.Reason = fmt.Sprintf("pool max concurrency %d is the next scaling limit", pool.MaxConcurrency)
	default:
		summary.Bottleneck = "host_resources"
		summary.Reason = fmt.Sprintf("compatible hosts can fit %d additional worker(s)", summary.AdditionalWorkers)
	}
	return summary
}

// addReservationsSaturating prevents aggregate worker reservations from wrapping
// into apparent free capacity. Invalid negative accounting fails closed.
func addReservationsSaturating(a, b core.Resources) core.Resources {
	const maxInt64 = int64(^uint64(0) >> 1)
	maxInt := int(^uint(0) >> 1)
	add64 := func(x, y int64) int64 {
		if x < 0 || y < 0 || x > maxInt64-y {
			return maxInt64
		}
		return x + y
	}
	addInt := func(x, y int) int {
		if x < 0 || y < 0 || x > maxInt-y {
			return maxInt
		}
		return x + y
	}
	return core.Resources{
		CPUMillis:   add64(a.CPUMillis, b.CPUMillis),
		MemoryBytes: add64(a.MemoryBytes, b.MemoryBytes),
		DiskBytes:   add64(a.DiskBytes, b.DiskBytes),
		GPUs:        addInt(a.GPUs, b.GPUs),
	}
}

// nonnegativeHeadroom treats corrupt reservations as exhausted and avoids overflow.
func nonnegativeHeadroom(total, reserved int64) int64 {
	if total <= 0 || reserved < 0 || reserved >= total {
		return 0
	}
	return total - reserved
}

func resourceFitCount(capacity, used, requested core.Resources) int {
	slots := -1
	apply := func(available, request int64) {
		if request <= 0 {
			return
		}
		// Clamp before converting to int: an unusually large host capacity
		// must not wrap into a negative slot count and hide usable capacity.
		n64 := available / request
		if n64 < 0 {
			n64 = 0
		}
		maxInt := int64(^uint(0) >> 1)
		if n64 > maxInt {
			n64 = maxInt
		}
		n := int(n64)
		if slots < 0 || n < slots {
			slots = n
		}
	}
	// Compute nonnegative headroom without subtracting first. A malformed or
	// over-reserved host can have used > capacity; direct int64 subtraction
	// may overflow and incorrectly advertise available worker slots.
	remaining := func(total, reserved int64) int64 {
		if total <= 0 || reserved >= total {
			return 0
		}
		if reserved < 0 {
			// Corrupt accounting cannot establish any safe headroom.
			return 0
		}
		return total - reserved
	}
	apply(remaining(capacity.CPUMillis, used.CPUMillis), requested.CPUMillis)
	apply(remaining(capacity.MemoryBytes, used.MemoryBytes), requested.MemoryBytes)
	apply(remaining(capacity.DiskBytes, used.DiskBytes), requested.DiskBytes)
	apply(remaining(int64(capacity.GPUs), int64(used.GPUs)), int64(requested.GPUs))
	if slots < 0 {
		return 0
	}
	return slots
}

func CountsTowardPoolConcurrency(s core.WorkerState) bool {
	switch s {
	case core.WorkerRequested, core.WorkerProvisioning, core.WorkerStarting, core.WorkerRegistering, core.WorkerReady, core.WorkerBusy:
		return true
	default:
		return false
	}
}

func OccupiesHostResources(w core.Worker) bool {
	if w.UnconfirmedCreate || (w.State != core.WorkerDeleted && !w.HostLostAt.IsZero()) {
		return true
	}
	switch w.State {
	case core.WorkerDeleted:
		return false
	case core.WorkerFailed, core.WorkerCompleted, core.WorkerCleanupPending, core.WorkerDeleting:
		return strings.TrimSpace(w.ProviderHandle) != ""
	default:
		return true
	}
}

// EvaluateHosts returns a scheduling decision for each host using the same
// placement-domain capacity and live worker reservations as SelectHost. It is
// used by onboarding preflights so a profile is not reported as eligible when
// current workers have already consumed the host's resources.
func EvaluateHosts(hosts []core.Host, workers []core.Worker, pool core.RunnerPool) []Decision {
	_, domains := placementAccounting(hosts, workers)
	decisions := make([]Decision, 0, len(hosts))
	for _, host := range hosts {
		domain := domains[placementDomainKey(host)]
		reason := domain.RejectionReason(host, pool)
		decisions = append(decisions, Decision{Host: host, Used: domain.Reserved, Reason: reason})
	}
	sort.SliceStable(decisions, func(i, j int) bool {
		return decisions[i].Host.ID < decisions[j].Host.ID
	})
	return decisions
}

func HostRejectionReason(h core.Host, pool core.RunnerPool, used core.Resources) string {
	return hostRejectionReasonWithCapacity(h, pool, used, h.Capacity)
}

func HostRejectionReasonWithCapacity(h core.Host, pool core.RunnerPool, used, capacity core.Resources) string {
	return hostRejectionReasonWithCapacity(h, pool, used, capacity)
}

func schedulableHost(h core.Host) bool {
	return enabledHost(h) && h.Unavailable == nil
}

// RunnerStartRetryReason says why a host briefly gets no new workers of a pool
// whose runners there kept failing to start.
func RunnerStartRetryReason(h core.Host, pool core.RunnerPool) string {
	retry, ok := h.RunnerStartRetries[core.NewRunnerStartKey(pool.ID, pool.Isolation, pool.Image)]
	if !ok {
		return ""
	}
	return "Runners keep failing to start. RunnerHub tries again after " + retry.UTC().Format("15:04:05 UTC") + ". If this continues, see the Failure column under Activity."
}

func heldRunnerReason(h core.Host, pool core.RunnerPool) string {
	if reason := RunnerStartRetryReason(h, pool); reason != "" || core.RunnerImage(pool.Isolation, pool.Image) != "" {
		return reason
	}
	return h.HeldRunners[pool.Isolation]
}

// enabledHost ignores the host's schedule and maintenance window.
func enabledHost(h core.Host) bool {
	return h.State == core.HostOnline && !h.SchedulingDisabled && !h.LostCleanupFull()
}

func hostRejectionReasonWithCapacity(h core.Host, pool core.RunnerPool, used, capacity core.Resources) string {
	if h.LostCleanupFull() {
		return "lost-worker quarantine full"
	}
	if h.SchedulingDisabled {
		return "host disabled for scheduling"
	}
	if h.Unavailable != nil {
		return h.Unavailable.Reason
	}
	if reason := heldRunnerReason(h, pool); reason != "" {
		return reason
	}
	// A disk-only reservation becomes zero on trusted tmpfs workers. Such a
	// worker would consume no accounted resources and permit unbounded admission.
	if r := EffectivePoolResources(h, pool); r.CPUMillis == 0 && r.MemoryBytes == 0 && r.DiskBytes == 0 && r.GPUs == 0 {
		return "effective pool reservation is zero on this host"
	}
	if h.State != core.HostOnline {
		return "not online"
	}
	if !matchTags(h.Tags, pool.HostSelector) {
		return "selector mismatch"
	}
	if reason := specializedHostRejectionReason(h, pool); reason != "" {
		return reason
	}
	if !supportsIsolation(h, pool.Isolation) {
		return "isolation unsupported"
	}
	if reason := resourceExhaustionReason(capacity, used, EffectivePoolResources(h, pool)); reason != "" {
		return reason
	}
	return ""
}

func PlacementDomainKey(h core.Host) string {
	if id := strings.TrimSpace(h.PlacementDomainID); id != "" {
		return "domain:" + id
	}
	return "host:" + h.ID
}
func placementDomainKey(h core.Host) string { return PlacementDomainKey(h) }
func PlacementDomainForWorker(hosts map[string]core.Host, hostID string) string {
	seen := map[string]bool{}
	for hostID != "" && !seen[hostID] {
		seen[hostID] = true
		h, ok := hosts[hostID]
		if !ok {
			return "host:" + hostID
		}
		if h.State == core.HostArchived && h.MergedIntoHostID != "" {
			hostID = h.MergedIntoHostID
			continue
		}
		return placementDomainKey(h)
	}
	return "host:" + hostID
}
func minimumResources(a, b core.Resources) core.Resources {
	min := func(x, y int64) int64 {
		if x < y {
			return x
		}
		return y
	}
	gpus := a.GPUs
	if b.GPUs < gpus {
		gpus = b.GPUs
	}
	return core.Resources{CPUMillis: min(a.CPUMillis, b.CPUMillis), MemoryBytes: min(a.MemoryBytes, b.MemoryBytes), DiskBytes: min(a.DiskBytes, b.DiskBytes), GPUs: gpus}
}

func specializedHostRejectionReason(h core.Host, pool core.RunnerPool) string {
	dedicated := core.UntrustedDedicatedHost(h)
	if pool.EffectiveTrust() != core.TrustTrusted {
		if !dedicated {
			return "untrusted workers require a dedicated host"
		}
		return core.ErrUntrustedIsolation.Error()
	}
	if dedicated {
		return "dedicated untrusted host rejects trusted jobs"
	}
	// Older host records carry the workload tag. New heartbeats retain only the provider feature.
	androidOnly := h.SystemTags["feature.android-emulator-only"] == "true" || h.SystemTags[core.AndroidEmulatorDedicatedTag] == "true"
	if androidOnly && !core.IsAndroidEmulatorPool(pool) {
		return "dedicated native KVM host only accepts Android emulator jobs"
	}
	if reason := egressRejectionReason(h, pool); reason != "" {
		return reason
	}
	// An agent sets this only while it isolates workers, so every open worker
	// needs a network. Restricted ones have their own reason above.
	if reason := h.SystemTags[core.WorkerNetworkUnavailableTag]; reason != "" && h.Provider == "docker" && !pool.RestrictsEgress() {
		return "host cannot give an isolated worker its own Docker network (" + reason + ")"
	}
	if !core.IsAndroidEmulatorPool(pool) {
		return ""
	}
	if h.Provider != "process" || h.OS != "linux" || h.Architecture != "amd64" {
		return "Android emulator requires a Linux amd64 native process host"
	}
	if h.SystemTags[core.AndroidEmulatorCapabilityTag] != "true" {
		return "KVM unavailable to the host runner user (verified hardware.kvm capability missing)"
	}
	return ""
}

// egressRejectionReason keeps a restricted pool off every host whose agent has
// not verified enforcement. It reads SystemTags only, so an operator-defined
// tag cannot stand in for the capability.
func egressRejectionReason(h core.Host, pool core.RunnerPool) string {
	if !pool.RestrictsEgress() || h.SystemTags[core.EgressInternetOnlyTag] == "true" && h.Provider == "docker" && pool.EgressPolicy == core.EgressInternetOnly {
		return ""
	}
	reason := "host cannot enforce the " + pool.EgressPolicy + " egress policy"
	switch detail := h.SystemTags[core.EgressUnavailableReasonTag]; {
	case h.Provider != "docker":
		return reason + " (requires a Docker host)"
	case detail == core.EgressNotChecked:
		return "host has not verified the " + pool.EgressPolicy + " egress policy yet; try again in a minute"
	case detail != "":
		return reason + " (" + detail + ")"
	default:
		return reason + " (not reported; update the agent)"
	}
}

// WantsEgressCheck reports whether a Docker host should verify that it can
// enforce the pool's egress policy, because the pool could otherwise run there.
func WantsEgressCheck(h core.Host, pool core.RunnerPool) bool {
	return pool.EffectiveTrust() == core.TrustTrusted && pool.EgressPolicy == core.EgressInternetOnly &&
		h.Provider == "docker" && matchTags(h.Tags, pool.HostSelector) && supportsIsolation(h, pool.Isolation)
}

func EffectiveWorkerResources(w core.Worker) core.Resources {
	r := w.Resources
	if tmpfsWorkdir(w.ProviderID, w.Isolation) {
		r.DiskBytes = 0
	}
	if dockerDinD(w.ProviderID, w.Isolation) && !w.AggregateResources {
		r = conservativeDinDReservation(r)
	}
	return r
}

func EffectivePoolResources(h core.Host, pool core.RunnerPool) core.Resources {
	r := pool.Resources
	if tmpfsWorkdir(h.Provider, pool.Isolation) {
		r.DiskBytes = 0
	}
	if dockerDinD(h.Provider, pool.Isolation) && !HostSupportsAggregateResourceGroups(h) {
		r = conservativeDinDReservation(r)
	}
	return r
}

func dockerDinD(provider string, isolation core.IsolationMode) bool {
	return provider == "docker" && isolation == core.IsolationContainerDinD
}

func HostSupportsAggregateResourceGroups(h core.Host) bool {
	return h.Provider == "docker" && h.Tags != nil && h.Tags["feature.aggregateResourceGroups"] == "true"
}

func conservativeDinDReservation(r core.Resources) core.Resources {
	// A DinD worker is two outer containers: the Actions runner and a privileged
	// Docker daemon. Both receive the requested per-container CPU/RAM ceiling,
	// so reserve two envelopes at the host scheduler. Disk is already backed by
	// the host and is reserved once; GPU assignment also remains singular.
	r.CPUMillis = saturatingDouble(r.CPUMillis)
	r.MemoryBytes = saturatingDouble(r.MemoryBytes)
	return r
}

func saturatingDouble(v int64) int64 {
	const maxInt64 = int64(9223372036854775807)
	// A malformed negative reservation can wrap to zero when doubled.
	if v < 0 || v > maxInt64/2 {
		return maxInt64
	}
	return v * 2
}

func tmpfsWorkdir(provider string, isolation core.IsolationMode) bool {
	return isolation == core.IsolationContainerTrusted && (provider == "docker" || provider == "truenas")
}

func resourceExhaustionReason(cap, used, req core.Resources) string {
	var reasons []string
	// Check reservations before subtraction: over-reserved or malformed
	// accounting must not overflow into apparent free host capacity.
	remaining := func(total, reserved int64) int64 {
		if total <= 0 || reserved >= total {
			return 0
		}
		if reserved < 0 {
			return 0
		}
		return total - reserved
	}
	if available := remaining(cap.CPUMillis, used.CPUMillis); available < req.CPUMillis {
		reasons = append(reasons, fmt.Sprintf("cpu exhausted (available=%dm requested=%dm)", available, req.CPUMillis))
	}
	if available := remaining(cap.MemoryBytes, used.MemoryBytes); available < req.MemoryBytes {
		reasons = append(reasons, fmt.Sprintf("memory exhausted (available=%d requested=%d)", available, req.MemoryBytes))
	}
	if available := remaining(cap.DiskBytes, used.DiskBytes); available < req.DiskBytes {
		reasons = append(reasons, fmt.Sprintf("disk exhausted (available=%d requested=%d)", available, req.DiskBytes))
	}
	if available := remaining(int64(cap.GPUs), int64(used.GPUs)); available < int64(req.GPUs) {
		reasons = append(reasons, fmt.Sprintf("gpu exhausted (available=%d requested=%d)", available, req.GPUs))
	}
	return strings.Join(reasons, ", ")
}

func matchTags(tags, sel map[string]string) bool {
	for k, v := range sel {
		if tags[k] != v {
			return false
		}
	}
	return true
}

func supportsIsolation(h core.Host, mode core.IsolationMode) bool {
	if h.Tags == nil {
		return mode == core.IsolationContainerTrusted && h.Provider == "docker"
	}
	key := "isolation." + string(mode)
	if v, ok := h.Tags[key]; ok {
		return v == "true"
	}
	return mode == core.IsolationContainerTrusted && h.Provider == "docker"
}

// AutoSizeCPUCeiling returns the largest per-worker CPU request (in the pool's
// own units) that lets the pool's configured concurrency be placed on its best
// compatible, empty placement domain. It uses the same domain capacity as
// admission (the minimum reported by agents sharing a domain), the
// conservative DinD x2 reservation on hosts without verified aggregate
// resource groups, and the pool's RAM/disk/GPU requests: when another
// resource limits a domain to fewer workers than the configured concurrency,
// CPU may grow to fill that smaller number of slots. It deliberately ignores
// CPU overcommit: requests that grew into it would use up the extra slots and
// leave as few jobs running as before, under more contention. It also ignores
// schedules and maintenance windows, so that a pool's size does not change with
// the time of day. known is false when no
// compatible domain can hold even one worker, in which case no ceiling applies.
func AutoSizeCPUCeiling(hosts []core.Host, pool core.RunnerPool) (ceiling int64, known bool) {
	domainCapacity := make(map[string]core.Resources)
	for _, h := range hosts {
		if !enabledHost(h) {
			continue
		}
		key := placementDomainKey(h)
		if capacity, ok := domainCapacity[key]; ok {
			domainCapacity[key] = minimumResources(capacity, h.Capacity)
		} else {
			domainCapacity[key] = h.Capacity
		}
	}
	for _, h := range hosts {
		if !enabledHost(h) {
			continue
		}
		if !matchTags(h.Tags, pool.HostSelector) || specializedHostRejectionReason(h, pool) != "" || !supportsIsolation(h, pool.Isolation) {
			continue
		}
		capacity := domainCapacity[placementDomainKey(h)]
		slots := int64(pool.MaxConcurrency)
		if slots < 1 {
			slots = 1
		}
		req := EffectivePoolResources(h, pool)
		for _, pair := range [][2]int64{
			{capacity.MemoryBytes, req.MemoryBytes},
			{capacity.DiskBytes, req.DiskBytes},
			{int64(capacity.GPUs), int64(req.GPUs)},
		} {
			if pair[1] > 0 {
				slots = min(slots, pair[0]/pair[1])
			}
		}
		if slots < 1 || capacity.CPUMillis <= 0 {
			continue
		}
		perWorker := capacity.CPUMillis / slots
		if pool.Resources.CPUMillis > 0 && req.CPUMillis > pool.Resources.CPUMillis {
			// Scale back to the pool's units (legacy DinD reserves x2).
			perWorker = scaleCPUPerWorker(perWorker, pool.Resources.CPUMillis, req.CPUMillis)
		}
		if !known || perWorker > ceiling {
			ceiling, known = perWorker, true
		}
	}
	return ceiling, known
}

// scaleCPUPerWorker returns v*num/den using a 128-bit intermediate so huge
// agent-reported capacity cannot overflow int64; it saturates at MaxInt64.
func scaleCPUPerWorker(v, num, den int64) int64 {
	if den <= 0 || num <= 0 || v <= 0 {
		return v
	}
	hi, lo := bits.Mul64(uint64(v), uint64(num))
	if hi >= uint64(den) {
		return math.MaxInt64
	}
	q, _ := bits.Div64(hi, lo, uint64(den))
	if q > math.MaxInt64 {
		return math.MaxInt64
	}
	return int64(q)
}
