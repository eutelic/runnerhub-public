package cireconcile

import (
	"context"
	"errors"
	"fmt"
	"io/fs"

	"github.com/eutelic/runnerhub/internal/ciaudit/workflowparser"
	"github.com/eutelic/runnerhub/internal/githubrunner"
	"github.com/eutelic/runnerhub/internal/store"
)

// maxRemoteActionReads bounds the GitHub requests one workflow classification
// may spend on local composite metadata, including missing action.yml probes.
const maxRemoteActionReads = 16

var errActionReadBudget = errors.New("local composite metadata exceeds the GitHub read budget")

// classifyWithRepository resolves local composite actions from GitHub at the
// exact head commit of a push run, which is the tree its default checkout
// uses. Missing or unsupported metadata leaves the purpose unknown. A read
// that may succeed later returns an error instead, so an outage or rate limit
// is never stored as the run's classification.
func (r *Reconciler) classifyWithRepository(ctx context.Context, run store.CIWorkflowRun,
	source []byte, files map[string]githubrunner.RepositoryFile) (workflowparser.WorkflowClassification, error) {
	if run.Event != "push" || !gitObjectID.MatchString(run.HeadSHA) {
		return workflowparser.ClassifyWorkflow(source)
	}
	reads := 0
	var retryable error
	classification, err := workflowparser.ClassifyWorkflowWithLocalActions(source, func(name string, limit int64) ([]byte, error) {
		if reads >= maxRemoteActionReads {
			return nil, errActionReadBudget
		}
		reads++
		file, err := r.workflowRepositoryFile(ctx, run.Repository,
			store.CIWorkflowRun{HeadSHA: run.HeadSHA, Path: name}, files)
		switch {
		case errors.Is(err, githubrunner.ErrNotFound):
			return nil, fs.ErrNotExist
		case err != nil:
			if transientActionRead(err) {
				retryable = fmt.Errorf("read local action %s: %w", name, err)
			}
			return nil, err
		case int64(len(file.Content)) > limit:
			return nil, errors.New("oversized local action metadata")
		}
		return file.Content, nil
	})
	if retryable != nil {
		return workflowparser.WorkflowClassification{}, retryable
	}
	return classification, err
}

// transientActionRead reports a read worth repeating on a later pass.
// Everything else leaves the action unresolved.
func transientActionRead(err error) bool {
	return errors.Is(err, errGitHubDeferred) || errors.Is(err, errWorkflowReadDenied) ||
		githubRateLimited(err) || githubrunner.TransientReadError(err)
}
