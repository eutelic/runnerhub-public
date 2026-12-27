package reconcile

import (
	"context"
	"errors"
	"time"

	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/githubrunner"
	"github.com/eutelic/runnerhub/internal/store"
)

const (
	githubDeregistrationTimeout   = 20 * time.Second
	githubDeregistrationBatchSize = 8
	githubDeregistrationMaxDelay  = 30 * time.Minute
)

type deletedGitHubRetryReader interface {
	ListDeletedWorkersDueForGitHubDeregistration(context.Context, time.Time, int) ([]core.Worker, error)
}

func (r *Reconciler) reconcileDeletedGitHubRunners(ctx context.Context) error {
	reader, ok := r.Store.(deletedGitHubRetryReader)
	if !ok || r.GitHub == nil {
		return nil
	}

	now := r.Now()
	workers, err := reader.ListDeletedWorkersDueForGitHubDeregistration(ctx, now, githubDeregistrationBatchSize)
	if err != nil {
		return err
	}
	var errs []error
	for _, worker := range workers {
		if err := r.reconcileGitHubDeregistration(ctx, &worker, r.Now()); err != nil {
			errs = append(errs, err)
		}
		r.progressed()
	}
	return errors.Join(errs...)
}

func githubDeregistrationBackoff(attempt int, maximum time.Duration) time.Duration {
	const initial = 30 * time.Second
	return min(initial<<min(attempt-1, 6), maximum)
}

func (r *Reconciler) reconcileGitHubDeregistration(ctx context.Context, w *core.Worker, now time.Time) error {
	claimed, err := r.claimGitHubDeregistration(ctx, w, now, false, githubDeregistrationMaxDelay)
	if err != nil || claimed == nil {
		return err
	}
	callCtx, cancel := context.WithTimeout(ctx, githubDeregistrationTimeout)
	defer cancel()
	err = r.GitHub.DeleteRunner(callCtx, w.Scope, w.GitHubRunnerID)
	return r.finishGitHubDeregistration(ctx, *claimed, err)
}

// claimGitHubDeregistration returns the worker as saved for this attempt, or
// nil if no attempt is due or the worker changed. jobPossible is saved with it.
func (r *Reconciler) claimGitHubDeregistration(ctx context.Context, w *core.Worker, now time.Time, jobPossible bool, maxDelay time.Duration) (*core.Worker, error) {
	if r.GitHub == nil || !w.NeedsGitHubDeregistration() {
		return nil, nil
	}
	retry := w.GitHubDeregistrationRetry
	if retry == nil {
		if w.State == core.WorkerDeleted {
			return nil, nil // Historical deletion without an explicit obligation.
		}
		retry = &core.GitHubDeregistrationRetry{}
	}
	if now.Before(retry.NextAttemptAt) {
		return nil, nil
	}

	// Persist the next due time before the request. This both claims the
	// attempt and leaves a retry scheduled if the controller stops mid-call.
	attempt := *retry
	attempt.Attempts++
	attempt.JobPossible = jobPossible
	attempt.NextAttemptAt = now.Add(githubDeregistrationBackoff(attempt.Attempts, maxDelay)).UTC()
	claimed := *w
	claimed.GitHubDeregistrationRetry = &attempt
	saved, err := r.Store.UpdateWorkerIfUnchanged(ctx, *w, claimed)
	if err != nil || !saved {
		return nil, err
	}
	return &claimed, nil
}

// finishGitHubDeregistration saves GitHub's answer to a claimed attempt.
func (r *Reconciler) finishGitHubDeregistration(ctx context.Context, claimed core.Worker, answer error) error {
	failed := answer != nil && !errors.Is(answer, githubrunner.ErrNotFound)
	for range 3 {
		current, err := r.Store.GetWorker(ctx, claimed.ID)
		if errors.Is(err, store.ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		if !sameGitHubAttempt(current, claimed) {
			return nil
		}
		next := current
		retry := *current.GitHubDeregistrationRetry
		if failed {
			retry.Failed = true
			retry.JobPossible = retry.JobPossible && errors.Is(answer, githubrunner.ErrRemovalRefused)
			if retry == *current.GitHubDeregistrationRetry {
				return nil // Keep the scheduled retry and the existing failure evidence.
			}
			next.GitHubDeregistrationRetry = &retry
			if current.State == core.WorkerBusy {
				next.GitHubDeregistrationRetry = nil // Its job started meanwhile. Remove it without delay afterwards.
			}
		} else {
			next.GitHubDeregistered = true
			next.GitHubDeregistrationRetry = nil
		}
		saved, err := r.Store.UpdateWorkerIfUnchanged(ctx, current, next)
		if err != nil {
			return err
		}
		if saved {
			if failed && current.GitHubDeregistrationRetry.Failed {
				return nil // Already audited.
			}
			return r.auditGitHubDeregistration(ctx, current, failed)
		}
	}
	// The claimed next attempt remains durable if other writers win every CAS.
	return nil
}

func sameGitHubAttempt(current, claimed core.Worker) bool {
	return current.GitHubRunnerID == claimed.GitHubRunnerID && current.Scope == claimed.Scope &&
		current.GitHubDeregistrationRetry != nil && *current.GitHubDeregistrationRetry == *claimed.GitHubDeregistrationRetry
}

func (r *Reconciler) auditGitHubDeregistration(ctx context.Context, w core.Worker, failed bool) error {
	if !failed && !w.GitHubDeregistrationRetry.Failed {
		return nil
	}
	result := "recovered"
	detail := "GitHub runner registration removed or already absent"
	if failed {
		result = "retry_scheduled"
		detail = "GitHub runner deregistration failed and will be retried"
	}
	return r.Store.AppendAudit(ctx, core.AuditEvent{
		Actor: "reconciler", Action: "github_runner_deregistration", ResourceType: "worker",
		ResourceID: w.ID, Result: result, SafeDetail: detail,
	})
}
