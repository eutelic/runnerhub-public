package githubrunner

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/core"
)

type failingTokenSource struct{ err error }

func (s failingTokenSource) Token(context.Context, core.GitHubScope) (string, error) {
	return "", s.err
}

var testRepository = core.GitHubScope{Kind: core.ScopeRepository, Owner: "Acme", Repository: "app"}

// The same status is permanent for the file itself, but not for the token.
func TestTransientReadErrorSeparatesTokenAndResourceStatus(t *testing.T) {
	read := func(status int, tokens TokenSource) error {
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(status) }))
		defer s.Close()
		b, err := NewHTTPBackendWithBaseURL(s.Client(), tokens, s.URL)
		if err != nil {
			t.Fatal(err)
		}
		_, err = b.GetRepositoryFile(t.Context(), testRepository, "a.yml", "sha")
		return err
	}
	for status, retried := range map[int]bool{
		400: false, 401: true, 403: true, 404: false, 408: true, 409: false, 410: false, 422: false, 429: true, 500: true, 503: true,
	} {
		if err := read(status, staticTokenSource("token")); err == nil || TransientReadError(err) != retried || TokenUnavailable(err) {
			t.Errorf("file status %d: err = %v, want retried %t", status, err, retried)
		}
		err := read(200, failingTokenSource{&appHTTPError{status: status, message: "too_large"}})
		if !TransientReadError(err) || !TokenUnavailable(err) || errors.Is(err, ErrNotFound) {
			t.Errorf("token status %d is not retried: %v", status, err)
		}
	}
	if err := read(200, staticTokenSource(" ")); !TransientReadError(err) {
		t.Errorf("empty token is not retried: %v", err)
	}
}

func TestHTTPBackendTracksRateLimitPerAccount(t *testing.T) {
	headers := map[string]string{}
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		for k, v := range headers {
			w.Header().Set(k, v)
		}
		http.NotFound(w, nil)
	}))
	defer s.Close()
	b, err := NewHTTPBackendWithBaseURL(s.Client(), staticTokenSource("token"), s.URL)
	if err != nil {
		t.Fatal(err)
	}
	reset := time.Now().Add(time.Hour).Unix()
	set := func(resource, remaining string, reset int64) {
		headers = map[string]string{"X-RateLimit-Resource": resource, "X-RateLimit-Limit": "5000",
			"X-RateLimit-Remaining": remaining, "X-RateLimit-Reset": fmt.Sprint(reset)}
		_, _ = b.GetRepositoryFile(t.Context(), testRepository, "a.yml", "sha")
	}
	if _, known := b.RateLimit(testRepository); known {
		t.Fatal("quota known before any request")
	}
	set("core", "1200", reset)
	set("actions_runner_registration", "3", reset)
	set("core", "bad", reset)
	got, known := b.RateLimit(core.GitHubScope{Kind: core.ScopeOrganization, Owner: "acme"})
	if !known || got.Limit != 5000 || got.Remaining != 1200 || got.ResetAt.Unix() != reset {
		t.Fatalf("quota = %+v, known = %t", got, known)
	}
	if _, known := b.RateLimit(core.GitHubScope{Owner: "other"}); known {
		t.Fatal("quota leaked to another account")
	}
	b.quotas.limits["acme"] = RateLimit{Limit: 5000, ResetAt: time.Now().Add(-time.Second)}
	if _, known := b.RateLimit(testRepository); known {
		t.Fatal("quota of an ended window is still used")
	}
}

type recordingTokenSource struct{ scopes []core.GitHubScope }

func (s *recordingTokenSource) Token(_ context.Context, scope core.GitHubScope) (string, error) {
	s.scopes = append(s.scopes, scope)
	return "token", nil
}

func TestGetSharedRepositoryFileUsesCallerToken(t *testing.T) {
	status, headers := 200, map[string]string{}
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/repos/tools/ci/contents/test/action.yml" || r.URL.Query().Get("ref") != "sha" {
			t.Errorf("request %s", r.URL)
		}
		for k, v := range headers {
			w.Header().Set(k, v)
		}
		w.WriteHeader(status)
		fmt.Fprint(w, `{"type":"file","sha":"blob","encoding":"base64","content":"eA=="}`)
	}))
	defer s.Close()
	tokens := &recordingTokenSource{}
	b, err := NewHTTPBackendWithBaseURL(s.Client(), tokens, s.URL)
	if err != nil {
		t.Fatal(err)
	}
	target := core.GitHubScope{Kind: core.ScopeRepository, Owner: "tools", Repository: "ci"}
	file, err := b.GetSharedRepositoryFile(t.Context(), testRepository, target, "test/action.yml", "sha")
	if err != nil || string(file.Content) != "x" || len(tokens.scopes) != 1 || tokens.scopes[0] != testRepository {
		t.Fatalf("file = %+v, scopes = %+v, err = %v", file, tokens.scopes, err)
	}
	status = 403
	if _, err := b.GetSharedRepositoryFile(t.Context(), testRepository, target, "test/action.yml", "sha"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("denied file of another repository: %v", err)
	}
	headers["Retry-After"] = "60"
	if _, err := b.GetSharedRepositoryFile(t.Context(), testRepository, target, "test/action.yml", "sha"); errors.Is(err, ErrNotFound) || RateLimitRetryAt(err).IsZero() {
		t.Fatalf("rate limit reported as missing: %v", err)
	}
}
