package api

import (
	"context"
	"log"
	"strconv"
	"strings"
	"time"

	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/githubrunner"
)

const (
	workerQueueBackfillInterval = time.Minute
	workerQueueBackfillTimeout  = 45 * time.Second
	workerQueueBackfillRetry    = 30 * time.Minute
	// At most this many workflow-run job listings per pass (one pass per
	// minute). Listener, queue-inspection and progress lookups share the same
	// installation rate budget, so catch-up after an upgrade stays slow.
	workerQueueBackfillRuns = 4
)

// unmatchedWorkerKey marks a worker whose run was listed successfully but had
// no usable job (for example a cancelled job without a runner name). The job
// list will not change in a useful way, so the worker is skipped until it
// leaves the reporting window instead of re-listing its run every retry.
func unmatchedWorkerKey(id string) string { return "worker:" + id }

func queueBackfillRepoKey(scope core.GitHubScope) string {
	return "repo:" + strings.ToLower(scope.Owner+"/"+scope.Repository)
}

// RunWorkerQueueBackfill fills missing queue timestamps for recent jobs,
// including jobs whose ephemeral workers have already been deleted.
func (s *Service) RunWorkerQueueBackfill(ctx context.Context) {
	if _, ok := s.GitHub.(githubrunner.WorkflowJobsBackend); !ok {
		return
	}
	retryAfter := make(map[string]time.Time)
	var rateLimitedUntil time.Time
	ticker := time.NewTicker(workerQueueBackfillInterval)
	defer ticker.Stop()
	for ctx.Err() == nil {
		now := time.Now().UTC()
		if !now.Before(rateLimitedUntil) {
			passCtx, cancel := context.WithTimeout(ctx, workerQueueBackfillTimeout)
			rateLimitedUntil = s.backfillWorkerQueueTimes(passCtx, now, retryAfter)
			cancel()
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (s *Service) backfillWorkerQueueTimes(ctx context.Context, now time.Time, retryAfter map[string]time.Time) time.Time {
	for key, retryAt := range retryAfter {
		if !now.Before(retryAt) {
			delete(retryAfter, key)
		}
	}
	// Backfill adds cache entries for historical runs as well as active runs.
	s.workflowJobsMu.Lock()
	for key, entry := range s.workflowJobsCache {
		if !entry.ExpiresAt.After(now) {
			delete(s.workflowJobsCache, key)
		}
	}
	s.workflowJobsMu.Unlock()

	cutoff := now.Add(-poolQueueWindow)
	workers, err := s.listWorkersForWindow(ctx, cutoff.Add(-workerWindowSkewMargin))
	if err != nil {
		if ctx.Err() == nil {
			log.Printf("worker queue backfill: list recent workers: %v", err)
		}
		return time.Time{}
	}
	runKeys, runs := selectQueueBackfillRuns(workers, cutoff, now, retryAfter)
	logged := false
	for _, key := range runKeys {
		if ctx.Err() != nil {
			break
		}
		group := runs[key]
		lookup := group[0]
		lookup.Scope, _ = queueBackfillRepository(lookup)
		// An earlier run in this batch may have established a cooldown.
		repoKey := queueBackfillRepoKey(lookup.Scope)
		if now.Before(retryAfter[repoKey]) {
			continue
		}
		jobs, err := s.queueBackfillWorkflowJobs(ctx, lookup)
		if err != nil {
			if retryAt := githubrunner.RateLimitRetryAt(err); !retryAt.IsZero() {
				return retryAt
			}
			if ctx.Err() == nil {
				if githubrunner.ActionsReadDenied(err) {
					retryAfter[repoKey] = now.Add(workerQueueBackfillRetry)
				} else {
					retryAfter[key] = now.Add(workerQueueBackfillRetry)
				}
				// One line per pass: a missing Actions: read permission
				// otherwise fails every lookup with no trace.
				if !logged {
					log.Printf("worker queue backfill: list jobs for %s: %v", key, err)
					logged = true
				}
			}
			continue
		}
		s.applyQueueBackfill(ctx, group, jobs, retryAfter)
	}
	return time.Time{}
}

// selectQueueBackfillRuns groups workers still missing a queue time by
// workflow run attempt, keeping at most workerQueueBackfillRuns runs.
func selectQueueBackfillRuns(workers []core.Worker, cutoff, now time.Time, retryAfter map[string]time.Time) ([]string, map[string][]core.Worker) {
	var runKeys []string
	runs := make(map[string][]core.Worker)
	// Prefer one run per repository before using the remaining lookup budget.
	// A newly denied installation then cannot monopolize the entire batch
	// and prevent a healthy repository from being checked in this pass.
	selectedRepos := make(map[string]bool)
	seenWorkers := make(map[string]map[string]bool)
	for pass := 0; pass < 2; pass++ {
		for _, wk := range workers {
			if !needsQueueBackfill(wk, cutoff, now) || now.Before(retryAfter[unmatchedWorkerKey(wk.ID)]) {
				continue
			}
			scope, ok := queueBackfillRepository(wk)
			if !ok || now.Before(retryAfter[queueBackfillRepoKey(scope)]) {
				continue
			}
			repoKey := queueBackfillRepoKey(scope)
			if pass == 0 && selectedRepos[repoKey] {
				continue
			}
			key := workflowJobsAttemptCacheKey(scope, wk.WorkflowRunID, wk.WorkflowRunAttempt)
			if now.Before(retryAfter[key]) {
				continue
			}
			if _, exists := runs[key]; !exists {
				if len(runKeys) == workerQueueBackfillRuns {
					continue
				}
				runKeys = append(runKeys, key)
				selectedRepos[repoKey] = true
			}
			if seenWorkers[key] == nil {
				seenWorkers[key] = make(map[string]bool)
			}
			if !seenWorkers[key][wk.ID] {
				runs[key] = append(runs[key], wk)
				seenWorkers[key][wk.ID] = true
			}
		}
	}
	return runKeys, runs
}

func needsQueueBackfill(wk core.Worker, cutoff, now time.Time) bool {
	return wk.QueuedAt.IsZero() && !wk.StartedAt.IsZero() && !wk.StartedAt.Before(cutoff) &&
		!wk.StartedAt.After(now) && wk.WorkflowRunID > 0 && strings.TrimSpace(wk.RunnerName) != ""
}

// applyQueueBackfill records GitHub's job creation time for each worker in one
// listed run. Workers without a usable job are skipped until they leave the
// reporting window, since re-listing the same run will not help.
func (s *Service) applyQueueBackfill(ctx context.Context, group []core.Worker, jobs []githubrunner.WorkflowJob, retryAfter map[string]time.Time) {
	for _, wk := range group {
		// Honor a known REST ID even when a runner name is reused.
		// Without one, require a unique runner regardless of display name.
		job, found := githubrunner.MatchAssignedWorkflowJob(wk.RunnerName, "", wk.RESTJobID(), jobs)
		latestStart := wk.StartedAt
		if wk.StartedAtEstimated {
			latestStart = wk.CompletedAt // The job started later than the estimate.
		}
		if !found || job.CreatedAt.IsZero() || job.CreatedAt.After(latestStart) ||
			(!job.StartedAt.IsZero() && job.CreatedAt.After(job.StartedAt)) {
			retryAfter[unmatchedWorkerKey(wk.ID)] = wk.StartedAt.Add(poolQueueWindow)
			continue
		}
		updated := wk
		updated.QueuedAt = job.CreatedAt.UTC()
		if wk.WorkflowRunAttempt > 0 || githubrunner.CanListAllJobs(s.GitHub) {
			if verified, ok := githubrunner.MatchWorkerJob(wk, jobs); ok {
				if core.IsBrokerJobID(wk.JobID) {
					updated.GitHubJobID = strconv.FormatInt(verified.ID, 10)
				}
				if verified.ID > 0 && !verified.StartedAt.IsZero() && !verified.StartedAt.Before(verified.CreatedAt) && !verified.StartedAt.After(latestStart) {
					updated.GitHubStartedAt = verified.StartedAt.UTC()
					if updated.StartedAtEstimated {
						updated.SettleJobStart(verified.StartedAt)
					}
				}
			}
		}
		// A concurrent lifecycle write (including a listener QueueTime)
		// wins. A later pass can pick up any worker still missing a time.
		if _, err := s.Store.UpdateWorkerIfUnchanged(ctx, wk, updated); err != nil && ctx.Err() == nil {
			log.Printf("worker queue backfill: update worker %s: %v", wk.ID, err)
		}
	}
}

func (s *Service) queueBackfillWorkflowJobs(ctx context.Context, wk core.Worker) ([]githubrunner.WorkflowJob, error) {
	history, ok := s.GitHub.(githubrunner.AllWorkflowJobsBackend)
	if wk.WorkflowRunAttempt > 0 {
		return s.cachedWorkflowJobsAttempt(ctx, wk)
	}
	if !ok {
		return s.cachedWorkflowJobs(ctx, wk.Scope, wk.WorkflowRunID)
	}
	// A worker without an attempt can belong to an earlier attempt of a rerun.
	key := workflowJobsCacheKey(wk.Scope, wk.WorkflowRunID) + ":all"
	return s.cachedWorkflowJobsWithFetch(ctx, key, func(fetchCtx context.Context) ([]githubrunner.WorkflowJob, error) {
		queryCtx, cancel := context.WithTimeout(fetchCtx, 8*time.Second)
		defer cancel()
		return history.ListAllWorkflowJobs(queryCtx, wk.Scope, wk.WorkflowRunID)
	})
}

func queueBackfillRepository(wk core.Worker) (core.GitHubScope, bool) {
	switch wk.Scope.Kind {
	case core.ScopeRepository:
		return wk.Scope, core.ValidateGitHubScope(wk.Scope) == nil
	case core.ScopeOrganization:
		owner, repo, ok := strings.Cut(wk.Repository, "/")
		if ok && strings.EqualFold(owner, wk.Scope.Owner) && !strings.Contains(repo, "/") {
			scope := core.GitHubScope{Kind: core.ScopeRepository, Owner: wk.Scope.Owner, Repository: repo}
			return scope, core.ValidateGitHubScope(scope) == nil
		}
	}
	return core.GitHubScope{}, false
}
