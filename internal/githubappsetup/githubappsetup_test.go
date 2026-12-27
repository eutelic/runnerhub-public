package githubappsetup

import (
	"encoding/json"
	"html"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/ownerclaim"
)

const testPEM = "-----BEGIN RSA PRIVATE KEY-----\nMIIB\n-----END RSA PRIVATE KEY-----\n"

type fakeGitHub struct {
	server    *httptest.Server
	calls     atomic.Int32
	status    int
	owner     string
	ownerType string
}

func newFakeGitHub(t *testing.T) *fakeGitHub {
	f := &fakeGitHub{status: http.StatusCreated, owner: "octo", ownerType: "User"}
	f.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/app-manifests/good-code/conversions" {
			http.Error(w, "unexpected", http.StatusNotFound)
			return
		}
		f.calls.Add(1)
		w.WriteHeader(f.status)
		owner := map[string]string{"login": f.owner}
		if f.ownerType != "" {
			owner["type"] = f.ownerType
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id": 4242, "slug": "runnerhub-abc123", "client_id": "Iv23test", "client_secret": "s3cret",
			"pem": testPEM, "html_url": "https://github.com/apps/runnerhub-abc123", "owner": owner,
		})
	}))
	t.Cleanup(f.server.Close)
	return f
}

func newTestManager(t *testing.T, gh *fakeGitHub, onConfigured func()) (*Manager, string) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "github-app")
	m, err := New(Config{
		Dir: dir, PublicURL: "https://runnerhub.example.test/", APIURL: gh.server.URL,
		Authorize:    func(k string) bool { return k == "admin-key" },
		OnConfigured: onConfigured,
		OwnerFile:    filepath.Join(filepath.Dir(dir), "auth", "github-owner"),
	})
	if err != nil {
		t.Fatal(err)
	}
	return m, dir
}

var statePattern = regexp.MustCompile(`state=([0-9a-f]+)`)

// begin submits the admin form and returns the state and cookie it issued.
func begin(t *testing.T, m *Manager, adminKey, org string) (*httptest.ResponseRecorder, string, *http.Cookie) {
	t.Helper()
	form := url.Values{"admin_key": {adminKey}, "org": {org}}
	req := httptest.NewRequest(http.MethodPost, SetupPath, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	m.ServeHTTP(rec, req)
	match := statePattern.FindStringSubmatch(rec.Body.String())
	if match == nil {
		return rec, "", nil
	}
	var cookie *http.Cookie
	for _, c := range rec.Result().Cookies() {
		if c.Name == stateCookie {
			cookie = c
		}
	}
	return rec, match[1], cookie
}

// callback returns from GitHub and, for a personal App, confirms its owner.
func callback(m *Manager, state, code string, cookie *http.Cookie) *httptest.ResponseRecorder {
	rec := returnFromGitHub(m, state, code, cookie)
	if form := confirmForm(rec); form != nil {
		return postConfirm(m, form, cookie)
	}
	return rec
}

func returnFromGitHub(m *Manager, state, code string, cookie *http.Cookie) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, CallbackPath+"?"+url.Values{"code": {code}, "state": {state}}.Encode(), nil)
	if cookie != nil {
		req.AddCookie(cookie)
	}
	rec := httptest.NewRecorder()
	m.ServeHTTP(rec, req)
	return rec
}

func TestSetupCreatesAndSavesApp(t *testing.T) {
	gh := newFakeGitHub(t)
	restarted := make(chan struct{}, 1)
	m, dir := newTestManager(t, gh, func() { restarted <- struct{}{} })

	rec, state, cookie := begin(t, m, "admin-key", "")
	if state == "" || cookie == nil || cookie.Value == state || len(cookie.Value) != 64 || !cookie.HttpOnly || !cookie.Secure {
		t.Fatalf("missing or weak state cookie: %+v body=%s", cookie, rec.Body)
	}
	body := html.UnescapeString(rec.Body.String())
	if !strings.Contains(body, `action="https://github.com/settings/apps/new?state=`) {
		// APIURL is the fake server, so the web URL is derived from it.
		if !strings.Contains(body, gh.server.URL+"/settings/apps/new?state=") {
			t.Fatalf("form does not target GitHub's App creation page: %s", body)
		}
	}
	var manifest map[string]any
	raw := regexp.MustCompile(`name="manifest" value="([^"]*)"`).FindStringSubmatch(rec.Body.String())
	if raw == nil || json.Unmarshal([]byte(html.UnescapeString(raw[1])), &manifest) != nil {
		t.Fatalf("manifest not embedded: %s", rec.Body)
	}
	if manifest["redirect_url"] != "https://runnerhub.example.test"+CallbackPath || manifest["public"] != false {
		t.Fatalf("unexpected manifest: %v", manifest)
	}
	perms := manifest["default_permissions"].(map[string]any)
	if perms["administration"] != "write" || perms["actions"] != "read" {
		t.Fatalf("unexpected permissions: %v", perms)
	}

	rec = callback(m, state, "good-code", cookie)
	if rec.Code != http.StatusOK {
		t.Fatalf("callback status %d: %s", rec.Code, rec.Body)
	}
	select {
	case <-restarted:
	case <-time.After(time.Second):
		t.Fatal("OnConfigured was not called")
	}
	creds, ok, err := Load(dir)
	if err != nil || !ok {
		t.Fatalf("load: ok=%v err=%v", ok, err)
	}
	if creds.AppID != 4242 || creds.ClientID != "Iv23test" || creds.ClientSecret != "s3cret" || string(creds.PrivateKey) != testPEM || creds.Owner != "octo" {
		t.Fatalf("unexpected credentials: %+v", creds)
	}
	for _, name := range []string{appFile, keyFile} {
		info, err := os.Stat(filepath.Join(dir, name))
		if err != nil || info.Mode().Perm() != 0o600 {
			t.Fatalf("%s mode: %v %v", name, info.Mode(), err)
		}
	}
	if strings.Contains(rec.Body.String(), "s3cret") || strings.Contains(rec.Body.String(), "PRIVATE KEY") {
		t.Fatal("success page leaked a credential")
	}

	// Once configured, every setup endpoint refuses to run again.
	rec, _, _ = begin(t, m, "admin-key", "")
	if rec.Code != http.StatusConflict {
		t.Fatalf("setup after configuration returned %d", rec.Code)
	}
}

func TestSetupRequiresAdminKey(t *testing.T) {
	m, _ := newTestManager(t, newFakeGitHub(t), nil)
	rec, state, _ := begin(t, m, "wrong", "")
	if state != "" || rec.Code != http.StatusBadRequest {
		t.Fatalf("wrong admin key started setup: %d %s", rec.Code, rec.Body)
	}
}

func TestOrganizationTarget(t *testing.T) {
	gh := newFakeGitHub(t)
	m, _ := newTestManager(t, gh, nil)
	rec, state, _ := begin(t, m, "admin-key", "my-org")
	if state == "" || !strings.Contains(rec.Body.String(), "/organizations/my-org/settings/apps/new?state=") {
		t.Fatalf("org target missing: %s", rec.Body)
	}
	rec, state, _ = begin(t, m, "admin-key", "bad/org")
	if state != "" || rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid org accepted: %d", rec.Code)
	}
}

func TestCallbackRejectsForgedOrReusedState(t *testing.T) {
	gh := newFakeGitHub(t)
	m, dir := newTestManager(t, gh, nil)
	_, state, cookie := begin(t, m, "admin-key", "")

	if rec := callback(m, state, "good-code", nil); rec.Code != http.StatusBadRequest {
		t.Fatalf("callback without cookie returned %d", rec.Code)
	}
	// The failed attempt consumed nothing only if the cookie check runs first;
	// either way a state is never usable twice.
	other := &http.Cookie{Name: stateCookie, Value: "deadbeef"}
	if rec := callback(m, "deadbeef", "good-code", other); rec.Code != http.StatusBadRequest {
		t.Fatalf("unknown state returned %d", rec.Code)
	}
	if gh.calls.Load() != 0 {
		t.Fatal("GitHub was contacted for an invalid callback")
	}
	if rec := callback(m, state, "good-code", cookie); rec.Code != http.StatusOK {
		t.Fatalf("valid callback returned %d: %s", rec.Code, rec.Body)
	}
	if _, ok, _ := Load(dir); !ok {
		t.Fatal("credentials not saved")
	}
}

func TestCallbackStateExpires(t *testing.T) {
	gh := newFakeGitHub(t)
	m, _ := newTestManager(t, gh, nil)
	now := time.Now()
	m.cfg.Now = func() time.Time { return now }
	_, state, cookie := begin(t, m, "admin-key", "")
	now = now.Add(stateTTL + time.Minute)
	if rec := callback(m, state, "good-code", cookie); rec.Code != http.StatusBadRequest || gh.calls.Load() != 0 {
		t.Fatalf("expired state accepted: %d", rec.Code)
	}
}

func TestCallbackGitHubFailureSavesNothing(t *testing.T) {
	gh := newFakeGitHub(t)
	gh.status = http.StatusNotFound
	m, dir := newTestManager(t, gh, nil)
	_, state, cookie := begin(t, m, "admin-key", "")
	if rec := callback(m, state, "good-code", cookie); rec.Code != http.StatusBadGateway {
		t.Fatalf("GitHub failure returned %d", rec.Code)
	}
	if _, ok, _ := Load(dir); ok {
		t.Fatal("credentials saved after a failed conversion")
	}
	if rec := callback(m, state, "bad code!", cookie); rec.Code != http.StatusBadRequest {
		t.Fatalf("state reused after failure: %d", rec.Code)
	}
}

func TestLoadRejectsIncompleteOrSymlinkedFiles(t *testing.T) {
	dir := t.TempDir()
	if _, ok, err := Load(dir); ok || err != nil {
		t.Fatalf("empty dir: ok=%v err=%v", ok, err)
	}
	if err := os.WriteFile(filepath.Join(dir, appFile), []byte(`{"app_id":1}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, keyFile), []byte(testPEM), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := Load(dir); err == nil {
		t.Fatal("incomplete app.json accepted")
	}
	outside := filepath.Join(t.TempDir(), "elsewhere.pem")
	if err := os.WriteFile(outside, []byte(testPEM), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(t.TempDir(), "linked")
	if err := os.MkdirAll(link, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(link, keyFile)); err != nil {
		t.Fatal(err)
	}
	if err := Save(link, Credentials{AppID: 1, Slug: "s", ClientID: "c", ClientSecret: "x", PrivateKey: []byte(testPEM)}); err == nil {
		t.Fatal("Save wrote through a symlink")
	}
}

func TestWebURLFromAPI(t *testing.T) {
	for api, want := range map[string]string{
		"https://api.github.com":          "https://github.com",
		"https://ghe.example.com/api/v3":  "https://ghe.example.com",
		"https://ghe.example.com/api/v3/": "https://ghe.example.com",
	} {
		if got, err := webURLFromAPI(api); err != nil || got != want {
			t.Errorf("%s -> %q, %v (want %q)", api, got, err, want)
		}
	}
}

func TestSetupRecordsOwnerAndLocks(t *testing.T) {
	gh := newFakeGitHub(t)
	m, dir := newTestManager(t, gh, nil)
	_, state, cookie := begin(t, m, "admin-key", "")
	if rec := callback(m, state, "good-code", cookie); rec.Code != http.StatusOK {
		t.Fatalf("callback status %d: %s", rec.Code, rec.Body)
	}
	owner, err := os.ReadFile(filepath.Join(filepath.Dir(dir), "auth", "github-owner"))
	if err != nil || strings.TrimSpace(string(owner)) != "octo" {
		t.Fatalf("owner not recorded: %q %v", owner, err)
	}
	// A second control process sharing the directory must not overwrite it.
	other, err := New(Config{Dir: dir, PublicURL: "https://runnerhub.example.test", APIURL: gh.server.URL, Authorize: func(string) bool { return true }})
	if err != nil {
		t.Fatal(err)
	}
	if status, _, err := other.persist(Credentials{}, pendingSetup{owner: "x"}, nil); err == nil || status != http.StatusConflict {
		t.Fatalf("second save status=%d err=%v, want conflict", status, err)
	}
}

func TestExistingOwnerIsKept(t *testing.T) {
	gh := newFakeGitHub(t)
	m, dir := newTestManager(t, gh, nil)
	ownerPath := filepath.Join(filepath.Dir(dir), "auth", "github-owner")
	if err := os.MkdirAll(filepath.Dir(ownerPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(ownerPath, []byte("legacy\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, state, cookie := begin(t, m, "admin-key", "")
	if rec := callback(m, state, "good-code", cookie); rec.Code != http.StatusOK {
		t.Fatalf("callback status %d: %s", rec.Code, rec.Body)
	}
	if got, _ := os.ReadFile(ownerPath); strings.TrimSpace(string(got)) != "legacy" {
		t.Fatalf("existing owner replaced: %q", got)
	}
}

func TestPersonalAppOwnerComesFromGitHubNotTheForm(t *testing.T) {
	gh := newFakeGitHub(t)
	m, dir := newTestManager(t, gh, nil)
	form := url.Values{"admin_key": {"admin-key"}, "owner": {"someone-else"}}
	req := httptest.NewRequest(http.MethodPost, SetupPath, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	m.ServeHTTP(rec, req)
	state := statePattern.FindStringSubmatch(rec.Body.String())[1]
	var cookie *http.Cookie
	for _, c := range rec.Result().Cookies() {
		if c.Name == stateCookie {
			cookie = c
		}
	}
	if rec := callback(m, state, "good-code", cookie); rec.Code != http.StatusOK {
		t.Fatalf("callback status %d: %s", rec.Code, rec.Body)
	}
	owner, err := os.ReadFile(filepath.Join(filepath.Dir(dir), "auth", "github-owner"))
	if err != nil || strings.TrimSpace(string(owner)) != "octo" {
		t.Fatalf("owner = %q, %v; want the account GitHub reported", owner, err)
	}
}

func TestSaveLockBlocksConcurrentSave(t *testing.T) {
	gh := newFakeGitHub(t)
	m, dir := newTestManager(t, gh, nil)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	unlock, err := lockDir(filepath.Join(dir, lockFile))
	if err != nil {
		t.Fatal(err)
	}
	shortenLockWait(t)
	if status, _, err := m.persist(Credentials{}, pendingSetup{owner: "octo"}, nil); err == nil || status != http.StatusConflict {
		t.Fatalf("held lock: status=%d err=%v, want conflict", status, err)
	}
	unlock()
	// A leftover lock file without a holder (e.g. after a crash) is harmless.
	_, state, cookie := begin(t, m, "admin-key", "")
	if rec := callback(m, state, "good-code", cookie); rec.Code != http.StatusOK {
		t.Fatalf("unheld lock file blocked setup: %d %s", rec.Code, rec.Body)
	}
}

func TestFailedSaveReleasesOwner(t *testing.T) {
	gh := newFakeGitHub(t)
	m, dir := newTestManager(t, gh, nil)
	ownerPath := filepath.Join(filepath.Dir(dir), "auth", "github-owner")
	// Invalid credentials make Save fail after the owner is recorded.
	if _, _, err := m.persist(Credentials{}, pendingSetup{owner: "typo"}, nil); err == nil {
		t.Fatal("invalid credentials saved")
	}
	if _, err := os.Stat(ownerPath); !os.IsNotExist(err) {
		t.Fatalf("owner from failed save kept: %v", err)
	}
}

func TestNewRejectsEnterpriseAndRedirects(t *testing.T) {
	if _, err := New(Config{Dir: t.TempDir(), PublicURL: "https://runnerhub.example.test", APIURL: "https://ghes.example.test/api/v3", Authorize: func(string) bool { return true }}); err == nil {
		t.Fatal("GHES accepted")
	}
	m, err := New(Config{Dir: t.TempDir(), PublicURL: "https://runnerhub.example.test", Authorize: func(string) bool { return true }})
	if err != nil {
		t.Fatal(err)
	}
	if m.cfg.HTTPClient.CheckRedirect == nil || m.cfg.HTTPClient.CheckRedirect(nil, nil) != http.ErrUseLastResponse {
		t.Fatal("default client follows redirects")
	}
}

func TestNewRejectsPlaintextRemoteAPI(t *testing.T) {
	for _, api := range []string{"http://ghes.example.test/api/v3", "ftp://api.github.com"} {
		if _, err := New(Config{Dir: t.TempDir(), PublicURL: "https://runnerhub.example.test", APIURL: api, Authorize: func(string) bool { return true }}); err == nil {
			t.Fatalf("%s accepted", api)
		}
	}
	if _, err := New(Config{Dir: t.TempDir(), PublicURL: "https://runnerhub.example.test", APIURL: "http://127.0.0.1:9/api/v3", Authorize: func(string) bool { return true }}); err != nil {
		t.Fatalf("loopback rejected: %v", err)
	}
}

func TestOwnerFromCrashedSetupIsReplaced(t *testing.T) {
	gh := newFakeGitHub(t)
	m, dir := newTestManager(t, gh, nil)
	ownerPath := filepath.Join(filepath.Dir(dir), "auth", "github-owner")
	// Simulate a crash after the owner was recorded but before app.json.
	for path, data := range map[string]string{ownerPath: "", filepath.Join(dir, ownerPending): "1\n"} {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	_, state, cookie := begin(t, m, "admin-key", "")
	if rec := callback(m, state, "good-code", cookie); rec.Code != http.StatusOK {
		t.Fatalf("callback status %d: %s", rec.Code, rec.Body)
	}
	if got, _ := os.ReadFile(ownerPath); strings.TrimSpace(string(got)) != "octo" {
		t.Fatalf("crashed owner kept: %q", got)
	}
	if _, err := os.Stat(filepath.Join(dir, ownerPending)); !os.IsNotExist(err) {
		t.Fatalf("pending marker left behind: %v", err)
	}
}

func TestLockRejectsSymlink(t *testing.T) {
	dir := t.TempDir()
	if err := os.Symlink(filepath.Join(t.TempDir(), "elsewhere"), filepath.Join(dir, lockFile)); err != nil {
		t.Fatal(err)
	}
	if _, err := lockDir(filepath.Join(dir, lockFile)); err == nil {
		t.Fatal("symlinked lock accepted")
	}
}

func TestOwnerPatternAcceptsManagedUsers(t *testing.T) {
	for login, want := range map[string]bool{"octo": true, "mona-cat_octo": true, "-bad": false, "a b": false, "": false} {
		if ownerPattern.MatchString(login) != want {
			t.Errorf("%q: want %v", login, want)
		}
	}
}

func TestOrgAppRejectsOrgAndTypeMismatch(t *testing.T) {
	for _, tc := range []struct {
		name      string
		owner     string
		ownerType string
	}{
		{"wrong org login", "other-org", "Organization"},
		{"personal account when org expected", "my-org", "User"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gh := newFakeGitHub(t)
			gh.owner = tc.owner
			gh.ownerType = tc.ownerType
			m, dir := newTestManager(t, gh, nil)
			_, state, cookie := begin(t, m, "admin-key", "my-org")
			rec := callback(m, state, "good-code", cookie)
			if rec.Code != http.StatusConflict {
				t.Fatalf("status=%d want 409: %s", rec.Code, rec.Body.String())
			}
			if _, ok, _ := Load(dir); ok {
				t.Fatal("App saved despite org mismatch")
			}
			if _, err := os.Stat(filepath.Join(filepath.Dir(dir), "auth", "github-owner")); !os.IsNotExist(err) {
				t.Fatalf("owner file written despite org mismatch: %v", err)
			}
		})
	}
}

func claimCookie(rec *httptest.ResponseRecorder) *http.Cookie {
	for _, c := range rec.Result().Cookies() {
		if c.Name == ownerclaim.CookieName {
			return c
		}
	}
	return nil
}

func TestOrgAppOwnershipIsClaimedByAuthenticatedSignInNotTypedName(t *testing.T) {
	gh := newFakeGitHub(t)
	gh.owner = "my-org"
	gh.ownerType = "Organization"
	m, dir := newTestManager(t, gh, nil)
	authDir := filepath.Join(filepath.Dir(dir), "auth")

	// A (mistyped) username in an org setup must not become the owner.
	form := url.Values{"admin_key": {"admin-key"}, "org": {"my-org"}, "owner": {"typo-user"}}
	req := httptest.NewRequest(http.MethodPost, SetupPath, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	startRec := httptest.NewRecorder()
	m.ServeHTTP(startRec, req)
	state := statePattern.FindStringSubmatch(startRec.Body.String())[1]
	var stateC *http.Cookie
	for _, c := range startRec.Result().Cookies() {
		if c.Name == stateCookie {
			stateC = c
		}
	}
	rec := callback(m, state, "good-code", stateC)
	if rec.Code != http.StatusOK {
		t.Fatalf("org callback status=%d body=%s", rec.Code, rec.Body.String())
	}
	if _, ok, _ := Load(dir); !ok {
		t.Fatal("App not saved")
	}
	if _, err := os.Stat(filepath.Join(authDir, "github-owner")); !os.IsNotExist(err) {
		t.Fatalf("owner recorded from a typed name: %v", err)
	}
	if strings.Contains(rec.Body.String(), "typo-user") {
		t.Fatal("typed username echoed as the future owner")
	}
	if !strings.Contains(rec.Body.String(), "from this browser") {
		t.Fatalf("page does not explain the claim: %s", rec.Body.String())
	}

	// The claim is a digest on disk; only the setup browser holds the token.
	cc := claimCookie(rec)
	if cc == nil || !cc.HttpOnly || !cc.Secure || cc.Path != ownerclaim.CookiePath || cc.MaxAge != int(ownerclaim.Window.Seconds()) {
		t.Fatalf("claim cookie missing or weak: %+v", cc)
	}
	claim, ok, err := ownerclaim.Read(filepath.Join(authDir, ownerclaim.FileName))
	if err != nil || !ok {
		t.Fatalf("claim not recorded: ok=%v err=%v", ok, err)
	}
	if !claim.Matches(cc.Value, time.Now()) {
		t.Fatal("setup browser's token does not satisfy the claim")
	}
	if claim.Matches("some-other-browser", time.Now()) || claim.Matches("", time.Now()) {
		t.Fatal("a token not issued to the setup browser satisfies the claim")
	}
	if claim.Matches(cc.Value, time.Now().Add(ownerclaim.Window+time.Minute)) {
		t.Fatal("claim still valid after its window")
	}
	raw, _ := os.ReadFile(filepath.Join(authDir, ownerclaim.FileName))
	if strings.Contains(string(raw), cc.Value) {
		t.Fatal("claim token stored in the clear")
	}
	// The "ownership requires a claim" marker is stored with the App
	// credentials, not in the auth state that a volume loss would reset.
	if b, ok, err := ownerclaim.ReadBinding(dir); err != nil || !ok || !b.Claim {
		t.Fatalf("org App binding = %+v ok=%v err=%v", b, ok, err)
	}
	if _, err := os.Stat(filepath.Join(authDir, ownerclaim.BindingFileName)); !os.IsNotExist(err) {
		t.Fatalf("binding stored in the auth state: %v", err)
	}
}

func TestOrgAppExistingOwnerKeepsOwnershipAndIsShown(t *testing.T) {
	gh := newFakeGitHub(t)
	gh.owner = "my-org"
	gh.ownerType = "Organization"
	m, dir := newTestManager(t, gh, nil)
	authDir := filepath.Join(filepath.Dir(dir), "auth")
	if err := os.MkdirAll(authDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(authDir, "github-owner"), []byte("real-owner\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, state, cookie := begin(t, m, "admin-key", "my-org")
	rec := callback(m, state, "good-code", cookie)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "@real-owner") {
		t.Fatalf("page does not name the effective owner: %s", rec.Body.String())
	}
	if claimCookie(rec) != nil {
		t.Fatal("claim cookie issued although an owner already exists")
	}
	if _, err := os.Stat(filepath.Join(authDir, ownerclaim.FileName)); !os.IsNotExist(err) {
		t.Fatalf("claim opened despite an existing owner: %v", err)
	}
	if got, _ := os.ReadFile(filepath.Join(authDir, "github-owner")); strings.TrimSpace(string(got)) != "real-owner" {
		t.Fatalf("owner changed: %q", got)
	}
	// If the owner record is later lost, only that owner can be restored.
	if b, ok, err := ownerclaim.ReadBinding(dir); err != nil || !ok || b.Claim || b.Owner != "real-owner" {
		t.Fatalf("binding with existing owner = %+v ok=%v err=%v", b, ok, err)
	}
}

func TestPersonalAppShowsExistingOwnerInsteadOfTypedName(t *testing.T) {
	gh := newFakeGitHub(t)
	m, dir := newTestManager(t, gh, nil)
	authDir := filepath.Join(filepath.Dir(dir), "auth")
	if err := os.MkdirAll(authDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(authDir, "github-owner"), []byte("real-owner\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, state, cookie := begin(t, m, "admin-key", "")
	rec := callback(m, state, "good-code", cookie)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "existing owner @real-owner") {
		t.Fatalf("page does not name the effective owner: %s", rec.Body.String())
	}
}

func TestPersonalAppBindsVerifiedAccountAndFailedSaveRemovesBinding(t *testing.T) {
	gh := newFakeGitHub(t)
	m, dir := newTestManager(t, gh, nil)
	_, state, cookie := begin(t, m, "admin-key", "")
	if rec := callback(m, state, "good-code", cookie); rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	if b, ok, err := ownerclaim.ReadBinding(dir); err != nil || !ok || b.Claim || b.Owner == "" {
		t.Fatalf("personal binding = %+v ok=%v err=%v", b, ok, err)
	}

	// A save that fails must not leave a binding behind.
	gh2 := newFakeGitHub(t)
	m2, dir2 := newTestManager(t, gh2, nil)
	if err := os.MkdirAll(dir2, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir2, appFile), 0o700); err != nil {
		t.Fatal(err)
	}
	_, state2, cookie2 := begin(t, m2, "admin-key", "")
	if rec := callback(m2, state2, "good-code", cookie2); rec.Code == http.StatusOK {
		t.Fatal("setup succeeded although app.json could not be written")
	}
	if _, ok, _ := ownerclaim.ReadBinding(dir2); ok {
		t.Fatal("binding left behind after a failed save")
	}
}

// The conversion body is the App's private key and client secret.
func TestConversionErrorOmitsTheAppSecrets(t *testing.T) {
	gh := newFakeGitHub(t)
	gh.status = http.StatusOK
	m, _ := newTestManager(t, gh, nil)
	_, _, err := m.convert(t.Context(), "good-code")
	if err == nil || !strings.Contains(err.Error(), "200") || strings.Contains(err.Error(), "s3cret") || strings.Contains(err.Error(), "MIIB") {
		t.Fatalf("err=%v", err)
	}
}
