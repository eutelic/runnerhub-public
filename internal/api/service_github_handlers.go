package api

import (
	"errors"
	"github.com/eutelic/runnerhub/internal/githubauth"
	"net/http"
	"strings"
)

func (s *Service) githubAuthStatus(w http.ResponseWriter, r *http.Request) {
	if s.GitHubAuth == nil {
		out := map[string]any{"enabled": false}
		if s.GitHubAppSetup != nil {
			out["setupUrl"] = "/setup/github-app"
		}
		writeJSON(w, 200, out)
		return
	}
	writeJSON(w, 200, s.GitHubAuth.Status(r))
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
	s.GitHubAuth.Callback(w, r)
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
	s.GitHubAuth.Setup(w, r)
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
