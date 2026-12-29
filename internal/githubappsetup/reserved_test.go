package githubappsetup

import (
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
)

func formPage(m *Manager) string {
	rec := httptest.NewRecorder()
	m.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, SetupPath, nil))
	return rec.Body.String()
}

func TestReservedRunnerHubRefusesAnotherAccountsApp(t *testing.T) {
	gh := newFakeGitHub(t)
	gh.owner = "bob"
	m, dir := newTestManager(t, gh, func() { t.Error("restarted for an App that was refused") })
	m.cfg.Owner = "Alice"
	if page := formPage(m); !strings.Contains(page, "Sign in to GitHub with that account before you continue.") || strings.Contains(page, "Alice") {
		t.Errorf("setup form does not explain the reservation, or names the account to everyone: %s", page)
	}
	_, state, cookie := begin(t, m, "admin-key", "")
	rec := callback(m, state, "good-code", cookie)
	for _, want := range []string{"on <strong>@bob</strong>", "reserved for another GitHub account", "did not save the App", "delete it on GitHub", "RUNNERHUB_GITHUB_OWNER"} {
		if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), want) {
			t.Errorf("answer %d lacks %q: %s", rec.Code, want, rec.Body)
		}
	}
	requireNothingSaved(t, dir)
	if recordedOwner(dir) != "" {
		t.Error("the refused account became owner")
	}

	// The right account can start again.
	gh.owner = "alice"
	m.cfg.OnConfigured = nil
	_, state, cookie = begin(t, m, "admin-key", "")
	if rec := callback(m, state, "good-code", cookie); rec.Code != http.StatusOK || recordedOwner(dir) != "alice" {
		t.Fatalf("reserved account: %d, owner %q", rec.Code, recordedOwner(dir))
	}
}

func TestReservationNamesTheAccountForAnOrganizationApp(t *testing.T) {
	gh := newFakeGitHub(t)
	gh.owner, gh.ownerType = "acme", "Organization"
	m, _ := newTestManager(t, gh, nil)
	m.cfg.Owner = "alice"
	_, state, cookie := begin(t, m, "admin-key", "acme")
	if rec := callback(m, state, "good-code", cookie); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "sign in with GitHub as @alice <strong>from this browser within an hour</strong>") {
		t.Fatalf("answer %d %s", rec.Code, rec.Body)
	}
}

func TestReservationDoesNotTouchARecordedOwner(t *testing.T) {
	gh := newFakeGitHub(t)
	gh.owner = "bob"
	m, dir := newTestManager(t, gh, nil)
	m.cfg.Owner = "alice"
	if err := os.MkdirAll(strings.TrimSuffix(m.cfg.OwnerFile, "/github-owner"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(m.cfg.OwnerFile, []byte("carol\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, state, cookie := begin(t, m, "admin-key", "")
	if rec := callback(m, state, "good-code", cookie); rec.Code != http.StatusOK || recordedOwner(dir) != "carol" {
		t.Fatalf("answer %d, owner %q", rec.Code, recordedOwner(dir))
	}
}
