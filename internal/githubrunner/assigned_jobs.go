package githubrunner

import (
	"context"
	"errors"

	"github.com/eutelic/runnerhub/internal/core"
)

type AllWorkflowJobsBackend interface {
	ListAllWorkflowJobs(context.Context, core.GitHubScope, int64) ([]WorkflowJob, error)
}

func CanListAllJobs(backend Backend) bool {
	_, ok := backend.(AllWorkflowJobsBackend)
	return ok
}

// AssignedWorkflowJobs reads the exact workflow attempt when the worker
// captured one. Falling back to "latest" for older attempts could falsely
// associate a reused runner name with a rerun.
func AssignedWorkflowJobs(ctx context.Context, backend Backend, w core.Worker) ([]WorkflowJob, error) {
	if w.WorkflowRunID <= 0 || w.Scope.Kind != core.ScopeRepository {
		return nil, errors.New("repository workflow run identity required")
	}
	if w.WorkflowRunAttempt > 0 {
		ci, ok := backend.(CIMetadataBackend)
		if !ok {
			return nil, errors.New("attempt-specific GitHub job verification is unavailable")
		}
		return ci.ListWorkflowJobsAttempt(ctx, w.Scope, w.WorkflowRunID, w.WorkflowRunAttempt)
	}
	// A broker UUID cannot identify a REST job on the latest attempt.
	// Check every attempt before accepting a unique runner assignment.
	if core.IsBrokerJobID(w.JobID) {
		history, ok := backend.(AllWorkflowJobsBackend)
		if !ok {
			return nil, errors.New("all-attempt GitHub job verification is unavailable")
		}
		return history.ListAllWorkflowJobs(ctx, w.Scope, w.WorkflowRunID)
	}
	b, ok := backend.(WorkflowJobsBackend)
	if !ok {
		return nil, errors.New("GitHub job verification is unavailable")
	}
	return b.ListWorkflowJobs(ctx, w.Scope, w.WorkflowRunID)
}
