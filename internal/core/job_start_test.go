package core

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestSettleJobStart(t *testing.T) {
	end := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	at := func(minutes int) time.Time { return end.Add(time.Duration(minutes) * time.Minute) }
	job := func(change func(*Worker)) Worker {
		w := Worker{JobID: "1", JobResult: "succeeded", State: WorkerCompleted, CreatedAt: at(-10), QueuedAt: at(-12), AcquiredAt: at(-11), RegisteredAt: at(-9), CompletedAt: end}
		change(&w)
		return w
	}
	for name, tc := range map[string]struct {
		worker    Worker
		reported  time.Time
		want      time.Time
		estimated bool
	}{
		"start in time":              {worker: job(func(w *Worker) { w.StartedAt = at(-5) }), reported: at(-6), want: at(-5)},
		"no start":                   {worker: job(func(*Worker) {}), want: at(-9), estimated: true},
		"start handled after end":    {worker: job(func(w *Worker) { w.StartedAt = at(1) }), want: at(-9), estimated: true},
		"start handled at end":       {worker: job(func(w *Worker) { w.StartedAt = end }), want: at(-9), estimated: true},
		"runner waited for the job":  {worker: job(func(w *Worker) { w.QueuedAt, w.AcquiredAt = at(-3), at(-2) }), want: at(-2), estimated: true},
		"listener sent no assign":    {worker: job(func(w *Worker) { w.QueuedAt, w.AcquiredAt = at(-3), time.Time{} }), want: at(-3), estimated: true},
		"registration backfilled":    {worker: job(func(w *Worker) { w.RegisteredAt = at(1) }), want: at(-10), estimated: true},
		"assign after end":           {worker: job(func(w *Worker) { w.AcquiredAt = at(1) }), want: at(-9), estimated: true},
		"registered before creation": {worker: job(func(w *Worker) { w.RegisteredAt = at(-20) }), want: at(-10), estimated: true},
		"GitHub's start":             {worker: job(func(*Worker) {}), reported: at(-4), want: at(-4)},
		"GitHub's start stored":      {worker: job(func(w *Worker) { w.StartedAt, w.GitHubStartedAt = at(1), at(-4) }), want: at(-4)},
		"GitHub's start replaces":    {worker: job(func(w *Worker) { w.StartedAt, w.StartedAtEstimated = at(-9), true }), reported: at(-4), want: at(-4)},
		"GitHub's start too early":   {worker: job(func(*Worker) {}), reported: at(-20), want: at(-9), estimated: true},
		"GitHub's start too late":    {worker: job(func(*Worker) {}), reported: at(1), want: at(-9), estimated: true},
		"estimate stays":             {worker: job(func(w *Worker) { w.StartedAt, w.StartedAtEstimated = at(-7), true }), want: at(-7), estimated: true},
		"created after end":          {worker: job(func(w *Worker) { w.CreatedAt = at(1) })},
		"created after end, handled": {worker: job(func(w *Worker) { w.CreatedAt, w.StartedAt = at(1), at(2) }), want: at(2), estimated: true},
		"job not ended":              {worker: job(func(w *Worker) { w.CompletedAt = time.Time{} })},
		"failed, no start":           {worker: job(func(w *Worker) { w.JobResult = "failed" })},
		"failed, late start":         {worker: job(func(w *Worker) { w.JobResult, w.StartedAt = "failed", at(1) }), want: at(-9), estimated: true},
		"failed, GitHub's start":     {worker: job(func(w *Worker) { w.JobResult = "failed" }), reported: at(-4), want: at(-4)},
		"failed, start stored":       {worker: job(func(w *Worker) { w.JobResult, w.GitHubStartedAt = "failed", at(-4) }), want: at(-4)},
		"no result":                  {worker: job(func(w *Worker) { w.JobResult = "completed" }), want: at(-9), estimated: true},
		"no result, older record":    {worker: job(func(w *Worker) { w.JobResult = "" }), want: at(-9), estimated: true},
		"cancelled, no start":        {worker: job(func(w *Worker) { w.JobResult = "canceled" })},
		"cancelled, late start":      {worker: job(func(w *Worker) { w.JobResult, w.StartedAt = "canceled", at(1) }), want: at(-9), estimated: true},
		"no job":                     {worker: job(func(w *Worker) { w.JobID = "" })},
	} {
		t.Run(name, func(t *testing.T) {
			w := tc.worker
			w.SettleJobStart(tc.reported)
			if !w.StartedAt.Equal(tc.want) || w.StartedAtEstimated != tc.estimated {
				t.Errorf("start %v estimated=%v, want %v %v", w.StartedAt, w.StartedAtEstimated, tc.want, tc.estimated)
			}
			if !w.CompletedAt.Equal(tc.worker.CompletedAt) {
				t.Errorf("end moved to %v", w.CompletedAt)
			}
		})
	}
}

// The mark is only stored when it is set, so other records keep their form.
func TestEstimatedStartIsStoredOnlyWhenSet(t *testing.T) {
	for _, estimated := range []bool{false, true} {
		raw, err := json.Marshal(Worker{StartedAtEstimated: estimated})
		if err != nil || strings.Contains(string(raw), `"startedAtEstimated":true`) != estimated || strings.Contains(string(raw), "startedAtEstimated") != estimated {
			t.Errorf("estimated=%v: %s (%v)", estimated, raw, err)
		}
	}
}

// A missing result counts as success everywhere, also as proof that a job ran.
func TestMissingResultCountsAsStarted(t *testing.T) {
	now := time.Now()
	for _, tc := range []struct {
		w                  Worker
		succeeded, started bool
	}{
		{Worker{JobID: "1", JobResult: "completed", CompletedAt: now}, true, true},
		{Worker{JobID: "1", CompletedAt: now}, true, true},
		{Worker{JobID: "1", JobResult: "failed", CompletedAt: now}, false, true},
		{Worker{JobID: "1", JobResult: "canceled", CompletedAt: now}, false, false},
		{Worker{JobID: "1", CompletedAt: now, FailedAt: now}, false, false},
		{Worker{JobID: "1"}, false, false},
		{Worker{CompletedAt: now}, true, false},
		{Worker{JobID: "1", CompletedAt: now, State: WorkerFailed}, true, false},
	} {
		if tc.w.JobSucceeded() != tc.succeeded || tc.w.JobStarted() != tc.started {
			t.Errorf("%+v: succeeded=%v started=%v", tc.w, tc.w.JobSucceeded(), tc.w.JobStarted())
		}
	}
}

// Evidence needs GitHub's own statement, so a missing result is refused even
// though JobSucceeded accepts it.
func TestExplicitSuccessNeedsGitHubsResult(t *testing.T) {
	for result, want := range map[string]bool{
		"succeeded": true, "success": true, " Succeeded ": true,
		"completed": false, "": false, "failed": false, "failure": false, "canceled": false, "cancelled": false,
		"skipped": false, "neutral": false, "idle-removed": false, "succeededWithIssues": false,
	} {
		if got := ExplicitSuccess(result); got != want {
			t.Errorf("ExplicitSuccess(%q) = %v, want %v", result, got, want)
		}
	}
}
