package api

import (
	"time"

	"github.com/eutelic/runnerhub/internal/core"
)

const poolQueueWindow = 7 * 24 * time.Hour

// poolQueueEvidence is a bounded seven-day time window over persisted worker
// starts, not an estimate of current GitHub queue depth. Missing and invalid
// queue timestamps never become artificial zero-second samples.
type poolQueueEvidence struct {
	WindowStart     time.Time `json:"windowStart"`
	WindowEnd       time.Time `json:"windowEnd"`
	StartedJobs     int       `json:"startedJobs"`
	Samples         int       `json:"samples"`
	CoveragePercent float64   `json:"coveragePercent"`
	P50Seconds      *float64  `json:"p50Seconds"`
	P95Seconds      *float64  `json:"p95Seconds"`
}

// queueStart prefers GitHub's clock for both endpoints when backfill
// verified the job. A late lifecycle replay may have changed a boundary.
func queueStart(w core.Worker) time.Time {
	if hasVerifiedQueueStart(w) {
		return w.GitHubStartedAt
	}
	return w.StartedAt
}

func hasVerifiedQueueStart(w core.Worker) bool {
	return !w.QueuedAt.IsZero() && !w.GitHubStartedAt.IsZero() &&
		!w.GitHubStartedAt.Before(w.QueuedAt) && !w.GitHubStartedAt.After(w.StartedAt)
}

// hasEstimatedQueueStart reports whether queueStart is only an estimate. It is
// the earliest possible start, so a queue time from it would be too short.
// Queue figures count such a job as started but do not use it as a sample.
func hasEstimatedQueueStart(w core.Worker) bool {
	return w.StartedAtEstimated && !hasVerifiedQueueStart(w)
}

func summarizeRecentPoolQueue(poolID string, workers []core.Worker, now time.Time) poolQueueEvidence {
	now = now.UTC()
	start := now.Add(-poolQueueWindow)
	result := poolQueueEvidence{WindowStart: start, WindowEnd: now}
	samples := make([]float64, 0)
	for _, worker := range workers {
		started := queueStart(worker)
		if worker.PoolID != poolID || started.IsZero() ||
			started.Before(start) || started.After(now) {
			continue
		}
		result.StartedJobs++
		if worker.QueuedAt.IsZero() || worker.QueuedAt.After(started) || hasEstimatedQueueStart(worker) {
			continue
		}
		// A measured zero delay is legitimate. Timestamp absence and negative
		// time skew are excluded, not silently rounded down.
		samples = append(samples, started.Sub(worker.QueuedAt).Seconds())
	}
	summary := summarizeQueueSamples(samples)
	result.Samples = summary.Samples
	result.CoveragePercent = percentOf(result.Samples, result.StartedJobs)
	result.P50Seconds = summary.P50Seconds
	result.P95Seconds = summary.P95Seconds
	return result
}
