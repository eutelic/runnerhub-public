package core

import "time"

// ListeningGap is how long the control plane may be away before the time it
// spent listening is counted again from zero. A shorter restart does not
// interrupt the count, so occasional restarts cannot keep a dead host alive.
const ListeningGap = 5 * time.Minute

// Listening records since when the control plane has been able to receive
// heartbeats. Silence only says something about a host while it was listening:
// not while it was stopped, its machine was suspended or its database was an
// old backup. All of these, and a changed clock, leave a gap before Last.
type Listening struct {
	Since time.Time `json:"since"`
	Last  time.Time `json:"last"`
}

// SinceAt returns the start of the listening period that includes now, or now
// itself if there is none.
func (l Listening) SinceAt(now time.Time) time.Time {
	// Drop the monotonic reading: it stands still while a machine is suspended.
	now = now.Round(0).UTC()
	if l.Since.IsZero() || l.Since.After(now) || now.Sub(l.Last).Abs() > ListeningGap {
		return now
	}
	return l.Since
}

// Note extends the record to now.
func (l Listening) Note(now time.Time) Listening {
	return Listening{Since: l.SinceAt(now), Last: now.Round(0).UTC()}
}
