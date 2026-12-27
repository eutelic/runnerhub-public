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

// maxRemoteActionReads bounds the files one workflow classification may read
// from GitHub for actions and reusable workflows, including missing action.yml
// probes.
const maxRemoteActionReads = 16

var errActionReadBudget = errors.New("action metadata exceeds the GitHub read budget")

// classifyWithRepository resolves the actions and reusable workflows a workflow
// uses. Local composites come from snapshot or, when it is nil, from GitHub at
// the exact head commit, and only when the job checks out that commit. Files of
// other repositories must be pinned to a commit. Missing or unsupported
// metadata leaves the purpose unknown. A read that may succeed later returns an
// error instead, so an outage or rate limit is never stored as the run's
// classification.
func (r *Reconciler) classifyWithRepository(ctx context.Context, run store.CIWorkflowRun, source []byte,
	files map[string]githubrunner.RepositoryFile, snapshot workflowparser.LocalActionReader) (workflowparser.WorkflowClassification, error) {
	reads := 0
	var retryable error
	read := func(name string, limit int64, get func() (githubrunner.RepositoryFile, error)) ([]byte, error) {
		if reads >= maxRemoteActionReads {
			return nil, errActionReadBudget
		}
		reads++
		file, err := get()
		switch {
		case errors.Is(err, githubrunner.ErrNotFound):
			return nil, fs.ErrNotExist
		case err != nil:
			if transientActionRead(err) {
				retryable = fmt.Errorf("read action or reusable workflow %s: %w", name, err)
			}
			return nil, err
		case int64(len(file.Content)) > limit:
			return nil, errors.New("oversized action metadata")
		}
		return file.Content, nil
	}
	sources := workflowparser.ActionSources{Local: snapshot, Pinned: func(repository, name, sha string, limit int64) ([]byte, error) {
		return read(repository+"/"+name, limit, func() (githubrunner.RepositoryFile, error) {
			return r.sharedRepositoryFile(ctx, run.Repository, repository, name, sha, files)
		})
	}}
	// A default checkout of a pull_request run gets a merge commit that GitHub
	// does not report, so the job must check out the head commit explicitly.
	switch {
	case !gitObjectID.MatchString(run.HeadSHA):
	case run.Event == "pull_request":
		sources.CheckoutRef = "github.event.pull_request.head.sha"
		fallthrough
	case run.Event == "push":
		if sources.Local == nil {
			sources.Local = func(name string, limit int64) ([]byte, error) {
				return read(name, limit, func() (githubrunner.RepositoryFile, error) {
					return r.workflowRepositoryFile(ctx, run.Repository,
						store.CIWorkflowRun{HeadSHA: run.HeadSHA, Path: name}, files)
				})
			}
		}
	}
	classification, err := workflowparser.ClassifyWorkflowWithActions(source, sources)
	if retryable != nil {
		return workflowparser.WorkflowClassification{}, retryable
	}
	return classification, err
}

func (r *Reconciler) sharedRepositoryFile(ctx context.Context, caller, repository, name, sha string,
	files map[string]githubrunner.RepositoryFile) (githubrunner.RepositoryFile, error) {
	backend, ok := r.GitHub.(githubrunner.SharedFileBackend)
	if !ok {
		return githubrunner.RepositoryFile{}, errSharedFilesUnsupported
	}
	callerScope, callerOK := repositoryScope(caller)
	target, targetOK := repositoryScope(repository)
	if !callerOK || !targetOK {
		return githubrunner.RepositoryFile{}, errors.New("invalid repository of a pinned action")
	}
	key := sharedFileKey(callerScope, target, name, sha)
	if file, ok := files[key]; ok {
		return file, nil
	}
	file, err := backend.GetSharedRepositoryFile(ctx, callerScope, target, name, sha)
	if err == nil {
		files[key] = file
	}
	return file, err
}

// transientActionRead reports a read worth repeating on a later pass.
// Everything else leaves the action unresolved.
func transientActionRead(err error) bool {
	return errors.Is(err, errGitHubDeferred) || errors.Is(err, errContentsReadLimit) || errors.Is(err, errWorkflowReadDenied) ||
		githubRateLimited(err) || githubrunner.TransientReadError(err)
}
