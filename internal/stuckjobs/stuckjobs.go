// Package stuckjobs decides whether a GitHub Actions job that is still queued
// is stuck: it has waited longer than a threshold, no RunnerHub worker has been
// assigned to it, and its labels match a pool we manage. The package performs
// no I/O; callers gather inputs and act on the returned Decision.
package stuckjobs

import (
	"slices"
	"strings"
	"time"
)

// Decision is the outcome of evaluating one queued job.
type Decision string

const (
	// DecisionIgnore means the job is not one RunnerHub can serve.
	DecisionIgnore Decision = "ignore"
	// DecisionWait means the job is queued but not yet old enough, or a
	// worker is already assigned.
	DecisionWait Decision = "wait"
	// DecisionRetrigger means the job is stuck and may be re-run.
	DecisionRetrigger Decision = "retrigger"
	// DecisionGiveUp means the job is stuck but the retry cap was reached.
	// Callers should surface this to an operator instead of retrying.
	DecisionGiveUp Decision = "give_up"
)

// Job is one queued workflow job as reported by GitHub.
type Job struct {
	RunID    int64
	Attempt  int
	JobID    int64
	Name     string
	Labels   []string
	QueuedAt time.Time
}

// Policy controls when a queued job counts as stuck.
type Policy struct {
	// Threshold is how long a job may stay queued before it is stuck.
	Threshold time.Duration
	// MaxRetriggersPerRun caps automatic re-runs for one workflow run.
	MaxRetriggersPerRun int
}

// DefaultPolicy is conservative: five minutes queued, two retries per run.
func DefaultPolicy() Policy {
	return Policy{Threshold: 5 * time.Minute, MaxRetriggersPerRun: 2}
}

// Evaluate returns what to do with a single queued job.
//
//   - poolLabels: the labels the pool's scale set answers to, including its name.
//   - assigned: true when a RunnerHub worker or listener assignment already
//     exists for this job. Capacity-bound jobs must not be retriggered.
//   - retriggers: how many automatic re-runs have already been made for this
//     run.
func Evaluate(job Job, poolLabels []string, assigned bool, retriggers int, now time.Time, p Policy) Decision {
	if !labelsServable(job.Labels, poolLabels) {
		return DecisionIgnore
	}
	if assigned {
		return DecisionWait
	}
	// Without a queue time the job's age is unknown, so never call it stuck.
	if job.QueuedAt.IsZero() || now.Sub(job.QueuedAt) < p.Threshold {
		return DecisionWait
	}
	if retriggers >= p.MaxRetriggersPerRun {
		return DecisionGiveUp
	}
	return DecisionRetrigger
}

// labelsServable reports whether the pool offers every requested label. Scale
// sets do not implicitly add self-hosted, OS or architecture labels, so none
// are assumed: a job asking for [pool, windows] is not for a pool without it.
func labelsServable(jobLabels, poolLabels []string) bool {
	if len(jobLabels) == 0 {
		return false
	}
	for _, want := range jobLabels {
		if !slices.ContainsFunc(poolLabels, func(have string) bool { return strings.EqualFold(want, have) }) {
			return false
		}
	}
	return true
}
