package githubrunner

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/core"
)

func TestListRunnerReleases(t *testing.T) {
	status, body := http.StatusOK, `[
		{"tag_name":"v2.339.1","published_at":"2026-12-16T10:00:00Z"},
		{"tag_name":"v2.340.0","published_at":"2026-12-20T10:00:00Z","prerelease":true},
		{"tag_name":"v2.341.0","draft":true,"published_at":null},
		{"tag_name":"v2.339.0","published_at":"2026-12-10T10:00:00Z"}]`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			t.Error("a public list was requested with credentials")
		}
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	defer server.Close()
	got, err := ListRunnerReleases(t.Context(), server.Client(), server.URL)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].Version != "v2.339.1" || got[1].Version != "v2.339.0" ||
		!got[0].PublishedAt.Equal(time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)) {
		t.Fatalf("releases=%+v", got)
	}
	for _, bad := range []struct {
		status int
		body   string
	}{{http.StatusForbidden, `[]`}, {http.StatusOK, `{"message":"no"}`}} {
		status, body = bad.status, bad.body
		if _, err := ListRunnerReleases(t.Context(), server.Client(), server.URL); err == nil {
			t.Errorf("status %d body %s: no error", status, body)
		}
	}
}

func TestRunnerEndOfLife(t *testing.T) {
	bodies := map[string]string{
		"/repos/acme/app/actions/runners/deprecations/2.337.0": `{"runner_version":"2.337.0","registration_deprecates_at":"2026-12-25T15:32:22Z","runtime_deprecates_at":"2026-12-28T00:00:00Z"}`,
		"/orgs/acme/actions/runners/deprecations/2.339.1":      `{"runner_version":"2.339.1","registration_deprecates_at":null,"runtime_deprecates_at":null}`,
		"/orgs/acme/actions/runners/deprecations/2.338.0":      `{"runner_version":"2.337.0"}`,
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, ok := bodies[r.URL.Path]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = w.Write([]byte(body))
	}))
	defer server.Close()
	backend, err := NewHTTPBackendWithBaseURL(server.Client(), staticTokenSource("token"), server.URL)
	if err != nil {
		t.Fatal(err)
	}
	repo := core.GitHubScope{Kind: core.ScopeRepository, Owner: "acme", Repository: "app"}
	org := core.GitHubScope{Kind: core.ScopeOrganization, Owner: "acme"}
	if got, err := backend.RunnerEndOfLife(t.Context(), repo, "2.337.0"); err != nil || !got.Equal(time.Date(2026, 12, 25, 15, 32, 22, 0, time.UTC)) {
		t.Fatalf("got %v %v, want the earlier date", got, err)
	}
	if got, err := backend.RunnerEndOfLife(t.Context(), org, "2.339.1"); err != nil || !got.IsZero() {
		t.Fatalf("got %v %v, want no date", got, err)
	}
	if _, err := backend.RunnerEndOfLife(t.Context(), org, "2.338.0"); err == nil {
		t.Fatal("accepted another version's schedule")
	}
	if _, err := backend.RunnerEndOfLife(t.Context(), repo, "9.9.9"); err == nil {
		t.Fatal("accepted a missing schedule")
	}
}
