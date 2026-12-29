package core

import (
	"slices"
	"time"
)

const (
	// startFailureWindow leaves room for creates that take minutes to fail.
	startFailureWindow = 10 * time.Minute
	// Workers created together fail together. That is one failure.
	startFailureBurst = 5 * time.Second
	// RunnerStartRetryDelay is the wait after the latest failure.
	RunnerStartRetryDelay = time.Minute
	// RunnerStartWindow includes the failures that triggered an active wait.
	RunnerStartWindow = startFailureWindow + RunnerStartRetryDelay
)

// RunnerStartKey names the workers that share a wait. Use NewRunnerStartKey.
type RunnerStartKey struct {
	PoolID    string
	Image     string
	Isolation IsolationMode
}

// NewRunnerStartKey ignores the image if the host supplies the runner.
func NewRunnerStartKey(poolID string, isolation IsolationMode, image string) RunnerStartKey {
	return RunnerStartKey{poolID, RunnerImage(isolation, image), isolation}
}

// failedStart reports a worker that its host could not create, or whose
// runner exited early.
func failedStart(w Worker) bool {
	return w.CreateFailed && !w.HasJobEvidence() && !w.FailedAt.IsZero() || earlyExit(w)
}

// A runner that crashes can exit with an error or, through the start script,
// with code 0. Neither is evidence that GitHub refuses the image on every
// host. An interrupted or killed container says nothing about the runner.
func earlyExit(w Worker) bool {
	return (w.Isolation == IsolationContainerTrusted || w.Isolation == IsolationContainerDinD) &&
		w.GitHubRunnerID > 0 && w.Image != "" && w.RefusedRunnerVersion == "" &&
		w.ProviderExitCode != nil && !stoppedFromOutside(*w.ProviderExitCode) && !w.ProviderOOMKilled &&
		!w.HasJobEvidence() && w.RegisteredAt.IsZero() && !w.RegistrationStartedAt.IsZero() &&
		!w.FailedAt.Before(w.RegistrationStartedAt) && w.FailedAt.Sub(w.RegistrationStartedAt) <= time.Minute
}

// Exit codes after SIGINT, SIGKILL and SIGTERM. The store's query in
// holdRefusedRunners skips the same codes.
func stoppedFromOutside(code int) bool {
	return code == 130 || code == 137 || code == 143
}

// HoldFailedStarts slows replacement only where workers repeatedly fail to
// start, so that other hosts get the next attempts. The input includes
// deleted workers in any order.
func HoldFailedStarts(hosts []Host, workers []Worker, now time.Time) {
	type source struct {
		host string
		RunnerStartKey
	}
	key := func(w Worker) source {
		return source{w.HostID, NewRunnerStartKey(w.PoolID, w.Isolation, w.Image)}
	}
	registered := make(map[source]time.Time)
	failures := make(map[source][]startFailure)
	for _, w := range workers {
		k := key(w)
		if !w.RegisteredAt.After(now) && w.RegisteredAt.After(registered[k]) {
			registered[k] = w.RegisteredAt
		}
		if !w.FailedAt.After(now) && w.FailedAt.After(now.Add(-RunnerStartWindow)) && failedStart(w) {
			failures[k] = append(failures[k], startFailure{w.FailedAt, w.CreateFailed && w.ImagePullTimedOut})
		}
	}
	held := make(map[string]map[RunnerStartKey]time.Time)
	for k, failed := range failures {
		slices.SortFunc(failed, func(a, b startFailure) int { return a.at.Compare(b.at) })
		retry := failed[len(failed)-1].at.Add(RunnerStartRetryDelay)
		if !retry.After(now) || !repeatedFailure(failed, registered[k]) {
			continue
		}
		if held[k.host] == nil {
			held[k.host] = make(map[RunnerStartKey]time.Time)
		}
		held[k.host][k.RunnerStartKey] = retry
	}
	for i := range hosts {
		hosts[i].RunnerStartRetries = held[hosts[i].ID]
	}
}

type startFailure struct {
	at          time.Time
	pullTimeout bool
}

// repeatedFailure looks for three failures since the last success, or one
// image download that ran into its time limit. Three of those do not fit in
// the window, and each keeps a job from every other host. Sorted failures of
// one burst count once: a short problem while many jobs start proves little.
func repeatedFailure(failed []startFailure, success time.Time) bool {
	n, counted := 0, time.Time{}
	oldest := failed[len(failed)-1].at.Add(-startFailureWindow)
	for _, f := range failed {
		if !f.at.After(success) || !f.at.After(oldest) {
			continue
		}
		if f.pullTimeout {
			return true
		}
		if n == 0 || f.at.Sub(counted) > startFailureBurst {
			n, counted = n+1, f.at
		}
	}
	return n >= 3
}
