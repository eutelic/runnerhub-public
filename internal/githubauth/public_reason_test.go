package githubauth

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/eutelic/runnerhub/internal/publicerr"
)

// The owner needs the route in these texts to recover.
func TestOwnershipErrorsNameTheRecoveryRoute(t *testing.T) {
	empty, dir := newOwnershipManager(t, Config{})
	if err := os.WriteFile(filepath.Join(dir, OwnerFileName), []byte("\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	lost, _ := newOwnershipManager(t, Config{BindingDir: t.TempDir(), RequireBinding: true})
	for name, m := range map[string]*Manager{"empty owner file": empty, "missing claim": lost} {
		state, binding := beginLogin(t, m)
		texts := map[string]*httptest.ResponseRecorder{"sign-in": callbackFrom(m, state, binding)}
		texts["confirmation"] = confirmFrom(m, "fixture", testOrigin, pendingConfirmation(t, m, "operator"))
		for step, rec := range texts {
			if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "at /auth/github/claim") {
				t.Errorf("%s, %s: %d %s", name, step, rec.Code, rec.Body)
			}
		}
	}
}

type refusingTransport struct{}

func (refusingTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	return &http.Response{StatusCode: 400, Header: http.Header{}, Request: r, Body: io.NopCloser(strings.NewReader("from 10.9.8.7 at /run/private"))}, nil
}

func TestSignInErrorsHideGitHubsAnswer(t *testing.T) {
	request, err := http.NewRequest(http.MethodPost, "https://github.com/login/oauth/access_token", nil)
	if err != nil {
		t.Fatal(err)
	}
	_, refused := (&Manager{http: &http.Client{Transport: refusingTransport{}}}).doOAuthTokenRequest(request, "refresh")
	for reason, err := range map[string]error{
		"sign in again":           &githubAPIError{StatusCode: 401, Message: "from 10.9.8.7 at /run/private"},
		"installation and perm":   &githubAPIError{StatusCode: 403, Message: "from 10.9.8.7 at /run/private"},
		"rate limiting RunnerHub": &githubAPIError{StatusCode: 429, Message: "from 10.9.8.7 at /run/private"},
		"(HTTP 400)":              refused,
	} {
		got := publicerr.Describe(fmt.Errorf("list repositories: %w", err))
		if !strings.HasPrefix(got, "list repositories: ") || !strings.Contains(got, reason) || strings.Contains(got, "10.9.8.7") || strings.Contains(got, "/run/private") {
			t.Errorf("got %q, want %q", got, reason)
		}
	}
}
