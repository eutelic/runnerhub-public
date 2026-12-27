package githubauth

import (
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/auth"
)

// The responses below copy the shapes in GitHub's documentation. They have not
// been compared with live GitHub; where the documentation leaves a case open,
// the test says so. Sources:
//
//   - Team membership, including the role of organization owners:
//     https://docs.github.com/rest/teams/members#get-team-membership-for-a-user
//   - Own organization membership (403 when the organization blocks the App):
//     https://docs.github.com/rest/orgs/members#get-an-organization-membership-for-the-authenticated-user
//   - Installations and their permissions:
//     https://docs.github.com/rest/apps/installations#list-app-installations-accessible-to-the-user-access-token
//   - "Resource not accessible by integration" and X-Accepted-GitHub-Permissions:
//     https://docs.github.com/rest/using-the-rest-api/troubleshooting-the-rest-api#resource-not-accessible
//   - Both membership endpoints need Members: read:
//     https://docs.github.com/rest/authentication/permissions-required-for-github-apps
//   - X-GitHub-SSO:
//     https://docs.github.com/rest/authentication/authenticating-to-the-rest-api#personal-access-tokens-and-saml-sso
//   - Rate limits:
//     https://docs.github.com/rest/using-the-rest-api/rate-limits-for-the-rest-api#exceeding-the-rate-limit
type documentedResponse struct {
	status int
	header map[string]string
	body   string
}

func (d documentedResponse) response(r *http.Request) *http.Response {
	out := resp(r, d.status, d.body)
	for name, value := range d.header {
		out.Header.Set(name, value)
	}
	return out
}

const (
	docsTeamMember = `{"url":"https://api.github.com/teams/71/memberships/octocat","role":"maintainer","state":"active"}`
	docsOrgMember  = `{"url":"https://api.github.com/orgs/acme/memberships/octocat","state":"active","role":"admin",
		"organization_url":"https://api.github.com/orgs/acme","direct_membership":true,"enterprise_teams_providing_indirect_membership":[],
		"organization":{"login":"acme","id":70,"node_id":"MDEyOk9yZ2FuaXphdGlvbjE=","url":"https://api.github.com/orgs/acme","description":"A great organization"},
		"user":{"login":"octocat","id":42,"type":"User","site_admin":false}}`
	teamDocs = "https://docs.github.com/rest/teams/members#get-team-membership-for-a-user"
	orgDocs  = "https://docs.github.com/rest/orgs/members#get-an-organization-membership-for-the-authenticated-user"
)

func docsError(status int, message, docs string, header map[string]string) documentedResponse {
	return documentedResponse{status, header,
		`{"message":"` + message + `","documentation_url":"` + docs + `","status":"` + strconv.Itoa(status) + `"}`}
}

// docsInstallations is one installation of the App on the organization acme.
func docsInstallations(permissions, suspendedAt string) documentedResponse {
	return documentedResponse{status: 200, body: `{"total_count":1,"installations":[{"id":1,
		"account":{"login":"acme","id":70,"node_id":"MDQ6VXNlcjE=","type":"Organization","site_admin":false},
		"app_id":1,"target_id":70,"target_type":"Organization","permissions":` + permissions + `,"events":[],
		"repository_selection":"all","app_slug":"runnerhub-test","suspended_at":` + suspendedAt + `,"suspended_by":null}]}`}
}

func TestDocumentedGitHubResponses(t *testing.T) {
	notFound := docsError(404, "Not Found", teamDocs, nil)
	noPermission := docsError(403, "Resource not accessible by integration", teamDocs, map[string]string{"X-Accepted-GitHub-Permissions": "members=read"})
	// The documentation gives the header, but only for personal access tokens,
	// and not the message.
	saml := docsError(403, "Resource protected by organization SAML enforcement. You must grant your OAuth token access to this organization.", orgDocs,
		map[string]string{"X-GitHub-SSO": "required; url=https://github.com/orgs/acme/sso?authorization_request=AAAA"})
	start := time.Now()
	reset := strconv.FormatInt(start.Add(10*time.Minute).Unix(), 10)
	limited := map[string]string{"X-RateLimit-Limit": "5000", "X-RateLimit-Remaining": "0", "X-RateLimit-Reset": reset}
	installed := docsInstallations(`{"actions":"read","members":"read","metadata":"read"}`, "null")

	type outcome int
	const (
		admitted outcome = iota
		refused          // no sign-in; a running session ends
		waits            // no sign-in; a running session is refused but kept
	)
	for name, tc := range map[string]struct {
		answer        documentedResponse // to every membership question
		orgAnswer     *documentedResponse
		installations documentedResponse
		want          outcome
		pause         time.Duration // before asking again, for waits
		addStatus     int           // refusing the owner's new grant, 0 if accepted
		addDetail     string
	}{
		"team and organization member": {
			answer: documentedResponse{status: 200, body: docsTeamMember}, orgAnswer: &documentedResponse{status: 200, body: docsOrgMember},
			installations: installed, want: admitted,
		},
		// "404 if user has no team membership."
		"organization owner outside the team": {
			answer: notFound, installations: installed, want: refused, addStatus: 400, addDetail: "check the name, that you are a member",
		},
		"App without Members: read": {
			answer: noPermission, installations: docsInstallations(`{"actions":"read","metadata":"read"}`, "null"),
			want: refused, addStatus: 400, addDetail: "set the organization permission Members to Read-only",
		},
		// The documentation does not say which of 403 and 404 it is.
		"App not installed, 404": {
			answer: notFound, installations: documentedResponse{status: 200, body: `{"total_count":0,"installations":[]}`},
			want: refused, addStatus: 400, addDetail: "doesn't show you an installation of the App on acme",
		},
		"App not installed, 403": {
			answer: noPermission, installations: documentedResponse{status: 200, body: `{"total_count":0,"installations":[]}`},
			want: refused, addStatus: 400, addDetail: "doesn't show you an installation of the App on acme",
		},
		"App suspended": {
			answer: noPermission, installations: docsInstallations(`{"members":"read"}`, `"2026-12-01T00:00:00Z"`),
			want: refused, addStatus: 400, addDetail: "is suspended",
		},
		"App blocked by the organization": {
			answer: docsError(403, "Forbidden", orgDocs, nil), installations: installed, want: refused, addStatus: 400, addDetail: "check the name",
		},
		"SAML sign-on required": {
			answer: saml, installations: installed, want: refused, addStatus: 400, addDetail: "sign in at https://github.com/orgs/acme/sso",
		},
		"primary rate limit, 403": {
			answer: docsError(403, "API rate limit exceeded for user ID 42.", teamDocs, limited), want: waits, pause: 10 * time.Minute, addStatus: 502, addDetail: "try again",
		},
		"primary rate limit, 429": {
			answer: docsError(429, "API rate limit exceeded for user ID 42.", teamDocs, limited), want: waits, pause: 10 * time.Minute, addStatus: 502, addDetail: "try again",
		},
		"secondary rate limit with Retry-After": {
			answer: docsError(403, "You have exceeded a secondary rate limit.", teamDocs, map[string]string{"Retry-After": "120", "X-RateLimit-Remaining": "4999"}),
			want:   waits, pause: 2 * time.Minute, addStatus: 502, addDetail: "try again",
		},
		// "Otherwise, wait for at least one minute before retrying."
		"secondary rate limit without Retry-After": {
			answer: docsError(403, "You have exceeded a secondary rate limit.", teamDocs, map[string]string{"X-RateLimit-Remaining": "4999"}),
			want:   waits, pause: time.Minute, addStatus: 502, addDetail: "try again",
		},
	} {
		t.Run(name, func(t *testing.T) {
			answers := func(gh *fakeGitHub) {
				gh.mu.Lock()
				defer gh.mu.Unlock()
				gh.documented = map[string]documentedResponse{
					memberPath: tc.answer, orgPath: tc.answer, "/user/installations": tc.installations,
				}
				if tc.orgAnswer != nil {
					gh.documented[orgPath] = *tc.orgAnswer
				}
			}
			for kind, grant := range map[string]AccessGrant{"team": teamGrant("operator"), "org": orgGrant("operator")} {
				// At sign-in.
				m, gh, _ := grantManager(t, grant)
				answers(gh)
				cookie, rec := signIn(t, m)
				if (cookie != nil) != (tc.want == admitted) {
					t.Fatalf("%s: sign-in = %d %q", kind, rec.Code, rec.Body)
				}
				// During a session that was admitted before.
				m, gh, _ = grantManager(t, grant)
				gh.set(memberPath, activeTeam)
				gh.set(orgPath, activeOrg)
				if cookie, rec = signIn(t, m); cookie == nil {
					t.Fatalf("%s: setup sign-in = %d %q", kind, rec.Code, rec.Body)
				}
				answers(gh)
				ageCheck(m, cookie.Value)
				p, ok := principalFor(m, cookie)
				if ok != (tc.want == admitted) || ok && p.Role != auth.RoleOperator {
					t.Fatalf("%s: running session = %+v %v", kind, p, ok)
				}
				m.mu.Lock()
				s, kept := m.sessions[cookie.Value]
				m.mu.Unlock()
				if kept != (tc.want != refused) {
					t.Fatalf("%s: session kept = %v", kind, kept)
				}
				if tc.want == waits {
					// The reset time was set at the start; a busy computer can take a while to get here.
					if wait := time.Until(s.accessRetryAt); wait < tc.pause-time.Since(start)-3*time.Second || wait > tc.pause+3*time.Second {
						t.Errorf("%s: asks again in %v, want %v", kind, wait, tc.pause)
					}
				}
			}
			if tc.addStatus == 0 {
				return
			}
			// When the owner adds a grant.
			m, gh, _ := grantManager(t)
			answers(gh)
			_, err := m.AddGrant(ownerRequest(m, http.MethodPost, "c"), "org", "acme", "viewer")
			var refusal *GrantError
			if !errors.As(err, &refusal) || refusal.Status != tc.addStatus || !strings.Contains(refusal.Detail, tc.addDetail) {
				t.Errorf("add = %v, want %d %q", err, tc.addStatus, tc.addDetail)
			}
		})
	}
}

func TestGrantListNamesMissingMembersPermission(t *testing.T) {
	inactive := orgGrant("viewer")
	inactive.ID, inactive.CreatedBy = "old", "oldboss"
	for name, tc := range map[string]struct {
		installations documentedResponse
		want          string // in the organization's and team's problem; empty for none
	}{
		"granted":       {docsInstallations(`{"members":"read"}`, "null"), ""},
		"write is more": {docsInstallations(`{"members":"write"}`, "null"), ""},
		"missing":       {docsInstallations(`{"actions":"read"}`, "null"), "no permission to read the members of acme"},
		"suspended":     {docsInstallations(`{"members":"read"}`, `"2026-12-01T00:00:00Z"`), "suspended"},
		"not installed": {documentedResponse{status: 200, body: `{"total_count":0,"installations":[]}`}, "doesn't show you an installation"},
		// The name now belongs to another organization.
		"another organization": {documentedResponse{status: 200, body: `{"installations":[{"id":1,"account":{"login":"acme","id":700},"permissions":{"members":"read"}}]}`}, "doesn't show you an installation"},
		"GitHub is down":       {documentedResponse{status: 503, body: `{}`}, "could not ask GitHub"},
	} {
		t.Run(name, func(t *testing.T) {
			m, gh, _ := grantManager(t, userGrant("viewer"), orgGrant("viewer"), teamGrant("viewer"), inactive)
			gh.documented = map[string]documentedResponse{"/user/installations": tc.installations}
			list, err := m.Grants(ownerRequest(m, http.MethodGet, ""))
			if err != nil || len(list) != 4 {
				t.Fatalf("list = %+v %v", list, err)
			}
			for _, g := range list {
				want := tc.want
				if g.Kind == "user" || g.Inactive {
					want = ""
				}
				if (g.Problem == "") != (want == "") || !strings.Contains(g.Problem, want) {
					t.Errorf("%s: problem = %q, want %q", g.ID, g.Problem, want)
				}
			}
		})
	}
	// Without organization or team grants GitHub is not asked.
	m, gh, _ := grantManager(t, userGrant("viewer"))
	if _, err := m.Grants(ownerRequest(m, http.MethodGet, "")); err != nil || gh.count("/user/installations") != 0 {
		t.Fatalf("err=%v, asked %d times", err, gh.count("/user/installations"))
	}
}

func TestAdminAccessOfAnEnroller(t *testing.T) {
	other := userGrant("viewer")
	other.ID, other.Name, other.GitHubID = "u2", "watcher", 43
	old := userGrant("admin")
	old.ID, old.Name, old.GitHubID, old.CreatedBy = "u3", "former", 44, "oldboss"
	m, _, _ := grantManager(t, userGrant("admin"), other, old)
	ask := func(login string) AdminAccess {
		t.Helper()
		access, err := m.AdminAccess(ownerRequest(m, http.MethodGet, ""))
		if err != nil {
			t.Fatal(err)
		}
		return access(login)
	}
	for login, want := range map[string]AdminAccess{"Boss": "yes", "OctoCat": "yes", "watcher": "no", "former": "no", "gone": "no"} {
		if got := ask(login); got != want {
			t.Errorf("%s = %q, want %q", login, got, want)
		}
	}
	if _, err := m.AdminAccess(sessionReq("nobody")); err == nil {
		t.Error("answered without the owner's session")
	}

	// An admin team may admit anyone; a running session settles it.
	m, gh, _ := grantManager(t, teamGrant("admin"))
	if got := ask("octocat"); got != AdminAccessUnknown {
		t.Errorf("possible team member = %q", got)
	}
	gh.set(memberPath, activeTeam)
	if cookie, rec := signIn(t, m); cookie == nil {
		t.Fatalf("sign-in = %d", rec.Code)
	}
	if got := ask("octocat"); got != AdminAccessYes {
		t.Errorf("signed-in team member = %q", got)
	}
	// A viewer team admits no admins.
	m, _, _ = grantManager(t, teamGrant("viewer"))
	if got := ask("octocat"); got != AdminAccessNo {
		t.Errorf("viewer team = %q", got)
	}
}

func TestSigningInAgainEndsTheOldSession(t *testing.T) {
	m, _, dir := grantManager(t, userGrant("viewer"))
	first, _ := signIn(t, m)
	other, _ := signIn(t, m) // Another browser: untouched below.
	state, binding := beginLogin(t, m)
	second := cookieNamed(callbackFrom(m, state, binding, first), sessionCookieName)
	if second == nil {
		t.Fatal("second sign-in refused")
	}
	for name, c := range map[string]struct {
		cookie *http.Cookie
		want   bool
	}{"replaced": {first, false}, "other browser": {other, true}, "new": {second, true}} {
		if _, ok := principalFor(m, c.cookie); ok != c.want {
			t.Errorf("%s session usable = %v, want %v", name, ok, c.want)
		}
	}
	if raw, _ := os.ReadFile(filepath.Join(dir, sessionsFileName)); strings.Contains(string(raw), first.Value) {
		t.Error("the replaced session's GitHub token stayed on disk")
	}
}

func TestUnfinishedSignInsAreBounded(t *testing.T) {
	m, _, _ := grantManager(t, userGrant("viewer"))
	now := time.Now()
	for i := range maxLoginStates {
		m.states["flood-"+strconv.Itoa(i)] = loginState{expiresAt: now.Add(time.Duration(i+1) * time.Millisecond).Add(time.Minute)}
	}
	state, binding := beginLogin(t, m)
	if len(m.states) != maxLoginStates {
		t.Fatalf("%d unfinished sign-ins, want at most %d", len(m.states), maxLoginStates)
	}
	if _, kept := m.states["flood-0"]; kept {
		t.Error("the oldest sign-in was kept")
	}
	if cookieNamed(callbackFrom(m, state, binding), sessionCookieName) == nil {
		t.Error("the newest sign-in failed")
	}
}

func TestSignInErrorsDoNotNameServerPaths(t *testing.T) {
	m, _, dir := grantManager(t)
	// The lock cannot be opened, for example after a volume's owner changed.
	if err := os.Mkdir(filepath.Join(dir, ".github-owner.lock"), 0o700); err != nil {
		t.Fatal(err)
	}
	cookie, rec := signIn(t, m)
	if cookie != nil || rec.Code != http.StatusForbidden || strings.Contains(rec.Body.String(), dir) || !strings.Contains(rec.Body.String(), "owner record") {
		t.Fatalf("sign-in = %d %q", rec.Code, rec.Body)
	}
}
