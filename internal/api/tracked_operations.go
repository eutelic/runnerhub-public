package api

import (
	"context"
	"net/http"
	"time"

	"github.com/eutelic/runnerhub/internal/store"
)

// operationIDHeader lets synchronous callers find the durable operation record
// at GET /api/v1/operations/{id}.
const operationIDHeader = "RunnerHub-Operation-ID"

// startTrackedOperation records a long-running action in the shared operation
// store. tracked is false when the store has no operation support; callers then
// proceed without a record. reused reports an already active operation of the
// same kind and target, which is returned instead of a new one.
func (s *Service) startTrackedOperation(ctx context.Context, op store.Operation) (out store.Operation, reused, tracked bool, err error) {
	st, ok := s.operationStore()
	if !ok {
		return store.Operation{}, false, false, nil
	}
	now := time.Now().UTC()
	op.StartedAt, op.UpdatedAt, op.LastProgressAt = now, now, now
	op.Events = []store.OperationEvent{{State: op.State, Step: op.Step, At: now}}
	out, reused, err = st.StartOperation(ctx, op)
	return out, reused, err == nil, err
}

const (
	deployerTarget          = "runnerhub-deployer"
	maintenanceTarget       = "runner-admission"
	maintenanceStepDraining = "draining-workers"
	maintenanceStepReady    = "ready-to-redeploy"
)

// beginDeployerOperation returns the operation ID, or writes a 409 and returns
// ok=false when another deployer operation is still active.
func (s *Service) beginDeployerOperation(w http.ResponseWriter, r *http.Request, kind, hostID, detail string) (string, bool) {
	op, reused, tracked, err := s.startTrackedOperation(r.Context(), store.Operation{
		ID: "op-" + randomID(), Kind: kind, Target: deployerTarget, Actor: actor(r.Context()),
		State: "working", Step: "deployer-" + kindVerb(kind) + "-running", Detail: detail, HostID: hostID,
	})
	if err != nil || !tracked {
		// Operation tracking is best effort; the deployer action is still audited.
		return "", true
	}
	w.Header().Set(operationIDHeader, op.ID)
	if reused {
		problem(w, http.StatusConflict, errDeployerOperationActive)
		return "", false
	}
	return op.ID, true
}

func kindVerb(kind string) string {
	if kind == store.OperationKindDeployerRepair {
		return "repair"
	}
	return "install"
}

func (s *Service) finishDeployerOperation(ctx context.Context, id, kind, hostID string, failed bool) {
	if id == "" {
		return
	}
	verb := kindVerb(kind)
	if failed {
		s.transitionHostOperation(ctx, id, "failed", "deployer-"+verb+"-failed",
			"The deployer "+verb+" request failed. The request error and audit log contain the sanitized reason.", hostID)
		return
	}
	s.transitionHostOperation(ctx, id, "succeeded", "deployer-"+verb+"-complete",
		"The deployer "+verb+" request completed.", hostID)
}

func maintenanceOperationID(generation string) string { return "op-" + generation }

// recordMaintenanceDrainStarted records the drain as a durable operation. A
// drain is server state (the admission gate), so it stays active across
// control-plane restarts until admissions are resumed.
func (s *Service) recordMaintenanceDrainStarted(ctx context.Context, generation, actorName string, active int) {
	step := maintenanceStepDraining
	if active == 0 {
		step = maintenanceStepReady
	}
	op := store.Operation{
		ID: maintenanceOperationID(generation), Kind: store.OperationKindMaintenanceDrain, Target: maintenanceTarget,
		Actor: actorName, State: "waiting", Step: step,
		Detail: "New worker admission is paused for RunnerHub self-redeployment; existing workers continue. Live drain progress: GET /api/v1/maintenance.",
	}
	existing, reused, tracked, err := s.startTrackedOperation(ctx, op)
	if err != nil || !tracked || !reused || existing.ID == op.ID {
		return
	}
	// A previous generation's drain is still recorded as active: the gate was
	// reset outside this handler. Close it as superseded, then record this one.
	s.transitionHostOperation(ctx, existing.ID, "unknown", "superseded",
		"A newer maintenance generation replaced this drain before admissions were resumed.", "")
	_, _, _, _ = s.startTrackedOperation(ctx, op)
}

// observeMaintenanceDrain records the drained milestone the first time it is
// observed. It never moves an operation backwards or reopens a closed one.
func (s *Service) observeMaintenanceDrain(ctx context.Context, generation, phase string) {
	st, ok := s.operationStore()
	if !ok || generation == "" || phase != "ready_to_redeploy" {
		return
	}
	op, err := st.GetOperation(ctx, maintenanceOperationID(generation))
	if err != nil || op.Step != maintenanceStepDraining {
		return
	}
	s.transitionHostOperation(ctx, op.ID, "waiting", maintenanceStepReady,
		"All counted workers have drained; RunnerHub is ready to redeploy. Admissions remain paused until resumed.", "")
}

func (s *Service) recordMaintenanceDrainFinished(ctx context.Context, generation string) {
	s.transitionHostOperation(ctx, maintenanceOperationID(generation), "succeeded", "admission-resumed",
		"Maintenance completed and new worker admission resumed.", "")
}
