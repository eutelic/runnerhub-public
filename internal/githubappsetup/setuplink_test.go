package githubappsetup

import (
	"bytes"
	"errors"
	"html"
	"log"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/ownerclaim"
)

const testPublicURL = "https://runnerhub.example.test/"

func issue(t *testing.T, dir string, now time.Time) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	link, err := IssueSetupLink(dir, testPublicURL, now)
	if err != nil {
		t.Fatal(err)
	}
	prefix := "https://runnerhub.example.test" + SetupPath + "#token="
	token, ok := strings.CutPrefix(link, prefix)
	if !ok || !setupTokenPattern.MatchString(token) {
		t.Fatalf("unexpected link %q", link)
	}
	return token
}

func submit(m *Manager, form url.Values) (*httptest.ResponseRecorder, string, *http.Cookie) {
	req := httptest.NewRequest(http.MethodPost, SetupPath, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	m.ServeHTTP(rec, req)
	match := statePattern.FindStringSubmatch(rec.Body.String())
	if match == nil {
		return rec, "", nil
	}
	for _, c := range rec.Result().Cookies() {
		if c.Name == stateCookie {
			return rec, match[1], c
		}
	}
	return rec, match[1], nil
}

func withToken(token string) url.Values {
	return url.Values{"setup_token": {token}, "account": {accountPersonal}}
}

func recordedOwner(dir string) string {
	raw, _ := os.ReadFile(filepath.Join(filepath.Dir(dir), "auth", "github-owner"))
	return strings.TrimSpace(string(raw))
}

func TestSetupLinkCreatesAppAndIsConsumed(t *testing.T) {
	var logs bytes.Buffer
	log.SetOutput(&logs)
	defer log.SetOutput(os.Stderr)
	gh := newFakeGitHub(t)
	m, dir := newTestManager(t, gh, nil)
	token := issue(t, dir, time.Now())

	path := filepath.Join(dir, setupLinkFile)
	raw, err := os.ReadFile(path)
	if err != nil || strings.Contains(string(raw), token) {
		t.Fatalf("link file %q, %v: must exist without the token", raw, err)
	}
	if info, _ := os.Stat(path); info.Mode().Perm() != 0o600 {
		t.Fatalf("link file mode %v", info.Mode())
	}

	_, state, cookie := submit(m, withToken(token))
	if state == "" {
		t.Fatal("valid link refused")
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("link consumed before an App was saved: %v", err)
	}
	if rec := callback(m, state, "good-code", cookie); rec.Code != http.StatusOK {
		t.Fatalf("callback %d: %s", rec.Code, rec.Body)
	}
	if got := recordedOwner(dir); got != "octo" {
		t.Fatalf("owner %q", got)
	}
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("link survived the save: %v", err)
	}
	// Even if the App were removed, the used link must not start another setup.
	for _, name := range []string{appFile, keyFile} {
		if err := os.Remove(filepath.Join(dir, name)); err != nil {
			t.Fatal(err)
		}
	}
	fresh, err := New(m.cfg)
	if err != nil {
		t.Fatal(err)
	}
	if rec, state, _ := submit(fresh, withToken(token)); state != "" || rec.Code != http.StatusBadRequest {
		t.Fatalf("used link accepted again: %d", rec.Code)
	}
	if strings.Contains(logs.String(), token) {
		t.Fatal("token logged")
	}
}

func TestSetupLinkSurvivesGitHubFailure(t *testing.T) {
	gh := newFakeGitHub(t)
	m, dir := newTestManager(t, gh, nil)
	token := issue(t, dir, time.Now())
	gh.status = http.StatusInternalServerError
	_, state, cookie := submit(m, withToken(token))
	if rec := callback(m, state, "good-code", cookie); rec.Code != http.StatusBadGateway {
		t.Fatalf("callback %d", rec.Code)
	}
	gh.status = http.StatusCreated
	_, state, cookie = submit(m, withToken(token))
	if rec := callback(m, state, "good-code", cookie); rec.Code != http.StatusOK {
		t.Fatalf("retry with the same link %d: %s", rec.Code, rec.Body)
	}
}

func TestFailedSaveKeepsSetupLink(t *testing.T) {
	m, dir := newTestManager(t, newFakeGitHub(t), nil)
	token := issue(t, dir, time.Now())
	if _, _, err := m.persist(Credentials{}, pendingSetup{owner: "octo"}, nil); err == nil {
		t.Fatal("invalid credentials saved")
	}
	if _, ok := m.matchSetupLink(token); !ok {
		t.Fatal("link lost although nothing was saved")
	}
}

func TestNewSetupLinkReplacesOldOne(t *testing.T) {
	gh := newFakeGitHub(t)
	m, dir := newTestManager(t, gh, nil)
	old := issue(t, dir, time.Now())
	_, state, cookie := submit(m, withToken(old))
	if state == "" {
		t.Fatal("first link refused")
	}
	fresh := issue(t, dir, time.Now())
	if rec, state, _ := submit(m, withToken(old)); state != "" || rec.Code != http.StatusBadRequest {
		t.Fatalf("replaced link accepted: %d", rec.Code)
	}
	// A setup the old link started must not finish either.
	if rec := callback(m, state, "good-code", cookie); rec.Code != http.StatusConflict || gh.calls.Load() != 0 {
		t.Fatalf("setup from a replaced link: %d, GitHub calls %d", rec.Code, gh.calls.Load())
	}
	if _, state, _ := submit(m, withToken(fresh)); state == "" {
		t.Fatal("new link refused")
	}
}

func TestSetupLinkExpiresOnlyForStart(t *testing.T) {
	m, dir := newTestManager(t, newFakeGitHub(t), nil)
	now := time.Now()
	m.cfg.Now = func() time.Time { return now }
	token := issue(t, dir, now)
	now = now.Add(SetupLinkTTL - time.Minute)
	_, state, cookie := submit(m, withToken(token))
	if state == "" {
		t.Fatal("link refused before it expired")
	}
	now = now.Add(2 * time.Minute)
	rec, again, _ := submit(m, withToken(token))
	if again != "" || rec.Code != http.StatusBadRequest || strings.Contains(rec.Body.String(), token) {
		t.Fatalf("expired link accepted or echoed: %d", rec.Code)
	}
	if rec := callback(m, state, "good-code", cookie); rec.Code != http.StatusOK {
		t.Fatalf("setup started in time could not finish: %d %s", rec.Code, rec.Body)
	}
}

func TestSetupLinkFileFailsClosed(t *testing.T) {
	now := time.Now()
	_, otherLink, err := ownerclaim.New(now)
	must(t, err)
	for name, corrupt := range map[string]func(t *testing.T, path string){
		"missing":   func(t *testing.T, path string) { must(t, os.Remove(path)) },
		"empty":     func(t *testing.T, path string) { must(t, os.WriteFile(path, nil, 0o600)) },
		"malformed": func(t *testing.T, path string) { must(t, os.WriteFile(path, []byte("nonsense\n12\n"), 0o600)) },
		"other hash": func(t *testing.T, path string) {
			must(t, os.WriteFile(path, formatSetupLink(otherLink), 0o600))
		},
		"trailing data": func(t *testing.T, path string) { appendTo(t, path, "x\n") },
		"oversized":     func(t *testing.T, path string) { appendTo(t, path, strings.Repeat("\n", 1<<16)) },
		"far expiry": func(t *testing.T, path string) {
			raw, err := os.ReadFile(path)
			must(t, err)
			hash, _, _ := strings.Cut(string(raw), "\n")
			must(t, os.WriteFile(path, formatSetupLink(ownerclaim.Record{Hash: hash, Expires: now.Add(24 * time.Hour)}), 0o600))
		},
		"group readable": func(t *testing.T, path string) { must(t, os.Chmod(path, 0o640)) },
		"world writable": func(t *testing.T, path string) { must(t, os.Chmod(path, 0o602)) },
		"symlink": func(t *testing.T, path string) {
			target := filepath.Join(t.TempDir(), "target")
			must(t, os.Rename(path, target))
			must(t, os.Symlink(target, path))
		},
		"directory": func(t *testing.T, path string) {
			must(t, os.Remove(path))
			must(t, os.Mkdir(path, 0o700))
		},
	} {
		t.Run(name, func(t *testing.T) {
			m, dir := newTestManager(t, newFakeGitHub(t), nil)
			token := issue(t, dir, now)
			if _, ok := m.matchSetupLink(token); !ok {
				t.Fatal("link refused before it was damaged")
			}
			corrupt(t, filepath.Join(dir, setupLinkFile))
			if rec, state, _ := submit(m, withToken(token)); state != "" || rec.Code != http.StatusBadRequest {
				t.Fatalf("setup started: %d", rec.Code)
			}
			// The admin key still works.
			if _, state, _ := begin(t, m, "admin-key", ""); state == "" {
				t.Fatal("admin key refused")
			}
		})
	}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func appendTo(t *testing.T, path, data string) {
	t.Helper()
	raw, err := os.ReadFile(path)
	must(t, err)
	must(t, os.WriteFile(path, append(raw, data...), 0o600))
}

func TestIssueSetupLinkRefusals(t *testing.T) {
	if _, err := IssueSetupLink(filepath.Join(t.TempDir(), "missing"), testPublicURL, time.Now()); err == nil {
		t.Fatal("missing directory accepted")
	}
	dir := t.TempDir()
	for _, bad := range []string{"", "runnerhub.example.test", "ftp://runnerhub.example.test"} {
		if _, err := IssueSetupLink(dir, bad, time.Now()); err == nil {
			t.Fatalf("public URL %q accepted", bad)
		}
	}
	must(t, Save(dir, Credentials{AppID: 1, Slug: "s", ClientID: "c", ClientSecret: "x", PrivateKey: []byte(testPEM)}))
	if _, err := IssueSetupLink(dir, testPublicURL, time.Now()); !errors.Is(err, ErrConfigured) {
		t.Fatalf("configured App: %v", err)
	}
	must(t, os.WriteFile(filepath.Join(dir, appFile), []byte("{"), 0o600))
	if _, err := IssueSetupLink(dir, testPublicURL, time.Now()); err == nil {
		t.Fatal("damaged App accepted")
	}
	if _, err := os.Lstat(filepath.Join(dir, setupLinkFile)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a refused link left a file: %v", err)
	}
}

func TestStartNeedsLinkOrAdminKey(t *testing.T) {
	m, dir := newTestManager(t, newFakeGitHub(t), nil)
	m.cfg.Authorize = func(key string) bool {
		if key == "" {
			t.Error("Authorize called without a key")
		}
		return key == "admin-key"
	}
	token := issue(t, dir, time.Now())
	for name, form := range map[string]url.Values{
		"nothing":        {},
		"blank key":      {"admin_key": {"  "}},
		"wrong link":     withToken(strings.Repeat("0", 64)),
		"short link":     withToken(token[:63]),
		"uppercase link": withToken(strings.ToUpper(token)),
		"stored hash":    withToken(mustHash(t, dir)),
	} {
		if rec, state, _ := submit(m, form); state != "" || rec.Code != http.StatusBadRequest {
			t.Errorf("%s started setup: %d", name, rec.Code)
		}
	}
	// A bad link does not get in the way of a good admin key.
	form := withToken("stale")
	form.Set("admin_key", "admin-key")
	if _, state, _ := submit(m, form); state == "" {
		t.Error("admin key refused because of a stale link")
	}
}

func mustHash(t *testing.T, dir string) string {
	t.Helper()
	rec, err := readSetupLink(dir)
	must(t, err)
	return rec.Hash
}

func TestSetupFormWorksWithoutJavaScript(t *testing.T) {
	m, dir := newTestManager(t, newFakeGitHub(t), nil)
	rec := httptest.NewRecorder()
	m.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, SetupPath, nil))
	body := rec.Body.String()
	for _, want := range []string{`<details>`, `name="admin_key"`, `value="personal" checked`, `value="organization"`, setupLinkCommand, "history.replaceState"} {
		if !strings.Contains(body, want) {
			t.Errorf("form lacks %q", want)
		}
	}
	for _, bad := range []string{"required>", `name="owner"`} {
		if strings.Contains(body, bad) {
			t.Errorf("form contains %q", bad)
		}
	}
	h := rec.Header()
	if h.Get("Cache-Control") != "no-store" || h.Get("Referrer-Policy") != "no-referrer" || !strings.Contains(h.Get("Content-Security-Policy"), "default-src 'none'") {
		t.Errorf("weak headers: %v", h)
	}
	// Fixing another field keeps a verified link and the choices made.
	form := withToken(issue(t, dir, time.Now()))
	form.Set("account", accountOrganization)
	form.Set("org", `bad"><b>`)
	rec, _, _ = submit(m, form)
	body = rec.Body.String()
	if rec.Code != http.StatusBadRequest || !strings.Contains(body, form.Get("setup_token")) || !strings.Contains(body, `value="organization" checked`) || strings.Contains(body, `"><b>`) {
		t.Errorf("rejected form not kept safely: %d %s", rec.Code, body)
	}
	rec, _, _ = submit(m, url.Values{"admin_key": {"wrong"}})
	if !strings.Contains(rec.Body.String(), "<details open>") {
		t.Error("admin key field closed after a wrong key")
	}
}

func TestAccountChoice(t *testing.T) {
	m, _ := newTestManager(t, newFakeGitHub(t), nil)
	for _, tc := range []struct {
		account, org, target string
	}{
		{accountPersonal, "", "/settings/apps/new?state="},
		{accountOrganization, "my-org", "/organizations/my-org/settings/apps/new?state="},
		{accountPersonal, "my-org", ""},
		{accountOrganization, " ", ""},
		{"enterprise", "", ""},
	} {
		rec, state, _ := submit(m, url.Values{"admin_key": {"admin-key"}, "account": {tc.account}, "org": {tc.org}})
		if (state != "") != (tc.target != "") || !strings.Contains(rec.Body.String(), tc.target) {
			t.Errorf("%+v: %d, started=%v", tc, rec.Code, state != "")
		}
	}
}

func TestPersonalAppRejectsAnythingButAUser(t *testing.T) {
	for _, ownerType := range []string{"Organization", "Bot", "Enterprise", ""} {
		gh := newFakeGitHub(t)
		gh.ownerType = ownerType
		m, dir := newTestManager(t, gh, nil)
		token := issue(t, dir, time.Now())
		_, state, cookie := submit(m, withToken(token))
		if rec := callback(m, state, "good-code", cookie); rec.Code != http.StatusConflict {
			t.Errorf("type %q: %d", ownerType, rec.Code)
		}
		if _, ok, _ := Load(dir); ok || recordedOwner(dir) != "" {
			t.Errorf("type %q: App or owner saved", ownerType)
		}
		if _, ok := m.matchSetupLink(token); !ok {
			t.Errorf("type %q: link lost, so the user cannot retry", ownerType)
		}
	}
}

func TestPersonalAppRejectsUnusableOwner(t *testing.T) {
	for _, owner := range []string{"", "a b", "x\ny"} {
		gh := newFakeGitHub(t)
		gh.owner = owner
		m, dir := newTestManager(t, gh, nil)
		_, state, cookie := begin(t, m, "admin-key", "")
		if rec := callback(m, state, "good-code", cookie); rec.Code != http.StatusConflict {
			t.Errorf("owner %q: %d", owner, rec.Code)
		}
		if _, ok, _ := Load(dir); ok {
			t.Errorf("owner %q: App saved", owner)
		}
	}
}

func TestMembersPermissionIsAskedForOnlyWhenChosen(t *testing.T) {
	m, _ := newTestManager(t, newFakeGitHub(t), nil)
	for _, tc := range []struct {
		account, org, members string
		started, asked        bool
	}{
		{accountOrganization, "my-org", "", true, false},
		{accountOrganization, "my-org", "read", true, true},
		{accountPersonal, "", "", true, false},
		{accountPersonal, "", "read", false, false},
		{accountOrganization, "my-org", "write", false, false},
	} {
		form := url.Values{"admin_key": {"admin-key"}, "account": {tc.account}, "org": {tc.org}}
		if tc.members != "" {
			form.Set("members", tc.members)
		}
		rec, state, _ := submit(m, form)
		body := html.UnescapeString(rec.Body.String())
		if (state != "") != tc.started || strings.Contains(body, `"members":`) != tc.asked {
			t.Errorf("%+v: %d, started=%v, body %s", tc, rec.Code, state != "", body)
		}
		if strings.Contains(body, `"members":`) && !strings.Contains(body, `"members":"read"`) {
			t.Errorf("%+v: asked for more than read", tc)
		}
	}
	// Off by default, and a rejected form keeps the choice.
	rec := httptest.NewRecorder()
	m.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, SetupPath, nil))
	if body := rec.Body.String(); !strings.Contains(body, `name="members" value="read">`) {
		t.Error("the choice is missing or on by default")
	}
	rec, _, _ = submit(m, url.Values{"admin_key": {"admin-key"}, "account": {accountOrganization}, "members": {"read"}})
	if !strings.Contains(rec.Body.String(), `name="members" value="read" checked>`) {
		t.Error("a rejected form lost the choice")
	}
}
