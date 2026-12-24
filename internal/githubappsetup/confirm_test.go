package githubappsetup

import (
	"bytes"
	"errors"
	"io/fs"
	"log"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"
)

var confirmPattern = regexp.MustCompile(`name="(id|csrf)" value="([0-9a-f]+)"`)

// confirmForm returns the fields of the confirmation page, or nil.
func confirmForm(rec *httptest.ResponseRecorder) url.Values {
	fields := confirmPattern.FindAllStringSubmatch(rec.Body.String(), -1)
	if len(fields) != 2 {
		return nil
	}
	return url.Values{"decision": {"confirm"}, fields[0][1]: {fields[0][2]}, fields[1][1]: {fields[1][2]}}
}

func postConfirm(m *Manager, form url.Values, cookie *http.Cookie) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, ConfirmPath, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if cookie != nil {
		req.AddCookie(cookie)
	}
	rec := httptest.NewRecorder()
	m.ServeHTTP(rec, req)
	return rec
}

func shortenLockWait(t *testing.T) {
	setLockWait(t, 50*time.Millisecond)
}

func setLockWait(t *testing.T, wait time.Duration) {
	old := saveLockWait
	saveLockWait = wait
	t.Cleanup(func() { saveLockWait = old })
}

func requireNothingSaved(t *testing.T, dir string) {
	t.Helper()
	if _, ok, err := Load(dir); ok || err != nil || recordedOwner(dir) != "" {
		t.Fatalf("App or owner saved: ok=%v err=%v owner=%q", ok, err, recordedOwner(dir))
	}
}

// awaitConfirm starts a personal setup and returns from GitHub.
func awaitConfirm(t *testing.T, m *Manager, form url.Values) (url.Values, *http.Cookie, *httptest.ResponseRecorder) {
	t.Helper()
	_, state, cookie := submit(m, form)
	rec := returnFromGitHub(m, state, "good-code", cookie)
	confirm := confirmForm(rec)
	if confirm == nil {
		t.Fatalf("no confirmation page: %d %s", rec.Code, rec.Body)
	}
	return confirm, cookie, rec
}

func adminStart() url.Values { return url.Values{"admin_key": {"admin-key"}} }

// Someone who sees the GitHub URL knows the state, but not the cookie.
func TestStateAloneIsNotEnough(t *testing.T) {
	gh := newFakeGitHub(t)
	m, dir := newTestManager(t, gh, nil)
	rec, state, cookie := submit(m, adminStart())
	if strings.Contains(rec.Body.String(), cookie.Value) {
		t.Fatal("browser secret sent in the page that posts to GitHub")
	}
	for _, value := range []string{state, "", strings.Repeat("0", 64)} {
		if rec := returnFromGitHub(m, state, "good-code", &http.Cookie{Name: stateCookie, Value: value}); rec.Code != http.StatusBadRequest {
			t.Fatalf("cookie %q accepted: %d", value, rec.Code)
		}
	}
	if gh.calls.Load() != 0 {
		t.Fatal("GitHub contacted for a stranger")
	}
	requireNothingSaved(t, dir)
	// Those attempts do not end the real setup.
	if rec := callback(m, state, "good-code", cookie); rec.Code != http.StatusOK {
		t.Fatalf("setup broken by a stranger: %d", rec.Code)
	}
}

// Someone who knows the state sends the operator's browser, with its cookie,
// to the callback with the code of an App on their own account.
func TestSubstitutedCodeNeedsConfirmation(t *testing.T) {
	var logs bytes.Buffer
	log.SetOutput(&logs)
	defer log.SetOutput(os.Stderr)
	gh := newFakeGitHub(t)
	gh.owner = "attacker"
	m, dir := newTestManager(t, gh, nil)
	form, cookie, page := awaitConfirm(t, m, adminStart())
	requireNothingSaved(t, dir)
	body := page.Body.String()
	if !strings.Contains(body, "@attacker") || !strings.Contains(body, "become RunnerHub's administrator") {
		t.Fatalf("page does not name the future administrator: %s", body)
	}
	for _, secret := range []string{"s3cret", "PRIVATE KEY", cookie.Value} {
		if strings.Contains(body, secret) || strings.Contains(logs.String(), secret) {
			t.Fatal("secret in the page or log")
		}
	}
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if e.Name() != lockFile {
			t.Fatalf("%s written before confirmation", e.Name())
		}
	}
	form.Set("decision", "cancel")
	if rec := postConfirm(m, form, cookie); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "delete it on GitHub") {
		t.Fatalf("cancel: %d %s", rec.Code, rec.Body)
	}
	form.Set("decision", "confirm")
	if rec := postConfirm(m, form, cookie); rec.Code != http.StatusBadRequest {
		t.Fatalf("confirmed after cancel: %d", rec.Code)
	}
	requireNothingSaved(t, dir)
	if len(m.confirms) != 0 {
		t.Fatal("canceled credentials kept in memory")
	}
}

func TestConfirmChecksBrowserCSRFAndDecision(t *testing.T) {
	m, dir := newTestManager(t, newFakeGitHub(t), nil)
	form, cookie, _ := awaitConfirm(t, m, adminStart())
	_, _, otherCookie := submit(m, adminStart())
	change := func(key, value string) url.Values {
		out := url.Values{}
		for k, v := range form {
			out[k] = v
		}
		out.Set(key, value)
		return out
	}
	for name, try := range map[string]struct {
		form   url.Values
		cookie *http.Cookie
	}{
		"no cookie":     {form, nil},
		"empty cookie":  {form, &http.Cookie{Name: stateCookie}},
		"other browser": {form, otherCookie},
		"no csrf":       {change("csrf", ""), cookie},
		"wrong csrf":    {change("csrf", strings.Repeat("0", 64)), cookie},
		"wrong id":      {change("id", "00"), cookie},
	} {
		if rec := postConfirm(m, try.form, try.cookie); rec.Code != http.StatusBadRequest {
			t.Errorf("%s: %d", name, rec.Code)
		}
	}
	requireNothingSaved(t, dir)
	if rec := postConfirm(m, form, cookie); rec.Code != http.StatusOK || recordedOwner(dir) != "octo" {
		t.Fatalf("valid confirmation refused: %d", rec.Code)
	}
	if rec := postConfirm(m, form, cookie); rec.Code != http.StatusConflict {
		t.Fatalf("replayed confirmation: %d", rec.Code)
	}

	m, dir = newTestManager(t, newFakeGitHub(t), nil)
	form, cookie, _ = awaitConfirm(t, m, adminStart())
	form.Del("decision")
	postConfirm(m, form, cookie)
	requireNothingSaved(t, dir)
}

func TestConfirmIsSingleUseEvenIfSaveFails(t *testing.T) {
	m, dir := newTestManager(t, newFakeGitHub(t), nil)
	form, cookie, _ := awaitConfirm(t, m, adminStart())
	// A directory in the key's place makes the save fail.
	must(t, os.MkdirAll(filepath.Join(dir, keyFile), 0o700))
	if rec := postConfirm(m, form, cookie); rec.Code != http.StatusInternalServerError {
		t.Fatalf("broken save: %d", rec.Code)
	}
	must(t, os.Remove(filepath.Join(dir, keyFile)))
	if rec := postConfirm(m, form, cookie); rec.Code != http.StatusBadRequest {
		t.Fatalf("confirmation replayed: %d", rec.Code)
	}
	requireNothingSaved(t, dir)
}

func TestConfirmExpires(t *testing.T) {
	m, dir := newTestManager(t, newFakeGitHub(t), nil)
	now := time.Now()
	m.cfg.Now = func() time.Time { return now }
	form, cookie, _ := awaitConfirm(t, m, adminStart())
	now = now.Add(confirmTTL + time.Second)
	rec := postConfirm(m, form, cookie)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "delete it on GitHub") {
		t.Fatalf("expired confirmation: %d %s", rec.Code, rec.Body)
	}
	if len(m.confirms) != 0 {
		t.Fatal("expired credentials kept in memory")
	}
	requireNothingSaved(t, dir)
}

func TestConfirmPageNamesExistingOwner(t *testing.T) {
	m, _ := newTestManager(t, newFakeGitHub(t), nil)
	must(t, os.MkdirAll(filepath.Dir(m.cfg.OwnerFile), 0o700))
	must(t, os.WriteFile(m.cfg.OwnerFile, []byte("legacy\n"), 0o600))
	_, _, page := awaitConfirm(t, m, adminStart())
	if body := page.Body.String(); !strings.Contains(body, "@legacy") || strings.Contains(body, "will become") {
		t.Fatalf("page promises ownership to the wrong account: %s", body)
	}
}

// duringConversion runs hook after GitHub answered and before RunnerHub acts.
type duringConversion struct{ hook func() }

func (d duringConversion) RoundTrip(r *http.Request) (*http.Response, error) {
	resp, err := http.DefaultTransport.RoundTrip(r)
	d.hook()
	return resp, err
}

func TestReissueDuringConversionStopsSave(t *testing.T) {
	for _, org := range []string{"", "my-org"} {
		gh := newFakeGitHub(t)
		if org != "" {
			gh.owner, gh.ownerType = org, "Organization"
		}
		m, dir := newTestManager(t, gh, nil)
		form := url.Values{"setup_token": {issue(t, dir, time.Now())}, "org": {org}}
		m.cfg.HTTPClient = &http.Client{Transport: duringConversion{func() { issue(t, dir, time.Now()) }}}
		_, state, cookie := submit(m, form)
		rec := callback(m, state, "good-code", cookie)
		if rec.Code != http.StatusGone || !strings.Contains(rec.Body.String(), "delete it on GitHub") {
			t.Fatalf("org %q: %d %s", org, rec.Code, rec.Body)
		}
		requireNothingSaved(t, dir)
		if _, err := readSetupLink(dir); err != nil {
			t.Fatalf("org %q: new link lost: %v", org, err)
		}
	}
}

func TestReissueDuringConfirmation(t *testing.T) {
	m, dir := newTestManager(t, newFakeGitHub(t), nil)
	form, cookie, _ := awaitConfirm(t, m, withToken(issue(t, dir, time.Now())))
	fresh := issue(t, dir, time.Now())
	if rec := postConfirm(m, form, cookie); rec.Code != http.StatusGone {
		t.Fatalf("replaced link confirmed: %d", rec.Code)
	}
	requireNothingSaved(t, dir)

	// A setup started with the admin key does not depend on links.
	form, cookie, _ = awaitConfirm(t, m, adminStart())
	issue(t, dir, time.Now())
	if rec := postConfirm(m, form, cookie); rec.Code != http.StatusOK {
		t.Fatalf("admin key setup stopped by a new link: %d", rec.Code)
	}
	if _, ok := m.matchSetupLink(fresh); ok {
		t.Fatal("link outlived the save")
	}
}

func TestExpiredLinkStillConfirms(t *testing.T) {
	m, dir := newTestManager(t, newFakeGitHub(t), nil)
	now := time.Now()
	m.cfg.Now = func() time.Time { return now }
	token := issue(t, dir, now)
	now = now.Add(SetupLinkTTL - time.Minute)
	form, cookie, _ := awaitConfirm(t, m, withToken(token))
	now = now.Add(5 * time.Minute)
	if rec := postConfirm(m, form, cookie); rec.Code != http.StatusOK {
		t.Fatalf("setup started in time refused: %d %s", rec.Code, rec.Body)
	}
}

// Whichever comes first wins: never a new link and an App from the old one.
func TestIssueAndSaveAreSerialized(t *testing.T) {
	// Exercise lock ordering, not the CLI timeout while the winner syncs files.
	setLockWait(t, 30*time.Second)
	gh := newFakeGitHub(t)
	for i := 0; i < 30; i++ {
		m, dir := newTestManager(t, gh, nil)
		form, cookie, _ := awaitConfirm(t, m, withToken(issue(t, dir, time.Now())))
		var wg sync.WaitGroup
		var issueErr error
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, issueErr = IssueSetupLink(dir, testPublicURL, time.Now())
		}()
		rec := postConfirm(m, form, cookie)
		wg.Wait()
		_, saved, _ := Load(dir)
		_, linkErr := os.Lstat(filepath.Join(dir, setupLinkFile))
		switch {
		case rec.Code == http.StatusOK && saved && errors.Is(issueErr, ErrConfigured) && errors.Is(linkErr, fs.ErrNotExist):
		case rec.Code == http.StatusGone && !saved && issueErr == nil && linkErr == nil:
		default:
			t.Fatalf("save %d saved=%v, issue err=%v, link file err=%v", rec.Code, saved, issueErr, linkErr)
		}
	}
}

func TestSaveLockIsWaitedFor(t *testing.T) {
	m, dir := newTestManager(t, newFakeGitHub(t), nil)
	form, cookie, _ := awaitConfirm(t, m, adminStart())
	must(t, os.MkdirAll(dir, 0o700))
	hold := func() func() {
		unlock, err := lockDir(filepath.Join(dir, lockFile))
		must(t, err)
		return unlock
	}
	unlock := hold()
	time.AfterFunc(100*time.Millisecond, unlock)
	if rec := postConfirm(m, form, cookie); rec.Code != http.StatusOK {
		t.Fatalf("briefly held lock failed the save: %d", rec.Code)
	}
	// The CLI gives up with an error that says to retry.
	dir = t.TempDir()
	shortenLockWait(t)
	unlock = hold()
	if _, err := IssueSetupLink(dir, testPublicURL, time.Now()); !errors.Is(err, ErrBusy) {
		t.Fatalf("held lock: %v", err)
	}
	unlock()
	issue(t, dir, time.Now())
}

func TestAttemptsAreLimitedPerProof(t *testing.T) {
	m, dir := newTestManager(t, newFakeGitHub(t), nil)
	old := issue(t, dir, time.Now())
	// Waiting confirmations count too.
	awaitConfirm(t, m, withToken(old))
	for i := 1; i < maxPending; i++ {
		if _, state, _ := submit(m, withToken(old)); state == "" {
			t.Fatalf("attempt %d refused", i)
		}
	}
	if _, state, _ := submit(m, withToken(old)); state != "" {
		t.Fatal("limit not applied")
	}
	if _, state, _ := submit(m, adminStart()); state == "" {
		t.Fatal("a link used up the admin key's attempts")
	}
	fresh := issue(t, dir, time.Now())
	if _, state, _ := submit(m, withToken(fresh)); state == "" {
		t.Fatal("a replaced link used up the new link's attempts")
	}
	if len(m.pending) != 2 || len(m.confirms) != 0 {
		t.Fatalf("replaced link's attempts kept: %d pending, %d confirmations", len(m.pending), len(m.confirms))
	}
	for i := 1; i < maxPending; i++ {
		submit(m, adminStart())
	}
	if _, state, _ := submit(m, adminStart()); state != "" {
		t.Fatal("admin key attempts not limited")
	}
	if _, state, _ := submit(m, withToken(fresh)); state == "" {
		t.Fatal("the admin key used up the link's attempts")
	}
}
