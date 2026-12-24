package reconcile

import (
	"context"
	"errors"
	"fmt"
	"log"
	"sync"
	"time"

	"github.com/eutelic/runnerhub/internal/agent"
	"github.com/eutelic/runnerhub/internal/agenthub"
	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/githubrunner"
	"github.com/eutelic/runnerhub/internal/provider"
	"github.com/eutelic/runnerhub/internal/store"
)

type Reconciler struct {
	Store                   store.Store
	GitHub                  githubrunner.Backend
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
	Now                     func() time.Time
	// Progress, if set, is called after each completed step of a tick, so a
	// slow GitHub does not look like a stalled loop.
	Progress func()

	githubPollMu          sync.Mutex
	githubLastPoll        map[string]time.Time
	lastWorkerAuditDetail map[string]string
	lastRetentionPrune    time.Time
	unsavedBusy           map[string]bool // Workers seen busy without saving it.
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
	_, err := pruner.PruneRetention(ctx, now, store.RetentionOptions{
		AuditRetention:        r.AuditRetention,
		AuditMaxRows:          r.AuditMaxRows,
		DeleteResultRetention: r.DeleteResultRetention,
		DeleteResultMaxRows:   r.DeleteResultMaxRows,

		JobDiagnosticsRetention: r.JobDiagnosticsRetention,
	})
	if err != nil {
		log.Printf("reconcile: prune retention: %v", err)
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
				SafeDetail:   truncate(err.Error()),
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
			detail := truncate(err.Error())
			if r.shouldAuditWorkerReconcileError(workers[i].ID, detail) {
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
	if err := r.releaseUnassignedWorkers(ctx, workers); err != nil {
		log.Printf("reconcile: release workers of offline hosts: %v", err)
	}
	r.pruneWorkerReconcileErrors(workers)
	return r.reconcileDeletedGitHubRunners(ctx)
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
	registrationGrace := r.RegistrationGrace
	if registrationGrace <= 0 {
		registrationGrace = time.Minute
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
			_, err := r.recordRunner(ctx, w, gr, now)
			return err

		case errors.Is(err, githubrunner.ErrNotFound):
			// Ephemeral runners can disappear from GitHub's runner API immediately
			// after finishing their assigned job. Once RunnerHub has observed a job
			// start, let the provider's terminal state decide success vs failure
			// instead of racing GitHub's registration cleanup.
			if w.State == core.WorkerBusy && !w.StartedAt.IsZero() {
				return nil
			}
			registrationStarted := w.RegistrationStartedAt
			if registrationStarted.IsZero() {
				registrationStarted = w.CreatedAt
			}
			if registrationStarted.IsZero() {
				registrationStarted = w.UpdatedAt
			}
			if w.State != core.WorkerRegistering || now.Sub(registrationStarted) >= registrationGrace {
				before := *w
				w.State = core.WorkerFailed
				w.FailureReason = "exact GitHub runner registration disappeared"
				w.FailedAt = now.UTC()
				w.UpdatedAt = now.UTC()
				if saved, err := r.Store.UpdateWorkerIfUnchanged(ctx, before, *w); err != nil || !saved {
					return err
				}
			}

		default:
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
	if !observeRunner(w, gr, now) {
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

func observeRunner(w *core.Worker, gr githubrunner.Runner, now time.Time) bool {
	changed := updateRunnerMetadata(w, gr)
	if w.GitHubDeregistrationRetry != nil && (gr.Busy || gr.Status == "online") {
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
