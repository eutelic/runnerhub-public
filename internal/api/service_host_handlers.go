package api

import (
	"context"
	"errors"
	"fmt"
	"github.com/eutelic/runnerhub/internal/auth"
	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/fleet"
	"github.com/eutelic/runnerhub/internal/images"
	"github.com/eutelic/runnerhub/internal/machinebootstrap"
	"github.com/eutelic/runnerhub/internal/publicerr"
	"github.com/eutelic/runnerhub/internal/scheduler"
	"github.com/eutelic/runnerhub/internal/store"
	"net/http"
	"strings"
	"time"
)

func (s *Service) hosts(w http.ResponseWriter, r *http.Request) {
	v, workers, err := s.Store.PlacementSnapshot(r.Context())
	if err != nil {
		problem(w, 500, err)
		return
	}
	now := time.Now()
	fresh := scheduler.HostsWithFreshCapacity(v, now)
	accounting := scheduler.SummarizeHosts(fresh, workers)
	type hostView struct {
		core.Host
		HeartbeatStale       bool                     `json:"heartbeatStale,omitempty"`
		Accounting           scheduler.HostAccounting `json:"accounting"`
		ResourceAuditVerdict string                   `json:"resourceAuditVerdict,omitempty"`
		ResourceAuditReason  string                   `json:"resourceAuditReason,omitempty"`
		// SharedMachine is set when fingerprints link this host to other
		// live identities; Mismatched means capacity is double-counted.
		SharedMachine *fleet.SharedMachineGroup `json:"sharedMachine,omitempty"`
		// SeparateMachineHostIDs are look-alike hosts that fingerprints prove
		// to be other machines. The hashes themselves are never returned.
		SeparateMachineHostIDs []string `json:"separateMachineHostIds,omitempty"`
		WakeState              string   `json:"wakeState,omitempty"`
		// SleepState is set while RunnerHub puts or has put the host to sleep.
		// IdleSleepNote says why an enabled idle sleep has not done so yet.
		SleepState    string `json:"sleepState,omitempty"`
		IdleSleepNote string `json:"idleSleepNote,omitempty"`
	}
	views := make([]hostView, 0, len(v))
	sharedByHost := sharedMachineGroupsByHost(v)
	for i, host := range v {
		view := hostView{Host: fresh[i], HeartbeatStale: host.State != fresh[i].State, Accounting: accounting[host.ID], SharedMachine: sharedByHost[host.ID],
			SeparateMachineHostIDs: separateMachineHostIDs(host, v), WakeState: host.WakeState(now),
			SleepState: host.SleepState(now), IdleSleepNote: s.idleSleep.note(host)}
		if host.Provider == "docker" {
			view.ResourceAuditVerdict, view.ResourceAuditReason = host.ResourceAuditVerdict(now)
		}
		views = append(views, view)
	}
	writeJSON(w, 200, views)
}

type scanSSHHostKeyRequest struct {
	Address string `json:"address"`
}

func (s *Service) scanSSHHostKey(w http.ResponseWriter, r *http.Request) {
	if !s.hostEnrollmentAllowed(w, r, "SSH host-key scan") {
		return
	}
	scanner, ok := s.MachineBootstrap.(machinebootstrap.HostKeyScanner)
	if !ok {
		problem(w, 503, errors.New("machine bootstrap does not support SSH host-key scans"))
		return
	}
	var in scanSSHHostKeyRequest
	if !decode(w, r, &in) {
		return
	}
	in.Address = strings.TrimSpace(in.Address)
	if in.Address == "" {
		problem(w, 400, errors.New("machine address is required"))
		return
	}
	fingerprints, err := scanner.ScanHostKey(r.Context(), in.Address)
	if errors.Is(err, machinebootstrap.ErrInvalidAddress) {
		problemForRequester(w, http.StatusBadRequest, err)
		return
	}
	// Proxies can replace a 502 with their own error page. Keep the advice
	// for an unreachable SSH address visible in Add machine.
	var setup *machinebootstrap.SSHSetupError
	if errors.As(err, &setup) {
		problemForRequester(w, http.StatusUnprocessableEntity, setup)
		return
	}
	if err != nil {
		problemForRequester(w, 502, err)
		return
	}
	writeJSON(w, 200, map[string]any{"fingerprints": fingerprints})
}

type bootstrapHostRequest struct {
	Address                string   `json:"address"`
	User                   string   `json:"user"`
	Password               string   `json:"password,omitempty"`
	SudoPassword           string   `json:"sudoPassword,omitempty"`
	PrivateKey             string   `json:"privateKey,omitempty"`
	HostKeyFingerprint     string   `json:"hostKeyFingerprint,omitempty"`
	RegistryUsername       string   `json:"registryUsername,omitempty"`
	RegistryPassword       string   `json:"registryPassword,omitempty"`
	Name                   string   `json:"name"`
	Tags                   []string `json:"tags,omitempty"`
	Priority               int      `json:"priority,omitempty"`
	InstallDocker          *bool    `json:"installDocker,omitempty"`
	AllowPrivilegedWorkers bool     `json:"allowPrivilegedWorkers,omitempty"`
	Mode                   string   `json:"mode,omitempty"`
}

func validTagName(v string) bool {
	v = strings.TrimSpace(v)
	if v == "" || len(v) > 64 {
		return false
	}
	for _, r := range v {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '.' || r == '_' || r == '-' {
			continue
		}
		return false
	}
	return true
}
func tagMap(values []string) (map[string]string, error) {
	out := map[string]string{}
	for _, raw := range values {
		v := strings.TrimSpace(raw)
		if !validTagName(v) {
			return nil, fmt.Errorf("invalid machine tag %q", raw)
		}
		if strings.HasPrefix(strings.ToLower(v), "isolation.") || core.ReservedControlPlaneTag(v) {
			return nil, fmt.Errorf("machine tag %q is reserved", v)
		}
		out[v] = "true"
	}
	return out, nil
}
func (s *Service) bootstrapHost(w http.ResponseWriter, r *http.Request) {
	if !s.hostEnrollmentAllowed(w, r, "machine bootstrap") {
		return
	}
	if s.MachineBootstrap == nil || strings.TrimSpace(s.MachineBootstrapURL) == "" || s.Hub == nil {
		problem(w, http.StatusServiceUnavailable, errors.New("machine bootstrap is not configured"))
		return
	}
	var in bootstrapHostRequest
	if !decode(w, r, &in) {
		return
	}
	if err := validateBootstrapInput(&in); err != nil {
		problem(w, http.StatusBadRequest, err)
		return
	}
	// The old synchronous route must participate in deduplication too, so a
	// client using it cannot race the newer tracked operation endpoint.
	opID := ""
	if st, ok := s.operationStore(); ok {
		op, reused, err := st.StartOperation(r.Context(), newHostOperation(in.Name, actor(r.Context())))
		if err != nil {
			problem(w, http.StatusInternalServerError, errors.New("could not record machine enrollment"))
			return
		}
		if reused {
			problem(w, http.StatusConflict, fmt.Errorf("enrollment already in progress; inspect operation %s", op.ID))
			return
		}
		opID = op.ID
	}
	ctx := r.Context()
	if opID != "" {
		s.transitionHostOperation(ctx, opID, "working", "preparing-enrollment",
			"Preparing an enrollment token and checking existing host identities.", "")
		ctx = machinebootstrap.WithProgress(ctx, func(step string) {
			switch step {
			case "verifying-host-key", "configuring-remote-host", "waiting-for-agent", "cleaning-enrollment-secret":
				state := "working"
				if step == "waiting-for-agent" {
					state = "waiting"
				}
				writeCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				s.transitionHostOperation(writeCtx, opID, state, step, "Remote bootstrap is in progress.", "")
			}
		})
	}
	host, err := s.runHostBootstrap(ctx, in, opID, actor(r.Context()))
	// Request contexts are cancelled when the client disconnects. A fresh,
	// bounded context ensures the final status is still recorded.
	finalCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if errors.Is(err, errLateEnrollment) {
		s.recordLateEnrollment(finalCtx, opID, host.ID, actor(r.Context()), previousAgentWarning(err))
		problem(w, http.StatusBadGateway, errors.New("agent enrolled with scheduling disabled; inspect the host before retrying"+previousAgentWarning(err)))
		return
	}
	if err != nil {
		state := "failed"
		stage := "bootstrap-failed"
		detail := "Remote setup did not complete. Inspect host diagnostics before retrying."
		if host.ID != "" {
			state = "blocked"
			stage = "enrollment-cleanup-failed"
			detail = "New agent was observed but final credential cleanup failed; inspect remote agent before retrying."
		} else if ctx.Err() != nil {
			state = "unknown"
			stage = "bootstrap-timed-out"
			detail = "Client disconnected or timed out; the remote outcome is unknown."
		}
		refusal := bootstrapRefusal(err)
		if state == "failed" && refusal != "" {
			detail = refusal
		}
		if opID != "" {
			s.transitionHostOperation(finalCtx, opID, state, stage, detail+previousAgentWarning(err), host.ID)
		}
		_ = s.Store.AppendAudit(finalCtx, core.AuditEvent{
			Actor: actor(r.Context()), Action: "bootstrap_host", ResourceType: "host", ResourceID: host.ID,
			Result: state, SafeDetail: "Host bootstrap did not confirm safe readiness; inspect remote agent logs.",
		})
		detail = "host bootstrap did not confirm readiness; check SSH, Docker and agent logs"
		if in.Mode == "android-emulator" {
			detail = "native Android bootstrap did not confirm hardware.kvm; check SSH, device access for runnerhub-android and agent logs"
		}
		if refusal != "" {
			detail = refusal
		}
		problem(w, http.StatusBadGateway, publicerr.New(detail+previousAgentWarning(err), nil)) // Fixed text, which can name a path on the machine.
		return
	}
	if opID != "" {
		s.transitionHostOperation(finalCtx, opID, "succeeded", "agent-ready",
			bootstrapSucceededDetail, host.ID)
	}
	_ = s.Store.AppendAudit(finalCtx, core.AuditEvent{
		Actor: actor(r.Context()), Action: "bootstrap_host", ResourceType: "host",
		ResourceID: host.ID, Result: "ok", SafeDetail: in.Name,
	})
	writeJSON(w, http.StatusCreated, host)
}

// hostStatusError carries the HTTP status a host mutation should report.
type hostStatusError struct {
	status int
	err    error
}

func (e hostStatusError) Error() string { return e.err.Error() }

// errHostUnchanged aborts a host mutation without writing.
var errHostUnchanged = errors.New("host unchanged")

// mutateHost applies fn to the current host row and persists it atomically
// when the store supports it, so concurrent heartbeats and operator edits
// cannot overwrite each other with stale snapshots.
func (s *Service) mutateHost(ctx context.Context, id string, fn func(*core.Host) error) (core.Host, error) {
	if updater, ok := s.Store.(store.HostUpdater); ok {
		return updater.UpdateHost(ctx, id, fn)
	}
	h, err := s.Store.GetHost(ctx, id)
	if err != nil {
		return core.Host{}, err
	}
	if h.State == core.HostArchived {
		return core.Host{}, store.ErrHostArchived
	}
	domain := h.PlacementDomainID
	if err := fn(&h); err != nil {
		return core.Host{}, err
	}
	// UpsertHost keeps the stored placement domain, so a changed one needs the
	// writer that sets it.
	return h, s.upsertHostEdit(ctx, h, h.PlacementDomainID != domain)
}

func writeHostMutationError(w http.ResponseWriter, err error, archivedMsg string) {
	var statusErr hostStatusError
	switch {
	case errors.As(err, &statusErr):
		problem(w, statusErr.status, statusErr.err)
	case errors.Is(err, store.ErrNotFound):
		problem(w, 404, err)
	case errors.Is(err, store.ErrHostArchived):
		problem(w, 409, errors.New(archivedMsg))
	default:
		problem(w, 500, err)
	}
}

func (s *Service) drain(w http.ResponseWriter, r *http.Request) {
	h, err := s.mutateHost(r.Context(), r.PathValue("id"), func(h *core.Host) error {
		if err := refuseAsleep(*h); err != nil {
			return err
		}
		if h.State == core.HostOnline {
			h.State = core.HostDraining
		}
		return nil
	})
	if err != nil {
		writeHostMutationError(w, err, "archived hosts cannot be drained")
		return
	}
	_ = s.Store.AppendAudit(r.Context(), core.AuditEvent{Actor: actor(r.Context()), Action: "drain_host", ResourceType: "host", ResourceID: h.ID, Result: "ok"})
	writeJSON(w, 200, h)
}

type updateHostRequest struct {
	Name              *string           `json:"name,omitempty"`
	PlacementDomainID *string           `json:"placementDomainId,omitempty"`
	Tags              map[string]string `json:"tags,omitempty"`
	Priority          *int              `json:"priority,omitempty"`
	State             *core.HostState   `json:"state,omitempty"`
}

func (s *Service) updateHost(w http.ResponseWriter, r *http.Request) {
	var in updateHostRequest
	if !decode(w, r, &in) {
		return
	}
	// Serialize host edits with worker admission, which selects hosts by
	// placement domain under this lock. The body is decoded first so a slow
	// client cannot stall admission.
	s.workerScheduleMu.Lock()
	defer s.workerScheduleMu.Unlock()
	id := r.PathValue("id")
	current, err := s.Store.GetHost(r.Context(), id)
	if err != nil {
		problem(w, 404, err)
		return
	}
	if current.State == core.HostArchived {
		problem(w, 409, errors.New("archived hosts cannot be edited"))
		return
	}
	// Validate everything that does not depend on the stored row up front.
	var domain string
	if in.PlacementDomainID != nil {
		domain, err = normalizePlacementDomainID(*in.PlacementDomainID)
		if err != nil {
			problem(w, 400, err)
			return
		}
	}
	userTags, status, err := hostUserTags(auth.PrincipalFrom(r.Context()).Role, current, in.Tags)
	if err != nil {
		problem(w, status, err)
		return
	}
	if in.Priority != nil && (*in.Priority < -1000 || *in.Priority > 1000) {
		problem(w, 400, errors.New("host priority must be between -1000 and 1000"))
		return
	}
	// Apply only the requested fields to the current row.
	h, err := s.mutateHost(r.Context(), id, func(h *core.Host) error {
		if in.Name != nil && strings.TrimSpace(*in.Name) != "" {
			h.Name = strings.TrimSpace(*in.Name)
		}
		if in.PlacementDomainID != nil {
			h.PlacementDomainID = domain
		}
		if userTags != nil {
			h.UserTags = make(map[string]string, len(userTags))
			for k, v := range userTags {
				h.UserTags[k] = v
			}
			if h.SystemTags == nil {
				h.SystemTags = map[string]string{}
				for k, v := range h.Tags {
					if strings.HasPrefix(strings.ToLower(strings.TrimSpace(k)), "isolation.") {
						h.SystemTags[k] = v
					}
				}
			}
			// Never let a stale agent-reported copy disagree with the control plane.
			core.DeleteUntrustedDedicatedTag(h.SystemTags)
			h.Tags = core.MergeHostTags(h.SystemTags, h.UserTags)
		}
		if in.Priority != nil {
			h.Priority = *in.Priority
		}
		if in.State != nil {
			if err := refuseAsleep(*h); err != nil {
				return err
			}
			if !core.CanTransitionHost(h.State, *in.State) {
				return hostStatusError{409, fmt.Errorf("invalid host transition %s -> %s", h.State, *in.State)}
			}
			h.State = *in.State
		}
		return nil
	})
	if err != nil {
		writeHostMutationError(w, err, "archived hosts cannot be edited")
		return
	}
	_ = s.Store.AppendAudit(r.Context(), core.AuditEvent{Actor: actor(r.Context()), Action: "update_host", ResourceType: "host", ResourceID: h.ID, Result: "ok"})
	writeJSON(w, 200, h)
}

// hostUserTags validates a full user-tag replacement. The untrusted dedication
// flag is control-plane state: only an admin may add or remove it, and a
// non-admin edit that omits it keeps the stored value.
func hostUserTags(role auth.Role, current core.Host, in map[string]string) (map[string]string, int, error) {
	if in == nil {
		return nil, 0, nil
	}
	out := map[string]string{}
	for k, v := range in {
		if !validTagName(k) || strings.HasPrefix(strings.ToLower(strings.TrimSpace(k)), "isolation.") {
			return nil, 400, fmt.Errorf("invalid or reserved machine tag %q", k)
		}
		if core.ReservedControlPlaneTag(k) {
			if k != core.UntrustedDedicatedTag {
				return nil, 400, fmt.Errorf("invalid or reserved machine tag %q", k)
			}
			if v = strings.TrimSpace(v); v != "" && v != "true" {
				return nil, 400, errors.New("untrusted dedication must be \"true\" or removed")
			}
			continue
		}
		out[k] = strings.TrimSpace(v)
		if out[k] == "" {
			out[k] = "true"
		}
	}
	_, requested := in[core.UntrustedDedicatedTag]
	dedicated := core.UntrustedDedicatedHost(current)
	if role >= auth.RoleAdmin {
		dedicated = requested
	} else if requested != dedicated {
		return nil, 403, errors.New("changing untrusted host dedication requires admin access")
	}
	if dedicated {
		out[core.UntrustedDedicatedTag] = "true"
	}
	return out, 0, nil
}

func (s *Service) bulkDrain(w http.ResponseWriter, r *http.Request) {
	hosts, err := s.Store.ListHosts(r.Context())
	if err != nil {
		problem(w, 500, err)
		return
	}
	n := 0
	for _, listed := range hosts {
		if listed.State != core.HostOnline {
			continue
		}
		_, err := s.mutateHost(r.Context(), listed.ID, func(h *core.Host) error {
			if h.State != core.HostOnline {
				return errHostUnchanged
			}
			if err := refuseAsleep(*h); err != nil {
				return err
			}
			h.State = core.HostDraining
			return nil
		})
		if err == nil {
			n++
		}
	}
	_ = s.Store.AppendAudit(r.Context(), core.AuditEvent{Actor: actor(r.Context()), Action: "bulk_drain", ResourceType: "host", Result: "ok", SafeDetail: fmt.Sprintf("%d hosts", n)})
	writeJSON(w, 200, map[string]int{"drained": n})
}

type imageUpdateRequest struct {
	Image         string `json:"image"`
	RequireDigest bool   `json:"requireDigest"`
}

func (s *Service) updatePoolImage(w http.ResponseWriter, r *http.Request) {
	s.poolMutationMu.Lock()
	defer s.poolMutationMu.Unlock()
	p, err := s.Store.GetPool(r.Context(), r.PathValue("id"))
	if err != nil {
		problem(w, 404, err)
		return
	}
	if p.Scope.Kind == core.ScopeOrganization {
		var ok bool
		if r, ok = s.requireOrganizationOwner(w, r); !ok {
			return
		}
	}
	before := p
	var in imageUpdateRequest
	if !decode(w, r, &in) {
		return
	}
	if in.RequireDigest {
		if err := images.ValidatePinned(in.Image); err != nil {
			problem(w, 400, err)
			return
		}
	}
	p.Image = images.ReplaceRetired(strings.TrimSpace(in.Image))
	resetLearningForConfigChange(&before, &p)
	if err := core.ValidateRunnerPoolUpdate(before, p); err != nil {
		problem(w, 400, err)
		return
	}
	if err := s.Policy.ValidatePool(p); err != nil {
		problem(w, 403, err)
		return
	}
	if _, ok := s.commitPoolUpdate(w, r, before, p); !ok {
		return
	}
	_ = s.Store.AppendAudit(r.Context(), core.AuditEvent{Actor: actor(r.Context()), Action: "update_pool_image", ResourceType: "pool", ResourceID: p.ID, Result: "ok", SafeDetail: p.Image})
	writeJSON(w, 200, p)
}
