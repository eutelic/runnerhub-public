package githubauth

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/ownerclaim"
)

func setupFrom(m *Manager, query string, cookies ...*http.Cookie) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, testOrigin+"/auth/github/setup"+query, nil)
	for _, c := range cookies {
		req.AddCookie(c)
	}
	rec := httptest.NewRecorder()
	m.Setup(rec, req)
	return rec
}

// signInFromSetup asserts rec sends the browser to GitHub's sign-in with only
// server-chosen parameters, and returns the transaction.
func signInFromSetup(t *testing.T, rec *httptest.ResponseRecorder) (string, *http.Cookie) {
	t.Helper()
	loc, err := url.Parse(rec.Header().Get("Location"))
	if err != nil || rec.Code != http.StatusFound || loc.Scheme+"://"+loc.Host+loc.Path != "https://github.com/login/oauth/authorize" {
		t.Fatalf("setup did not begin sign-in: %d %q", rec.Code, rec.Header().Get("Location"))
	}
	q := loc.Query()
	if len(q) != 4 || q.Get("client_id") != "Iv1.test" || q.Get("redirect_uri") != testOrigin+"/auth/github/callback" || q.Get("prompt") != "select_account" || q.Get("state") == "" {
		t.Fatalf("unexpected authorize parameters: %v", q)
	}
	binding := cookieNamed(rec, oauthBindingCookie)
	if binding == nil || !binding.HttpOnly || !binding.Secure || binding.SameSite != http.SameSiteLaxMode {
		t.Fatalf("browser binding missing or weak: %+v", binding)
	}
	if cookieNamed(rec, sessionCookieName) != nil {
		t.Fatal("setup return issued a session")
	}
	return q.Get("state"), binding
}

func TestSetupReturnSignsInThenConfirmsOwnerAndShowsRepositories(t *testing.T) {
	appDir := t.TempDir()
	m, dir := newOwnershipManager(t, Config{BindingDir: appDir, RequireBinding: true})
	token, claim, err := ownerclaim.New(time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if err := ownerclaim.WriteBinding(appDir, ownerclaim.Binding{Claim: true}); err != nil {
		t.Fatal(err)
	}
	if err := ownerclaim.Write(filepath.Join(dir, ownerclaim.FileName), claim); err != nil {
		t.Fatal(err)
	}
	cc := &http.Cookie{Name: ownerclaim.CookieName, Value: token}

	// Another browser returning from GitHub cannot claim ownership.
	state, binding := signInFromSetup(t, setupFrom(m, "?installation_id=1"))
	if rec := callbackFrom(m, state, binding); rec.Code != http.StatusForbidden {
		t.Fatalf("sign-in without the claim = %d", rec.Code)
	}

	start := setupFrom(m, "?installation_id=1&setup_action=install", cc)
	state, binding = signInFromSetup(t, start)
	for _, c := range start.Result().Cookies() {
		if c.Name == ownerclaim.CookieName {
			t.Fatal("setup return touched the claim cookie")
		}
	}
	if ownerRecorded(t, dir) || len(m.sessions) != 0 {
		t.Fatal("setup return granted something before sign-in")
	}
	ask := callbackFrom(m, state, binding, cc)
	match := regexp.MustCompile(`name="csrf" value="([^"]+)"`).FindStringSubmatch(ask.Body.String())
	conf := cookieNamed(ask, confirmCookie)
	if ask.Code != http.StatusOK || len(match) != 2 || conf == nil || ownerRecorded(t, dir) || len(m.sessions) != 0 {
		t.Fatalf("ownership confirmation skipped: %d", ask.Code)
	}
	if rec := confirmFrom(m, "forged", testOrigin, conf, cc); rec.Code != http.StatusForbidden || ownerRecorded(t, dir) {
		t.Fatalf("forged confirmation = %d", rec.Code)
	}
	done := confirmFrom(m, match[1], testOrigin, conf, cc)
	if done.Code != http.StatusFound || done.Header().Get("Location") != "/#repositories-section" || cookieNamed(done, sessionCookieName) == nil || !ownerRecorded(t, dir) {
		t.Fatalf("confirmation = %d %q", done.Code, done.Header().Get("Location"))
	}
	if rec := callbackFrom(m, state, binding, cc); rec.Code != http.StatusBadRequest {
		t.Fatalf("state reused: %d", rec.Code)
	}
}

func TestSetupReturnIgnoresQueryAndDoesNotLoop(t *testing.T) {
	m, dir := newOwnershipManager(t, Config{})
	if err := ownerclaim.CreateOwner(filepath.Join(dir, OwnerFileName), "operator"); err != nil {
		t.Fatal(err)
	}
	hostile := "?installation_id=-1%0d%0aX&setup_action=evil&state=chosen&code=stolen&redirect_uri=https://evil.example&next=//evil.example&mcp_request=" + strings.Repeat("A", 32)
	for _, query := range []string{"", "?installation_id=nope", hostile} {
		first, _ := signInFromSetup(t, setupFrom(m, query, &http.Cookie{Name: sessionCookieName, Value: "stale"}))
		if first == "chosen" {
			t.Fatal("state taken from the query")
		}
		if rec := callbackFrom(m, first); rec.Code != http.StatusBadRequest {
			t.Fatalf("callback without binding = %d", rec.Code)
		}
		state, binding := signInFromSetup(t, setupFrom(m, query))
		// The end of sign-in is the dashboard, never the Setup URL or
		// another sign-in, even if the browser then drops the session.
		if rec := callbackFrom(m, state, binding); rec.Code != http.StatusFound || rec.Header().Get("Location") != "/#repositories-section" {
			t.Fatalf("callback = %d %q", rec.Code, rec.Header().Get("Location"))
		}
		// A failed or cancelled sign-in stops with an error.
		if rec := callbackFrom(m, "unknown", binding); rec.Code != http.StatusBadRequest || rec.Header().Get("Location") != "" {
			t.Fatalf("failed callback = %d %q", rec.Code, rec.Header().Get("Location"))
		}
	}
	// An ordinary sign-in cannot ask for the setup destination, and keeps its own.
	state, binding := beginLogin(t, m)
	if rec := callbackFrom(m, state, binding); rec.Header().Get("Location") != "/" {
		t.Fatalf("ordinary sign-in went to %q", rec.Header().Get("Location"))
	}
}

func TestSetupReturnRefreshesDiscoveryAfterSignIn(t *testing.T) {
	m, dir := newOwnershipManager(t, Config{})
	if err := ownerclaim.CreateOwner(filepath.Join(dir, OwnerFileName), "operator"); err != nil {
		t.Fatal(err)
	}
	state, binding := signInFromSetup(t, setupFrom(m, "?installation_id=7"))
	expires := time.Now().Add(time.Minute)
	m.installationsCache["login:operator"] = installationCacheEntry{ExpiresAt: expires}
	m.repositoriesCache["login:operator"] = repositoryCacheEntry{ExpiresAt: expires}
	if rec := callbackFrom(m, state, binding); rec.Code != http.StatusFound {
		t.Fatalf("callback = %d", rec.Code)
	}
	if len(m.installationsCache) != 0 || len(m.repositoriesCache) != 0 {
		t.Fatal("stale discovery survived the setup sign-in")
	}
}

func TestSetupReturnWithSession(t *testing.T) {
	var status atomic.Int32
	status.Store(http.StatusOK)
	m := newTestManager(t, t.TempDir(), &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return resp(r, int(status.Load()), `{"installations":[{"id":7,"account":{"login":"octo"}}]}`), nil
	})})
	recordOwner(t, m, "operator")
	m.sessions["sid"] = session{Login: "operator", Token: "t", CSRF: "c", ExpiresAt: time.Now().Add(time.Hour)}
	cookie := &http.Cookie{Name: sessionCookieName, Value: "sid"}
	for query, want := range map[string]int{
		"?installation_id=7&next=https://evil.example": http.StatusFound,
		"?installation_id=8":                           http.StatusForbidden,
		"?installation_id=0":                           http.StatusBadRequest,
		"?installation_id=7x":                          http.StatusBadRequest,
		"":                                             http.StatusBadRequest,
	} {
		rec := setupFrom(m, query, cookie)
		if rec.Code != want {
			t.Fatalf("%q = %d, want %d", query, rec.Code, want)
		}
		if want == http.StatusFound && rec.Header().Get("Location") != "/#repositories-section" {
			t.Fatalf("%q went to %q", query, rec.Header().Get("Location"))
		}
	}
	// Any other GitHub failure stays an error; only a rejected token, which
	// is no longer a valid session, starts a sign-in.
	status.Store(http.StatusInternalServerError)
	if rec := setupFrom(m, "?installation_id=7", cookie); rec.Code != http.StatusBadGateway {
		t.Fatalf("GitHub failure = %d", rec.Code)
	}
	status.Store(http.StatusUnauthorized)
	rec := setupFrom(m, "?installation_id=7", cookie)
	if rec.Code != http.StatusFound || !strings.HasPrefix(rec.Header().Get("Location"), "https://github.com/login/oauth/authorize?") {
		t.Fatalf("rejected token = %d %q", rec.Code, rec.Header().Get("Location"))
	}
}

func TestInstallWithoutInstallationsStillOpensGitHub(t *testing.T) {
	m, _ := newOwnershipManager(t, Config{})
	recordOwner(t, m, "operator")
	m.sessions["sid"] = session{Login: "operator", Token: "t", CSRF: "c", ExpiresAt: time.Now().Add(time.Hour)}
	req := httptest.NewRequest(http.MethodGet, testOrigin+"/auth/github/install", nil)
	rec := httptest.NewRecorder()
	m.Install(rec, req)
	if rec.Header().Get("Location") != "/auth/github/login" {
		t.Fatalf("signed-out install went to %q", rec.Header().Get("Location"))
	}
	req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: "sid"})
	rec = httptest.NewRecorder()
	m.Install(rec, req)
	if rec.Header().Get("Location") != "https://github.com/apps/runnerhub-test/installations/new" {
		t.Fatalf("install went to %q", rec.Header().Get("Location"))
	}
}
