package store

import (
	"context"
	"time"

	"github.com/eutelic/runnerhub/internal/core"
)

// InfraRetryActor is the audit actor of the infrastructure retry watchdog.
const InfraRetryActor = "infra-retry-watchdog"

// Kinds of InfraRetry.
const (
	InfraRetryLoss  = "loss"  // a worker was lost with a job in progress
	InfraRetryRerun = "rerun" // RunnerHub asked GitHub to re-run one job of a run
)

// InfraRetry is a durable record of the infrastructure retry watchdog. A rerun
// is written before the request is sent, and its ID names the workflow run, so
// no run is ever re-run twice, also across restarts.
type InfraRetry struct {
	ID       string `json:"id"`
	Kind     string `json:"kind"`
	State    string `json:"state"`
	Evidence string `json:"evidence,omitempty"`
	Repo     string `json:"repo"`
	PoolID   string `json:"poolId,omitempty"`
	HostID   string `json:"hostId,omitempty"`
	WorkerID string `json:"workerId"`
	RunID    int64  `json:"runId"`
	Attempt  int    `json:"attempt,omitempty"`
	JobID    int64  `json:"jobId,omitempty"`
	JobName  string `json:"jobName,omitempty"`
	Detail   string `json:"detail,omitempty"`
	// Waits lists the causes of waiting that are already in the audit log.
	Waits []string `json:"waits,omitempty"`
	// LostAt is when the worker was last known to be fine (host offline) or
	// first known to be gone.
	LostAt time.Time `json:"lostAt,omitzero"`
	// HostBackAt is when RunnerHub first noticed that an offline host had been
	// heard from again. It is never cleared.
	HostBackAt time.Time `json:"hostBackAt,omitzero"`
	CreatedAt  time.Time `json:"createdAt"`
	UpdatedAt  time.Time `json:"updatedAt"`
	// ClockCheckedAt and UncorrectedAt are used by CorrectDates.
	ClockCheckedAt time.Time `json:"clockCheckedAt,omitzero"`
	UncorrectedAt  time.Time `json:"uncorrectedAt,omitzero"`
}

// InfraRetryStore persists the watchdog's records and reads back its audit trail.
type InfraRetryStore interface {
	// ClaimInfraRetry records a new entry. It returns false when the ID already
	// exists, in which case the caller must not act.
	ClaimInfraRetry(context.Context, InfraRetry) (bool, error)
	UpdateInfraRetry(context.Context, InfraRetry) error
	DeleteInfraRetry(context.Context, string) error
	// ListInfraRetries returns all retained records, oldest first.
	ListInfraRetries(context.Context) ([]InfraRetry, error)
	// ListInfraRetryEvents returns the watchdog's audit events, newest first.
	ListInfraRetryEvents(context.Context, int) ([]core.AuditEvent, error)
}
