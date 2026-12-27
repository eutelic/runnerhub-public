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

// keepOmitted fills in what an update leaves out from the stored pool. A number
// of 0 counts as left out; an empty workflow list does not, and removes the limit.
func (in *configureOrganizationPoolRequest) keepOmitted(before core.RunnerPool) {
	if in.TrustClass == "" {
		in.TrustClass = before.TrustClass
	}
	if in.RunnerGroupID == 0 {
		in.RunnerGroupID = before.RunnerGroupID
	}
	if in.AllowedWorkflows == nil {
		in.AllowedWorkflows = before.AllowedWorkflows
	}
	if in.MaxConcurrency == 0 {
		in.MaxConcurrency = before.MaxConcurrency
	}
	if in.Isolation == "" {
		in.Isolation = before.Isolation
	}
	if in.Resources.CPUMillis == 0 {
		in.Resources.CPUMillis = before.Resources.CPUMillis
	}
	if in.Resources.MemoryBytes == 0 {
		in.Resources.MemoryBytes = before.Resources.MemoryBytes
	}
	if in.Resources.DiskBytes == 0 {
		in.Resources.DiskBytes = before.Resources.DiskBytes
	}
	if in.Resources.GPUs == 0 {
		in.Resources.GPUs = before.Resources.GPUs
	}
}

// keepStoredSettings restores what an update can't set, or sets separately
// afterwards. size has the request's values and the stored ones it left out.
func keepStoredSettings(pool *core.RunnerPool, before core.RunnerPool, size core.Resources) {
	pool.ID, pool.Name, pool.ScaleSetName = before.ID, before.Name, before.ScaleSetName
	if len(before.Labels) > 0 {
		pool.Labels = before.Labels
	}
	pool.Resources = size     // Without the defaults for a new pool.
	pool.Scope = before.Scope // The spelling the listener already uses.
	pool.MinIdle = before.MinIdle
	pool.MaxIdleAgeSeconds = before.MaxIdleAgeSeconds
	pool.AdaptiveWarmMax = before.AdaptiveWarmMax
	pool.AdmissionWeight = before.AdmissionWeight
	pool.HostSelector = before.HostSelector
	pool.EgressPolicy, pool.EgressAllow = before.EgressPolicy, before.EgressAllow
	pool.AutoTuneResources = before.AutoTuneResources
	pool.LearningResetAt = before.LearningResetAt
	if pool.EffectiveTrust() == core.TrustTrusted {
		pool.Image = firstNonEmpty(before.Image, pool.Image)
	}
	pool.ScaleSetDisabled = before.ScaleSetDisabled
	resetLearningForConfigChange(&before, pool)
}

// organizationPoolAudit names the changed limits, so the audit log shows who
// lifted one. The changes come first and long lists last, because the detail is
// cut to 512 bytes. A new pool has no before.
func organizationPoolAudit(before *core.RunnerPool, after core.RunnerPool) string {
	out := []string{after.Scope.Owner + "/" + after.ScaleSetName}
	if before == nil {
		before = &core.RunnerPool{}
	}
	changed := func(name, from, to string) {
		if from != to {
			out = append(out, name+"="+from+"->"+to)
		}
	}
	size := func(r core.Resources) string {
		return fmt.Sprintf("%dm/%dMiB/%dMiB/%dgpu", r.CPUMillis, r.MemoryBytes>>20, r.DiskBytes>>20, r.GPUs)
	}
	workflows := func(p core.RunnerPool) string {
		if len(p.AllowedWorkflows) == 0 {
			return "all"
		}
		return "[" + workflowText(p.AllowedWorkflows) + "]"
	}
	changed("size", size(before.Resources), size(after.Resources))
	changed("max", fmt.Sprint(before.MaxConcurrency), fmt.Sprint(after.MaxConcurrency))
	changed("isolation", string(before.Isolation), string(after.Isolation))
	changed("group", fmt.Sprint(before.RunnerGroupID), fmt.Sprint(after.RunnerGroupID))
	lists := ""
	if workflowKey(before.AllowedWorkflows) != workflowKey(after.AllowedWorkflows) {
		// The counts show a change that the shortened lists hide.
		out = append(out, fmt.Sprintf("workflows=%d->%d", len(before.AllowedWorkflows), len(after.AllowedWorkflows)))
		lists = " " + workflows(*before) + "->" + workflows(after)
	}
	out = append(out, egressAuditDetail(after)+lists)
	return truncate(strings.Join(out, " "))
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
		in.keepOmitted(*previous)
	}
	pool, status, err := s.newOrganizationPool(r, in)
	if err != nil {
		problem(w, status, err)
		return
	}
	if previous != nil {
		keepStoredSettings(&pool, *previous, in.Resources)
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
	_ = s.Store.AppendAudit(r.Context(), core.AuditEvent{Actor: actor(r.Context()), Action: "configure_organization_pool", ResourceType: "pool", ResourceID: pool.ID, Result: result, SafeDetail: organizationPoolAudit(previous, pool)})
	writeJSON(w, http.StatusAccepted, savedPool{pool, sharedRestrictionNotice(previous, pool, pools)})
}

// newOrganizationPool builds the pool an onboarding request describes and
// verifies its repositories. The caller still runs the shared-pool and
// runner-group checks. The status applies only with an error.
func (s *Service) newOrganizationPool(r *http.Request, in configureOrganizationPoolRequest) (core.RunnerPool, int, error) {
	if s.Catalog == nil {
		return core.RunnerPool{}, http.StatusServiceUnavailable, errors.New("github runner-group catalog is not configured")
	}
	if in.InstallationID <= 0 || in.RunnerGroupID < 0 {
		return core.RunnerPool{}, http.StatusBadRequest, errors.New("installationId must be positive and runnerGroupId cannot be negative")
	}
	if !core.NonNegative(in.Resources) || in.MaxConcurrency < 0 {
		return core.RunnerPool{}, http.StatusBadRequest, errors.New("resources and maxConcurrency must be nonnegative")
	}
	if len(in.AllowedRepositories) == 0 {
		return core.RunnerPool{}, http.StatusBadRequest, errors.New("select at least one repository for the organization pool")
	}
	allowedWorkflows := trimStringList(in.AllowedWorkflows)
	seenWorkflows := make(map[string]bool, len(allowedWorkflows))
	for _, workflow := range allowedWorkflows {
		key := strings.ToLower(workflow)
		if workflow == "" || seenWorkflows[key] {
			return core.RunnerPool{}, http.StatusBadRequest, errors.New("workflow allowlist contains an empty or duplicate workflow")
		}
		seenWorkflows[key] = true
	}
	in.MaxConcurrency = repositoryConcurrency(in.MaxConcurrency, 0)
	if in.Isolation == "" {
		in.Isolation = core.IsolationContainerTrusted
	}
	if in.Isolation == core.IsolationContainerDinD && !strings.EqualFold(in.ScaleSetName, publisherScaleSetName) {
		return core.RunnerPool{}, http.StatusBadRequest, fmt.Errorf("restricted shared publisher pools must use the %q label", publisherScaleSetName)
	}
	allowedRepositories, repositoryIDs, err := s.validateOrganizationRepositories(r, in)
	if err != nil {
		return core.RunnerPool{}, http.StatusForbidden, err
	}
	resources := normalizeConnectResources(in.Resources, core.Resources{})
	if in.Isolation == core.IsolationContainerDinD {
		resources = normalizePublisherResources(in.Resources, core.Resources{})
	}
	pool := core.RunnerPool{
		TrustClass: in.TrustClass,
		ID:         "pool-" + randomID(), Name: runnerPoolName("org", in.Organization, in.ScaleSetName),
		Scope:  core.GitHubScope{Kind: core.ScopeOrganization, Owner: in.Organization},
		Labels: []string{in.ScaleSetName}, Isolation: in.Isolation,
		Resources: resources,
		MinIdle:   0, MaxConcurrency: in.MaxConcurrency, RunnerGroupID: in.RunnerGroupID,
		GitHubInstallationID: in.InstallationID, ScaleSetName: in.ScaleSetName,
		AllowedRepositories: allowedRepositories, AllowedWorkflows: allowedWorkflows,
		GitHubRepositoryIDs: repositoryIDs,
		Image:               images.DefaultRunnerImage,
	}
	if pool.TrustClass == core.TrustUntrusted {
		pool.Image = ""
	}
	if pool.RunnerGroupID == 0 && pool.EffectiveTrust() == core.TrustTrusted {
		pool.RunnerGroupID, err = s.defaultOrganizationGroup(r, pool)
		if err != nil {
			return core.RunnerPool{}, http.StatusConflict, orgRunnerAccessError(err)
		}
	}
	return pool, 0, nil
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
	if !poolsShareLabel(shared, existing) {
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

func (s *Service) validateOrganizationRepositories(r *http.Request, in configureOrganizationPoolRequest) ([]string, map[string]int64, error) {
	requested := in.AllowedRepositories
	canonical := make([]string, 0, len(requested))
	ids := make(map[string]int64, len(requested))
	seen := make(map[string]bool, len(requested))
	for _, raw := range requested {
		name := strings.TrimSpace(raw)
		if name == "" || seen[strings.ToLower(name)] {
			return nil, nil, errors.New("repository allowlist contains an empty or duplicate repository")
		}
		seen[strings.ToLower(name)] = true
		repo, err := s.GitHubAuth.ValidateRepository(r, in.InstallationID, name)
		if err != nil {
			return nil, nil, err
		}
		if !strings.EqualFold(repo.Account, in.Organization) || !strings.EqualFold(repo.AccountType, "Organization") {
			return nil, nil, fmt.Errorf("repository %s is not owned by organization %s in the selected installation", name, in.Organization)
		}
		if !repo.Private && in.TrustClass != core.TrustUntrusted {
			return nil, nil, fmt.Errorf("organization pool cannot include public repository %s", repo.FullName)
		}
		canonical = append(canonical, repo.FullName)
		ids[strings.ToLower(repo.FullName)] = repo.ID
	}
	return canonical, ids, nil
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
	if err := s.savePool(ctx, pool); err != nil {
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
