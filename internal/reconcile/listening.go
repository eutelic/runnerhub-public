package reconcile

import (
	"context"
	"log"
	"time"

	"github.com/eutelic/runnerhub/internal/store"
)

const listeningInterval = 30 * time.Second

// TrackListening records that the control plane can receive heartbeats, until
// ctx ends. Start it once the API accepts connections. It is separate from the
// reconciler's passes, because a slow GitHub can hold up a pass for minutes
// while heartbeats still arrive.
func TrackListening(ctx context.Context, st store.ListeningStore) {
	ticker := time.NewTicker(listeningInterval)
	defer ticker.Stop()
	for {
		// A failed write is retried at the next tick. If it keeps failing,
		// heartbeats cannot be stored either and the period rightly ends.
		if err := st.NoteListening(ctx, time.Now()); err != nil && ctx.Err() == nil {
			log.Printf("record listening time: %v", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// heardFor returns how long the control plane has been able to hear about
// something that last changed at the given time. Time before the current
// listening period does not count, as a result may just not have arrived.
func (r *Reconciler) heardFor(ctx context.Context, changed, now time.Time) time.Duration {
	st, ok := r.Store.(store.ListeningStore)
	if !ok {
		return now.Sub(changed)
	}
	since, err := st.ListeningSince(ctx, now)
	if err != nil {
		log.Printf("reconcile: read listening time: %v", err)
		return 0
	}
	if since.After(changed) {
		changed = since
	}
	return now.Sub(changed)
}
