package githubauth

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

func TestPickedRepositoriesArePrivateAndChosenOneByOne(t *testing.T) {
	const repos = `{"repositories":[{"id":1,"full_name":"acme/app","private":true},{"id":2,"full_name":"acme/site","private":false},{"id":4,"full_name":"acme/old","private":true,"archived":true}]}`
	for name, tc := range map[string]struct {
		installations string
		picked        int
		all           bool
	}{
		"selected":           {`{"id":7,"repository_selection":"selected","account":{"login":"acme"}}`, 1, false},
		"all":                {`{"id":7,"repository_selection":"all","account":{"login":"acme"}}`, 0, true},
		"not said":           {`{"id":7,"account":{"login":"acme"}}`, 0, true},
		"suspended":          {`{"id":7,"repository_selection":"selected","suspended_at":"2026-12-01T00:00:00Z","account":{"login":"acme"}}`, 0, false},
		"selected and all":   {`{"id":7,"repository_selection":"selected","account":{"login":"acme"}},{"id":8,"repository_selection":"all","account":{"login":"big"}}`, 1, true},
		"suspended with all": {`{"id":7,"repository_selection":"selected","account":{"login":"acme"}},{"id":8,"repository_selection":"all","suspended_at":"2026-12-01T00:00:00Z","account":{"login":"big"}}`, 1, false},
	} {
		t.Run(name, func(t *testing.T) {
			m, gh, _ := grantManager(t)
			gh.set("/user/installations", `{"installations":[`+tc.installations+`]}`)
			gh.set("/user/installations/7/repositories", repos)
			gh.set("/user/installations/8/repositories", `{"repositories":[{"id":3,"full_name":"big/secret","private":true}]}`)
			picked, all, err := m.PickedRepositories(ownerRequest(m, http.MethodPost, "c"))
			if err != nil || all != tc.all || len(picked) != tc.picked || tc.picked == 1 && picked[0].FullName != "acme/app" {
				t.Fatalf("picked=%+v all=%v err=%v", picked, all, err)
			}
		})
	}
}

// The dashboard reads this name to explain why a repository cannot connect.
func TestArchivedRepositoriesAreReported(t *testing.T) {
	m, gh, _ := grantManager(t)
	gh.set("/user/installations", `{"installations":[{"id":7,"account":{"login":"acme"}}]}`)
	gh.set("/user/installations/7/repositories", `{"repositories":[{"id":1,"full_name":"acme/old","private":true,"archived":true}]}`)
	repos, err := m.ConnectedRepositories(ownerRequest(m, http.MethodPost, "c"))
	if err != nil {
		t.Fatal(err)
	}
	if body, _ := json.Marshal(repos); !strings.Contains(string(body), `"archived":true`) {
		t.Fatalf("archived is missing: %s", body)
	}
}

func TestIsOwnerRequestNeedsTheOwnersSessionAndCSRF(t *testing.T) {
	m, _, _ := grantManager(t, userGrant("admin"))
	if !m.IsOwnerRequest(ownerRequest(m, http.MethodPost, "c")) {
		t.Fatal("refused the owner")
	}
	if m.IsOwnerRequest(ownerRequest(m, http.MethodPost, "")) || m.IsOwnerRequest(ownerRequest(m, http.MethodPost, "x")) {
		t.Fatal("accepted a missing or wrong CSRF token")
	}
	cookie, _ := signIn(t, m) // octocat, a granted admin
	r := sessionReq(cookie.Value)
	r.Method = http.MethodPost
	m.mu.Lock()
	r.Header.Set("X-RunnerHub-CSRF", m.sessions[cookie.Value].CSRF)
	m.mu.Unlock()
	if _, ok := m.Authenticate(r); !ok {
		t.Fatal("the granted admin is not signed in")
	}
	if m.IsOwnerRequest(r) || m.IsOwnerRequest(sessionReq("none")) {
		t.Fatal("accepted someone who is not the owner")
	}
}
