package api

import (
	"context"
	"errors"
	"log"
	"net/http"
	"time"

	"github.com/eutelic/runnerhub/internal/auth"
	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/githubauth"
	"github.com/eutelic/runnerhub/internal/store"
)

// Access grants are managed only from the owner's GitHub session. The checks
// here turn away granted admins and other credentials early; githubauth
// verifies the owner's session, and its CSRF token for changes, itself.
func (s *Service) accessGrantsAllowed(w http.ResponseWriter, r *http.Request) bool {
	w.Header().Set("Cache-Control", "no-store")
	if s.GitHubAuth == nil {
		problem(w, http.StatusServiceUnavailable, errors.New("github browser authentication is not configured"))
		return false
	}
	if s.Auth != nil && !auth.PrincipalFrom(r.Context()).CanActAsOwner() {
		problem(w, http.StatusForbidden, errors.New("only the RunnerHub owner can manage access"))
		return false
	}
	return true
}

func grantProblem(w http.ResponseWriter, err error) {
	var refused *githubauth.GrantError
	if errors.As(err, &refused) {
		problem(w, refused.Status, refused)
		return
	}
	log.Printf("access grants: %v", err)
	problem(w, http.StatusInternalServerError, errors.New("could not save the access grants"))
}

func (s *Service) listAccessGrants(w http.ResponseWriter, r *http.Request) {
	if !s.accessGrantsAllowed(w, r) {
		return
	}
	grants, err := s.GitHubAuth.Grants(r)
	if err != nil {
		grantProblem(w, err)
		return
	}
	writeJSON(w, http.StatusOK, grants)
}

func (s *Service) addAccessGrant(w http.ResponseWriter, r *http.Request) {
	if !s.accessGrantsAllowed(w, r) {
		return
	}
	var in struct {
		Kind string `json:"kind"`
		Name string `json:"name"`
		Role string `json:"role"`
	}
	if !decode(w, r, &in) {
		return
	}
	grant, err := s.GitHubAuth.AddGrant(r, in.Kind, in.Name, in.Role)
	if err != nil {
		grantProblem(w, err)
		return
	}
	s.auditAccessGrant(r, grant.CreatedBy, "add_access_grant", grant)
	writeJSON(w, http.StatusCreated, grant)
}

func (s *Service) removeAccessGrant(w http.ResponseWriter, r *http.Request) {
	if !s.accessGrantsAllowed(w, r) {
		return
	}
	grant, owner, err := s.GitHubAuth.RemoveGrant(r, r.PathValue("id"))
	if err != nil {
		grantProblem(w, err)
		return
	}
	s.auditAccessGrant(r, owner, "remove_access_grant", grant)
	w.WriteHeader(http.StatusNoContent)
}

// auditAccessGrant names the owner whose session was verified. The request may
// also carry an API key, which the request's principal would name instead.
func (s *Service) auditAccessGrant(r *http.Request, owner, action string, g githubauth.AccessGrant) {
	if s.Store == nil {
		return
	}
	_ = s.Store.AppendAudit(r.Context(), core.AuditEvent{Actor: "github:" + owner, Action: action,
		ResourceType: "access_grant", ResourceID: g.ID, Result: "ok", SafeDetail: g.Role + " for " + g.Kind + " " + g.Name})
}

// AuditGitHubAccess returns the githubauth access auditor that writes to st.
func AuditGitHubAccess(st store.Store) func(githubauth.AccessEvent) {
	return func(e githubauth.AccessEvent) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		err := st.AppendAudit(ctx, core.AuditEvent{Actor: "github:" + e.Login, Action: e.Action,
			ResourceType: "access_grant", ResourceID: e.GrantID, Result: "ok", SafeDetail: e.Detail})
		if err != nil {
			log.Printf("access grants: could not audit %s: %v", e.Action, err)
		}
	}
}
