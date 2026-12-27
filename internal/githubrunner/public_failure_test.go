package githubrunner

import (
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/publicerr"
)

func TestPublicFailureNamesTheCause(t *testing.T) {
	scope := core.GitHubScope{Kind: core.ScopeRepository, Owner: "acme", Repository: "app"}
	for _, tc := range []struct {
		name, body, header, reason string
		status                     int
		workflows                  bool
	}{
		{name: "rejected key", status: 401, reason: "check the GitHub App's ID and private key"},
		{name: "denied", status: 403, reason: "Actions-read permission"},
		{name: "403 rate limit header", status: 403, header: "Retry-After", reason: "rate limiting RunnerHub (HTTP 403)"},
		{name: "403 rate limit text", status: 403, body: "You have exceeded a secondary rate limit", reason: "rate limiting RunnerHub (HTTP 403)"},
		{name: "server error", status: 502, reason: "HTTP 502"},
		{name: "too many workflows", status: 200, workflows: true, reason: "enter the publishing workflow's file name"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if tc.header != "" {
					w.Header().Set(tc.header, "60")
				}
				w.WriteHeader(tc.status)
				if tc.workflows {
					fmt.Fprintf(w, `{"total_count":5000,"workflows":[%s{}]}`, strings.Repeat("{},", workflowListPageSize-1))
					return
				}
				fmt.Fprintf(w, `{"message":"%s from 10.9.8.7 /run/private"}`, tc.body)
			}))
			defer server.Close()
			backend, err := NewHTTPBackendWithBaseURL(nil, staticTokenSource("x"), server.URL)
			if err != nil {
				t.Fatal(err)
			}
			_, err = backend.ListPublicationWorkflows(t.Context(), scope)
			if err == nil {
				t.Fatal("no error")
			}
			for _, text := range []string{PublicFailure(err), publicerr.Describe(fmt.Errorf("check acme/app: %w", err))} {
				if !strings.Contains(text, tc.reason) || strings.Contains(text, "10.9.8.7") || strings.Contains(text, "/run/private") {
					t.Errorf("got %q, want %q", text, tc.reason)
				}
			}
		})
	}
}

func TestTokenErrorKeepsItsCause(t *testing.T) {
	err := fmt.Errorf("check: %w", &tokenError{&fs.PathError{Op: "open", Path: "/run/private/app.pem", Err: fs.ErrPermission}})
	if !errors.Is(err, errTokenUnavailable) || !errors.Is(err, fs.ErrPermission) || !TransientReadError(err) {
		t.Fatal("cause lost")
	}
	if got := publicerr.Describe(err); !strings.Contains(got, "check the App's credentials") || strings.Contains(got, "/run") {
		t.Fatalf("got %q", got)
	}
}

// A refusal names the permission that the request needs.
func TestPublicFailureFitsTheOperation(t *testing.T) {
	const missing = `{"message":"Resource not accessible by integration"}`
	cancel := func(b *HTTPBackend) error { return b.CancelWorkflowRun(t.Context(), queueScope, 7) }
	rerun := func(b *HTTPBackend) error { return b.RerunWorkflowJob(t.Context(), queueScope, 7) }
	read := func(b *HTTPBackend) error {
		b.tokens = staticTokenSource("x")
		_, err := b.GetRepositoryFile(t.Context(), queueScope, ".github/workflows/ci.yml", "main")
		return err
	}
	for name, tc := range map[string]struct {
		call          func(*HTTPBackend) error
		token, status int
		body, want    string
	}{
		"cancel without permission": {cancel, 201, 403, missing, "give the GitHub App the Actions write permission"},
		"cancel finished run":       {cancel, 201, 409, "", "may already have finished"},
		"re-run without permission": {rerun, 201, 403, missing, "give the GitHub App the Actions write permission"},
		"re-run old run":            {rerun, 201, 403, `{"message":"created over a month ago"}`, "too old to re-run"},
		"re-run conflict":           {rerun, 201, 409, "", "still active (HTTP 409)"},
		"token refused":             {rerun, 422, 200, "", "give the GitHub App the Actions write permission"},
		"rate limit":                {rerun, 201, 403, `{"message":"secondary rate limit"}`, "rate limiting RunnerHub"},
		"large file":                {read, 201, 403, `{"errors":[{"code":"too_large"}]}`, "too large for GitHub to return"},
		"workflow file":             {read, 201, 403, missing, "Contents read permission"},
	} {
		t.Run(name, func(t *testing.T) {
			err := tc.call(writeBackend(t, tc.token, func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.status)
				fmt.Fprint(w, tc.body)
			}))
			if err == nil {
				t.Fatal("no error")
			}
			if got := publicerr.Describe(err); !strings.Contains(got, tc.want) || strings.Contains(got, "Actions-read") {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}
