package cireconcile

import (
	"context"
	"errors"
	"fmt"

	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/store"
)

// updateWorkerMetadata reapplies a metadata-only change to the current worker
// after concurrent updates, including provider cleanup.
func (r *Reconciler) updateWorkerMetadata(ctx context.Context, observed core.Worker, edit func(*core.Worker) bool) (core.Worker, bool, error) {
	const attempts = 3
	for range attempts {
		current, err := r.Store.GetWorker(ctx, observed.ID)
		if errors.Is(err, store.ErrNotFound) {
			return core.Worker{}, false, nil
		}
		if err != nil {
			return core.Worker{}, false, err
		}
		if !sameWorkerJob(current, observed) {
			return core.Worker{}, false, nil
		}
		next := current
		if !edit(&next) {
			return current, true, nil
		}
		saved, err := r.Store.UpdateWorkerIfUnchanged(ctx, current, next)
		if err != nil {
			return core.Worker{}, false, err
		}
		if saved {
			return next, true, nil
		}
	}
	return core.Worker{}, false, fmt.Errorf("worker %s changed concurrently during %d CI metadata update attempts", observed.ID, attempts)
}

func sameWorkerJob(current, observed core.Worker) bool {
	return current.Repository == observed.Repository &&
		current.WorkflowRunID == observed.WorkflowRunID &&
		current.WorkflowRunAttempt == observed.WorkflowRunAttempt &&
		current.JobID == observed.JobID && current.GitHubJobID == observed.GitHubJobID &&
		current.JobName == observed.JobName &&
		current.RunnerName == observed.RunnerName
}
