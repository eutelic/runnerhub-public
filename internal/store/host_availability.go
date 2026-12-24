package store

import (
	"time"

	"github.com/eutelic/runnerhub/internal/core"
)

// withAvailability sets h.Unavailable for the current time. Every read that can
// feed placement or an API response goes through it, so the scheduler, capacity
// reports and dashboard agree without each evaluating schedules.
func (s *SQLite) withAvailability(h core.Host) core.Host {
	h.Unavailable = nil
	if h.State == core.HostArchived || (h.AvailabilitySchedule == nil && h.MaintenanceWindow == nil) {
		return h
	}
	now := time.Now
	if s.Now != nil {
		now = s.Now
	}
	h.Unavailable = h.UnavailableAt(now())
	return h
}
