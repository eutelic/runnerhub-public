package api

import (
	"context"
	"errors"
	"strings"

	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/githubrunner"
	"github.com/eutelic/runnerhub/internal/publicerr"
)

const (
	connectSharedStandard  = "shared-standard"
	connectSharedPublisher = "shared-publisher"
	connectDedicated       = "dedicated"
)

// onboardingConnectionOption is one way to give a repository runners. At most
// one is recommended, and none is unless GitHub confirmed the repository.
type onboardingConnectionOption struct {
	Kind        string `json:"kind"`
	Title       string `json:"title"`
	Label       string `json:"label"`
	Available   bool   `json:"available"`
	Recommended bool   `json:"recommended,omitempty"`
	// Connected means that an enabled pool of this kind serves the repository.
	Connected bool   `json:"connected,omitempty"`
	PoolID    string `json:"poolId,omitempty"`
	PoolName  string `json:"poolName,omitempty"`
	Detail    string `json:"detail"`
}

func (s *Service) onboardingConnectionOptions(ctx context.Context, owner, repo string, gh onboardingGitHubStatus, pools []core.RunnerPool) []onboardingConnectionOption {
	fullName := owner + "/" + repo
	standard := onboardingConnectionOption{Kind: connectSharedStandard, Title: "Shared organization standard", Label: "runnerhub-org"}
	publisher := onboardingConnectionOption{Kind: connectSharedPublisher, Title: "Restricted shared publisher", Label: publisherScaleSetName}
	dedicated := onboardingConnectionOption{Kind: connectDedicated, Title: "Dedicated repository pool", Label: "runnerhub"}

	for _, p := range pools {
		if p.EffectiveTrust() != core.TrustTrusted || p.ScaleSetDisabled {
			continue
		}
		if p.Scope.Kind == core.ScopeRepository {
			if strings.EqualFold(p.Scope.Owner+"/"+p.Scope.Repository, fullName) && isStandardPool(p) {
				dedicated.use(p, true)
			}
			continue
		}
		if !strings.EqualFold(p.Scope.Owner, owner) {
			continue
		}
		option := &standard
		if isPublisherPool(p) {
			option = &publisher
		}
		// Prefer the pool that already serves the repository.
		serves := containsFold(p.AllowedRepositories, fullName)
		if option.PoolID == "" || serves && !option.Connected {
			option.use(p, serves)
		}
	}

	if gh.Status != "ready" || gh.Private == nil || !*gh.Private {
		const detail = "GitHub has not confirmed that this is a private repository RunnerHub may use."
		standard.Detail, publisher.Detail, dedicated.Detail = detail, detail, detail
		return []onboardingConnectionOption{standard, publisher, dedicated}
	}
	dedicated.Available = true
	dedicated.Detail = "Runners and a concurrency limit for this repository only. Use it for special hardware, separate capacity or isolation."
	if err := s.organizationPoolsPermitted(ctx, owner, gh); err != nil {
		detail := "Not available: " + safeMCPText(publicerr.Reason("onboarding connection for "+owner, err), 400)
		standard.Detail, publisher.Detail = detail, detail
		dedicated.Recommended = true
		return []onboardingConnectionOption{standard, publisher, dedicated}
	}
	standard.Available, standard.Recommended = true, true
	standard.Detail = "Shares one pool and one concurrency limit with the organization's other selected private repositories."
	if s.Policy.AllowPrivileged {
		publisher.Available = true
		publisher.Detail = "Opt-in, for selected trusted repositories that build or publish Docker images. Its runners are privileged and need their own runner group."
	} else {
		publisher.Detail = "Not available: privileged workers are turned off on this RunnerHub."
	}
	return []onboardingConnectionOption{standard, publisher, dedicated}
}

func (o *onboardingConnectionOption) use(p core.RunnerPool, connected bool) {
	o.PoolID, o.PoolName, o.Connected = p.ID, safeMCPText(p.Name, 100), connected
	o.Label = poolEffectiveLabels(p)[0]
}

// organizationPoolsPermitted reports why a shared pool cannot be offered. It
// checks the App's approved permission and looks for a usable runner group;
// saving or migrating still verifies the exact group and its repositories.
func (s *Service) organizationPoolsPermitted(ctx context.Context, owner string, gh onboardingGitHubStatus) error {
	if !strings.EqualFold(gh.AccountType, "Organization") {
		return errors.New("shared pools need a repository owned by a GitHub organization, and the RunnerHub owner signed in with GitHub")
	}
	catalog, ok := s.Catalog.(githubrunner.OrganizationCatalog)
	if !ok {
		return errors.New("RunnerHub cannot verify the organization's GitHub App installation")
	}
	bound, err := catalog.ForOrganizationInstallation(ctx, core.GitHubScope{Kind: core.ScopeOrganization, Owner: owner}, gh.InstallationID)
	if err != nil {
		return orgRunnerAccessError(err)
	}
	groups, err := bound.ListRunnerGroups(ctx, owner)
	if err != nil {
		return orgRunnerAccessError(err)
	}
	for _, g := range groups {
		if g.ID > 0 && strings.EqualFold(g.Visibility, "selected") && !g.AllowsPublicRepositories && !g.Inherited && !core.ReservedUntrustedLabel(g.Name) {
			return nil
		}
	}
	return errors.New("the organization has no runner group limited to selected private repositories; create one on GitHub under the organization's Actions settings")
}
