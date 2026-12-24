package githubrunner

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/eutelic/runnerhub/internal/core"
)

func TestResolveInstallationReplacesStaleIDAndTokens(t *testing.T) {
	id, suspended, tokens := 7, "null", 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/acme/app/installation":
			if id == 0 {
				http.Error(w, "{}", http.StatusNotFound)
				return
			}
			fmt.Fprintf(w, `{"id":%d,"suspended_at":%s}`, id, suspended)
		case fmt.Sprintf("/app/installations/%d/access_tokens", id):
			tokens++
			w.WriteHeader(http.StatusCreated)
			fmt.Fprintf(w, `{"token":"token-%d-%d","expires_at":"2099-01-01T00:00:00Z"}`, id, tokens)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	source, err := NewGitHubAppTokenSource(GitHubAppConfig{Issuer: "1", PrivateKeyPEM: testPrivateKeyPEM(t), BaseURL: server.URL, HTTPClient: server.Client()})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	scope := core.GitHubScope{Kind: core.ScopeRepository, Owner: "acme", Repository: "app"}
	token := func(want string) {
		t.Helper()
		if got, err := source.Token(ctx, scope); err != nil || got != want {
			t.Fatalf("token=%q err=%v, want %q", got, err, want)
		}
	}
	resolve := func(want int64) {
		t.Helper()
		if got, err := source.ResolveInstallation(ctx, scope); got != want || (err == nil) != (want > 0) {
			t.Fatalf("installation=%d err=%v, want %d", got, err, want)
		}
	}
	token("token-7-1")
	resolve(7)
	token("token-7-1") // An unchanged installation keeps its token.
	id = 8             // The App was reinstalled.
	resolve(8)
	token("token-8-2")
	suspended = `"2026-12-01T00:00:00Z"`
	resolve(0)
	id = 0
	resolve(0)
	if _, err := source.ResolveInstallation(ctx, core.GitHubScope{Kind: core.ScopeOrganization, Owner: "acme"}); err == nil {
		t.Fatal("organization installations must be reconnected explicitly")
	}
}

// Requests that started before the App was reinstalled finish afterwards and
// must not restore the old installation or its token.
func TestInFlightRequestsCannotRestoreOldInstallation(t *testing.T) {
	for _, blocked := range []string{"/repos/acme/app/installation", "/app/installations/7/access_tokens"} {
		t.Run(blocked, func(t *testing.T) {
			var id atomic.Int64
			var held atomic.Bool
			id.Store(7)
			entered, release := make(chan struct{}), make(chan struct{})
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				current := id.Load()
				if r.URL.Path == blocked && !held.Swap(true) {
					close(entered)
					<-release
				}
				if r.URL.Path == "/repos/acme/app/installation" {
					fmt.Fprintf(w, `{"id":%d}`, current)
					return
				}
				w.WriteHeader(http.StatusCreated)
				fmt.Fprintf(w, `{"token":%q,"expires_at":"2099-01-01T00:00:00Z"}`, r.URL.Path)
			}))
			defer server.Close()
			source, err := NewGitHubAppTokenSource(GitHubAppConfig{Issuer: "1", PrivateKeyPEM: testPrivateKeyPEM(t), BaseURL: server.URL, HTTPClient: server.Client()})
			if err != nil {
				t.Fatal(err)
			}
			scope := core.GitHubScope{Kind: core.ScopeRepository, Owner: "acme", Repository: "app"}
			const want = "/app/installations/8/access_tokens"
			result := make(chan string, 1)
			go func() {
				token, err := source.ActionsReadToken(context.Background(), scope)
				result <- fmt.Sprint(token, err)
			}()
			<-entered
			id.Store(8)
			if got, err := source.ResolveInstallation(t.Context(), scope); got != 8 || err != nil {
				t.Fatalf("installation=%d err=%v", got, err)
			}
			close(release)
			if got := <-result; got != want+"<nil>" {
				t.Fatalf("in-flight request returned %q", got)
			}
			if got, err := source.ActionsReadToken(t.Context(), scope); got != want || err != nil {
				t.Fatalf("cached token=%q err=%v", got, err)
			}
		})
	}
}

// Two cold lookups race; the older answer arrives last, after recovery has
// already confirmed the newer one.
func TestLateColdLookupCannotReplaceNewerInstallation(t *testing.T) {
	var lookups atomic.Int64
	entered, release := make(chan struct{}), make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/repos/acme/app/installation" {
			if lookups.Add(1) == 1 {
				close(entered)
				<-release
				fmt.Fprint(w, `{"id":7}`)
				return
			}
			fmt.Fprint(w, `{"id":8}`)
			return
		}
		w.WriteHeader(http.StatusCreated)
		fmt.Fprintf(w, `{"token":%q,"expires_at":"2099-01-01T00:00:00Z"}`, r.URL.Path)
	}))
	defer server.Close()
	source, err := NewGitHubAppTokenSource(GitHubAppConfig{Issuer: "1", PrivateKeyPEM: testPrivateKeyPEM(t), BaseURL: server.URL, HTTPClient: server.Client()})
	if err != nil {
		t.Fatal(err)
	}
	scope := core.GitHubScope{Kind: core.ScopeRepository, Owner: "acme", Repository: "app"}
	const want = "/app/installations/8/access_tokens"
	late := make(chan string, 1)
	go func() {
		token, err := source.Token(context.Background(), scope)
		late <- fmt.Sprint(token, err)
	}()
	<-entered
	if got, err := source.ActionsReadToken(t.Context(), scope); got != want || err != nil {
		t.Fatalf("token=%q err=%v", got, err)
	}
	if got, err := source.ResolveInstallation(t.Context(), scope); got != 8 || err != nil {
		t.Fatalf("installation=%d err=%v", got, err)
	}
	close(release)
	if got := <-late; got != want+"<nil>" {
		t.Fatalf("late lookup returned %q", got)
	}
	if got, err := source.Token(t.Context(), scope); got != want || err != nil {
		t.Fatalf("cached token=%q err=%v", got, err)
	}
}

func TestResolveInstallationDropsActionsWriteTokenOfOldInstallation(t *testing.T) {
	id := 7
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/acme/app/installation":
			fmt.Fprintf(w, `{"id":%d,"suspended_at":null}`, id)
		case fmt.Sprintf("/app/installations/%d/access_tokens", id):
			w.WriteHeader(http.StatusCreated)
			fmt.Fprintf(w, `{"token":"write-token-%d","expires_at":"2099-01-01T00:00:00Z"}`, id)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	source, err := NewGitHubAppTokenSource(GitHubAppConfig{Issuer: "1", PrivateKeyPEM: testPrivateKeyPEM(t), BaseURL: server.URL, HTTPClient: server.Client()})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	scope := core.GitHubScope{Kind: core.ScopeRepository, Owner: "acme", Repository: "app"}
	if got, err := source.ActionsWriteToken(ctx, scope); err != nil || got != "write-token-7" {
		t.Fatalf("token=%q err=%v", got, err)
	}
	id = 8 // The App was reinstalled.
	if got, err := source.ResolveInstallation(ctx, scope); got != 8 || err != nil {
		t.Fatalf("installation=%d err=%v", got, err)
	}
	if got, err := source.ActionsWriteToken(ctx, scope); err != nil || got != "write-token-8" {
		t.Fatalf("token after reinstall=%q err=%v, want the new installation's", got, err)
	}
}
