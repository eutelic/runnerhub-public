package api

import (
	"errors"
	"net/http"

	"github.com/eutelic/runnerhub/internal/auth"
	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/store"
)

// POST /api/v1/hosts/{id}/revoke-credentials immediately invalidates all
// active and overlap-window agent tokens for the specified host.
func (s *Service) revokeHostCredentials(w http.ResponseWriter, r *http.Request) {
	if !auth.PrincipalFrom(r.Context()).IsAdmin() {
		problem(w, http.StatusForbidden, errors.New("revoking host credentials requires admin access"))
		return
	}
	if s.Hub == nil {
		problem(w, http.StatusServiceUnavailable, errors.New("agent hub unavailable"))
		return
	}
	host, err := s.Hub.RevokeHostCredentials(r.Context(), r.PathValue("id"))
	if err != nil {
		switch {
		case errors.Is(err, store.ErrNotFound):
			problem(w, http.StatusNotFound, err)
		case errors.Is(err, store.ErrHostArchived):
			problem(w, http.StatusConflict, err)
		default:
			problem(w, http.StatusInternalServerError, err)
		}
		return
	}
	_ = s.Store.AppendAudit(r.Context(), core.AuditEvent{
		Actor:        actor(r.Context()),
		Action:       "revoke_host_credentials",
		ResourceType: "host",
		ResourceID:   host.ID,
		Result:       "ok",
		SafeDetail:   "agent host tokens invalidated; re-enrollment required",
	})
	writeJSON(w, http.StatusOK, map[string]any{
		"hostId":               host.ID,
		"revoked":              true,
		"credentialsRevokedAt": host.CredentialsRevokedAt,
	})
}
