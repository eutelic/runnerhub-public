package core

import (
	"fmt"
	"time"
)

const (
	// runnerRefusalLimit refusals in a row stop new workers for a runner.
	runnerRefusalLimit = 3
	// RunnerRefusalRetry is how long such a runner rests before one worker tries
	// it again. It also covers images whose reference stays the same when they
	// are rebuilt, and hosts whose runner was updated.
	RunnerRefusalRetry = 30 * time.Minute
	// runnerAcceptedAfter is how long a runner must live to show that GitHub
	// accepted it. A refused one exits within seconds.
	runnerAcceptedAfter = time.Minute
	// RunnerRefusalWindow is how far back workers matter to new admissions. It
	// is long enough to keep a resting runner over the limit between retries.
	RunnerRefusalWindow = 6 * RunnerRefusalRetry
	// Times further ahead than this were written before the clock was set back.
	runnerClockSlack = time.Minute
)

// RunnerImage returns the image that supplies the Actions runner, or "" if the
// host does: its runner folder, VM template or root filesystem.
func RunnerImage(isolation IsolationMode, image string) string {
	switch isolation {
	case IsolationHostPersistent, IsolationMicroVM, IsolationVMProvider:
		return ""
	}
	return image
}

// RunnerSource identifies the runner installation that a worker used.
func RunnerSource(w Worker) string {
	if image := RunnerImage(w.Isolation, w.Image); image != "" {
		return RunnerImageSource(image)
	}
	return "host:" + w.HostID + ":" + string(w.Isolation)
}

// RunnerImageSource is the RunnerSource of every worker with this image.
func RunnerImageSource(image string) string { return "image:" + image }

// RunnerRefusal says that GitHub refuses the runner version of one source and
// has accepted no newer worker of it since.
type RunnerRefusal struct {
	Version  string
	Refused  int // workers in a row
	LastAt   time.Time
	Testing  bool // a worker created since then may still be refused
	OnHost   bool // the host supplies the runner
	accepted time.Time
}

// RunnerRefusals returns the refused sources among recent workers. Workers must
// include deleted ones, because a refused worker is cleaned up at once.
func RunnerRefusals(workers []Worker, now time.Time) map[string]RunnerRefusal {
	latest := now.Add(runnerClockSlack)
	out := map[string]RunnerRefusal{}
	for _, w := range workers {
		if source := RunnerSource(w); runnerAccepted(w) && !w.CreatedAt.After(latest) {
			r := out[source]
			if w.CreatedAt.After(r.accepted) {
				r.accepted = w.CreatedAt
			}
			out[source] = r
		}
	}
	for _, w := range workers {
		source := RunnerSource(w)
		r := out[source]
		if w.RefusedRunnerVersion == "" || !w.CreatedAt.After(r.accepted) || w.CreatedAt.After(latest) || w.FailedAt.After(latest) {
			continue
		}
		r.Refused++
		r.OnHost = RunnerImage(w.Isolation, w.Image) == ""
		if w.FailedAt.After(r.LastAt) {
			r.LastAt, r.Version = w.FailedAt, w.RefusedRunnerVersion
		}
		out[source] = r
	}
	for source, r := range out {
		if r.Refused == 0 {
			delete(out, source)
		}
	}
	for _, w := range workers {
		source := RunnerSource(w)
		if r, ok := out[source]; ok && w.CreatedAt.After(r.LastAt) && beforeExit(w.State) {
			r.Testing = true
			out[source] = r
		}
	}
	return out
}

// beforeExit reports whether the worker's runner may still start or run.
func beforeExit(state WorkerState) bool {
	switch state {
	case WorkerRequested, WorkerProvisioning, WorkerStarting, WorkerRegistering, WorkerReady, WorkerBusy:
		return true
	}
	return false
}

// runnerAccepted reports whether GitHub accepted the worker's runner. An exit
// alone proves nothing, however late it was seen: an older agent reports a
// refusal as a clean exit.
func runnerAccepted(w Worker) bool {
	if w.RefusedRunnerVersion != "" {
		return false
	}
	aliveAt := w.ProviderSeenAt
	switch {
	case w.JobStarted():
		return true
	case w.JobResult == "idle-removed":
		aliveAt = w.CompletedAt
	case !beforeExit(w.State):
		return false
	}
	return !w.RegistrationStartedAt.IsZero() && aliveAt.Sub(w.RegistrationStartedAt) >= runnerAcceptedAfter
}

// Repeated reports whether the source was refused often enough to hold it.
func (r RunnerRefusal) Repeated() bool { return r.Refused >= runnerRefusalLimit }

// Blocked explains why the source may not get another worker now, or returns "".
func (r RunnerRefusal) Blocked(now time.Time) string {
	if !r.Repeated() {
		return ""
	}
	why := fmt.Sprintf("GitHub refuses runner version %s because it is too old", r.Version)
	if r.Testing {
		return why + "; one worker is testing it again"
	}
	if retry := r.LastAt.Add(RunnerRefusalRetry); now.Before(retry) {
		what := "the pool's runner image"
		if r.OnHost {
			what = "the runner on this host"
		}
		return why + "; update " + what + " (next test at " + retry.UTC().Format("2 Jan 15:04 MST") + ")"
	}
	return ""
}

// HoldRefusedRunners sets HeldRunners on hosts whose own runner GitHub refuses,
// so that only those hosts are skipped. Workers are as for RunnerRefusals.
func HoldRefusedRunners(hosts []Host, workers []Worker, now time.Time) {
	refusals := RunnerRefusals(workers, now)
	held := map[string]map[IsolationMode]string{}
	for _, w := range workers {
		r := refusals[RunnerSource(w)]
		if reason := r.Blocked(now); r.OnHost && reason != "" {
			if held[w.HostID] == nil {
				held[w.HostID] = map[IsolationMode]string{}
			}
			held[w.HostID][w.Isolation] = reason
		}
	}
	for i := range hosts {
		hosts[i].HeldRunners = held[hosts[i].ID]
	}
}
