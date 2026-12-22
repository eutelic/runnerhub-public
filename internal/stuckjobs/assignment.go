package stuckjobs

import (
	"strconv"
	"strings"
	"time"

	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/scheduler"
)

// Assignment explains why a queued job is or is not already being handled.
type Assignment struct {
	Assigned bool
	Reason   string
}

// CheckAssignment decides whether RunnerHub is already handling a queued job
// in the given pool, so the watchdog never treats a capacity wait as stuck.
// spareCapacity reports whether the pool could admit another worker now.
//
// Before a worker is bound to a job, any recently created unbound worker in the
// pool may still take it. An older idle runner does not count, and also means
// the job is not waiting for capacity: a runner GitHub never dispatches to is
// one of the failures the watchdog exists to catch.
func CheckAssignment(job Job, repo string, pool core.RunnerPool, workers []core.Worker, spareCapacity bool, now time.Time, threshold time.Duration) Assignment {
	idle := false
	for _, w := range workers {
		if w.PoolID != pool.ID || !scheduler.CountsTowardPoolConcurrency(w.State) {
			continue
		}
		if w.HasJobEvidence() {
			if boundTo(w, job, repo) {
				return Assignment{true, "worker " + w.ID + " is bound to this job"}
			}
			continue
		}
		if now.Sub(w.CreatedAt) < threshold {
			return Assignment{true, "worker " + w.ID + " is starting and may take this job"}
		}
		idle = idle || w.ReadyIdle()
	}
	if idle {
		return Assignment{false, "an idle runner has not been given this job"}
	}
	if !spareCapacity {
		return Assignment{true, "pool has no spare capacity"}
	}
	return Assignment{false, "no worker is assigned or starting"}
}

// boundTo matches on GitHub's job ID when the worker has one. Until then the
// worker only has the broker's ID, so it falls back to run, attempt and name.
// Identically named jobs in a run all match, which errs towards not flagging.
func boundTo(w core.Worker, job Job, repo string) bool {
	if id := w.RESTJobID(); id != "" {
		return id == strconv.FormatInt(job.JobID, 10)
	}
	return w.WorkflowRunID == job.RunID &&
		(w.WorkflowRunAttempt == 0 || w.WorkflowRunAttempt == job.Attempt) &&
		strings.EqualFold(w.Repository, repo) && strings.EqualFold(w.JobName, job.Name)
}
