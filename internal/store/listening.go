package store

import (
	"context"
	"time"
)

// ListeningStore persists since when the control plane has been able to
// receive heartbeats; see core.Listening.
type ListeningStore interface {
	// NoteListening records that the control plane is listening at now.
	NoteListening(ctx context.Context, now time.Time) error
	// ListeningSince returns the start of the period that includes now, or now
	// itself if the record is missing or stops too long before it.
	ListeningSince(ctx context.Context, now time.Time) (time.Time, error)
}

var _ ListeningStore = (*SQLite)(nil)
