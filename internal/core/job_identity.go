package core

import (
	"regexp"
	"strings"
)

var brokerJobPattern = regexp.MustCompile("^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$")

// IsBrokerJobID recognizes the nonzero UUID used by scale-set messages.
func IsBrokerJobID(id string) bool {
	return len(id) == 36 && id != "00000000-0000-0000-0000-000000000000" && brokerJobPattern.MatchString(id)
}

// RESTJobID keeps the broker UUID available for callback replay checks.
// Legacy numeric job IDs remain authoritative. Malformed IDs deliberately
// reach the numeric matcher unchanged, so they cannot enable a name fallback.
func (w Worker) RESTJobID() string {
	id := strings.TrimSpace(w.JobID)
	if IsBrokerJobID(id) {
		return w.GitHubJobID
	}
	return id
}

// SameBusyAssignment fences completion evidence against a concurrent job change.
func (w Worker) SameBusyAssignment(current Worker) bool {
	return current.State == WorkerBusy && current.ID == w.ID && current.PoolID == w.PoolID &&
		current.Scope == w.Scope && current.Repository == w.Repository &&
		current.RunnerName == w.RunnerName && current.GitHubRunnerID == w.GitHubRunnerID &&
		current.WorkflowRunID == w.WorkflowRunID && current.WorkflowRunAttempt == w.WorkflowRunAttempt &&
		current.GitHubJobID == w.GitHubJobID && current.JobID == w.JobID && current.JobName == w.JobName
}
