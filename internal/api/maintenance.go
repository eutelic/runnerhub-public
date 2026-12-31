package api

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/eutelic/runnerhub/internal/auth"
	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/deployer"
	"github.com/eutelic/runnerhub/internal/scheduler"
	"github.com/eutelic/runnerhub/internal/store"
)

// maintenanceState reads the durable admission gate. Production SQLite supports
// this optional extension; lean fake stores used in tests may not.
func (s *Service) maintenanceState(ctx context.Context) (store.MaintenanceState, error) {
	if st, ok := s.Store.(store.MaintenanceStore); ok {
		return st.GetMaintenance(ctx)
	}
	return store.MaintenanceState{}, nil
}

func (s *Service) requireAdmissionOpen(ctx context.Context) error {
	state, err := s.maintenanceState(ctx)
	if err != nil {
		return err
	}
	if state.Paused {
		return errors.New("RunnerHub self-redeployment maintenance: new workers are paused")
	}
	return nil
}

func (s *Service) maintenanceSnapshot(ctx context.Context) (map[string]any, error) {
	state, err := s.maintenanceState(ctx)
	if err != nil {
		return nil, err
	}
	var workers []core.Worker
	if st, ok := s.Store.(store.NonDeletedWorkerReader); ok {
		workers, err = st.ListNonDeletedWorkers(ctx)
	} else {
		workers, err = s.Store.ListWorkers(ctx)
	}
	if err != nil {
		return nil, err
	}
	active := 0
	for _, w := range workers {
		if scheduler.CountsTowardPoolConcurrency(w.State) || scheduler.OccupiesHostResources(w) {
			active++
		}
	}
	phase := "running"
	if state.Paused {
		phase = "ready_to_redeploy"
		if active > 0 {
			phase = "draining"
		}
	}
	out := map[string]any{
		"paused": state.Paused, "generation": state.Generation,
		"reason": state.Reason, "requestedBy": state.RequestedBy,
		"requestedAt": state.RequestedAt, "activeWorkers": active, "phase": phase,
		// Tells the deployer that this version serves /readyz, so it must not
		// treat a failing or intercepted /readyz as an older control plane.
		"readinessSupported": s.Readiness != nil,
	}
	if state.Paused {
		if gate, result := s.manualResumeGate(); gate != "" {
			out["selfRedeploy"] = map[string]any{"result": result, "manualResume": gate}
		}
	}
	return out, nil
}

// Manual resume gates. A dashboard resume without force is allowed only
// when the deployer is known not to be changing RunnerHub.
const (
	manualResumeOpen = "open"
	// manualResumeVerify: the last self-redeploy needs recovery, so TrueNAS
	// may still be restarting RunnerHub; the operator must confirm first.
	manualResumeVerify = "verify"
	// manualResumeBlocked: a self-redeploy is in flight, or its status is
	// unknown or unreadable.
	manualResumeBlocked = "blocked"
)

// manualResumeGate classifies the deployer's persisted self-redeploy state.
// It reads a local file, so it also works while the feature is turned off.
// It returns "" when no deployer is wired in. Unknown or unreadable states
// fail closed: until the TrueNAS job has ended, a resume would admit jobs
// into a control plane that may be about to restart.
func (s *Service) manualResumeGate() (gate, result string) {
	manager := s.DeployerBootstrap
	if manager == nil {
		if s.DeployerRoot == "" {
			return "", ""
		}
		manager = &deployer.BootstrapManager{Root: s.DeployerRoot}
	}
	activity, ok, err := manager.SelfRedeployActivity()
	switch {
	case err != nil:
		return manualResumeBlocked, "unverified"
	case !ok || activity.Settled():
		return manualResumeOpen, activity.Result
	case activity.Result == "recovery_required":
		return manualResumeVerify, activity.Result
	default:
		return manualResumeBlocked, activity.Result
	}
}

func (s *Service) getMaintenance(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.Store.(store.MaintenanceStore); !ok {
		problem(w, http.StatusServiceUnavailable, errors.New("maintenance persistence is unavailable"))
		return
	}
	out, err := s.maintenanceSnapshot(r.Context())
	if err != nil {
		problem(w, 500, err)
		return
	}
	generation, _ := out["generation"].(string)
	phase, _ := out["phase"].(string)
	s.observeMaintenanceDrain(r.Context(), generation, phase)
	writeJSON(w, 200, out)
}

type resumeMaintenanceRequest struct {
	Generation string `json:"generation"`
	// Manual marks an operator resume from the dashboard; unless Force is
	// set it is refused while the deployer's self-redeploy is unsettled. The
	// flag is caller-supplied, so this guards the dashboard, not the API: the
	// deployer's own resume and documented admin recovery omit it.
	Manual bool `json:"manual,omitempty"`
	Force  bool `json:"force,omitempty"`
}

func (s *Service) pauseMaintenance(w http.ResponseWriter, r *http.Request) {
	if !auth.PrincipalFrom(r.Context()).IsAdmin() {
		problem(w, 403, errors.New("admin access required to pause RunnerHub admission"))
		return
	}
	st, ok := s.Store.(store.MaintenanceStore)
	if !ok {
		problem(w, 503, errors.New("maintenance persistence is unavailable"))
		return
	}
	s.workerScheduleMu.Lock()
	defer s.workerScheduleMu.Unlock()
	current, err := st.GetMaintenance(r.Context())
	if err != nil {
		problem(w, 500, err)
		return
	}
	if current.Paused {
		problem(w, 409, errors.New("RunnerHub maintenance already active; inspect current generation"))
		return
	}
	current = store.MaintenanceState{
		Paused: true, Generation: "mnt-" + randomID(),
		Reason:      "runnerhub self-redeployment",
		RequestedBy: actor(r.Context()), RequestedAt: time.Now().UTC(),
	}
	if err := st.SetMaintenance(r.Context(), current); err != nil {
		problem(w, 500, err)
		return
	}
	_ = s.Store.AppendAudit(r.Context(), core.AuditEvent{Actor: actor(r.Context()), Action: "pause_runner_admission",
		ResourceType: "maintenance", ResourceID: current.Generation, Result: "ok",
		SafeDetail: "self-redeployment admission paused; existing workers continue"})
	out, err := s.maintenanceSnapshot(r.Context())
	if err != nil {
		problem(w, 500, err)
		return
	}
	active, _ := out["activeWorkers"].(int)
	s.recordMaintenanceDrainStarted(r.Context(), current.Generation, current.RequestedBy, active)
	writeJSON(w, 202, out)
}

func (s *Service) resumeMaintenance(w http.ResponseWriter, r *http.Request) {
	if !auth.PrincipalFrom(r.Context()).IsAdmin() {
		problem(w, 403, errors.New("admin access required to resume RunnerHub admission"))
		return
	}
	st, ok := s.Store.(store.MaintenanceStore)
	if !ok {
		problem(w, 503, errors.New("maintenance persistence is unavailable"))
		return
	}
	var req resumeMaintenanceRequest
	if !decode(w, r, &req) {
		return
	}
	req.Generation = strings.TrimSpace(req.Generation)
	s.workerScheduleMu.Lock()
	defer s.workerScheduleMu.Unlock()
	state, err := st.GetMaintenance(r.Context())
	if err != nil {
		problem(w, 500, err)
		return
	}
	if !state.Paused || state.Generation == "" || req.Generation != state.Generation {
		problem(w, 409, errors.New("maintenance generation mismatch or admission is not paused"))
		return
	}
	if req.Manual && !req.Force {
		if gate, result := s.manualResumeGate(); gate != "" && gate != manualResumeOpen {
			writeJSON(w, http.StatusConflict, map[string]any{"error": http.StatusText(http.StatusConflict),
				"detail": "the last RunnerHub self-redeploy is " + result +
					"; confirm on TrueNAS that the redeploy has finished, then resume with force",
				"code": "self_redeploy_unsettled"})
			return
		}
	}
	state.Paused = false
	state.ResumedAt = time.Now().UTC()
	if err := st.SetMaintenance(r.Context(), state); err != nil {
		problem(w, 500, err)
		return
	}
	_ = s.Store.AppendAudit(r.Context(), core.AuditEvent{Actor: actor(r.Context()), Action: "resume_runner_admission",
		ResourceType: "maintenance", ResourceID: state.Generation, Result: "ok",
		SafeDetail: resumeAuditDetail(req)})
	s.recordMaintenanceDrainFinished(r.Context(), state.Generation)
	out, err := s.maintenanceSnapshot(r.Context())
	if err != nil {
		problem(w, 500, err)
		return
	}
	writeJSON(w, 200, out)
}

func resumeAuditDetail(req resumeMaintenanceRequest) string {
	switch {
	case req.Manual && req.Force:
		return "operator confirmed and force-resumed admissions; self-redeploy state was not settled"
	case req.Manual:
		return "operator resumed admissions after self-redeployment maintenance"
	default:
		return "self-redeployment maintenance complete; admissions resumed"
	}
}
