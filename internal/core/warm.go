package core

import "strings"

const (
	MaxWarmRunners         = 2
	DefaultWarmIdleSeconds = 1800
	MinWarmIdleSeconds     = 60
	MaxWarmIdleSeconds     = 86400
)

// Bound existing configurations written before the tighter validation, too.
func (p RunnerPool) WarmLimit() int {
	return max(0, min(p.MinIdle, p.MaxConcurrency, MaxWarmRunners))
}

func (p RunnerPool) IdleLifetimeSeconds() int {
	if p.MaxIdleAgeSeconds == 0 {
		if p.WarmLimit() > 0 {
			return DefaultWarmIdleSeconds
		}
		return 0
	}
	return max(MinWarmIdleSeconds, min(p.MaxIdleAgeSeconds, MaxWarmIdleSeconds))
}

// A registration timestamp alone may be backfilled from a job callback.
func (w Worker) ReadyIdle() bool {
	return w.State == WorkerReady && w.GitHubRunnerID > 0 && !w.GitHubDeregistered && !w.GitHubRunnerOffline &&
		w.RegistrationObserved && !w.RegisteredAt.IsZero() && !w.HasJobEvidence()
}

func (w Worker) HasJobEvidence() bool {
	return !w.StartedAt.IsZero() || !w.QueuedAt.IsZero() || !w.AcquiredAt.IsZero() ||
		!w.CompletedAt.IsZero() || !w.GitHubStartedAt.IsZero() || w.JobResult != "" ||
		w.JobID != "" || w.GitHubJobID != "" || w.JobName != "" || w.WorkflowRunID != 0
}

// JobStarted reports whether a job is known to have run on the worker. GitHub
// can report the result without the start.
func (w Worker) JobStarted() bool {
	if !w.StartedAt.IsZero() {
		return true
	}
	switch strings.ToLower(w.JobResult) {
	case "success", "succeeded", "failure", "failed":
		// RunnerHub's own failures have no job, or leave the worker failed.
		return w.JobID != "" && w.State != WorkerFailed
	}
	return false
}
