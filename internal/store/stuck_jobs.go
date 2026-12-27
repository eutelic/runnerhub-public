package store

import (
	"context"
	"time"

	"github.com/eutelic/runnerhub/internal/core"
)

// StuckJobActor is the audit actor of the stuck-job watchdog.
const StuckJobActor = "stuck-job-watchdog"

// Kinds of StuckJobAction.
const (
	StuckJobRefresh = "refresh_listener" // reopen a pool's GitHub message session
	StuckJobRerun   = "rerun"            // cancel and re-run a workflow run
	StuckJobBreaker = "breaker"          // stop acting until ExpiresAt
)

// StuckJobAction is the durable record of one thing the stuck-job watchdog did.
// It is written before the action, so limits hold across restarts and an
// interrupted action is never repeated.
type StuckJobAction struct {
	ID        string    `json:"id"`
	Kind      string    `json:"kind"`
	State     string    `json:"state"`
	Repo      string    `json:"repo,omitempty"`
	PoolID    string    `json:"poolId,omitempty"`
	RunID     int64     `json:"runId,omitempty"`
	Attempt   int       `json:"attempt,omitempty"`
	JobID     int64     `json:"jobId,omitempty"`
	Detail    string    `json:"detail,omitempty"`
	CreatedAt time.Time `json:"createdAt"`
	UpdatedAt time.Time `json:"updatedAt"`
	ExpiresAt time.Time `json:"expiresAt,omitzero"`
	// ClockCheckedAt and UncorrectedAt are used by CorrectDates.
	ClockCheckedAt time.Time `json:"clockCheckedAt,omitzero"`
	UncorrectedAt  time.Time `json:"uncorrectedAt,omitzero"`
}

// StuckJobStore persists the watchdog's actions and reads back its audit trail.
type StuckJobStore interface {
	// ClaimStuckJobAction records a new action. It returns false when the ID
	// already exists, in which case the caller must not act.
	ClaimStuckJobAction(context.Context, StuckJobAction) (bool, error)
	UpdateStuckJobAction(context.Context, StuckJobAction) error
	DeleteStuckJobAction(context.Context, string) error
	// ListStuckJobActions returns all retained actions in the order in which
	// they were claimed. Their dates can be wrong.
	ListStuckJobActions(context.Context) ([]StuckJobAction, error)
	// ListStuckJobEvents returns the watchdog's audit events, newest first.
	ListStuckJobEvents(context.Context, int) ([]core.AuditEvent, error)
}
