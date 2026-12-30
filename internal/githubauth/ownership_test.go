package githubauth

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/ownerclaim"
)

const testOrigin = "https://runnerhub.test"

func newOwnershipManager(t *testing.T, cfg Config) (*Manager, string) {
	t.Helper()
	if cfg.StateDir == "" {
		cfg.StateDir = t.TempDir()
	}
	cfg.ClientID, cfg.ClientSecret, cfg.AppSlug, cfg.PublicURL = "Iv1.test", "secret", "runnerhub-test", testOrigin
	cfg.HTTPClient = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		payload := `{"login":"operator"}`
		if r.URL.Path == "/login/oauth/access_token" {
			payload = `{"access_token":"fixture-oauth"}`
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(payload)), Header: make(http.Header)}, nil
	})}
	m, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return m, cfg.StateDir
}

func cookieNamed(rec *httptest.ResponseRecorder, name string) *http.Cookie {
	for _, c := range rec.Result().Cookies() {
		if c.Name == name && c.MaxAge >= 0 {
			return c
		}
	}
	return nil
}

// beginLogin starts an OAuth transaction in one browser.
func beginLogin(t *testing.T, m *Manager) (state string, binding *http.Cookie) {
	t.Helper()
	rec := httptest.NewRecorder()
	m.BeginLogin(rec, httptest.NewRequest(http.MethodGet, testOrigin+"/auth/github/login", nil))
	loc, err := url.Parse(rec.Header().Get("Location"))
	if err != nil || loc.Query().Get("state") == "" {
		t.Fatalf("no OAuth state: %v", err)
	}
	binding = cookieNamed(rec, oauthBindingCookie)
	if binding == nil || !binding.HttpOnly || !binding.Secure || binding.Path != ownerclaim.CookiePath {
		t.Fatalf("browser-binding cookie missing or weak: %+v", binding)
	}
	return loc.Query().Get("state"), binding
}

func callbackFrom(m *Manager, state string, cookies ...*http.Cookie) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, testOrigin+"/auth/github/callback?code=fixture&state="+url.QueryEscape(state), nil)
	for _, c := range cookies {
		req.AddCookie(c)
	}
	rec := httptest.NewRecorder()
	m.Callback(rec, req)
	return rec
}

func confirmFrom(m *Manager, csrf, origin string, cookies ...*http.Cookie) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, testOrigin+ConfirmPath, strings.NewReader(url.Values{"csrf": {csrf}}.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if origin != "" {
		req.Header.Set("Origin", origin)
	}
	for _, c := range cookies {
		req.AddCookie(c)
	}
	rec := httptest.NewRecorder()
	m.ConfirmOwner(rec, req)
	return rec
}

func ownerRecorded(t *testing.T, dir string) bool {
	t.Helper()
	_, err := os.Stat(filepath.Join(dir, OwnerFileName))
	return err == nil
}

func TestOAuthCallbackFromAnotherBrowserIsRejected(t *testing.T) {
	m, dir := newOwnershipManager(t, Config{Owner: "operator"})
	state, _ := beginLogin(t, m)
	var binding *http.Cookie

	// The attacker's authorization link replayed in the victim's browser: no
	// binding cookie, or one from a different transaction.
	if rec := callbackFrom(m, state); rec.Code != http.StatusBadRequest {
		t.Fatalf("callback without the binding cookie = %d", rec.Code)
	}
	state, binding = beginLogin(t, m)
	other := *binding
	other.Value = "attacker-chosen"
	if rec := callbackFrom(m, state, &other); rec.Code != http.StatusBadRequest {
		t.Fatalf("callback with a foreign binding cookie = %d", rec.Code)
	}
	if ownerRecorded(t, dir) || len(m.sessions) != 0 {
		t.Fatal("rejected cross-browser callback recorded an owner or session")
	}
	// The state is single use even after a rejected attempt.
	if rec := callbackFrom(m, state, binding); rec.Code != http.StatusBadRequest {
		t.Fatalf("state survived a rejected callback: %d", rec.Code)
	}
	// The initiating browser succeeds.
	state, binding = beginLogin(t, m)
	if rec := callbackFrom(m, state, binding); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "@operator") {
		t.Fatalf("initiating browser did not reach confirmation: %d", rec.Code)
	}
}

func TestFirstOwnerMustConfirmAuthenticatedLogin(t *testing.T) {
	m, dir := newOwnershipManager(t, Config{Owner: "operator"})
	state, binding := beginLogin(t, m)
	ask := callbackFrom(m, state, binding)
	conf := cookieNamed(ask, confirmCookie)
	match := regexp.MustCompile(`name="csrf" value="([^"]+)"`).FindStringSubmatch(ask.Body.String())
	if ask.Code != http.StatusOK || conf == nil || !conf.HttpOnly || len(match) != 2 {
		t.Fatalf("no confirmation step: %d %q", ask.Code, ask.Body.String())
	}
	if got := ask.Header().Get("Referrer-Policy"); got != "strict-origin" {
		t.Fatalf("confirmation Referrer-Policy = %q", got)
	}
	if ownerRecorded(t, dir) || cookieNamed(ask, sessionCookieName) != nil || len(m.sessions) != 0 {
		t.Fatal("ownership or a session was granted before confirmation")
	}
	for name, rec := range map[string]*httptest.ResponseRecorder{
		"wrong csrf":      confirmFrom(m, "forged", testOrigin, conf),
		"missing csrf":    confirmFrom(m, "", testOrigin, conf),
		"no cookie":       confirmFrom(m, match[1], testOrigin),
		"opaque origin":   confirmFrom(m, match[1], "null", conf),
		"cross-site post": confirmFrom(m, match[1], "https://evil.example", conf),
	} {
		if rec.Code != http.StatusForbidden {
			t.Fatalf("%s returned %d", name, rec.Code)
		}
	}
	if ownerRecorded(t, dir) {
		t.Fatal("rejected confirmation recorded an owner")
	}
	ok := confirmFrom(m, match[1], testOrigin, conf)
	if ok.Code != http.StatusFound || cookieNamed(ok, sessionCookieName) == nil || !ownerRecorded(t, dir) {
		t.Fatalf("valid confirmation failed: %d", ok.Code)
	}
	if again := confirmFrom(m, match[1], testOrigin, conf); again.Code != http.StatusForbidden {
		t.Fatalf("confirmation replayed: %d", again.Code)
	}
}

func TestExistingOwnerSignsInWithoutConfirmation(t *testing.T) {
	m, dir := newOwnershipManager(t, Config{})
	if err := os.WriteFile(filepath.Join(dir, OwnerFileName), []byte("Operator\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	state, binding := beginLogin(t, m)
	if rec := callbackFrom(m, state, binding); rec.Code != http.StatusFound || cookieNamed(rec, sessionCookieName) == nil {
		t.Fatalf("existing owner sign-in = %d", rec.Code)
	}
}

func TestMissingClaimFailsClosedForDashboardApps(t *testing.T) {
	appDir := t.TempDir()
	m, dir := newOwnershipManager(t, Config{BindingDir: appDir, RequireBinding: true})
	// Binding lost entirely (e.g. restored App credentials without it).
	if err := m.claimOwner("anyone", 0, ""); err != ownerclaim.ErrClaimMissing {
		t.Fatalf("missing binding: %v", err)
	}
	// Org App: binding says a claim is required but the claim is gone.
	if err := ownerclaim.WriteBinding(appDir, ownerclaim.Binding{Claim: true}); err != nil {
		t.Fatal(err)
	}
	if err := m.claimOwner("anyone", 0, ""); err != ownerclaim.ErrClaimMissing {
		t.Fatalf("missing claim: %v", err)
	}
	if err := m.claimOwner("anyone", 0, "token"); err != ownerclaim.ErrClaimMissing {
		t.Fatalf("missing claim with token: %v", err)
	}
	// An expired claim stays closed too.
	token, rec, _ := ownerclaim.New(time.Now().Add(-2 * ownerclaim.Window))
	if err := ownerclaim.Write(filepath.Join(dir, ownerclaim.FileName), rec); err != nil {
		t.Fatal(err)
	}
	if err := m.claimOwner("anyone", 0, token); err != ownerclaim.ErrPending {
		t.Fatalf("expired claim: %v", err)
	}
	// A malformed binding fails closed rather than opening ownership.
	if err := os.WriteFile(filepath.Join(appDir, ownerclaim.BindingFileName), []byte("???"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := m.claimOwner("anyone", 0, token); err == nil {
		t.Fatal("malformed binding granted ownership")
	}
	m.SetAdminAuthorizer(func(key string) bool { return key == "admin-key" })
	if res := claimPost(m, "admin-key", testOrigin); res.Code != http.StatusInternalServerError || cookieNamed(res, ownerclaim.CookieName) != nil {
		t.Fatalf("recovery with malformed binding = %d", res.Code)
	}
	if ownerRecorded(t, dir) {
		t.Fatal("owner recorded despite failing closed")
	}
}

func TestPersonalBindingRestoresOnlyTheBoundAccount(t *testing.T) {
	appDir := t.TempDir()
	m, _ := newOwnershipManager(t, Config{BindingDir: appDir, RequireBinding: true})
	if err := ownerclaim.WriteBinding(appDir, ownerclaim.Binding{Owner: "Octouser"}); err != nil {
		t.Fatal(err)
	}
	if err := m.claimOwner("stranger", 0, ""); err != ownerclaim.ErrOwnerMismatch {
		t.Fatalf("stranger: %v", err)
	}
	if err := m.claimOwner("octouser", 0, ""); err != nil {
		t.Fatalf("bound account refused: %v", err)
	}
}

func TestConfiguredOwnerIsTheOnlyAccountThatCanBecomeOwner(t *testing.T) {
	signIn := func(m *Manager) *httptest.ResponseRecorder {
		state, binding := beginLogin(t, m)
		return callbackFrom(m, state, binding)
	}
	// The fixture signs in as "operator".
	m, dir := newOwnershipManager(t, Config{Owner: "someone-else"})
	refused := signIn(m)
	confirmed := confirmFrom(m, "fixture", testOrigin, pendingConfirmation(t, m, "operator"))
	for step, rec := range map[string]*httptest.ResponseRecorder{"sign-in": refused, "confirmation": confirmed} {
		if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "You signed in as @operator, but this RunnerHub is reserved for another GitHub account.") || !strings.Contains(rec.Body.String(), "correct RUNNERHUB_GITHUB_OWNER") {
			t.Errorf("%s = %d %s", step, rec.Code, rec.Body)
		}
	}
	// Not even with a claim that an admin key issued.
	m.SetAdminAuthorizer(func(key string) bool { return key == "admin-key" })
	claim := cookieNamed(claimPost(m, "admin-key", testOrigin), ownerclaim.CookieName)
	if claim == nil {
		t.Fatal("no claim issued")
	}
	if err := m.claimOwner("operator", 0, claim.Value); err == nil {
		t.Error("a claim bypassed the configured owner")
	}
	if ownerRecorded(t, dir) {
		t.Fatal("another account became owner")
	}
	if err := m.claimOwner("Someone-Else", 0, claim.Value); err != nil {
		t.Fatalf("configured owner refused: %v", err)
	}

	m, dir = newOwnershipManager(t, Config{Owner: "Operator"})
	if rec := signIn(m); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "@operator") {
		t.Fatalf("configured owner's sign-in = %d %s", rec.Code, rec.Body)
	}
	if err := m.claimOwner("operator", 0, ""); err != nil {
		t.Fatal(err)
	}
	// The setting does not touch an owner that is already recorded.
	m, _ = newOwnershipManager(t, Config{StateDir: dir, Owner: "someone-else"})
	if grant, err := m.ownershipFor("operator", 0, ""); grant || err != nil {
		t.Fatalf("recorded owner = %v, %v", grant, err)
	}
}

func TestHandMadeAppNeedsANamedOwnerOrTheAdminKey(t *testing.T) {
	signIn := func(m *Manager, cookies ...*http.Cookie) *httptest.ResponseRecorder {
		state, binding := beginLogin(t, m)
		return callbackFrom(m, state, append([]*http.Cookie{binding}, cookies...)...)
	}
	m, dir := newOwnershipManager(t, Config{})
	m.SetAdminAuthorizer(func(key string) bool { return key == "admin-key" })
	rec := signIn(m)
	for _, want := range []string{"Choose who owns this RunnerHub", "You signed in as @operator", "set RUNNERHUB_GITHUB_OWNER to your GitHub account name", `href="/auth/github/claim"`} {
		if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), want) {
			t.Errorf("first sign-in = %d, want %q in %s", rec.Code, want, rec.Body)
		}
	}
	if cookieNamed(rec, confirmCookie) != nil {
		t.Error("the refused sign-in can still be confirmed")
	}
	// Nor by a confirmation page opened before the refusal applied.
	if rec := confirmFrom(m, "fixture", testOrigin, pendingConfirmation(t, m, "operator")); rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "RUNNERHUB_GITHUB_OWNER") {
		t.Errorf("confirmation = %d %s", rec.Code, rec.Body)
	}
	if ownerRecorded(t, dir) {
		t.Fatal("the first sign-in became owner")
	}

	claim := cookieNamed(claimPost(m, "admin-key", testOrigin), ownerclaim.CookieName)
	if claim == nil {
		t.Fatal("no claim issued")
	}
	if rec := signIn(m); rec.Code != http.StatusForbidden || cookieNamed(rec, confirmCookie) != nil || !strings.Contains(rec.Body.String(), "use the admin key at /auth/github/claim") {
		t.Errorf("another browser's sign-in during a claim = %d %s", rec.Code, rec.Body)
	}
	asked := signIn(m, claim)
	confirm := cookieNamed(asked, confirmCookie)
	if asked.Code != http.StatusOK || confirm == nil {
		t.Fatalf("sign-in with the claim = %d %s", asked.Code, asked.Body)
	}
	if err := m.claimOwner("operator", 0, claim.Value); err != nil {
		t.Fatal(err)
	}
	// An upgrade changes nothing for an owner that is already recorded.
	m, _ = newOwnershipManager(t, Config{StateDir: dir})
	if rec := signIn(m); rec.Code != http.StatusFound {
		t.Fatalf("recorded owner's sign-in = %d %s", rec.Code, rec.Body)
	}
}

func TestClaimIsConsumedOnlyAfterOwnerIsPersisted(t *testing.T) {
	appDir := t.TempDir()
	m, dir := newOwnershipManager(t, Config{BindingDir: appDir, RequireBinding: true})
	if err := ownerclaim.WriteBinding(appDir, ownerclaim.Binding{Claim: true}); err != nil {
		t.Fatal(err)
	}
	token, rec, _ := ownerclaim.New(time.Now())
	claimPath := filepath.Join(dir, ownerclaim.FileName)
	if err := ownerclaim.Write(claimPath, rec); err != nil {
		t.Fatal(err)
	}
	// An unwritable owner record (a directory squats on the path) must leave
	// the claim intact so the operator can retry.
	if err := os.Mkdir(filepath.Join(dir, OwnerFileName), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := m.claimOwner("operator", 0, token); err == nil {
		t.Fatal("ownership granted although the owner record could not be saved")
	}
	if _, err := os.Stat(claimPath); err != nil {
		t.Fatalf("claim consumed before ownership persisted: %v", err)
	}
	if err := os.Remove(filepath.Join(dir, OwnerFileName)); err != nil {
		t.Fatal(err)
	}
	if err := m.claimOwner("operator", 0, token); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(claimPath); !os.IsNotExist(err) {
		t.Fatal("claim not consumed after ownership persisted")
	}
	// The binding now pins the owner, so losing github-owner cannot reopen it.
	b, ok, err := ownerclaim.ReadBinding(appDir)
	if err != nil || !ok || b.Owner != "operator" || b.Claim {
		t.Fatalf("binding after claim = %+v ok=%v err=%v", b, ok, err)
	}
}

func claimPost(m *Manager, key string, origin string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, testOrigin+ClaimPath, nil)
	req.Header.Set("Authorization", "Bearer "+key)
	if origin != "" {
		req.Header.Set("Origin", origin)
	}
	rec := httptest.NewRecorder()
	m.IssueClaim(rec, req)
	return rec
}

func TestAdminKeyReissuesClaimAfterLoss(t *testing.T) {
	appDir := t.TempDir()
	m, dir := newOwnershipManager(t, Config{BindingDir: appDir, RequireBinding: true})
	if rec := claimPost(m, "admin-key", testOrigin); rec.Code != http.StatusNotFound {
		t.Fatalf("reissue enabled without an authorizer: %d", rec.Code)
	}
	m.SetAdminAuthorizer(func(k string) bool { return k == "admin-key" })
	if rec := claimPost(m, "guess", testOrigin); rec.Code != http.StatusForbidden {
		t.Fatalf("wrong admin key = %d", rec.Code)
	}
	if rec := claimPost(m, "admin-key", "https://evil.example"); rec.Code != http.StatusForbidden {
		t.Fatalf("cross-site reissue = %d", rec.Code)
	}
	if rec := claimPost(m, "admin-key", "null"); rec.Code != http.StatusForbidden {
		t.Fatalf("opaque origin reissue = %d", rec.Code)
	}
	get := httptest.NewRecorder()
	m.IssueClaim(get, httptest.NewRequest(http.MethodGet, testOrigin+ClaimPath, nil))
	if get.Code != http.StatusOK || !strings.Contains(get.Body.String(), `type="password"`) {
		t.Fatalf("claim form = %d", get.Code)
	}
	body := get.Body.String()
	nonce := regexp.MustCompile(`<script nonce="([^"]+)"`).FindStringSubmatch(body)
	csp := get.Header().Get("Content-Security-Policy")
	if get.Header().Get("Referrer-Policy") != "strict-origin" || len(nonce) != 2 ||
		!strings.Contains(csp, "script-src 'nonce-"+nonce[1]+"'") || !strings.Contains(csp, "connect-src 'self'") ||
		strings.Contains(body, `name="admin_key"`) || !strings.Contains(body, "Authorization: authorization") {
		t.Fatal("recovery page must allow its same-origin script and send the key only in a header")
	}
	if err := m.claimOwner("operator", 0, ""); err == nil {
		t.Fatal("ownership open before reissue")
	}

	rec := claimPost(m, "admin-key", testOrigin)
	cc := cookieNamed(rec, ownerclaim.CookieName)
	if rec.Code != http.StatusOK || cc == nil || !cc.HttpOnly || !cc.Secure || cc.Path != ownerclaim.CookiePath {
		t.Fatalf("reissue = %d cookie=%+v", rec.Code, cc)
	}
	// Only the browser holding the reissued token can then claim ownership.
	state, binding := beginLogin(t, m)
	if r := callbackFrom(m, state, binding); r.Code != http.StatusForbidden {
		t.Fatalf("other browser claimed after reissue: %d", r.Code)
	}
	state, binding = beginLogin(t, m)
	ask := callbackFrom(m, state, binding, cc)
	conf := cookieNamed(ask, confirmCookie)
	match := regexp.MustCompile(`name="csrf" value="([^"]+)"`).FindStringSubmatch(ask.Body.String())
	if ask.Code != http.StatusOK || conf == nil || len(match) != 2 {
		t.Fatalf("claim holder not asked to confirm: %d", ask.Code)
	}
	if done := confirmFrom(m, match[1], testOrigin, conf, cc); done.Code != http.StatusFound || !ownerRecorded(t, dir) {
		t.Fatalf("claim holder could not become owner: %d", done.Code)
	}
	// An existing owner is never replaced by a reissue.
	if rec := claimPost(m, "admin-key", testOrigin); rec.Code != http.StatusConflict {
		t.Fatalf("reissue with an owner = %d", rec.Code)
	}
}

func TestRecoveryRequiresBearerPOST(t *testing.T) {
	m, dir := newOwnershipManager(t, Config{})
	m.SetAdminAuthorizer(func(key string) bool { return key == "admin-key" })
	for _, tc := range []struct {
		method, header string
		want           int
	}{
		{http.MethodPost, "", http.StatusForbidden},
		{http.MethodPost, "Basic admin-key", http.StatusForbidden},
		{http.MethodPost, "Bearer admin-key extra", http.StatusForbidden},
		{http.MethodPost, "Bearer wrong", http.StatusForbidden},
		{http.MethodPut, "Bearer admin-key", http.StatusMethodNotAllowed},
		{http.MethodGet, "Bearer admin-key", http.StatusOK},
	} {
		req := httptest.NewRequest(tc.method, testOrigin+ClaimPath+"?admin_key=admin-key", strings.NewReader("admin_key=admin-key"))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Origin", testOrigin)
		req.Header.Set("Authorization", tc.header)
		rec := httptest.NewRecorder()
		m.IssueClaim(rec, req)
		if rec.Code != tc.want || cookieNamed(rec, ownerclaim.CookieName) != nil {
			t.Fatalf("%s returned %d, want %d without a claim", tc.method, rec.Code, tc.want)
		}
	}
	if _, ok, err := ownerclaim.Read(filepath.Join(dir, ownerclaim.FileName)); ok || err != nil {
		t.Fatalf("unexpected claim on disk: ok=%v err=%v", ok, err)
	}
}

func TestRecoveryPreservesBoundAccount(t *testing.T) {
	appDir := t.TempDir()
	m, _ := newOwnershipManager(t, Config{BindingDir: appDir, RequireBinding: true})
	m.SetAdminAuthorizer(func(key string) bool { return key == "admin-key" })
	if err := ownerclaim.WriteBinding(appDir, ownerclaim.Binding{Owner: "Octouser"}); err != nil {
		t.Fatal(err)
	}
	rec := claimPost(m, "admin-key", testOrigin)
	cc := cookieNamed(rec, ownerclaim.CookieName)
	if rec.Code != http.StatusOK || cc == nil {
		t.Fatalf("reissue = %d", rec.Code)
	}
	if err := m.claimOwner("another-user", 0, cc.Value); err != ownerclaim.ErrOwnerMismatch {
		t.Fatalf("account restriction after recovery: %v", err)
	}
	if err := m.claimOwner("octouser", 0, cc.Value); err != nil {
		t.Fatalf("could not restore verified owner: %v", err)
	}
}

func pendingConfirmation(t *testing.T, m *Manager, login string) *http.Cookie {
	t.Helper()
	if err := m.storeConfirmation(login, ownerConfirmation{
		login: login, csrf: "fixture", expiresAt: time.Now().Add(confirmTTL),
		tokens: oauthTokens{AccessToken: "fixture-oauth"},
	}); err != nil {
		t.Fatal(err)
	}
	return &http.Cookie{Name: confirmCookie, Value: login}
}

// Start both HTTP handlers together, and join both before inspecting the
// session map and the three on-disk records.
func concurrentPosts(a, b func() *httptest.ResponseRecorder) (*httptest.ResponseRecorder, *httptest.ResponseRecorder) {
	start := make(chan struct{})
	run := func(post func() *httptest.ResponseRecorder) <-chan *httptest.ResponseRecorder {
		done := make(chan *httptest.ResponseRecorder)
		go func() {
			<-start
			done <- post()
		}()
		return done
	}
	first, second := run(a), run(b)
	close(start)
	return <-first, <-second
}

func TestConcurrentOwnerConfirmations(t *testing.T) {
	m, _ := newOwnershipManager(t, Config{})
	// With an admin key's claim, either account may become owner, once.
	m.SetAdminAuthorizer(func(key string) bool { return key == "admin-key" })
	claim := cookieNamed(claimPost(m, "admin-key", testOrigin), ownerclaim.CookieName)
	alice, bob := pendingConfirmation(t, m, "alice"), pendingConfirmation(t, m, "bob")
	a, b := concurrentPosts(
		func() *httptest.ResponseRecorder { return confirmFrom(m, "fixture", testOrigin, alice, claim) },
		func() *httptest.ResponseRecorder { return confirmFrom(m, "fixture", testOrigin, bob, claim) },
	)
	recorded, ok, err := m.readOwner()
	owner := recorded.Login
	if err != nil || !ok || len(m.sessions) != 1 {
		t.Fatalf("owner=%q err=%v sessions=%d responses=%d/%d", owner, err, len(m.sessions), a.Code, b.Code)
	}
	for login, rec := range map[string]*httptest.ResponseRecorder{"alice": a, "bob": b} {
		c := cookieNamed(rec, sessionCookieName)
		if login == owner {
			if rec.Code != http.StatusFound || c == nil || m.sessions[c.Value].Login != owner {
				t.Fatalf("recorded owner %q did not receive its session", owner)
			}
		} else if rec.Code != http.StatusForbidden || c != nil {
			t.Fatalf("non-owner %q received status %d or a session", login, rec.Code)
		}
	}
}

func TestConcurrentConfirmationAndReissue(t *testing.T) {
	appDir := t.TempDir()
	m, dir := newOwnershipManager(t, Config{BindingDir: appDir, RequireBinding: true})
	m.SetAdminAuthorizer(func(key string) bool { return key == "admin-key" })
	original := cookieNamed(claimPost(m, "admin-key", testOrigin), ownerclaim.CookieName)
	if original == nil {
		t.Fatal("missing initial claim")
	}
	conf := pendingConfirmation(t, m, "operator")
	confirm, reissue := concurrentPosts(
		func() *httptest.ResponseRecorder { return confirmFrom(m, "fixture", testOrigin, conf, original) },
		func() *httptest.ResponseRecorder { return claimPost(m, "admin-key", testOrigin) },
	)
	recorded, owned, err := m.readOwner()
	owner := recorded.Login
	if err != nil {
		t.Fatal(err)
	}
	binding, bound, err := ownerclaim.ReadBinding(appDir)
	if err != nil || !bound {
		t.Fatalf("binding missing: %v", err)
	}
	claim, pending, err := ownerclaim.Read(filepath.Join(dir, ownerclaim.FileName))
	if err != nil {
		t.Fatal(err)
	}
	session := cookieNamed(confirm, sessionCookieName)
	replacement := cookieNamed(reissue, ownerclaim.CookieName)
	if owned {
		if owner != "operator" || binding.Owner != owner || binding.Claim || pending ||
			confirm.Code != http.StatusFound || session == nil || m.sessions[session.Value].Login != owner ||
			reissue.Code != http.StatusConflict || replacement != nil {
			t.Fatalf("inconsistent owner state: owner=%q binding=%+v pending=%v responses=%d/%d", owner, binding, pending, confirm.Code, reissue.Code)
		}
	} else if !binding.Claim || !pending || confirm.Code != http.StatusForbidden || session != nil || len(m.sessions) != 0 ||
		reissue.Code != http.StatusOK || replacement == nil || !claim.Matches(replacement.Value, time.Now()) || claim.Matches(original.Value, time.Now()) {
		t.Fatalf("inconsistent reissue state: binding=%+v pending=%v responses=%d/%d", binding, pending, confirm.Code, reissue.Code)
	}
}

func TestEmptyOwnerFileFailsClosed(t *testing.T) {
	m, dir := newOwnershipManager(t, Config{})
	m.SetAdminAuthorizer(func(key string) bool { return key == "admin-key" })
	if err := os.WriteFile(filepath.Join(dir, OwnerFileName), []byte("  \n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := m.claimOwner("operator", 0, ""); err == nil {
		t.Fatal("empty owner file allowed claimOwner")
	}
	if _, err := m.ownershipFor("operator", 0, ""); !errors.Is(err, errOwnerEmpty) {
		t.Fatalf("empty owner file sign-in err = %v, want errOwnerEmpty", err)
	}
}

func TestEmptyOwnerFileRecoversOnlyThroughAdminReissue(t *testing.T) {
	m, dir := newOwnershipManager(t, Config{})
	m.SetAdminAuthorizer(func(key string) bool { return key == "admin-key" })
	ownerPath := filepath.Join(dir, OwnerFileName)
	if err := os.WriteFile(ownerPath, []byte("  \n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if rec := claimPost(m, "wrong-key", testOrigin); rec.Code != http.StatusForbidden {
		t.Fatalf("bad key reissue = %d, want 403", rec.Code)
	}
	if _, err := m.ownershipFor("intruder", 0, ""); err == nil {
		t.Fatal("empty owner file allowed claim-less sign-in")
	}
	rec := claimPost(m, "admin-key", testOrigin)
	if rec.Code != http.StatusOK {
		t.Fatalf("admin reissue over empty owner file = %d, want 200", rec.Code)
	}
	var token string
	for _, c := range rec.Result().Cookies() {
		if c.Name == ownerclaim.CookieName {
			token = c.Value
		}
	}
	if token == "" {
		t.Fatal("no claim cookie issued")
	}
	if _, err := m.ownershipFor("operator", 0, "wrong-token"); err == nil {
		t.Fatal("wrong claim token accepted over empty owner file")
	}
	if err := m.claimOwner("operator", 0, token); err != nil {
		t.Fatalf("claimOwner with reissued claim: %v", err)
	}
	if got, ok, err := m.readOwner(); err != nil || !ok || got.Login != "operator" {
		t.Fatalf("owner = %q ok=%v err=%v", got.Login, ok, err)
	}
	if rec := claimPost(m, "admin-key", testOrigin); rec.Code != http.StatusConflict {
		t.Fatalf("reissue after recovery = %d, want 409", rec.Code)
	}
}

func TestConcurrentSameCookieConfirmationsGrantOneSession(t *testing.T) {
	m, _ := newOwnershipManager(t, Config{Owner: "alice"})
	conf := pendingConfirmation(t, m, "alice")
	a, b := concurrentPosts(
		func() *httptest.ResponseRecorder { return confirmFrom(m, "fixture", testOrigin, conf) },
		func() *httptest.ResponseRecorder { return confirmFrom(m, "fixture", testOrigin, conf) },
	)
	wins := 0
	for _, rec := range []*httptest.ResponseRecorder{a, b} {
		if rec.Code == http.StatusFound {
			wins++
		} else if rec.Code != http.StatusForbidden {
			t.Fatalf("unexpected status %d", rec.Code)
		}
	}
	if wins != 1 || len(m.sessions) != 1 {
		t.Fatalf("wins=%d sessions=%d (a=%d b=%d)", wins, len(m.sessions), a.Code, b.Code)
	}
}

func TestOwnerFileSymlinkFailsClosed(t *testing.T) {
	m, dir := newOwnershipManager(t, Config{})
	target := filepath.Join(t.TempDir(), "elsewhere")
	if err := os.WriteFile(target, []byte("operator\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(dir, OwnerFileName)); err != nil {
		t.Skip("symlinks unavailable")
	}
	if _, _, err := m.readOwner(); err == nil {
		t.Fatal("readOwner followed a symlink")
	}
	if err := m.claimOwner("intruder", 0, ""); err == nil {
		t.Fatal("claimOwner accepted a symlinked owner file")
	}
}

func TestEmptyOwnerBoundPersonalAppRejectsOtherLogin(t *testing.T) {
	appDir := t.TempDir()
	m, dir := newOwnershipManager(t, Config{BindingDir: appDir, RequireBinding: true})
	m.SetAdminAuthorizer(func(key string) bool { return key == "admin-key" })
	if err := ownerclaim.WriteBinding(appDir, ownerclaim.Binding{Owner: "Octouser"}); err != nil {
		t.Fatal(err)
	}
	ownerPath := filepath.Join(dir, OwnerFileName)
	if err := os.WriteFile(ownerPath, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	c := cookieNamed(claimPost(m, "admin-key", testOrigin), ownerclaim.CookieName)
	if c == nil {
		t.Fatal("no claim issued")
	}
	if err := m.claimOwner("stranger", 0, c.Value); !errors.Is(err, ownerclaim.ErrOwnerMismatch) {
		t.Fatalf("stranger = %v, want ErrOwnerMismatch", err)
	}
	if info, err := os.Stat(ownerPath); err != nil || info.Size() != 0 {
		t.Fatalf("empty owner file changed: %v %v", info, err)
	}
	if err := m.claimOwner("octouser", 0, c.Value); err != nil {
		t.Fatalf("bound account refused: %v", err)
	}
}

func TestExpiredReissuedClaimOverEmptyOwnerFails(t *testing.T) {
	m, dir := newOwnershipManager(t, Config{})
	ownerPath := filepath.Join(dir, OwnerFileName)
	if err := os.WriteFile(ownerPath, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	token, rec, _ := ownerclaim.New(time.Now().Add(-2 * ownerclaim.Window))
	if err := ownerclaim.Write(filepath.Join(dir, ownerclaim.FileName), rec); err != nil {
		t.Fatal(err)
	}
	if err := m.claimOwner("operator", 0, token); err == nil {
		t.Fatal("expired claim granted ownership over empty owner file")
	}
	if info, err := os.Stat(ownerPath); err != nil || info.Size() != 0 {
		t.Fatalf("empty owner file changed: %v %v", info, err)
	}
}

func TestConcurrentConfirmAndReissueOverEmptyOwner(t *testing.T) {
	m, dir := newOwnershipManager(t, Config{})
	m.SetAdminAuthorizer(func(key string) bool { return key == "admin-key" })
	if err := os.WriteFile(filepath.Join(dir, OwnerFileName), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	original := cookieNamed(claimPost(m, "admin-key", testOrigin), ownerclaim.CookieName)
	if original == nil {
		t.Fatal("no claim issued")
	}
	conf := pendingConfirmation(t, m, "operator")
	confirm, reissue := concurrentPosts(
		func() *httptest.ResponseRecorder { return confirmFrom(m, "fixture", testOrigin, conf, original) },
		func() *httptest.ResponseRecorder { return claimPost(m, "admin-key", testOrigin) },
	)
	recorded, owned, err := m.readOwner()
	owner := recorded.Login
	switch {
	case owned:
		if owner != "operator" || confirm.Code != http.StatusFound || reissue.Code != http.StatusConflict {
			t.Fatalf("owner=%q responses=%d/%d", owner, confirm.Code, reissue.Code)
		}
	case errors.Is(err, errOwnerEmpty):
		if confirm.Code != http.StatusForbidden || reissue.Code != http.StatusOK {
			t.Fatalf("responses=%d/%d", confirm.Code, reissue.Code)
		}
	default:
		t.Fatalf("owner=%q err=%v", owner, err)
	}
}
