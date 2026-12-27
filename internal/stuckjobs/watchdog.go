package stuckjobs

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/fleet"
	"github.com/eutelic/runnerhub/internal/githubrunner"
	"github.com/eutelic/runnerhub/internal/publicerr"
	"github.com/eutelic/runnerhub/internal/store"
)

const actor = store.StuckJobActor

// reportedTTL is how long a reported job is remembered after it was last seen.
// It outlasts GitHub's 24-hour limit on queued self-hosted jobs.
const reportedTTL = 25 * time.Hour

// QueueLister lists queued jobs for one repository. See
// githubrunner.HTTPBackend.ListQueuedWorkflowJobs for the offset contract.
type QueueLister interface {
	ListQueuedWorkflowJobs(ctx context.Context, scope core.GitHubScope, createdBefore time.Time, offset int) ([]githubrunner.QueuedWorkflowJob, int, error)
}

// Store is the subset of the RunnerHub store the watchdog reads and writes.
type Store interface {
	ListPools(context.Context) ([]core.RunnerPool, error)
	PlacementSnapshot(context.Context) ([]core.Host, []core.Worker, error)
	GetMaintenance(context.Context) (store.MaintenanceState, error)
	AppendAudit(context.Context, core.AuditEvent) error
}

// Watchdog scans queued jobs for RunnerHub pools and records stuck ones.
// Findings are written as audit events with action "stuck_job". Without Retry
// it is a dry run: it never changes anything. It is not safe for concurrent
// use; Run is the only intended caller of Once.
type Watchdog struct {
	Store    Store
	GitHub   QueueLister
	Policy   Policy
	Interval time.Duration
	Now      func() time.Time
	Retry    *Retry // nil for dry-run

	reported    map[int64]time.Time    // GitHub job ID -> last seen stuck
	skipped     map[int64]string       // GitHub job ID -> last audited reason for not acting
	blocked     map[string]activeBlock // repository or run attempt -> why it is not cancelled
	offsets     map[string]int         // repository -> next run offset
	pausedUntil time.Time              // GitHub rate-limit retry time
}

// Finding is one stuck job seen in a scan.
type Finding struct {
	Repo     string
	PoolID   string
	Job      Job
	Decision Decision
	Reason   string
}

// Run scans on Interval until ctx is cancelled.
func (w *Watchdog) Run(ctx context.Context) error {
	if w.Interval <= 0 {
		w.Interval = 2 * time.Minute
	}
	t := time.NewTicker(w.Interval)
	defer t.Stop()
	for {
		if _, err := w.Once(ctx); err != nil && ctx.Err() == nil {
			_ = w.Store.AppendAudit(ctx, core.AuditEvent{Actor: actor, Action: "scan", ResourceType: "system", Result: "error", SafeDetail: truncate(publicerr.Reason("stuck-job scan", err))})
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-t.C:
		}
	}
}

func (w *Watchdog) now() time.Time {
	if w.Now != nil {
		return w.Now()
	}
	return time.Now()
}

// Once runs a single scan and returns the stuck jobs it found. A failure for
// one repository does not stop the others, except a GitHub rate limit, which
// ends the scan and pauses later ones until GitHub's retry time.
func (w *Watchdog) Once(ctx context.Context) ([]Finding, error) {
	if w.now().Before(w.pausedUntil) {
		return nil, nil
	}
	if w.reported == nil {
		w.reported, w.skipped, w.blocked, w.offsets = map[int64]time.Time{}, map[int64]string{}, map[string]activeBlock{}, map[string]int{}
	}
	if w.Policy.Threshold <= 0 {
		w.Policy = DefaultPolicy()
	}
	pools, err := w.Store.ListPools(ctx)
	if err != nil {
		return nil, err
	}
	var findings []Finding
	var errs []error
	for repo, repoPools := range poolsByRepo(pools) {
		found, err := w.scanRepo(ctx, repo, repoPools)
		findings = append(findings, found...)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", repo, err))
			if retry := githubrunner.RateLimitRetryAt(err); !retry.IsZero() {
				w.pausedUntil = retry
				break
			}
		}
	}
	for id, seen := range w.reported {
		if w.now().Sub(seen) > reportedTTL {
			delete(w.reported, id)
			delete(w.skipped, id)
		}
	}
	if w.Retry != nil {
		errs = append(errs, w.retryStuck(ctx, findings, len(errs) == 0))
	}
	return findings, errors.Join(errs...)
}

func (w *Watchdog) scanRepo(ctx context.Context, repo string, pools []core.RunnerPool) ([]Finding, error) {
	owner, name, _ := strings.Cut(repo, "/")
	scope := core.GitHubScope{Kind: core.ScopeRepository, Owner: owner, Repository: name}
	queued, next, err := w.GitHub.ListQueuedWorkflowJobs(ctx, scope, w.now().Add(-w.Policy.Threshold), w.offsets[repo])
	if err != nil {
		return nil, err
	}
	w.offsets[repo] = next
	if len(queued) == 0 {
		return nil, nil
	}
	// Read local state after GitHub's, so a worker created while GitHub was
	// being queried counts as handling its job.
	maintenance, err := w.Store.GetMaintenance(ctx)
	if err != nil {
		return nil, err
	}
	if maintenance.Paused {
		return nil, nil // Every queued job is waiting for admission to reopen.
	}
	hosts, workers, err := w.Store.PlacementSnapshot(ctx)
	if err != nil {
		return nil, err
	}
	hosts, refused, err := w.withoutRefusedRunners(ctx, hosts, pools, w.now())
	if err != nil {
		return nil, err
	}
	var findings []Finding
	var errs []error
	for _, q := range queued {
		job := Job{RunID: q.RunID, Attempt: q.RunAttempt, JobID: q.ID, Name: q.Name, Labels: q.Labels, QueuedAt: q.CreatedAt}
		if servedByAny(job, refused) {
			continue
		}
		f, stuck := evaluateJob(job, repo, pools, hosts, workers, w.now(), w.Policy)
		if !stuck {
			continue
		}
		findings = append(findings, f)
		errs = append(errs, w.audit(ctx, f))
	}
	return findings, errors.Join(errs...)
}

// withoutRefusedRunners returns the pools that get no workers because GitHub
// refuses the runner version in their image, and the hosts with every refused
// runner of their own held, so that they do not count as room. Jobs there wait
// for an update: a new listener session or a re-run would not start them.
func (w *Watchdog) withoutRefusedRunners(ctx context.Context, hosts []core.Host, pools []core.RunnerPool, now time.Time) ([]core.Host, []core.RunnerPool, error) {
	recent, ok := w.Store.(store.RecentWorkerReader)
	if !ok {
		return hosts, nil, nil
	}
	workers, err := recent.ListWorkersForWindow(ctx, now.Add(-core.RunnerRefusalWindow))
	if err != nil {
		return nil, nil, err
	}
	refusals := core.RunnerRefusals(workers, now)
	hosts = slices.Clone(hosts)
	var out []core.RunnerPool
	for _, pool := range pools {
		if _, refused := fleet.PoolRunnerRefusal(refusals, pool); refused {
			out = append(out, pool)
		}
		if core.RunnerImage(pool.Isolation, pool.Image) != "" {
			continue
		}
		for i, h := range hosts {
			if r, refused := refusals[core.RunnerSource(core.Worker{HostID: h.ID, Isolation: pool.Isolation})]; refused {
				held := maps.Clone(h.HeldRunners)
				if held == nil {
					held = map[core.IsolationMode]string{}
				}
				held[pool.Isolation] = "GitHub refuses runner version " + r.Version
				hosts[i].HeldRunners = held
			}
		}
	}
	return hosts, out, nil
}

func servedByAny(job Job, pools []core.RunnerPool) bool {
	return slices.ContainsFunc(pools, func(p core.RunnerPool) bool {
		return labelsServable(job.Labels, append([]string{p.ScaleSetName}, p.Labels...))
	})
}

// evaluateJob checks a job against every pool that can serve it. The job is
// stuck only if every matching pool reports it unassigned.
//
// A pool restricted to certain workflows can show that a job is being handled,
// but never that it is stuck: GitHub may be refusing the workflow by policy.
func evaluateJob(job Job, repo string, pools []core.RunnerPool, hosts []core.Host, workers []core.Worker, now time.Time, p Policy) (Finding, bool) {
	var stuck *Finding
	settledHosts, settledWorkers := settle(hosts, workers, now, p.Threshold)
	for _, pool := range pools {
		labels := append([]string{pool.ScaleSetName}, pool.Labels...)
		if !labelsServable(job.Labels, labels) {
			continue
		}
		health := fleet.PoolHealth(pool, hosts, workers, now)
		hasRoom := health.CapacityLimit > health.ActiveWorkers
		settled := fleet.PoolHealth(pool, settledHosts, workers, now)
		if hasRoom && settled.CapacityLimit <= settled.ActiveWorkers {
			return Finding{}, false // GitHub may not have used the woken host's room yet.
		}
		a := CheckAssignment(job, repo, pool, settledWorkers, hasRoom, now, p.Threshold)
		// This only detects; retry mode counts its re-runs in durable records.
		switch d := Evaluate(job, labels, a.Assigned, 0, now, p); d {
		case DecisionIgnore:
			continue
		case DecisionWait:
			return Finding{}, false
		default:
			if stuck == nil && len(pool.AllowedWorkflows) == 0 {
				stuck = &Finding{Repo: repo, PoolID: pool.ID, Job: job, Decision: d, Reason: a.Reason}
			}
		}
	}
	if stuck == nil {
		return Finding{}, false
	}
	return *stuck, true
}

// settle treats recently woken hosts as still offline, because a job that waited
// for one is over the threshold as soon as the host comes online. For the same
// reason it leaves out their idle runners from before the wake, except those
// young enough to count as starting. The hosts stay in the list, which also
// accounts for their workers.
func settle(hosts []core.Host, workers []core.Worker, now time.Time, threshold time.Duration) ([]core.Host, []core.Worker) {
	hosts = slices.Clone(hosts)
	woke := map[string]time.Time{}
	for i := range hosts {
		if h := &hosts[i]; !h.WokeAt.IsZero() && now.Sub(h.WokeAt) < settleTime {
			woke[h.ID] = h.WokeAt
			h.State = core.HostOffline
		}
	}
	if len(woke) == 0 {
		return hosts, workers
	}
	return hosts, slices.DeleteFunc(slices.Clone(workers), func(w core.Worker) bool {
		return !w.HasJobEvidence() && w.CreatedAt.Before(woke[w.HostID]) && now.Sub(w.CreatedAt) >= threshold
	})
}

// poolsByRepo maps "owner/repo" to the enabled pools that serve it.
// Organization pools are scanned only for their allowlisted repositories;
// enumerating a whole organization each tick would cost too many API calls.
func poolsByRepo(pools []core.RunnerPool) map[string][]core.RunnerPool {
	out := map[string][]core.RunnerPool{}
	for _, pool := range pools {
		if pool.ScaleSetDisabled {
			continue
		}
		repos := pool.AllowedRepositories
		if pool.Scope.Kind == core.ScopeRepository {
			repos = []string{pool.Scope.Owner + "/" + pool.Scope.Repository}
		}
		for _, r := range repos {
			k := strings.ToLower(strings.TrimSpace(r))
			out[k] = append(out[k], pool)
		}
	}
	return out
}

// audit records a finding once per job for the life of the process. A failed
// write is not remembered, so the next scan retries it.
func (w *Watchdog) audit(ctx context.Context, f Finding) error {
	if _, done := w.reported[f.Job.JobID]; !done {
		mode, result := "dry-run", "dry_run_"+string(f.Decision)
		if w.Retry != nil {
			mode, result = "retry", "detected"
		}
		detail := fmt.Sprintf("%s %s: %s run %d attempt %d job %q queued %s in pool %s; %s",
			mode, f.Decision, f.Repo, f.Job.RunID, f.Job.Attempt, f.Job.Name, w.now().Sub(f.Job.QueuedAt).Round(time.Second), f.PoolID, f.Reason)
		if err := w.Store.AppendAudit(ctx, core.AuditEvent{
			Actor:        actor,
			Action:       "stuck_job",
			ResourceType: "workflow_job",
			ResourceID:   f.Repo + "#" + strconv.FormatInt(f.Job.JobID, 10),
			Result:       result,
			SafeDetail:   truncate(detail),
		}); err != nil {
			return fmt.Errorf("record stuck job %d: %w", f.Job.JobID, err)
		}
	}
	w.reported[f.Job.JobID] = w.now()
	return nil
}

func truncate(s string) string {
	if len(s) > 512 {
		return s[:512]
	}
	return s
}
