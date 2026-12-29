package api

import (
	"errors"
	"log"
	"net/http"
	"strconv"
	"strings"

	"github.com/eutelic/runnerhub/internal/agent"
	"github.com/eutelic/runnerhub/internal/agenthub"
	"github.com/eutelic/runnerhub/internal/store"
)

// All agent endpoints use the same unauthorized response without exposing
// whether a worker ID or host credential exists.
func unauthorizedAgent(w http.ResponseWriter) {
	problem(w, http.StatusUnauthorized, errors.New("unauthorized agent"))
}

// authenticateAgent verifies the bearer credential for hostID. It writes 401
// for an invalid credential and a retryable 503 when storage failed, so an
// agent never discards a valid credential because of a transient outage.
func (s *Service) authenticateAgent(w http.ResponseWriter, r *http.Request, hostID string) bool {
	if s.Hub == nil {
		unauthorizedAgent(w)
		return false
	}
	return agentAuthenticated(w, hostID, s.Hub.AuthenticateAgent(r.Context(), hostID, bearer(r)))
}

func agentAuthenticated(w http.ResponseWriter, hostID string, err error) bool {
	switch {
	case err == nil:
		return true
	case errors.Is(err, agenthub.ErrAgentMustRejoin):
		w.Header().Set("Retry-After", "1")
		problem(w, http.StatusServiceUnavailable, errors.New("send a heartbeat first; retry"))
	case errors.Is(err, agenthub.ErrAgentAuthUnavailable):
		log.Printf("agent authentication unavailable for host %s: %v", hostID, err)
		w.Header().Set("Retry-After", "5")
		problem(w, http.StatusServiceUnavailable, errors.New("agent authentication temporarily unavailable; retry"))
	default:
		unauthorizedAgent(w)
	}
	return false
}

func (s *Service) enroll(w http.ResponseWriter, r *http.Request) {
	var in agent.EnrollRequest
	if !decode(w, r, &in) {
		return
	}
	in.StoredHostID, in.StoredToken, _ = strings.Cut(r.Header.Get(agent.StoredCredentialHeader), ":")
	res, err := s.Hub.Enroll(r.Context(), bearer(r), in)
	if errors.Is(err, agenthub.ErrEnrollmentGrantSpent) {
		// Not retryable with this token, so no Retry-After.
		log.Printf("agent enrollment failed after consuming a one-time token: %v", err)
		problem(w, http.StatusServiceUnavailable, errors.New("enrollment could not be stored and the one-time token is spent; start a new bootstrap"))
		return
	}
	if errors.Is(err, agenthub.ErrEnrollmentUnavailable) {
		// The token was valid. Keep storage details out of the response and
		// tell the agent to retry instead of reporting a bad credential.
		log.Printf("agent enrollment unavailable: %v", err)
		w.Header().Set("Retry-After", "5")
		problem(w, http.StatusServiceUnavailable, errors.New("enrollment temporarily unavailable; retry"))
		return
	}
	if err != nil {
		problem(w, http.StatusUnauthorized, err)
		return
	}
	writeJSON(w, http.StatusCreated, res)
}

func (s *Service) heartbeat(w http.ResponseWriter, r *http.Request) {
	var in agent.Heartbeat
	if !decode(w, r, &in) {
		return
	}
	if s.Hub == nil {
		unauthorizedAgent(w)
		return
	}
	rejoined, err := s.Hub.AuthenticateHeartbeat(r.Context(), in.HostID, bearer(r))
	if !agentAuthenticated(w, in.HostID, err) {
		return
	}
	if rejoined != "" {
		w.Header().Set("X-RunnerHub-Agent-Token", rejoined)
	}
	if err := s.Hub.Heartbeat(r.Context(), in); err != nil {
		problem(w, http.StatusBadRequest, err)
		return
	}
	if s.Hub.ConfirmRejoin(in.HostID, r.Header.Get(agent.RejoinProofHeader)) {
		w.Header().Set(agent.RejoinProofHeader, "1")
	}
	if rejoined == "" {
		if rotated, err := s.Hub.RotateToken(r.Context(), in.HostID, bearer(r)); err == nil && rotated != "" {
			w.Header().Set("X-RunnerHub-Agent-Token", rotated)
		}
	}
	w.Header().Set(agent.ResourceAuditHeader, "1")
	w.Header().Set(agent.RegistryMirrorAuditHeader, "1")
	w.Header().Set(agent.MachineFingerprintHeader, "1")
	w.Header().Set(agent.HostCPUHeader, "1")
	w.Header().Set(agent.MachineClockHeader, "1")
	w.Header().Set(agent.JobDiagnosticsHeader, "1")
	w.Header().Set(agent.CommandConcurrencyHeader, "1")
	if s.wantsEgressCheck(r.Context(), in) {
		w.Header().Set(agent.EgressCheckHeader, "1")
	}
	w.WriteHeader(http.StatusNoContent)
}

const (
	defaultCommandPollLimit = 1
	maxCommandPollLimit     = 20
)

func commandPollOptions(r *http.Request) agenthub.PollOptions {
	opts := agenthub.PollOptions{
		Limit:       defaultCommandPollLimit,
		InspectOnly: r.URL.Query().Get("inspect_only") == "1",
	}
	if raw := r.URL.Query().Get("limit"); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 {
			opts.Limit = min(n, maxCommandPollLimit)
			// Only concurrent clients specify a limit. Their mixed polls
			// count one mutation slot in addition to free inspect slots.
			opts.ReserveMutationSlot = !opts.InspectOnly
		}
	}
	return opts
}

func (s *Service) commands(w http.ResponseWriter, r *http.Request) {
	hostID := r.URL.Query().Get("host_id")
	if !s.authenticateAgent(w, r, hostID) {
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	cmds, err := s.Hub.NextWithOptionsContext(r.Context(), hostID, commandPollOptions(r))
	if err != nil {
		log.Printf("agent commands: lease for host %s: %v", hostID, err)
		problem(w, http.StatusInternalServerError, errors.New("could not lease commands"))
		return
	}
	writeJSON(w, http.StatusOK, cmds)
}

func (s *Service) renewCommandLease(w http.ResponseWriter, r *http.Request) {
	var in agent.CommandLeaseRenewal
	if !decode(w, r, &in) {
		return
	}
	if !s.authenticateAgent(w, r, in.HostID) {
		return
	}
	renewed, err := s.Hub.RenewCommandLease(r.Context(), in.HostID, in.CommandID, in.Attempt)
	if err != nil {
		problem(w, http.StatusInternalServerError, errors.New("could not renew command lease"))
		return
	}
	if renewed {
		if err := s.noteAgentHeard(r.Context(), in.HostID, in.CommandID); err != nil {
			log.Printf("agent commands: note contact with host %s: %v", in.HostID, err)
		}
	}
	writeJSON(w, http.StatusOK, renewed)
}

// releaseCommandLease takes back a command from an agent that is stopping.
func (s *Service) releaseCommandLease(w http.ResponseWriter, r *http.Request) {
	var in agent.CommandLeaseRenewal
	if !decode(w, r, &in) {
		return
	}
	if !s.authenticateAgent(w, r, in.HostID) {
		return
	}
	released, err := s.Hub.ReleaseCommandLease(r.Context(), in.HostID, in.CommandID, in.Attempt)
	if err != nil {
		problem(w, http.StatusInternalServerError, errors.New("could not release command lease"))
		return
	}
	writeJSON(w, http.StatusOK, released)
}

func (s *Service) results(w http.ResponseWriter, r *http.Request) {
	var in agent.CommandResult
	if !decode(w, r, &in) {
		return
	}

	// Worker results are authenticated against the worker's host. Update
	// commands have an operation ID instead of a worker ID, so resolve their
	// host from the exact persisted command before checking the bearer token.
	hostID := ""
	if command, err := s.Store.GetCommand(r.Context(), in.CommandID); err == nil &&
		(command.Command.Type == agent.CommandUpdateAgent || command.Command.Type == agent.CommandHostPortProbe || command.Command.Type == agent.CommandHostDiagnostics || command.Command.Type == agent.CommandWakeHost || command.Command.Type == agent.CommandSleepHost) {
		if command.Command.WorkerID != in.WorkerID {
			unauthorizedAgent(w)
			return
		}
		hostID = command.HostID
	} else {
		worker, err := s.Store.GetWorker(r.Context(), in.WorkerID)
		if errors.Is(err, store.ErrNotFound) {
			unauthorizedAgent(w)
			return
		}
		if err != nil {
			problem(w, http.StatusInternalServerError, err)
			return
		}
		hostID = worker.HostID
	}
	if hostID == "" {
		unauthorizedAgent(w)
		return
	}
	if !s.authenticateAgent(w, r, hostID) {
		return
	}
	if err := s.Hub.HandleResult(r.Context(), hostID, in); err != nil {
		problem(w, http.StatusBadRequest, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
