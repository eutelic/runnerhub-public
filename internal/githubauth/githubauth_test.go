package githubauth

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/ownerclaim"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestSessionAuthenticationRequiresCSRFForMutation(t *testing.T) {
	m, err := New(Config{
		ClientID: "Iv1.test", ClientSecret: "secret", AppSlug: "runnerhub-test",
		PublicURL: "http://runnerhub.local:8787", StateDir: t.TempDir(),
	})
	if err != nil {
		t.Fatal(err)
	}
	recordOwner(t, m, "octouser")
	m.sessions["sid"] = session{Login: "octouser", Token: "token", CSRF: "csrf", ExpiresAt: time.Now().Add(time.Hour)}

	get := httptest.NewRequest(http.MethodGet, "http://runnerhub.local:8787/api/v1/hosts", nil)
	get.AddCookie(&http.Cookie{Name: sessionCookieName, Value: "sid"})
	if p, ok := m.Authenticate(get); !ok || p.Name != "github:octouser" {
		t.Fatalf("GET browser session auth=%+v ok=%v", p, ok)
	}

	post := httptest.NewRequest(http.MethodPost, "http://runnerhub.local:8787/api/v1/github/connect", nil)
	post.AddCookie(&http.Cookie{Name: sessionCookieName, Value: "sid"})
	if _, ok := m.Authenticate(post); ok {
		t.Fatal("mutation without CSRF was authenticated")
	}
	for _, bad := range []string{"cs", "csrf-extra", "CSRF", "x"} {
		post.Header.Set("X-RunnerHub-CSRF", bad)
		if _, ok := m.Authenticate(post); ok {
			t.Fatalf("mutation with invalid CSRF %q was authenticated", bad)
		}
	}
	m.sessions["empty-csrf"] = session{Login: "octouser", Token: "token", CSRF: "", ExpiresAt: time.Now().Add(time.Hour)}
	emptyReq := httptest.NewRequest(http.MethodPost, "http://runnerhub.local:8787/api/v1/github/connect", nil)
	emptyReq.AddCookie(&http.Cookie{Name: sessionCookieName, Value: "empty-csrf"})
	if _, ok := m.Authenticate(emptyReq); ok {
		t.Fatal("mutation with empty stored CSRF was authenticated")
	}
	post.Header.Set("X-RunnerHub-CSRF", "csrf")
	if _, ok := m.Authenticate(post); !ok {
		t.Fatal("mutation with CSRF was rejected")
	}
}

func TestClaimOwnerPersistsSingleGitHubOwner(t *testing.T) {
	dir := t.TempDir()
	m, err := New(Config{ClientID: "Iv1.test", ClientSecret: "secret", AppSlug: "runnerhub-test", PublicURL: "http://runnerhub.local:8787", StateDir: dir, Owner: "octouser"})
	if err != nil {
		t.Fatal(err)
	}
	if err := m.claimOwner("Octouser", 0, ""); err != nil {
		t.Fatal(err)
	}
	if err := m.claimOwner("octouser", 0, ""); err != nil {
		t.Fatalf("same owner case-insensitive rejected: %v", err)
	}
	if err := m.claimOwner("other-user", 0, ""); err == nil {
		t.Fatal("second GitHub owner unexpectedly accepted")
	}
}

func TestPendingOwnerClaimAdmitsOnlyTheSetupBrowser(t *testing.T) {
	dir := t.TempDir()
	m, err := New(Config{ClientID: "Iv1.test", ClientSecret: "secret", AppSlug: "runnerhub-test", PublicURL: "http://runnerhub.local:8787", StateDir: dir})
	if err != nil {
		t.Fatal(err)
	}
	token, rec, err := ownerclaim.New(time.Now())
	if err != nil {
		t.Fatal(err)
	}
	claimPath := filepath.Join(dir, ownerclaim.FileName)
	if err := ownerclaim.Write(claimPath, rec); err != nil {
		t.Fatal(err)
	}
	// A different (or typo'd) account without the setup token cannot own it.
	if err := m.claimOwner("stranger", 0, ""); err == nil {
		t.Fatal("sign-in without the claim token acquired ownership")
	}
	if err := m.claimOwner("stranger", 0, "wrong-token"); err == nil {
		t.Fatal("sign-in with a wrong claim token acquired ownership")
	}
	if _, err := os.Stat(filepath.Join(dir, OwnerFileName)); !os.IsNotExist(err) {
		t.Fatalf("owner file exists after refused claims: %v", err)
	}
	if err := m.claimOwner("operator", 0, token); err != nil {
		t.Fatalf("setup browser could not claim: %v", err)
	}
	if _, err := os.Stat(claimPath); !os.IsNotExist(err) {
		t.Fatal("claim not consumed")
	}
	// Ownership is final; the token (even if replayed) cannot take it over.
	if err := m.claimOwner("stranger", 0, token); err == nil {
		t.Fatal("owner replaced after claim")
	}
}

func TestExpiredOrMalformedOwnerClaimFailsClosed(t *testing.T) {
	dir := t.TempDir()
	m, err := New(Config{ClientID: "Iv1.test", ClientSecret: "secret", AppSlug: "runnerhub-test", PublicURL: "http://runnerhub.local:8787", StateDir: dir})
	if err != nil {
		t.Fatal(err)
	}
	claimPath := filepath.Join(dir, ownerclaim.FileName)
	token, rec, _ := ownerclaim.New(time.Now().Add(-2 * ownerclaim.Window))
	if err := ownerclaim.Write(claimPath, rec); err != nil {
		t.Fatal(err)
	}
	if err := m.claimOwner("operator", 0, token); err == nil {
		t.Fatal("expired claim granted ownership")
	}
	if err := os.WriteFile(claimPath, []byte("garbage"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := m.claimOwner("anyone", 0, ""); err == nil {
		t.Fatal("malformed claim reopened first-come ownership")
	}
}

func TestSessionsPersistAcrossManagerRestart(t *testing.T) {
	dir := t.TempDir()
	cfg := Config{ClientID: "Iv1.test", ClientSecret: "secret", AppSlug: "runnerhub-test", PublicURL: "http://runnerhub.local:8787", StateDir: dir}
	m, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	m.mu.Lock()
	recordOwner(t, m, "octouser")
	m.sessions["sid"] = session{Login: "octouser", Token: "token", CSRF: "csrf", ExpiresAt: time.Now().Add(24 * time.Hour)}
	if err := m.persistSessionsLocked(); err != nil {
		m.mu.Unlock()
		t.Fatal(err)
	}
	m.mu.Unlock()

	info, err := os.Stat(filepath.Join(dir, sessionsFileName))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("sessions file mode=%o want 600", info.Mode().Perm())
	}

	restarted, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodGet, "http://runnerhub.local:8787/api/v1/hosts", nil)
	req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: "sid"})
	if p, ok := restarted.Authenticate(req); !ok || p.Name != "github:octouser" {
		t.Fatalf("persisted session auth=%+v ok=%v", p, ok)
	}
}

func TestExpiredGitHubAccessTokenRefreshesAndPersists(t *testing.T) {
	dir := t.TempDir()
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.Method != http.MethodPost || r.URL.String() != "https://github.com/login/oauth/access_token" {
			return &http.Response{StatusCode: 404, Body: io.NopCloser(strings.NewReader(`{"error":"not found"}`)), Header: make(http.Header), Request: r}, nil
		}
		body := `{"access_token":"new-token","expires_in":28800,"refresh_token":"new-refresh","refresh_token_expires_in":15897600}`
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header), Request: r}, nil
	})}
	cfg := Config{ClientID: "Iv1.test", ClientSecret: "secret", AppSlug: "runnerhub-test", PublicURL: "http://runnerhub.local:8787", StateDir: dir, HTTPClient: client}
	m, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	m.mu.Lock()
	recordOwner(t, m, "octouser")
	m.sessions["sid"] = session{
		Login: "octouser", Token: "old-token", RefreshToken: "old-refresh", CSRF: "csrf",
		ExpiresAt: time.Now().Add(30 * 24 * time.Hour), TokenExpiresAt: time.Now().Add(-time.Minute), RefreshExpiresAt: time.Now().Add(30 * 24 * time.Hour),
	}
	if err := m.persistSessionsLocked(); err != nil {
		m.mu.Unlock()
		t.Fatal(err)
	}
	m.mu.Unlock()

	req := httptest.NewRequest(http.MethodGet, "http://runnerhub.local:8787/api/v1/hosts", nil)
	req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: "sid"})
	if _, ok := m.Authenticate(req); !ok {
		t.Fatal("session was not authenticated after token refresh")
	}
	m.mu.Lock()
	got := m.sessions["sid"]
	m.mu.Unlock()
	if got.Token != "new-token" || got.RefreshToken != "new-refresh" || !got.TokenExpiresAt.After(time.Now()) {
		t.Fatalf("unexpected refreshed session: %+v", got)
	}

	restarted, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	restarted.mu.Lock()
	persisted := restarted.sessions["sid"]
	restarted.mu.Unlock()
	if persisted.Token != "new-token" || persisted.RefreshToken != "new-refresh" {
		t.Fatalf("refreshed credentials were not persisted: %+v", persisted)
	}
}

func TestNonExpiringGitHubTokenHasNoSyntheticEightHourExpiry(t *testing.T) {
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		body := `{"access_token":"non-expiring-token"}`
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header), Request: r}, nil
	})}
	m, err := New(Config{
		ClientID: "Iv1.test", ClientSecret: "secret", AppSlug: "runnerhub-test",
		PublicURL: "http://runnerhub.local:8787", StateDir: t.TempDir(), HTTPClient: client,
	})
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodGet, "http://runnerhub.local:8787/auth/github/callback", nil)
	tokens, err := m.exchangeCode(req, "code")
	if err != nil {
		t.Fatal(err)
	}
	if tokens.AccessToken != "non-expiring-token" || !tokens.AccessExpiresAt.IsZero() {
		t.Fatalf("unexpected non-expiring token metadata: %+v", tokens)
	}
}

// Another success status may carry the tokens, which must not reach the log.
func TestOAuthSuccessBodiesStayOutOfErrors(t *testing.T) {
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		body := `{"access_token":"gho_must-never-appear"}`
		return &http.Response{StatusCode: http.StatusCreated, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header), Request: r}, nil
	})}
	m, err := New(Config{
		ClientID: "Iv1.test", ClientSecret: "secret", AppSlug: "runnerhub-test",
		PublicURL: "http://runnerhub.local:8787", StateDir: t.TempDir(), HTTPClient: client,
	})
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodGet, "http://runnerhub.local:8787/auth/github/callback", nil)
	_, err = m.exchangeCode(req, "code")
	if err == nil || !strings.Contains(err.Error(), "returned 201") || strings.Contains(err.Error(), "must-never-appear") {
		t.Fatalf("err=%v", err)
	}
}

// A proxy may write what it echoes in another form than it was sent in.
func TestOAuthErrorBodiesRedactReencodedSecrets(t *testing.T) {
	const secret = `sec+ret/va=l&u<e"x\y`
	echoed := []string{
		secret,
		`sec%2Bret%2Fva%3Dl%26u%3Ce%22x%5Cy`,     // form
		`sec%2bret%2fva%3dl%26u%3ce%22x%5cy`,     // form, lowercase hex
		`sec+ret%2Fva=l&u%3Ce%22x%5Cy`,           // path
		`sec+ret/va=l\u0026u\u003ce\"x\\y`,       // JSON
		`sec+ret/va=l&u<e\"x\\y`,                 // JSON, <, > and & as they are
		`sec+ret/va=l\\u0026u\\u003ce\\\"x\\\\y`, // JSON twice
		`sec+ret\/va=l&u<e"x\y`,                  // only "/" escaped
		`sec+ret\/va=l&u<e\"x\\y`,                // JSON with "/" escaped
	}
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusBadGateway, Body: io.NopCloser(strings.NewReader(strings.Join(echoed, " "))), Header: make(http.Header), Request: r}, nil
	})}
	m, err := New(Config{
		ClientID: "Iv1.test", ClientSecret: secret, AppSlug: "runnerhub-test",
		PublicURL: "http://runnerhub.local:8787", StateDir: t.TempDir(), HTTPClient: client,
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = m.refreshAccessToken(t.Context(), "ghr_refresh")
	want := "github oauth refresh returned 502: " + strings.TrimSpace(strings.Repeat("[REDACTED] ", len(echoed)))
	if err == nil || err.Error() != want {
		t.Fatalf("err=%v", err)
	}
}

// A visitor chooses the login code, so it must not be able to blow up the text
// or to hide the start of the client secret from the search.
func TestRedactSecretsWithAChosenCode(t *testing.T) {
	const secret = "0123456789abcdef0123456789abcdef"
	page := strings.Repeat("<!DOCTYPE html> ERROR ", 200)
	if got := redactSecrets(page, []string{secret, "E"}); len(got) > 10*len(page) {
		t.Errorf("%d bytes became %d", len(page), len(got))
	}
	got := redactSecrets(`{"client_secret":"`+secret+`"}`, []string{secret, `:"0`})
	if strings.Contains(got, secret[1:]) {
		t.Errorf("part of the secret is left: %s", got)
	}
}

// A proxy in front of GitHub may answer with the request it received.
func TestOAuthErrorBodiesRedactRequestSecrets(t *testing.T) {
	for _, status := range []int{http.StatusOK, http.StatusBadRequest, http.StatusBadGateway} {
		client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			sent, err := io.ReadAll(r.Body)
			if err != nil {
				return nil, err
			}
			body := "bad gateway for " + string(sent)
			if status == http.StatusOK {
				quoted, err := json.Marshal(body)
				if err != nil {
					return nil, err
				}
				body = `{"error":"proxy","error_description":` + string(quoted) + `}`
			}
			return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header), Request: r}, nil
		})}
		m, err := New(Config{
			ClientID: "Iv1.test", ClientSecret: "client+secret/value=", AppSlug: "runnerhub-test",
			PublicURL: "http://runnerhub.local:8787", StateDir: t.TempDir(), HTTPClient: client,
		})
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest(http.MethodGet, "http://runnerhub.local:8787/auth/github/callback", nil)
		_, exchangeErr := m.exchangeCode(req, "one-time+code")
		_, refreshErr := m.refreshAccessToken(t.Context(), "ghr_refresh+token")
		for _, err := range []error{exchangeErr, refreshErr} {
			if err == nil || !strings.Contains(err.Error(), "[REDACTED]") {
				t.Fatalf("status %d: err=%v", status, err)
			}
			// Exchange sends JSON, refresh a form, which escapes + / and =.
			for _, secret := range []string{"client+secret", "client%2Bsecret", "one-time+code", "ghr_refresh"} {
				if strings.Contains(err.Error(), secret) {
					t.Errorf("status %d: %q in %v", status, secret, err)
				}
			}
		}
	}
}

func TestAccessibleInstallationsIncludePersonalAndOrganizationAccounts(t *testing.T) {
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path != "/user/installations" {
			return &http.Response{StatusCode: 404, Body: io.NopCloser(strings.NewReader(`{"error":"not found"}`)), Header: make(http.Header), Request: r}, nil
		}
		body := `{"installations":[{"id":41,"account":{"login":"Octouser","type":"User"}},{"id":42,"account":{"login":"eutelic","type":"Organization"}}]}`
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header), Request: r}, nil
	})}
	m, err := New(Config{
		ClientID: "Iv1.test", ClientSecret: "secret", AppSlug: "runnerhub-test",
		PublicURL: "http://runnerhub.local:8787", APIURL: "https://api.github.test", StateDir: t.TempDir(), HTTPClient: client,
	})
	if err != nil {
		t.Fatal(err)
	}
	recordOwner(t, m, "octouser")
	m.sessions["sid"] = session{Login: "octouser", Token: "user-token", CSRF: "csrf", ExpiresAt: time.Now().Add(time.Hour)}
	req := httptest.NewRequest(http.MethodGet, "http://runnerhub.local:8787/api/v1/github/installations", nil)
	req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: "sid"})
	installations, err := m.AccessibleInstallations(req)
	if err != nil {
		t.Fatal(err)
	}
	if len(installations) != 2 {
		t.Fatalf("installations=%#v", installations)
	}
	if installations[0].Account != "Octouser" || installations[0].AccountType != "User" {
		t.Fatalf("personal installation=%#v", installations[0])
	}
	if installations[1].Account != "eutelic" || installations[1].AccountType != "Organization" {
		t.Fatalf("organization installation=%#v", installations[1])
	}
}

func TestConnectedRepositoriesComeFromAccessibleInstallations(t *testing.T) {
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		body := ""
		switch {
		case r.URL.Path == "/user/installations":
			body = `{"installations":[{"id":42,"permissions":{"actions":"read","metadata":"read"},"account":{"login":"eutelic","type":"Organization"}}]}`
		case r.URL.Path == "/user/installations/42/repositories":
			body = `{"repositories":[{"id":7,"full_name":"eutelic/runnerhub","private":true,"default_branch":"main"}]}`
		default:
			return &http.Response{StatusCode: 404, Body: io.NopCloser(strings.NewReader(`{"error":"not found"}`)), Header: make(http.Header), Request: r}, nil
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header), Request: r}, nil
	})}
	m, err := New(Config{
		ClientID: "Iv1.test", ClientSecret: "secret", AppSlug: "runnerhub-test",
		PublicURL: "http://runnerhub.local:8787", APIURL: "https://api.github.test", StateDir: t.TempDir(), HTTPClient: client,
	})
	if err != nil {
		t.Fatal(err)
	}
	recordOwner(t, m, "octouser")
	m.sessions["sid"] = session{Login: "octouser", Token: "user-token", CSRF: "csrf", ExpiresAt: time.Now().Add(time.Hour)}
	req := httptest.NewRequest(http.MethodGet, "http://runnerhub.local:8787/api/v1/github/connected-repositories", nil)
	req = req.WithContext(context.Background())
	req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: "sid"})
	repos, err := m.ConnectedRepositories(req)
	if err != nil {
		t.Fatal(err)
	}
	if len(repos) != 1 || repos[0].FullName != "eutelic/runnerhub" || repos[0].InstallationID != 42 || repos[0].Account != "eutelic" || repos[0].AccountType != "Organization" || !repos[0].Private || !repos[0].PermissionsKnown || repos[0].ActionsPermission != "read" {
		t.Fatalf("unexpected repositories: %#v", repos)
	}
}

func TestDiscoveryCacheSharesInstallationsAcrossDashboardRequests(t *testing.T) {
	installationCalls := 0
	repositoryCalls := 0
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		body := ""
		switch {
		case r.URL.Path == "/user/installations":
			installationCalls++
			body = `{"installations":[{"id":42,"account":{"login":"eutelic","type":"Organization"}}]}`
		case r.URL.Path == "/user/installations/42/repositories":
			repositoryCalls++
			body = `{"repositories":[{"id":7,"full_name":"eutelic/runnerhub","private":true,"default_branch":"main"}]}`
		default:
			return &http.Response{StatusCode: 404, Body: io.NopCloser(strings.NewReader(`{"error":"not found"}`)), Header: make(http.Header), Request: r}, nil
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header), Request: r}, nil
	})}
	m, err := New(Config{
		ClientID: "Iv1.test", ClientSecret: "secret", AppSlug: "runnerhub-test",
		PublicURL: "http://runnerhub.local:8787", APIURL: "https://api.github.test", StateDir: t.TempDir(), HTTPClient: client,
	})
	if err != nil {
		t.Fatal(err)
	}
	recordOwner(t, m, "octouser")
	m.sessions["sid"] = session{Login: "octouser", Token: "user-token", CSRF: "csrf", ExpiresAt: time.Now().Add(time.Hour)}
	req := httptest.NewRequest(http.MethodGet, "http://runnerhub.local:8787/api/v1/github/installations", nil)
	req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: "sid"})

	if _, err := m.AccessibleInstallations(req); err != nil {
		t.Fatal(err)
	}
	if _, err := m.ConnectedRepositories(req); err != nil {
		t.Fatal(err)
	}
	if _, err := m.AccessibleInstallations(req); err != nil {
		t.Fatal(err)
	}
	if _, err := m.ConnectedRepositories(req); err != nil {
		t.Fatal(err)
	}

	if installationCalls != 1 {
		t.Fatalf("installation API calls=%d, want 1", installationCalls)
	}
	if repositoryCalls != 1 {
		t.Fatalf("repository API calls=%d, want 1", repositoryCalls)
	}
}
