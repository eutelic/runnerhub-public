package githubrunner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/eutelic/runnerhub/internal/core"
)

// versionedGitHub is an Enterprise Server that accepts only some API versions.
type versionedGitHub struct {
	*httptest.Server
	mu        sync.Mutex
	supported []string
	status    int               // of a refusal; 0 means 400
	quiet     bool              // refuse without naming the header
	answers   map[string]string // "METHOD path" to a body that replaces the default
	refused   int
	lists     int
	served    []string // "METHOD path version" of each request carried out
	jitBody   string
}

var versionTestScope = core.GitHubScope{Kind: core.ScopeRepository, Owner: "acme", Repository: "app"}

func newVersionedGitHub(t *testing.T, supported ...string) *versionedGitHub {
	t.Helper()
	g := &versionedGitHub{supported: supported, answers: map[string]string{}}
	g.Server = httptest.NewServer(g)
	t.Cleanup(g.Close)
	return g
}

func (g *versionedGitHub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	defer g.mu.Unlock()
	path := strings.TrimPrefix(r.URL.Path, "/api/v3")
	if path == "/versions" {
		g.lists++
		_ = json.NewEncoder(w).Encode(g.supported)
		return
	}
	version := r.Header.Get("X-GitHub-Api-Version")
	if !slices.Contains(g.supported, version) {
		g.refused++
		if g.status == 0 {
			g.status = http.StatusBadRequest
		}
		w.WriteHeader(g.status)
		if g.quiet {
			fmt.Fprint(w, `{"message":"Gone"}`)
			return
		}
		// The answer of api.github.com on 2026-12-26.
		fmt.Fprintf(w, `{"message":"Bad Request","errors":"The version you specified in the \"X-GitHub-API-Version\" request header, \"%s\", is not a supported version."}`, version)
		return
	}
	call := r.Method + " " + path
	g.served = append(g.served, call+" "+version)
	if body, ok := g.answers[call]; ok {
		fmt.Fprint(w, body)
		return
	}
	switch call {
	case "GET /apps/runnerhub":
		fmt.Fprint(w, `{"id":7,"client_id":"Iv1.test","slug":"runnerhub"}`)
	case "GET /repos/acme/app/installation":
		fmt.Fprint(w, `{"id":42}`)
	case "POST /app/installations/42/access_tokens":
		w.WriteHeader(http.StatusCreated)
		fmt.Fprint(w, `{"token":"t0ken","expires_at":"2099-01-01T00:00:00Z"}`)
	case "POST /repos/acme/app/actions/runners/generate-jitconfig":
		body, _ := io.ReadAll(r.Body)
		g.jitBody = string(body)
		w.WriteHeader(http.StatusCreated)
		fmt.Fprint(w, `{"runner":{"id":5,"name":"r"},"encoded_jit_config":"jit"}`)
	case "POST /repos/acme/app/actions/runs/9/cancel":
		w.WriteHeader(http.StatusAccepted)
	case "GET /repos/acme/app":
		fmt.Fprint(w, `{"id":1,"full_name":"acme/app","private":true,"visibility":"private"}`)
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func (g *versionedGitHub) set(change func()) {
	g.mu.Lock()
	defer g.mu.Unlock()
	change()
}

func (g *versionedGitHub) clients(t *testing.T) (*HTTPBackend, *HTTPCatalog, *GitHubAppTokenSource) {
	t.Helper()
	base := g.URL + "/api/v3"
	tokens, err := NewGitHubAppTokenSource(GitHubAppConfig{Issuer: "Iv1.test", AppSlug: "runnerhub", PrivateKeyPEM: testPrivateKeyPEM(t), BaseURL: base})
	if err != nil {
		t.Fatal(err)
	}
	backend, err := NewHTTPBackendWithBaseURL(nil, tokens, base)
	if err != nil {
		t.Fatal(err)
	}
	catalog, err := NewHTTPCatalog(nil, tokens, base)
	if err != nil {
		t.Fatal(err)
	}
	return backend, catalog, tokens
}

func createTestJIT(b *HTTPBackend) error {
	_, err := b.GenerateJITConfig(context.Background(), JITConfigRequest{Scope: versionTestScope, RunnerName: "r", RunnerGroupID: 1, Labels: []string{"runnerhub"}})
	return err
}

func TestOlderAPIVersionServer(t *testing.T) {
	for name, setup := range map[string]func(*versionedGitHub){
		"named in a 400":        func(*versionedGitHub) {},
		"only in /versions 410": func(g *versionedGitHub) { g.status, g.quiet = http.StatusGone, true },
	} {
		t.Run(name, func(t *testing.T) {
			g := newVersionedGitHub(t, olderAPIVersion)
			setup(g)
			backend, catalog, _ := g.clients(t)
			for range 2 {
				if err := createTestJIT(backend); err != nil {
					t.Fatal(err)
				}
				if err := backend.CancelWorkflowRun(context.Background(), versionTestScope, 9); err != nil {
					t.Fatal(err)
				}
				if _, err := catalog.GetRepository(context.Background(), "acme", "app"); err != nil {
					t.Fatal(err)
				}
			}
			// Each client learns the version from its first request only.
			if g.refused != 3 {
				t.Errorf("%d refused requests, want one per client", g.refused)
			}
			counts := map[string]int{}
			for _, call := range g.served {
				counts[call]++
			}
			for call, want := range map[string]int{
				"POST /repos/acme/app/actions/runners/generate-jitconfig " + olderAPIVersion: 2,
				"POST /repos/acme/app/actions/runs/9/cancel " + olderAPIVersion:              2,
			} {
				if counts[call] != want {
					t.Errorf("%s carried out %d times, want %d", call, counts[call], want)
				}
			}
			if !strings.Contains(g.jitBody, `"name":"r"`) {
				t.Errorf("the repeated request lost its body: %q", g.jitBody)
			}
		})
	}
}

func TestNewerAPIVersionIsPreferred(t *testing.T) {
	g := newVersionedGitHub(t, defaultAPIVersion, olderAPIVersion)
	backend, _, _ := g.clients(t)
	if err := createTestJIT(backend); err != nil {
		t.Fatal(err)
	}
	if g.refused != 0 || g.lists != 0 {
		t.Errorf("refused=%d lists=%d, want no extra requests", g.refused, g.lists)
	}
	for _, call := range g.served {
		if !strings.HasSuffix(call, " "+defaultAPIVersion) {
			t.Errorf("sent %s", call)
		}
	}
}

func TestAPIVersionFollowsServerUpgrade(t *testing.T) {
	g := newVersionedGitHub(t, olderAPIVersion)
	backend, _, _ := g.clients(t)
	for _, supported := range []string{olderAPIVersion, defaultAPIVersion, olderAPIVersion} {
		g.set(func() { g.supported = []string{supported} })
		if err := createTestJIT(backend); err != nil {
			t.Fatalf("server with %s: %v", supported, err)
		}
	}
}

func TestUnsupportedAPIVersionsAreExplained(t *testing.T) {
	g := newVersionedGitHub(t, "2030-01-01")
	backend, catalog, tokens := g.clients(t)
	ctx := context.Background()
	host := strings.TrimPrefix(g.URL, "http://")
	_, queueErr := backend.LiveQueue(ctx, versionTestScope)
	_, repoErr := catalog.GetRepository(ctx, "acme", "app")
	_, tokenErr := tokens.RepositoryActionsReadToken(ctx, 42, 1)
	cancelErr := backend.CancelWorkflowRun(ctx, versionTestScope, 9)
	// With a token, the refusal comes from the request itself.
	static, err := NewHTTPBackendWithBaseURL(nil, writeTokens{}, g.URL)
	if err != nil {
		t.Fatal(err)
	}
	sentErr := static.CancelWorkflowRun(ctx, versionTestScope, 9)
	for name, err := range map[string]error{
		"jit": createTestJIT(backend), "queue": queueErr, "repository": repoErr, "token": tokenErr,
		"cancel": cancelErr, "cancel sent": sentErr,
		"live queue read":    static.liveQueueGET(ctx, "t", "/x", nil),
		"installation check": backend.CheckInstallationActionsRead(ctx, versionTestScope, 42),
		"organization check": tokens.checkOrganizationInstallation(ctx, core.GitHubScope{Kind: core.ScopeOrganization, Owner: "acme"}, 42),
	} {
		if err == nil || !strings.Contains(err.Error(), "the GitHub server "+host+" does not support") || !strings.Contains(err.Error(), "Enterprise Server 3.19 or later") {
			t.Errorf("%s: %v", name, err)
		}
	}
	for _, err := range []error{repoErr, sentErr} {
		if got := PublicFailure(err); !strings.Contains(got, "none of the REST API versions") || strings.Contains(got, host) {
			t.Errorf("public reason: %q", got)
		}
	}
	for _, err := range []error{cancelErr, sentErr} {
		var rejected *RunActionRejected
		if !errors.As(err, &rejected) {
			t.Errorf("a refused cancel must count as not performed: %v", err)
		}
	}
	if len(g.served) != 0 {
		t.Errorf("carried out %v", g.served)
	}
}

type writeTokens struct{}

func (writeTokens) Token(context.Context, core.GitHubScope) (string, error) { return "t", nil }
func (writeTokens) ActionsWriteToken(context.Context, core.GitHubScope) (string, error) {
	return "t", nil
}

// Another 400 may follow a request that means something else, so it is not
// repeated and keeps GitHub's reason.
func TestOrdinaryRefusalIsNotRepeated(t *testing.T) {
	posts := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/versions" {
			fmt.Fprintf(w, `[%q,%q]`, defaultAPIVersion, olderAPIVersion)
			return
		}
		posts++
		w.WriteHeader(http.StatusBadRequest)
		fmt.Fprint(w, `{"message":"Invalid label"}`)
	}))
	defer server.Close()
	backend, err := NewHTTPBackendWithBaseURL(nil, staticTokenSource("t"), server.URL)
	if err != nil {
		t.Fatal(err)
	}
	if err := createTestJIT(backend); err == nil || !strings.Contains(err.Error(), "Invalid label") {
		t.Errorf("err=%v", err)
	}
	if posts != 1 {
		t.Errorf("sent %d times, want 1", posts)
	}
}

func TestOlderAPIVersionStillFailsClosed(t *testing.T) {
	g := newVersionedGitHub(t, olderAPIVersion)
	_, catalog, _ := g.clients(t)
	g.set(func() { g.answers["GET /repos/acme/app"] = `{"id":1,"full_name":"acme/app","private":true}` })
	if _, err := catalog.GetRepository(context.Background(), "acme", "app"); err == nil {
		t.Error("a repository without a visibility was accepted")
	}
}

func TestGitHubComClientIsUnchanged(t *testing.T) {
	client := &http.Client{}
	if withAPIVersions(client, &url.URL{Scheme: "https", Host: "api.github.com"}) != client {
		t.Error("the github.com client was replaced")
	}
}
