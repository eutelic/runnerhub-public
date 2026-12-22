package api

import (
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/eutelic/runnerhub/internal/auth"
	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/store"
)

// POST /api/v1/hosts/{id}/archive retires one old host identity only.
// This does not delete historical workers or the audit ledger.
func (s *Service) archiveHost(w http.ResponseWriter, r *http.Request) {
	if !auth.PrincipalFrom(r.Context()).IsAdmin() {
		problem(w, http.StatusForbidden, errors.New("archiving a host requires admin access"))
		return
	}
	archiver, ok := s.Store.(store.HostArchiver)
	if !ok {
		problem(w, http.StatusNotImplemented, errors.New("safe host archival is unsupported by this storage backend"))
		return
	}
	var input struct {
		TargetHostID string `json:"targetHostId,omitempty"`
		// Force abandons the workers and commands of a permanently dead host
		// instead of refusing to archive it. Unverified cleanup is audited.
		Force bool `json:"force,omitempty"`
	}
	if !decode(w, r, &input) {
		return
	}
	var (
		host core.Host
		err  error
	)
	if input.Force {
		forcer, ok := s.Store.(store.HostForceArchiver)
		if !ok {
			problem(w, http.StatusNotImplemented, errors.New("forced host archival is unsupported by this storage backend"))
			return
		}
		host, _, err = forcer.ForceArchiveHost(r.Context(), r.PathValue("id"), input.TargetHostID, actor(r.Context()), time.Now().UTC())
	} else {
		host, err = archiver.ArchiveHost(r.Context(), r.PathValue("id"), input.TargetHostID, time.Now().UTC())
	}
	if err != nil {
		switch {
		case errors.Is(err, store.ErrNotFound):
			problem(w, http.StatusNotFound, err)
		case errors.Is(err, store.ErrHostNotArchivable):
			problem(w, http.StatusConflict, err)
		default:
			problem(w, http.StatusInternalServerError, err)
		}
		return
	}
	if !input.Force {
		detail := "Retired offline host identity; worker history retained; merge target: " + host.MergedIntoHostID
		_ = s.Store.AppendAudit(r.Context(), core.AuditEvent{
			Actor: actor(r.Context()), Action: "archive_host", ResourceType: "host",
			ResourceID: host.ID, Result: "ok", SafeDetail: truncate(detail),
		})
	}
	writeJSON(w, http.StatusOK, host)
}

// POST /api/v1/hosts/{id}/lost-cleanup/{workerId}/resolve releases the capacity
// quarantined for a worker abandoned when its host went unreachable. RunnerHub
// does not delete such resources itself, because a stored VMID or PID can name
// a different resource after the host came back. The admin cleans up by hand,
// then confirms the exact provider and handle shown on the host.
func (s *Service) resolveLostCleanup(w http.ResponseWriter, r *http.Request) {
	if auth.PrincipalFrom(r.Context()).Role < auth.RoleAdmin {
		problem(w, http.StatusForbidden, errors.New("resolving lost-host cleanup requires admin access"))
		return
	}
	var input struct {
		ProviderID     *string `json:"providerId"`
		ProviderHandle *string `json:"providerHandle"`
		Note           string  `json:"note"`
	}
	if !decode(w, r, &input) {
		return
	}
	note := strings.TrimSpace(input.Note)
	if input.ProviderID == nil || input.ProviderHandle == nil || note == "" || len(note) > 500 {
		problem(w, http.StatusBadRequest, errors.New("providerId, providerHandle and a note (max 500 characters) describing the manual cleanup are required"))
		return
	}
	resolver, ok := s.Store.(store.LostCleanupResolver)
	if !ok {
		problem(w, http.StatusNotImplemented, errors.New("audited cleanup resolution is unsupported by this storage backend"))
		return
	}
	entry, err := resolver.ResolveLostCleanup(r.Context(), store.LostCleanupResolution{
		HostID: r.PathValue("id"), WorkerID: r.PathValue("workerId"), ProviderID: *input.ProviderID,
		ProviderHandle: *input.ProviderHandle, Actor: actor(r.Context()), Note: note,
	})
	if errors.Is(err, store.ErrLostCleanupMismatch) {
		problem(w, http.StatusConflict, err)
		return
	}
	if err != nil {
		writeHostMutationError(w, err, "archived hosts retain cleanup history")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"resolved": entry})
}
