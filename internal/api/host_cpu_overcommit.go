package api

import (
	"errors"
	"fmt"
	"net/http"

	"github.com/eutelic/runnerhub/internal/auth"
	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/store"
)

type hostCPUOvercommitRequest struct {
	CPUOvercommitPercent *int `json:"cpuOvercommitPercent"`
}

// setHostCPUOvercommit changes only future admissions. Lowering the factor
// leaves running jobs alone; new ones wait until reservations fit again.
func (s *Service) setHostCPUOvercommit(w http.ResponseWriter, r *http.Request) {
	if !auth.PrincipalFrom(r.Context()).IsAdmin() {
		problem(w, http.StatusForbidden, errors.New("changing CPU overcommit requires admin access"))
		return
	}
	var in hostCPUOvercommitRequest
	if !decode(w, r, &in) {
		return
	}
	if in.CPUOvercommitPercent == nil || *in.CPUOvercommitPercent < core.DefaultCPUOvercommitPercent || *in.CPUOvercommitPercent > core.MaxCPUOvercommitPercent {
		problem(w, http.StatusBadRequest, fmt.Errorf("cpuOvercommitPercent must be an integer from %d to %d", core.DefaultCPUOvercommitPercent, core.MaxCPUOvercommitPercent))
		return
	}
	updater, ok := s.Store.(store.HostUpdater)
	if !ok {
		problem(w, http.StatusInternalServerError, errors.New("atomic host updates are unavailable"))
		return
	}
	// Serialize with worker admission, like other host edits.
	s.workerScheduleMu.Lock()
	defer s.workerScheduleMu.Unlock()
	before := core.DefaultCPUOvercommitPercent
	h, err := updater.UpdateHost(r.Context(), r.PathValue("id"), func(h *core.Host) error {
		before = h.CPUOvercommit()
		h.CPUOvercommitPercent = *in.CPUOvercommitPercent
		return nil
	})
	if err != nil {
		writeHostMutationError(w, err, "archived hosts cannot be edited")
		return
	}
	_ = s.Store.AppendAudit(r.Context(), core.AuditEvent{
		Actor: actor(r.Context()), Action: "set_host_cpu_overcommit", ResourceType: "host", ResourceID: h.ID, Result: "ok",
		SafeDetail: fmt.Sprintf("cpu overcommit %d%% -> %d%%", before, h.CPUOvercommit()),
	})
	writeJSON(w, http.StatusOK, h)
}
