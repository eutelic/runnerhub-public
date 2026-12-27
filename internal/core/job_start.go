package core

import "time"

// SettleJobStart gives a finished job a start that fits its end. The listener
// reports when it handled GitHub's started message, not when the job started,
// so a message handled after the job ended carries a time after the end. The
// message can also be missing, or arrive when the worker has already ended.
//
// reported is the start from GitHub's REST API, if the caller has it. It is
// used if it fits. Otherwise the start is estimated and marked as such. A job
// that did not succeed and has no start at all may never have run, so it gets no
// estimate: that would invent a runtime.
func (w *Worker) SettleJobStart(reported time.Time) {
	if w.CompletedAt.IsZero() || (w.JobID == "" && w.WorkflowRunID == 0) {
		return
	}
	fits := !w.StartedAt.IsZero() && w.StartedAt.Before(w.CompletedAt)
	if fits && !w.StartedAtEstimated {
		return
	}
	for _, at := range []time.Time{reported, w.GitHubStartedAt} {
		if !at.IsZero() && !at.Before(w.CreatedAt) && at.Before(w.CompletedAt) {
			w.StartedAt, w.StartedAtEstimated = at.UTC(), false
			return
		}
	}
	if fits || (w.StartedAt.IsZero() && !w.JobSucceeded()) {
		return
	}
	if at := w.estimatedJobStart(); !at.IsZero() {
		w.StartedAt = at
	}
	w.StartedAtEstimated = !w.StartedAt.IsZero()
}

// estimatedJobStart is the latest known time before the job's end at which the
// job can not have started yet. A waiting runner starts its job soon after. It
// returns zero if the worker was not created before the job's end, which means
// that the clocks of GitHub and RunnerHub disagree.
func (w Worker) estimatedJobStart() time.Time {
	start := w.CreatedAt
	if !start.Before(w.CompletedAt) {
		return time.Time{}
	}
	for _, at := range []time.Time{w.QueuedAt, w.AcquiredAt, w.RegisteredAt} {
		if at.After(start) && at.Before(w.CompletedAt) {
			start = at
		}
	}
	return start
}
