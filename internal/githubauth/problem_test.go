package githubauth

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

// startSignIn starts a sign-in and returns its state and binding cookie.
func startSignIn(t *testing.T, begin func(http.ResponseWriter, *http.Request)) (string, []*http.Cookie) {
	t.Helper()
	rec := httptest.NewRecorder()
	begin(rec, httptest.NewRequest(http.MethodGet, testOrigin+"/", nil))
	to, err := url.Parse(rec.Header().Get("Location"))
	if err != nil || to.Query().Get("state") == "" {
		t.Fatalf("no sign-in began: %d %v", rec.Code, err)
	}
	return to.Query().Get("state"), rec.Result().Cookies()
}

func TestCancelledSignInSaysSoAndOffersAnother(t *testing.T) {
	m, gh, _ := grantManager(t)
	for name, tc := range map[string]struct {
		begin func(http.ResponseWriter, *http.Request)
		again string
	}{
		"from the dashboard": {m.BeginLogin, `href="/auth/github/login"`},
		"from the App setup": {func(w http.ResponseWriter, r *http.Request) { m.Setup(w, r) }, `href="/auth/github/setup"`},
	} {
		t.Run(name, func(t *testing.T) {
			state, cookies := startSignIn(t, tc.begin)
			query := url.Values{"state": {state}, "error": {"access_denied"}, "error_description": {"<script>x</script>"}}
			answer := func(cookies []*http.Cookie) *httptest.ResponseRecorder {
				r := httptest.NewRequest(http.MethodGet, testOrigin+"/auth/github/callback?"+query.Encode(), nil)
				for _, c := range cookies {
					r.AddCookie(c)
				}
				rec := httptest.NewRecorder()
				m.Callback(rec, r)
				return rec
			}
			rec := answer(cookies)
			body := rec.Body.String()
			if !strings.Contains(body, "color-scheme:dark") || !strings.Contains(body, "background:#0b0f14") {
				t.Fatal("sign-in problem page lost the dashboard dark theme")
			}
			if rec.Code != http.StatusBadRequest || !strings.HasPrefix(rec.Header().Get("Content-Type"), "text/html") ||
				!strings.Contains(body, "You cancelled the sign-in on GitHub") || !strings.Contains(body, tc.again) || strings.Contains(body, "<script>") {
				t.Fatalf("%d %s", rec.Code, body)
			}
			for _, c := range rec.Result().Cookies() {
				if c.Name == sessionCookieName && c.Value != "" {
					t.Fatal("a session was created")
				}
			}
			if rec := answer(cookies); !strings.Contains(rec.Body.String(), "Sign-in expired") {
				t.Fatalf("state was reusable: %s", rec.Body)
			}
		})
	}
	state, _ := startSignIn(t, m.BeginLogin)
	r := httptest.NewRequest(http.MethodGet, testOrigin+"/auth/github/callback?error=access_denied&state="+state, nil)
	rec := httptest.NewRecorder()
	m.Callback(rec, r)
	if !strings.Contains(rec.Body.String(), "began in another browser") || gh.count("/login/oauth/access_token") != 0 {
		t.Fatalf("answered another browser: %s", rec.Body)
	}
}

func TestSetupReportsOnlyAnAccessibleInstallation(t *testing.T) {
	m, gh, _ := grantManager(t)
	gh.set("/user/installations", `{"installations":[{"id":7,"account":{"login":"acme"}}]}`)
	for query, want := range map[string]struct {
		code int
		back bool
		text string
	}{
		"installation_id=7&setup_action=install": {http.StatusFound, true, ""},
		"installation_id=8&setup_action=install": {http.StatusForbidden, false, "cannot access this installation"},
		"installation_id=x":                      {http.StatusBadRequest, false, "did not say which installation"},
		"setup_action=request":                   {http.StatusOK, false, "approve the RunnerHub App"},
	} {
		r := ownerRequest(m, http.MethodGet, "")
		r.URL.RawQuery = query
		rec := httptest.NewRecorder()
		if back := m.Setup(rec, r); back != want.back || rec.Code != want.code || !strings.Contains(rec.Body.String(), want.text) {
			t.Errorf("%s: back=%v %d %s", query, back, rec.Code, rec.Body)
		}
	}
	// "Sign in again" must not end here while an older session remains.
	r := ownerRequest(m, http.MethodGet, "")
	rec := httptest.NewRecorder()
	if m.Setup(rec, r) || rec.Code != http.StatusFound || !strings.Contains(rec.Header().Get("Location"), "/login/oauth/authorize") {
		t.Errorf("no new sign-in: %d %s", rec.Code, rec.Body)
	}
	// Without a session it only begins a sign-in.
	rec = httptest.NewRecorder()
	if m.Setup(rec, httptest.NewRequest(http.MethodGet, testOrigin+"/auth/github/setup?installation_id=7", nil)) || rec.Code != http.StatusFound {
		t.Errorf("anonymous return: %d", rec.Code)
	}
}
