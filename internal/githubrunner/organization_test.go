package githubrunner

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func TestOrganizationInstallationPreflight(t *testing.T) {
	key := testPrivateKeyPEM(t)
	const valid = `{"id":12,"target_type":"Organization","account":{"login":"Acme"},"permissions":{"organization_self_hosted_runners":"write"}}`
	for _, tc := range []struct {
		name, body, want string
	}{
		{"other installation", strings.Replace(valid, "12", "13", 1), "reconnect"},
		{"other org", strings.Replace(valid, "Acme", "Other", 1), "reconnect"},
		{"user", strings.Replace(valid, "Organization", "User", 1), "reconnect"},
		{"suspended", strings.Replace(valid, "{", `{"suspended_at":"2026-01-01",`, 1), "unsuspend"},
		{"read only", strings.Replace(valid, "write", "read", 1), "organization_self_hosted_runners"},
		{"repository admin only", strings.Replace(valid, "organization_self_hosted_runners", "administration", 1), "organization_self_hosted_runners"},
		{"denied", "", "403"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet || r.URL.Path != "/orgs/acme/installation" {
					t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
				}
				if tc.body == "" {
					http.Error(w, "sensitive upstream body", http.StatusForbidden)
					return
				}
				fmt.Fprint(w, tc.body)
			}))
			defer srv.Close()
			c := organizationTestCatalog(t, srv, key)
			got, err := InspectPoolSecurity(t.Context(), c, securePool())
			if got.Safe || err == nil || !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), "sensitive") {
				t.Fatalf("preflight safe=%t err=%v, want %q", got.Safe, err, tc.want)
			}
		})
	}
}

func organizationTestCatalog(t *testing.T, srv *httptest.Server, key []byte) *HTTPCatalog {
	t.Helper()
	app, err := NewGitHubAppTokenSource(GitHubAppConfig{Issuer: "111", PrivateKeyPEM: key, BaseURL: srv.URL, HTTPClient: srv.Client()})
	if err != nil {
		t.Fatal(err)
	}
	// A previously discovered installation must never supply the group token.
	app.installationIDs["org:acme"] = 99
	c, err := NewHTTPCatalog(srv.Client(), app, srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestOrganizationCatalogPinsInstallationAndRechecksAccess(t *testing.T) {
	var state atomic.Value
	state.Store("valid")
	const repo = `{"id":9,"full_name":"acme/app","private":true,"visibility":"private"}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		scenario := state.Load().(string)
		switch r.URL.Path {
		case "/orgs/acme/installation":
			grant := "write"
			if scenario == "revoked" {
				grant = "read"
			}
			fmt.Fprintf(w, `{"id":12,"target_type":"Organization","account":{"login":"ACME"},"permissions":{"organization_self_hosted_runners":%q}}`, grant)
		case "/app/installations/12/access_tokens":
			w.WriteHeader(http.StatusCreated)
			fmt.Fprint(w, `{"token":"test-only","expires_at":"2099-01-01T00:00:00Z"}`)
		case "/installation/repositories":
			switch scenario {
			case "different repo ID":
				fmt.Fprint(w, `{"total_count":1,"repositories":[{"id":10,"full_name":"acme/app","private":true,"visibility":"private"}]}`)
			case "internal":
				fmt.Fprint(w, `{"total_count":1,"repositories":[{"id":9,"full_name":"acme/app","private":true,"visibility":"internal"}]}`)
			case "unknown installation visibility":
				fmt.Fprint(w, `{"total_count":1,"repositories":[{"id":9,"full_name":"acme/app","private":true}]}`)
			case "partial installation listing":
				fmt.Fprintf(w, `{"total_count":2,"repositories":[%s]}`, repo)
			case "inaccessible":
				fmt.Fprint(w, `{"total_count":0,"repositories":[]}`)
			default:
				fmt.Fprintf(w, `{"total_count":1,"repositories":[%s]}`, repo)
			}
		case "/orgs/acme/actions/runner-groups/7":
			if r.Header.Get("Authorization") != "Bearer test-only" {
				t.Error("group lookup did not use the verified installation")
			}
			if scenario == "unknown public access" {
				fmt.Fprint(w, `{"id":7,"name":"shared","visibility":"selected"}`)
				return
			}
			inherited := scenario == "inherited"
			fmt.Fprintf(w, `{"id":7,"name":"shared","visibility":"selected","allows_public_repositories":false,"default":false,"inherited":%t,"restricted_to_workflows":false}`, inherited)
		case "/orgs/acme/actions/runner-groups/7/repositories":
			total := 1
			if scenario == "partial listing" {
				total++
			}
			fmt.Fprintf(w, `{"total_count":%d,"repositories":[%s]}`, total, repo)
		default:
			t.Errorf("unexpected API call %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	c := organizationTestCatalog(t, srv, testPrivateKeyPEM(t))
	p := securePool()
	p.AllowedWorkflows = nil
	for _, scenario := range []string{"valid", "internal", "unknown installation visibility", "partial installation listing", "inaccessible", "different repo ID", "partial listing", "unknown public access", "inherited", "revoked"} {
		state.Store(scenario)
		got, err := InspectPoolSecurity(context.Background(), c, p)
		if safe := err == nil && got.Safe; safe != (scenario == "valid") {
			t.Errorf("%s: posture=%+v err=%v", scenario, got, err)
		}
		if scenario == "revoked" && err != ErrOrganizationRunnerPermission {
			t.Errorf("revocation not detected: %v", err)
		}
	}
}
