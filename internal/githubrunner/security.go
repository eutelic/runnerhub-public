package githubrunner

import (
	"context"
	"errors"
	"fmt"
	"github.com/eutelic/runnerhub/internal/core"
	"slices"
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
	// Exposed are the Reasons in which GitHub states that a public repository
	// can use the runners, or is allowed to.
	Exposed []string `json:"-"`
	// PublicSources names each public repository in Exposed once, however many
	// reasons it has. An open runner group counts as one source.
	PublicSources []string `json:"-"`
	// Wider are the Reasons in which GitHub states that more private
	// repositories or workflows can use the runners than the pool allows.
	Wider []string `json:"-"`
	// Missing are allowlisted repositories that the App's installation does not
	// include. They may be deleted, renamed or public.
	Missing []string `json:"-"`
	// Unclear means that GitHub's answer does not fully say who can use the
	// runners. Exposed is still true then, but may be incomplete.
	Unclear bool `json:"-"`
}

func (out *PoolSecurityPosture) expose(source, reason string) {
	out.Reasons = append(out.Reasons, reason)
	out.Exposed = append(out.Exposed, reason)
	if source = strings.ToLower(source); !slices.Contains(out.PublicSources, source) {
		out.PublicSources = append(out.PublicSources, source)
	}
}

func (out *PoolSecurityPosture) widen(reason string) {
	out.Reasons = append(out.Reasons, reason)
	out.Wider = append(out.Wider, reason)
}

func (out *PoolSecurityPosture) unclear(reason string) {
	out.Reasons = append(out.Reasons, reason)
	out.Unclear = true
}

// InspectPoolSecurity asks GitHub who can use the pool's runners. With an error,
// the posture is unsafe and has whatever public access GitHub reported anyway.
func InspectPoolSecurity(ctx context.Context, c Catalog, p core.RunnerPool) (PoolSecurityPosture, error) {
	out := PoolSecurityPosture{}
	if c == nil {
		return out, fmt.Errorf("github catalog is not configured")
	}
	if err := core.ValidateGitHubScope(p.Scope); err != nil {
		return out, err
	}
	if err := core.ValidatePoolTrust(p); err != nil {
		out.unclear(err.Error())
		return out, nil
	}
	if p.Scope.Kind == core.ScopeRepository {
		return inspectRepository(ctx, c, p)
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

func inspectRepository(ctx context.Context, c Catalog, p core.RunnerPool) (PoolSecurityPosture, error) {
	var out PoolSecurityPosture
	name := p.Repositories()[0]
	repo, err := c.GetRepository(ctx, p.Scope.Owner, p.Scope.Repository)
	if err != nil {
		moved, ok := followRename(ctx, c, p, err)
		if !ok {
			return out, err
		}
		repo = moved
	}
	out.Repository = &repo
	renamed := !strings.EqualFold(repo.FullName, name)
	saved := p.RepositoryID(name)
	switch {
	case renamed && saved != 0 && repo.ID == saved:
		out.Reasons = append(out.Reasons, "repository is now called "+repo.FullName+"; connect it again under that name")
	case renamed:
		out.unclear("GitHub repository identity does not match the pool")
	case saved != 0 && repo.ID != saved:
		// Another repository took the name. Runners registered before that belong
		// to the saved one, about which this answer says nothing.
		out.Unclear = true
	}
	if !repo.Private {
		subject := "repository"
		if renamed {
			subject += ", now called " + repo.FullName + ","
		}
		out.expose(name, subject+" is public; RunnerHub trusted self-hosted runners require a private repository")
	}
	if renamed && (saved == 0 || repo.ID != saved) {
		out.Exposed, out.PublicSources = nil, nil // This is about another repository.
	}
	if len(p.AllowedWorkflows) > 0 {
		out.Reasons = append(out.Reasons, "repository-scoped runners cannot enforce a workflow allowlist at GitHub's runner-group assignment boundary; use an organization pool with a workflow-restricted runner group")
	}
	out.Safe = len(out.Reasons) == 0
	return out, nil
}

// followRename looks up the pool's repository after a failed lookup by name,
// which is what GitHub answers once the repository has another one. Its runners
// stay registered then. Only the repository with the saved ID counts, and it must
// explain the failure: it has a new name or is public.
func followRename(ctx context.Context, c Catalog, p core.RunnerPool, failure error) (Repository, bool) {
	name := p.Repositories()[0]
	follower, ok := c.(RenamedRepositoryCatalog)
	if saved := p.RepositoryID(name); !ok || saved == 0 || !RateLimitRetryAt(failure).IsZero() {
		return Repository{}, false
	}
	repo, err := follower.FollowRepository(ctx, p.Scope, p.GitHubInstallationID, name)
	if err != nil || repo.ID != p.RepositoryID(name) || repo.Private && strings.EqualFold(repo.FullName, name) {
		return Repository{}, false
	}
	return repo, true
}

func inspectOrganizationGroup(ctx context.Context, c Catalog, p core.RunnerPool) (PoolSecurityPosture, error) {
	var out PoolSecurityPosture
	repos, err := out.inspectGroup(ctx, c, p)
	var status *CatalogStatusError
	limited := errors.As(err, &status) && status.RateLimited
	if p.EffectiveTrust() != core.TrustUntrusted && !limited {
		// A public repository in the allowlist counts whatever the group says,
		// and also if GitHub did not answer about the group.
		listErr := out.checkInstallationRepositories(ctx, c, p, repos)
		if err == nil && strings.EqualFold(out.RunnerGroup.Visibility, "selected") {
			err = listErr // Any other group is already unsafe.
		}
	}
	sort.Strings(out.AccessibleRepositories)
	sort.Strings(out.Reasons)
	sort.Strings(out.Exposed)
	sort.Strings(out.Wider)
	sort.Strings(out.Missing)
	sort.Strings(out.Warnings)
	out.Unclear = out.Unclear || err != nil
	out.Safe = err == nil && len(out.Reasons) == 0
	return out, err
}

// inspectGroup compares the pool with its runner group.
func (out *PoolSecurityPosture) inspectGroup(ctx context.Context, c Catalog, p core.RunnerPool) ([]Repository, error) {
	group, err := c.GetRunnerGroup(ctx, p.Scope.Owner, p.RunnerGroupID)
	if err != nil {
		return nil, err
	}
	out.RunnerGroup = &group
	if p.EffectiveTrust() != core.TrustUntrusted {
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
	if err == nil && len(p.AllowedWorkflows) > 0 {
		out.inspectGroupWorkflows(p, group)
	}
	if group.ID != p.RunnerGroupID {
		out.Exposed, out.PublicSources, out.Wider, out.Unclear = nil, nil, nil, true // This is about another group.
	}
	return repos, err
}

func (out *PoolSecurityPosture) inspectGroupWorkflows(p core.RunnerPool, group RunnerGroup) {
	if !group.RestrictedToWorkflows {
		out.widen("pool has a workflow allowlist but GitHub runner group is not restricted to selected workflows")
		return
	}
	allowed := lowerSet(p.AllowedWorkflows)
	actual := map[string]bool{}
	for _, wf := range group.SelectedWorkflows {
		actual[strings.ToLower(wf)] = true
		if !allowed[strings.ToLower(wf)] {
			out.widen("GitHub runner group additionally allows workflow " + wf)
		}
	}
	for _, want := range p.AllowedWorkflows {
		if !actual[strings.ToLower(want)] {
			out.Reasons = append(out.Reasons, "pool allows "+want+" but GitHub runner group does not")
		}
	}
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
	} else if group.AllowsPublicRepositories {
		out.expose("runner group", "runner group allows public repositories or is reserved for untrusted work")
	} else if core.ReservedUntrustedLabel(group.Name) {
		out.Reasons = append(out.Reasons, "runner group allows public repositories or is reserved for untrusted work")
	}
	if !selected {
		if len(p.AllowedRepositories) > 0 {
			out.Reasons = append(out.Reasons, "pool has a repository allowlist but GitHub runner group visibility is broader than selected repositories")
		}
		return nil, nil
	}
	// With an error, these are the repositories that GitHub did name.
	repos, err := c.ListRunnerGroupRepositories(ctx, p.Scope.Owner, p.RunnerGroupID)
	allowed := lowerSet(p.AllowedRepositories)
	actual := map[string]bool{}
	for _, r := range repos {
		key := strings.ToLower(r.FullName)
		owner, name, _ := strings.Cut(r.FullName, "/")
		if actual[key] || !strings.EqualFold(owner, p.Scope.Owner) || name == "" || strings.Contains(name, "/") {
			out.unclear("ambiguous repository identity in GitHub runner group")
		}
		actual[key] = true
		out.AccessibleRepositories = append(out.AccessibleRepositories, r.FullName)
		if !untrusted && !r.Private {
			out.expose(r.FullName, "runner group grants access to public repository "+r.FullName)
		}
		if len(allowed) > 0 && !allowed[key] {
			out.widen("GitHub runner group additionally allows repository " + r.FullName)
		}
	}
	if err != nil {
		return nil, err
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
		out.unclear("GitHub runner group name could not be verified")
	}
	switch strings.ToLower(group.Visibility) {
	case "selected":
	case "all", "private":
		out.widen("GitHub runner group must be restricted to selected repositories")
	default:
		out.unclear("GitHub runner group must be restricted to selected repositories")
	}
	if group.Inherited {
		out.Reasons = append(out.Reasons, "GitHub runner group is inherited from the enterprise; use an organization-owned group")
	}
}

// Group membership alone does not prove the installation still has access.
// Match immutable IDs as well as full names to reject partial or stale listings.
func (out *PoolSecurityPosture) checkInstallationRepositories(ctx context.Context, c Catalog, p core.RunnerPool, repos []Repository) error {
	// With an error, these are the repositories that GitHub did name.
	installed, err := c.ListRepositories(ctx, p.Scope)
	ids := make(map[string]int64, len(installed))
	listed := make(map[string]bool, len(installed))
	allowed := lowerSet(p.AllowedRepositories)
	savedIDs, seenIDs := map[int64]bool{}, map[int64]bool{}
	for _, name := range p.AllowedRepositories {
		savedIDs[p.RepositoryID(name)] = true
	}
	delete(savedIDs, 0)
	liveIDs := make(map[string]int64, len(installed))
	for _, repo := range installed {
		listed[strings.ToLower(repo.FullName)] = true
		liveIDs[strings.ToLower(repo.FullName)] = repo.ID
		seenIDs[repo.ID] = true
		if repo.Private {
			ids[strings.ToLower(repo.FullName)] = repo.ID
		} else if allowed[strings.ToLower(repo.FullName)] {
			// GitHub may already have dropped it from the group.
			out.expose(repo.FullName, "allowlisted repository "+repo.FullName+" is public")
		} else if savedIDs[repo.ID] {
			out.expose(repo.FullName, "allowlisted repository that is now called "+repo.FullName+" is public")
		}
	}
	for _, name := range p.AllowedRepositories {
		if key := strings.ToLower(strings.TrimSpace(name)); listed[key] {
			if id := p.RepositoryID(name); id != 0 && liveIDs[key] != id && !seenIDs[id] {
				out.Unclear = true // Another repository took the name. The saved one may be public.
			}
			continue
		}
		out.Unclear = true // It may be public.
		if err == nil {
			out.Missing = append(out.Missing, name)
		}
	}
	if err != nil {
		return err
	}
	for _, repo := range repos {
		if repo.ID <= 0 || ids[strings.ToLower(repo.FullName)] != repo.ID {
			out.Unclear = out.Unclear || listed[strings.ToLower(repo.FullName)] // The two lists disagree.
			out.Reasons = append(out.Reasons, "verify GitHub App installation access to private repository "+repo.FullName)
		}
	}
	return nil
}
