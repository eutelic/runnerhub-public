package infraretry

import (
	"strings"
	"time"

	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/githubrunner"
	"github.com/eutelic/runnerhub/internal/store"
)

// Kinds of evidence that infrastructure, not the job, ended a worker.
const (
	evidenceHostOffline  = "host_offline"
	evidenceWorkerGone   = "worker_gone"
	evidenceUnobservable = "worker_unobservable"
	evidenceForcedUpdate = "forced_agent_update"
)

var evidenceText = map[string]string{
	evidenceHostOffline:  "its host went offline",
	evidenceWorkerGone:   "the host reported the worker gone",
	evidenceUnobservable: "RunnerHub removed the worker after its host could not inspect it",
	evidenceForcedUpdate: "a forced agent update removed the worker",
}

// lossOf returns evidence that a worker was lost while a job was in progress
// on it. It uses only RunnerHub's own records. Anything that could also be the
// job's doing is not evidence: a non-zero exit code, or a native runner or
// microVM that stopped without anyone seeing how. heard is when the host was
// last heard from, and listeningSince is since when the control plane has been
// able to hear from hosts.
func lossOf(w core.Worker, host core.Host, hostKnown bool, heard, listeningSince, now time.Time) (evidence string, lostAt time.Time, ok bool) {
	if w.StartedAt.IsZero() || !w.CompletedAt.IsZero() || w.JobResult != "" || w.WorkflowRunID <= 0 || strings.TrimSpace(w.RunnerName) == "" || oomKilled(w) {
		return "", time.Time{}, false
	}
	if w.State == core.WorkerBusy {
		if !hostKnown || host.State != core.HostOffline || host.LastSeenAt.IsZero() {
			return "", time.Time{}, false
		}
		// Silence counts only while RunnerHub was there to listen.
		if now.Sub(later(heard, listeningSince)) < hostQuiet {
			return "", time.Time{}, false
		}
		return evidenceHostOffline, heard, !heard.Before(w.StartedAt)
	}
	lostAt = w.FailedAt
	switch {
	case w.ProviderGoneBeforeCleanup:
		evidence = evidenceWorkerGone
	case strings.HasPrefix(w.FailureReason, core.ForcedAgentUpdateReasonPrefix):
		evidence, lostAt = evidenceForcedUpdate, w.ForcedUpdateAt
	case strings.HasPrefix(w.FailureReason, core.InspectionLostReasonPrefix):
		evidence = evidenceUnobservable
	default:
		return "", time.Time{}, false
	}
	return evidence, lostAt, !lostAt.Before(w.StartedAt)
}

// lastHeard returns when RunnerHub last heard from a host. An agent whose
// heartbeats fail can still report on its workers, so a report about any of them
// counts, also when it says that the worker could not be inspected.
func lastHeard(host core.Host, workers []core.Worker) time.Time {
	heard := host.LastSeenAt
	for _, w := range workers {
		if w.HostID == host.ID {
			// Workers saved by older versions have no AgentHeardAt.
			heard = later(heard, later(w.ProviderSeenAt, w.AgentHeardAt))
		}
	}
	return heard
}

func oomKilled(w core.Worker) bool {
	d := w.JobDiagnostics
	return w.ProviderOOMKilled || d != nil && (d.Trigger == core.JobDiagnosticsOOMKilled || d.Runner.OOMKilled || d.DinD != nil && d.DinD.OOMKilled)
}

// workerBlock returns what RunnerHub learned about the worker since the loss
// that rules a re-run out, or "".
func workerBlock(w core.Worker, l store.InfraRetry) string {
	switch {
	case w.WorkflowRunID != l.RunID:
		return "the worker's job identity changed"
	case oomKilled(w):
		return "the worker ran out of its own memory limit"
	case w.ProviderExitCode != nil && *w.ProviderExitCode == 0:
		return "the runner turned out to have exited normally"
	}
	switch strings.ToLower(strings.TrimSpace(w.JobResult)) {
	case "", "failed", "failure":
		return ""
	default:
		return "the job's reported result is " + strings.ToLower(strings.TrimSpace(w.JobResult)) + ", not a failure"
	}
}

// goneWhenHostReturned reports whether RunnerHub has proof that the worker was
// already gone when its host came back: the job had no result yet, the host
// reported the worker absent, and no inspection since the loss was recorded
// still found it. The loss is only recorded while the host is offline.
// ProviderGoneBeforeCleanup alone is weaker: the worker can have outlived the
// outage and disappeared later.
func goneWhenHostReturned(w core.Worker, l store.InfraRetry) bool {
	return w.ProviderGoneBeforeCleanup && !w.ProviderGoneAt.IsZero() && !w.ProviderSeenAt.After(l.CreatedAt)
}

type verdict int

const (
	skip verdict = iota // final
	wait
	rerun
)

// judge compares GitHub's view of the run with the recorded loss. Every
// condition must hold for a re-run; anything unclear is a skip.
func judge(w core.Worker, l store.InfraRetry, run githubrunner.WorkflowRunMetadata, jobs []githubrunner.WorkflowJob, now time.Time) (verdict, string, githubrunner.WorkflowJob) {
	job, found := githubrunner.MatchWorkerJob(w, jobs)
	switch {
	case !found || job.ID <= 0:
		return skip, "GitHub's current attempt has no job that uniquely matches this worker", job
	case job.StartedAt.IsZero() || run.Attempt > 1 && (run.RunStartedAt.IsZero() || job.StartedAt.Before(run.RunStartedAt)):
		// A partial re-run copies earlier jobs into the new attempt.
		return skip, "the job did not run in the run's current attempt, so someone else already re-ran the run", job
	case job.Status != "completed":
		return wait, "GitHub still shows the job as " + job.Status, job
	}
	if reason := conclusionBlock(job); reason != "" {
		return skip, reason, job
	}
	switch {
	case job.CompletedAt.IsZero():
		return skip, "GitHub does not say when the job failed", job
	case job.StartedAt.After(l.LostAt):
		return skip, "the job started after the worker was last known to be running", job
	case !job.CompletedAt.After(l.LostAt):
		return skip, "the job had already failed when the worker was lost", job
	case now.Sub(job.CompletedAt) > maxFailureAge:
		return skip, "the job failed more than " + maxFailureAge.String() + " ago", job
	case run.Status != "completed":
		return wait, "GitHub can only re-run a job once the whole run has finished", job
	case run.Conclusion != "failure":
		return skip, "the run finished as " + run.Conclusion + ", not as a failure", job
	case now.Sub(job.CompletedAt) < settleTime:
		return wait, "the job failed moments ago; waiting for late reports from its host", job
	}
	return rerun, "", job
}

// conclusionBlock returns why GitHub's record of a completed job does not look
// like a lost runner, or "". GitHub marks such a job as failed and leaves the
// step that was running unfinished.
func conclusionBlock(job githubrunner.WorkflowJob) string {
	switch job.Conclusion {
	case "failure":
	case "cancelled":
		return "the job was cancelled; GitHub does not say whether by a person, a timeout or a lost runner"
	default:
		return "GitHub concluded the job as " + job.Conclusion + ", not as a failure"
	}
	unfinished := false
	for _, step := range job.Steps {
		switch {
		case step.Status != "completed":
			unfinished = true
		case step.Conclusion != "success" && step.Conclusion != "skipped" && step.Conclusion != "neutral":
			return "one of the job's own steps ended as " + step.Conclusion
		}
	}
	if !unfinished {
		return "GitHub shows no step that was interrupted"
	}
	return ""
}
