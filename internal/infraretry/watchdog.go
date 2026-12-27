// Package infraretry re-runs a GitHub Actions job that failed because
// RunnerHub's own infrastructure failed underneath it: the host went offline,
// or the worker was lost or removed while the job was running.
//
// Acting needs two independent records that agree: RunnerHub's evidence that it
// lost the worker (see lossOf), and GitHub's record of a job that was cut off
// rather than one that failed (see judge).
package infraretry

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/githubrunner"
	"github.com/eutelic/runnerhub/internal/publicerr"
	"github.com/eutelic/runnerhub/internal/store"
)

const actor = store.InfraRetryActor

// Interval is short enough to notice a host that is offline only briefly. A
// scan without losses makes no GitHub requests.
const Interval = 30 * time.Second

// Fixed limits.
const (
	// hostQuiet is how long a host must be silent. The host is already marked
	// offline by then.
	hostQuiet = time.Minute
	// maxGap is the longest normal time between two uses of the clock. After a
	// longer one, RunnerHub was suspended and could not hear its hosts.
	maxGap = 45 * time.Second
	// After repeatedResets resets in a row, the audit log says once per
	// resetNoteInterval that no host can be recorded as lost.
	repeatedResets    = 5
	resetNoteInterval = 6 * time.Hour
	// hostBackGrace is how long a returned host may take to report that a worker
	// is gone.
	hostBackGrace = 2 * time.Minute
	// lossWindow is how far back deleted workers are searched for losses.
	lossWindow = time.Hour
	// settleTime lets late reports from the host arrive, such as an OOM kill.
	settleTime = 2 * time.Minute
	// checkInterval separates GitHub reads about one loss.
	checkInterval = 2 * time.Minute
	// maxFailureAge is the oldest failure that is still re-run, and maxLossAge
	// is how long GitHub may take to report one.
	maxFailureAge = 2 * time.Hour
	maxLossAge    = 6 * time.Hour

	hourlyPerRepository = 2
	hourlyFleet         = 4

	saveTimeout = 3 * time.Second
	// retention exceeds the 30 days in which GitHub allows re-runs.
	retention = 35 * 24 * time.Hour
)

// States of a store.InfraRetry.
const (
	stateWatching = "watching" // loss: no decision yet

	// Final states of a loss.
	stateSkipped    = "skipped"
	stateWouldRerun = "would_rerun" // dry-run
	stateHandled    = "handled"     // see the run's rerun record

	stateSending = "sending" // rerun: about to be sent; outcome not recorded

	// Final states of a rerun.
	stateRequested = "rerun_requested" // GitHub accepted it
	stateRejected  = "rejected"        // GitHub refused, so nothing happened
	stateUnknown   = "unknown"         // it may or may not have taken effect
)

// GitHub is the part of the GitHub API the watchdog uses.
type GitHub interface {
	GetWorkflowRun(context.Context, core.GitHubScope, int64) (githubrunner.WorkflowRunMetadata, error)
	ListWorkflowJobsAttempt(context.Context, core.GitHubScope, int64, int) ([]githubrunner.WorkflowJob, error)
	CheckActionsWrite(context.Context, core.GitHubScope) error
	RerunWorkflowJob(context.Context, core.GitHubScope, int64) error
}

// Store is the subset of the RunnerHub store the watchdog reads and writes.
type Store interface {
	store.InfraRetryStore
	ListHosts(context.Context) ([]core.Host, error)
	GetWorker(context.Context, string) (core.Worker, error)
	ListWorkersForWindow(context.Context, time.Time) ([]core.Worker, error)
	ListeningSince(context.Context, time.Time) (time.Time, error)
	ListStuckJobActions(context.Context) ([]store.StuckJobAction, error)
	AppendAudit(context.Context, core.AuditEvent) error
}

// Watchdog finds lost jobs and re-runs them. It is not safe for concurrent use;
// Run is the only intended caller of Once.
type Watchdog struct {
	Store  Store
	GitHub GitHub
	// DryRun records what would be re-run, for every repository.
	DryRun       bool
	Repositories map[string]bool // lower-case "owner/repo" that may be re-run
	Now          func() time.Time

	clockBack   bool                 // the clock was set back since the previous scan
	started     time.Time            // first scan of this process, or since it was last suspended
	lastNow     time.Time            // latest use of the clock
	scanStarted time.Time            // started, as the previous scan first saw it
	resets      int                  // scans in a row that found started changed
	clockBacks  int                  // how many of those followed a clock set back
	resetNoted  time.Time            // when that was last put in the audit log
	nextCheck   map[string]time.Time // loss ID -> next GitHub read
	pausedUntil time.Time            // GitHub rate-limit retry time
}

// Run scans every Interval until ctx is cancelled.
func (w *Watchdog) Run(ctx context.Context) error {
	t := time.NewTicker(Interval)
	defer t.Stop()
	for {
		if err := w.Once(ctx); err != nil && ctx.Err() == nil {
			_ = w.Store.AppendAudit(ctx, core.AuditEvent{Actor: actor, Action: "scan", ResourceType: "system", Result: "error", SafeDetail: truncate(publicerr.Reason("infrastructure retry scan", err))})
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-t.C:
		}
	}
}

// now also notices that the process was suspended, or that the clock was set
// back, and then counts host silence from the start again. The monotonic reading
// is dropped because it can stand still during a suspend.
func (w *Watchdog) now() time.Time {
	now := time.Now()
	if w.Now != nil {
		now = w.Now()
	}
	now = now.Round(0).UTC()
	if gap := now.Sub(w.lastNow); w.started.IsZero() || gap > maxGap || gap < 0 {
		w.started = now
		w.clockBack = w.clockBack || gap < 0
	}
	w.lastNow = now
	return now
}

// noteResets tells the operator when scans are always so slow or far apart, or
// the clock is set back so often, that host silence never counts, because the
// watchdog is then idle.
func (w *Watchdog) noteResets(ctx context.Context, now time.Time) error {
	changed := !w.scanStarted.IsZero() && !w.scanStarted.Equal(w.started)
	clockBack := w.clockBack
	w.scanStarted, w.clockBack = w.started, false
	if !changed {
		w.resets, w.clockBacks = 0, 0
		return nil
	}
	w.resets++
	if clockBack {
		w.clockBacks++
	}
	if w.resets < repeatedResets || !w.resetNoted.IsZero() && now.Sub(w.resetNoted) < resetNoteInterval {
		return nil
	}
	w.resetNoted = now
	detail := fmt.Sprintf("the last %d scans were each delayed by more than %s, so offline hosts are not treated as lost. Check whether RunnerHub is overloaded or often suspended", w.resets, maxGap)
	switch {
	case w.clockBacks == w.resets:
		detail = fmt.Sprintf("the system clock was set back before each of the last %d scans, so offline hosts are not treated as lost. Check the time synchronization of the machine that runs RunnerHub", w.resets)
	case w.clockBacks > 0:
		detail = fmt.Sprintf("of the last %d scans, %d followed a system clock that was set back and the others were delayed by more than %s, so offline hosts are not treated as lost. Check the time synchronization of the machine that runs RunnerHub, and whether it is overloaded or often suspended", w.resets, w.clockBacks, maxGap)
	}
	return w.Store.AppendAudit(ctx, core.AuditEvent{Actor: actor, Action: "scan", ResourceType: "system", Result: "delayed", SafeDetail: detail})
}

// Once records new losses, then decides about the recorded ones. It sends at
// most one re-run.
func (w *Watchdog) Once(ctx context.Context) error {
	if w.nextCheck == nil {
		w.nextCheck = map[string]time.Time{}
	}
	now := w.now() // before the hosts are read, so that no later report predates a loss
	if err := w.noteResets(ctx, now); err != nil {
		return err
	}
	records, err := w.Store.ListInfraRetries(ctx)
	if err != nil {
		return err
	}
	if err := w.settleOld(ctx, records); err != nil {
		return err
	}
	hosts, err := w.hosts(ctx)
	if err != nil {
		return err
	}
	if err := w.observe(ctx, records, hosts, now); err != nil {
		return err
	}
	if records, err = w.Store.ListInfraRetries(ctx); err != nil {
		return err
	}
	var errs []error
	for _, l := range records {
		if l.Kind != store.InfraRetryLoss || l.State != stateWatching {
			continue
		}
		if err := ctx.Err(); err != nil {
			return err // Stopping: start nothing that a shutdown doesn't wait for.
		}
		acted, err := w.decide(ctx, l, records)
		if err != nil {
			errs = append(errs, fmt.Errorf("worker %s: %w", l.WorkerID, err))
		}
		if acted {
			break
		}
	}
	return errors.Join(errs...)
}

// settleOld corrects dates in the future, closes re-runs that a stopped process
// was sending, and drops expired records. An interrupted request is never
// repeated. Records don't expire while the clock is not trusted, or their runs
// could be re-run once more.
func (w *Watchdog) settleOld(ctx context.Context, records []store.InfraRetry) error {
	now := w.now()
	listened, err := store.ListenedFor(ctx, w.Store, now)
	if err != nil {
		listened = 0 // observe reports it.
	}
	for _, r := range records {
		if store.CorrectDates(now, listened, &r.ClockCheckedAt, &r.UncorrectedAt, &r.UpdatedAt) {
			if err := w.Store.UpdateInfraRetry(ctx, r); err != nil {
				return err
			}
		}
		switch {
		case r.State == stateSending:
			if err := w.finish(ctx, r, stateUnknown, "RunnerHub stopped while asking GitHub to re-run the job. Check the run and re-run it yourself if needed"); err != nil {
				return err
			}
		case r.State != stateWatching && listened >= store.CleanupListening && now.Sub(r.UpdatedAt) > retention && now.Sub(r.UncorrectedAt) > retention:
			if err := w.Store.DeleteInfraRetry(ctx, r.ID); err != nil {
				return err
			}
		}
	}
	return nil
}

func (w *Watchdog) hosts(ctx context.Context) (map[string]core.Host, error) {
	hosts, err := w.Store.ListHosts(ctx)
	if err != nil {
		return nil, err
	}
	byID := make(map[string]core.Host, len(hosts))
	for _, h := range hosts {
		byID[h.ID] = h
	}
	return byID, nil
}

// observe saves losses as soon as they are seen, because later events overwrite
// the evidence: the host returns, or GitHub's result replaces the failure.
func (w *Watchdog) observe(ctx context.Context, records []store.InfraRetry, hosts map[string]core.Host, now time.Time) error {
	since, err := w.listeningSince(ctx)
	if err != nil {
		return err
	}
	workers, err := w.Store.ListWorkersForWindow(ctx, now.Add(-lossWindow))
	if err != nil {
		return err
	}
	known := make(map[string]bool, len(records))
	for _, r := range records {
		known[r.ID] = true
	}
	heard := make(map[string]time.Time, len(hosts))
	for id, host := range hosts {
		heard[id] = lastHeard(host, workers)
	}
	for _, wk := range workers {
		id := "worker/" + wk.ID
		if known[id] {
			continue
		}
		host, ok := hosts[wk.HostID]
		evidence, lostAt, lost := lossOf(wk, host, ok, heard[wk.HostID], since, now)
		if !lost || now.Sub(lostAt) > maxLossAge {
			continue
		}
		l := store.InfraRetry{
			ID: id, Kind: store.InfraRetryLoss, State: stateWatching, Evidence: evidence, Repo: repository(wk),
			PoolID: wk.PoolID, HostID: wk.HostID, WorkerID: wk.ID, RunID: wk.WorkflowRunID, Attempt: wk.WorkflowRunAttempt,
			JobName: wk.JobName, LostAt: lostAt.UTC(), CreatedAt: now, UpdatedAt: now,
		}
		if _, err := w.Store.ClaimInfraRetry(ctx, l); err != nil {
			return err
		}
	}
	return nil
}

// repository returns the lower-case "owner/repo" a worker's job belongs to.
func repository(w core.Worker) string {
	name := strings.TrimSpace(w.Repository)
	if name == "" && w.Scope.Kind == core.ScopeRepository {
		name = w.Scope.Owner + "/" + w.Scope.Repository
	}
	return strings.ToLower(name)
}

func repoScope(repo string) core.GitHubScope {
	owner, name, _ := strings.Cut(repo, "/")
	return core.GitHubScope{Kind: core.ScopeRepository, Owner: owner, Repository: name}
}

// decide handles one undecided loss. It reports whether it used an automatic
// re-run, or would have in dry-run mode; records are then out of date.
func (w *Watchdog) decide(ctx context.Context, l store.InfraRetry, records []store.InfraRetry) (bool, error) {
	reason, err := w.localBlock(ctx, l, records)
	if err != nil {
		return false, err
	}
	if reason != "" {
		return false, w.finish(ctx, l, stateSkipped, reason)
	}
	wk, v, reason, err := w.stillLost(ctx, &l)
	switch {
	case err != nil || v == wait:
		return false, err
	case v == skip:
		return false, w.drop(ctx, l, wk, reason)
	}
	now := w.now()
	if now.Before(w.pausedUntil) || now.Before(w.nextCheck[l.ID]) {
		return false, nil
	}
	w.nextCheck[l.ID] = now.Add(checkInterval)

	wk, v, reason, err = w.consider(ctx, &l, wk, records)
	if err != nil {
		if at := githubrunner.RateLimitRetryAt(err); !at.IsZero() {
			w.pausedUntil = at
		}
		return false, w.keepWaiting(ctx, l, "GitHub could not be read"+githubrunner.StatusClass(err), "GitHub could not be read, so nothing was done: "+publicerr.Reason("infrastructure retry "+l.ID, err))
	}
	switch {
	case v == skip:
		return false, w.drop(ctx, l, wk, reason)
	case v == wait && reason == "":
		return false, nil
	case v == wait:
		return false, w.keepWaiting(ctx, l, reason, reason)
	case w.DryRun:
		return true, w.finish(ctx, l, stateWouldRerun, "would re-run this job")
	}
	return true, w.send(ctx, l)
}

// localBlock checks RunnerHub's own records of the run and the limits set by the user.
func (w *Watchdog) localBlock(ctx context.Context, l store.InfraRetry, records []store.InfraRetry) (string, error) {
	if !w.DryRun && !w.Repositories[l.Repo] {
		return "the repository is not in RUNNERHUB_INFRA_RETRY_REPOSITORIES", nil
	}
	if slices.ContainsFunc(records, func(r store.InfraRetry) bool {
		return counts(r) && r.Repo == l.Repo && r.RunID == l.RunID
	}) {
		// The run's next attempt would be one that RunnerHub started.
		return "RunnerHub already used this run's one automatic re-run", nil
	}
	actions, err := w.Store.ListStuckJobActions(ctx)
	if err != nil {
		return "", err
	}
	if slices.ContainsFunc(actions, func(a store.StuckJobAction) bool {
		return a.Kind == store.StuckJobRerun && a.Repo == l.Repo && a.RunID == l.RunID
	}) {
		return "the stuck-job watchdog already acted on this run", nil
	}
	if w.now().Sub(l.LostAt) > maxLossAge {
		reason := "still undecided " + maxLossAge.String() + " after the loss"
		if l.Detail != "" && !publicerr.Reveals(l.Detail) { // An older version saved raw errors.
			reason += "; last: " + l.Detail
		}
		return reason, nil
	}
	return "", nil
}

// counts reports whether a record used up an automatic re-run. In dry-run mode
// the ones that would have been sent count, so the report matches retry mode.
func counts(r store.InfraRetry) bool {
	return r.Kind == store.InfraRetryRerun || r.State == stateWouldRerun
}

// stillLost is the one rule that every decision passes through, first and again
// right before a re-run is sent. It reads the worker and its host from the
// store. A host that went offline explains a failure only while it stays
// silent. Once it has been heard from, the answer is a skip, unless there is
// proof that the worker was already gone by then. A wait has no reason to record.
func (w *Watchdog) stillLost(ctx context.Context, l *store.InfraRetry) (core.Worker, verdict, string, error) {
	wk, err := w.Store.GetWorker(ctx, l.WorkerID)
	if errors.Is(err, store.ErrNotFound) {
		return wk, skip, "RunnerHub no longer has a record of the worker", nil
	}
	if err != nil {
		return wk, wait, "", err
	}
	if reason := workerBlock(wk, *l); reason != "" {
		return wk, skip, reason, nil
	}
	if l.Evidence != evidenceHostOffline {
		return wk, rerun, "", nil
	}
	hosts, err := w.hosts(ctx)
	if err != nil {
		return wk, wait, "", err
	}
	host, known := hosts[l.HostID]
	if !known || host.State == core.HostArchived {
		return wk, skip, "the host was archived or removed, so RunnerHub can't tell whether it came back", nil
	}
	workers, err := w.Store.ListWorkersForWindow(ctx, w.now().Add(-lossWindow))
	if err != nil {
		return wk, wait, "", err
	}
	heard := lastHeard(host, append(workers, wk))
	if l.HostBackAt.IsZero() && host.State == core.HostOffline && !heard.After(l.LostAt) {
		// Silence counts only while RunnerHub was there to listen.
		since, err := w.listeningSince(ctx)
		if err != nil || w.now().Sub(later(since, heard)) < hostQuiet {
			return wk, wait, "", err
		}
		return wk, rerun, "", nil
	}
	if goneWhenHostReturned(wk, *l) {
		return wk, rerun, "", nil
	}
	if l.HostBackAt.IsZero() {
		l.HostBackAt = w.now()
		return wk, wait, "", w.Store.UpdateInfraRetry(ctx, *l)
	}
	if w.now().Sub(l.HostBackAt) < hostBackGrace {
		return wk, wait, "", nil
	}
	return wk, skip, reasonHostBack, nil
}

const reasonHostBack = "the host was heard from again, and nothing proves that the worker was already gone by then"

// drop ends a loss that stillLost refused. A worker that is still busy may be
// lost in a later outage, so its loss is forgotten: the host must then go
// silent all over again.
func (w *Watchdog) drop(ctx context.Context, l store.InfraRetry, wk core.Worker, reason string) error {
	if reason != reasonHostBack || wk.State != core.WorkerBusy {
		return w.finish(ctx, l, stateSkipped, reason)
	}
	if err := w.audit(ctx, l, "infra_retry_decision", stateSkipped, reason); err != nil {
		return err
	}
	delete(w.nextCheck, l.ID)
	return w.Store.DeleteInfraRetry(ctx, l.ID)
}

// listeningSince is since when hosts have been able to reach RunnerHub. The
// stored record ignores short restarts, but hosts were silent then too.
func (w *Watchdog) listeningSince(ctx context.Context) (time.Time, error) {
	since, err := w.Store.ListeningSince(ctx, w.now())
	return later(since, w.started), err
}

func later(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

// consider asks GitHub about the job. Before a re-run it asks again, and then
// checks RunnerHub's own records once more, as late as possible.
func (w *Watchdog) consider(ctx context.Context, l *store.InfraRetry, wk core.Worker, records []store.InfraRetry) (core.Worker, verdict, string, error) {
	v, reason, err := w.ask(ctx, l, wk)
	if err != nil || v != rerun {
		return wk, v, reason, err
	}
	if reason := w.limit(*l, records); reason != "" {
		return wk, wait, reason, nil
	}
	if !w.DryRun {
		if err := w.GitHub.CheckActionsWrite(ctx, repoScope(l.Repo)); err != nil {
			if githubrunner.RateLimitRetryAt(err).IsZero() && githubrunner.ActionsWriteDenied(err) {
				return wk, skip, "the GitHub App does not have the optional Actions: write permission", nil
			}
			return wk, wait, "", err
		}
		if v, reason, err = w.ask(ctx, l, wk); err != nil || v != rerun {
			return wk, v, reason, err
		}
	}
	return w.stillLost(ctx, l)
}

// ask reads the run and its current attempt's jobs, and fills in l's identity.
func (w *Watchdog) ask(ctx context.Context, l *store.InfraRetry, wk core.Worker) (verdict, string, error) {
	scope := repoScope(l.Repo)
	run, err := w.GitHub.GetWorkflowRun(ctx, scope, l.RunID)
	if errors.Is(err, githubrunner.ErrNotFound) {
		return skip, "the run no longer exists, or RunnerHub cannot see it", nil
	}
	if err != nil {
		return wait, "", err
	}
	switch {
	case run.ID != l.RunID || run.Attempt <= 0:
		return skip, "GitHub's answer does not identify the run", nil
	case l.Attempt > 0 && run.Attempt != l.Attempt || wk.WorkflowRunAttempt > 0 && run.Attempt != wk.WorkflowRunAttempt:
		return skip, "someone else already re-ran the run", nil
	}
	jobs, err := w.GitHub.ListWorkflowJobsAttempt(ctx, scope, l.RunID, run.Attempt)
	if err != nil {
		return wait, "", err
	}
	v, reason, job := judge(wk, *l, run, jobs, w.now())
	l.Attempt = run.Attempt
	if job.ID > 0 {
		l.JobID, l.JobName = job.ID, job.Name
	}
	return v, reason, nil
}

func (w *Watchdog) limit(l store.InfraRetry, records []store.InfraRetry) string {
	fleet, repo := 0, 0
	for _, r := range records {
		if !counts(r) || w.now().Sub(r.UpdatedAt) >= time.Hour {
			continue
		}
		fleet++
		if r.Repo == l.Repo {
			repo++
		}
	}
	switch {
	case fleet >= hourlyFleet:
		return "the hourly limit for all repositories is reached"
	case repo >= hourlyPerRepository:
		return "the hourly limit for this repository is reached"
	}
	return ""
}

// send asks GitHub to re-run the job. The claim is saved first and names the
// run, so neither a restart nor another process can send a second request.
func (w *Watchdog) send(ctx context.Context, l store.InfraRetry) error {
	r := l
	r.ID = fmt.Sprintf("run/%s/%d", l.Repo, l.RunID)
	r.Kind, r.State, r.Detail = store.InfraRetryRerun, stateSending, "asking GitHub to re-run this job"
	r.CreatedAt, r.UpdatedAt = w.now(), w.now()
	claimed, err := w.Store.ClaimInfraRetry(ctx, r)
	if err != nil {
		return err
	}
	if !claimed {
		return w.finish(ctx, l, stateSkipped, "RunnerHub already used this run's one automatic re-run")
	}
	if err := w.audit(ctx, r, "infra_retry_rerun", r.State, r.Detail); err != nil {
		// Nothing was sent. Without an audit trail, do not act.
		return errors.Join(err, w.release(ctx, r))
	}
	err = w.GitHub.RerunWorkflowJob(ctx, repoScope(l.Repo), l.JobID)
	reason := ""
	if err != nil {
		reason = strings.TrimSuffix(publicerr.Reason("infrastructure retry "+r.ID, err), ".")
	}
	var refusal *githubrunner.RunActionRejected
	retryAt := githubrunner.RateLimitRetryAt(err)
	switch {
	case err == nil:
		err = w.finish(ctx, r, stateRequested, "GitHub accepted the re-run of this job")
	case !errors.As(err, &refusal):
		err = w.finish(ctx, r, stateUnknown, "the re-run may have happened: "+reason+". Check the run and re-run it yourself if needed")
	case !retryAt.IsZero():
		// Refused outright, so it is safe to send again later.
		w.pausedUntil = retryAt
		return errors.Join(w.release(ctx, r), w.keepWaiting(ctx, l, "rate limited", "GitHub rate limited the re-run; trying again later"))
	case ctx.Err() != nil:
		return w.release(ctx, r) // Never sent: the next process may try.
	default:
		err = w.finish(ctx, r, stateRejected, "GitHub refused the re-run: "+reason)
	}
	return errors.Join(err, w.save(ctx, l, stateHandled, "see "+r.ID))
}

func (w *Watchdog) release(ctx context.Context, r store.InfraRetry) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), saveTimeout)
	defer cancel()
	return w.Store.DeleteInfraRetry(ctx, r.ID)
}

// keepWaiting records why nothing was done yet. The audit log gets one event per
// cause, because the text of an error can be different every time. The record
// itself keeps the latest reason.
func (w *Watchdog) keepWaiting(ctx context.Context, l store.InfraRetry, cause, reason string) error {
	if slices.Contains(l.Waits, cause) {
		if l.Detail == truncate(reason) {
			return nil
		}
		return w.save(ctx, l, stateWatching, reason)
	}
	l.Waits = append(slices.Clone(l.Waits), cause)
	if err := w.audit(ctx, l, "infra_retry_decision", "waiting", reason); err != nil {
		return err
	}
	return w.save(ctx, l, stateWatching, reason)
}

// finish stores a final state, then audits it.
func (w *Watchdog) finish(ctx context.Context, r store.InfraRetry, state, detail string) error {
	if err := w.save(ctx, r, state, detail); err != nil {
		return err
	}
	delete(w.nextCheck, r.ID)
	action := "infra_retry_decision"
	if r.Kind == store.InfraRetryRerun {
		action = "infra_retry_rerun"
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), saveTimeout)
	defer cancel()
	return w.audit(ctx, r, action, state, detail)
}

// save uses its own deadline, so that a shutdown does not lose the outcome of a
// request already sent.
func (w *Watchdog) save(ctx context.Context, r store.InfraRetry, state, detail string) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), saveTimeout)
	defer cancel()
	r.State, r.Detail, r.UpdatedAt = state, truncate(detail), w.now()
	if err := w.Store.UpdateInfraRetry(ctx, r); err != nil {
		return fmt.Errorf("record %s: %w", state, err)
	}
	return nil
}

func (w *Watchdog) audit(ctx context.Context, r store.InfraRetry, action, result, detail string) error {
	e := core.AuditEvent{Actor: actor, Action: action, ResourceType: "worker", ResourceID: r.WorkerID, Result: result}
	if r.JobID > 0 {
		e.ResourceType, e.ResourceID = "workflow_job", r.Repo+"#"+strconv.FormatInt(r.JobID, 10)
	}
	mode := ""
	if w.DryRun {
		mode = "dry-run: "
	}
	e.SafeDetail = truncate(fmt.Sprintf("%s%s. %s run %d attempt %d job %q on worker %s; %s",
		mode, strings.TrimSuffix(detail, "."), r.Repo, r.RunID, r.Attempt, r.JobName, r.WorkerID, evidenceText[r.Evidence]))
	return w.Store.AppendAudit(ctx, e)
}

func truncate(s string) string {
	if len(s) > 512 {
		return s[:512]
	}
	return s
}
