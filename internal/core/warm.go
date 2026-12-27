package core

import "strings"

const (
	MaxWarmRunners         = 2
	DefaultWarmIdleSeconds = 1800
	MinWarmIdleSeconds     = 60
	MaxWarmIdleSeconds     = 86400
)

// ServedRepositories returns the owner/name of each repository the pool is for.
func (p RunnerPool) ServedRepositories() []string {
	if p.Scope.Kind == ScopeRepository {
		return []string{p.Scope.Owner + "/" + p.Scope.Repository}
	}
	return p.AllowedRepositories
}

// Bound existing configurations written before the tighter validation, too.
func (p RunnerPool) WarmLimit() int {
	return max(0, min(p.MinIdle, p.MaxConcurrency, MaxWarmRunners))
}

// WarmCeiling is the most idle runners the pool can ever keep. AdaptiveWarmMax
// opts the pool in to the adaptive policy and is its hard maximum. At zero the
// reserve is the fixed MinIdle.
func (p RunnerPool) WarmCeiling() int {
	if p.AdaptiveWarmMax > 0 {
		return max(0, min(p.AdaptiveWarmMax, p.MaxConcurrency, MaxWarmRunners))
	}
	return p.WarmLimit()
}

func (p RunnerPool) IdleLifetimeSeconds() int {
	if p.MaxIdleAgeSeconds == 0 {
		if p.WarmCeiling() > 0 {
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
	case "failure", "failed":
	default:
		if !w.JobSucceeded() {
			return false
		}
	}
	// RunnerHub's own failures have no job, or leave the worker failed.
	return w.JobID != "" && w.State != WorkerFailed
}

// JobSucceeded reports whether the worker's job is taken to have succeeded. The
// result may be missing: RunnerHub then stores "completed" or, in older records,
// nothing.
func (w Worker) JobSucceeded() bool {
	switch strings.ToLower(strings.TrimSpace(w.JobResult)) {
	case "success", "succeeded", "completed":
		return true
	case "":
		return w.FailedAt.IsZero() && !w.CompletedAt.IsZero()
	}
	return false
}

// CountsAsFailed reports whether the worker has a failure that counts in health and
// metrics. One recorded after a successful job is a clean-up failure and does not
// count. If the job's result is missing, only the order tells a crash, which GitHub
// reports as completed later, from a failure to clean up.
func (w Worker) CountsAsFailed() bool {
	if w.FailedAt.IsZero() {
		return false
	}
	return !w.JobSucceeded() || !ExplicitSuccess(w.JobResult) && !w.FailedAt.After(w.CompletedAt)
}

// ExplicitSuccess reports whether a job result is GitHub's own statement that
// the job passed: "success" from its REST API or "succeeded" from the runner
// listener. Evidence about CI jobs needs this, not JobSucceeded, which also
// accepts a missing result.
func ExplicitSuccess(result string) bool {
	switch strings.ToLower(strings.TrimSpace(result)) {
	case "success", "succeeded":
		return true
	}
	return false
}
