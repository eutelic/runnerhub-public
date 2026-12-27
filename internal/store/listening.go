package store

import (
	"context"
	"errors"
	"time"

	"github.com/eutelic/runnerhub/internal/core"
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

// CleanupListening is how long the control plane must have been listening without
// a break before the clean-ups that are on by default trust the clock. That is
// long enough for time synchronization to correct it. It is much shorter than
// HistoryListening, so that a machine that is off every night still cleans up.
const CleanupListening = 6 * time.Hour

// ListenedFor returns how long the control plane has been listening without a
// break or a clock change. It returns an error if that is not known, for example
// because st is not a ListeningStore.
func ListenedFor(ctx context.Context, st any, now time.Time) (time.Duration, error) {
	listening, ok := st.(ListeningStore)
	if !ok {
		return 0, errors.New("the store does not record listening time")
	}
	since, err := listening.ListeningSince(ctx, now)
	if err != nil {
		return 0, err
	}
	return now.Sub(since), nil
}

// CorrectDates repairs the dates of a record that was written while the clock was
// wrong. It reports whether the record changed and must be saved. Saving it keeps
// a date from counting a second time when the clock reaches it.
//
// A date in the future means that the clock was ahead and was then corrected. The
// record is older than that correction, and since then the control plane has been
// listening. But the clock may as well be wrong now. So until it is trusted,
// checked holds when the record was last looked at, and a break or a clock change
// since then doesn't make the record any older. Checked is zero otherwise.
//
// A corrected date can be too early, because the clock may have been right when
// the record was written and behind when it was corrected. So uncorrected keeps
// the latest date that was replaced, and a record may only be deleted once that
// is old enough too.
func CorrectDates(now time.Time, listened time.Duration, checked, uncorrected *time.Time, dates ...*time.Time) bool {
	set := func(at *time.Time, to time.Time) {
		if at.After(*uncorrected) {
			*uncorrected = *at
		}
		*at = to
	}
	if step := now.Sub(*checked); !checked.IsZero() && (step < 0 || step > max(core.ListeningGap, listened)) {
		for _, at := range dates {
			set(at, at.Add(step))
		}
	}
	changed := !checked.IsZero()
	for _, at := range dates {
		if at.Sub(now) > core.ListeningGap {
			set(at, now.Add(-listened))
			changed = true
		}
	}
	*checked = time.Time{}
	if changed && listened < CleanupListening {
		*checked = now
	}
	return changed
}

var _ ListeningStore = (*SQLite)(nil)
