package githubrunner

import (
	"context"
	"fmt"
	"github.com/eutelic/runnerhub/internal/core"
	"sort"
	"strings"
)

type PoolSecurityPosture struct {
	Safe                   bool         `json:"safe"`
	RunnerGroup            *RunnerGroup `json:"runnerGroup,omitempty"`
	Repository             *Repository  `json:"repository,omitempty"`
	AccessibleRepositories []string     `json:"accessibleRepositories,omitempty"`
	Reasons                []string     `json:"reasons,omitempty"`
	Warnings               []string     `json:"warnings,omitempty"`
}

func InspectPoolSecurity(ctx context.Context, c Catalog, p core.RunnerPool) (PoolSecurityPosture, error) {
	out := PoolSecurityPosture{}
	if c == nil {
		return out, fmt.Errorf("github catalog is not configured")
	}
	if err := core.ValidateGitHubScope(p.Scope); err != nil {
		return out, err
	}
	if err := core.ValidatePoolTrust(p); err != nil {
		out.Reasons = append(out.Reasons, err.Error())
		return out, nil
	}
	if p.Scope.Kind == core.ScopeRepository {
		repo, err := c.GetRepository(ctx, p.Scope.Owner, p.Scope.Repository)
		if err != nil {
			return out, err
		}
		out.Repository = &repo
		if !strings.EqualFold(repo.FullName, p.Scope.Owner+"/"+p.Scope.Repository) {
			out.Reasons = append(out.Reasons, "GitHub repository identity does not match the pool")
		}
		if !repo.Private {
			out.Reasons = append(out.Reasons, "repository is public; RunnerHub trusted self-hosted runners require a private repository")
		}
		if len(p.AllowedWorkflows) > 0 {
			out.Reasons = append(out.Reasons, "repository-scoped runners cannot enforce a workflow allowlist at GitHub's runner-group assignment boundary; use an organization pool with a workflow-restricted runner group")
		}
		out.Safe = len(out.Reasons) == 0
		return out, nil
	}
	org, ok := c.(OrganizationCatalog)
	if !ok || p.GitHubInstallationID <= 0 {
		return out, fmt.Errorf("cannot verify organization GitHub App installation; reconnect the organization")
	}
	bound, err := org.ForOrganizationInstallation(ctx, p.Scope, p.GitHubInstallationID)
	if err != nil {
		return out, err
	}
	return inspectOrganizationGroup(ctx, bound, p)
}

func inspectOrganizationGroup(ctx context.Context, c Catalog, p core.RunnerPool) (PoolSecurityPosture, error) {
	var out PoolSecurityPosture
	group, err := c.GetRunnerGroup(ctx, p.Scope.Owner, p.RunnerGroupID)
	if err != nil {
		return out, err
	}
	out.RunnerGroup = &group
	trusted := p.EffectiveTrust() != core.TrustUntrusted
	if trusted {
		out.trustedGroupReasons(p, group)
	}
	if group.ID <= 0 || group.ID != p.RunnerGroupID {
		out.Reasons = append(out.Reasons, fmt.Sprintf("GitHub returned runner group ID %d, expected %d", group.ID, p.RunnerGroupID))
	}
	switch strings.ToLower(group.Visibility) {
	case "all", "selected":
	default:
		out.Reasons = append(out.Reasons, fmt.Sprintf("GitHub runner group has unknown visibility %q", group.Visibility))
	}
	repos, err := out.inspectGroupRepositories(ctx, c, p, group)
	if err != nil {
		return out, err
	}
	if trusted && strings.EqualFold(group.Visibility, "selected") {
		if err := out.checkInstallationRepositories(ctx, c, p, repos); err != nil {
			return out, err
		}
	}
	if len(p.AllowedWorkflows) > 0 {
		if !group.RestrictedToWorkflows {
			out.Reasons = append(out.Reasons, "pool has a workflow allowlist but GitHub runner group is not restricted to selected workflows")
		} else {
			allowed := lowerSet(p.AllowedWorkflows)
			actual := map[string]bool{}
			for _, wf := range group.SelectedWorkflows {
				actual[strings.ToLower(wf)] = true
				if !allowed[strings.ToLower(wf)] {
					out.Reasons = append(out.Reasons, "GitHub runner group additionally allows workflow "+wf)
				}
			}
			for _, want := range p.AllowedWorkflows {
				if !actual[strings.ToLower(want)] {
					out.Reasons = append(out.Reasons, "pool allows "+want+" but GitHub runner group does not")
				}
			}
		}
	}
	sort.Strings(out.AccessibleRepositories)
	sort.Strings(out.Reasons)
	sort.Strings(out.Warnings)
	out.Safe = len(out.Reasons) == 0
	return out, nil
}

type groupMembership interface {
	RunnerGroupEmpty(context.Context, string, int64) (bool, error)
}

func (out *PoolSecurityPosture) inspectGroupRepositories(ctx context.Context, c Catalog, p core.RunnerPool, group RunnerGroup) ([]Repository, error) {
	untrusted := p.EffectiveTrust() == core.TrustUntrusted
	selected := strings.EqualFold(group.Visibility, "selected")
	if untrusted {
		if !selected || group.Default || group.Inherited || !group.AllowsPublicRepositories || group.Name != p.ScaleSetName {
			out.Reasons = append(out.Reasons, "untrusted pools require a dedicated non-default, non-inherited selected group named after the scale set with public access enabled")
			return nil, nil
		}
		membership, ok := c.(groupMembership)
		if !ok {
			return nil, fmt.Errorf("cannot verify dedicated runner group membership")
		}
		empty, err := membership.RunnerGroupEmpty(ctx, p.Scope.Owner, p.RunnerGroupID)
		if err != nil {
			return nil, err
		}
		if !empty {
			out.Reasons = append(out.Reasons, "untrusted runner group must be empty before staging")
		}
	} else if group.AllowsPublicRepositories || core.ReservedUntrustedLabel(group.Name) {
		out.Reasons = append(out.Reasons, "runner group allows public repositories or is reserved for untrusted work")
	}
	if !selected {
		if len(p.AllowedRepositories) > 0 {
			out.Reasons = append(out.Reasons, "pool has a repository allowlist but GitHub runner group visibility is broader than selected repositories")
		}
		return nil, nil
	}
	repos, err := c.ListRunnerGroupRepositories(ctx, p.Scope.Owner, p.RunnerGroupID)
	if err != nil {
		return nil, err
	}
	allowed := lowerSet(p.AllowedRepositories)
	actual := map[string]bool{}
	for _, r := range repos {
		key := strings.ToLower(r.FullName)
		owner, name, _ := strings.Cut(r.FullName, "/")
		if actual[key] || !strings.EqualFold(owner, p.Scope.Owner) || name == "" || strings.Contains(name, "/") {
			out.Reasons = append(out.Reasons, "ambiguous repository identity in GitHub runner group")
		}
		actual[key] = true
		out.AccessibleRepositories = append(out.AccessibleRepositories, r.FullName)
		if !untrusted && !r.Private {
			out.Reasons = append(out.Reasons, "runner group grants access to public repository "+r.FullName)
		}
		if len(allowed) > 0 && !allowed[key] {
			out.Reasons = append(out.Reasons, "GitHub runner group additionally allows repository "+r.FullName)
		}
	}
	for _, want := range p.AllowedRepositories {
		if !actual[strings.ToLower(want)] {
			out.Reasons = append(out.Reasons, "pool allows "+want+" but GitHub runner group does not")
		}
	}
	return repos, nil
}

func lowerSet(in []string) map[string]bool {
	out := map[string]bool{}
	for _, v := range in {
		out[strings.ToLower(strings.TrimSpace(v))] = true
	}
	return out
}

// trustedGroupReasons enforces the narrower trusted organization boundary:
// an explicit allowlist and an organization-owned group limited to selected
// repositories. Inherited enterprise groups are managed outside the
// organization, so their membership cannot be pinned by this pool.
func (out *PoolSecurityPosture) trustedGroupReasons(p core.RunnerPool, group RunnerGroup) {
	if len(p.AllowedRepositories) == 0 {
		out.Reasons = append(out.Reasons, "organization pools require an explicit private repository allowlist")
	}
	if strings.TrimSpace(group.Name) == "" {
		out.Reasons = append(out.Reasons, "GitHub runner group name could not be verified")
	}
	if !strings.EqualFold(group.Visibility, "selected") {
		out.Reasons = append(out.Reasons, "GitHub runner group must be restricted to selected repositories")
	}
	if group.Inherited {
		out.Reasons = append(out.Reasons, "GitHub runner group is inherited from the enterprise; use an organization-owned group")
	}
}

// Group membership alone does not prove the installation still has access.
// Match immutable IDs as well as full names to reject partial or stale listings.
func (out *PoolSecurityPosture) checkInstallationRepositories(ctx context.Context, c Catalog, p core.RunnerPool, repos []Repository) error {
	installed, err := c.ListRepositories(ctx, p.Scope)
	if err != nil {
		return err
	}
	ids := make(map[string]int64, len(installed))
	for _, repo := range installed {
		if repo.Private {
			ids[strings.ToLower(repo.FullName)] = repo.ID
		}
	}
	for _, repo := range repos {
		if repo.ID <= 0 || ids[strings.ToLower(repo.FullName)] != repo.ID {
			out.Reasons = append(out.Reasons, "verify GitHub App installation access to private repository "+repo.FullName)
		}
	}
	return nil
}
