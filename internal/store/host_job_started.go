package store

import (
	"context"
	"errors"
	"log"

	"github.com/eutelic/runnerhub/internal/core"
)

var errNothingToReset = errors.New("no automatic wake to reset")

// NoteJobStarted resets the host's count of failed automatic wakes if a job is
// first seen to have started on the worker. Call it before saving the worker,
// so that a crash in between only repeats it. A failure is logged. The host then
// keeps its count: it waits for the cooldown or, at the limit, stays paused
// until another job starts on it or its wake settings are saved.
func NoteJobStarted(ctx context.Context, st Store, before, after core.Worker) {
	if after.HostID == "" || before.JobStarted() || !after.JobStarted() {
		return
	}
	hosts, ok := st.(HostUpdater)
	if !ok {
		return
	}
	_, err := hosts.UpdateHost(ctx, after.HostID, func(h *core.Host) error {
		if !h.ResetAutoWake() {
			return errNothingToReset
		}
		return nil
	})
	if err != nil && !errors.Is(err, errNothingToReset) && !errors.Is(err, ErrNotFound) && !errors.Is(err, ErrHostArchived) {
		log.Printf("automatic wake: a job started on host %s, but this was not saved: %v", after.HostID, err)
	}
}
