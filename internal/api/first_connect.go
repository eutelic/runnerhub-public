package api

import (
	"errors"
	"fmt"
	"log"
	"net/http"

	"github.com/eutelic/runnerhub/internal/auth"
	"github.com/eutelic/runnerhub/internal/core"
)

// maxFirstConnect is how many repositories the dashboard connects without
// asking. Each one gets a pool and a GitHub listener of its own.
const maxFirstConnect = 25

// FirstConnector is the one-time permission to connect the repositories picked
// while setting up the GitHub App. See githubappsetup.FirstConnect.
type FirstConnector interface {
	Pending() bool
	Take() bool
}

type firstConnectResponse struct {
	// Repositories to connect now, through the ordinary connect request.
	Repositories []string `json:"repositories"`
	// Reason says why there are none: "all" (nobody picked any), "many", "used".
	Reason string `json:"reason,omitempty"`
}

// firstConnectPending tells the owner's dashboard to ask for the list.
func (s *Service) firstConnectPending(owner bool) bool {
	return owner && s.FirstConnect != nil && s.FirstConnect.Pending()
}

// POST /api/v1/github/first-connect uses up the permission and returns the
// repositories to connect. It connects nothing itself: each one still goes
// through POST /api/v1/github/connect and its checks. It is a POST with the
// owner's CSRF token, so that opening a link can never connect anything.
func (s *Service) firstConnect(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if s.GitHubAuth == nil {
		problem(w, http.StatusServiceUnavailable, errors.New("github browser authentication is not configured"))
		return
	}
	if s.Auth != nil && !auth.PrincipalFrom(r.Context()).CanActAsOwner() {
		problem(w, http.StatusForbidden, errors.New("only the RunnerHub owner can do this"))
		return
	}
	if !s.GitHubAuth.IsOwnerRequest(r) {
		problem(w, http.StatusForbidden, errors.New("only the RunnerHub owner, signed in with GitHub, can do this"))
		return
	}
	none := func(reason string) {
		writeJSON(w, http.StatusOK, firstConnectResponse{Repositories: []string{}, Reason: reason})
	}
	if !s.firstConnectPending(true) {
		none("used")
		return
	}
	pools, err := s.Store.ListPools(r.Context())
	if err != nil {
		problem(w, http.StatusInternalServerError, err)
		return
	}
	if len(pools) > 0 {
		// Not a new RunnerHub: its owner has already decided what to connect.
		s.FirstConnect.Take()
		none("used")
		return
	}
	picked, all, err := s.GitHubAuth.PickedRepositories(r)
	if err != nil {
		log.Printf("first connect: %v", err)
		problem(w, http.StatusBadGateway, errors.New("could not read the chosen repositories from GitHub"))
		return
	}
	switch {
	case all:
		s.FirstConnect.Take()
		none("all")
		return
	case len(picked) > maxFirstConnect:
		s.FirstConnect.Take()
		none("many")
		return
	case len(picked) == 0:
		none("") // The App is not installed yet. Keep the permission for that.
		return
	}
	if !s.FirstConnect.Take() {
		none("used") // Another tab was faster.
		return
	}
	out := firstConnectResponse{Repositories: make([]string, 0, len(picked))}
	for _, repo := range picked {
		out.Repositories = append(out.Repositories, repo.FullName)
	}
	_ = s.Store.AppendAudit(r.Context(), core.AuditEvent{Actor: actor(r.Context()), Action: "first_connect", ResourceType: "github_app",
		Result: "ok", SafeDetail: fmt.Sprintf("connecting %d repositories picked during setup", len(picked))})
	writeJSON(w, http.StatusOK, out)
}
