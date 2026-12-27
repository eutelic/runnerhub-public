package githubrunner

import (
	"context"
	"github.com/eutelic/runnerhub/internal/core"
	"testing"
)

type fakeCatalog struct {
	repo  Repository
	group RunnerGroup
	repos []Repository
}

func (f fakeCatalog) ForOrganizationInstallation(context.Context, core.GitHubScope, int64) (Catalog, error) {
	return f, nil
}
func (f fakeCatalog) ListRepositories(context.Context, core.GitHubScope) ([]Repository, error) {
	return f.repos, nil
}
func (f fakeCatalog) GetRepository(context.Context, string, string) (Repository, error) {
	return f.repo, nil
}
func (f fakeCatalog) ListRunnerGroups(context.Context, string) ([]RunnerGroup, error) {
	return []RunnerGroup{f.group}, nil
}
func (f fakeCatalog) GetRunnerGroup(context.Context, string, int64) (RunnerGroup, error) {
	return f.group, nil
}
func (f fakeCatalog) ListRunnerGroupRepositories(context.Context, string, int64) ([]Repository, error) {
	return f.repos, nil
}
func securePool() core.RunnerPool {
	return core.RunnerPool{Name: "secure", Scope: core.GitHubScope{Kind: core.ScopeOrganization, Owner: "acme"}, Labels: []string{"secure"}, Isolation: core.IsolationContainerTrusted, MaxConcurrency: 2, GitHubInstallationID: 12, RunnerGroupID: 7, AllowedRepositories: []string{"acme/app"}, AllowedWorkflows: []string{"acme/app/.github/workflows/build.yml@main"}}
}
func TestPoolSecurityRejectsBroaderGitHubGroup(t *testing.T) {
	p := securePool()
	f := fakeCatalog{group: RunnerGroup{ID: 7, Name: "ci", Visibility: "selected", RestrictedToWorkflows: false}, repos: []Repository{{ID: 1, FullName: "acme/app", Private: true}, {FullName: "acme/other", Private: true}}}
	got, err := InspectPoolSecurity(context.Background(), f, p)
	if err != nil {
		t.Fatal(err)
	}
	if got.Safe || len(got.Reasons) < 2 {
		t.Fatalf("expected unsafe posture: %+v", got)
	}
}
func TestPoolSecurityAcceptsMatchingSelectedPolicy(t *testing.T) {
	p := securePool()
	f := fakeCatalog{group: RunnerGroup{ID: 7, Name: "ci", Visibility: "selected", RestrictedToWorkflows: true, SelectedWorkflows: p.AllowedWorkflows}, repos: []Repository{{ID: 1, FullName: "acme/app", Private: true}}}
	got, err := InspectPoolSecurity(context.Background(), f, p)
	if err != nil {
		t.Fatal(err)
	}
	if !got.Safe {
		t.Fatalf("expected safe posture: %+v", got)
	}
}
func TestRepositorySecurityRejectsPublic(t *testing.T) {
	p := core.RunnerPool{Scope: core.GitHubScope{Kind: core.ScopeRepository, Owner: "acme", Repository: "public"}}
	got, err := InspectPoolSecurity(context.Background(), fakeCatalog{repo: Repository{FullName: "acme/public", Private: false}}, p)
	if err != nil {
		t.Fatal(err)
	}
	if got.Safe {
		t.Fatal("public repository accepted")
	}
}
func TestRepositorySecurityRejectsWorkflowAllowlistClaim(t *testing.T) {
	p := core.RunnerPool{Scope: core.GitHubScope{Kind: core.ScopeRepository, Owner: "acme", Repository: "app"}, AllowedWorkflows: []string{"acme/app/.github/workflows/build.yml@main"}}
	got, err := InspectPoolSecurity(context.Background(), fakeCatalog{repo: Repository{ID: 1, FullName: "acme/app", Private: true}}, p)
	if err != nil {
		t.Fatal(err)
	}
	if got.Safe {
		t.Fatal("repository-scoped workflow allowlist was presented as enforceable")
	}
}

func TestOrganizationPoolFollowsRepositoryID(t *testing.T) {
	group := RunnerGroup{ID: 7, Name: "ci", Visibility: "selected"}
	for name, tc := range map[string]struct {
		installed []Repository
		exposed   bool
		unclear   bool
	}{
		"unchanged":                {[]Repository{{ID: 1, FullName: "acme/app", Private: true}}, false, false},
		"renamed and public":       {[]Repository{{ID: 1, FullName: "acme/new"}}, true, true},
		"name taken, then public":  {[]Repository{{ID: 1, FullName: "acme/new"}, {ID: 2, FullName: "acme/app", Private: true}}, true, false},
		"name taken, saved gone":   {[]Repository{{ID: 2, FullName: "acme/app", Private: true}}, false, true},
		"another one is public":    {[]Repository{{ID: 1, FullName: "acme/app", Private: true}, {ID: 3, FullName: "acme/other"}}, false, false},
		"name taken, both private": {[]Repository{{ID: 1, FullName: "acme/new", Private: true}, {ID: 2, FullName: "acme/app", Private: true}}, false, false},
	} {
		t.Run(name, func(t *testing.T) {
			p := securePool()
			p.AllowedWorkflows = nil
			p.SetRepositoryID("acme/app", 1)
			got, err := InspectPoolSecurity(t.Context(), installedCatalog{fakeCatalog{group: group}, tc.installed}, p)
			if err != nil || (len(got.Exposed) > 0) != tc.exposed || got.Unclear != tc.unclear {
				t.Fatalf("%+v %v", got, err)
			}
		})
	}
}

// installedCatalog has repositories that are not in the runner group.
type installedCatalog struct {
	fakeCatalog
	installed []Repository
}

func (c installedCatalog) ForOrganizationInstallation(context.Context, core.GitHubScope, int64) (Catalog, error) {
	return c, nil
}
func (c installedCatalog) ListRepositories(context.Context, core.GitHubScope) ([]Repository, error) {
	return c.installed, nil
}
