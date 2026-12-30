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

type runnerStartSource struct {
	host string
	RunnerStartKey
}

func (w *Worker) runnerStartSource() runnerStartSource {
	return runnerStartSource{w.HostID, NewRunnerStartKey(w.PoolID, w.Isolation, w.Image)}
}

// Group the failures that still count after the last successful registration.
// Both placement and alerts read these from the ledger, including deleted workers.
func startFailures(workers []Worker, since, now time.Time) map[runnerStartSource][]*Worker {
	registered := make(map[runnerStartSource]time.Time)
	failures := make(map[runnerStartSource][]*Worker)
	for i := range workers {
		w := &workers[i]
		if !w.FailedAt.After(since) && !w.RegisteredAt.After(since) {
			continue
		}
		k := w.runnerStartSource()
		if !w.RegisteredAt.After(now) && w.RegisteredAt.After(registered[k]) {
			registered[k] = w.RegisteredAt
		}
		if !w.FailedAt.After(now) && w.FailedAt.After(since) && failedStart(*w) {
			failures[k] = append(failures[k], w)
		}
	}
	for k, failed := range failures {
		failed = slices.DeleteFunc(failed, func(w *Worker) bool { return !w.FailedAt.After(registered[k]) })
		if len(failed) == 0 {
			delete(failures, k)
			continue
		}
		slices.SortFunc(failed, func(a, b *Worker) int { return a.FailedAt.Compare(b.FailedAt) })
		failures[k] = failed
	}
	return failures
}

// HoldFailedStarts slows replacement only where workers repeatedly fail to
// start, so that other hosts get the next attempts. The input includes
// deleted workers in any order.
func HoldFailedStarts(hosts []Host, workers []Worker, now time.Time) {
	held := make(map[string]map[RunnerStartKey]time.Time)
	for k, failed := range startFailures(workers, now.Add(-RunnerStartWindow), now) {
		retry := failed[len(failed)-1].FailedAt.Add(RunnerStartRetryDelay)
		if !retry.After(now) || !repeatedFailure(failed) {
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

// repeatedFailure looks for three failures since the last success, or one
// image download that ran into its time limit. Three of those do not fit in
// the window, and each keeps a job from every other host. Sorted failures of
// one burst count once: a short problem while many jobs start proves little.
func repeatedFailure(failed []*Worker) bool {
	n, counted := 0, time.Time{}
	oldest := failed[len(failed)-1].FailedAt.Add(-startFailureWindow)
	for _, f := range failed {
		if !f.FailedAt.After(oldest) {
			continue
		}
		if f.CreateFailed && f.ImagePullTimedOut {
			return true
		}
		if n == 0 || f.FailedAt.Sub(counted) > startFailureBurst {
			n, counted = n+1, f.FailedAt
			if n == 3 {
				return true
			}
		}
	}
	return false
}

// RunnerStartLoop describes repeated one-minute pauses for the same host and
// runner. Latest is the worker whose failure triggered the most recent pause.
type RunnerStartLoop struct {
	Since  time.Time
	Latest *Worker
}

// RunnerStartLoops replays the pauses instead of relying on a monitor sampling
// during each one. Allow a minute after a pause to launch the next attempt.
func RunnerStartLoops(workers []Worker, now time.Time) []RunnerStartLoop {
	const gap = 2 * RunnerStartRetryDelay
	var loops []RunnerStartLoop
	// Include the failures needed to establish the first pause, even when a
	// slow create (such as a timed-out image pull) spans most of a window.
	failures := startFailures(workers, now.Add(-3*startFailureWindow), now)
	if len(failures) == 0 {
		return nil
	}
	// A slow image download can outlast the alert recovery window. Keep
	// counting a retry that started promptly and is still being created.
	retrying := make(map[runnerStartSource]bool)
	for i := range workers {
		w := &workers[i]
		if w.State != WorkerProvisioning || w.CreatedAt.After(now) || now.Sub(w.CreatedAt) > startFailureWindow {
			continue
		}
		k := w.runnerStartSource()
		if failed := failures[k]; len(failed) > 0 {
			delay := w.CreatedAt.Sub(failed[len(failed)-1].FailedAt)
			if delay > 0 && delay <= gap {
				retrying[k] = true
			}
		}
	}
	for k, failed := range failures {
		last := failed[len(failed)-1]
		if (now.Sub(last.FailedAt) >= gap && !retrying[k]) || !repeatedFailure(failed) {
			continue
		}
		first := last
		for i := len(failed) - 2; i >= 0; i-- {
			prev := failed[i]
			// Count the wait for the next attempt, not time spent creating it.
			if first.FailedAt.Sub(prev.FailedAt) > gap &&
				(!first.CreatedAt.After(prev.FailedAt) || first.CreatedAt.Sub(prev.FailedAt) > gap) {
				break
			}
			if repeatedFailure(failed[:i+1]) {
				first = prev
			}
		}
		if first != last && now.Sub(first.FailedAt) >= startFailureWindow {
			loops = append(loops, RunnerStartLoop{Since: first.FailedAt, Latest: last})
		}
	}
	return loops
}
