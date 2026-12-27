package fleet

import (
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/core"
)

func TestPoolRuntimeHealthStartsUnknown(t *testing.T) {
	now := time.Now().UTC()
	h := PoolRuntimeHealth("p", nil, now)
	if h.State != "unknown" {
		t.Fatalf("state=%q, want unknown", h.State)
	}
}

func TestPoolRuntimeHealthUsesSuccessfulRuntimeEvidence(t *testing.T) {
	now := time.Now().UTC()
	workers := []core.Worker{{
		PoolID:       "p",
		State:        core.WorkerDeleted,
		RegisteredAt: now.Add(-4 * time.Minute),
		StartedAt:    now.Add(-3 * time.Minute),
		CompletedAt:  now.Add(-2 * time.Minute),
	}}
	h := PoolRuntimeHealth("p", workers, now)
	if h.State != "healthy" || h.LastJobCompletedAt.IsZero() {
		t.Fatalf("health=%+v", h)
	}
}

func TestPoolRuntimeHealthMarksNewerFailureDegraded(t *testing.T) {
	now := time.Now().UTC()
	workers := []core.Worker{
		{PoolID: "p", State: core.WorkerDeleted, CompletedAt: now.Add(-10 * time.Minute)},
		{PoolID: "p", State: core.WorkerDeleted, FailedAt: now.Add(-time.Minute), FailureReason: "container exited"},
	}
	h := PoolRuntimeHealth("p", workers, now)
	if h.State != "degraded" || h.LastFailureReason != "container exited" || h.RecentFailures != 1 {
		t.Fatalf("health=%+v", h)
	}
}

func TestPoolRuntimeHealthIgnoresCleanupFailureAfterSuccessfulJob(t *testing.T) {
	now := time.Now().UTC()
	workers := []core.Worker{{
		PoolID:        "p",
		State:         core.WorkerDeleted,
		RegisteredAt:  now.Add(-3 * time.Minute),
		StartedAt:     now.Add(-2 * time.Minute),
		CompletedAt:   now.Add(-time.Minute),
		JobResult:     "succeeded",
		FailedAt:      now.Add(-30 * time.Second),
		FailureReason: "provider exited before worker reached a runnable state",
	}}
	h := PoolRuntimeHealth("p", workers, now)
	if h.State != "healthy" || h.RecentFailures != 0 || !h.LastFailureAt.IsZero() {
		t.Fatalf("successful job cleanup noise degraded runtime health: %+v", h)
	}
}

func TestPoolRuntimeHealthBusyIsActive(t *testing.T) {
	now := time.Now().UTC()
	workers := []core.Worker{{
		PoolID: "p", State: core.WorkerBusy,
		RegisteredAt: now.Add(-time.Minute),
		StartedAt:    now.Add(-30 * time.Second),
	}}
	h := PoolRuntimeHealth("p", workers, now)
	if h.State != "active" || h.BusyWorkers != 1 || h.ActiveWorkers != 1 {
		t.Fatalf("health=%+v", h)
	}
}

func TestPoolRuntimeHealthIgnoresOldFailuresInRecentCount(t *testing.T) {
	now := time.Now().UTC()
	workers := []core.Worker{{
		PoolID: "p", State: core.WorkerDeleted,
		FailedAt:      now.Add(-48 * time.Hour),
		FailureReason: "old failure",
	}}
	h := PoolRuntimeHealth("p", workers, now)
	if h.RecentFailures != 0 || h.State != "degraded" {
		t.Fatalf("health=%+v", h)
	}
}

// RunnerHub stores "completed" if GitHub's message names no result.
func TestPoolRuntimeHealthCountsACrashWithoutAJobResult(t *testing.T) {
	now := time.Now().UTC()
	worker := core.Worker{
		PoolID: "p", State: core.WorkerDeleted, StartedAt: now.Add(-2 * time.Minute),
		FailedAt: now.Add(-time.Minute), FailureReason: "container exited (exit code 137)",
		CompletedAt: now.Add(-30 * time.Second), JobResult: "completed",
	}
	if h := PoolRuntimeHealth("p", []core.Worker{worker}, now); h.RecentFailures != 1 || h.LastFailureReason != worker.FailureReason {
		t.Fatalf("health=%+v", h)
	}
	worker.FailedAt = worker.CompletedAt.Add(time.Second) // Clean-up failed.
	if h := PoolRuntimeHealth("p", []core.Worker{worker}, now); h.RecentFailures != 0 {
		t.Fatalf("health after a failed clean-up=%+v", h)
	}
	worker.FailedAt, worker.FailureReason = time.Time{}, ""
	if h := PoolRuntimeHealth("p", []core.Worker{worker}, now); h.RecentFailures != 0 || h.State != "healthy" {
		t.Fatalf("health without a crash=%+v", h)
	}
}
