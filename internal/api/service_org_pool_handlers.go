package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/eutelic/runnerhub/internal/auth"
	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/githubrunner"
	"github.com/eutelic/runnerhub/internal/images"
)

type configureOrganizationPoolRequest struct {
	warmSettingsRequest
	egressSettingsRequest
	TrustClass          core.TrustClass    `json:"trustClass,omitempty"`
	Organization        string             `json:"organization"`
	InstallationID      int64              `json:"installationId"`
	RunnerGroupID       int64              `json:"runnerGroupId"`
	ScaleSetName        string             `json:"scaleSetName,omitempty"`
	AllowedRepositories []string           `json:"allowedRepositories"`
	AllowedWorkflows    []string           `json:"allowedWorkflows,omitempty"`
	MaxConcurrency      int                `json:"maxConcurrency,omitempty"`
	Isolation           core.IsolationMode `json:"isolation,omitempty"`
	Resources           core.Resources     `json:"resources,omitempty"`
	Enabled             *bool              `json:"enabled,omitempty"`
}

func (s *Service) configureOrganizationPool(w http.ResponseWriter, r *http.Request) {
	s.poolMutationMu.Lock()
	defer s.poolMutationMu.Unlock()
	var in configureOrganizationPoolRequest
	if !s.decodePoolEdit(w, r, &in) || !s.allowWarmEdit(w, r, in.warmSettingsRequest) {
		return
	}
	in.Organization = strings.TrimSpace(in.Organization)
	in.ScaleSetName = strings.TrimSpace(in.ScaleSetName)
	if in.Organization == "" {
		problem(w, http.StatusBadRequest, errors.New("organization is required"))
		return
	}
	if in.ScaleSetName == "" {
		in.ScaleSetName = "runnerhub"
	}
	r, ok := s.requireOrganizationOwner(w, r)
	if !ok {
		return
	}
	if in.Enabled != nil && !*in.Enabled {
		s.disableOrganizationPool(w, r, in.Organization, in.ScaleSetName)
		return
	}
	if s.Catalog == nil {
		problem(w, http.StatusServiceUnavailable, errors.New("github runner-group catalog is not configured"))
		return
	}
	if in.InstallationID <= 0 || in.RunnerGroupID < 0 {
		problem(w, http.StatusBadRequest, errors.New("installationId must be positive and runnerGroupId cannot be negative"))
		return
	}
	if !core.NonNegative(in.Resources) || in.MaxConcurrency < 0 {
		problem(w, http.StatusBadRequest, errors.New("resources and maxConcurrency must be nonnegative"))
		return
	}
	if len(in.AllowedRepositories) == 0 {
		problem(w, http.StatusBadRequest, errors.New("select at least one repository for the organization pool"))
		return
	}
	allowedWorkflows := trimStringList(in.AllowedWorkflows)
	seenWorkflows := make(map[string]bool, len(allowedWorkflows))
	for _, workflow := range allowedWorkflows {
		key := strings.ToLower(workflow)
		if workflow == "" || seenWorkflows[key] {
			problem(w, http.StatusBadRequest, errors.New("workflow allowlist contains an empty or duplicate workflow"))
			return
		}
		seenWorkflows[key] = true
	}
	in.MaxConcurrency = repositoryConcurrency(in.MaxConcurrency, 0)
	if in.Isolation == "" {
		in.Isolation = core.IsolationContainerTrusted
	}
	if in.Isolation == core.IsolationContainerDinD && !strings.EqualFold(in.ScaleSetName, publisherScaleSetName) {
		problem(w, http.StatusBadRequest, fmt.Errorf("restricted shared publisher pools must use the %q label", publisherScaleSetName))
		return
	}
	allowedRepositories, err := s.validateOrganizationRepositories(r, in)
	if err != nil {
		problem(w, http.StatusForbidden, err)
		return
	}
	pool := core.RunnerPool{
		TrustClass: in.TrustClass,
		ID:         "pool-" + randomID(), Name: runnerPoolName("org", in.Organization, in.ScaleSetName),
		Scope:  core.GitHubScope{Kind: core.ScopeOrganization, Owner: in.Organization},
		Labels: []string{in.ScaleSetName}, Isolation: in.Isolation,
		Resources: normalizeConnectResources(in.Resources, core.Resources{}),
		MinIdle:   0, MaxConcurrency: in.MaxConcurrency, RunnerGroupID: in.RunnerGroupID,
		GitHubInstallationID: in.InstallationID, ScaleSetName: in.ScaleSetName,
		AllowedRepositories: allowedRepositories, AllowedWorkflows: allowedWorkflows,
		Image: images.DefaultRunnerImage,
	}
	if pool.TrustClass == core.TrustUntrusted {
		pool.Image = ""
	}
	if pool.RunnerGroupID == 0 && pool.EffectiveTrust() == core.TrustTrusted {
		pool.RunnerGroupID, err = s.defaultOrganizationGroup(r, pool)
		if err != nil {
			problem(w, http.StatusConflict, orgRunnerAccessError(err))
			return
		}
	}
	pools, err := s.Store.ListPools(r.Context())
	if err != nil {
		problem(w, http.StatusInternalServerError, err)
		return
	}
	var previous *core.RunnerPool
	for i := range pools {
		candidate := pools[i]
		if candidate.Scope.Kind == core.ScopeOrganization && strings.EqualFold(candidate.Scope.Owner, in.Organization) && strings.EqualFold(candidate.ScaleSetName, in.ScaleSetName) {
			if previous != nil {
				problem(w, http.StatusConflict, errors.New("duplicate organization scale-set configuration exists; resolve it before onboarding"))
				return
			}
			previous = &pools[i]
		}
	}
	if previous != nil {
		before := *previous
		pool.ID = before.ID
		pool.MinIdle = before.MinIdle
		pool.MaxIdleAgeSeconds = before.MaxIdleAgeSeconds
		pool.HostSelector = before.HostSelector
		pool.EgressPolicy, pool.EgressAllow = before.EgressPolicy, before.EgressAllow
		pool.AutoTuneResources = before.AutoTuneResources
		pool.LearningResetAt = before.LearningResetAt
		if pool.EffectiveTrust() == core.TrustTrusted {
			pool.Image = firstNonEmpty(before.Image, pool.Image)
		}
		pool.ScaleSetDisabled = before.ScaleSetDisabled
		resetLearningForConfigChange(&before, &pool)
	}
	in.apply(&pool)
	in.applyEgress(&pool)
	if previous != nil {
		err = core.ValidateRunnerPoolUpdate(*previous, pool)
	} else {
		err = core.ValidateRunnerPool(pool)
	}
	if err != nil {
		problem(w, http.StatusBadRequest, err)
		return
	}
	if in.Enabled != nil {
		pool.ScaleSetDisabled = !*in.Enabled
	}
	stagePool(&pool)
	if err := s.checkOrganizationPool(pool, pools); err != nil {
		problem(w, http.StatusConflict, err)
		return
	}
	posture, err := s.inspectSecurity(r.Context(), pool)
	if err != nil {
		problem(w, http.StatusBadGateway, err)
		return
	}
	if !posture.Safe || len(posture.Warnings) > 0 {
		findings := append(append([]string(nil), posture.Reasons...), posture.Warnings...)
		problem(w, http.StatusConflict, fmt.Errorf("organization runner-group preflight failed: %s", strings.Join(findings, "; ")))
		return
	}
	if err := s.saveOrganizationPool(r, pool); err != nil {
		problem(w, http.StatusInternalServerError, err)
		return
	}
	result := "enabled"
	detail := "organization pool saved; GitHub runner group and repository allowlist verified"
	if pool.ScaleSetDisabled {
		result, detail = "disabled", "organization scale-set listener disabled; existing workers may drain"
		_, _ = s.setScaleSetStatus(pool.ID, "disabled", detail)
	} else {
		_, _ = s.setScaleSetStatus(pool.ID, "pending", "waiting for organization scale-set listener")
	}
	_ = s.Store.AppendAudit(r.Context(), core.AuditEvent{Actor: actor(r.Context()), Action: "configure_organization_pool", ResourceType: "pool", ResourceID: pool.ID, Result: result, SafeDetail: in.Organization + "/" + in.ScaleSetName + " " + egressAuditDetail(pool)})
	writeJSON(w, http.StatusAccepted, pool)
}

// orgRunnerPermissionHint is the actionable, secret-free guidance returned when
// GitHub denies or hides organization runner-group APIs.
const orgRunnerPermissionHint = "the RunnerHub GitHub App needs the organization permission \"Self-hosted runners: read & write\" (organization_self_hosted_runners) and the organization owner must approve it for the installation"

// orgRunnerAccessError replaces a bare GitHub 403/404 with an actionable
// message. Throttled responses and other errors pass through unchanged. A 404
// can also mean the runner group or organization no longer exists.
func orgRunnerAccessError(err error) error {
	var status *githubrunner.CatalogStatusError
	if !errors.As(err, &status) || status.RateLimited {
		return err
	}
	switch status.Status {
	case http.StatusForbidden:
		return fmt.Errorf("GitHub denied access to the organization's runner groups; %s (GitHub returned 403)", orgRunnerPermissionHint)
	case http.StatusNotFound:
		return fmt.Errorf("GitHub could not find the organization runner group, or it is hidden from the app: confirm the organization and runner group still exist, and that %s (GitHub returned 404)", orgRunnerPermissionHint)
	}
	return err
}

func poolsHaveRoutingConflict(shared, existing core.RunnerPool) bool {
	sharesLabel := false
	labels := poolEffectiveLabels(existing)
	for _, a := range poolEffectiveLabels(shared) {
		for _, b := range labels {
			if strings.EqualFold(a, b) {
				sharesLabel = true
				break
			}
		}
	}
	if !sharesLabel {
		return false
	}
	sharedRepos := make(map[string]bool, len(shared.AllowedRepositories))
	for _, repo := range shared.AllowedRepositories {
		sharedRepos[strings.ToLower(repo)] = true
	}
	if existing.Scope.Kind == core.ScopeRepository {
		return sharedRepos[strings.ToLower(existing.Scope.Owner+"/"+existing.Scope.Repository)]
	}
	if existing.Scope.Kind == core.ScopeOrganization && strings.EqualFold(shared.Scope.Owner, existing.Scope.Owner) {
		for _, repo := range existing.AllowedRepositories {
			if sharedRepos[strings.ToLower(repo)] {
				return true
			}
		}
	}
	return false
}

func (s *Service) disableOrganizationPool(w http.ResponseWriter, r *http.Request, organization, scaleSetName string) {
	pools, err := s.Store.ListPools(r.Context())
	if err != nil {
		problem(w, http.StatusInternalServerError, err)
		return
	}
	matches := make([]core.RunnerPool, 0, 1)
	for _, pool := range pools {
		if pool.Scope.Kind == core.ScopeOrganization && strings.EqualFold(pool.Scope.Owner, organization) && strings.EqualFold(pool.ScaleSetName, scaleSetName) {
			matches = append(matches, pool)
		}
	}
	if len(matches) == 0 {
		problem(w, http.StatusNotFound, errors.New("organization scale-set pool not found"))
		return
	}
	// A disable request targets the organization/scale-set identity. If stale
	// duplicate records exist, disable every matching listener so an arbitrary
	// first record cannot leave another duplicate active.
	for i := range matches {
		matches[i].ScaleSetDisabled = true
		if err := s.saveOrganizationPool(r, matches[i]); err != nil {
			problem(w, http.StatusInternalServerError, err)
			return
		}
		detail := "organization scale-set listener disabled; existing workers may drain"
		_, _ = s.setScaleSetStatus(matches[i].ID, "disabled", detail)
		_ = s.Store.AppendAudit(r.Context(), core.AuditEvent{Actor: actor(r.Context()), Action: "configure_organization_pool", ResourceType: "pool", ResourceID: matches[i].ID, Result: "disabled", SafeDetail: organization + "/" + scaleSetName})
	}
	writeJSON(w, http.StatusAccepted, matches[0])
}

func (s *Service) validateOrganizationRepositories(r *http.Request, in configureOrganizationPoolRequest) ([]string, error) {
	requested := in.AllowedRepositories
	canonical := make([]string, 0, len(requested))
	seen := make(map[string]bool, len(requested))
	for _, raw := range requested {
		name := strings.TrimSpace(raw)
		if name == "" || seen[strings.ToLower(name)] {
			return nil, errors.New("repository allowlist contains an empty or duplicate repository")
		}
		seen[strings.ToLower(name)] = true
		repo, err := s.GitHubAuth.ValidateRepository(r, in.InstallationID, name)
		if err != nil {
			return nil, err
		}
		if !strings.EqualFold(repo.Account, in.Organization) || !strings.EqualFold(repo.AccountType, "Organization") {
			return nil, fmt.Errorf("repository %s is not owned by organization %s in the selected installation", name, in.Organization)
		}
		if !repo.Private && in.TrustClass != core.TrustUntrusted {
			return nil, fmt.Errorf("organization pool cannot include public repository %s", repo.FullName)
		}
		canonical = append(canonical, repo.FullName)
	}
	return canonical, nil
}

func trimStringList(values []string) []string {
	out := make([]string, 0, len(values))
	for _, value := range values {
		out = append(out, strings.TrimSpace(value))
	}
	return out
}

// Require the owner session and CSRF proof even if middleware accepted a
// bearer credential. A disable must still work during a GitHub API outage.
// The returned request acts as the owner, so audit events name the verified
// login rather than a bearer credential sent along with it.
func (s *Service) requireOrganizationOwner(w http.ResponseWriter, r *http.Request) (*http.Request, bool) {
	if s.GitHubAuth != nil {
		if p, ok := s.GitHubAuth.Authenticate(r); ok && !p.Granted {
			return r.WithContext(auth.WithPrincipal(r.Context(), p)), true
		}
	}
	problem(w, http.StatusForbidden, errors.New("organization pool changes require a signed-in GitHub owner session and CSRF token"))
	return r, false
}

// Serialize the commit with the final admission check. Do not stop or
// deregister workers already owned by the controller.
func (s *Service) saveOrganizationPool(r *http.Request, pool core.RunnerPool) error {
	return s.saveOrganizationPoolContext(r.Context(), pool)
}

func (s *Service) saveOrganizationPoolContext(ctx context.Context, pool core.RunnerPool) error {
	s.workerScheduleMu.Lock()
	defer s.workerScheduleMu.Unlock()
	if err := s.Store.UpsertPool(ctx, pool); err != nil {
		return err
	}
	delete(s.admissionIntents, pool.ID)
	return nil
}

// An omitted group can only select GitHub's unique default for standard
// workers. The same live, selected-repositories preflight still applies.
func (s *Service) defaultOrganizationGroup(r *http.Request, pool core.RunnerPool) (int64, error) {
	if pool.Isolation != core.IsolationContainerTrusted {
		return 0, errors.New("select an explicit restricted runnerGroupId for this isolation mode")
	}
	catalog, ok := s.Catalog.(githubrunner.OrganizationCatalog)
	if !ok {
		return 0, errors.New("cannot verify the organization installation")
	}
	bound, err := catalog.ForOrganizationInstallation(r.Context(), pool.Scope, pool.GitHubInstallationID)
	if err != nil {
		return 0, err
	}
	groups, err := bound.ListRunnerGroups(r.Context(), pool.Scope.Owner)
	if err != nil {
		return 0, err
	}
	var id int64
	for _, g := range groups {
		if g.Default {
			if id != 0 || g.ID <= 0 {
				return 0, errors.New("ambiguous default runner group; select a restricted runnerGroupId")
			}
			id = g.ID
		}
	}
	if id == 0 {
		return 0, errors.New("no default runner group; select a restricted runnerGroupId")
	}
	return id, nil
}
