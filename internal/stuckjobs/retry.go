package stuckjobs

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/fleet"
	"github.com/eutelic/runnerhub/internal/githubrunner"
	"github.com/eutelic/runnerhub/internal/publicerr"
	"github.com/eutelic/runnerhub/internal/store"
)

// Fixed limits for retry mode. At most one new action starts per scan.
const (
	// settleTime is how long a listener must have been ready before a job is
	// called stuck. A new session may still be delivering its backlog. A host
	// that was woken gets the same time to be given the jobs that waited for it.
	settleTime = 10 * time.Minute
	// listenerFresh is the oldest usable listener report. Listeners report
	// every 10 seconds.
	listenerFresh = time.Minute
	// refreshCooldown separates session refreshes of one pool.
	refreshCooldown = time.Hour
	refreshTimeout  = 30 * time.Minute
	// rerunCooldown separates run retries in one repository.
	rerunCooldown = 20 * time.Minute
	cancelTimeout = 30 * time.Minute
	// rerunGrace is how long a re-run may wait before it counts as no help.
	rerunGrace = 15 * time.Minute

	followUpTimeout = 2 * time.Hour

	saveTimeout = 3 * time.Second
	// StopTimeout is how long Run may need to return once its context ends: a
	// request already sent finishes or is given up, and its result is saved.
	StopTimeout = githubrunner.RunActionStopGrace + saveTimeout + time.Second

	hourlyPerRepository = 2 // run retries
	hourlyFleet         = 4 // run retries and session refreshes

	// The circuit breaker opens on this many jobs stuck at once, or on this
	// many actions in a row that did not get a job running.
	breakerStuckJobs = 5
	breakerFailures  = 3
	breakerHold      = 6 * time.Hour
	stuckWindow      = 10 * time.Minute

	// actionRetention exceeds the 30 days in which GitHub allows re-runs.
	actionRetention = 35 * 24 * time.Hour
)

// States of a store.StuckJobAction.
const (
	statePending    = "requested"  // refresh or re-run accepted; watching for a result
	stateCancelling = "cancelling" // cancel is about to be sent; outcome not recorded
	stateCancelled  = "cancel_requested"
	stateRerunning  = "rerunning" // re-run is about to be sent; outcome not recorded

	// Final states.
	stateHelped      = "helped"
	stateUnhelpful   = "unhelpful"
	stateUnconfirmed = "unconfirmed" // the listener never reported a new session
	stateSuperseded  = "superseded"  // someone else changed the run
	stateRejected    = "rejected"    // GitHub refused, so nothing happened
	stateUnknown     = "unknown"     // the request may or may not have taken effect
	stateStopped     = "stopped"     // cancelled, but not safe to re-run
	stateOpen        = "open"        // circuit breaker
)

// RunControl is the GitHub API used by retry mode.
type RunControl interface {
	GetWorkflowRun(context.Context, core.GitHubScope, int64) (githubrunner.WorkflowRunMetadata, error)
	ListWorkflowJobsAttempt(context.Context, core.GitHubScope, int64, int) ([]githubrunner.WorkflowJob, error)
	GetRepositoryFile(ctx context.Context, scope core.GitHubScope, path, ref string) (githubrunner.RepositoryFile, error)
	CheckActionsWrite(context.Context, core.GitHubScope) error
	CancelWorkflowRun(context.Context, core.GitHubScope, int64) error
	RerunWorkflowRun(context.Context, core.GitHubScope, int64) error
}

// ListenerStatus is a pool's last scale-set listener report. ReadySince is zero
// unless the listener is ready.
type ListenerStatus struct {
	State      string
	UpdatedAt  time.Time
	ReadySince time.Time
}

// Listeners reports live listener and admission state.
type Listeners interface {
	StuckJobListener(poolID string) ListenerStatus
	// StuckJobWaitReason is the scheduler's explanation for unmet demand in
	// pool, or "none".
	StuckJobWaitReason(pool core.RunnerPool, pools []core.RunnerPool, hosts []core.Host, workers []core.Worker, now time.Time) string
}

// Retry lets the watchdog act on stuck jobs. It first asks the pool's listener
// for a new GitHub message session, which does not touch the workflow. Only if
// the job is still stuck afterwards, and its repository is listed, does it
// cancel and re-run the workflow run.
type Retry struct {
	GitHub        RunControl
	Actions       store.StuckJobStore
	Listeners     Listeners
	Repositories  map[string]bool
	RetriesPerRun int
}

// retryStuck follows up earlier actions and then starts at most one new one.
// New actions need a complete scan: a failed read means GitHub's state is
// uncertain.
func (w *Watchdog) retryStuck(ctx context.Context, findings []Finding, scanComplete bool) error {
	if w.now().Before(w.pausedUntil) {
		return nil
	}
	actions, err := w.actions(ctx)
	if err != nil {
		return err
	}
	var errs []error
	for i := range actions {
		if err := ctx.Err(); err != nil {
			return err // Stopping: start nothing that StopTimeout doesn't cover.
		}
		if err := w.resume(ctx, &actions[i]); err != nil {
			errs = append(errs, w.pauseOnRateLimit(fmt.Errorf("follow up %s: %w", actions[i].ID, err)))
			if w.now().Before(w.pausedUntil) {
				break
			}
		}
	}
	if !scanComplete || len(errs) > 0 {
		return errors.Join(errs...)
	}
	if err := w.prune(ctx, actions); err != nil {
		return err
	}
	open, err := w.breakerOpen(ctx, actions)
	if err != nil {
		return err
	}
	sort.Slice(findings, func(i, j int) bool { return findings[i].Job.JobID < findings[j].Job.JobID })
	for _, f := range findings {
		reason := "circuit breaker is open"
		if !open {
			var acted bool
			if acted, reason, err = w.consider(ctx, f, actions); err != nil {
				return w.pauseOnRateLimit(fmt.Errorf("%s run %d: %w", f.Repo, f.Job.RunID, err))
			}
			if acted {
				return nil
			}
		}
		if err := w.auditSkip(ctx, f, reason); err != nil {
			return err
		}
	}
	return nil
}

func (w *Watchdog) pauseOnRateLimit(err error) error {
	if at := githubrunner.RateLimitRetryAt(err); !at.IsZero() {
		w.pausedUntil = at
	}
	return err
}

// actions returns the recorded actions in the order they were claimed. Dates in
// the future would block new actions once more when the clock gets there, so they
// are corrected and saved.
func (w *Watchdog) actions(ctx context.Context) ([]store.StuckJobAction, error) {
	actions, err := w.Retry.Actions.ListStuckJobActions(ctx)
	if err != nil {
		return nil, err
	}
	now := w.now().UTC()
	listened, err := store.ListenedFor(ctx, w.Retry.Actions, now)
	if err != nil {
		listened = 0 // They then count as written just now.
	}
	for i := range actions {
		a := &actions[i]
		if !store.CorrectDates(now, listened, &a.ClockCheckedAt, &a.UncorrectedAt, &a.CreatedAt, &a.UpdatedAt) {
			continue
		}
		if a.Kind == store.StuckJobBreaker {
			a.ExpiresAt = a.CreatedAt.Add(breakerHold)
		}
		if err := w.Retry.Actions.UpdateStuckJobAction(ctx, *a); err != nil {
			return nil, fmt.Errorf("correct the dates of %s: %w", a.ID, err)
		}
	}
	return actions, nil
}

// consider decides what to do about one stuck job and does it. When it does
// not act, the reason says why.
func (w *Watchdog) consider(ctx context.Context, f Finding, actions []store.StuckJobAction) (bool, string, error) {
	hourAgo := w.now().Add(-time.Hour)
	if count(actions, func(a store.StuckJobAction) bool {
		return a.Kind != store.StuckJobBreaker && a.CreatedAt.After(hourAgo)
	}) >= hourlyFleet {
		return false, "fleet-wide hourly limit reached", nil
	}
	refresh, ok := lastRefresh(actions, f.PoolID)
	covered := ok && refresh.CreatedAt.After(f.Job.QueuedAt)
	switch {
	case covered && refresh.State == statePending:
		return false, "waiting to see whether the new listener session helps", nil
	case covered && refresh.State == stateUnhelpful:
		return w.considerRerun(ctx, f, actions)
	case slices.ContainsFunc(actions, func(a store.StuckJobAction) bool {
		return a.Kind == store.StuckJobRefresh && a.JobID == f.Job.JobID
	}):
		return false, "already refreshed the listener session for this job, without a confirmed new session", nil
	case ok && w.now().Sub(refresh.CreatedAt) < refreshCooldown:
		return false, "the pool's listener session was refreshed less than an hour ago", nil
	}
	return w.refresh(ctx, f)
}

// refresh asks the pool's listener to reopen its message session. The stored
// action is the request: the listener configuration carries its ID.
func (w *Watchdog) refresh(ctx context.Context, f Finding) (bool, string, error) {
	// Check locally first, so that an ordinary wait costs no GitHub requests.
	if reason, err := w.localBlock(ctx, f, []Job{f.Job}); err != nil || reason != "" {
		return false, reason, err
	}
	_, jobs, reason, err := w.freshRun(ctx, f)
	if err != nil || reason != "" {
		return false, reason, err
	}
	job, reason := queuedJob(f, jobs)
	if reason != "" {
		return false, reason, nil
	}
	if reason, err := w.localBlock(ctx, f, []Job{job}); err != nil || reason != "" {
		return false, reason, err
	}
	now := w.now().UTC()
	a := newAction(store.StuckJobRefresh, statePending, f, now)
	a.ID = "refresh/" + f.PoolID + "/" + strconv.FormatInt(now.UnixNano(), 10)
	a.Detail = "asked the listener for a new GitHub session"
	claimed, err := w.Retry.Actions.ClaimStuckJobAction(ctx, a)
	if err != nil || !claimed {
		return false, "another process already recorded this action", err
	}
	return true, "", w.auditAction(ctx, a)
}

// considerRerun cancels a run so that it can be re-run once it has stopped.
// GitHub only offers this for the whole run, so every job in it must be stuck.
// Checks that need no GitHub request come first.
func (w *Watchdog) considerRerun(ctx context.Context, f Finding, actions []store.StuckJobAction) (bool, string, error) {
	if reason := w.rerunLimit(f, actions); reason != "" {
		return false, reason, nil
	}
	if reason := w.blockedReason(f); reason != "" {
		return false, reason, nil
	}
	if reason, err := w.localBlock(ctx, f, []Job{f.Job}); err != nil || reason != "" {
		return false, reason, err
	}
	b, err := w.runBlock(ctx, f)
	if err != nil {
		return false, "", err
	}
	if b.reason != "" {
		w.remember(f, b)
		return false, b.reason, nil
	}
	return w.cancel(ctx, repoScope(f.Repo), f)
}

// runBlock asks GitHub whether the run may be cancelled now.
func (w *Watchdog) runBlock(ctx context.Context, f Finding) (block, error) {
	run, _, b, err := w.stuckRun(ctx, f)
	if err != nil || b.reason != "" {
		return b, err
	}
	scope := repoScope(f.Repo)
	if b, err := w.workflowBlock(ctx, scope, run); err != nil || b.reason != "" {
		return b, err
	}
	if err := w.Retry.GitHub.CheckActionsWrite(ctx, scope); err != nil {
		switch {
		case !githubrunner.RateLimitRetryAt(err).IsZero():
			return block{}, err
		case githubrunner.ActionsWriteDenied(err):
			return repositoryBlock("the GitHub App does not have the optional Actions: write permission, so RunnerHub can only report this job"), nil
		}
		return changingBlock("RunnerHub could not get a GitHub token to cancel the run; checking again later"), nil
	}
	// Read the run again as late as possible, then RunnerHub's own state.
	_, waiting, b, err := w.stuckRun(ctx, f)
	if err != nil || b.reason != "" {
		return b, err
	}
	reason, err := w.localBlock(ctx, f, waiting)
	return changingBlock(reason), err
}

// stuckRun reads the run and returns its queued jobs, or why it must be left
// alone.
func (w *Watchdog) stuckRun(ctx context.Context, f Finding) (githubrunner.WorkflowRunMetadata, []Job, block, error) {
	run, jobs, reason, err := w.freshRun(ctx, f)
	if err != nil || reason != "" {
		return run, nil, changingBlock(reason), err
	}
	waiting, reason := unstartedJobs(f, jobs)
	switch {
	case slices.ContainsFunc(jobs, started):
		return run, nil, attemptBlock(reason), nil // A started job never becomes unstarted.
	case reason != "":
		return run, nil, changingBlock(reason), nil
	case run.Status != "queued":
		return run, nil, changingBlock("the run is not simply queued (status " + run.Status + ")"), nil
	}
	return run, waiting, block{}, nil
}

func (w *Watchdog) rerunLimit(f Finding, actions []store.StuckJobAction) string {
	if !w.Retry.Repositories[f.Repo] {
		return "a new listener session did not help, and the repository is not in RUNNERHUB_STUCK_JOB_RETRY_REPOSITORIES"
	}
	ofRun, lastHour := 0, 0
	for _, a := range actions {
		if a.Kind != store.StuckJobRerun || a.Repo != f.Repo {
			continue
		}
		if a.RunID == f.Job.RunID {
			ofRun++
		}
		if w.now().Sub(a.CreatedAt) < time.Hour {
			lastHour++
		}
		if w.now().Sub(a.CreatedAt) < rerunCooldown {
			return "another run in this repository was retried recently"
		}
	}
	switch {
	case ofRun >= w.Retry.RetriesPerRun:
		return "the run already had its automatic retries"
	case f.Job.Attempt != ofRun+1:
		// An attempt RunnerHub did not start may have run some jobs before.
		return "the run was already re-run by someone else"
	case lastHour >= hourlyPerRepository:
		return "hourly limit for this repository reached"
	}
	return ""
}

func (w *Watchdog) cancel(ctx context.Context, scope core.GitHubScope, f Finding) (bool, string, error) {
	a := newAction(store.StuckJobRerun, stateCancelling, f, w.now().UTC())
	a.ID = fmt.Sprintf("run/%s/%d/%d", f.Repo, f.Job.RunID, f.Job.Attempt)
	a.Detail = "a new listener session did not help; cancelling the run so it can be re-run"
	claimed, err := w.Retry.Actions.ClaimStuckJobAction(ctx, a)
	if err != nil || !claimed {
		return false, "another process already recorded this action", err
	}
	if err := w.auditAction(ctx, a); err != nil {
		// Nothing was sent. Without an audit trail, do not act.
		return true, "", errors.Join(err, w.finish(ctx, &a, stateRejected, "not sent: the audit event could not be written"))
	}
	err = w.Retry.GitHub.CancelWorkflowRun(ctx, scope, a.RunID)
	switch {
	case err == nil:
		return true, "", w.finish(ctx, &a, stateCancelled, "GitHub accepted the cancellation; waiting for the run to stop")
	case rejected(err):
		return true, "", w.keepRateLimit(err, w.finish(ctx, &a, stateRejected, "GitHub refused to cancel the run: "+failure(a, err)))
	default:
		return true, "", w.finish(ctx, &a, stateUnknown, "the cancellation may have happened: "+failure(a, err)+". Check the run and re-run it yourself if it was cancelled")
	}
}

// resume follows up an unfinished action, giving up when GitHub's state stays
// unreadable, so one broken repository cannot block the watchdog forever.
func (w *Watchdog) resume(ctx context.Context, a *store.StuckJobAction) error {
	err := w.followUp(ctx, a)
	if err == nil || ctx.Err() != nil || !githubrunner.RateLimitRetryAt(err).IsZero() || w.now().Sub(a.UpdatedAt) < followUpTimeout {
		return err
	}
	return w.finish(ctx, a, stateUnknown, "gave up following this action: "+failure(*a, err)+". If RunnerHub cancelled the run, re-run it yourself if needed")
}

// failure is the reason for err inside a longer sentence.
func failure(a store.StuckJobAction, err error) string {
	return strings.TrimSuffix(publicerr.Reason("stuck-job action "+a.ID, err), ".")
}

// followUp never repeats a request whose outcome is unknown.
func (w *Watchdog) followUp(ctx context.Context, a *store.StuckJobAction) error {
	switch {
	case a.Kind == store.StuckJobRefresh && a.State == statePending:
		return w.checkRefresh(ctx, a)
	case a.Kind != store.StuckJobRerun:
		return nil
	}
	switch a.State {
	case stateCancelling:
		return w.finish(ctx, a, stateUnknown, "RunnerHub stopped while asking GitHub to cancel the run. Check the run and re-run it yourself if it was cancelled")
	case stateCancelled:
		return w.rerunCancelled(ctx, a)
	case stateRerunning:
		return w.checkRerunSent(ctx, a)
	case statePending:
		return w.checkRerun(ctx, a)
	}
	return nil
}

func (w *Watchdog) checkRefresh(ctx context.Context, a *store.StuckJobAction) error {
	jobs, err := w.Retry.GitHub.ListWorkflowJobsAttempt(ctx, repoScope(a.Repo), a.RunID, a.Attempt)
	if errors.Is(err, githubrunner.ErrNotFound) {
		return w.finish(ctx, a, stateSuperseded, "the run no longer exists")
	}
	if err != nil {
		return err
	}
	i := slices.IndexFunc(jobs, func(j githubrunner.WorkflowJob) bool { return j.ID == a.JobID })
	switch {
	case i < 0:
		return w.finish(ctx, a, stateSuperseded, "the job no longer exists")
	case started(jobs[i]):
		return w.finish(ctx, a, stateHelped, "the job started after the new listener session")
	case jobs[i].Status == "completed":
		return w.finish(ctx, a, stateSuperseded, "the job ended without running")
	}
	listener := w.Retry.Listeners.StuckJobListener(a.PoolID)
	if listener.ReadySince.After(a.CreatedAt) && w.now().Sub(listener.ReadySince) >= settleTime {
		return w.finish(ctx, a, stateUnhelpful, "the job is still queued after a new listener session")
	}
	if w.now().Sub(a.CreatedAt) > refreshTimeout {
		return w.finish(ctx, a, stateUnconfirmed, "the listener did not settle on a new session in time")
	}
	return nil
}

// rerunCancelled re-runs a run that RunnerHub cancelled, once it has stopped
// and it is certain that none of its jobs ran.
func (w *Watchdog) rerunCancelled(ctx context.Context, a *store.StuckJobAction) error {
	const manual = ". RunnerHub cancelled this run and will not re-run it; re-run it yourself if needed"
	if !w.Retry.Repositories[a.Repo] {
		return w.finish(ctx, a, stateStopped, "the repository is no longer allowed to be retried"+manual)
	}
	scope := repoScope(a.Repo)
	run, err := w.Retry.GitHub.GetWorkflowRun(ctx, scope, a.RunID)
	if errors.Is(err, githubrunner.ErrNotFound) {
		return w.finish(ctx, a, stateSuperseded, "the run no longer exists")
	}
	if err != nil {
		return err
	}
	switch {
	case run.Attempt != a.Attempt:
		return w.finish(ctx, a, stateSuperseded, "someone else re-ran the run")
	case run.Status != "completed":
		if w.now().Sub(a.UpdatedAt) > cancelTimeout {
			return w.finish(ctx, a, stateStopped, "the run did not stop after it was cancelled"+manual)
		}
		return nil
	case run.Conclusion != "cancelled":
		return w.finish(ctx, a, stateSuperseded, "the run finished as "+run.Conclusion+" instead of being cancelled")
	}
	jobs, err := w.Retry.GitHub.ListWorkflowJobsAttempt(ctx, scope, a.RunID, a.Attempt)
	if err != nil {
		return err // If the run was just deleted, the next scan sees that.
	}
	if len(jobs) == 0 || slices.ContainsFunc(jobs, started) {
		return w.finish(ctx, a, stateStopped, "a job may have started before the cancellation took effect"+manual)
	}
	if err := ctx.Err(); err != nil {
		return err // Shutting down: the next process sends the re-run.
	}
	if err := w.finish(ctx, a, stateRerunning, "the run stopped before any job started; re-running it"); err != nil {
		return err
	}
	err = w.Retry.GitHub.RerunWorkflowRun(ctx, scope, a.RunID)
	switch {
	case err == nil:
		return w.finish(ctx, a, statePending, "GitHub accepted the re-run")
	case rejected(err) && ctx.Err() != nil:
		return w.finish(ctx, a, stateCancelled, "RunnerHub stopped before sending the re-run; trying again after it starts")
	case !githubrunner.RateLimitRetryAt(err).IsZero() && rejected(err):
		// Refused outright, so it is safe to send again later.
		return w.keepRateLimit(err, w.finish(ctx, a, stateCancelled, "GitHub rate limited the re-run; trying again later"))
	case rejected(err):
		return w.finish(ctx, a, stateStopped, "GitHub refused the re-run: "+failure(*a, err)+manual)
	default:
		// Leave the state as rerunning: checkRerunSent looks for a new attempt.
		return w.auditResult(ctx, *a, stateUnknown, "the re-run may have happened: "+failure(*a, err))
	}
}

func (w *Watchdog) checkRerunSent(ctx context.Context, a *store.StuckJobAction) error {
	run, err := w.Retry.GitHub.GetWorkflowRun(ctx, repoScope(a.Repo), a.RunID)
	if errors.Is(err, githubrunner.ErrNotFound) {
		return w.finish(ctx, a, stateSuperseded, "the run no longer exists")
	}
	if err != nil {
		return err
	}
	if run.Attempt > a.Attempt {
		return w.finish(ctx, a, statePending, "GitHub started a new attempt")
	}
	if w.now().Sub(a.UpdatedAt) > rerunGrace {
		return w.finish(ctx, a, stateUnknown, "no new attempt appeared after the re-run request. RunnerHub cancelled this run; re-run it yourself if needed")
	}
	return nil
}

func (w *Watchdog) checkRerun(ctx context.Context, a *store.StuckJobAction) error {
	scope := repoScope(a.Repo)
	jobs, err := w.Retry.GitHub.ListWorkflowJobsAttempt(ctx, scope, a.RunID, a.Attempt+1)
	if errors.Is(err, githubrunner.ErrNotFound) {
		// Either the new attempt is not visible yet, or the run was deleted.
		if _, err = w.Retry.GitHub.GetWorkflowRun(ctx, scope, a.RunID); errors.Is(err, githubrunner.ErrNotFound) {
			return w.finish(ctx, a, stateSuperseded, "the run no longer exists")
		}
	}
	if err != nil {
		return err
	}
	switch {
	case slices.ContainsFunc(jobs, started):
		return w.finish(ctx, a, stateHelped, "the re-run is running")
	case len(jobs) > 0 && !slices.ContainsFunc(jobs, func(j githubrunner.WorkflowJob) bool { return j.Status != "completed" }):
		return w.finish(ctx, a, stateSuperseded, "the re-run ended without running")
	case w.now().Sub(a.UpdatedAt) > rerunGrace:
		return w.finish(ctx, a, stateUnhelpful, "the re-run is still queued")
	}
	return nil
}

// breakerOpen reports whether actions are suspended, opening the breaker when
// many jobs are stuck at once or recent actions did not help. Both suggest an
// outage, which retries would only make worse.
func (w *Watchdog) breakerOpen(ctx context.Context, actions []store.StuckJobAction) (bool, error) {
	since := w.now().Add(-actionRetention) // prune can be late.
	for _, a := range actions {
		if a.Kind != store.StuckJobBreaker {
			continue
		}
		if w.now().Before(a.ExpiresAt) {
			return true, nil
		}
		if a.CreatedAt.After(since) {
			since = a.CreatedAt
		}
	}
	stuck := 0
	for _, seen := range w.reported {
		if w.now().Sub(seen) < stuckWindow {
			stuck++
		}
	}
	failures := failuresInARow(actions, since)
	var detail string
	switch {
	case stuck >= breakerStuckJobs:
		detail = fmt.Sprintf("%d jobs are stuck at once", stuck)
	case failures >= breakerFailures:
		detail = fmt.Sprintf("the last %d actions did not get a job running", failures)
	default:
		return false, nil
	}
	now := w.now().UTC()
	a := store.StuckJobAction{
		ID: "breaker/" + strconv.FormatInt(now.UnixNano(), 10), Kind: store.StuckJobBreaker, State: stateOpen,
		Detail:    detail + "; not acting until " + now.Add(breakerHold).Format(time.RFC3339),
		CreatedAt: now, UpdatedAt: now, ExpiresAt: now.Add(breakerHold),
	}
	if _, err := w.Retry.Actions.ClaimStuckJobAction(ctx, a); err != nil {
		return true, err
	}
	return true, w.auditAction(ctx, a)
}

func failuresInARow(actions []store.StuckJobAction, since time.Time) int {
	done := slices.Clone(actions)
	sort.SliceStable(done, func(i, j int) bool { return done[i].UpdatedAt.After(done[j].UpdatedAt) })
	n := 0
	for _, a := range done {
		if !a.UpdatedAt.After(since) {
			break
		}
		switch a.State {
		case stateHelped:
			return n
		case stateUnhelpful, stateUnconfirmed, stateRejected, stateUnknown, stateStopped:
			n++
		}
	}
	return n
}

// prune drops old records. The newest refresh of each pool stays, because the
// listener configuration still carries its ID. Nothing is dropped while the clock
// is not trusted, or a run could get more automatic retries than allowed.
func (w *Watchdog) prune(ctx context.Context, actions []store.StuckJobAction) error {
	now := w.now()
	if listened, err := store.ListenedFor(ctx, w.Retry.Actions, now); err != nil || listened < store.CleanupListening {
		return nil
	}
	for _, a := range actions {
		if now.Sub(a.UpdatedAt) < actionRetention || now.Sub(a.UncorrectedAt) < actionRetention {
			continue
		}
		if last, ok := lastRefresh(actions, a.PoolID); ok && last.ID == a.ID {
			continue
		}
		if err := w.Retry.Actions.DeleteStuckJobAction(ctx, a.ID); err != nil {
			return err
		}
	}
	return nil
}

// finish stores a new state, then audits it. It uses its own deadline so that
// a shutdown does not lose the outcome of a request already sent.
func (w *Watchdog) finish(ctx context.Context, a *store.StuckJobAction, state, detail string) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), saveTimeout)
	defer cancel()
	next := *a
	next.State, next.Detail, next.UpdatedAt = state, truncate(detail), w.now().UTC()
	if err := w.Retry.Actions.UpdateStuckJobAction(ctx, next); err != nil {
		return fmt.Errorf("record %s: %w", state, err)
	}
	*a = next
	return w.auditAction(ctx, *a)
}

// keepRateLimit returns err only when it is a rate limit, so that the caller
// pauses scanning. Other refusals are already recorded.
func (w *Watchdog) keepRateLimit(err, saveErr error) error {
	if githubrunner.RateLimitRetryAt(err).IsZero() {
		return saveErr
	}
	return errors.Join(err, saveErr)
}

func (w *Watchdog) auditAction(ctx context.Context, a store.StuckJobAction) error {
	return w.auditResult(ctx, a, a.State, a.Detail)
}

func (w *Watchdog) auditResult(ctx context.Context, a store.StuckJobAction, result, detail string) error {
	e := core.AuditEvent{Actor: actor, Action: "stuck_job_" + a.Kind, ResourceType: "system", ResourceID: a.ID, Result: result, SafeDetail: truncate(detail)}
	if a.Kind != store.StuckJobBreaker {
		e.ResourceType, e.ResourceID = "workflow_job", a.Repo+"#"+strconv.FormatInt(a.JobID, 10)
		e.SafeDetail = truncate(fmt.Sprintf("%s run %d attempt %d in pool %s: %s", a.Repo, a.RunID, a.Attempt, a.PoolID, detail))
	}
	return w.Store.AppendAudit(ctx, e)
}

// auditSkip records why nothing was done, once per job and reason.
func (w *Watchdog) auditSkip(ctx context.Context, f Finding, reason string) error {
	if w.skipped[f.Job.JobID] == reason {
		return nil
	}
	a := newAction("decision", "not_acted", f, w.now())
	if err := w.auditResult(ctx, a, a.State, reason); err != nil {
		return err
	}
	w.skipped[f.Job.JobID] = reason
	return nil
}

func newAction(kind, state string, f Finding, now time.Time) store.StuckJobAction {
	return store.StuckJobAction{
		Kind: kind, State: state, Repo: f.Repo, PoolID: f.PoolID,
		RunID: f.Job.RunID, Attempt: f.Job.Attempt, JobID: f.Job.JobID, CreatedAt: now, UpdatedAt: now,
	}
}

func lastRefresh(actions []store.StuckJobAction, poolID string) (store.StuckJobAction, bool) {
	for _, a := range slices.Backward(actions) {
		if a.Kind == store.StuckJobRefresh && a.PoolID == poolID {
			return a, true
		}
	}
	return store.StuckJobAction{}, false
}

func count(actions []store.StuckJobAction, match func(store.StuckJobAction) bool) int {
	n := 0
	for _, a := range actions {
		if match(a) {
			n++
		}
	}
	return n
}

func rejected(err error) bool {
	var refusal *githubrunner.RunActionRejected
	return errors.As(err, &refusal)
}

// localBlock re-reads RunnerHub's own state and returns why the jobs should be
// left alone, or "" if each one is stuck in the finding's pool.
func (w *Watchdog) localBlock(ctx context.Context, f Finding, jobs []Job) (string, error) {
	maintenance, err := w.Store.GetMaintenance(ctx)
	if err != nil {
		return "", err
	}
	if maintenance.Paused {
		return "maintenance is pausing new workers", nil
	}
	pools, err := w.Store.ListPools(ctx)
	if err != nil {
		return "", err
	}
	hosts, workers, err := w.Store.PlacementSnapshot(ctx)
	if err != nil {
		return "", err
	}
	now := w.now()
	candidates := poolsByRepo(pools)[f.Repo]
	hosts, refused, err := w.withoutRefusedRunners(ctx, hosts, candidates, now)
	if err != nil {
		return "", err
	}
	for _, job := range jobs {
		if servedByAny(job, refused) {
			return "GitHub refuses the pool's runner version", nil
		}
		if _, stuck := evaluateJob(job, f.Repo, candidates, hosts, workers, now, w.Policy); !stuck {
			return "a job in the run is being handled or is waiting normally", nil
		}
		if reason := onlyPool(job, f.PoolID, candidates); reason != "" {
			return reason, nil
		}
	}
	i := slices.IndexFunc(candidates, func(p core.RunnerPool) bool { return p.ID == f.PoolID })
	if i < 0 {
		return "the pool is no longer available", nil
	}
	pool := candidates[i]
	if health := fleet.PoolHealth(pool, hosts, workers, now); !health.Healthy || health.CapacityLimit <= health.ActiveWorkers {
		return "the pool is at its limit or has no healthy host with room", nil
	}
	if wait := w.Retry.Listeners.StuckJobWaitReason(pool, pools, hosts, workers, now); wait != "none" {
		return "the scheduler reports an ordinary wait: " + wait, nil
	}
	return listenerBlock(w.Retry.Listeners.StuckJobListener(pool.ID), now), nil
}

func listenerBlock(l ListenerStatus, now time.Time) string {
	switch {
	case l.UpdatedAt.IsZero() || now.Sub(l.UpdatedAt) > listenerFresh:
		return "the listener's state is unknown or out of date"
	case l.State != "ready" || l.ReadySince.IsZero():
		return "the listener is not ready"
	case now.Sub(l.ReadySince) < settleTime:
		return "the listener connected recently and may still pick up the job"
	}
	return ""
}

// onlyPool requires the job to be served by this pool alone, through labels
// its scale set really registers.
func onlyPool(job Job, poolID string, pools []core.RunnerPool) string {
	for _, p := range pools {
		registered := p.Labels
		if len(registered) == 0 {
			registered = []string{p.ScaleSetName}
		}
		switch serves := labelsServable(job.Labels, registered); {
		case p.ID == poolID && !serves:
			return "the pool's scale set does not register the job's labels"
		case p.ID != poolID && labelsServable(job.Labels, append([]string{p.ScaleSetName}, p.Labels...)):
			return "more than one pool can serve the job"
		}
	}
	return ""
}
