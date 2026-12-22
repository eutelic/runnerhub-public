package store

import (
	"context"

	"github.com/eutelic/runnerhub/internal/core"
)

// UnmatchedScaleEventReader is an optional store extension used by the job
// timeline API to show ignored listener callbacks that named a GitHub job but
// may not belong to any of that job's worker attempts.
type UnmatchedScaleEventReader interface {
	// ListUnmatchedScaleEvents returns ignored scale_event audit rows whose
	// recorded job_id token equals jobID, newest first. Rows recorded against
	// any of excludeResourceIDs (the job's known worker attempts) are skipped
	// before the limit is applied.
	ListUnmatchedScaleEvents(ctx context.Context, jobID string, excludeResourceIDs []string, limit int) ([]core.AuditEvent, error)
}

// MaxUnmatchedScaleEvents bounds the rows ListUnmatchedScaleEvents returns.
const MaxUnmatchedScaleEvents = 50
