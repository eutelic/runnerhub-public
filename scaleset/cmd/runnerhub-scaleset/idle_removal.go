package main

import (
	"cmp"
	"context"
	"errors"
	"maps"
	"os"
	"slices"
	"time"

	"github.com/actions/scaleset"
)

// An idle runner is removed from GitHub first and only then stopped by the
// control plane, because GitHub may assign it a job at any moment and refuses
// to remove a runner that has one.
//
// A RemovalOnly journal record is written before GitHub is asked and stays
// until the outcome is known, also across a restart. Until then the runner may
// or may not exist. Its worker still counts as capacity, so nothing replaces
// it, and also as one of the removals that current demand allows, so nothing is
// removed in its place. Unknown outcomes are settled by looking the runner up,
// never by removing it again: demand may have risen since. Once GitHub confirms
// a removal, the record says so and the worker never counts as capacity again,
// even if the control plane cannot be told yet.
//
// A runner that GitHub no longer has may instead have run a job, because its
// registration ends with the job and messages about it can still be waiting. It
// is not capacity either, but idleUntilGone decides when to call it idle.

// removalSettles is how long GitHub may still carry out a request that failed
// here. A runner found within that time can disappear a moment later. The
// control plane gives a worker whose runner is gone clearly longer than this
// (runnerGoneGrace in internal/reconcile), so keep the two in step.
const removalSettles = time.Minute

// removalBudget is the time by which a pass must be done with idle removals, so
// that a GitHub that does not answer cannot hold up jobs. It covers lookups,
// removals, the events that report them and journal writes. What does not fit
// waits for the next pass.
type removalBudget struct{ deadline time.Time }

func newRemovalBudget() removalBudget {
	return removalBudget{time.Now().Add(3 * registrationCleanupTimeout)}
}

func (b removalBudget) allows(calls time.Duration) bool {
	return time.Until(b.deadline) >= calls*registrationCleanupTimeout
}

func (b removalBudget) spend(ctx context.Context, call func(context.Context) error) error {
	ctx, cancel := context.WithTimeout(ctx, min(time.Until(b.deadline), registrationCleanupTimeout))
	defer cancel()
	return call(ctx)
}

// tryRemoval puts a runner last in its group for the next attempt.
// Named idle runners still go before unnamed ones.
func (s *scaler) tryRemoval(id int64) {
	if s.removalTried == nil {
		s.removalTried = map[int64]int{}
	}
	s.removalTries++
	s.removalTried[id] = s.removalTries
}

func (s *scaler) forgetEndedRemovals(removals []registration, workers []workerResponse) {
	known := make(map[int64]bool, len(removals)+len(workers))
	for _, r := range removals {
		known[r.ID] = true
	}
	for _, w := range workers {
		known[w.GitHubRunnerID] = true
	}
	ended := func(id int64) bool { return !known[id] }
	maps.DeleteFunc(s.removalTried, func(id int64, _ int) bool { return ended(id) })
	maps.DeleteFunc(s.goneSince, func(id int64, _ time.Time) bool { return ended(id) })
}

func (s *scaler) noteGone(id int64) {
	if s.goneSince == nil {
		s.goneSince = map[int64]time.Time{}
	}
	if _, noted := s.goneSince[id]; !noted {
		s.goneSince[id] = time.Now()
	}
}

// idleUntilGone reports whether a runner that is gone can be taken for idle.
// GitHub delivers messages in order and each is handled before the next pass,
// so once a poll found none waiting, none is left about this runner. On a busy
// pool, where no poll may be empty, a minute of polling has to do. The time
// starts again with the listener, which has not polled yet when it starts. If a
// message is later still, the control plane corrects the worker.
func (s *scaler) idleUntilGone(id int64) bool {
	since := s.goneSince[id]
	return s.lastEmptyPoll.After(since) || time.Since(since) >= removalSettles
}

// settleRemovals finds out how earlier removals ended. A failure is retried on
// the next pass and must not stop the listener. The last call in the budget is
// left for retireIdleWorkers.
func (s *scaler) settleRemovals(ctx context.Context, removals []registration, workers []workerResponse, budget removalBudget) {
	s.forgetEndedRemovals(removals, workers)
	slices.SortStableFunc(removals, func(a, b registration) int {
		return cmp.Compare(s.removalTried[a.ID], s.removalTried[b.ID])
	})
	for _, r := range removals {
		i := slices.IndexFunc(workers, func(w workerResponse) bool { return w.GitHubRunnerID == r.ID || w.RunnerName == r.Name })
		var worker *workerResponse
		if i >= 0 {
			worker = &workers[i]
		}
		inTime := ctx.Err() == nil && budget.allows(2)
		switch {
		case worker != nil && !s.hub.matchesWorker(*worker, r.Name, r.ID):
			s.logger.Error("recorded runner removal conflicts with controller worker", "pool", s.hub.poolID, "runner", r.Name, "githubRunnerID", r.ID, "worker", worker.ID)
		case worker == nil || !activeState(worker.State):
			if inTime {
				s.finishEndedRemoval(ctx, r, budget)
			}
		case !idleWorker(*worker):
			s.clearRemoval(r.ID) // It has a job.
		case (r.Gone || r.Removed) && !inTime, inTime && s.settleRemoval(ctx, r, *worker, budget):
			// The runner is gone, so its worker is not capacity.
			worker.State = "completed"
		}
	}
}

// finishEndedRemoval handles a worker that has ended, so that only its
// registration may be left.
func (s *scaler) finishEndedRemoval(ctx context.Context, r registration, budget removalBudget) {
	if r.Removed {
		s.clearRemoval(r.ID)
		return
	}
	s.tryRemoval(r.ID)
	if err := budget.spend(ctx, func(ctx context.Context) error { return s.finishRemoval(ctx, r.ID) }); err != nil {
		s.logger.Warn("remove the registration of an ended runner; will retry", "pool", s.hub.poolID, "runner", r.Name, "githubRunnerID", r.ID, "failure", listenerFailureSummary(err))
	}
}

// settleRemoval reports whether an idle worker's runner is gone.
func (s *scaler) settleRemoval(ctx context.Context, r registration, worker workerResponse, budget removalBudget) bool {
	const detail = "scale-set idle runner removal confirmed later"
	logger := s.logger.With("pool", s.hub.poolID, "runner", r.Name, "githubRunnerID", r.ID)
	s.tryRemoval(r.ID)
	if r.Removed {
		return s.reportRemoval(ctx, r, worker, detail, budget)
	}
	if r.Gone {
		return s.settleGone(ctx, r, worker, detail, budget)
	}
	now := time.Now()
	if r.AskedAt.IsZero() || r.AskedAt.After(now) {
		// Written by an older listener, or the clock went back. Wait from now.
		r.AskedAt = now
		if err := s.journal.save(r); err != nil {
			logger.Warn("record when an idle runner's removal was requested", "error", err)
		}
	}
	var exists bool
	err := budget.spend(ctx, func(ctx context.Context) (err error) {
		exists, err = s.registrationExists(ctx, r)
		return err
	})
	switch {
	case err != nil:
		logger.Warn("GitHub did not say whether an idle runner was removed; will ask again", "failure", listenerFailureSummary(err))
	case !exists:
		return s.settleGone(ctx, r, worker, detail, budget)
	case now.Sub(r.AskedAt) >= removalSettles:
		// Keep it. It is removed again if there are still too many.
		s.clearRemoval(r.ID)
	}
	return false
}

// settleGone reports a runner that is gone, once it can be taken for idle. It
// returns false if the worker still counts as capacity.
func (s *scaler) settleGone(ctx context.Context, r registration, worker workerResponse, detail string, budget removalBudget) bool {
	s.noteGone(r.ID)
	if s.idleUntilGone(r.ID) {
		return s.reportRemoval(ctx, r, worker, detail, budget)
	}
	if !r.Gone {
		r.Gone = true
		if err := s.journal.save(r); err != nil {
			// The old record stays, so the runner is looked up again.
			s.logger.Warn("record that an idle runner is gone", "pool", s.hub.poolID, "runner", r.Name, "githubRunnerID", r.ID, "error", err)
		}
	}
	return true
}

// retireIdleWorkers removes up to excess idle workers: those that the control
// plane named first, whatever their age, then the oldest. Workers whose removal
// is still unsettled are part of that number.
func (s *scaler) retireIdleWorkers(ctx context.Context, workers []workerResponse, named []retireRunner, excess, maxAgeSeconds int, budget removalBudget) {
	detail := "scale-set desired capacity decreased"
	if maxAgeSeconds > 0 {
		detail = "scale-set runner exceeded maximum idle age"
	}
	s.retireWorkers(ctx, workers, named, excess, maxAgeSeconds, detail, budget)
}

// retireOutdatedWorkers removes the idle workers that the control plane names,
// whatever the current demand, because their network profile is too loose for
// the pool. They are replaced like any other missing runner. It returns the
// workers that the rest of the pass still has to consider.
func (s *scaler) retireOutdatedWorkers(ctx context.Context, workers []workerResponse, ids []string, budget removalBudget) []workerResponse {
	outdated := func(w workerResponse) bool { return idleWorker(w) && slices.Contains(ids, w.ID) }
	idle := slices.DeleteFunc(slices.Clone(workers), func(w workerResponse) bool { return !outdated(w) })
	s.retireWorkers(ctx, idle, nil, len(idle), 0, "network profile of the pool became stricter", budget)
	return slices.DeleteFunc(slices.Clone(workers), func(w workerResponse) bool {
		return outdated(w) && !s.journal.has(w.GitHubRunnerID)
	})
}

func (s *scaler) retireWorkers(ctx context.Context, workers []workerResponse, named []retireRunner, excess, maxAgeSeconds int, detail string, budget removalBudget) {
	now := time.Now()
	// 0 sorts before 1.
	unnamed := func(w workerResponse) int {
		if slices.Contains(named, retireRunner{WorkerID: w.ID, GitHubRunnerID: w.GitHubRunnerID}) {
			return 0
		}
		return 1
	}
	candidates := make([]workerResponse, 0)
	for _, worker := range workers {
		if !idleWorker(worker) {
			continue
		}
		if s.journal.has(worker.GitHubRunnerID) {
			excess--
			continue
		}
		since := worker.RegisteredAt
		if maxAgeSeconds == 0 || unnamed(worker) == 0 || (!since.IsZero() && int64(now.Sub(since)/time.Second) >= int64(maxAgeSeconds)) {
			candidates = append(candidates, worker)
		}
	}
	slices.SortStableFunc(candidates, func(a, b workerResponse) int {
		return cmp.Or(cmp.Compare(unnamed(a), unnamed(b)), cmp.Compare(s.removalTried[a.GitHubRunnerID], s.removalTried[b.GitHubRunnerID]), idleSince(a).Compare(idleSince(b)))
	})
	for _, worker := range candidates {
		if excess <= 0 || ctx.Err() != nil || !budget.allows(1) {
			return
		}
		why := detail
		if unnamed(worker) == 0 {
			why = "scale-set runner's host takes no new work"
		}
		if s.retireIdleWorker(ctx, worker, why, budget) {
			excess--
		}
	}
}

// retireIdleWorker reports whether the runner may be gone. If it certainly is,
// its worker no longer counts as capacity.
func (s *scaler) retireIdleWorker(ctx context.Context, worker workerResponse, detail string, budget removalBudget) bool {
	logger := s.logger.With("pool", s.hub.poolID, "runner", worker.RunnerName, "worker", worker.ID, "githubRunnerID", worker.GitHubRunnerID)
	s.tryRemoval(worker.GitHubRunnerID)
	r := registration{RemovalOnly: true, AskedAt: time.Now(), Name: worker.RunnerName, ID: worker.GitHubRunnerID}
	if err := s.journal.save(r); err != nil {
		logger.Warn("skipping idle retirement because it could not be recorded", "error", err)
		return false
	}
	var wasGone bool
	err := budget.spend(ctx, func(ctx context.Context) (err error) {
		wasGone, err = s.removeRunner(ctx, worker.GitHubRunnerID)
		return err
	})
	report := s.reportRemoval
	if wasGone {
		report = s.settleGone
	}
	switch {
	case errors.Is(err, scaleset.JobStillRunningError):
		logger.Info("keeping runner because GitHub reports that it has a job")
		s.clearRemoval(worker.GitHubRunnerID)
		return false
	case err != nil:
		// The request may still have succeeded.
		logger.Warn("GitHub did not confirm the removal of an idle runner; will check", "failure", listenerFailureSummary(err))
	case report(ctx, r, worker, detail, budget):
		s.mu.Lock()
		delete(s.names, worker.RunnerName)
		s.mu.Unlock()
	}
	return true
}

// reportRemoval has the control plane stop a worker whose runner is gone from
// GitHub, even if the listener is closing. It returns false if the worker is no
// longer idle, and so still counts as capacity.
func (s *scaler) reportRemoval(ctx context.Context, r registration, worker workerResponse, detail string, budget removalBudget) bool {
	logger := s.logger.With("pool", s.hub.poolID, "runner", worker.RunnerName, "worker", worker.ID, "githubRunnerID", worker.GitHubRunnerID)
	if !r.Removed {
		r.Removed = true
		if err := s.journal.save(r); err != nil {
			// The old record stays, so if the event fails too, the runner is
			// looked up again.
			logger.Warn("record the confirmed removal of an idle runner", "error", err)
		}
	}
	err := budget.spend(context.WithoutCancel(ctx), func(ctx context.Context) error {
		return s.hub.event(ctx, scaleEvent{
			RunnerName:     worker.RunnerName,
			GitHubRunnerID: worker.GitHubRunnerID,
			State:          "idle-removed",
			Detail:         detail,
		})
	})
	switch {
	case isRunnerHubConflict(err):
		// The worker ran a job or ended since it was listed. Its job events or
		// its container's exit complete it.
		logger.Info("leaving a removed runner's worker alone because it is no longer idle")
		s.clearRemoval(worker.GitHubRunnerID)
		return false
	case err != nil:
		logger.Warn("RunnerHub did not record the removal of an idle runner; will retry", "failure", listenerFailureSummary(err))
	default:
		logger.Info("removed excess idle scale-set runner")
		s.clearRemoval(worker.GitHubRunnerID)
	}
	return true
}

// clearRemoval forgets a settled removal. If that fails, the next pass settles
// it again.
func (s *scaler) clearRemoval(id int64) {
	if err := s.journal.clear(id); err != nil {
		s.logger.Warn("clear recorded runner removal", "pool", s.hub.poolID, "githubRunnerID", id, "error", err)
	}
}

func (j registrationJournal) has(id int64) bool {
	if j == "" {
		return false
	}
	_, err := os.Stat(j.path(id))
	return err == nil
}
