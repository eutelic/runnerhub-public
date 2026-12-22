package store

import (
	"context"
	"time"

	"github.com/eutelic/runnerhub/internal/core"
)

// WorkerCommandEvidence is the retained, payload-free record of one agent
// command for a worker. ResultReportedAt is when the agent acknowledged the
// command result; it is nil when no result was received.
type WorkerCommandEvidence struct {
	Type             string     `json:"type"`
	QueuedAt         time.Time  `json:"queuedAt"`
	ResultReportedAt *time.Time `json:"resultReportedAt,omitempty"`
	Attempts         int        `json:"attempts"`
}

// WorkerTimelineRecords are the durable records a server-side job timeline is
// derived from. No timestamps are copied: worker fields, agent commands and
// audit events remain the single sources of truth. Audit events are returned
// oldest-first and bounded; Truncated reports that older events were omitted.
type WorkerTimelineRecords struct {
	Commands  []WorkerCommandEvidence
	Audit     []core.AuditEvent
	Truncated bool
}

// JobTimelineReader is an optional store extension used by the job timeline
// API. Production SQLite implements it; lean test stores may not.
type JobTimelineReader interface {
	ReadWorkerTimelineRecords(ctx context.Context, workerID, hostID string) (WorkerTimelineRecords, error)
	ListWorkersByJobID(ctx context.Context, jobID string, limit int) ([]core.Worker, error)
}

// MaxWorkerTimelineAuditEvents bounds the audit events returned per worker.
const MaxWorkerTimelineAuditEvents = 100
