package githubauth

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/auth"
)

// fakeGitHub answers for one signed-in account. Unlisted paths return 404.
type fakeGitHub struct {
	mu    sync.Mutex
	paths map[string]string // API path -> JSON body, or a failure such as "!503" or "!rate"
	calls map[string]int
	hook  func(path string) // runs before each answer, without the lock
	// documented answers take precedence over paths.
	documented map[string]documentedResponse
}

func (g *fakeGitHub) set(path, body string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.paths[path] = body
}

func (g *fakeGitHub) count(path string) int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.calls[path]
}

func (g *fakeGitHub) unset(path string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	delete(g.paths, path)
}

func (g *fakeGitHub) RoundTrip(r *http.Request) (*http.Response, error) {
	g.mu.Lock()
	hook := g.hook
	g.mu.Unlock()
	if hook != nil {
		hook(r.URL.Path)
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.calls[r.URL.Path]++
	if doc, ok := g.documented[r.URL.Path]; ok {
		return doc.response(r), nil
	}
	body, ok := g.paths[r.URL.Path]
	switch {
	case r.URL.Path == "/login/oauth/access_token" && !ok:
		return resp(r, 200, `{"access_token":"tok","expires_in":28800,"refresh_token":"ref"}`), nil
	case !ok:
		return resp(r, 404, `{"message":"Not Found"}`), nil
	case body == "!401":
		return resp(r, 401, `{"message":"Bad credentials"}`), nil
	case body == "!403":
		return resp(r, 403, `{"message":"Resource not accessible by integration"}`), nil
	case body == "!429":
		return resp(r, 429, `{"message":"Too Many Requests"}`), nil
	case body == "!rate":
		limited := resp(r, 403, `{"message":"API rate limit exceeded for user ID 42."}`)
		limited.Header.Set("X-RateLimit-Remaining", "0")
		return limited, nil
	case body == "!secondary":
		limited := resp(r, 403, `{"message":"You have exceeded a secondary rate limit."}`)
		limited.Header.Set("Retry-After", "60")
		return limited, nil
	case body == "!503":
		return resp(r, 503, `{}`), nil
	case body == "!net":
		return nil, errors.New("connection refused")
	}
	return resp(r, 200, body), nil
}

const (
	memberPath = "/organizations/70/team/71/memberships/octocat"
	orgPath    = "/user/memberships/orgs/acme"
	activeTeam = `{"state":"active","role":"member"}`
	activeOrg  = `{"state":"active","role":"member","organization":{"id":70,"login":"acme"}}`
)

func userGrant(role string) AccessGrant {
	return AccessGrant{ID: "u-" + role, Kind: "user", Name: "octocat", GitHubID: 42, Role: role, CreatedBy: "boss"}
}
func orgGrant(role string) AccessGrant {
	return AccessGrant{ID: "o-" + role, Kind: "org", Name: "acme", GitHubID: 70, Role: role, CreatedBy: "Boss"}
}
func teamGrant(role string) AccessGrant {
	return AccessGrant{ID: "t-" + role, Kind: "team", Name: "acme/ops", GitHubID: 71, OrgID: 70, Role: role, CreatedBy: "boss"}
}

func grantManager(t *testing.T, grants ...AccessGrant) (*Manager, *fakeGitHub, string) {
	t.Helper()
	dir := t.TempDir()
	gh := &fakeGitHub{calls: map[string]int{}, paths: map[string]string{"/user": `{"id":42,"login":"octocat"}`}}
	if err := os.WriteFile(filepath.Join(dir, OwnerFileName), []byte("boss\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if len(grants) > 0 {
		writeGrants(t, dir, grants...)
	}
	return restartManager(t, dir, gh), gh, dir
}

func restartManager(t *testing.T, dir string, gh *fakeGitHub) *Manager {
	t.Helper()
	m, err := New(Config{ClientID: "Iv1.test", ClientSecret: "secret", AppSlug: "runnerhub-test", PublicURL: testOrigin,
		APIURL: "https://api.github.test", StateDir: dir, HTTPClient: &http.Client{Transport: gh}})
	if err != nil {
		t.Fatal(err)
	}
	// Removing a grant settles sessions in the background and writes the
	// session file; that must finish before the test's directory is removed.
	t.Cleanup(m.background.Wait)
	return m
}

func writeGrants(t *testing.T, dir string, grants ...AccessGrant) {
	t.Helper()
	data, err := json.Marshal(grantsFile{Version: 1, Grants: grants})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, GrantsFileName), data, 0o600); err != nil {
		t.Fatal(err)
	}
}

// signIn runs the real OAuth flow and returns the session cookie, if any.
func signIn(t *testing.T, m *Manager) (*http.Cookie, *httptest.ResponseRecorder) {
	t.Helper()
	state, binding := beginLogin(t, m)
	rec := callbackFrom(m, state, binding)
	return cookieNamed(rec, sessionCookieName), rec
}

func principalFor(m *Manager, c *http.Cookie) (auth.Principal, bool) {
	return m.Authenticate(sessionReq(c.Value))
}

// ageCheck makes the session's last membership check older than the interval.
func ageCheck(m *Manager, sid string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s := m.sessions[sid]
	s.accessCheckedAt, s.accessRetryAt = time.Now().Add(-accessRecheckInterval), time.Time{}
	m.sessions[sid] = s
}

func TestGrantSignInMatrix(t *testing.T) {
	refusal := httptest.NewRecorder()
	signInProblem(refusal, http.StatusForbidden, "You can't sign in with this account", "runnerhub is owned by github user boss", loginState{})
	stranger := AccessGrant{ID: "x", Kind: "user", Name: "octocat", GitHubID: 99, Role: "admin", CreatedBy: "boss"}
	for name, tc := range map[string]struct {
		grants []AccessGrant
		github map[string]string
		want   auth.Role // RoleNone means refused
	}{
		"no grants":                           {want: auth.RoleNone},
		"added by a previous owner":           {grants: []AccessGrant{{ID: "x", Kind: "user", Name: "octocat", GitHubID: 42, Role: "admin", CreatedBy: "oldboss"}}, want: auth.RoleNone},
		"added by nobody":                     {grants: []AccessGrant{{ID: "x", Kind: "user", Name: "octocat", GitHubID: 42, Role: "admin"}}, want: auth.RoleNone},
		"team answer without a role":          {grants: []AccessGrant{teamGrant("viewer")}, github: map[string]string{memberPath: `{"state":"active"}`}, want: auth.RoleNone},
		"direct viewer":                       {grants: []AccessGrant{userGrant("viewer")}, want: auth.RoleViewer},
		"direct operator":                     {grants: []AccessGrant{userGrant("operator")}, want: auth.RoleOperator},
		"direct admin":                        {grants: []AccessGrant{userGrant("admin")}, want: auth.RoleAdmin},
		"same login, different account":       {grants: []AccessGrant{stranger}, want: auth.RoleNone},
		"GitHub sends no user ID":             {grants: []AccessGrant{userGrant("admin")}, github: map[string]string{"/user": `{"login":"octocat"}`}, want: auth.RoleNone},
		"org member":                          {grants: []AccessGrant{orgGrant("viewer")}, github: map[string]string{orgPath: activeOrg}, want: auth.RoleViewer},
		"org admin":                           {grants: []AccessGrant{orgGrant("viewer")}, github: map[string]string{orgPath: strings.Replace(activeOrg, `"member"`, `"admin"`, 1)}, want: auth.RoleViewer},
		"not an org member":                   {grants: []AccessGrant{orgGrant("viewer")}, want: auth.RoleNone},
		"org invitation pending":              {grants: []AccessGrant{orgGrant("viewer")}, github: map[string]string{orgPath: strings.Replace(activeOrg, "active", "pending", 1)}, want: auth.RoleNone},
		"org billing manager":                 {grants: []AccessGrant{orgGrant("viewer")}, github: map[string]string{orgPath: strings.Replace(activeOrg, `"member"`, `"billing_manager"`, 1)}, want: auth.RoleNone},
		"org name now another org":            {grants: []AccessGrant{orgGrant("viewer")}, github: map[string]string{orgPath: strings.Replace(activeOrg, "70", "700", 1)}, want: auth.RoleNone},
		"team member":                         {grants: []AccessGrant{teamGrant("operator")}, github: map[string]string{memberPath: activeTeam}, want: auth.RoleOperator},
		"not a team member":                   {grants: []AccessGrant{teamGrant("operator")}, want: auth.RoleNone},
		"team invitation pending":             {grants: []AccessGrant{teamGrant("operator")}, github: map[string]string{memberPath: `{"state":"pending","role":"member"}`}, want: auth.RoleNone},
		"App lacks Members: read":             {grants: []AccessGrant{teamGrant("operator")}, github: map[string]string{memberPath: "!403"}, want: auth.RoleNone},
		"GitHub is down":                      {grants: []AccessGrant{teamGrant("operator")}, github: map[string]string{memberPath: "!503"}, want: auth.RoleNone},
		"empty membership answer":             {grants: []AccessGrant{teamGrant("operator"), orgGrant("admin")}, github: map[string]string{memberPath: "{}", orgPath: "{}"}, want: auth.RoleNone},
		"highest role wins":                   {grants: []AccessGrant{userGrant("viewer"), orgGrant("operator"), teamGrant("admin")}, github: map[string]string{orgPath: activeOrg, memberPath: activeTeam}, want: auth.RoleAdmin},
		"unverifiable higher grant is no use": {grants: []AccessGrant{teamGrant("admin"), userGrant("viewer")}, github: map[string]string{memberPath: "!503"}, want: auth.RoleViewer},
	} {
		t.Run(name, func(t *testing.T) {
			m, gh, dir := grantManager(t, tc.grants...)
			for path, body := range tc.github {
				gh.set(path, body)
			}
			cookie, rec := signIn(t, m)
			if tc.want == auth.RoleNone {
				if cookie != nil || rec.Code != http.StatusForbidden || len(m.sessions) != 0 {
					t.Fatalf("admitted: %d %q", rec.Code, rec.Body)
				}
				// Every refusal reads the same, so it says nothing about grants.
				if got := rec.Body.String(); got != refusal.Body.String() || !strings.Contains(got, "runnerhub is owned by github user boss") {
					t.Fatalf("refusal changed: %q", got)
				}
				return
			}
			if cookie == nil {
				t.Fatalf("refused: %d %q", rec.Code, rec.Body)
			}
			p, ok := principalFor(m, cookie)
			if !ok || p.Role != tc.want || !p.Granted || p.CanActAsOwner() || p.Name != "github:octocat" {
				t.Fatalf("principal = %+v ok=%v, want role %v", p, ok, tc.want)
			}
			if raw, _ := os.ReadFile(filepath.Join(dir, OwnerFileName)); string(raw) != "boss\n" {
				t.Fatalf("owner record changed to %q", raw)
			}
		})
	}
}

func TestGrantNeverAdmitsWithoutAReadableOwner(t *testing.T) {
	m, _, dir := grantManager(t, userGrant("admin"))
	owner := filepath.Join(dir, OwnerFileName)
	if err := os.WriteFile(owner, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if cookie, rec := signIn(t, m); cookie != nil || rec.Code != http.StatusForbidden {
		t.Fatalf("empty owner record: %d", rec.Code)
	}
	// With no owner at all, sign-in is the ownership flow, never a grant.
	m.owner = "octocat"
	if err := os.Remove(owner); err != nil {
		t.Fatal(err)
	}
	if cookie, rec := signIn(t, m); cookie != nil || !strings.Contains(rec.Body.String(), "Become the RunnerHub owner?") {
		t.Fatalf("missing owner record: %d", rec.Code)
	}
}

func TestLostMembershipEndsAccessWithinOneCheck(t *testing.T) {
	for name, age := range map[string]func(*Manager, string){
		"interval": ageCheck,
		"token refresh": func(m *Manager, sid string) {
			m.mu.Lock()
			defer m.mu.Unlock()
			s := m.sessions[sid]
			s.TokenExpiresAt = time.Now().Add(time.Minute)
			m.sessions[sid] = s
		},
	} {
		t.Run(name, func(t *testing.T) {
			m, gh, dir := grantManager(t, teamGrant("operator"))
			gh.set(memberPath, activeTeam)
			cookie, _ := signIn(t, m)
			if _, ok := principalFor(m, cookie); !ok || gh.count(memberPath) != 1 {
				t.Fatalf("fresh session refused or rechecked early: %d checks", gh.count(memberPath))
			}
			age(m, cookie.Value)
			if _, ok := principalFor(m, cookie); !ok || gh.count(memberPath) != 2 {
				t.Fatalf("member refused, or not rechecked: %d checks", gh.count(memberPath))
			}
			gh.unset(memberPath) // Removed from the team.
			age(m, cookie.Value)
			if _, ok := principalFor(m, cookie); ok {
				t.Fatal("former member kept access after a check")
			}
			raw, _ := os.ReadFile(filepath.Join(dir, sessionsFileName))
			if len(m.sessions) != 0 || strings.Contains(string(raw), cookie.Value) {
				t.Fatal("ended session kept in memory or on disk")
			}
		})
	}
}

func TestUnverifiableMembershipIsRefusedUntilConfirmed(t *testing.T) {
	m, gh, _ := grantManager(t, teamGrant("viewer"))
	gh.set(memberPath, activeTeam)
	cookie, _ := signIn(t, m)
	for _, outage := range []string{"!503", "!net"} {
		gh.set(memberPath, outage)
		ageCheck(m, cookie.Value)
		before := gh.count(memberPath)
		for range 3 {
			if _, ok := principalFor(m, cookie); ok {
				t.Fatalf("%s: unverified membership admitted", outage)
			}
		}
		if n := gh.count(memberPath) - before; n != 1 {
			t.Fatalf("%s: %d checks without a pause", outage, n)
		}
	}
	gh.set(memberPath, activeTeam)
	ageCheck(m, cookie.Value)
	if _, ok := principalFor(m, cookie); !ok {
		t.Fatal("session did not recover when GitHub confirmed membership")
	}
}

func TestConcurrentRequestsShareOneMembershipCheck(t *testing.T) {
	m, gh, _ := grantManager(t, teamGrant("viewer"))
	gh.set(memberPath, activeTeam)
	cookie, _ := signIn(t, m)
	ageCheck(m, cookie.Value)
	var wg sync.WaitGroup
	for range 20 {
		wg.Go(func() {
			if _, ok := principalFor(m, cookie); !ok {
				t.Error("member refused")
			}
		})
	}
	wg.Wait()
	if n := gh.count(memberPath); n != 2 {
		t.Fatalf("%d membership calls, want sign-in plus one", n)
	}
}

func TestRestartRechecksMembership(t *testing.T) {
	m, gh, dir := grantManager(t, teamGrant("operator"))
	gh.set(memberPath, activeTeam)
	cookie, _ := signIn(t, m)
	m = restartManager(t, dir, gh)
	if p, ok := principalFor(m, cookie); !ok || p.Role != auth.RoleOperator || !p.Granted || gh.count(memberPath) != 2 {
		t.Fatalf("after restart: %+v ok=%v checks=%d", p, ok, gh.count(memberPath))
	}
}

func TestRenamedAndReusedLogins(t *testing.T) {
	m, gh, _ := grantManager(t, userGrant("viewer"))
	cookie, _ := signIn(t, m)
	// The same account under a new login keeps access and is audited by it.
	gh.set("/user", `{"id":42,"login":"octocat-new"}`)
	ageCheck(m, cookie.Value)
	if p, ok := principalFor(m, cookie); !ok || p.Name != "github:octocat-new" {
		t.Fatalf("renamed account: %+v ok=%v", p, ok)
	}
	if again, _ := signIn(t, m); again == nil {
		t.Fatal("renamed account could not sign in")
	}
	// Whoever registers the old login gets nothing.
	gh.set("/user", `{"id":43,"login":"octocat"}`)
	if other, _ := signIn(t, m); other != nil {
		t.Fatal("reused login inherited the grant")
	}
	// A session whose token now answers for another account ends.
	ageCheck(m, cookie.Value)
	if _, ok := principalFor(m, cookie); ok {
		t.Fatal("session survived a change of account")
	}
}

func ownerRequest(m *Manager, method, csrf string) *http.Request {
	m.mu.Lock()
	m.sessions["owner"] = session{Login: "boss", Token: "t", CSRF: "c", ExpiresAt: time.Now().Add(time.Hour)}
	m.mu.Unlock()
	r := sessionReq("owner")
	r.Method = method
	r.Header.Set("X-RunnerHub-CSRF", csrf)
	return r
}

func TestRemovingGrantEndsItsSessionsOnly(t *testing.T) {
	other := userGrant("viewer")
	other.ID, other.GitHubID = "u-other", 43
	m, gh, dir := grantManager(t, userGrant("admin"), other)
	events := recordEvents(m)
	admin, _ := signIn(t, m)
	gh.set("/user", `{"id":43,"login":"friend"}`)
	viewer, _ := signIn(t, m)
	if _, _, err := m.RemoveGrant(ownerRequest(m, http.MethodDelete, "wrong"), "u-admin"); err == nil {
		t.Fatal("grant removed without CSRF")
	}
	if _, owner, err := m.RemoveGrant(ownerRequest(m, http.MethodDelete, "c"), "u-admin"); err != nil || owner != "boss" {
		t.Fatalf("removed by %q: %v", owner, err)
	}
	// Nothing else could admit this account, so its token is already gone.
	if raw, _ := os.ReadFile(filepath.Join(dir, sessionsFileName)); strings.Contains(string(raw), admin.Value) {
		t.Fatal("removed session still on disk")
	}
	if _, ok := principalFor(m, admin); ok {
		t.Fatal("session outlived its grant")
	}
	if _, ok := principalFor(m, viewer); !ok {
		t.Fatal("unrelated session ended")
	}
	if _, ok := m.Authenticate(ownerRequest(m, http.MethodGet, "")); !ok {
		t.Fatal("owner session ended")
	}
	want := []string{"octocat access_sign_in u-admin admin for user octocat", "friend access_sign_in u-other viewer for user octocat",
		"octocat access_session_ended u-admin the access grant was removed"}
	if got := events(); !slices.Equal(got, want) {
		t.Fatalf("events = %q", got)
	}
}

// recordEvents collects access events as "login action grant detail".
func recordEvents(m *Manager) func() []string {
	var mu sync.Mutex
	var events []string
	m.SetAccessAuditor(func(e AccessEvent) {
		mu.Lock()
		defer mu.Unlock()
		events = append(events, strings.Join([]string{e.Login, e.Action, e.GrantID, e.Detail}, " "))
	})
	return func() []string {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(events)
	}
}

func TestSessionFollowsItsHighestGrant(t *testing.T) {
	m, gh, dir := grantManager(t, userGrant("viewer"))
	cookie, _ := signIn(t, m)
	expect := func(step string, want auth.Role) {
		t.Helper()
		if p, ok := principalFor(m, cookie); !ok || p.Role != want || !p.Granted {
			t.Fatalf("%s: %+v ok=%v, want role %v", step, p, ok, want)
		}
	}
	expect("sign-in", auth.RoleViewer)

	gh.set(memberPath, activeTeam)
	writeGrants(t, dir, userGrant("viewer"), teamGrant("admin"))
	ageCheck(m, cookie.Value)
	expect("higher grant added", auth.RoleAdmin)
	m = restartManager(t, dir, gh)
	events := recordEvents(m)
	expect("restart", auth.RoleAdmin)

	writeGrants(t, dir, userGrant("viewer"), teamGrant("operator"))
	ageCheck(m, cookie.Value)
	expect("operator grant added", auth.RoleOperator)
	gh.unset(memberPath)
	ageCheck(m, cookie.Value)
	expect("left the team", auth.RoleViewer)

	// A higher grant that cannot be verified never applies.
	gh.set(memberPath, "!503")
	ageCheck(m, cookie.Value)
	expect("outage", auth.RoleViewer)

	// Removing the higher grant applies at once, not at the next check.
	gh.set(memberPath, activeTeam)
	ageCheck(m, cookie.Value)
	expect("back in the team", auth.RoleOperator)
	if _, _, err := m.RemoveGrant(ownerRequest(m, http.MethodDelete, "c"), "t-operator"); err != nil {
		t.Fatal(err)
	}
	expect("higher grant removed", auth.RoleViewer)
	// The background settling may be the one that moves the session and
	// records the change, so its event can arrive after the role is visible.
	m.background.Wait()

	operator, viewer := "octocat access_grant_changed t-operator now operator for team acme/ops", "octocat access_grant_changed u-viewer now viewer for user octocat"
	want := []string{operator, viewer, operator, viewer}
	if got := events(); !slices.Equal(got, want) {
		t.Fatalf("events = %q", got)
	}
}

func TestRemovedGrantSettlesAbsentPeople(t *testing.T) {
	// The other grant might admit them, so GitHub is asked in the background.
	m, _, dir := grantManager(t, userGrant("admin"), orgGrant("viewer"))
	ended := make(chan AccessEvent, 1)
	cookie, _ := signIn(t, m)
	m.SetAccessAuditor(func(e AccessEvent) { ended <- e })
	if _, _, err := m.RemoveGrant(ownerRequest(m, http.MethodDelete, "c"), "u-admin"); err != nil {
		t.Fatal(err)
	}
	select {
	case e := <-ended:
		if e.Action != "access_session_ended" {
			t.Fatalf("event = %+v", e)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("session of a removed grant was never settled")
	}
	if raw, _ := os.ReadFile(filepath.Join(dir, sessionsFileName)); strings.Contains(string(raw), cookie.Value) {
		t.Fatal("token kept on disk")
	}
}

func TestGitHubRefusalsEndTheSession(t *testing.T) {
	const noRefresh = `{"access_token":"tok"}`
	for name, tc := range map[string]struct {
		tokens, path, answer string
		kept                 bool
	}{
		"revoked token, no refresh":         {noRefresh, "/user", "!401", false},
		"revoked token during team check":   {noRefresh, memberPath, "!401", false},
		"rejected token that can refresh":   {"", "/user", "!401", true},
		"App lost Members: read":            {"", memberPath, "!403", false},
		"outage, no refresh":                {noRefresh, "/user", "!503", true},
		"network error, no refresh":         {noRefresh, memberPath, "!net", true},
		"answers for another account":       {"", "/user", `{"id":43,"login":"octocat"}`, false},
		"membership without an active role": {"", memberPath, `{"state":"active"}`, false},
	} {
		t.Run(name, func(t *testing.T) {
			m, gh, dir := grantManager(t, teamGrant("operator"))
			gh.set(memberPath, activeTeam)
			if tc.tokens != "" {
				gh.set("/login/oauth/access_token", tc.tokens)
			}
			cookie, _ := signIn(t, m)
			events := recordEvents(m)
			gh.set(tc.path, tc.answer)
			ageCheck(m, cookie.Value)
			if _, ok := principalFor(m, cookie); ok {
				t.Fatal("admitted")
			}
			raw, _ := os.ReadFile(filepath.Join(dir, sessionsFileName))
			if kept := strings.Contains(string(raw), cookie.Value); kept != tc.kept || (len(m.sessions) == 1) != tc.kept {
				t.Fatalf("stored=%v in memory=%d, want kept=%v", kept, len(m.sessions), tc.kept)
			}
			if got := events(); (len(got) == 0) != tc.kept || !tc.kept && !strings.HasPrefix(got[0], "octocat access_session_ended t-operator ") {
				t.Fatalf("events = %q", got)
			}
		})
	}
}

func TestGrantedSessionsNeedTheOwnerWhoAdmittedThem(t *testing.T) {
	for name, tc := range map[string]struct {
		spoil func(path string) error
		kept  bool // the session works again once the record is restored
	}{
		"empty":      {spoil: func(p string) error { return os.WriteFile(p, nil, 0o600) }, kept: true},
		"blank":      {spoil: func(p string) error { return os.WriteFile(p, []byte(" \n"), 0o600) }, kept: true},
		"missing":    {spoil: os.Remove, kept: true},
		"unreadable": {spoil: func(p string) error { return errors.Join(os.Remove(p), os.Mkdir(p, 0o700)) }, kept: true},
		"changed":    {spoil: func(p string) error { return os.WriteFile(p, []byte("newboss\n"), 0o600) }},
	} {
		t.Run(name, func(t *testing.T) {
			m, _, dir := grantManager(t, userGrant("admin"))
			cookie, _ := signIn(t, m)
			if _, ok := principalFor(m, cookie); !ok {
				t.Fatal("refused before the owner record changed")
			}
			before, _ := os.ReadFile(filepath.Join(dir, GrantsFileName))
			owner := filepath.Join(dir, OwnerFileName)
			if err := tc.spoil(owner); err != nil {
				t.Fatal(err)
			}
			if _, ok := principalFor(m, cookie); ok {
				t.Fatal("granted session admitted")
			}
			if st := m.Status(sessionReq(cookie.Value)); st.Authenticated {
				t.Fatalf("status = %+v", st)
			}
			if after, _ := os.ReadFile(filepath.Join(dir, GrantsFileName)); string(after) != string(before) {
				t.Fatal("grant file changed")
			}
			if err := errors.Join(os.RemoveAll(owner), os.WriteFile(owner, []byte("boss\n"), 0o600)); err != nil {
				t.Fatal(err)
			}
			if _, ok := principalFor(m, cookie); ok != tc.kept {
				t.Fatalf("after restoring the record: ok=%v, want %v", ok, tc.kept)
			}
		})
	}
}

func TestNewOwnerRecreatesGrants(t *testing.T) {
	m, gh, dir := grantManager(t, userGrant("admin"))
	gh.set("/users/octocat", `{"id":42,"login":"octocat","type":"User"}`)
	if err := os.WriteFile(filepath.Join(dir, OwnerFileName), []byte("newboss\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	request := func() *http.Request {
		r := ownerRequest(m, http.MethodPost, "c")
		m.mu.Lock()
		s := m.sessions["owner"]
		s.Login = "newboss"
		m.sessions["owner"] = s
		m.mu.Unlock()
		return r
	}
	if list, err := m.Grants(request()); err != nil || len(list) != 1 || !list[0].Inactive {
		t.Fatalf("grants = %+v err=%v", list, err)
	}
	if cookie, _ := signIn(t, m); cookie != nil {
		t.Fatal("previous owner's grant honoured")
	}
	if _, err := m.AddGrant(request(), "user", "octocat", "viewer"); err != nil {
		t.Fatal(err)
	}
	cookie, _ := signIn(t, m)
	if cookie == nil {
		t.Fatal("re-created grant refused")
	}
	if p, _ := principalFor(m, cookie); p.Role != auth.RoleViewer {
		t.Fatalf("role came from the previous owner's grant: %+v", p)
	}
	list, err := m.Grants(request())
	if err != nil || len(list) != 2 || !list[0].Inactive || list[1].Inactive {
		t.Fatalf("grants = %+v err=%v", list, err)
	}
	if _, _, err := m.RemoveGrant(request(), "u-admin"); err != nil {
		t.Fatalf("inactive grant could not be removed: %v", err)
	}
	if _, ok := principalFor(m, cookie); !ok {
		t.Fatal("removing the inactive grant ended a session")
	}
}

// A membership check that began with the old token must not stand in for the
// check that a token refresh asks for.
func TestCheckWithOldTokenDoesNotReplaceTheOneAfterRefresh(t *testing.T) {
	m, gh, _ := grantManager(t, teamGrant("operator"))
	gh.set(memberPath, activeTeam)
	cookie, _ := signIn(t, m)
	ageCheck(m, cookie.Value)
	reached, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	gh.mu.Lock()
	gh.hook = func(path string) {
		if path == memberPath {
			once.Do(func() { close(reached); <-release })
		}
	}
	gh.mu.Unlock()
	first := make(chan bool)
	go func() { _, ok := principalFor(m, cookie); first <- ok }()
	<-reached

	// While GitHub answers for the old token, another request refreshes it.
	m.mu.Lock()
	s := m.sessions[cookie.Value]
	s.TokenExpiresAt = time.Now().Add(time.Minute)
	m.sessions[cookie.Value] = s
	m.mu.Unlock()
	if _, ok, _, done := m.sessionStep(t.Context(), cookie.Value); !ok || !done {
		t.Fatal("refresh failed")
	}
	close(release)
	if !<-first {
		t.Fatal("member refused")
	}
	// Sign-in, the overtaken check, and the one with the new token.
	if n := gh.count(memberPath); n != 3 {
		t.Fatalf("%d membership checks, want 3", n)
	}
}

func TestLogoutWorksWhenAccessIsRefused(t *testing.T) {
	m, gh, dir := grantManager(t, teamGrant("viewer"))
	gh.set(memberPath, activeTeam)
	cookie, _ := signIn(t, m)
	m.mu.Lock()
	csrf := m.sessions[cookie.Value].CSRF
	m.mu.Unlock()
	gh.set("/user", "!net")
	ageCheck(m, cookie.Value)
	if err := os.WriteFile(filepath.Join(dir, OwnerFileName), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	calls := gh.count("/user")
	logout := func(csrf string) *httptest.ResponseRecorder {
		r := sessionReq(cookie.Value)
		r.Method = http.MethodPost
		r.Header.Set("X-RunnerHub-CSRF", csrf)
		rec := httptest.NewRecorder()
		m.Logout(rec, r)
		return rec
	}
	for _, wrong := range []string{"", "wrong"} {
		if rec := logout(wrong); rec.Code != http.StatusUnauthorized || len(m.sessions) != 1 {
			t.Fatalf("CSRF %q: %d, %d sessions", wrong, rec.Code, len(m.sessions))
		}
	}
	rec := logout(csrf)
	if c := rec.Result().Cookies(); rec.Code != http.StatusNoContent || len(c) != 1 || c[0].Name != sessionCookieName || c[0].MaxAge >= 0 {
		t.Fatalf("logout = %d, cookies %v", rec.Code, c)
	}
	raw, _ := os.ReadFile(filepath.Join(dir, sessionsFileName))
	if len(m.sessions) != 0 || strings.Contains(string(raw), cookie.Value) || gh.count("/user") != calls {
		t.Fatal("session kept, or logout asked GitHub")
	}
}

// Whoever takes over a login must not see the previous account's repositories.
func TestDiscoveryCacheIsSeparatedByAccount(t *testing.T) {
	m, gh, _ := grantManager(t)
	gh.set("/user/installations", `{"installations":[{"id":1,"account":{"login":"private-org"}}]}`)
	before, after := session{Login: "octocat", UserID: 42, Token: "a"}, session{Login: "octocat", UserID: 43, Token: "b"}
	if got, err := m.cachedInstallations(t.Context(), before); err != nil || len(got) != 1 {
		t.Fatalf("installations = %v %v", got, err)
	}
	gh.set("/user/installations", `{"installations":[]}`)
	if got, err := m.cachedInstallations(t.Context(), after); err != nil || len(got) != 0 {
		t.Fatalf("other account got cached installations %v (%v)", got, err)
	}
	// A renamed account keeps its cache, and another browser can clear it.
	if got, _ := m.cachedInstallations(t.Context(), session{Login: "renamed", UserID: 42, Token: "a"}); len(got) != 1 {
		t.Fatalf("same account missed its cache: %v", got)
	}
	m.invalidateDiscovery(before)
	if got, _ := m.cachedInstallations(t.Context(), before); len(got) != 0 {
		t.Fatalf("stale after invalidation: %v", got)
	}
}

func TestDamagedGrantFileAdmitsOnlyTheOwner(t *testing.T) {
	good, _ := json.Marshal(grantsFile{Version: 1, Grants: []AccessGrant{userGrant("admin")}})
	replace := func(old, new string) string { return strings.Replace(string(good), old, new, 1) }
	for name, content := range map[string]string{
		"empty": "", "garbage": "nope", "truncated": string(good[:len(good)-4]), "trailing": string(good) + "{}",
		"version": replace(`"version":1`, `"version":2`), "unknown field": replace(`"kind"`, `"extra":1,"kind"`),
		"scaler role": replace(`"admin"`, `"scaler"`), "no user ID": replace(`42`, `0`),
		"unknown kind": replace(`"user"`, `"everyone"`), "no grant ID": replace(`"u-admin"`, `""`),
	} {
		t.Run(name, func(t *testing.T) {
			m, _, dir := grantManager(t, userGrant("admin"))
			cookie, _ := signIn(t, m)
			path := filepath.Join(dir, GrantsFileName)
			if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, ok := principalFor(m, cookie); ok {
				t.Fatal("existing granted session admitted")
			}
			if c, _ := signIn(t, m); c != nil {
				t.Fatal("new sign-in admitted")
			}
			if p, ok := m.Authenticate(ownerRequest(m, http.MethodGet, "")); !ok || !p.CanActAsOwner() {
				t.Fatal("owner locked out")
			}
			var refused *GrantError
			if _, err := m.AddGrant(ownerRequest(m, http.MethodPost, "c"), "user", "boss", "viewer"); err == nil {
				t.Fatal("damaged file overwritten")
			}
			if _, _, err := m.RemoveGrant(ownerRequest(m, http.MethodDelete, "c"), "u-admin"); !errors.As(err, &refused) || refused.Status != 500 {
				t.Fatalf("remove on damaged file: %v", err)
			}
			if raw, _ := os.ReadFile(path); string(raw) != content {
				t.Fatal("damaged file changed")
			}
		})
	}
	t.Run("symlink", func(t *testing.T) {
		m, _, dir := grantManager(t)
		target := filepath.Join(t.TempDir(), "grants")
		if err := os.WriteFile(target, good, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, filepath.Join(dir, GrantsFileName)); err != nil {
			t.Skip(err)
		}
		if c, _ := signIn(t, m); c != nil {
			t.Fatal("symlinked grants admitted")
		}
	})
}

func TestAddGrantResolvesImmutableIDs(t *testing.T) {
	m, gh, dir := grantManager(t)
	add := func(kind, name, role string) (AccessGrant, int) {
		t.Helper()
		g, err := m.AddGrant(ownerRequest(m, http.MethodPost, "c"), kind, name, role)
		var refused *GrantError
		if errors.As(err, &refused) {
			return g, refused.Status
		}
		if err != nil {
			t.Fatal(err)
		}
		return g, 0
	}
	gh.set("/users/Octocat", `{"id":42,"login":"octocat","type":"User"}`)
	gh.set("/users/acme", `{"id":70,"login":"acme","type":"Organization"}`)
	gh.set(orgPath, activeOrg)
	gh.set("/orgs/acme/teams/ops", `{"id":71,"slug":"ops"}`)
	if g, code := add("user", " @Octocat ", "viewer"); code != 0 || g.GitHubID != 42 || g.Name != "octocat" || g.CreatedBy != "boss" {
		t.Fatalf("user grant = %+v %d", g, code)
	}
	if g, code := add("org", "acme", "viewer"); code != 0 || g.GitHubID != 70 {
		t.Fatalf("org grant = %+v %d", g, code)
	}
	if g, code := add("team", "acme/ops", "operator"); code != 0 || g.GitHubID != 71 || g.OrgID != 70 {
		t.Fatalf("team grant = %+v %d", g, code)
	}
	info, err := os.Stat(filepath.Join(dir, GrantsFileName))
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("grant file mode: %v %v", info, err)
	}
	for _, bad := range [][3]string{
		{"user", "Octocat", "admin"}, {"user", "acme", "viewer"}, {"user", "nobody", "viewer"}, {"user", "../user", "viewer"},
		{"user", "octocat", "scaler"}, {"user", "octocat", "owner"}, {"user", "octocat", ""}, {"team", "acme", "viewer"},
		{"team", "acme/..", "viewer"}, {"team", "acme/ops/x", "viewer"}, {"team", "acme/none", "viewer"}, {"org", "other", "viewer"}, {"", "octocat", "viewer"},
	} {
		if _, code := add(bad[0], bad[1], bad[2]); code < 400 || code >= 500 {
			t.Errorf("%v accepted or failed oddly: %d", bad, code)
		}
	}
	gh.set(orgPath, "!403") // The App lacks Members: read.
	if _, code := add("team", "acme/dev", "viewer"); code != 400 {
		t.Fatalf("team without permission = %d", code)
	}
	if grants, err := m.readGrants(); err != nil || len(grants) != 3 {
		t.Fatalf("stored %d grants, err %v", len(grants), err)
	}
}

func TestGrantManagementIsOwnerOnly(t *testing.T) {
	m, _, dir := grantManager(t, userGrant("admin"))
	cookie, _ := signIn(t, m)
	m.mu.Lock()
	csrf := m.sessions[cookie.Value].CSRF
	m.mu.Unlock()
	request := func(sid, csrf string) *http.Request {
		r := sessionReq(sid)
		r.Header.Set("X-RunnerHub-CSRF", csrf)
		return r
	}
	refused := func(name string, r *http.Request) {
		t.Helper()
		if _, err := m.Grants(r); err == nil {
			t.Errorf("%s listed grants", name)
		}
		if _, err := m.AddGrant(r, "user", "friend", "admin"); err == nil {
			t.Errorf("%s added a grant", name)
		}
		if _, _, err := m.RemoveGrant(r, "u-admin"); err == nil {
			t.Errorf("%s removed a grant", name)
		}
	}
	refused("granted admin", request(cookie.Value, csrf))
	refused("signed-out browser", request("none", ""))
	rec := httptest.NewRecorder()
	m.Install(rec, sessionReq(cookie.Value))
	if rec.Code != http.StatusForbidden {
		t.Errorf("granted admin reached App installation: %d", rec.Code)
	}
	if st := m.Status(sessionReq(cookie.Value)); st.Owner || st.Role != "admin" || st.InstallURL != "" || st.User != "octocat" {
		t.Errorf("status = %+v", st)
	}

	// A left-over session for someone who is not the recorded owner.
	ownerRequest(m, http.MethodGet, "")
	if err := os.WriteFile(filepath.Join(dir, OwnerFileName), []byte("newboss\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	refused("former owner", request("owner", "c"))
}

func TestGrantedSessionsAreInvisibleToOlderVersions(t *testing.T) {
	m, gh, dir := grantManager(t, userGrant("viewer"))
	cookie, _ := signIn(t, m)
	ownerRequest(m, http.MethodGet, "")
	m.mu.Lock()
	err := m.persistSessionsLocked()
	m.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, sessionsFileName)
	raw, _ := os.ReadFile(path)
	// Older versions read only "sessions" and make every entry an admin.
	var file map[string]json.RawMessage
	if err := json.Unmarshal(raw, &file); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(file["sessions"]), cookie.Value) || !strings.Contains(string(file["sessions"]), `"owner"`) {
		t.Fatalf("sessions = %s", file["sessions"])
	}
	// A granted entry that lost its grant must not come back as the owner.
	for _, field := range []string{`"grantId":"u-viewer"`, `"userId":42`} {
		if err := os.WriteFile(path, []byte(strings.Replace(string(raw), field, `"x":0`, 1)), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, ok := principalFor(restartManager(t, dir, gh), cookie); ok {
			t.Fatalf("session without %s admitted", field)
		}
	}
}

func TestExpiredSessionTokensLeaveTheDisk(t *testing.T) {
	m, _, dir := grantManager(t, userGrant("viewer"))
	old, _ := signIn(t, m)
	m.mu.Lock()
	s := m.sessions[old.Value]
	s.ExpiresAt = time.Now().Add(-time.Second)
	m.sessions[old.Value] = s
	m.mu.Unlock()
	current, _ := signIn(t, m) // Saves the file.
	raw, _ := os.ReadFile(filepath.Join(dir, sessionsFileName))
	if strings.Contains(string(raw), old.Value) || !strings.Contains(string(raw), current.Value) {
		t.Fatal("expired session stored, or current one missing")
	}
}

func TestSingleOwnerInstallIsUnchangedWithoutGrants(t *testing.T) {
	m, gh, dir := grantManager(t)
	if cookie, rec := signIn(t, m); cookie != nil || rec.Code != 403 {
		t.Fatalf("stranger: %d", rec.Code)
	}
	gh.set("/user", `{"login":"Boss"}`) // No ID needed, and case-insensitive, as before.
	cookie, _ := signIn(t, m)
	if cookie == nil {
		t.Fatal("owner refused")
	}
	calls := gh.count("/user")
	for range 3 {
		if p, ok := principalFor(m, cookie); !ok || p != (auth.Principal{Name: "github:Boss", Role: auth.RoleAdmin}) {
			t.Fatalf("owner principal = %+v ok=%v", p, ok)
		}
	}
	if gh.count("/user") != calls {
		t.Fatal("owner session makes membership calls")
	}
	if _, err := os.Stat(filepath.Join(dir, GrantsFileName)); !os.IsNotExist(err) {
		t.Fatal("grant file created without a grant")
	}
	raw, _ := os.ReadFile(filepath.Join(dir, sessionsFileName))
	for _, added := range []string{"grantedSessions", "grantId", "userId"} {
		if strings.Contains(string(raw), added) {
			t.Errorf("owner session file gained %s", added)
		}
	}
}

func TestRateLimitDoesNotEndTheSession(t *testing.T) {
	for _, path := range []string{"/user", memberPath} {
		for _, limit := range []string{"!429", "!rate", "!secondary"} {
			m, gh, _ := grantManager(t, teamGrant("viewer"))
			gh.set(memberPath, activeTeam)
			cookie, _ := signIn(t, m)
			answer := gh.paths[path]
			gh.set(path, limit)
			ageCheck(m, cookie.Value)
			if _, ok := principalFor(m, cookie); ok {
				t.Fatalf("%s %s: unverified membership admitted", path, limit)
			}
			gh.set(path, answer)
			ageCheck(m, cookie.Value)
			if _, ok := principalFor(m, cookie); !ok {
				t.Fatalf("%s %s: a rate limit ended the session", path, limit)
			}
		}
	}
	// A refusal that only mentions no permission still ends it.
	m, gh, _ := grantManager(t, teamGrant("viewer"))
	gh.set(memberPath, activeTeam)
	cookie, _ := signIn(t, m)
	gh.set(memberPath, "!403")
	ageCheck(m, cookie.Value)
	principalFor(m, cookie)
	if _, kept := m.sessions[cookie.Value]; kept {
		t.Fatal("a refused membership check kept the session")
	}
}

func TestAddGrantReportsARateLimitAsRetryable(t *testing.T) {
	m, gh, _ := grantManager(t)
	gh.set("/users/octocat", "!rate")
	_, err := m.AddGrant(ownerRequest(m, http.MethodPost, "c"), "user", "octocat", "viewer")
	var refused *GrantError
	if !errors.As(err, &refused) || refused.Status != http.StatusBadGateway {
		t.Fatalf("err = %v, want a retryable 502", err)
	}
}

// lastCheck returns how long ago the session's membership answer was recorded.
func lastCheck(m *Manager, sid string) time.Duration {
	m.mu.Lock()
	defer m.mu.Unlock()
	return time.Since(m.sessions[sid].accessCheckedAt)
}

func TestUnverifiedHigherGrantIsAskedAgainSoon(t *testing.T) {
	for _, outage := range []string{"!503", "!net", "!rate"} {
		soon := accessRecheckInterval - tokenRefreshBackoff
		if outage == "!rate" {
			soon = accessRecheckInterval - rateLimitPause
		}
		m, gh, _ := grantManager(t, userGrant("viewer"), teamGrant("admin"))
		gh.set(memberPath, outage)
		cookie, _ := signIn(t, m)
		if p, ok := principalFor(m, cookie); !ok || p.Role != auth.RoleViewer {
			t.Fatalf("%s: sign-in = %+v %v, want viewer", outage, p, ok)
		}
		if age := lastCheck(m, cookie.Value); age < soon {
			t.Fatalf("%s: sign-in answer is good for %v more", outage, accessRecheckInterval-age)
		}
		// Not yet due: the lower role holds without asking GitHub again.
		before := gh.count(memberPath)
		principalFor(m, cookie)
		if gh.count(memberPath) != before {
			t.Fatalf("%s: asked again before the pause ended", outage)
		}
		ageCheck(m, cookie.Value)
		if p, ok := principalFor(m, cookie); !ok || p.Role != auth.RoleViewer {
			t.Fatalf("%s: re-check = %+v %v, want viewer", outage, p, ok)
		}
		if age := lastCheck(m, cookie.Value); age < soon {
			t.Fatalf("%s: re-check answer is good for %v more", outage, accessRecheckInterval-age)
		}
		gh.set(memberPath, activeTeam)
		ageCheck(m, cookie.Value)
		if p, ok := principalFor(m, cookie); !ok || p.Role != auth.RoleAdmin {
			t.Fatalf("%s: recovered = %+v %v, want admin", outage, p, ok)
		}
		if age := lastCheck(m, cookie.Value); age > time.Minute {
			t.Fatalf("%s: a confirmed answer was aged by %v", outage, age)
		}
	}
	// A higher grant that GitHub refuses is settled: no early re-check.
	m, gh, _ := grantManager(t, userGrant("viewer"), teamGrant("admin"))
	gh.set(memberPath, "!403")
	cookie, _ := signIn(t, m)
	if age := lastCheck(m, cookie.Value); age > time.Minute {
		t.Fatalf("a refused higher grant aged the answer by %v", age)
	}
}

func TestRemovedGrantDeletesTheSessionDuringAnOutage(t *testing.T) {
	m, gh, dir := grantManager(t, userGrant("admin"), orgGrant("viewer"))
	cookie, _ := signIn(t, m)
	ended := make(chan AccessEvent, 1)
	m.SetAccessAuditor(func(e AccessEvent) { ended <- e })
	gh.set("/user", "!503")
	gh.set(orgPath, "!503")
	if _, _, err := m.RemoveGrant(ownerRequest(m, http.MethodDelete, "c"), "u-admin"); err != nil {
		t.Fatal(err)
	}
	select {
	case e := <-ended:
		if e.Action != "access_session_ended" || e.GrantID != "u-admin" {
			t.Fatalf("event = %+v", e)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("session of a removed grant was kept through the outage")
	}
	if raw, _ := os.ReadFile(filepath.Join(dir, sessionsFileName)); strings.Contains(string(raw), cookie.Value) {
		t.Fatal("token kept on disk")
	}
}

func TestOlderBrowserClearsNewerBrowsersDiscoveryCache(t *testing.T) {
	m, gh, _ := grantManager(t)
	gh.set("/user/installations", `{"installations":[{"id":1,"account":{"login":"acme"}}]}`)
	older, newer := session{Login: "Boss", Token: "a"}, session{Login: "boss", UserID: 7, Token: "b"}
	m.mu.Lock()
	m.sessions["older"], m.sessions["newer"] = older, newer
	m.mu.Unlock()
	if got, err := m.cachedInstallations(t.Context(), newer); err != nil || len(got) != 1 {
		t.Fatalf("installations = %v %v", got, err)
	}
	gh.set("/user/installations", `{"installations":[]}`)
	m.invalidateDiscovery(older)
	if got, _ := m.cachedInstallations(t.Context(), newer); len(got) != 0 {
		t.Fatalf("newer browser kept a stale cache: %v", got)
	}
}

func TestUncertainAnswerOutlivesASlowCheck(t *testing.T) {
	uncertain := errors.New("a higher grant timed out")
	// The check itself took as long as the pause before the next one.
	for _, took := range []time.Duration{0, tokenRefreshBackoff, tokenRefreshTimeout + time.Minute} {
		started := time.Now().Add(-took)
		left := accessRecheckInterval - time.Since(checkedAt(started, uncertain))
		if left < tokenRefreshBackoff-time.Second || left > tokenRefreshBackoff {
			t.Fatalf("after a check of %v the answer is good for %v, want %v", took, left, tokenRefreshBackoff)
		}
		if got := checkedAt(started, nil); !got.Equal(started) {
			t.Fatalf("a confirmed answer is dated %v, want the start of its check %v", got, started)
		}
	}
}

func TestAbandonedRequestStopsWaitingForAccess(t *testing.T) {
	m, gh, _ := grantManager(t, userGrant("viewer"))
	cookie, _ := signIn(t, m)
	ageCheck(m, cookie.Value)
	before := gh.count("/user")
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, ok := m.checkAccess(ctx, cookie.Value); ok || gh.count("/user") != before {
		t.Fatalf("a cancelled request was admitted or asked GitHub: ok=%v", ok)
	}
	if _, ok := principalFor(m, cookie); !ok {
		t.Fatal("the session did not survive an abandoned request")
	}
}

func TestRateLimitPauseFollowsRetryAfter(t *testing.T) {
	for retryAfter, want := range map[string]time.Duration{
		"":      rateLimitPause,
		"5":     tokenRefreshBackoff,
		"120":   2 * time.Minute,
		"86400": accessRecheckInterval,
		"-1":    rateLimitPause,
		"soon":  rateLimitPause,
	} {
		if got := retryPause(&githubAPIError{StatusCode: 429, RetryAfter: retryAfter}); got != want {
			t.Errorf("Retry-After %q: pause = %v, want %v", retryAfter, got, want)
		}
	}
	// Without Retry-After, an exhausted limit names the time it resets.
	for reset, want := range map[string]time.Duration{
		strconv.FormatInt(time.Now().Add(5*time.Minute).Unix(), 10): 5 * time.Minute,
		strconv.FormatInt(time.Now().Add(time.Hour).Unix(), 10):     accessRecheckInterval,
		strconv.FormatInt(time.Now().Add(-time.Hour).Unix(), 10):    tokenRefreshBackoff,
		"9223372036854775807":  accessRecheckInterval,
		"-9223372036854775808": tokenRefreshBackoff,
		"":                     rateLimitPause,
	} {
		if got := retryPause(&githubAPIError{StatusCode: 403, RateRemaining: "0", RateReset: reset}); got < want-2*time.Second || got > want+2*time.Second {
			t.Errorf("reset %q: pause = %v, want about %v", reset, got, want)
		}
	}
	if got := retryPause(&githubAPIError{StatusCode: 503}); got != tokenRefreshBackoff {
		t.Errorf("GitHub failure: pause = %v", got)
	}
	if got := retryPause(errors.New("connection refused")); got != tokenRefreshBackoff {
		t.Errorf("network error: pause = %v", got)
	}
}

func TestRateLimitedCheckWaitsAsLongAsGitHubAsks(t *testing.T) {
	m, gh, _ := grantManager(t, teamGrant("viewer"))
	gh.set(memberPath, activeTeam)
	cookie, _ := signIn(t, m)
	gh.set(memberPath, "!secondary") // Retry-After: 60
	ageCheck(m, cookie.Value)
	principalFor(m, cookie)
	m.mu.Lock()
	wait := time.Until(m.sessions[cookie.Value].accessRetryAt)
	m.mu.Unlock()
	if wait < 50*time.Second || wait > time.Minute {
		t.Fatalf("next check in %v, want the 60 seconds GitHub asked for", wait)
	}
}
