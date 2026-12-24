package api

import (
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/store"
)

func (s *Service) setHostAvailabilitySchedule(w http.ResponseWriter, r *http.Request) {
	var in core.AvailabilitySchedule
	if !decode(w, r, &in) {
		return
	}
	if err := in.Validate(); err != nil {
		problem(w, http.StatusBadRequest, err)
		return
	}
	s.updateHostAvailability(w, r, "set_host_availability_schedule",
		fmt.Sprintf("%d weekly windows in %s", len(in.Windows), in.TimeZone),
		func(h *core.Host) { h.AvailabilitySchedule = &in })
}

func (s *Service) clearHostAvailabilitySchedule(w http.ResponseWriter, r *http.Request) {
	s.updateHostAvailability(w, r, "clear_host_availability_schedule", "",
		func(h *core.Host) { h.AvailabilitySchedule = nil })
}

func (s *Service) setHostMaintenanceWindow(w http.ResponseWriter, r *http.Request) {
	var in core.MaintenanceWindow
	if !decode(w, r, &in) {
		return
	}
	if err := in.Validate(time.Now()); err != nil {
		problem(w, http.StatusBadRequest, err)
		return
	}
	s.updateHostAvailability(w, r, "set_host_maintenance_window",
		in.Start.Format(time.RFC3339)+" to "+in.End.Format(time.RFC3339)+": "+in.Reason,
		func(h *core.Host) {
			now := time.Now().UTC()
			in.SavedAt = now
			// Editing an active window keeps its original outage cutoff.
			if old := h.MaintenanceWindow; old != nil && !now.Before(old.Start) && now.Before(old.End) {
				in.SavedAt = maintenanceCutoff(old)
			}
			h.MaintenanceWindow = &in
		})
}

func (s *Service) clearHostMaintenanceWindow(w http.ResponseWriter, r *http.Request) {
	s.updateHostAvailability(w, r, "clear_host_maintenance_window", "",
		func(h *core.Host) { h.MaintenanceWindow = nil })
}

func (s *Service) updateHostAvailability(w http.ResponseWriter, r *http.Request, action, detail string, change func(*core.Host)) {
	updater, ok := s.Store.(store.HostUpdater)
	if !ok {
		problem(w, http.StatusInternalServerError, errors.New("atomic host updates are unavailable"))
		return
	}
	// Serialize with worker admission, like other host edits.
	s.workerScheduleMu.Lock()
	defer s.workerScheduleMu.Unlock()
	h, err := updater.UpdateHost(r.Context(), r.PathValue("id"), func(h *core.Host) error {
		change(h)
		return nil
	})
	if err != nil {
		writeHostMutationError(w, err, "archived hosts cannot be edited")
		return
	}
	_ = s.Store.AppendAudit(r.Context(), core.AuditEvent{
		Actor: actor(r.Context()), Action: action, ResourceType: "host", ResourceID: h.ID, Result: "ok", SafeDetail: detail,
	})
	writeJSON(w, http.StatusOK, h)
}
