package githubrunner

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/core"
)

type scopeTokens struct{ asked []core.GitHubScope }

func (s *scopeTokens) Token(_ context.Context, scope core.GitHubScope) (string, error) {
	s.asked = append(s.asked, scope)
	return "token", nil
}

func TestResolveRepositoryFollowsRename(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer token" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/repos/acme/old":
			http.Redirect(w, r, "/repositories/5", http.StatusMovedPermanently)
		case "/repositories/5":
			fmt.Fprint(w, `{"id":5,"full_name":"other/new","private":true,"visibility":"private"}`)
		case "/repos/acme/empty":
			fmt.Fprint(w, `{}`)
		case "/repos/acme/vague":
			fmt.Fprint(w, `{"id":5,"full_name":"other/new","private":true,"visibility":"internal"}`)
		case "/repos/acme/denied":
			w.WriteHeader(http.StatusForbidden)
		default:
			http.NotFound(w, r)
		}
	}))
	defer s.Close()
	tokens := &scopeTokens{}
	c, err := NewHTTPCatalog(s.Client(), tokens, s.URL)
	if err != nil {
		t.Fatal(err)
	}
	scope := core.GitHubScope{Kind: core.ScopeRepository, Owner: "other", Repository: "new"}
	for _, tc := range []struct {
		name string
		id   int64
		ok   bool
	}{
		{"acme/old", 5, true}, {"acme/gone", 0, true}, {"acme/denied", 0, false}, {"acme/empty", 0, false},
		{"acme", 0, false}, {"acme/../x", 0, false},
	} {
		if id, err := c.ResolveRepository(t.Context(), scope, 0, tc.name); id != tc.id || (err == nil) != tc.ok {
			t.Errorf("%s: id=%d err=%v", tc.name, id, err)
		}
	}
	if repo, err := c.FollowRepository(t.Context(), scope, 0, "acme/old"); err != nil || repo.ID != 5 || repo.FullName != "other/new" || !repo.Private {
		t.Errorf("followed to %+v: %v", repo, err)
	}
	if repo, err := c.FollowRepository(t.Context(), scope, 0, "acme/vague"); err == nil {
		t.Errorf("unknown visibility passed as an answer: %+v", repo)
	}
	for _, asked := range tokens.asked {
		if asked != scope {
			t.Fatalf("asked with the credentials of %+v", asked)
		}
	}
	// The ordinary lookup still refuses another repository's answer.
	if _, err := c.GetRepository(t.Context(), "acme", "old"); err == nil {
		t.Fatal("a renamed repository passed as the old one")
	}
}

// GitHub refuses a token for the old name, so the lookup must not ask for one.
func TestResolveRepositoryWithAppInstallation(t *testing.T) {
	tokens := 0
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/app/installations/7/access_tokens":
			var body struct {
				Repositories []string          `json:"repositories"`
				Permissions  map[string]string `json:"permissions"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil || len(body.Repositories) > 0 {
				w.WriteHeader(http.StatusUnprocessableEntity)
				return
			}
			if !maps.Equal(body.Permissions, map[string]string{"metadata": "read"}) {
				t.Errorf("token with permissions %v", body.Permissions)
			}
			tokens++
			w.WriteHeader(http.StatusCreated)
			fmt.Fprintf(w, `{"token":"t","expires_at":%q}`, time.Now().Add(time.Hour).Format(time.RFC3339))
		case "/repos/acme/new/installation":
			fmt.Fprint(w, `{"id":7}`)
		case "/repos/acme/old":
			http.Redirect(w, r, "/repositories/5", http.StatusMovedPermanently)
		case "/repositories/5":
			fmt.Fprint(w, `{"id":5}`)
		case "/repos/acme/busy":
			w.Header().Set("Retry-After", "600")
			w.WriteHeader(http.StatusForbidden)
		default:
			http.NotFound(w, r)
		}
	}))
	defer s.Close()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	app, err := NewGitHubAppTokenSource(GitHubAppConfig{Issuer: "1", BaseURL: s.URL, HTTPClient: s.Client(),
		PrivateKeyPEM: pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})})
	if err != nil {
		t.Fatal(err)
	}
	c, err := NewHTTPCatalog(s.Client(), app, s.URL)
	if err != nil {
		t.Fatal(err)
	}
	for scope, installation := range map[string]int64{"old": 7, "new": 0} {
		if id, err := c.ResolveRepository(t.Context(), core.GitHubScope{Kind: core.ScopeRepository, Owner: "acme", Repository: scope}, installation, "acme/old"); id != 5 || err != nil {
			t.Errorf("as %s: id=%d err=%v", scope, id, err)
		}
	}
	if tokens != 1 {
		t.Errorf("%d tokens for one installation", tokens)
	}
	_, err = c.ResolveRepository(t.Context(), core.GitHubScope{Kind: core.ScopeRepository, Owner: "acme", Repository: "old"}, 7, "acme/busy")
	if wait := time.Until(RateLimitRetryAt(err)); wait < 9*time.Minute || wait > 10*time.Minute {
		t.Errorf("wait %s after %v", wait, err)
	}
}
