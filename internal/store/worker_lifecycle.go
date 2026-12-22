package store

import (
	"context"
	"time"
)

// WorkerLifecycleEvidence contains retained command timestamps and authenticated
// delete outcomes. Request times describe the first retained queue entry, not
// provider execution, physical container deletion, or reclaimed host capacity.
// Missing timestamps and an empty report list mean evidence is unavailable,
// not that cleanup succeeded. Command payloads and audit details are excluded.
type WorkerLifecycleEvidence struct {
	CreateRequestedAt *time.Time     `json:"createRequestedAt,omitempty"`
	DeleteRequestedAt *time.Time     `json:"deleteRequestedAt,omitempty"`
	DeleteReports     []DeleteReport `json:"deleteReports"`
}

type DeleteReport struct {
	At      time.Time `json:"at"`
	Outcome string    `json:"outcome"`
}

type WorkerLifecycleReader interface {
	ReadWorkerLifecycle(context.Context, string, string) (WorkerLifecycleEvidence, error)
}
