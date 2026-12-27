package api

import (
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/eutelic/runnerhub/internal/auth"
)

// The dashboard decides from this answer whether to load and whom to show.
func TestStatusSaysWhoTheAPITakesAVisitorFor(t *testing.T) {
	h := accessFixture(t)
	h.svc.OwnerOnlyEnrollment = true
	keys := map[string]auth.Principal{"admin-key": {Name: "ops", Role: auth.RoleAdmin}}
	github := auth.Config{APIKeys: keys, SessionAuthenticator: h.svc.GitHubAuth.Authenticate, TrustOIDCHeaders: true}
	withoutGitHub := &Service{Store: h.store, OwnerOnlyEnrollment: true}
	const forwarded = "X-Forwarded-For"
	for name, tc := range map[string]struct {
		svc    *Service
		config auth.Config
		header map[string]string
		want   *visitorAccess
		github bool // signed in with GitHub
	}{
		"owner":                {h.svc, github, map[string]string{"Cookie": "runnerhub_session=boss"}, &visitorAccess{"github", "github:boss", "admin", true}, true},
		"granted admin":        {h.svc, github, map[string]string{"Cookie": "runnerhub_session=admin"}, &visitorAccess{"github", "github:admin", "admin", false}, true},
		"key beside a session": {h.svc, github, map[string]string{"Cookie": "runnerhub_session=viewer", "Authorization": "Bearer admin-key"}, &visitorAccess{"key", "ops", "admin", true}, true},
		"proxy":                {h.svc, github, map[string]string{"X-RunnerHub-User": "alice", "X-RunnerHub-Role": "operator"}, &visitorAccess{"proxy", "alice", "operator", false}, false},
		"visitor":              {h.svc, github, nil, nil, false},
		"wrong key":            {h.svc, github, map[string]string{"Authorization": "Bearer no"}, nil, false},

		"no GitHub, proxy admin":     {withoutGitHub, auth.Config{TrustOIDCHeaders: true}, map[string]string{"X-RunnerHub-User": "alice", "X-RunnerHub-Role": "admin"}, &visitorAccess{"proxy", "alice", "admin", true}, false},
		"no GitHub, visitor":         {withoutGitHub, auth.Config{APIKeys: keys}, nil, nil, false},
		"keyless":                    {withoutGitHub, auth.Config{}, nil, &visitorAccess{"local", "local", "admin", true}, false},
		"keyless, through a proxy":   {withoutGitHub, auth.Config{}, map[string]string{forwarded: "192.0.2.1"}, nil, false},
		"keyless, another website":   {withoutGitHub, auth.Config{}, map[string]string{"Sec-Fetch-Site": "cross-site"}, nil, false},
		"forged identity, no socket": {withoutGitHub, auth.Config{APIKeys: keys, TrustOIDCHeaders: true}, map[string]string{"X-RunnerHub-User": "alice", "X-RunnerHub-Role": "admin", "untrusted": "1"}, nil, false},
	} {
		tc.svc.Auth = auth.New(tc.config)
		r := httptest.NewRequest("GET", "http://localhost/auth/github/status", nil)
		r.RemoteAddr = "127.0.0.1:1"
		for k, v := range tc.header {
			r.Header.Set(k, v)
		}
		if r.Header.Get("untrusted") == "" {
			r = r.WithContext(auth.WithTrustedOIDCProxy(r.Context()))
		}
		rec := httptest.NewRecorder()
		tc.svc.Handler().ServeHTTP(rec, r)
		var got struct {
			Authenticated bool           `json:"authenticated"`
			Access        *visitorAccess `json:"access"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil || rec.Code != http.StatusOK || rec.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("%s = %d %s", name, rec.Code, rec.Body)
		}
		if (got.Access == nil) != (tc.want == nil) || got.Access != nil && *got.Access != *tc.want || got.Authenticated != tc.github {
			t.Errorf("%s = %s, want %+v", name, rec.Body, tc.want)
		}
		if tc.want != nil || tc.github {
			continue
		}
		// Someone without access learns only which way to sign in is offered.
		var fields map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &fields)
		allowed := []string{"enabled"}
		if tc.svc.GitHubAuth != nil {
			allowed = []string{"authenticated", "enabled", "installUrl"}
		}
		if names := slices.Sorted(maps.Keys(fields)); !slices.Equal(names, allowed) {
			t.Errorf("%s learns %v, want %v", name, names, allowed)
		}
	}
}
