package api

import (
	"errors"
	"github.com/eutelic/runnerhub/internal/auth"
	"github.com/eutelic/runnerhub/internal/githubauth"
	"net/http"
	"strings"
)

// visitorAccess says who the API takes a visitor for and what they may do.
type visitorAccess struct {
	Via  auth.Method `json:"via"`
	User string      `json:"user"`
	Role string      `json:"role"`
	// Owner is true for an admin who is not there through an access grant.
	// Managing access grants also needs the owner's GitHub session.
	Owner bool `json:"owner"`
}

// accessOf answers with the credential API requests use, which can differ from
// the GitHub session, or nil for a visitor the API refuses.
func (s *Service) accessOf(r *http.Request) *visitorAccess {
	if s.Auth == nil {
		return nil
	}
	p, via, err := s.Auth.Identify(r)
	if err != nil {
		return nil
	}
	return &visitorAccess{Via: via, User: firstNonEmpty(p.DisplayName, p.Name), Role: p.Role.Name(), Owner: p.CanActAsOwner()}
}

// GET /auth/github/status tells the dashboard who is looking. Anyone can ask,
// so a visitor without access learns only which way to sign in is offered.
func (s *Service) githubAuthStatus(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	access := s.accessOf(r)
	if s.GitHubAuth == nil {
		out := map[string]any{"enabled": false}
		if access != nil {
			out["access"], out["ownerOnlyEnrollment"] = access, s.OwnerOnlyEnrollment
		}
		if s.GitHubAppSetup != nil {
			out["setupUrl"] = "/setup/github-app"
		}
		writeJSON(w, 200, out)
		return
	}
	status := s.GitHubAuth.Status(r)
	writeJSON(w, 200, struct {
		githubauth.Status
		// OwnerOnlyEnrollment lets the dashboard explain why someone who is
		// not the owner cannot add machines.
		OwnerOnlyEnrollment bool           `json:"ownerOnlyEnrollment,omitempty"`
		Access              *visitorAccess `json:"access,omitempty"`
		// FirstConnect asks the owner's dashboard to connect the repositories
		// picked while the GitHub App was set up.
		FirstConnect bool `json:"firstConnect,omitempty"`
	}{status, (status.Authenticated || access != nil) && s.OwnerOnlyEnrollment, access, s.firstConnectPending(status.Owner)})
}
func (s *Service) githubLogin(w http.ResponseWriter, r *http.Request) {
	if s.GitHubAuth == nil {
		problem(w, 503, errors.New("github browser authentication is not configured"))
		return
	}
	s.GitHubAuth.BeginLogin(w, r)
}
func (s *Service) githubCallback(w http.ResponseWriter, r *http.Request) {
	if s.GitHubAuth == nil {
		problem(w, 503, errors.New("github browser authentication is not configured"))
		return
	}
	if s.GitHubAuth.Callback(w, r) {
		s.installationReturned.Store(true)
	}
}
func (s *Service) githubConfirmOwner(w http.ResponseWriter, r *http.Request) {
	if s.GitHubAuth == nil {
		problem(w, 503, errors.New("github browser authentication is not configured"))
		return
	}
	s.GitHubAuth.ConfirmOwner(w, r)
}
func (s *Service) githubIssueClaim(w http.ResponseWriter, r *http.Request) {
	if s.GitHubAuth == nil {
		problem(w, 503, errors.New("github browser authentication is not configured"))
		return
	}
	s.GitHubAuth.IssueClaim(w, r)
}
func (s *Service) githubInstall(w http.ResponseWriter, r *http.Request) {
	if s.GitHubAuth == nil {
		problem(w, 503, errors.New("github browser authentication is not configured"))
		return
	}
	s.GitHubAuth.Install(w, r)
}
func (s *Service) githubSetup(w http.ResponseWriter, r *http.Request) {
	if s.GitHubAuth == nil {
		problem(w, 503, errors.New("github browser authentication is not configured"))
		return
	}
	if s.GitHubAuth.Setup(w, r) {
		// Pools whose App was uninstalled may work again: look right away.
		s.installationReturned.Store(true)
	}
}
func (s *Service) githubLogout(w http.ResponseWriter, r *http.Request) {
	if s.GitHubAuth == nil {
		problem(w, 503, errors.New("github browser authentication is not configured"))
		return
	}
	s.GitHubAuth.Logout(w, r)
}
func (s *Service) githubInstallations(w http.ResponseWriter, r *http.Request) {
	if s.GitHubAuth == nil {
		problem(w, 503, errors.New("github browser authentication is not configured"))
		return
	}
	installations, err := s.GitHubAuth.AccessibleInstallations(r)
	if err != nil {
		problem(w, 401, err)
		return
	}
	writeJSON(w, 200, installations)
}
func (s *Service) queuedGitHubJobs(w http.ResponseWriter, r *http.Request) {
	if s.GitHubAuth == nil {
		problem(w, 503, errors.New("github browser authentication is not configured"))
		return
	}
	owner, repo := strings.TrimSpace(r.PathValue("owner")), strings.TrimSpace(r.PathValue("repo"))
	if owner == "" || repo == "" {
		problem(w, 400, errors.New("repository owner and name are required"))
		return
	}
	report, err := s.GitHubAuth.QueuedJobs(r, owner+"/"+repo)
	w.Header().Set("Cache-Control", "no-store")
	if err != nil {
		var queueError *githubauth.QueueInspectionError
		if errors.As(err, &queueError) {
			writeJSON(w, http.StatusBadGateway, map[string]any{
				"error": "Bad Gateway", "detail": truncate(err.Error()),
				"code": queueError.Code, "requestId": queueError.RequestID,
				"acceptedPermissions": queueError.AcceptedPermissions,
				"retryAt":             queueError.RetryAt,
				"installationId":      queueError.InstallationID,
			})
			return
		}
		problem(w, 502, err)
		return
	}
	writeJSON(w, 200, report)
}
func (s *Service) connectedRepositories(w http.ResponseWriter, r *http.Request) {
	if s.GitHubAuth == nil {
		problem(w, 503, errors.New("github browser authentication is not configured"))
		return
	}
	repos, err := s.GitHubAuth.ConnectedRepositories(r)
	if err != nil {
		problem(w, 401, err)
		return
	}
	writeJSON(w, 200, repos)
}

// githubAppSetup serves the dashboard GitHub App creation flow. It exists only
// while no GitHub App is configured.
func (s *Service) githubAppSetup(w http.ResponseWriter, r *http.Request) {
	if s.GitHubAppSetup == nil {
		http.NotFound(w, r)
		return
	}
	s.GitHubAppSetup.ServeHTTP(w, r)
}
