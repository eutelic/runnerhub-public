package store

import (
	"time"

	"github.com/eutelic/runnerhub/internal/agent"
	"github.com/eutelic/runnerhub/internal/core"
)

func (rec CommandRecord) expiredAttempt(hostID, workerID string) bool {
	return rec.Expired && rec.Attempts > 0 && !rec.AckedAt.IsZero() &&
		rec.HostID == hostID && rec.Command.WorkerID == workerID && rec.Command.Type == agent.CommandCreate
}

// The reservation can move while the result is in flight. Under the store
// lock, release only the handleless reservation, wherever it currently lives.
// Never let a replay clear a known resource or rewrite an admin resolution.
func releaseFailedCreate(h *core.Host, w *core.Worker, at time.Time) (core.AuditEvent, bool) {
	if h.State == core.HostArchived || w.HostID != h.ID || w.ProviderHandle != "" {
		return core.AuditEvent{}, false
	}
	switch {
	case w.State == core.WorkerDeleted && w.UnconfirmedCreate:
		// Expired, but not yet transferred to quarantine.
	case !w.HostLostAt.IsZero() && w.CleanupOutcome == core.CleanupOutcomeUnverified:
		switch w.State {
		case core.WorkerDeleted:
			if _, ok := h.ResolvePendingLostCleanup(w.ID, w.ProviderID, ""); !ok {
				return core.AuditEvent{}, false
			}
		case core.WorkerCleanupPending:
			// Overflow reservations stay on the worker until there is room.
		default:
			return core.AuditEvent{}, false
		}
	default:
		return core.AuditEvent{}, false
	}
	w.ConfirmProviderRemoval()
	w.CleanupOutcome = core.CleanupOutcomeAlreadyGone
	w.UpdatedAt = at.UTC()
	return core.AuditEvent{Actor: "agent:" + h.ID, Action: "create_failed_without_handle",
		ResourceType: "worker", ResourceID: w.ID, Result: "released", CreatedAt: w.UpdatedAt,
		SafeDetail: "Agent confirmed the expired create failed without a provider handle."}, true
}
