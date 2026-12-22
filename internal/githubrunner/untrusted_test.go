package githubrunner

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/eutelic/runnerhub/internal/core"
)

func TestCatalogRequiresExplicitVisibility(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		allow      bool
	}{
		{"missing", "", false},
		{"missing private", `,"visibility":"private"`, false},
		{"missing visibility", `,"private":true`, false},
		{"null", `,"private":null,"visibility":"public"`, false},
		{"internal", `,"private":true,"visibility":"internal"`, false},
		{"conflict", `,"private":true,"visibility":"public"`, false},
		{"private", `,"private":true,"visibility":"private"`, true},
		{"public", `,"private":false,"visibility":"public"`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				row := `{"id":1,"full_name":"acme/app"` + tc.body + "}"
				if r.URL.Path == "/repos/acme/app" {
					fmt.Fprint(w, row)
				} else {
					fmt.Fprintf(w, `{"total_count":1,"repositories":[%s]}`, row)
				}
			}))
			defer s.Close()
			c, err := NewHTTPCatalog(s.Client(), staticTokenSource("test"), s.URL)
			if err != nil {
				t.Fatal(err)
			}
			_, err1 := c.GetRepository(t.Context(), "acme", "app")
			_, err2 := c.ListRunnerGroupRepositories(t.Context(), "acme", 7)
			if (err1 == nil) != tc.allow || (err2 == nil) != tc.allow {
				t.Fatalf("repository=%v, selected=%v", err1, err2)
			}
		})
	}
}

func TestUntrustedGroupInspection(t *testing.T) {
	p := securePool()
	p.TrustClass = core.TrustUntrusted
	p.Isolation = core.IsolationVMProvider
	p.EgressPolicy = "untrusted-ci"
	p.Resources = core.Resources{CPUMillis: 2000, MemoryBytes: 2 << 30, DiskBytes: 10 << 30}
	p.ScaleSetName = "runnerhub-untrusted-app"
	p.Labels = []string{p.ScaleSetName}
	p.AllowedWorkflows = nil
	for _, tc := range []struct {
		name   string
		change func(*groupCatalog)
	}{
		{"valid", nil},
		{"wrong id", func(c *groupCatalog) { c.group.ID++ }},
		{"shared name", func(c *groupCatalog) { c.group.Name = "shared" }},
		{"default", func(c *groupCatalog) { c.group.Default = true }},
		{"inherited", func(c *groupCatalog) { c.group.Inherited = true }},
		{"broad", func(c *groupCatalog) { c.group.Visibility = "all" }},
		{"missing public access", func(c *groupCatalog) { c.group.AllowsPublicRepositories = false }},
		{"other runner", func(c *groupCatalog) { c.empty = false }},
		{"missing selection", func(c *groupCatalog) { c.repos = nil }},
		{"duplicate", func(c *groupCatalog) { c.repos = append(c.repos, c.repos[0]) }},
		{"unexpected private", func(c *groupCatalog) { c.repos = append(c.repos, Repository{FullName: "acme/other", Private: true}) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := groupCatalog{empty: true, fakeCatalog: fakeCatalog{
				group: RunnerGroup{ID: p.RunnerGroupID, Name: p.ScaleSetName, Visibility: "selected", AllowsPublicRepositories: true},
				repos: []Repository{{ID: 1, FullName: "acme/app", Private: false}},
			}}
			if tc.change != nil {
				tc.change(&c)
			}
			got, err := InspectPoolSecurity(t.Context(), c, p)
			if err != nil || got.Safe != (tc.change == nil) {
				t.Fatalf("posture=%+v err=%v", got, err)
			}
			if tc.change == nil {
				if got, err := InspectPoolSecurity(t.Context(), c.fakeCatalog, p); err == nil || got.Safe {
					t.Fatal("membership check skipped")
				}
			}
		})
	}
}

type groupCatalog struct {
	fakeCatalog
	empty bool
}

func (c groupCatalog) ForOrganizationInstallation(context.Context, core.GitHubScope, int64) (Catalog, error) {
	return c, nil
}

func (c groupCatalog) RunnerGroupEmpty(context.Context, string, int64) (bool, error) {
	return c.empty, nil
}

func TestIncompleteGroupResponsesFailClosed(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/orgs/acme/actions/runner-groups/7":
			fmt.Fprint(w, `{"id":7,"visibility":"all","default":false,"inherited":false}`)
		case "/orgs/acme/actions/runner-groups/7/repositories":
			fmt.Fprint(w, `{"total_count":1,"repositories":[]}`)
		case "/orgs/acme/actions/runner-groups/7/runners":
			fmt.Fprint(w, `{"total_count":0}`)
		default:
			t.Error(r.URL.Path)
		}
	}))
	defer s.Close()
	c, err := NewHTTPCatalog(s.Client(), staticTokenSource("test"), s.URL)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.GetRunnerGroup(t.Context(), "acme", 7); err == nil {
		t.Fatal("missing public access flag accepted")
	}
	if _, err := c.ListRunnerGroupRepositories(t.Context(), "acme", 7); err == nil {
		t.Fatal("partial selection accepted")
	}
	if empty, err := c.RunnerGroupEmpty(t.Context(), "acme", 7); err == nil && empty {
		t.Fatal("unverified group reported empty")
	}
}
