package telemetry

import (
	"fmt"
	"slices"
	"sort"
	"sync"
	"time"

	"github.com/eutelic/runnerhub/internal/core"
)

const maxTrackedPools = 256

// QueueBuckets are the upper bounds of PoolSnapshot.QueueBuckets. Longer
// delays only count in QueueSamples.
var QueueBuckets = [...]time.Duration{
	5 * time.Second, 15 * time.Second, 30 * time.Second, time.Minute, 2 * time.Minute,
	5 * time.Minute, 10 * time.Minute, 30 * time.Minute, time.Hour,
}

type Snapshot struct {
	RunnerRequests   uint64        `json:"runnerRequests"`
	LifecycleSuccess uint64        `json:"lifecycleSuccess"`
	LifecycleFailure uint64        `json:"lifecycleFailure"`
	ProvisionTotal   time.Duration `json:"provisionTotal"`
	CleanupTotal     time.Duration `json:"cleanupTotal"`
	// ProviderDelete* are process-local counts of authenticated agent command
	// results; they do not independently prove physical Docker resource reclamation.
	ProviderDeleteAttempts      uint64        `json:"providerDeleteAttempts"`
	ProviderDeleteFailures      uint64        `json:"providerDeleteFailures"`
	ProviderDeleteMeasured      uint64        `json:"providerDeleteMeasured"`
	ProviderDeleteDurationTotal time.Duration `json:"providerDeleteDurationTotal"`
	Scope                       string        `json:"scope"`
	QueueSamples                uint64        `json:"queueSamples"`
	QueueTotal                  time.Duration `json:"queueTotal"`
}

type PoolSnapshot struct {
	QueueSamples uint64        `json:"queueSamples"`
	QueueTotal   time.Duration `json:"queueTotal"`
	// QueueBuckets counts each delay once, in the first bucket that fits it.
	QueueBuckets [len(QueueBuckets)]uint64 `json:"-"`
}

type Metrics struct {
	mu        sync.Mutex
	s         Snapshot
	pools     map[string]PoolSnapshot
	poolOrder []string
}

func (m *Metrics) RunnerRequested() {
	m.mu.Lock()
	m.s.RunnerRequests++
	m.mu.Unlock()
}

func (m *Metrics) Lifecycle(ok bool, provision, cleanup time.Duration) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if ok {
		m.s.LifecycleSuccess++
	} else {
		m.s.LifecycleFailure++
	}
	m.s.ProvisionTotal += max(provision, 0)
	m.s.CleanupTotal += max(cleanup, 0)
}

// ProviderDeletion records one accepted agent-side provider delete result.
// Duration is optional because older agents do not report it. The count and
// latency describe command outcomes, not host-volume ownership or reclamation.
func (m *Metrics) ProviderDeletion(ok bool, duration time.Duration) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.s.ProviderDeleteAttempts++
	if !ok {
		m.s.ProviderDeleteFailures++
	}
	if duration > 0 && duration <= 24*time.Hour {
		m.s.ProviderDeleteMeasured++
		m.s.ProviderDeleteDurationTotal += duration
	}
}

func (m *Metrics) Queue(poolID string, d time.Duration) {
	// A measured zero wait is valid; only negative durations indicate clock skew.
	if d < 0 {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()

	m.s.QueueSamples++
	m.s.QueueTotal += d
	if poolID == "" {
		return
	}
	if m.pools == nil {
		m.pools = make(map[string]PoolSnapshot)
	}
	if _, ok := m.pools[poolID]; !ok {
		if len(m.pools) >= maxTrackedPools {
			oldest := m.poolOrder[0]
			delete(m.pools, oldest)
			m.poolOrder = m.poolOrder[1:]
		}
		m.poolOrder = append(m.poolOrder, poolID)
	}
	s := m.pools[poolID]
	s.QueueSamples++
	s.QueueTotal += d
	for i, bound := range QueueBuckets {
		if d <= bound {
			s.QueueBuckets[i]++
			break
		}
	}
	m.pools[poolID] = s
}

func (m *Metrics) Snapshot() Snapshot {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := m.s
	out.Scope = "process-local-volatile"
	return out
}

func (m *Metrics) PoolSnapshot(poolID string) PoolSnapshot {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.pools[poolID]
}

type CostInput struct {
	Watts             float64
	Hours             float64
	EnergyPricePerKWh float64
	HardwareMonthly   float64
	Jobs              int
}

type CostEstimate struct {
	EnergyCost float64 `json:"energyCost"`
	TotalCost  float64 `json:"totalCost"`
	CostPerJob float64 `json:"costPerJob"`
}

func EstimateCost(i CostInput) CostEstimate {
	energy := i.Watts * i.Hours / 1000 * i.EnergyPricePerKWh
	total := energy + i.HardwareMonthly
	per := 0.0
	if i.Jobs > 0 {
		per = total / float64(i.Jobs)
	}
	return CostEstimate{EnergyCost: energy, TotalCost: total, CostPerJob: per}
}

// ResourceHistoryMaxAge is the oldest usage sample resource sizing learns
// from; callers may bound the worker history they pass in to this age.
const ResourceHistoryMaxAge = 90 * 24 * time.Hour

func RecommendConcurrency(avgQueue time.Duration, utilization float64, current int) int {
	if current < 1 {
		current = 1
	}
	if avgQueue > 30*time.Second && utilization > 0.75 {
		return current + 1
	}
	if avgQueue < 5*time.Second && utilization < 0.25 && current > 1 {
		return current - 1
	}
	return current
}

const (
	resourceHistoryJobs                  = 50
	resourceMinimumJobs                  = 5
	resourceMinimumWellSampledJobs       = 5
	resourceHistoryMaxAge                = ResourceHistoryMaxAge
	cpuStepMillis                  int64 = 250
	memoryStepBytes                int64 = 512 << 20
	minimumCPUMillis               int64 = 500
	minimumMemoryBytes             int64 = 1 << 30
)

type ResourceRecommendation struct {
	Jobs               int            `json:"jobs"`
	WellSampledJobs    int            `json:"wellSampledJobs,omitempty"`
	RejectedJobs       int            `json:"rejectedJobs,omitempty"`
	StaleJobs          int            `json:"staleJobs,omitempty"`
	Ready              bool           `json:"ready"`
	Confidence         string         `json:"confidence"`
	Current            core.Resources `json:"current"`
	Recommended        core.Resources `json:"recommended"`
	CPUPeakP95Millis   int64          `json:"cpuPeakP95Millis,omitempty"`
	CPUPeakMaxMillis   int64          `json:"cpuPeakMaxMillis,omitempty"`
	MemoryPeakP95Bytes int64          `json:"memoryPeakP95Bytes,omitempty"`
	MemoryPeakMaxBytes int64          `json:"memoryPeakMaxBytes,omitempty"`
	ResetAt            *time.Time     `json:"resetAt,omitempty"`
	UsageBasis         string         `json:"usageBasis"`
	Reason             string         `json:"reason"`
}

type usagePoint struct {
	at      time.Time
	cpu     int64
	memory  int64
	samples uint64
	oom     bool
}

func workerTerminalAt(worker core.Worker) time.Time {
	at := worker.CompletedAt
	if at.IsZero() {
		at = worker.FailedAt
	}
	if at.IsZero() {
		at = worker.UpdatedAt
	}
	return at
}

func workerUsageForSizing(pool core.RunnerPool, worker core.Worker) (int64, int64, bool) {
	cpu := worker.Usage.PeakCPUMillis
	memory := worker.Usage.PeakMemoryBytes
	isolation := worker.Isolation
	if isolation == "" {
		isolation = pool.Isolation
	}
	if isolation == core.IsolationContainerDinD {
		// The DinD resource contract is now a total logical-worker budget.
		// Historical/fallback jobs used independent per-container envelopes and
		// cannot be converted safely, so never mix them into aggregate learning.
		if !worker.AggregateResources || !worker.Usage.AggregateResources {
			return 0, 0, false
		}
		if cpu <= 0 || memory <= 0 {
			return 0, 0, false
		}
	} else {
		// For single-container workers the envelope is equivalent to aggregate
		// usage. Prefer it when available, while retaining compatibility with
		// historical trusted-runner samples.
		if worker.Usage.PeakEnvelopeCPUMillis > 0 {
			cpu = worker.Usage.PeakEnvelopeCPUMillis
		}
		if worker.Usage.PeakEnvelopeMemoryBytes > 0 {
			memory = worker.Usage.PeakEnvelopeMemoryBytes
		}
	}
	if worker.ProviderOOMKilled && worker.Resources.MemoryBytes > 0 && memory < worker.Resources.MemoryBytes {
		// An OOM kill is direct evidence that the configured memory ceiling was
		// insufficient even when the 15s sampling cadence missed the final spike.
		memory = worker.Resources.MemoryBytes
	}
	if cpu <= 0 || memory <= 0 {
		return 0, 0, false
	}

	// Reject impossible/corrupt samples instead of allowing one historical
	// telemetry bug to permanently inflate a repository's learned size.
	if worker.Resources.CPUMillis > 0 {
		tolerance := max64(cpuStepMillis, worker.Resources.CPUMillis/20)
		if cpu > worker.Resources.CPUMillis+tolerance {
			return 0, 0, false
		}
	}
	if worker.Resources.MemoryBytes > 0 {
		tolerance := max64(memoryStepBytes, worker.Resources.MemoryBytes/20)
		if memory > worker.Resources.MemoryBytes+tolerance {
			return 0, 0, false
		}
	}
	return cpu, memory, true
}

type sizingUse int

const (
	sizingIgnored sizingUse = iota
	sizingStale
	sizingRejected
	sizingValid
)

// sizingPoint decides whether a worker is evidence for the size of pool.
func sizingPoint(pool core.RunnerPool, worker core.Worker, now time.Time) (usagePoint, sizingUse) {
	if worker.PoolID != pool.ID || worker.Usage.Samples == 0 || worker.StartedAt.IsZero() {
		return usagePoint{}, sizingIgnored
	}
	terminal := !worker.CompletedAt.IsZero() || !worker.FailedAt.IsZero()
	switch worker.State {
	case core.WorkerCompleted, core.WorkerFailed, core.WorkerCleanupPending, core.WorkerDeleting, core.WorkerDeleted:
		terminal = true
	}
	if !terminal {
		return usagePoint{}, sizingIgnored
	}
	if !worker.JobSucceeded() && !worker.ProviderOOMKilled {
		return usagePoint{}, sizingIgnored
	}
	at := workerTerminalAt(worker)
	if !pool.LearningResetAt.IsZero() {
		// A reset begins a new cohort of workers, not merely a new completion
		// window. A runner created under the old limits may finish after the
		// reset and must not contaminate learning for the new configuration.
		cohortAt := worker.CreatedAt
		if cohortAt.IsZero() {
			cohortAt = worker.StartedAt
		}
		if cohortAt.IsZero() || !cohortAt.After(pool.LearningResetAt) {
			return usagePoint{}, sizingIgnored
		}
	}
	observedAt := worker.Usage.UpdatedAt
	if observedAt.IsZero() {
		observedAt = workerTerminalAt(worker)
	}
	if observedAt.IsZero() || now.Sub(observedAt) > resourceHistoryMaxAge {
		return usagePoint{}, sizingStale
	}
	cpu, memory, valid := workerUsageForSizing(pool, worker)
	if !valid {
		return usagePoint{}, sizingRejected
	}
	return usagePoint{at: at, cpu: cpu, memory: memory, samples: worker.Usage.Samples, oom: worker.ProviderOOMKilled}, sizingValid
}

// SizingHistory collects the part of a pool's history that decides its
// recommended size, so the rest does not have to be read. Add the pool's
// workers most recently updated first; RecommendResources then recommends the
// same size for Workers as for the whole history.
type SizingHistory struct {
	Pool    core.RunnerPool
	Workers []core.Worker
	// Skew is how far a job's end may lie after the last update of its worker.
	Skew   time.Duration
	newest []time.Time // ends of the latest well-sampled jobs, newest first
}

// Add reports whether workers last updated before this one are still needed.
func (h *SizingHistory) Add(worker core.Worker, updatedAt time.Time) bool {
	// A worker can be updated long after its job, so the first 50 well-sampled
	// jobs read are not always the latest 50.
	if len(h.newest) == resourceHistoryJobs && updatedAt.Add(h.Skew).Before(h.newest[resourceHistoryJobs-1]) {
		return false
	}
	point, use := sizingPoint(h.Pool, worker, time.Now().UTC())
	if use == sizingIgnored {
		return true
	}
	h.Workers = append(h.Workers, worker)
	if use == sizingValid && point.samples >= 2 {
		i := sort.Search(len(h.newest), func(i int) bool { return h.newest[i].Before(point.at) })
		h.newest = slices.Insert(h.newest, i, point.at)
		h.newest = h.newest[:min(len(h.newest), resourceHistoryJobs)]
	}
	return true
}

func RecommendResources(pool core.RunnerPool, workers []core.Worker) ResourceRecommendation {
	usageBasis := "per-container-envelope"
	if pool.Isolation == core.IsolationContainerDinD {
		usageBasis = "logical-worker-aggregate"
	}
	out := ResourceRecommendation{
		Current:     pool.Resources,
		Recommended: pool.Resources,
		UsageBasis:  usageBasis,
		Reason:      "collecting completed-job usage samples",
	}
	if !pool.LearningResetAt.IsZero() {
		reset := pool.LearningResetAt
		out.ResetAt = &reset
	}
	points := make([]usagePoint, 0, len(workers))
	now := time.Now().UTC()
	for _, worker := range workers {
		switch point, use := sizingPoint(pool, worker, now); use {
		case sizingStale:
			out.StaleJobs++
		case sizingRejected:
			out.RejectedJobs++
		case sizingValid:
			points = append(points, point)
		}
	}
	sort.Slice(points, func(i, j int) bool { return points[i].at.After(points[j].at) })
	points = sizingWindow(points)
	out.Jobs = len(points)
	for _, point := range points {
		if point.samples >= 2 {
			out.WellSampledJobs++
		}
	}
	if out.WellSampledJobs < resourceMinimumWellSampledJobs {
		out.Confidence = "collecting"
		out.Reason = fmt.Sprintf(
			"collecting well-sampled completed-job usage history; %d valid jobs and %d with at least 2 usage samples (need %d)",
			out.Jobs, out.WellSampledJobs, resourceMinimumWellSampledJobs,
		)
		if out.RejectedJobs > 0 {
			out.Reason += fmt.Sprintf("; %d incompatible or legacy samples ignored", out.RejectedJobs)
		}
		if out.StaleJobs > 0 {
			out.Reason += fmt.Sprintf("; %d stale telemetry samples ignored (older than 90 days)", out.StaleJobs)
		}
		return out
	}
	switch {
	case out.WellSampledJobs >= 25:
		out.Confidence = "high"
	case out.WellSampledJobs >= 10:
		out.Confidence = "medium"
	default:
		out.Confidence = "low"
	}
	cpus := make([]int64, 0, len(points))
	memories := make([]int64, 0, len(points))
	oomMemoryFloor := int64(0)
	for _, point := range points {
		// A job observed only once (typically a few seconds long) has almost
		// certainly missed its bursts. Such samples can raise the CPU tail and
		// memory maximum, but must not dilute the CPU p95 used for sizing.
		if point.samples >= 2 {
			cpus = append(cpus, point.cpu)
		}
		if point.cpu > out.CPUPeakMaxMillis {
			out.CPUPeakMaxMillis = point.cpu
		}
		memories = append(memories, point.memory)
		if point.oom && point.memory > oomMemoryFloor {
			oomMemoryFloor = point.memory
		}
	}
	out.CPUPeakP95Millis = percentile95(cpus)
	out.MemoryPeakP95Bytes = percentile95(memories)
	for _, memory := range memories {
		if memory > out.MemoryPeakMaxBytes {
			out.MemoryPeakMaxBytes = memory
		}
	}
	cpuTarget := roundUp(max64(minimumCPUMillis, addHeadroom(out.CPUPeakP95Millis)), cpuStepMillis)
	// Memory is a hard failure boundary, unlike CPU quota. A rare legitimate
	// memory-heavy job must not be discarded by p95 and then OOM after a
	// downsize, so memory sizing uses the maximum recent valid peak.
	memoryBasis := max64(out.MemoryPeakMaxBytes, oomMemoryFloor)
	memoryTarget := roundUp(max64(minimumMemoryBytes, addHeadroom(memoryBasis)), memoryStepBytes)
	if closeEnough(cpuTarget, pool.Resources.CPUMillis, cpuStepMillis) {
		cpuTarget = pool.Resources.CPUMillis
	}
	if closeEnough(memoryTarget, pool.Resources.MemoryBytes, memoryStepBytes) {
		memoryTarget = pool.Resources.MemoryBytes
	}
	// Upsizing can act on a small history because it only adds capacity.
	// Downsizing is riskier: require 25 jobs with at least two runtime samples
	// each so a collection of very short/sparsely observed jobs cannot shrink a
	// pool based on systematically missed bursts. Frequent tiny jobs (cron
	// prunes, labelers) no longer block this: the window keeps the most recent
	// well-sampled jobs regardless of how many sparse jobs ran in between.
	canDownsize := out.WellSampledJobs >= 25
	if !canDownsize && cpuTarget < pool.Resources.CPUMillis {
		cpuTarget = pool.Resources.CPUMillis
	}
	cpuP95Target := cpuTarget
	cpuTailHeldDownsize := canDownsize && cpuP95Target < pool.Resources.CPUMillis && out.CPUPeakMaxMillis > cpuP95Target
	if cpuTailHeldDownsize {
		// A recent, valid high-CPU job remains in the learning window; p95 alone
		// would hide this workload class. Never shrink below that observed peak,
		// but do not freeze an inflated reservation either: holding the current
		// size whenever max > p95 made downsizing practically unreachable.
		cpuTarget = roundUp(out.CPUPeakMaxMillis, cpuStepMillis)
		if cpuTarget > pool.Resources.CPUMillis {
			cpuTarget = pool.Resources.CPUMillis
		}
	}
	if !canDownsize && memoryTarget < pool.Resources.MemoryBytes {
		memoryTarget = pool.Resources.MemoryBytes
	}
	out.Recommended.CPUMillis = cpuTarget
	out.Recommended.MemoryBytes = memoryTarget
	out.Ready = true
	if pool.Isolation == core.IsolationContainerDinD {
		out.Reason = "CPU p95 and RAM max logical-worker aggregate peaks plus 25% headroom; downsizing requires 25 jobs with at least 2 samples each"
	} else {
		out.Reason = "CPU p95 and RAM max per-container peaks plus 25% headroom; downsizing requires 25 jobs with at least 2 samples each"
	}
	if oomMemoryFloor > out.MemoryPeakMaxBytes {
		out.Reason += "; recent OOM pressure raises the memory floor"
	}
	if cpuTailHeldDownsize {
		out.Reason += fmt.Sprintf("; CPU downsize limited to %dm because recent max peak %dm exceeds p95-based target %dm", cpuTarget, out.CPUPeakMaxMillis, cpuP95Target)
	}
	if out.StaleJobs > 0 {
		out.Reason += fmt.Sprintf("; %d stale telemetry samples ignored (older than 90 days)", out.StaleJobs)
	}
	if out.WellSampledJobs < 25 {
		out.Reason += fmt.Sprintf("; downsize held because only %d jobs are well-sampled", out.WellSampledJobs)
	}
	if out.RejectedJobs > 0 {
		out.Reason += fmt.Sprintf("; %d incompatible or legacy samples ignored", out.RejectedJobs)
	}
	return out
}

// sizingWindow keeps the most recent resourceHistoryJobs well-sampled points
// plus any sparse (single-sample) points that completed within the same time
// span. Points must be sorted newest first. Selecting by well-sampled count
// rather than by raw job count prevents a flood of short jobs from evicting all
// meaningful evidence and permanently blocking downsizing.
func sizingWindow(points []usagePoint) []usagePoint {
	well := 0
	for i, point := range points {
		if point.samples < 2 {
			continue
		}
		well++
		if well == resourceHistoryJobs {
			return points[:i+1]
		}
	}
	return points
}

// ApplyCPUCeiling limits CPU growth for a ready recommendation so the pool's
// configured concurrency can still be placed on its best compatible domain.
// CPU is compressible: CPU-bound builds scale their parallelism to whatever
// quota they are given and then saturate it, so "peak plus headroom" would
// otherwise ratchet upward indefinitely and starve concurrency.
//
// The ceiling only stops growth; it never pushes CPU below the pool's current
// request. Decreases remain governed by the evidence-based downsize gate, so a
// host going offline (which shrinks the ceiling) cannot trigger a reduction
// that is reversed when the host returns. Memory is a hard failure bound and is
// never capped here. known=false means no compatible capacity is known.
func ApplyCPUCeiling(rec *ResourceRecommendation, ceilingMillis int64, known bool) {
	if rec == nil || !rec.Ready || !known {
		return
	}
	ceiling := (ceilingMillis / cpuStepMillis) * cpuStepMillis
	infeasible := ceiling < minimumCPUMillis
	if infeasible {
		ceiling = minimumCPUMillis
	}
	if ceiling < rec.Current.CPUMillis {
		ceiling = rec.Current.CPUMillis
	}
	if rec.Recommended.CPUMillis <= ceiling {
		return
	}
	rec.Recommended.CPUMillis = ceiling
	if infeasible {
		rec.Reason += fmt.Sprintf("; CPU growth capped at %dm: the configured concurrency cannot fit any compatible host even at the minimum CPU request", ceiling)
		return
	}
	rec.Reason += fmt.Sprintf("; CPU growth capped at %dm so the pool's configured concurrency fits its largest compatible host", ceiling)
}

// HoldCPUDecrease keeps the current CPU request when jobs may have shared
// overcommitted CPU. Contention lowers observed peaks, so shrinking requests
// on that evidence would pack more jobs in and lower the peaks again.
func HoldCPUDecrease(rec *ResourceRecommendation) {
	if rec == nil || !rec.Ready || rec.Recommended.CPUMillis >= rec.Current.CPUMillis {
		return
	}
	rec.Recommended.CPUMillis = rec.Current.CPUMillis
	rec.Reason += "; CPU decrease withheld because a compatible host overcommits CPU, which can hide true peaks"
}

func percentile95(values []int64) int64 {
	if len(values) == 0 {
		return 0
	}
	cp := append([]int64(nil), values...)
	sort.Slice(cp, func(i, j int) bool { return cp[i] < cp[j] })
	index := (95*len(cp) + 99) / 100
	if index < 1 {
		index = 1
	}
	if index > len(cp) {
		index = len(cp)
	}
	return cp[index-1]
}

func addHeadroom(value int64) int64 {
	if value <= 0 {
		return 0
	}
	return (value*125 + 99) / 100
}

func roundUp(value, step int64) int64 {
	if step <= 0 || value <= 0 {
		return value
	}
	return ((value + step - 1) / step) * step
}

func closeEnough(target, current, step int64) bool {
	if target <= 0 || current <= 0 {
		return false
	}
	diff := target - current
	if diff < 0 {
		diff = -diff
	}
	threshold := current / 10
	if threshold < step {
		threshold = step
	}
	return diff < threshold
}

func max64(a, b int64) int64 {
	if a > b {
		return a
	}
	return b
}
