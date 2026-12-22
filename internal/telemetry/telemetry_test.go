package telemetry

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/core"
)

func TestQueueMetricsArePoolSpecific(t *testing.T) {
	var m Metrics
	m.Queue("fast", 2*time.Second)
	m.Queue("fast", 4*time.Second)
	m.Queue("slow", 90*time.Second)

	fast := m.PoolSnapshot("fast")
	slow := m.PoolSnapshot("slow")
	if fast.QueueSamples != 2 || fast.QueueTotal != 6*time.Second {
		t.Fatalf("fast snapshot=%+v", fast)
	}
	if slow.QueueSamples != 1 || slow.QueueTotal != 90*time.Second {
		t.Fatalf("slow snapshot=%+v", slow)
	}

	global := m.Snapshot()
	if global.QueueSamples != 3 || global.QueueTotal != 96*time.Second {
		t.Fatalf("global snapshot=%+v", global)
	}
}

func TestQueueMetricsPoolTrackingIsBounded(t *testing.T) {
	var m Metrics
	for i := 0; i < maxTrackedPools+32; i++ {
		m.Queue(fmt.Sprintf("pool-%03d", i), time.Second)
	}
	if len(m.pools) != maxTrackedPools {
		t.Fatalf("tracked pools=%d, want %d", len(m.pools), maxTrackedPools)
	}
	if _, ok := m.pools["pool-000"]; ok {
		t.Fatal("oldest pool metric was not evicted")
	}
	if _, ok := m.pools[fmt.Sprintf("pool-%03d", maxTrackedPools+31)]; !ok {
		t.Fatal("newest pool metric missing")
	}
}

func TestRecommendResourcesUsesP95PeakWithHeadroom(t *testing.T) {
	pool := core.RunnerPool{
		ID:        "p1",
		Resources: core.Resources{CPUMillis: 2000, MemoryBytes: 4 << 30, DiskBytes: 20 << 30},
	}
	cpuPeaks := []int64{1000, 1200, 1400, 1600, 2000}
	memoryPeaks := []int64{2 << 30, 5 << 29, 3 << 30, 7 << 29, 4 << 30}
	workers := make([]core.Worker, 0, len(cpuPeaks))
	base := time.Now().UTC().Add(-2 * time.Hour)
	for i := range cpuPeaks {
		workers = append(workers, core.Worker{
			ID:          fmt.Sprintf("w-%d", i),
			PoolID:      pool.ID,
			State:       core.WorkerDeleted,
			StartedAt:   base.Add(time.Duration(i) * time.Minute),
			CompletedAt: base.Add(time.Duration(i)*time.Minute + 30*time.Second),
			Usage: core.ResourceUsageSummary{
				PeakCPUMillis:   cpuPeaks[i],
				PeakMemoryBytes: memoryPeaks[i],
				Samples:         2,
			},
		})
	}
	got := RecommendResources(pool, workers)
	if !got.Ready || got.Jobs != 5 {
		t.Fatalf("recommendation not ready: %+v", got)
	}
	if got.CPUPeakP95Millis != 2000 {
		t.Fatalf("cpu p95=%d, want 2000", got.CPUPeakP95Millis)
	}
	if got.Recommended.CPUMillis != 2500 {
		t.Fatalf("recommended cpu=%d, want 2500", got.Recommended.CPUMillis)
	}
	if got.MemoryPeakP95Bytes != 4<<30 {
		t.Fatalf("memory p95=%d, want %d", got.MemoryPeakP95Bytes, int64(4<<30))
	}
	if got.Recommended.MemoryBytes != 5<<30 {
		t.Fatalf("recommended memory=%d, want %d", got.Recommended.MemoryBytes, int64(5<<30))
	}
}

func TestRecommendResourcesWaitsForEnoughJobs(t *testing.T) {
	pool := core.RunnerPool{ID: "p1", Resources: core.Resources{CPUMillis: 2500, MemoryBytes: 8 << 30}}
	workers := []core.Worker{{
		PoolID:      pool.ID,
		State:       core.WorkerDeleted,
		StartedAt:   time.Now().Add(-time.Minute),
		CompletedAt: time.Now(),
		Usage:       core.ResourceUsageSummary{PeakCPUMillis: 1000, PeakMemoryBytes: 2 << 30, Samples: 1},
	}}
	got := RecommendResources(pool, workers)
	if got.Ready {
		t.Fatalf("recommendation should still be collecting: %+v", got)
	}
	if got.Recommended.CPUMillis != pool.Resources.CPUMillis || got.Recommended.MemoryBytes != pool.Resources.MemoryBytes {
		t.Fatalf("resource limits changed before enough samples: %+v", got)
	}
}

func TestRecommendResourcesIgnoresOrdinaryFailedJobsButKeepsOOMPressure(t *testing.T) {
	pool := core.RunnerPool{ID: "p1", Resources: core.Resources{CPUMillis: 2500, MemoryBytes: 8 << 30}}
	base := time.Now().UTC().Add(-2 * time.Hour)
	var workers []core.Worker
	for i := 0; i < 5; i++ {
		workers = append(workers, core.Worker{
			ID: fmt.Sprintf("ok-%d", i), PoolID: pool.ID, State: core.WorkerDeleted,
			StartedAt:   base.Add(time.Duration(i) * time.Minute),
			CompletedAt: base.Add(time.Duration(i)*time.Minute + 30*time.Second),
			JobResult:   "succeeded",
			Usage:       core.ResourceUsageSummary{PeakCPUMillis: 1000, PeakMemoryBytes: 2 << 30, Samples: 2},
		})
	}
	workers = append(workers,
		core.Worker{
			ID: "early-failure", PoolID: pool.ID, State: core.WorkerDeleted,
			StartedAt: base.Add(10 * time.Minute), FailedAt: base.Add(10*time.Minute + 5*time.Second),
			JobResult: "failed",
			Usage:     core.ResourceUsageSummary{PeakCPUMillis: 100, PeakMemoryBytes: 128 << 20, Samples: 1},
		},
		core.Worker{
			ID: "oom", PoolID: pool.ID, State: core.WorkerDeleted,
			StartedAt: base.Add(11 * time.Minute), FailedAt: base.Add(11*time.Minute + 20*time.Second),
			JobResult: "failed", ProviderOOMKilled: true,
			Usage: core.ResourceUsageSummary{PeakCPUMillis: 1000, PeakMemoryBytes: 7 << 30, Samples: 2},
		},
	)
	got := RecommendResources(pool, workers)
	if !got.Ready || got.Jobs != 6 {
		t.Fatalf("eligible jobs=%d ready=%v, want 6 and ready", got.Jobs, got.Ready)
	}
	if got.MemoryPeakP95Bytes != 7<<30 {
		t.Fatalf("memory p95=%d, want OOM pressure %d", got.MemoryPeakP95Bytes, int64(7<<30))
	}
}

func TestRecommendResourcesDownsizesOnlyWithHighConfidenceHistory(t *testing.T) {
	pool := core.RunnerPool{ID: "p1", Resources: core.Resources{CPUMillis: 2500, MemoryBytes: 8 << 30}}
	base := time.Now().UTC().Add(-2 * time.Hour)
	makeWorkers := func(n int) []core.Worker {
		workers := make([]core.Worker, 0, n)
		for i := 0; i < n; i++ {
			workers = append(workers, core.Worker{
				ID: fmt.Sprintf("light-%d", i), PoolID: pool.ID, State: core.WorkerDeleted,
				StartedAt:   base.Add(time.Duration(i) * time.Minute),
				CompletedAt: base.Add(time.Duration(i)*time.Minute + 30*time.Second),
				JobResult:   "succeeded",
				Usage:       core.ResourceUsageSummary{PeakCPUMillis: 1000, PeakMemoryBytes: 2 << 30, Samples: 2},
			})
		}
		return workers
	}
	early := RecommendResources(pool, makeWorkers(5))
	if early.Recommended.CPUMillis != pool.Resources.CPUMillis || early.Recommended.MemoryBytes != pool.Resources.MemoryBytes {
		t.Fatalf("downsized too early: %+v", early)
	}
	mature := RecommendResources(pool, makeWorkers(25))
	if mature.Recommended.CPUMillis != 1250 || mature.Recommended.MemoryBytes != 5<<29 {
		t.Fatalf("mature recommendation=%+v, want 1250m / 2.5GiB", mature)
	}
}

func TestRecommendResourcesUsesAggregateDinDBudget(t *testing.T) {
	pool := core.RunnerPool{
		ID:        "publisher",
		Isolation: core.IsolationContainerDinD,
		Resources: core.Resources{CPUMillis: 2500, MemoryBytes: 8 << 30},
	}
	base := time.Now().UTC().Add(-2 * time.Hour)
	var workers []core.Worker
	for i := 0; i < 5; i++ {
		workers = append(workers, core.Worker{
			ID: fmt.Sprintf("dind-%d", i), PoolID: pool.ID, Isolation: core.IsolationContainerDinD,
			AggregateResources: true,
			State:              core.WorkerDeleted, StartedAt: base.Add(time.Duration(i) * time.Minute),
			CompletedAt: base.Add(time.Duration(i)*time.Minute + 30*time.Second),
			JobResult:   "succeeded", Resources: pool.Resources,
			Usage: core.ResourceUsageSummary{
				PeakCPUMillis: 2400, PeakMemoryBytes: 7 << 30,
				AggregateResources: true, Samples: 3,
			},
		})
	}
	got := RecommendResources(pool, workers)
	if !got.Ready || got.Jobs != 5 {
		t.Fatalf("recommendation=%+v", got)
	}
	if got.UsageBasis != "logical-worker-aggregate" {
		t.Fatalf("usage basis=%q", got.UsageBasis)
	}
	if got.CPUPeakP95Millis != 2400 || got.MemoryPeakP95Bytes != 7<<30 {
		t.Fatalf("DinD sizing did not use aggregate worker budget: %+v", got)
	}
	if got.Recommended.CPUMillis != 3000 || got.Recommended.MemoryBytes != 9<<30 {
		t.Fatalf("DinD recommendation=%+v, want 3000m / 9GiB", got.Recommended)
	}
}

func TestRecommendResourcesRejectsLegacyDinDAggregateSamples(t *testing.T) {
	pool := core.RunnerPool{
		ID:        "publisher",
		Isolation: core.IsolationContainerDinD,
		Resources: core.Resources{CPUMillis: 2500, MemoryBytes: 8 << 30},
	}
	base := time.Now().UTC().Add(-2 * time.Hour)
	var workers []core.Worker
	for i := 0; i < 5; i++ {
		workers = append(workers, core.Worker{
			ID: fmt.Sprintf("legacy-%d", i), PoolID: pool.ID, Isolation: core.IsolationContainerDinD,
			State: core.WorkerDeleted, StartedAt: base.Add(time.Duration(i) * time.Minute),
			CompletedAt: base.Add(time.Duration(i)*time.Minute + 30*time.Second),
			JobResult:   "succeeded", Resources: pool.Resources,
			Usage: core.ResourceUsageSummary{PeakCPUMillis: 4800, PeakMemoryBytes: 12 << 30, PeakEnvelopeCPUMillis: 2400, PeakEnvelopeMemoryBytes: 7 << 30, Samples: 2},
		})
	}
	got := RecommendResources(pool, workers)
	if got.Ready || got.Jobs != 0 || got.RejectedJobs != 5 {
		t.Fatalf("legacy DinD aggregate samples were trusted: %+v", got)
	}
}

func TestRecommendResourcesRejectsImpossibleTrustedSample(t *testing.T) {
	pool := core.RunnerPool{
		ID:        "standard",
		Isolation: core.IsolationContainerTrusted,
		Resources: core.Resources{CPUMillis: 2500, MemoryBytes: 4 << 30},
	}
	base := time.Now().UTC().Add(-2 * time.Hour)
	var workers []core.Worker
	for i := 0; i < 5; i++ {
		cpu := int64(1500)
		if i == 4 {
			cpu = 12070
		}
		workers = append(workers, core.Worker{
			ID: fmt.Sprintf("trusted-%d", i), PoolID: pool.ID, Isolation: core.IsolationContainerTrusted,
			State: core.WorkerDeleted, StartedAt: base.Add(time.Duration(i) * time.Minute),
			CompletedAt: base.Add(time.Duration(i)*time.Minute + 30*time.Second),
			JobResult:   "succeeded", Resources: pool.Resources,
			Usage: core.ResourceUsageSummary{
				PeakCPUMillis: cpu, PeakMemoryBytes: 2 << 30,
				PeakEnvelopeCPUMillis: cpu, PeakEnvelopeMemoryBytes: 2 << 30, Samples: 2,
			},
		})
	}
	got := RecommendResources(pool, workers)
	if got.Ready || got.Jobs != 4 || got.RejectedJobs != 1 {
		t.Fatalf("impossible sample was not rejected: %+v", got)
	}
}

func TestRecommendResourcesHonorsLearningReset(t *testing.T) {
	resetAt := time.Now().UTC().Add(-time.Hour)
	pool := core.RunnerPool{
		ID: "reset", Isolation: core.IsolationContainerTrusted,
		Resources:       core.Resources{CPUMillis: 2500, MemoryBytes: 4 << 30},
		LearningResetAt: resetAt,
	}
	var workers []core.Worker
	for i := 0; i < 10; i++ {
		completed := resetAt.Add(time.Duration(i-5) * time.Minute)
		workers = append(workers, core.Worker{
			ID: fmt.Sprintf("reset-%d", i), PoolID: pool.ID, Isolation: core.IsolationContainerTrusted,
			State: core.WorkerDeleted, StartedAt: completed.Add(-30 * time.Second), CompletedAt: completed,
			JobResult: "succeeded", Resources: pool.Resources,
			Usage: core.ResourceUsageSummary{
				PeakCPUMillis: 1000, PeakMemoryBytes: 2 << 30,
				PeakEnvelopeCPUMillis: 1000, PeakEnvelopeMemoryBytes: 2 << 30, Samples: 2,
			},
		})
	}
	workers = append(workers, core.Worker{
		ID: "inflight-before-reset", PoolID: pool.ID, Isolation: core.IsolationContainerTrusted,
		State: core.WorkerDeleted, CreatedAt: resetAt.Add(-10 * time.Minute), StartedAt: resetAt.Add(-5 * time.Minute),
		CompletedAt: resetAt.Add(5 * time.Minute), JobResult: "succeeded", Resources: pool.Resources,
		Usage: core.ResourceUsageSummary{
			PeakCPUMillis: 2400, PeakMemoryBytes: 3 << 30,
			PeakEnvelopeCPUMillis: 2400, PeakEnvelopeMemoryBytes: 3 << 30, Samples: 2,
		},
	})
	got := RecommendResources(pool, workers)
	// Completion exactly at reset time and a worker already in flight at reset
	// are excluded, leaving four workers that actually started after reset.
	if got.Jobs != 4 || got.Ready {
		t.Fatalf("reset cutoff not honored: %+v", got)
	}
	if got.ResetAt == nil || !got.ResetAt.Equal(resetAt) {
		t.Fatalf("resetAt=%v, want %v", got.ResetAt, resetAt)
	}
}

func TestRecommendResourcesTreatsOOMAsMemoryLimitPressure(t *testing.T) {
	pool := core.RunnerPool{
		ID: "oom-pressure", Isolation: core.IsolationContainerTrusted,
		Resources: core.Resources{CPUMillis: 2500, MemoryBytes: 4 << 30},
	}
	base := time.Now().UTC().Add(-2 * time.Hour)
	var workers []core.Worker
	for i := 0; i < 5; i++ {
		workers = append(workers, core.Worker{
			ID: fmt.Sprintf("oom-pressure-%d", i), PoolID: pool.ID, Isolation: core.IsolationContainerTrusted,
			State: core.WorkerDeleted, StartedAt: base.Add(time.Duration(i) * time.Minute),
			FailedAt:  base.Add(time.Duration(i)*time.Minute + 30*time.Second),
			JobResult: "failed", ProviderOOMKilled: true, Resources: pool.Resources,
			Usage: core.ResourceUsageSummary{
				PeakCPUMillis: 1000, PeakMemoryBytes: 2 << 30,
				PeakEnvelopeCPUMillis: 1000, PeakEnvelopeMemoryBytes: 2 << 30, Samples: 2,
			},
		})
	}
	got := RecommendResources(pool, workers)
	if !got.Ready || got.MemoryPeakP95Bytes != 4<<30 {
		t.Fatalf("OOM did not promote memory pressure to configured limit: %+v", got)
	}
	if got.Recommended.MemoryBytes != 5<<30 {
		t.Fatalf("OOM recommendation memory=%d, want %d", got.Recommended.MemoryBytes, int64(5<<30))
	}
}

func TestRecommendResourcesDoesNotDownsizeSparseHistory(t *testing.T) {
	pool := core.RunnerPool{ID: "sparse", Resources: core.Resources{CPUMillis: 2500, MemoryBytes: 8 << 30}}
	base := time.Now().UTC().Add(-2 * time.Hour)
	var workers []core.Worker
	for i := 0; i < 30; i++ {
		workers = append(workers, core.Worker{
			ID: fmt.Sprintf("sparse-%d", i), PoolID: pool.ID, State: core.WorkerDeleted,
			StartedAt:   base.Add(time.Duration(i) * time.Minute),
			CompletedAt: base.Add(time.Duration(i)*time.Minute + 10*time.Second),
			JobResult:   "succeeded", Resources: pool.Resources,
			Usage: core.ResourceUsageSummary{PeakCPUMillis: 500, PeakMemoryBytes: 1 << 30, Samples: 1},
		})
	}
	got := RecommendResources(pool, workers)
	if got.Ready || got.Jobs != 30 || got.WellSampledJobs != 0 {
		t.Fatalf("sparse history should remain in learning: %+v", got)
	}
	if !strings.Contains(got.Reason, "30 valid jobs and 0 with at least 2 usage samples") {
		t.Fatalf("sparse evidence was not explained: %s", got.Reason)
	}
	if got.Recommended.CPUMillis != pool.Resources.CPUMillis || got.Recommended.MemoryBytes != pool.Resources.MemoryBytes {
		t.Fatalf("sparse history downsized pool: %+v", got)
	}
}

func TestRecommendResourcesRareOOMCannotBeHiddenByP95(t *testing.T) {
	pool := core.RunnerPool{
		ID: "rare-oom", Isolation: core.IsolationContainerTrusted,
		Resources: core.Resources{CPUMillis: 2500, MemoryBytes: 4 << 30},
	}
	base := time.Now().UTC().Add(-2 * time.Hour)
	var workers []core.Worker
	for i := 0; i < 50; i++ {
		oom := i == 49
		wk := core.Worker{
			ID: fmt.Sprintf("rare-oom-%d", i), PoolID: pool.ID, Isolation: core.IsolationContainerTrusted,
			State: core.WorkerDeleted, StartedAt: base.Add(time.Duration(i) * time.Minute),
			CompletedAt: base.Add(time.Duration(i)*time.Minute + 30*time.Second),
			JobResult:   "succeeded", Resources: pool.Resources,
			Usage: core.ResourceUsageSummary{
				PeakCPUMillis: 1000, PeakMemoryBytes: 1 << 30,
				PeakEnvelopeCPUMillis: 1000, PeakEnvelopeMemoryBytes: 1 << 30, Samples: 2,
			},
		}
		if oom {
			wk.CompletedAt = time.Time{}
			wk.FailedAt = base.Add(time.Duration(i)*time.Minute + 30*time.Second)
			wk.JobResult = "failed"
			wk.ProviderOOMKilled = true
		}
		workers = append(workers, wk)
	}
	got := RecommendResources(pool, workers)
	if !got.Ready || got.MemoryPeakP95Bytes != 1<<30 {
		t.Fatalf("unexpected p95 metadata: %+v", got)
	}
	if got.Recommended.MemoryBytes != 5<<30 {
		t.Fatalf("rare OOM was hidden by p95: recommendation=%+v", got)
	}
}

func TestRecommendResourcesRareMemoryHeavyJobCannotBeHiddenByP95(t *testing.T) {
	pool := core.RunnerPool{
		ID: "rare-memory", Isolation: core.IsolationContainerTrusted,
		Resources: core.Resources{CPUMillis: 2500, MemoryBytes: 4 << 30},
	}
	base := time.Now().UTC().Add(-2 * time.Hour)
	var workers []core.Worker
	for i := 0; i < 50; i++ {
		memory := int64(1 << 30)
		if i == 49 {
			memory = 7 << 29 // 3.5 GiB
		}
		workers = append(workers, core.Worker{
			ID: fmt.Sprintf("rare-memory-%d", i), PoolID: pool.ID, Isolation: core.IsolationContainerTrusted,
			State: core.WorkerDeleted, StartedAt: base.Add(time.Duration(i) * time.Minute),
			CompletedAt: base.Add(time.Duration(i)*time.Minute + 30*time.Second),
			JobResult:   "succeeded", Resources: pool.Resources,
			Usage: core.ResourceUsageSummary{
				PeakCPUMillis: 1000, PeakMemoryBytes: memory,
				PeakEnvelopeCPUMillis: 1000, PeakEnvelopeMemoryBytes: memory, Samples: 2,
			},
		})
	}
	got := RecommendResources(pool, workers)
	if !got.Ready || got.MemoryPeakP95Bytes != 1<<30 || got.MemoryPeakMaxBytes != 7<<29 {
		t.Fatalf("unexpected memory sizing metadata: %+v", got)
	}
	if got.Recommended.MemoryBytes != 9<<29 { // 4.5 GiB after 25% headroom and 0.5 GiB rounding
		t.Fatalf("rare memory-heavy job was hidden by p95: recommendation=%+v", got)
	}
}

func TestRecommendResourcesRareCPUPeakCannotBeHiddenByP95(t *testing.T) {
	pool := core.RunnerPool{
		ID: "rare-cpu", Isolation: core.IsolationContainerTrusted,
		Resources: core.Resources{CPUMillis: 12250, MemoryBytes: 8 << 30},
	}
	base := time.Now().UTC().Add(-time.Hour)
	workers := make([]core.Worker, 0, 50)
	for i := 0; i < 50; i++ {
		cpu := int64(2253)
		if i == 49 {
			cpu = 10823
		}
		at := base.Add(time.Duration(i) * time.Minute)
		workers = append(workers, core.Worker{
			ID: fmt.Sprintf("rare-cpu-%d", i), PoolID: pool.ID, Isolation: pool.Isolation,
			State: core.WorkerDeleted, StartedAt: at.Add(-time.Minute), CompletedAt: at,
			JobResult: "succeeded", Resources: pool.Resources,
			Usage: core.ResourceUsageSummary{
				PeakCPUMillis: cpu, PeakMemoryBytes: 2 << 30,
				PeakEnvelopeCPUMillis: cpu, PeakEnvelopeMemoryBytes: 2 << 30,
				Samples: 2, UpdatedAt: at,
			},
		})
	}
	got := RecommendResources(pool, workers)
	if !got.Ready || got.Jobs != 50 || got.CPUPeakP95Millis != 2253 || got.CPUPeakMaxMillis != 10823 {
		t.Fatalf("unexpected CPU peak summary: %+v", got)
	}
	// The rare peak bounds the downsize (never below the observed max), but
	// must not freeze the reservation at its previous inflated size.
	if got.Recommended.CPUMillis != 11000 {
		t.Fatalf("rare recent CPU peak was hidden by p95 downsize: %+v", got)
	}
	if !strings.Contains(got.Reason, "CPU downsize limited to 11000m because recent max peak 10823m exceeds p95-based target 3000m") {
		t.Fatalf("CPU tail guard reason missing: %s", got.Reason)
	}
}

func TestRecommendResourcesDropsCPUOutlierOutsideRecentHistory(t *testing.T) {
	pool := core.RunnerPool{
		ID: "cpu-history", Isolation: core.IsolationContainerTrusted,
		Resources: core.Resources{CPUMillis: 12250, MemoryBytes: 8 << 30},
	}
	base := time.Now().UTC().Add(-2 * time.Hour)
	workers := make([]core.Worker, 0, 51)
	for i := 0; i < 51; i++ {
		cpu := int64(2253)
		if i == 0 {
			cpu = 10823
		}
		at := base.Add(time.Duration(i) * time.Minute)
		workers = append(workers, core.Worker{
			ID: fmt.Sprintf("cpu-history-%d", i), PoolID: pool.ID, Isolation: pool.Isolation,
			State: core.WorkerDeleted, StartedAt: at.Add(-time.Minute), CompletedAt: at,
			JobResult: "succeeded", Resources: pool.Resources,
			Usage: core.ResourceUsageSummary{
				PeakCPUMillis: cpu, PeakMemoryBytes: 2 << 30,
				PeakEnvelopeCPUMillis: cpu, PeakEnvelopeMemoryBytes: 2 << 30,
				Samples: 2, UpdatedAt: at,
			},
		})
	}
	got := RecommendResources(pool, workers)
	if !got.Ready || got.Jobs != 50 || got.CPUPeakMaxMillis != 2253 {
		t.Fatalf("older CPU outlier remained in recent history: %+v", got)
	}
	if got.Recommended.CPUMillis >= pool.Resources.CPUMillis {
		t.Fatalf("outlier outside the recent history blocked a downsize: %+v", got)
	}
}

func TestRecommendResourcesReportsStaleSamplesAndWaitsForWellSampledHistory(t *testing.T) {
	pool := core.RunnerPool{
		ID: "stale-history", Isolation: core.IsolationContainerTrusted,
		Resources: core.Resources{CPUMillis: 12250, MemoryBytes: 8 << 30},
	}
	now := time.Now().UTC()
	workers := make([]core.Worker, 0, 35)
	for i := 0; i < 30; i++ {
		at := now.Add(-120 * 24 * time.Hour).Add(time.Duration(i) * time.Minute)
		workers = append(workers, core.Worker{
			ID: fmt.Sprintf("stale-%d", i), PoolID: pool.ID, Isolation: pool.Isolation,
			State: core.WorkerDeleted, StartedAt: at.Add(-time.Minute), CompletedAt: at,
			JobResult: "succeeded", Resources: pool.Resources,
			Usage: core.ResourceUsageSummary{
				PeakCPUMillis: 10823, PeakMemoryBytes: 2 << 30,
				PeakEnvelopeCPUMillis: 10823, PeakEnvelopeMemoryBytes: 2 << 30,
				Samples: 2, UpdatedAt: at,
			},
		})
	}
	for i := 0; i < 5; i++ {
		at := now.Add(-time.Duration(5-i) * time.Minute)
		workers = append(workers, core.Worker{
			ID: fmt.Sprintf("short-%d", i), PoolID: pool.ID, Isolation: pool.Isolation,
			State: core.WorkerDeleted, StartedAt: at.Add(-time.Minute), CompletedAt: at,
			JobResult: "succeeded", Resources: pool.Resources,
			Usage: core.ResourceUsageSummary{
				PeakCPUMillis: 2253, PeakMemoryBytes: 2 << 30,
				PeakEnvelopeCPUMillis: 2253, PeakEnvelopeMemoryBytes: 2 << 30,
				Samples: 1, UpdatedAt: at,
			},
		})
	}
	got := RecommendResources(pool, workers)
	if got.Ready || got.Jobs != 5 || got.StaleJobs != 30 || got.WellSampledJobs != 0 {
		t.Fatalf("stale or short history treated as ready: %+v", got)
	}
	if got.Recommended.CPUMillis != pool.Resources.CPUMillis || got.Recommended.MemoryBytes != pool.Resources.MemoryBytes {
		t.Fatalf("stale or short history changed the reservation: %+v", got)
	}
	if !strings.Contains(got.Reason, "30 stale telemetry samples ignored (older than 90 days)") {
		t.Fatalf("stale evidence disclosure missing: %s", got.Reason)
	}
}

func TestRecommendResourcesSparseJobFloodDoesNotBlockDownsize(t *testing.T) {
	pool := core.RunnerPool{
		ID: "sparse-flood", Isolation: core.IsolationContainerTrusted,
		Resources: core.Resources{CPUMillis: 13000, MemoryBytes: 5 << 30},
	}
	base := time.Now().UTC().Add(-48 * time.Hour)
	var workers []core.Worker
	add := func(id string, at time.Time, cpu, memory int64, samples uint64) {
		workers = append(workers, core.Worker{
			ID: id, PoolID: pool.ID, Isolation: pool.Isolation,
			State: core.WorkerDeleted, StartedAt: at.Add(-time.Minute), CompletedAt: at,
			JobResult: "succeeded", Resources: pool.Resources,
			Usage: core.ResourceUsageSummary{
				PeakCPUMillis: cpu, PeakMemoryBytes: memory,
				PeakEnvelopeCPUMillis: cpu, PeakEnvelopeMemoryBytes: memory,
				Samples: samples, UpdatedAt: at,
			},
		})
	}
	// 30 real builds followed by 60 tiny single-sample cron jobs. Previously
	// the 50 most recent jobs were all sparse, so downsizing never happened.
	for i := 0; i < 30; i++ {
		add(fmt.Sprintf("build-%d", i), base.Add(time.Duration(i)*time.Minute), 3600, 3<<30, 6)
	}
	for i := 0; i < 60; i++ {
		add(fmt.Sprintf("prune-%d", i), base.Add(time.Hour+time.Duration(i)*time.Minute), 300, 64<<20, 1)
	}
	got := RecommendResources(pool, workers)
	if !got.Ready || got.WellSampledJobs != 30 || got.Confidence != "high" {
		t.Fatalf("well-sampled builds were evicted by sparse jobs: %+v", got)
	}
	if got.CPUPeakP95Millis != 3600 {
		t.Fatalf("sparse jobs diluted CPU p95: %+v", got)
	}
	if got.Recommended.CPUMillis != 4500 { // 3600 * 1.25
		t.Fatalf("inflated CPU reservation was not downsized: %+v", got)
	}
	if got.Recommended.MemoryBytes != 4<<30 { // 3 GiB * 1.25 rounded to 0.5 GiB
		t.Fatalf("memory recommendation=%d: %+v", got.Recommended.MemoryBytes, got)
	}
}

func TestApplyCPUCeilingCapsCompressibleCPUGrowthOnly(t *testing.T) {
	rec := ResourceRecommendation{Ready: true, Current: core.Resources{CPUMillis: 4000}, Recommended: core.Resources{CPUMillis: 16250, MemoryBytes: 6 << 30}}
	ApplyCPUCeiling(&rec, 8100, true)
	if rec.Recommended.CPUMillis != 8000 || rec.Recommended.MemoryBytes != 6<<30 {
		t.Fatalf("ceiling not applied to CPU only: %+v", rec)
	}
	if !strings.Contains(rec.Reason, "CPU growth capped at 8000m") {
		t.Fatalf("ceiling reason missing: %s", rec.Reason)
	}
	// The ceiling never forces a decrease below the current request; that
	// stays with the evidence-based downsize gate (no host-flap oscillation).
	held := ResourceRecommendation{Ready: true, Current: core.Resources{CPUMillis: 4000}, Recommended: core.Resources{CPUMillis: 5000}}
	ApplyCPUCeiling(&held, 2000, true)
	if held.Recommended.CPUMillis != 4000 {
		t.Fatalf("ceiling pushed CPU below current: %+v", held)
	}
	unchanged := ResourceRecommendation{Ready: true, Current: core.Resources{CPUMillis: 1000}, Recommended: core.Resources{CPUMillis: 2000}}
	ApplyCPUCeiling(&unchanged, 8000, true)
	ApplyCPUCeiling(&unchanged, 0, false)
	if unchanged.Recommended.CPUMillis != 2000 || unchanged.Reason != "" {
		t.Fatalf("ceiling changed a fitting recommendation: %+v", unchanged)
	}
	collecting := ResourceRecommendation{Current: core.Resources{CPUMillis: 1000}, Recommended: core.Resources{CPUMillis: 16000}}
	ApplyCPUCeiling(&collecting, 4000, true)
	if collecting.Recommended.CPUMillis != 16000 {
		t.Fatalf("ceiling applied to a recommendation that is not ready: %+v", collecting)
	}
	infeasible := ResourceRecommendation{Ready: true, Current: core.Resources{CPUMillis: 250}, Recommended: core.Resources{CPUMillis: 1000}}
	ApplyCPUCeiling(&infeasible, 0, true)
	if infeasible.Recommended.CPUMillis != minimumCPUMillis || !strings.Contains(infeasible.Reason, "cannot fit any compatible host") {
		t.Fatalf("known-infeasible ceiling not reported: %+v", infeasible)
	}
}

func TestPercentile95CountsZeroAtNearestRankBoundary(t *testing.T) {
	// The 19th rank is the maximum of 19 observations. Adding a measured
	// zero makes that same rank the second-highest of 20 observations.
	values := []int64{19, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16, 17, 18}
	if got := percentile95(values); got != 19 {
		t.Errorf("p95 of 19 observations = %d, want 19", got)
	}
	if got := percentile95(append(values, 0)); got != 18 {
		t.Errorf("p95 with measured zero = %d, want 18", got)
	}
}

func TestLifecycleIgnoresNegativeDurationsIndependently(t *testing.T) {
	var m Metrics
	m.Lifecycle(true, 3*time.Second, -time.Second)
	m.Lifecycle(false, -time.Second, 2*time.Second)

	got := m.Snapshot()
	if got.ProvisionTotal != 3*time.Second || got.CleanupTotal != 2*time.Second {
		t.Errorf("provision=%v cleanup=%v, want 3s and 2s", got.ProvisionTotal, got.CleanupTotal)
	}
	if got.LifecycleSuccess != 1 || got.LifecycleFailure != 1 {
		t.Errorf("success=%d failure=%d, want one each", got.LifecycleSuccess, got.LifecycleFailure)
	}
}

func TestHoldCPUDecreaseKeepsOnlyCPU(t *testing.T) {
	for _, tt := range []struct {
		name        string
		ready       bool
		recommended int64
		want        int64
	}{{"decrease", true, 3000, 5000}, {"increase", true, 6000, 6000}, {"collecting", false, 3000, 3000}} {
		rec := ResourceRecommendation{Ready: tt.ready, Current: core.Resources{CPUMillis: 5000, MemoryBytes: 8 << 30}, Recommended: core.Resources{CPUMillis: tt.recommended, MemoryBytes: 4 << 30}}
		HoldCPUDecrease(&rec)
		if rec.Recommended.CPUMillis != tt.want || rec.Recommended.MemoryBytes != 4<<30 || (rec.Reason != "") != (tt.name == "decrease") {
			t.Errorf("%s: %+v", tt.name, rec)
		}
	}
	HoldCPUDecrease(nil)
}
