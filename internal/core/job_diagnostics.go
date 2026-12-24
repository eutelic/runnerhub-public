package core

import (
	"slices"
	"time"
)

// MaxJobDiagnosticsLogBytes bounds each retained runner log tail.
const MaxJobDiagnosticsLogBytes = 8 << 10

// Why a job diagnostics capture was taken.
const (
	JobDiagnosticsNonZeroExit   = "non-zero-exit"
	JobDiagnosticsOOMKilled     = "oom-killed"
	JobDiagnosticsDinDExited    = "dind-exited"
	JobDiagnosticsWorkerCrashed = "job-process-crashed"
	JobDiagnosticsRunnerLost    = "runner-lost"
)

// Why the log tails of a capture were discarded. The logs are then empty.
const (
	JobDiagnosticsRedactionFailed = "redaction-failed"
	JobDiagnosticsLogsUnreadable  = "logs-unreadable"
	JobDiagnosticsLogsTooLarge    = "logs-too-large"
	JobDiagnosticsRejected        = "rejected-by-control-plane"
)

// ContainerExit is the exit metadata Docker keeps for one worker container.
type ContainerExit struct {
	Status     string    `json:"status"`
	ExitCode   *int      `json:"exitCode,omitempty"`
	OOMKilled  bool      `json:"oomKilled,omitempty"`
	StartedAt  time.Time `json:"startedAt,omitzero"`
	FinishedAt time.Time `json:"finishedAt,omitzero"`
}

// JobDiagnostics is the opt-in evidence kept for a worker that failed after it
// was given a job: exit metadata and filtered, redacted tails of the runner's
// own diagnostic logs. It never holds container stdout or step output.
type JobDiagnostics struct {
	// CapturedAt is set by the control plane, so retention does not depend on
	// the agent's clock.
	CapturedAt time.Time `json:"capturedAt,omitzero"`
	Trigger    string    `json:"trigger"`
	// JobProcessSeen means the runner had started a job process, which it does
	// only after GitHub gives it a job.
	JobProcessSeen bool           `json:"jobProcessSeen,omitempty"`
	Runner         ContainerExit  `json:"runner"`
	DinD           *ContainerExit `json:"dind,omitempty"`
	RunnerLog      string         `json:"runnerLog,omitempty"`
	WorkerLog      string         `json:"workerLog,omitempty"`
	Truncated      bool           `json:"truncated,omitempty"`
	Dropped        string         `json:"dropped,omitempty"`
}

// Drop discards the log tails and records why.
func (d *JobDiagnostics) Drop(reason string) {
	d.RunnerLog, d.WorkerLog, d.Truncated, d.Dropped = "", "", false, reason
}

var (
	jobDiagnosticsTriggers = []string{JobDiagnosticsNonZeroExit, JobDiagnosticsOOMKilled, JobDiagnosticsDinDExited, JobDiagnosticsWorkerCrashed, JobDiagnosticsRunnerLost}
	jobDiagnosticsDrops    = []string{"", JobDiagnosticsRedactionFailed, JobDiagnosticsLogsUnreadable, JobDiagnosticsLogsTooLarge, JobDiagnosticsRejected}
	containerStatuses      = []string{"", "created", "running", "paused", "restarting", "removing", "exited", "dead"}
)

// Valid reports whether d keeps to the bounds and fixed values that agents
// are required to send.
func (d *JobDiagnostics) Valid() bool {
	return slices.Contains(jobDiagnosticsTriggers, d.Trigger) && slices.Contains(jobDiagnosticsDrops, d.Dropped) &&
		slices.Contains(containerStatuses, d.Runner.Status) && (d.DinD == nil || slices.Contains(containerStatuses, d.DinD.Status)) &&
		len(d.RunnerLog) <= MaxJobDiagnosticsLogBytes && len(d.WorkerLog) <= MaxJobDiagnosticsLogBytes &&
		(d.Dropped == "" || d.RunnerLog == "" && d.WorkerLog == "")
}
