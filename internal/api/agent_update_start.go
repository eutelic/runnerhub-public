package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"time"

	"github.com/eutelic/runnerhub/internal/agent"
	"github.com/eutelic/runnerhub/internal/agentupdategate"
	"github.com/eutelic/runnerhub/internal/auth"
	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/store"
)

var officialUpdaterDigest = regexp.MustCompile(`^ghcr\.io/eutelic/runnerhub-agent-updater@sha256:[a-f0-9]{64}$`)

// POST /api/v1/hosts/{id}/update-agent starts a durable, host-specific
// rolling upgrade. It is disabled unless an operator explicitly configured
// a pinned, verified target and a pinned helper image. No SSH is involved.
//
// By default the host drains and existing jobs finish naturally. An admin may
// send {"force":true,"confirmActiveWorkers":N} to cancel the host's in-flight
// workers instead of waiting; N must match the current active worker count so
// a stale confirmation cannot cancel more jobs than the admin saw. Forcing
// never bypasses the drain gate: replacement still waits until provider
// cleanup has removed every worker container.
func (s *Service) updateAgent(w http.ResponseWriter, r *http.Request) {
	if !auth.PrincipalFrom(r.Context()).IsAdmin() {
		problem(w, http.StatusForbidden, errors.New("agent update requires admin access"))
		return
	}
	if !s.AgentUpdateEnabled {
		problem(w, http.StatusServiceUnavailable, errors.New("agent update feature is not enabled on this control plane"))
		return
	}
	if s.Hub == nil {
		problem(w, http.StatusServiceUnavailable, errors.New("agent command channel is unavailable"))
		return
	}
	leases, ok := s.Store.(store.AgentUpdateLeaseStore)
	if !ok {
		problem(w, http.StatusServiceUnavailable, errors.New("durable per-host update operations unavailable"))
		return
	}
	in, err := readUpdateAgentRequest(r)
	if err != nil {
		problem(w, http.StatusBadRequest, err)
		return
	}
	h, err := s.Store.GetHost(r.Context(), r.PathValue("id"))
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			problem(w, http.StatusNotFound, err)
		} else {
			problem(w, http.StatusInternalServerError, errors.New("host lookup failed"))
		}
		return
	}
	// A repeated click during the same draining/replacing operation must
	// return its durable identity rather than fail or create a second helper.
	if h.State == core.HostDraining {
		current, err := leases.GetAgentUpdateLease(r.Context(), h.ID)
		if err == nil && reusableAgentUpdateState(current.State) {
			s.respondReusedAgentUpdate(w, r, current, in)
			return
		}
		problem(w, http.StatusConflict, errors.New("host is draining and no safe reusable agent update exists"))
		return
	}
	workers, err := s.listNonDeletedWorkers(r.Context())
	if err != nil {
		problem(w, http.StatusInternalServerError, errors.New("cannot inspect active host work"))
		return
	}
	pre := makeAgentUpdatePreflight(h, workers, s.AgentUpdateTargetImage, s.AgentUpdateTargetRevision)
	if status, err := s.agentUpdateStartRefusal(h, pre, in); err != nil {
		problem(w, status, err)
		return
	}
	lease := store.AgentUpdateLease{
		HostID: h.ID, OperationID: "update-" + randomID(),
		TargetImage: s.AgentUpdateTargetImage, TargetRevision: s.AgentUpdateTargetRevision,
		HelperImage: s.AgentUpdateHelperImage,
		Actor:       actor(r.Context()),
	}
	created, reused, err := s.beginAgentUpdate(r.Context(), leases, lease)
	if statusErr := (hostStatusError{}); errors.As(err, &statusErr) {
		problem(w, statusErr.status, statusErr.err)
		return
	}
	if err != nil {
		if errors.Is(err, store.ErrAgentUpdateBusy) && reusableAgentUpdateState(created.State) {
			s.respondReusedAgentUpdate(w, r, created, in)
			return
		}
		if errors.Is(err, store.ErrAgentUpdateBusy) {
			problem(w, http.StatusConflict, errors.New("host has an unresolved update requiring operator review"))
			return
		}
		problem(w, http.StatusConflict, errors.New("cannot start safe host drain"))
		return
	}
	resp := map[string]any{"operation": created, "reused": reused}
	if !reused {
		detail := "update operation accepted; waiting for existing workers"
		if in.Force {
			detail = "update operation accepted; admin forced cancellation of active workers"
		}
		_ = s.Store.AppendAudit(r.Context(), core.AuditEvent{
			Actor: actor(r.Context()), Action: "start_agent_update", ResourceType: "host",
			ResourceID: h.ID, Result: "draining", SafeDetail: detail + "; target " + shortRevision(created.TargetRevision),
		})
		if in.Force {
			resp["cancelledWorkers"] = s.forceDrainAgentUpdateHost(r.Context(), created)
		}
		// #nosec G118 -- detached maintenance has a bounded four-hour lifetime, independent of the request.
		go s.performHostAgentUpdate(created)
	}
	writeJSON(w, http.StatusAccepted, resp)
}

// beginAgentUpdate drains the host, unless it may be suspended at any moment.
func (s *Service) beginAgentUpdate(ctx context.Context, leases store.AgentUpdateLeaseStore, lease store.AgentUpdateLease) (store.AgentUpdateLease, bool, error) {
	s.workerScheduleMu.Lock()
	defer s.workerScheduleMu.Unlock()
	h, err := s.Store.GetHost(ctx, lease.HostID)
	if err == nil {
		err = refuseAsleep(h)
	}
	if err != nil {
		return store.AgentUpdateLease{}, false, err
	}
	return leases.BeginAgentUpdateLease(ctx, lease)
}

type updateAgentRequest struct {
	Force                bool `json:"force,omitempty"`
	ConfirmActiveWorkers *int `json:"confirmActiveWorkers,omitempty"`
}

// readUpdateAgentRequest accepts an empty body (graceful update) or a small
// JSON object. Force must carry the active worker count the admin confirmed.
func readUpdateAgentRequest(r *http.Request) (updateAgentRequest, error) {
	var in updateAgentRequest
	if r.Body == nil {
		return in, nil
	}
	defer r.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(r.Body, 4096))
	if err != nil {
		return in, errors.New("cannot read update request")
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return in, nil
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if err := d.Decode(&in); err != nil {
		return in, errors.New("invalid update request body")
	}
	if in.Force && (in.ConfirmActiveWorkers == nil || *in.ConfirmActiveWorkers < 0) {
		return in, errors.New("force requires confirmActiveWorkers: the active worker count shown to the admin")
	}
	return in, nil
}

func reusableAgentUpdateState(state string) bool {
	return state == "draining" || state == "dispatching" || state == "replacing"
}

// agentUpdateStartRefusal applies every hard eligibility rule before a host is
// drained. Compose/TrueNAS-managed agents are refused with their update path.
func (s *Service) agentUpdateStartRefusal(h core.Host, pre AgentUpdatePreflight, in updateAgentRequest) (int, error) {
	if !officialUpdaterDigest.MatchString(s.AgentUpdateHelperImage) {
		return http.StatusServiceUnavailable, errors.New("configured helper image is not an immutable official digest")
	}
	if h.Provider == "docker" && pre.Deployment != agentDeploymentStandalone {
		return http.StatusConflict, errors.New("in-place update refused for " + pre.Deployment + " agent: " + pre.UpdatePath)
	}
	if h.Provider != "docker" || h.State != core.HostOnline || !pre.TargetMetadataValid || !pre.UpdaterAdvertised {
		return http.StatusConflict, errors.New("host or published agent update target is not eligible")
	}
	if h.AgentVersion == s.AgentUpdateTargetRevision {
		return http.StatusConflict, errors.New("host already advertises the requested release revision")
	}
	if in.Force && *in.ConfirmActiveWorkers != pre.ActiveWorkers {
		return http.StatusConflict, fmt.Errorf("active worker count changed (confirmed %d, now %d); review and confirm again", *in.ConfirmActiveWorkers, pre.ActiveWorkers)
	}
	return 0, nil
}

// respondReusedAgentUpdate returns the existing operation. A force request on
// an operation that is still draining escalates it from waiting to cancelling.
func (s *Service) respondReusedAgentUpdate(w http.ResponseWriter, r *http.Request, op store.AgentUpdateLease, in updateAgentRequest) {
	resp := map[string]any{"operation": op, "reused": true}
	if in.Force && op.State == "draining" {
		workers, err := s.listNonDeletedWorkers(r.Context())
		if err != nil {
			problem(w, http.StatusInternalServerError, errors.New("cannot inspect active host work"))
			return
		}
		host, err := s.Store.GetHost(r.Context(), op.HostID)
		if err != nil {
			problem(w, http.StatusInternalServerError, errors.New("host lookup failed"))
			return
		}
		active := makeAgentUpdatePreflight(host, workers, "").ActiveWorkers
		if *in.ConfirmActiveWorkers != active {
			problem(w, http.StatusConflict, fmt.Errorf("active worker count changed (confirmed %d, now %d); review and confirm again", *in.ConfirmActiveWorkers, active))
			return
		}
		resp["cancelledWorkers"] = s.forceDrainAgentUpdateHost(r.Context(), op)
	}
	writeJSON(w, http.StatusAccepted, resp)
}

// forceDrainAgentUpdateHost cancels the host's in-flight workers for an
// explicitly forced update and queues their provider cleanup through the
// normal terminal-cleanup path. It does not touch the agent container: the
// background coordinator still waits for the drain gate (zero workers and
// cleanup reservations) before dispatching the detached updater.
func (s *Service) forceDrainAgentUpdateHost(ctx context.Context, op store.AgentUpdateLease) int {
	workers, err := s.listNonDeletedWorkers(ctx)
	if err != nil {
		return 0
	}
	cancelled := 0
	for i := range workers {
		wk := workers[i]
		if wk.HostID != op.HostID || !core.CanTransitionWorker(wk.State, core.WorkerFailed) {
			continue
		}
		failed := wk
		failed.State = core.WorkerFailed
		failed.FailureReason = core.ForcedAgentUpdateReasonPrefix + op.OperationID
		failed.UpdatedAt = time.Now().UTC()
		failed.ForcedUpdateAt = failed.UpdatedAt
		saved, err := s.Store.UpdateWorkerIfUnchanged(ctx, wk, failed)
		if err != nil || !saved {
			continue
		}
		cancelled++
		_ = s.enqueueTerminalCleanup(ctx, &failed)
	}
	_ = s.Store.AppendAudit(ctx, core.AuditEvent{
		Actor: actor(ctx), Action: "force_agent_update", ResourceType: "host", ResourceID: op.HostID,
		Result: "workers-cancelled", SafeDetail: fmt.Sprintf("operation %s: cancelled %d active worker(s); swap still waits for cleanup", op.OperationID, cancelled),
	})
	return cancelled
}

func shortRevision(rev string) string {
	if len(rev) > 12 {
		return rev[:12]
	}
	return rev
}

func (s *Service) performHostAgentUpdate(lease store.AgentUpdateLease) {
	// #nosec G118 -- bounded, intentionally detached host-specific maintenance
	// worker; all mutable state is in SQLite, not the request context.
	if !s.AgentUpdateEnabled || s.Hub == nil || !officialUpdaterDigest.MatchString(lease.HelperImage) ||
		lease.HelperImage != s.AgentUpdateHelperImage ||
		lease.TargetImage != s.AgentUpdateTargetImage ||
		lease.TargetRevision != s.AgentUpdateTargetRevision {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Hour)
	defer cancel()
	leases, ok := s.Store.(store.AgentUpdateLeaseStore)
	if !ok {
		return
	}
	if lease.State == "draining" {
		gate := agentupdategate.Gate{Store: s.Store}
		ticker := time.NewTicker(3 * time.Second)
		defer ticker.Stop()
		for {
			if err := gate.CheckDrained(ctx, lease.HostID); err == nil {
				break
			}
			select {
			case <-ctx.Done():
				_ = s.failAgentUpdateDrain(lease, "drain-timed-out")
				return
			case <-ticker.C:
			}
		}
		if err := leases.TransitionAgentUpdateLease(ctx, lease.HostID, lease.OperationID, "draining", "dispatching", "dispatching-helper"); err != nil {
			return
		}
	} else if lease.State != "dispatching" {
		return
	}
	cmd := agent.Command{
		Type: agent.CommandUpdateAgent, WorkerID: lease.OperationID, Provider: "docker",
		AgentUpdate: &agent.AgentUpdateSpec{
			HostID: lease.HostID, OperationID: lease.OperationID,
			TargetImage: lease.TargetImage, TargetRevision: lease.TargetRevision,
			HelperImage: lease.HelperImage,
		},
	}
	if err := s.Hub.Enqueue(lease.HostID, cmd); err != nil {
		_ = leases.TransitionAgentUpdateLease(context.Background(), lease.HostID, lease.OperationID, "dispatching", "review", "helper-command-could-not-be-persisted")
		s.auditAgentUpdate(lease, "review", "helper command could not be persisted; host remains drained for review")
		return
	}
	s.auditAgentUpdate(lease, "dispatching", "host drained; detached updater command queued")
}

func (s *Service) auditAgentUpdate(lease store.AgentUpdateLease, result, detail string) {
	_ = s.Store.AppendAudit(context.Background(), core.AuditEvent{
		Actor: "control", Action: "agent_update", ResourceType: "host", ResourceID: lease.HostID,
		Result: result, SafeDetail: "operation " + lease.OperationID + ": " + detail,
	})
}
func (s *Service) failAgentUpdateDrain(lease store.AgentUpdateLease, step string) error {
	leases, ok := s.Store.(store.AgentUpdateLeaseStore)
	if !ok {
		return errors.New("agent update lease store unavailable")
	}
	err := leases.TransitionAgentUpdateLease(context.Background(), lease.HostID, lease.OperationID, "draining", "review", step)
	if err == nil {
		s.auditAgentUpdate(lease, "review", "drain did not complete ("+step+"); host remains drained for review")
	}
	return err
}

// RecoverAgentUpdates is called once at control-plane startup. The durable
// operation is resumed only when its exact pinned target still matches the
// explicitly enabled configuration. Unknown and review states never retry.
func (s *Service) RecoverAgentUpdates(ctx context.Context) error {
	if !s.AgentUpdateEnabled || s.Hub == nil {
		return nil
	}
	leases, ok := s.Store.(store.AgentUpdateLeaseStore)
	if !ok {
		return errors.New("agent update recovery store unavailable")
	}
	active, err := leases.ListActiveAgentUpdateLeases(ctx)
	if err != nil {
		return err
	}
	for _, lease := range active {
		if (lease.State == "draining" || lease.State == "dispatching") &&
			lease.HelperImage == s.AgentUpdateHelperImage &&
			lease.TargetImage == s.AgentUpdateTargetImage &&
			lease.TargetRevision == s.AgentUpdateTargetRevision {
			// #nosec G118 -- startup recovery resumes a durable operation with a bounded worker context.
			go s.performHostAgentUpdate(lease)
		}
		// A replacing helper must finish itself, not be dispatched a second time.
	}
	return nil
}
