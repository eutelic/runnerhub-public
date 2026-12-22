// Package storetest holds helpers for tests that use the store.
package storetest

import (
	"context"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/core"
)

// Listened gives the store a control plane that listened for d until the given
// time. Without it, no silence counts and nothing times out.
func Listened(t testing.TB, st interface {
	NoteListening(context.Context, time.Time) error
}, until time.Time, d time.Duration) {
	t.Helper()
	for at := until.Add(-d); ; at = at.Add(core.ListeningGap) {
		if at.After(until) {
			at = until
		}
		if err := st.NoteListening(context.Background(), at); err != nil {
			t.Fatal(err)
		}
		if at.Equal(until) {
			return
		}
	}
}
