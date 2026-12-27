package api

import (
	"strings"
	"testing"

	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/githubrunner"
)

func TestConnectionOptionsRecommendOnlyWhatIsPermitted(t *testing.T) {
	yes, no := true, false
	ready := onboardingGitHubStatus{Status: "ready", Private: &yes, AccountType: "Organization", InstallationID: 7}
	for _, tc := range []struct {
		name                           string
		gh                             func(*onboardingGitHubStatus)
		catalog                        func(*orgPoolCatalog)
		privileged                     bool
		shared, publisher, dedicated   bool
		recommended, standardDetailHas string
	}{
		{name: "permitted", shared: true, dedicated: true, recommended: connectSharedStandard},
		{name: "privileged on", privileged: true, shared: true, publisher: true, dedicated: true, recommended: connectSharedStandard},
		{name: "permission missing", catalog: func(c *orgPoolCatalog) { c.installationErr = githubrunner.ErrOrganizationRunnerPermission },
			dedicated: true, recommended: connectDedicated, standardDetailHas: "organization_self_hosted_runners"},
		{name: "group open to all", catalog: func(c *orgPoolCatalog) { c.group.Visibility = "all" },
			dedicated: true, recommended: connectDedicated, standardDetailHas: "runner group"},
		{name: "group allows public", catalog: func(c *orgPoolCatalog) { c.group.AllowsPublicRepositories = true },
			dedicated: true, recommended: connectDedicated},
		{name: "personal account", gh: func(s *onboardingGitHubStatus) { s.AccountType = "User" }, dedicated: true, recommended: connectDedicated},
		{name: "public", gh: func(s *onboardingGitHubStatus) { s.Private = &no }},
		{name: "unverified", gh: func(s *onboardingGitHubStatus) { s.Status = "unverified" }},
		{name: "unknown visibility", gh: func(s *onboardingGitHubStatus) { s.Private = nil }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gh, catalog := ready, sharedCatalog()
			if tc.gh != nil {
				tc.gh(&gh)
			}
			if tc.catalog != nil {
				tc.catalog(&catalog)
			}
			svc := &Service{Catalog: catalog}
			svc.Policy.AllowPrivileged = tc.privileged
			got := svc.onboardingConnectionOptions(t.Context(), "acme", "app", gh, nil)
			if len(got) != 3 || got[0].Available != tc.shared || got[1].Available != tc.publisher || got[2].Available != tc.dedicated {
				t.Fatalf("options %+v", got)
			}
			recommended := ""
			for _, o := range got {
				if o.Recommended {
					recommended += o.Kind
				}
			}
			if recommended != tc.recommended || !strings.Contains(got[0].Detail, tc.standardDetailHas) {
				t.Fatalf("recommended %q, options %+v", recommended, got)
			}
		})
	}
}

func TestConnectionOptionsNameTheServingPool(t *testing.T) {
	foreign := sharedPool()
	foreign.ID, foreign.Scope.Owner = "foreign", "globex"
	disabled := dedicatedPool("old", "acme/app")
	disabled.ScaleSetDisabled = true
	yes := true
	svc := &Service{Catalog: sharedCatalog()}
	got := svc.onboardingConnectionOptions(t.Context(), "acme", "app",
		onboardingGitHubStatus{Status: "ready", Private: &yes, AccountType: "Organization", InstallationID: 7},
		[]core.RunnerPool{foreign, disabled, sharedPool()})
	if got[0].PoolID != "pool-org" || !got[0].Connected || got[2].Connected || got[2].PoolID != "" {
		t.Fatalf("options %+v", got)
	}
}

// A migration leaves the old pool stored but disabled.
func TestDisabledPoolDoesNotMakeLabelAmbiguous(t *testing.T) {
	old := dedicatedPool("old", "acme/app")
	routes := func() []onboardingLabelRoute {
		pools := []core.RunnerPool{old, sharedPool()}
		_, routes, _ := analyzeOnboardingLabelRoutes("acme/app", old, pools, pools, nil, nil, nil)
		return routes
	}
	if got := routes(); !got[0].Conflict || !got[1].Conflict {
		t.Fatalf("two enabled pools: %+v", got)
	}
	old.ScaleSetDisabled = true
	if got := routes(); got[0].Conflict || got[1].Conflict {
		t.Fatalf("one enabled pool: %+v", got)
	}
}
