package api

import (
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/eutelic/runnerhub/internal/auth"
	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/githubauth"
)

// ParseHostEnrollment reads RUNNERHUB_HOST_ENROLLMENT. It reports whether only
// the owner may enroll hosts. Unknown values are an error, so that a typo does
// not leave enrollment open to every admin.
func ParseHostEnrollment(value string) (ownerOnly bool, err error) {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "", "admin":
		return false, nil
	case "owner":
		return true, nil
	}
	return false, fmt.Errorf("RUNNERHUB_HOST_ENROLLMENT must be admin or owner, not %q", value)
}

// hostEnrollmentAllowed guards every step of enrolling a machine through the
// API. An enrolled host outlives the access of whoever added it, so the owner
// can keep enrollment from admins whose role comes from an access grant. Admin
// API keys and trusted-proxy admins still count as the owner, as they do for
// other owner actions. The shared enrollment token is not checked here: agents
// present it themselves, and only someone who can read the server's secrets
// has it.
func (s *Service) hostEnrollmentAllowed(w http.ResponseWriter, r *http.Request, action string) bool {
	p := auth.PrincipalFrom(r.Context())
	if !p.IsAdmin() {
		problem(w, http.StatusForbidden, errors.New(action+" requires admin access"))
		return false
	}
	if s.OwnerOnlyEnrollment && !p.CanActAsOwner() {
		problem(w, http.StatusForbidden, errors.New("only the RunnerHub owner can enroll hosts on this RunnerHub"))
		return false
	}
	return true
}

// enrolledHostReview is a host for which someone who enrolled it, or renewed its
// credential, may no longer have admin access.
type enrolledHostReview struct {
	ID                 string         `json:"id"`
	Name               string         `json:"name"`
	State              core.HostState `json:"state"`
	SchedulingDisabled bool           `json:"schedulingDisabled"`
	EnrolledBy         string         `json:"enrolledBy,omitempty"`
	RenewedBy          string         `json:"renewedBy,omitempty"`
	// AdminAccess is for whoever of the two has the least. It is "no", or
	// "unknown" if an organization or team grant may still admit the person.
	AdminAccess githubauth.AdminAccess `json:"adminAccess"`
}

// GET /api/v1/access-grants/hosts lists, for the owner's session, the hosts
// enrolled or renewed by a GitHub user who has no admin access now or might not
// have it.
// Hosts enrolled with the shared token or an API key name no GitHub user and
// are not listed.
func (s *Service) listHostsToReview(w http.ResponseWriter, r *http.Request) {
	if !s.accessGrantsAllowed(w, r) {
		return
	}
	access, err := s.GitHubAuth.AdminAccess(r)
	if err != nil {
		grantProblem(w, err)
		return
	}
	hosts, err := s.Store.ListHosts(r.Context())
	if err != nil {
		problem(w, http.StatusInternalServerError, err)
		return
	}
	out := []enrolledHostReview{}
	for _, h := range hosts {
		if h.State == core.HostArchived {
			continue
		}
		has := githubauth.AdminAccessYes
		for _, name := range []string{h.EnrolledBy, h.RenewedBy} {
			login, signedIn := strings.CutPrefix(name, "github:")
			if !signedIn || has == githubauth.AdminAccessNo {
				continue
			}
			if a := access(login); a != githubauth.AdminAccessYes {
				has = a
			}
		}
		if has != githubauth.AdminAccessYes {
			out = append(out, enrolledHostReview{ID: h.ID, Name: h.Name, State: h.State,
				SchedulingDisabled: h.SchedulingDisabled, EnrolledBy: h.EnrolledBy, RenewedBy: h.RenewedBy, AdminAccess: has})
		}
	}
	writeJSON(w, http.StatusOK, out)
}
