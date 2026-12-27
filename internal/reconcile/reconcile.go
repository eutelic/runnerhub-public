package reconcile

import (
	"context"
	"errors"
	"fmt"
	"log"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/eutelic/runnerhub/internal/agent"
	"github.com/eutelic/runnerhub/internal/agenthub"
	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/githubrunner"
	"github.com/eutelic/runnerhub/internal/provider"
	"github.com/eutelic/runnerhub/internal/publicerr"
	"github.com/eutelic/runnerhub/internal/store"
)

type Reconciler struct {
	Store                   store.Store
	GitHub                  githubrunner.Backend
	Catalog                 githubrunner.Catalog         // Without it, pools that became public are not noticed here.
	Exposure                *githubrunner.ExposureStatus // Shares what the catalog said with the API.
	Hub                     *agenthub.Hub
	Interval                time.Duration
	HostStaleAfter          time.Duration
	ProvisionTimeout        time.Duration
	RegistrationGrace       time.Duration
	HostLostAfter           time.Duration // Defaults to DefaultHostLostAfter.
	RetentionInterval       time.Duration
	AuditRetention          time.Duration
	AuditMaxRows            int
	DeleteResultRetention   time.Duration
	DeleteResultMaxRows     int
	JobDiagnosticsRetention time.Duration
	HistoryRetention        time.Duration // Zero keeps finished records forever.
	Now                     func() time.Time
	// Progress, if set, is called after each completed step of a tick, so a
	// slow GitHub does not look like a stalled loop.
	Progress func()

	githubPollMu          sync.Mutex
	githubLastPoll        map[string]time.Time
	lastWorkerAuditDetail map[string]string
	lastRetentionPrune    time.Time
	ageLimitsHeld         bool
	nextHistorySweep      time.Time
	historyCursor         store.HistoryCursor
	unsavedBusy           map[string]bool        // Workers seen busy without saving it.
	goneRunners           map[string]*goneRunner // by worker
	exposureChecks        map[string]exposureCheck
	removalHolds          map[string]time.Time // by owner, after a rate limit
	forkChecks            map[string]time.Time
}

// runnerGoneGrace is how long a worker may outlive its runner. The runner may
// have run a job whose messages the listener has not handled yet. The listener
// itself waits about a minute for them once it notices (removalSettles in
// idle_removal.go), so this must be clearly longer than that and a poll. It is
// counted here, not by the listener, so that a worker whose listener is gone
// still ends. If the job's completion comes later still, it corrects the worker.
//
// GitHub is asked only at the start and at the end of this time, so it does not
// prove that the runner was gone all the while.
const runnerGoneGrace = 5 * time.Minute

// goneRunnerPollInterval is the least time between two lookups of a runner that
// GitHub did not find.
const goneRunnerPollInterval = 15 * time.Second

// goneRunnerMaxDelay is the longest wait between lookups that GitHub does not
// answer. The worker keeps its place on the host until one is answered.
const goneRunnerMaxDelay = 5 * time.Minute

// goneRunner is what GitHub said about a runner since it first did not find it.
// It starts again with the control plane.
type goneRunner struct {
	since     time.Time
	confirmed bool      // GitHub did not find it a second time.
	failures  int       // Lookups in a row without an answer.
	retryAt   time.Time // After such a lookup.
}

// runnerNotFound records that GitHub does not know a worker's runner. It reports
// whether the worker has waited long enough for the messages of a last job.
func (r *Reconciler) runnerNotFound(workerID string, now time.Time) bool {
	gone := r.goneRunners[workerID]
	if gone == nil {
		if r.goneRunners == nil {
			r.goneRunners = map[string]*goneRunner{}
		}
		r.goneRunners[workerID] = &goneRunner{since: now}
		return false
	}
	gone.confirmed, gone.failures, gone.retryAt = true, 0, time.Time{}
	return now.Sub(gone.since) >= runnerGoneGrace
}

// runnerLookupFailed delays the next lookup of a runner that was not found.
func (r *Reconciler) runnerLookupFailed(workerID string, now time.Time, err error) {
	gone := r.goneRunners[workerID]
	if gone == nil {
		return // The usual interval applies.
	}
	gone.failures++
	gone.retryAt = now.Add(githubDeregistrationBackoff(gone.failures, goneRunnerMaxDelay))
	if until := githubrunner.RateLimitRetryAt(err); until.After(gone.retryAt) {
		gone.retryAt = until
	}
}

// pruneRunnerGone forgets workers that have ended.
func (r *Reconciler) pruneRunnerGone(workers []core.Worker) {
	maps.DeleteFunc(r.goneRunners, func(id string, _ *goneRunner) bool {
		return !slices.ContainsFunc(workers, func(w core.Worker) bool {
			return w.ID == id && githubRunnerPollInterval(w.State) > 0
		})
	})
}

func githubRunnerPollInterval(state core.WorkerState) time.Duration {
	switch state {
	case core.WorkerRegistering:
		return 15 * time.Second
	case core.WorkerReady:
		return 2 * time.Minute
	case core.WorkerBusy:
		return 5 * time.Minute
	default:
		return 0
	}
}

func (r *Reconciler) githubRunnerPollDue(w core.Worker, now time.Time) bool {
	interval := githubRunnerPollInterval(w.State)
	if interval <= 0 {
		return false
	}
	if gone := r.goneRunners[w.ID]; gone != nil {
		// Ask again soon, in case the first answer was wrong, and then only
		// once more, when the wait is over.
		if now.Before(gone.retryAt) || gone.confirmed && now.Sub(gone.since) < runnerGoneGrace {
			return false
		}
		interval = goneRunnerPollInterval
	}
	r.githubPollMu.Lock()
	defer r.githubPollMu.Unlock()
	if r.githubLastPoll == nil {
		r.githubLastPoll = map[string]time.Time{}
	}
	last, ok := r.githubLastPoll[w.ID]
	if ok && now.Sub(last) < interval {
		return false
	}
	r.githubLastPoll[w.ID] = now
	return true
}

func (r *Reconciler) clearGitHubPoll(workerID string) {
	r.githubPollMu.Lock()
	delete(r.githubLastPoll, workerID)
	delete(r.githubLastPoll, "job:"+workerID)
	r.githubPollMu.Unlock()
}

// Expire polling history for workers removed by callbacks between ticks.
func (r *Reconciler) pruneGitHubPoll(now time.Time) {
	r.githubPollMu.Lock()
	defer r.githubPollMu.Unlock()
	for key, last := range r.githubLastPoll {
		if now.Sub(last) >= githubJobCompletionPollInterval {
			delete(r.githubLastPoll, key)
		}
	}
}

func (r *Reconciler) shouldAuditWorkerReconcileError(workerID, detail string) bool {
	r.githubPollMu.Lock()
	defer r.githubPollMu.Unlock()
	if r.lastWorkerAuditDetail == nil {
		r.lastWorkerAuditDetail = map[string]string{}
	}
	if r.lastWorkerAuditDetail[workerID] == detail {
		return false
	}
	r.lastWorkerAuditDetail[workerID] = detail
	return true
}

func (r *Reconciler) clearWorkerReconcileError(workerID string) {
	r.githubPollMu.Lock()
	delete(r.lastWorkerAuditDetail, workerID)
	r.githubPollMu.Unlock()
}

func (r *Reconciler) pruneWorkerReconcileErrors(live []core.Worker) {
	r.githubPollMu.Lock()
	defer r.githubPollMu.Unlock()
	if len(r.lastWorkerAuditDetail) == 0 {
		return
	}
	present := make(map[string]struct{}, len(live))
	for i := range live {
		if live[i].State != core.WorkerDeleted {
			present[live[i].ID] = struct{}{}
		}
	}
	for id := range r.lastWorkerAuditDetail {
		if _, ok := present[id]; !ok {
			delete(r.lastWorkerAuditDetail, id)
		}
	}
}

func (r *Reconciler) pruneRetentionIfDue(ctx context.Context, now time.Time) {
	pruner, ok := r.Store.(store.RetentionPruner)
	if !ok {
		return
	}
	interval := r.RetentionInterval
	if interval <= 0 {
		interval = time.Hour
	}
	r.githubPollMu.Lock()
	due := r.lastRetentionPrune.IsZero() || now.Sub(r.lastRetentionPrune) >= interval
	if due {
		r.lastRetentionPrune = now
	}
	r.githubPollMu.Unlock()
	if !due {
		return
	}
	opts := store.RetentionOptions{
		AuditRetention:        r.AuditRetention,
		AuditMaxRows:          r.AuditMaxRows,
		DeleteResultRetention: r.DeleteResultRetention,
		DeleteResultMaxRows:   r.DeleteResultMaxRows,

		JobDiagnosticsRetention: r.JobDiagnosticsRetention,
	}
	listened, err := store.ListenedFor(ctx, r.Store, now)
	if err != nil {
		log.Printf("reconcile: retention: listening time is unknown, so the clock is not trusted: %v", err)
	}
	r.holdAgeLimits(&opts, listened)
	if r.historySweepDue(now, interval, listened) {
		opts.HistoryRetention, opts.HistoryCursor = r.HistoryRetention, r.historyCursor
	}
	result, err := pruner.PruneRetention(ctx, now, opts)
	if err != nil {
		log.Printf("reconcile: prune retention: %v", err)
	}
	if opts.HistoryRetention > 0 {
		r.finishHistorySweep(ctx, now, interval, result.History, err)
	}
}

// holdAgeLimits turns the age limits off while the clock is not trusted. The row
// limits don't need a right clock, so they stay. They also bound audit entries on
// a machine that never listens for HistoryListening. Nothing else bounds the
// reports of worker deletions, so those wait for a shorter time.
func (r *Reconciler) holdAgeLimits(opts *store.RetentionOptions, listened time.Duration) {
	if listened < store.CleanupListening {
		opts.DeleteResultRetention, opts.JobDiagnosticsRetention = -1, -1
	}
	held := listened < store.HistoryListening
	if held {
		opts.AuditRetention = -1
		if !r.ageLimitsHeld {
			log.Printf("reconcile: retention: not deleting everything by age yet: the control plane has run for %v without a break or a clock change. Delete results and job diagnostics need %v, audit entries %v",
				listened.Round(time.Minute), store.CleanupListening, store.HistoryListening)
		}
	}
	r.ageLimitsHeld = held
}

// historySweepDue reports whether the next part of a history sweep may run now.
func (r *Reconciler) historySweepDue(now time.Time, interval, listened time.Duration) bool {
	if r.HistoryRetention <= 0 || now.Before(r.nextHistorySweep) {
		return false
	}
	starting := r.nextHistorySweep.IsZero()
	r.nextHistorySweep = now.Add(interval)
	if starting {
		return false // Leave some time after a start to notice a wrong setting.
	}
	if listened >= store.HistoryListening {
		return true
	}
	r.nextHistorySweep = now.Add(store.HistoryListening - listened)
	log.Printf("reconcile: history retention: deleting nothing yet: the control plane has run for %v without a break or a clock change, and needs %v",
		listened.Round(time.Minute), store.HistoryListening)
	return false
}

// finishHistorySweep schedules the next part of a history sweep, or the next
// sweep a day later, and records what was deleted.
func (r *Reconciler) finishHistorySweep(ctx context.Context, now time.Time, interval time.Duration, done store.HistoryPruneResult, err error) {
	r.historyCursor = done.Next
	r.nextHistorySweep = now.Add(interval)
	result, summary := "ok", done.Summary(r.HistoryRetention)
	switch {
	case err != nil:
		result = "error"
		summary += " Part of the clean-up failed; see the control plane log."
	case done.Next == store.HistoryCursor{}:
		r.nextHistorySweep = now.Add(24 * time.Hour)
	}
	log.Printf("reconcile: history retention: %s", summary)
	if err := r.Store.AppendAudit(ctx, core.AuditEvent{
		Actor: "reconciler", Action: "prune_history", ResourceType: "system", Result: result, SafeDetail: summary,
	}); err != nil {
		log.Printf("reconcile: audit history retention: %v", err)
	}
}

func (r *Reconciler) Run(ctx context.Context) error {
	if r.Interval <= 0 {
		r.Interval = 15 * time.Second
	}
	t := time.NewTicker(r.Interval)
	defer t.Stop()

	for {
		if err := r.Once(ctx); err != nil {
			_ = r.Store.AppendAudit(ctx, core.AuditEvent{
				Actor:        "reconciler",
				Action:       "tick",
				ResourceType: "system",
				Result:       "error",
				SafeDetail:   truncate(publicerr.Reason("reconcile", err)),
			})
		}

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-t.C:
		}
	}
}

func (r *Reconciler) progressed() {
	if r.Progress != nil {
		r.Progress()
	}
}

func (r *Reconciler) Once(ctx context.Context) error {
	if r.Now == nil {
		r.Now = time.Now
	}

	stale := r.HostStaleAfter
	if stale <= 0 {
		stale = 45 * time.Second
	}
	if r.Hub != nil {
		if err := r.Hub.MarkStale(ctx, stale); err != nil {
			log.Printf("reconcile: mark stale hosts: %v", err)
		}
		if err := r.Hub.ExpireUndeliveredCreates(ctx, r.Now()); err != nil {
			log.Printf("reconcile: expire undelivered creates: %v", err)
		}
	}

	// Read live workers via the partial index. Lost-host recovery looks up
	// deleted workers with outstanding creates separately, also by index.
	var workers []core.Worker
	var err error
	if live, ok := r.Store.(store.NonDeletedWorkerReader); ok {
		workers, err = live.ListNonDeletedWorkers(ctx)
	} else {
		workers, err = r.Store.ListWorkers(ctx)
	}
	if err != nil {
		return err
	}
	r.progressed()
	r.pruneGitHubPoll(r.Now())
	if err := r.releaseLostHostWorkers(ctx, workers); err != nil {
		log.Printf("reconcile: release lost-host workers: %v", err)
	}
	r.pruneRetentionIfDue(ctx, r.Now())
	// Bound the initial catch-up burst after a restart. Per-worker polling is
	// independently rate-limited, even when a server has many stale records.
	jobChecksRemaining := 4
	for i := range workers {
		if err := r.reconcileWorker(ctx, &workers[i], &jobChecksRemaining); err != nil {
			if r.shouldAuditWorkerReconcileError(workers[i].ID, truncate(err.Error())) {
				detail := truncate(publicerr.Reason("reconcile worker "+workers[i].ID, err))
				_ = r.Store.AppendAudit(ctx, core.AuditEvent{
					Actor:        "reconciler",
					Action:       "reconcile",
					ResourceType: "worker",
					ResourceID:   workers[i].ID,
					Result:       "error",
					SafeDetail:   detail,
				})
			}
		}
		r.progressed()
	}
	if err := r.revokeExposedRunners(ctx, workers); err != nil {
		log.Printf("reconcile: exposed runners: %v", err)
	}
	if err := r.releaseUnassignedWorkers(ctx, workers); err != nil {
		log.Printf("reconcile: release workers of offline hosts: %v", err)
	}
	r.pruneWorkerReconcileErrors(workers)
	r.pruneRunnerGone(workers)
	return r.reconcileDeletedGitHubRunners(ctx)
}

func (r *Reconciler) registrationGrace() time.Duration {
	if r.RegistrationGrace <= 0 {
		return time.Minute
	}
	return r.RegistrationGrace
}

func (r *Reconciler) reconcileWorker(ctx context.Context, w *core.Worker, jobChecksRemaining *int) error {
	if w.State == core.WorkerDeleted || !w.HostLostAt.IsZero() {
		r.clearGitHubPoll(w.ID)
		r.clearWorkerReconcileError(w.ID)
		return r.reconcileGitHubDeregistration(ctx, w, r.Now())
	}

	now := r.Now()
	provisionTimeout := r.ProvisionTimeout
	if provisionTimeout <= 0 {
		provisionTimeout = 10 * time.Minute
	}

	if w.State == core.WorkerProvisioning && w.ProviderHandle == "" && now.Sub(w.UpdatedAt) > provisionTimeout && r.heardFor(ctx, w.UpdatedAt, now) > provisionTimeout {
		return r.failProvisioningTimeoutIfUnchanged(ctx, w, now)
	}

	// When GitHub conclusively finished an assigned job but RunnerHub missed
	// the terminal callback, reconcile it before any further runner inspection.
	// Elapsed time alone must never turn a job terminal.
	if w.State == core.WorkerBusy && jobChecksRemaining != nil && *jobChecksRemaining > 0 &&
		r.githubJobCompletionPollDue(*w, now) {
		*jobChecksRemaining--
		if err := r.tryReconcileCompletedGitHubJob(ctx, w, now); err != nil {
			return err
		}
	}

	if w.ProviderHandle != "" && r.Hub != nil && (w.State == core.WorkerRegistering || w.State == core.WorkerReady || w.State == core.WorkerBusy) {
		h := provider.WorkerHandle{ProviderID: w.ProviderHandle, HostID: w.HostID}
		_ = r.Hub.Enqueue(w.HostID, agent.Command{
			Type:     agent.CommandInspect,
			WorkerID: w.ID,
			Provider: w.ProviderID,
			Handle:   &h,
		})
	}

	if r.GitHub != nil && w.GitHubRunnerID > 0 && (w.State == core.WorkerRegistering || w.State == core.WorkerReady || w.State == core.WorkerBusy) && r.githubRunnerPollDue(*w, now) {
		gr, err := r.GitHub.GetRunner(ctx, w.Scope, w.GitHubRunnerID)
		switch {
		case err == nil:
			delete(r.goneRunners, w.ID)
			_, err := r.recordRunner(ctx, w, gr, now)
			return err

		case errors.Is(err, githubrunner.ErrNotFound):
			// Ephemeral runners can disappear from GitHub's runner API immediately
			// after finishing their assigned job. Once RunnerHub has observed a job
			// start, let the provider's terminal state decide success vs failure
			// instead of racing GitHub's registration cleanup.
			if w.State == core.WorkerBusy && !w.StartedAt.IsZero() {
				delete(r.goneRunners, w.ID)
				return nil
			}
			registrationStarted := w.RegistrationStartedAt
			if registrationStarted.IsZero() {
				registrationStarted = w.CreatedAt
			}
			if registrationStarted.IsZero() {
				registrationStarted = w.UpdatedAt
			}
			// A runner that RunnerHub removed itself has run no job.
			settled := r.runnerNotFound(w.ID, now) || w.GitHubDeregistered
			if settled && (w.State != core.WorkerRegistering || now.Sub(registrationStarted) >= r.registrationGrace()) {
				before := *w
				w.State = core.WorkerFailed
				w.FailureReason = core.RunnerGoneReason
				w.FailedAt = now.UTC()
				w.UpdatedAt = now.UTC()
				if saved, err := r.Store.UpdateWorkerIfUnchanged(ctx, before, *w); err != nil || !saved {
					return err
				}
			}

		default:
			r.runnerLookupFailed(w.ID, now, err)
			return err
		}
	}

	return r.reconcileTerminalWorker(ctx, w, now)
}

// recordRunner applies GitHub's answer about a live worker's runner to w and
// saves it if anything changed. It reports false if the worker changed
// meanwhile, so the answer was not saved.
func (r *Reconciler) recordRunner(ctx context.Context, w *core.Worker, gr githubrunner.Runner, now time.Time) (bool, error) {
	if gr.ID != w.GitHubRunnerID || gr.Name != w.RunnerName {
		return false, fmt.Errorf("github runner identity mismatch for %s", w.ID)
	}
	r.clearWorkerReconcileError(w.ID)
	before := *w
	if !observeRunner(w, gr, now, r.removalWanted(*w)) {
		return true, nil
	}
	w.UpdatedAt = now.UTC()
	store.NoteJobStarted(ctx, r.Store, before, *w)
	saved, err := r.Store.UpdateWorkerIfUnchanged(ctx, before, *w)
	if gr.Busy && !saved {
		// The worker may look unassigned when it is next read.
		if r.unsavedBusy == nil {
			r.unsavedBusy = map[string]bool{}
		}
		r.unsavedBusy[w.ID] = true
	}
	return saved, err
}

func observeRunner(w *core.Worker, gr githubrunner.Runner, now time.Time, removalWanted bool) bool {
	changed := updateRunnerMetadata(w, gr)
	if w.GitHubDeregistrationRetry != nil && (gr.Busy || gr.Status == "online" && !removalWanted) {
		// The runner is in use again. An earlier attempt to remove it must not
		// delay its removal once it is done.
		w.GitHubDeregistrationRetry = nil
		changed = true
	}
	if gr.Busy {
		if w.RegisteredAt.IsZero() {
			w.RegisteredAt = now.UTC()
			changed = true
		}
		if w.StartedAt.IsZero() {
			w.StartedAt = now.UTC()
			changed = true
		}
		// GitHub can assign a job immediately after registration, before a
		// reconciliation pass ever observes the runner idle/online. Preserve
		// the lifecycle invariant by advancing through ready in the same pass.
		if w.State == core.WorkerRegistering && core.CanTransitionWorker(w.State, core.WorkerReady) {
			w.State = core.WorkerReady
			changed = true
		}
		if w.State != core.WorkerBusy && core.CanTransitionWorker(w.State, core.WorkerBusy) {
			w.State = core.WorkerBusy
			changed = true
		}
	} else if gr.Status == "online" && (w.State == core.WorkerRegistering || w.State == core.WorkerBusy) {
		if w.RegisteredAt.IsZero() {
			w.RegisteredAt = now.UTC()
			// Only an idle online runner that has not started a job is
			// registration evidence; a busy worker's value is a backfill.
			w.RegistrationObserved = w.State == core.WorkerRegistering && w.StartedAt.IsZero()
			changed = true
		}
		if core.CanTransitionWorker(w.State, core.WorkerReady) {
			w.State = core.WorkerReady
			changed = true
		}
	}
	return changed
}

// reconcileTerminalWorker uses the persisted worker snapshot for every terminal
// transition. A late authenticated provider result may restore a handle while
// deletion is being reconciled; a stale unconditional upsert must not erase it.
func (r *Reconciler) reconcileTerminalWorker(ctx context.Context, w *core.Worker, now time.Time) error {
	switch w.State {
	case core.WorkerCompleted, core.WorkerFailed, core.WorkerCleanupPending, core.WorkerDeleting:
	default:
		return nil
	}
	r.clearGitHubPoll(w.ID)

	if w.State == core.WorkerCompleted || w.State == core.WorkerFailed {
		before := *w
		pending := before
		pending.State = core.WorkerCleanupPending
		if pending.CleanupOutcome == "" && pending.ProviderHandle != "" && r.Hub != nil {
			pending.CleanupOutcome = core.CleanupOutcomePending
		}
		pending.UpdatedAt = now.UTC()
		saved, err := r.Store.UpdateWorkerIfUnchanged(ctx, before, pending)
		if err != nil || !saved {
			return err
		}
		*w = pending
	}

	// Queue host cleanup before contacting GitHub. An API outage or denied
	// deregistration must not keep a terminal runner's provider resources reserved.
	var cleanupErr error
	if w.ProviderHandle != "" && r.Hub != nil && cleanupRetryDue(w, now) {
		h := provider.WorkerHandle{ProviderID: w.ProviderHandle, HostID: w.HostID}
		cleanupErr = r.Hub.Enqueue(w.HostID, agent.Command{
			Type:     agent.CommandDelete,
			WorkerID: w.ID,
			Provider: w.ProviderID,
			Handle:   &h,
		})
	}

	return errors.Join(cleanupErr, r.finishProviderCleanup(ctx, w, now))
}

// cleanupRetryDue is false while a failed provider delete is still backing off.
func cleanupRetryDue(w *core.Worker, now time.Time) bool {
	return w.CleanupRetry == nil || !now.Before(w.CleanupRetry.NextAttemptAt)
}

// createReader is an optional store extension.
type createReader interface {
	CreatePending(ctx context.Context, hostID, workerID string) (bool, error)
}

func (r *Reconciler) finishProviderCleanup(ctx context.Context, w *core.Worker, now time.Time) error {
	remove := w.ProviderHandle == "" && core.CanTransitionWorker(w.State, core.WorkerDeleted)
	if remove && w.JobID != "" && r.heardFor(ctx, w.UpdatedAt, now) < r.hostLostAfter() {
		// GitHub reported a job on this worker, so its container exists even if
		// the host has not reported creating it. A deleted worker's create is
		// never delivered again, which would leave the container behind. The
		// outstanding create keeps the capacity reserved meanwhile. If no result
		// arrives, deletion lets the create expire into the host's quarantine.
		if creates, ok := r.Store.(createReader); ok {
			pending, err := creates.CreatePending(ctx, w.HostID, w.ID)
			if err != nil {
				return err
			}
			remove = !pending
		}
	}
	if remove {
		deleted := *w
		deleted.ConfirmProviderRemoval()
		deleted.UpdatedAt = now.UTC()
		saved, err := r.Store.UpdateWorkerIfUnchanged(ctx, *w, deleted)
		if err != nil || !saved {
			return err
		}
		*w = deleted
	}
	return r.reconcileGitHubDeregistration(ctx, w, now)
}

// failProvisioningTimeoutIfUnchanged never erases a provider handle published
// after this reconciliation pass captured its worker snapshot.
func (r *Reconciler) failProvisioningTimeoutIfUnchanged(ctx context.Context, w *core.Worker, now time.Time) error {
	before := *w
	failed := before
	failed.State = core.WorkerFailed
	failed.FailureReason = "provisioning timed out before provider handle was recorded"
	failed.FailedAt = now.UTC()
	failed.UpdatedAt = now.UTC()
	saved, err := r.Store.UpdateWorkerIfUnchanged(ctx, before, failed)
	if err != nil || !saved {
		return err
	}
	*w = failed
	// Do not remove a GitHub runner for a timeout we did not commit.
	// Physical resource cleanup remains the reconciler/agent's duty.
	return r.reconcileGitHubDeregistration(ctx, w, now)
}

func truncate(s string) string {
	if len(s) > 512 {
		return s[:512]
	}
	return s
}

// RegistrationObserved records the first online observation for latency.
// Keep the most recent status separately so a later offline observation
// withdraws readiness without changing the registration time or idle age.
func updateRunnerMetadata(w *core.Worker, gr githubrunner.Runner) bool {
	offline := gr.Status != "online"
	changed := w.GitHubRunnerVersion != gr.Version || w.GitHubRunnerOS != gr.OS ||
		w.GitHubRunnerEphemeral != gr.Ephemeral || w.GitHubRunnerOffline != offline
	w.GitHubRunnerVersion = gr.Version
	w.GitHubRunnerOS = gr.OS
	w.GitHubRunnerEphemeral = gr.Ephemeral
	w.GitHubRunnerOffline = offline
	return changed
}
