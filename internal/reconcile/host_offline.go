package reconcile

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log"
	"slices"
	"time"

	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/githubrunner"
	"github.com/eutelic/runnerhub/internal/store"
)

// unassignedHostLostAfter is how long a host must be unseen before a runner on
// it that never took a job stops counting as supply. It can be much shorter
// than the host-lost threshold because GitHub first confirms that the runner's
// registration is gone, so the runner can no longer take a job.
const unassignedHostLostAfter = MinHostLostAfter

// One pass spends at most unassignedReleaseBudget on such runners, however many
// there are and however slow GitHub is. An attempt only starts if its whole
// timeout still fits.
const (
	unassignedReleaseBudget  = 20 * time.Second
	unassignedAttemptTimeout = 10 * time.Second
)

// releaseUnassignedWorkers lets other hosts serve the jobs that runners on dead
// hosts were started for. It follows the regular polls, which found these
// runners offline. The attempt that was due first goes first, and runners never
// tried go before all others. A tried runner is due later than every runner
// still waiting, so each one gets its turn, also across restarts.
func (r *Reconciler) releaseUnassignedWorkers(ctx context.Context, workers []core.Worker) error {
	releaser, ok := r.Store.(store.LostHostWorkerReleaser)
	if !ok || r.GitHub == nil {
		return nil
	}
	var waiting []*core.Worker
	unsavedBusy := map[string]bool{}
	for i := range workers {
		w := &workers[i]
		if r.unsavedBusy[w.ID] {
			unsavedBusy[w.ID] = true
			continue
		}
		if w.GitHubDeregistrationRetry != nil && w.GitHubDeregistrationRetry.JobPossible {
			continue
		}
		if w.GitHubRunnerOffline && w.AwaitingFirstJob() && !r.Now().Before(deregistrationDue(w)) {
			waiting = append(waiting, w)
		}
	}
	r.unsavedBusy = unsavedBusy // Forgets workers that no longer exist.
	if len(waiting) == 0 {
		return nil
	}
	hosts, err := r.Store.ListHosts(ctx)
	if err != nil {
		return err
	}
	lost := map[string]core.Host{}
	for _, h := range hosts {
		if r.hostLost(ctx, h, r.Now(), unassignedHostLostAfter) {
			lost[h.ID] = h
		}
	}
	slices.SortStableFunc(waiting, func(a, b *core.Worker) int {
		return cmp.Or(deregistrationDue(a).Compare(deregistrationDue(b)), a.CreatedAt.Compare(b.CreatedAt))
	})
	began := time.Now()
	for _, w := range waiting {
		host, ok := lost[w.HostID]
		if !ok {
			continue
		}
		if time.Since(began) > unassignedReleaseBudget-unassignedAttemptTimeout {
			break
		}
		if err := r.releaseUnassigned(ctx, releaser, w, host); err != nil {
			log.Printf("reconcile: release worker %s of an offline host: %v", w.ID, err)
		}
		r.progressed()
	}
	return nil
}

func deregistrationDue(w *core.Worker) time.Time {
	if w.GitHubDeregistrationRetry == nil {
		return time.Time{}
	}
	return w.GitHubDeregistrationRetry.NextAttemptAt
}

// releaseUnassigned makes one attempt. If GitHub does not confirm that the
// registration is gone, or the host or the worker changed meanwhile, the worker
// keeps counting until the host is lost, or a later poll finds the registration
// gone.
func (r *Reconciler) releaseUnassigned(ctx context.Context, releaser store.LostHostWorkerReleaser, w *core.Worker, host core.Host) error {
	// Saved before asking: if GitHub's answer can't be saved, not even a restart
	// makes this worker releasable again.
	claimed, err := r.claimGitHubDeregistration(ctx, w, r.Now(), true, githubDeregistrationMaxDelay)
	if err != nil || claimed == nil {
		return err
	}
	*w = *claimed
	callCtx, cancel := context.WithTimeout(ctx, unassignedAttemptTimeout)
	defer cancel()
	// A shutdown may end the requests, but not lose an answer.
	ctx = context.WithoutCancel(ctx)
	// The regular poll can be minutes old by the time this runner's turn comes.
	runner, err := r.GitHub.GetRunner(callCtx, w.Scope, w.GitHubRunnerID)
	if err == nil {
		saved, err := r.recordRunner(ctx, w, runner, r.Now())
		if err != nil || !saved {
			r.clearGitHubPoll(w.ID)
			return err
		}
		if runner.Busy || runner.Status == "online" {
			return nil
		}
		if runner.Status != "offline" {
			return r.finishGitHubDeregistration(ctx, *w, fmt.Errorf("unknown runner status %q", runner.Status))
		}
		*claimed = *w
	}
	if err == nil {
		err = r.GitHub.DeleteRunner(callCtx, w.Scope, w.GitHubRunnerID)
	}
	if err != nil && !errors.Is(err, githubrunner.ErrNotFound) {
		return r.finishGitHubDeregistration(ctx, *claimed, err)
	}
	now := r.Now()
	res, err := releaser.ReleaseLostHostWorker(ctx, store.LostWorkerRelease{
		Before: *claimed, Unassigned: true, LostBefore: now.Add(-unassignedHostLostAfter), Now: now,
	})
	if err == nil && res.Saved {
		*w = res.Worker
		return r.Store.AppendAudit(ctx, core.AuditEvent{Actor: "reconciler", Action: "unassigned_worker_released", ResourceType: "worker", ResourceID: w.ID, Result: "released",
			SafeDetail: truncate(fmt.Sprintf("host %s unseen since %s before the runner took a job; GitHub registration removed; container is deleted if the host returns", host.ID, host.LastSeenAt.UTC().Format(time.RFC3339)))})
	}
	// The runner cannot take a job any more. Look again in the next pass.
	r.clearGitHubPoll(w.ID)
	return errors.Join(err, r.finishGitHubDeregistration(ctx, *claimed, nil))
}
