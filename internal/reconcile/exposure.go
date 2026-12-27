package reconcile

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/githubrunner"
)

// Admission refuses new runners for a pool whose repository became public, but
// a runner that is already registered would still take the next job, which can
// come from a fork. The checks here find such pools without the listener. They
// also cover pools without runners, more rarely, so that the incident does not
// depend on what was running and its end is noticed.
const (
	exposureInterval     = time.Minute
	exposureIdleInterval = 10 * time.Minute
	forkCheckInterval    = time.Hour
	// To add a private repository or a workflow to an organization pool, it is
	// first added to the group on GitHub and then to the pool. Idle runners are
	// not removed for what lies in between.
	widerWait = 15 * time.Minute

	// Limits for one pass. A check is one request for a repository pool, three
	// if the repository was renamed, and for an organization pool about four
	// plus pagination. A removal is two.
	exposureChecksPerPass   = 4
	exposureRemovalsPerPass = 8
	exposureBudget          = 40 * time.Second
	exposureAttemptTimeout  = 10 * time.Second

	// A failed removal of a runner that public code can reach is repeated at
	// least this often.
	publicRemovalRetry = 2 * time.Minute
)

// exposureCheck is the last time GitHub was asked about a pool, and the last
// time one of its runners was to be removed.
type exposureCheck struct {
	at      time.Time
	failed  bool
	unclear bool // and no public access was reported
	removal time.Time
}

// exposurePool is a pool and what its current runners say about its next check.
type exposurePool struct {
	core.RunnerPool
	idle       []*core.Worker // registered, without a known job, and due for an attempt
	waiting    []*core.Worker // the same, but an attempt failed and the next one is not due
	registered bool
	due        time.Time
	reason     string // why idle is removed, if it is
	public     bool   // code from a public repository can reach the runners
	// renamed is where GitHub has the pool's repository now, if not under Scope.
	renamed *core.GitHubScope
}

// revokeExposedRunners removes the idle runners of pools that GitHub reports as
// exposed. Only an answer from this pass counts: after an error or an unclear
// answer nothing is removed. Everything it needs to continue after a restart is
// GitHub's next answer and the deregistration attempt saved on each worker. Only
// widerWait starts again.
func (r *Reconciler) revokeExposedRunners(ctx context.Context, workers []core.Worker) error {
	if r.Catalog == nil || r.GitHub == nil {
		return nil
	}
	pools, err := r.Store.ListPools(ctx)
	if err != nil {
		return err
	}
	began := r.Now()
	elapsed := func() time.Duration { return r.Now().Sub(began) }
	inTime := func() bool { return ctx.Err() == nil && elapsed() <= exposureBudget-exposureAttemptTimeout }
	var public, wider []exposurePool
	var errs []error
	for checks, p := range r.poolsDueForExposureCheck(pools, workers) {
		if checks == exposureChecksPerPass || !inTime() || len(public)+len(wider) > 0 && elapsed() > exposureAttemptTimeout {
			break // Slow checks must leave time for the removals.
		}
		if err := r.checkExposure(ctx, &p); err != nil {
			errs = append(errs, err)
		}
		r.progressed()
		switch {
		case p.reason == "" || len(p.idle) == 0:
		case p.public:
			public = append(public, p)
		default:
			wider = append(wider, p)
		}
	}
	// Public access goes first. Pools of the same kind take turns, also across
	// passes, so that one with many runners, or with removals that fail, does
	// not hold up the others.
	removals := 0
	for _, queue := range [][]exposurePool{public, wider} {
		slices.SortStableFunc(queue, func(a, b exposurePool) int {
			return r.exposureChecks[a.ID].removal.Compare(r.exposureChecks[b.ID].removal)
		})
		for len(queue) > 0 && removals < exposureRemovalsPerPass && inTime() {
			p := queue[0]
			queue = queue[1:]
			if r.removalsHeld(p.Scope) {
				continue
			}
			w := p.idle[0]
			if p.idle = p.idle[1:]; len(p.idle) > 0 {
				queue = append(queue, p) // What is left waits for the next pass.
			}
			check := r.exposureChecks[p.ID]
			check.removal = r.Now()
			r.exposureChecks[p.ID] = check
			removals++
			if err := r.revokeRunner(ctx, w, p); err != nil {
				errs = append(errs, fmt.Errorf("remove runner of worker %s: %w", w.ID, err))
			}
			r.progressed()
		}
	}
	if inTime() {
		r.checkForkWorkflows(ctx, pools)
	}
	return errors.Join(errs...)
}

// removalsHeld reports whether GitHub asked to wait before the next request
// about this owner's runners.
func (r *Reconciler) removalsHeld(scope core.GitHubScope) bool {
	return r.Now().Before(r.removalHolds[strings.ToLower(scope.Owner)])
}

func (r *Reconciler) holdRemovals(scope core.GitHubScope, until time.Time) {
	if r.removalHolds == nil {
		r.removalHolds = map[string]time.Time{}
	}
	r.removalHolds[strings.ToLower(scope.Owner)] = until
}

// poolsDueForExposureCheck returns the most overdue pools first. Pools with
// public access and runners to remove alternate with the others, so that neither
// waits for the other.
func (r *Reconciler) poolsDueForExposureCheck(pools []core.RunnerPool, workers []core.Worker) []exposurePool {
	now := r.Now()
	if r.exposureChecks == nil {
		r.exposureChecks = map[string]exposureCheck{}
	}
	known := r.Exposure.Pools()
	var out []exposurePool
	for _, pool := range pools {
		if pool.EffectiveTrust() != core.TrustTrusted {
			continue // No provider starts workers for these.
		}
		p := exposurePool{RunnerPool: pool}
		for i := range workers {
			w := &workers[i]
			// A registration belongs to the scope it was created in.
			if w.PoolID != pool.ID || !sameScope(w.Scope, pool.Scope) || !registrationLive(*w) {
				continue
			}
			p.registered = true
			switch {
			case w.State == core.WorkerBusy:
			case now.Before(deregistrationDue(w)) || r.removalsHeld(pool.Scope):
				p.waiting = append(p.waiting, w)
			default:
				p.idle = append(p.idle, w)
			}
		}
		if !p.registered && (pool.ScaleSetDisabled || pool.GitHubInstallationID <= 0) {
			r.Exposure.SetPool(pool.ID, githubrunner.PoolExposure{Answered: true}) // Nothing to expose until it is connected again.
			delete(r.exposureChecks, pool.ID)
			continue
		}
		last, exposure := r.exposureChecks[pool.ID], known[pool.ID]
		every := exposureIdleInterval
		switch {
		case exposure.Removing() && len(p.idle) > 0 && !last.failed && !last.unclear:
			every = 0
		case p.registered || exposure.Removing() || len(exposure.Wider) > 0:
			every = exposureInterval
		}
		if !last.at.IsZero() {
			p.due = last.at.Add(every)
		}
		if !now.Before(p.due) {
			out = append(out, p)
		}
	}
	slices.SortStableFunc(out, func(a, b exposurePool) int {
		if a.registered != b.registered && a.due.Equal(b.due) {
			if a.registered {
				return -1
			}
			return 1
		}
		return cmp.Or(a.due.Compare(b.due), cmp.Compare(a.ID, b.ID))
	})
	var public, others, mixed []exposurePool
	for _, p := range out {
		if len(known[p.ID].Public) > 0 && len(p.idle) > 0 {
			public = append(public, p)
		} else {
			others = append(others, p)
		}
	}
	for i := range max(len(public), len(others)) {
		mixed = append(mixed, public[min(i, len(public)):min(i+1, len(public))]...)
		mixed = append(mixed, others[min(i, len(others)):min(i+1, len(others))]...)
	}
	return mixed
}

func sameScope(a, b core.GitHubScope) bool {
	return a.Kind == b.Kind && strings.EqualFold(a.Owner, b.Owner) && strings.EqualFold(a.Repository, b.Repository)
}

// registrationLive reports whether the worker's runner can still be given a job
// or has one. Workers past that are deregistered by the regular cleanup.
func registrationLive(w core.Worker) bool {
	switch w.State {
	case core.WorkerProvisioning, core.WorkerStarting, core.WorkerRegistering, core.WorkerReady, core.WorkerBusy:
		return w.NeedsGitHubDeregistration() && w.HostLostAt.IsZero()
	}
	return false
}

// checkExposure asks GitHub about one pool. If the answer allows it, it sets why
// the pool's idle runners must be removed now.
func (r *Reconciler) checkExposure(ctx context.Context, p *exposurePool) error {
	callCtx, cancel := context.WithTimeout(ctx, exposureAttemptTimeout)
	defer cancel()
	last := r.exposureChecks[p.ID]
	posture, err := githubrunner.InspectPoolSecurity(callCtx, r.Catalog, p.RunnerPool)
	// What GitHub said about public access holds, whatever failed besides.
	failed := err != nil && len(posture.Exposed) == 0
	r.exposureChecks[p.ID] = exposureCheck{at: r.Now(), failed: failed, unclear: posture.Unclear && len(posture.Exposed) == 0, removal: last.removal}
	if failed {
		if last.failed {
			return nil // Already logged. The listener reports it too.
		}
		return fmt.Errorf("check who can use pool %s: %w", p.ID, err)
	}
	p.renamed = renamedScope(p.RunnerPool, posture.Repository)
	before := r.Exposure.Pools()[p.ID]
	next := before
	// An unclear answer must not end an incident, nor start or finish a wait.
	if !posture.Unclear {
		next = githubrunner.PoolExposure{Answered: true, Wider: make(map[string]time.Time, len(posture.Wider))}
		for _, reason := range posture.Wider {
			since, seen := before.Wider[reason]
			if !seen {
				since = r.Now()
			}
			next.Wider[reason] = since
			if r.Now().Sub(since) >= widerWait {
				next.Lasted = append(next.Lasted, reason)
				p.reason = next.Lasted[0]
			}
		}
	}
	if len(posture.Missing) > 0 {
		next.Missing = posture.Missing
	}
	if len(posture.Exposed) > 0 {
		next.Public, next.PublicSources = posture.Exposed, posture.PublicSources
		p.public, p.reason = true, posture.Exposed[0]
	}
	r.Exposure.SetPool(p.ID, next)
	if result := exposureResult(next); result != exposureResult(before) {
		detail := "GitHub no longer reports more access than the pool allows"
		if result != "cleared" {
			detail = strings.Join(slices.Concat(next.Public, posture.Wider), "; ")
		}
		_ = r.Store.AppendAudit(ctx, core.AuditEvent{Actor: "reconciler", Action: "pool_exposure", ResourceType: "pool", ResourceID: p.ID, Result: result, SafeDetail: truncate(detail)})
	}
	if p.public && len(before.Public) == 0 {
		return r.restartRemovals(ctx, p)
	}
	return nil
}

// renamedScope returns the current scope of a repository that GitHub identified as
// the pool's by its ID, if that is not the pool's own.
func renamedScope(p core.RunnerPool, repo *githubrunner.Repository) *core.GitHubScope {
	if repo == nil {
		return nil
	}
	name := p.Repositories()[0]
	owner, repository, _ := strings.Cut(repo.FullName, "/")
	if strings.EqualFold(repo.FullName, name) || repo.ID == 0 || repo.ID != p.RepositoryID(name) {
		return nil
	}
	return &core.GitHubScope{Kind: core.ScopeRepository, Owner: owner, Repository: repository}
}

func exposureResult(e githubrunner.PoolExposure) string {
	switch {
	case len(e.Public) > 0:
		return "public"
	case len(e.Lasted) > 0:
		return "wider_too_long"
	case len(e.Wider) > 0:
		return "wider_than_pool"
	}
	return "cleared"
}

// restartRemovals makes all idle runners due for removal. Attempts from before
// the pool became public must not delay it.
func (r *Reconciler) restartRemovals(ctx context.Context, p *exposurePool) error {
	var errs []error
	for _, w := range p.waiting {
		for range 3 {
			current, err := r.Store.GetWorker(ctx, w.ID)
			if err != nil {
				errs = append(errs, err)
				break
			}
			*w = current
			if current.State == core.WorkerBusy || !registrationLive(current) || current.GitHubDeregistrationRetry == nil {
				break
			}
			next := current
			// What is known about a job stays.
			retry := *current.GitHubDeregistrationRetry
			retry.Attempts, retry.NextAttemptAt = 0, time.Time{}
			next.GitHubDeregistrationRetry = &retry
			saved, err := r.Store.UpdateWorkerIfUnchanged(ctx, current, next)
			if err != nil {
				errs = append(errs, err)
				break
			}
			if saved {
				*w = next
				break
			}
		}
		if w.State != core.WorkerBusy && registrationLive(*w) && !r.Now().Before(deregistrationDue(w)) {
			p.idle = append(p.idle, w)
		}
	}
	p.waiting = nil
	return errors.Join(errs...)
}

// removalWanted reports whether a live worker's failed removal is to be repeated
// because its pool is exposed.
func (r *Reconciler) removalWanted(w core.Worker) bool {
	return r.Exposure.Pools()[w.PoolID].Removing()
}

// revokeRunner makes one attempt. The registration goes first and the worker is
// stopped only once it is gone, because GitHub may assign a job at any moment
// and refuses to remove a runner that has one.
func (r *Reconciler) revokeRunner(ctx context.Context, w *core.Worker, p exposurePool) error {
	maxDelay := githubDeregistrationMaxDelay
	if p.public {
		maxDelay = publicRemovalRetry
	}
	claimed, err := r.claimGitHubDeregistration(ctx, w, r.Now(), true, maxDelay)
	if err != nil || claimed == nil {
		return err
	}
	*w = *claimed
	callCtx, cancel := context.WithTimeout(ctx, exposureAttemptTimeout)
	defer cancel()
	// A shutdown may end the requests, but not lose an answer.
	ctx = context.WithoutCancel(ctx)
	scope := w.Scope
	if p.renamed != nil {
		scope = *p.renamed // GitHub gives no token for the old name.
	}
	runner, err := r.GitHub.GetRunner(callCtx, scope, w.GitHubRunnerID)
	switch {
	case errors.Is(err, githubrunner.ErrNotFound) && r.Now().Sub(w.CreatedAt) < r.registrationGrace():
		err = errors.New("GitHub does not list the new runner yet")
	case err != nil:
	case runner.ID != w.GitHubRunnerID || runner.Name != w.RunnerName:
		err = errors.New("github runner identity mismatch")
	case runner.Busy:
		// The incident names it. Killing it is the operator's decision.
		_, err := r.recordRunner(ctx, w, runner, r.Now())
		return err
	default:
		err = r.GitHub.DeleteRunner(callCtx, scope, w.GitHubRunnerID)
	}
	if err != nil && !errors.Is(err, githubrunner.ErrNotFound) {
		if until := githubrunner.RateLimitRetryAt(err); !until.IsZero() {
			r.holdRemovals(w.Scope, until)
		}
		return errors.Join(err, r.finishGitHubDeregistration(ctx, *claimed, err))
	}
	return r.stopRevoked(ctx, w, *claimed, err == nil, p.reason)
}

// stopRevoked saves that the registration is gone together with the end of the
// worker, and then stops the worker. If the save fails, the next attempt finds
// no registration and ends here again.
func (r *Reconciler) stopRevoked(ctx context.Context, w *core.Worker, claimed core.Worker, removed bool, reason string) error {
	for range 3 {
		current, err := r.Store.GetWorker(ctx, claimed.ID)
		if err != nil {
			return err
		}
		if !sameGitHubAttempt(current, claimed) {
			return nil
		}
		if current.State == core.WorkerBusy || !registrationLive(current) {
			return r.finishGitHubDeregistration(ctx, claimed, nil) // It ends in its own way.
		}
		now := r.Now()
		next := current
		next.GitHubDeregistered = true
		next.GitHubDeregistrationRetry = nil
		next.UpdatedAt = now.UTC()
		if removed {
			if !current.HasJobEvidence() {
				next.JobResult = "idle-removed"
			}
			next.State = core.WorkerCompleted
			if next.CompletedAt.IsZero() {
				next.CompletedAt = now.UTC()
			}
		} else {
			// Someone else removed it, or it ran a job and unregistered itself.
			next.State = core.WorkerFailed
			next.FailureReason = core.RunnerGoneReason
			next.FailedAt = now.UTC()
		}
		saved, err := r.Store.UpdateWorkerIfUnchanged(ctx, current, next)
		if err != nil {
			return err
		}
		if !saved {
			continue
		}
		*w = next
		_ = r.Store.AppendAudit(ctx, core.AuditEvent{Actor: "reconciler", Action: "exposed_runner_removed", ResourceType: "worker", ResourceID: w.ID, Result: "ok",
			SafeDetail: truncate("GitHub registration is gone; stopping the worker: " + reason)})
		return r.reconcileTerminalWorker(ctx, w, now)
	}
	return nil
}

// checkForkWorkflows asks about one repository per pass, so that the warning on
// a pool costs little however many repositories there are.
func (r *Reconciler) checkForkWorkflows(ctx context.Context, pools []core.RunnerPool) {
	if _, ok := r.Catalog.(githubrunner.ForkWorkflowsCatalog); !ok || r.Exposure == nil {
		return
	}
	now := r.Now()
	checked := make(map[string]time.Time, len(r.forkChecks))
	next, found := "", false
	for _, p := range pools {
		if p.ScaleSetDisabled || p.GitHubInstallationID <= 0 || p.EffectiveTrust() != core.TrustTrusted {
			continue
		}
		for _, repository := range p.ServedRepositories() {
			key := strings.ToLower(repository)
			last := r.forkChecks[key]
			checked[key] = last
			if now.Sub(last) >= forkCheckInterval && (!found || last.Before(checked[next])) {
				next, found = key, true
			}
		}
	}
	r.forkChecks = checked // Forgets repositories that are no longer served.
	if !found {
		return
	}
	checked[next] = now
	owner, name, _ := strings.Cut(next, "/")
	callCtx, cancel := context.WithTimeout(ctx, exposureAttemptTimeout)
	defer cancel()
	r.Exposure.SetForkWorkflows(next, githubrunner.CheckForkWorkflows(callCtx, r.Catalog, owner, name))
	r.progressed()
}
