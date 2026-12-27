package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/eutelic/runnerhub/internal/auth"
	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/githubauth"
	"github.com/eutelic/runnerhub/internal/githubrunner"
	"github.com/eutelic/runnerhub/internal/images"
	"github.com/eutelic/runnerhub/internal/publicerr"
	"github.com/eutelic/runnerhub/internal/scheduler"
)

type onboardingPreflightRequest struct {
	Repository     string             `json:"repository"`
	InstallationID int64              `json:"installationId,omitempty"`
	Profile        string             `json:"profile,omitempty"`
	ScaleSetName   string             `json:"scaleSetName,omitempty"`
	Labels         []string           `json:"labels,omitempty"`
	Tags           []string           `json:"tags,omitempty"`
	Isolation      core.IsolationMode `json:"isolation,omitempty"`
	OS             string             `json:"os,omitempty"`
	Arch           string             `json:"arch,omitempty"`
	MaxConcurrency int                `json:"maxConcurrency,omitempty"`
	Resources      core.Resources     `json:"resources,omitempty"`
}

type onboardingFix struct {
	Code   string `json:"code"`
	Title  string `json:"title"`
	Detail string `json:"detail"`
	Action string `json:"action,omitempty"`
	Href   string `json:"href,omitempty"`
}

type onboardingPolicySummary struct {
	AllowPublic     bool `json:"allowPublic"`
	AllowPrivileged bool `json:"allowPrivileged"`
}

type onboardingGitHubStatus struct {
	Status            string   `json:"status"`
	Repository        string   `json:"repository"`
	Account           string   `json:"account,omitempty"`
	AccountType       string   `json:"accountType,omitempty"`
	DefaultBranch     string   `json:"defaultBranch,omitempty"`
	Private           *bool    `json:"private,omitempty"`
	InstallationID    int64    `json:"installationId,omitempty"`
	ActionsPermission string   `json:"actionsPermission,omitempty"`
	PermissionsKnown  bool     `json:"permissionsKnown,omitempty"`
	Blockers          []string `json:"blockers,omitempty"`
	Warnings          []string `json:"warnings,omitempty"`

	repositoryID int64
}

type onboardingLabelRoute struct {
	Label              string             `json:"label"`
	PoolID             string             `json:"poolId,omitempty"`
	PoolName           string             `json:"poolName,omitempty"`
	ScopeKind          core.ScopeKind     `json:"scopeKind,omitempty"`
	Isolation          core.IsolationMode `json:"isolation,omitempty"`
	InstallationID     int64              `json:"installationId,omitempty"`
	Disabled           bool               `json:"disabled,omitempty"`
	ListenerState      string             `json:"listenerState,omitempty"`
	ListenerDetail     string             `json:"listenerDetail,omitempty"`
	EligibleHostCount  int                `json:"eligibleHostCount"`
	WorkflowRestricted bool               `json:"workflowRestricted,omitempty"`
	Conflict           bool               `json:"conflict,omitempty"`
	RunsOnYAML         string             `json:"runsOnYaml"`
	Status             string             `json:"status"`
	Detail             string             `json:"detail,omitempty"`
}

type onboardingHostCapabilityCheck struct {
	HostID            string         `json:"hostId"`
	HostName          string         `json:"hostName"`
	Provider          string         `json:"provider"`
	OS                string         `json:"os,omitempty"`
	Architecture      string         `json:"architecture,omitempty"`
	State             core.HostState `json:"state"`
	Eligible          bool           `json:"eligible"`
	Mismatches        []string       `json:"mismatches,omitempty"`
	Reason            string         `json:"reason,omitempty"`
	EffectiveRequest  core.Resources `json:"effectiveRequest,omitempty"`
	AvailableCapacity core.Resources `json:"availableCapacity,omitempty"`
	AggregateDinD     bool           `json:"aggregateDind,omitempty"`

	Unavailable *core.HostUnavailability `json:"unavailable,omitempty"`
}

type onboardingProfilePreview struct {
	Profile           string             `json:"profile"`
	Label             string             `json:"label"`
	RunsOnYAML        string             `json:"runsOnYaml"`
	Isolation         core.IsolationMode `json:"isolation"`
	RequiredTags      []string           `json:"requiredTags,omitempty"`
	RequiredOS        string             `json:"requiredOs,omitempty"`
	RequiredArch      string             `json:"requiredArch,omitempty"`
	Resources         core.Resources     `json:"resources"`
	MaxConcurrency    int                `json:"maxConcurrency"`
	Ready             bool               `json:"ready"`
	Status            string             `json:"status"`
	AlreadyConfigured bool               `json:"alreadyConfigured,omitempty"`
	EligibleHostCount int                `json:"eligibleHostCount"`
	Blockers          []string           `json:"blockers,omitempty"`
}

type onboardingPreflightResponse struct {
	CheckedAt         time.Time                       `json:"checkedAt"`
	Repository        string                          `json:"repository"`
	Ready             bool                            `json:"ready"`
	Status            string                          `json:"status"`
	TargetProfile     string                          `json:"targetProfile,omitempty"`
	TargetLabels      []string                        `json:"targetLabels,omitempty"`
	RunsOnYAML        string                          `json:"runsOnYaml,omitempty"`
	GitHub            onboardingGitHubStatus          `json:"github"`
	Policy            onboardingPolicySummary         `json:"policy"`
	ExistingPools     []onboardingLabelRoute          `json:"existingPools"`
	LabelRoutes       []onboardingLabelRoute          `json:"labelRoutes"`
	Profiles          []onboardingProfilePreview      `json:"profiles"`
	HostChecks        []onboardingHostCapabilityCheck `json:"hostChecks"`
	EligibleHostCount int                             `json:"eligibleHostCount"`
	Fixes             []onboardingFix                 `json:"fixes"`
	Limitations       []string                        `json:"limitations"`

	ConnectionOptions []onboardingConnectionOption `json:"connectionOptions"`
}

type onboardingTargetSpec struct {
	Profile   string
	Pool      core.RunnerPool
	Tags      []string
	OS        string
	Arch      string
	ConfigErr error
}

func (s *Service) onboardingPreflight(w http.ResponseWriter, r *http.Request) {
	if s.Auth != nil && !auth.PrincipalFrom(r.Context()).AtLeast(auth.RoleOperator) {
		problem(w, http.StatusForbidden, errors.New("onboarding preflight requires operator or admin access"))
		return
	}
	var in onboardingPreflightRequest
	if !decode(w, r, &in) {
		return
	}
	owner, repoName, err := validateOnboardingRequest(&in)
	if err != nil {
		problem(w, http.StatusBadRequest, err)
		return
	}
	canonicalRepo := owner + "/" + repoName
	target, err := buildOnboardingTargetSpec(owner, repoName, in)
	if err != nil {
		problem(w, http.StatusBadRequest, err)
		return
	}
	pools, err := s.Store.ListPools(r.Context())
	if err != nil {
		problem(w, http.StatusInternalServerError, errors.New("could not inspect configured runner pools"))
		return
	}
	hosts, workers, err := s.Store.PlacementSnapshot(r.Context())
	if err != nil {
		problem(w, http.StatusInternalServerError, errors.New("could not inspect hosts and worker reservations"))
		return
	}

	statuses := s.snapshotScaleSetStatuses()
	repoPools := matchingRepositoryPools(owner, repoName, pools)
	ghStatus, ghFixes := s.inspectOnboardingGitHub(r, owner, repoName, in.InstallationID, repoPools)
	existingPools, labelRoutes, targetConflict := analyzeOnboardingLabelRoutes(canonicalRepo, target.Pool, repoPools, pools, hosts, workers, statuses)
	hostChecks, eligibleHosts := evaluateOnboardingHosts(hosts, workers, target.Pool, target.OS, target.Arch)
	// Saving would be refused for the same reason.
	probe := target.Pool
	probe.SetRepositoryID(canonicalRepo, ghStatus.repositoryID)
	identified := s.identifyRestrictedPools(r.Context(), probe, pools)
	egressErr := func(spec onboardingTargetSpec) error {
		return s.checkEgressCoverage(r, onboardingSavedPool(spec, pools, ghStatus.repositoryID), identified)
	}
	profiles := evaluateOnboardingProfiles(owner, repoName, s.Policy, egressErr, ghStatus, repoPools, hosts, workers)

	var policyErr error
	if target.ConfigErr == nil {
		policyErr = s.Policy.ValidatePool(target.Pool)
	}
	targetEgressErr := egressErr(target)
	fixes := buildOnboardingFixes(ghStatus, ghFixes, target, policyErr, targetEgressErr, repoPools, labelRoutes, targetConflict, hostChecks, eligibleHosts)
	if notice := s.egressNotice(r, onboardingSavedPool(target, pools, ghStatus.repositoryID), identified); notice != "" {
		// An admin may go on, so this does not block.
		fixes = append(fixes, onboardingFix{Code: "network-restriction-bypassed", Title: "Keep the network restriction", Detail: notice, Action: "restrict_pool"})
	}

	status := "ready"
	if target.ConfigErr != nil || policyErr != nil || targetEgressErr != nil || targetConflict || eligibleHosts == 0 || ghStatus.Status == "blocked" {
		status = "blocked"
	} else if ghStatus.Status == "unverified" {
		status = "unverified"
	}
	ready := status == "ready"

	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, onboardingPreflightResponse{
		CheckedAt:         time.Now().UTC(),
		Repository:        canonicalRepo,
		Ready:             ready,
		Status:            status,
		TargetProfile:     target.Profile,
		TargetLabels:      append([]string(nil), target.Pool.Labels...),
		RunsOnYAML:        formatRunsOnYAML(target.Pool.ScaleSetName),
		GitHub:            ghStatus,
		Policy:            onboardingPolicySummary{AllowPublic: s.Policy.AllowPublic, AllowPrivileged: s.Policy.AllowPrivileged},
		ExistingPools:     existingPools,
		LabelRoutes:       labelRoutes,
		Profiles:          profiles,
		HostChecks:        hostChecks,
		EligibleHostCount: eligibleHosts,
		Fixes:             fixes,
		ConnectionOptions: s.onboardingConnectionOptions(r.Context(), owner, repoName, ghStatus, pools),
		Limitations: []string{
			"Preflight evaluates current GitHub App installation metadata, RunnerHub pool routing, policy, and point-in-time host capabilities without modifying configuration.",
			"GitHub remains authoritative for workflow job assignment; verify scale-set listener readiness and a real smoke run after connecting.",
		},
	})
}

func validateOnboardingRequest(in *onboardingPreflightRequest) (string, string, error) {
	rawRepo := strings.TrimSpace(in.Repository)
	if len(rawRepo) == 0 || len(rawRepo) > 200 {
		return "", "", errors.New("repository must be in owner/repo format")
	}
	parts := strings.Split(rawRepo, "/")
	if len(parts) != 2 || !validQueueRepository(parts[0], parts[1]) {
		return "", "", errors.New("repository must be a valid GitHub owner/repo")
	}
	if in.InstallationID < 0 {
		return "", "", errors.New("installationId cannot be negative")
	}
	if in.MaxConcurrency < 0 || in.MaxConcurrency > 500 {
		return "", "", errors.New("maxConcurrency must be between 0 and 500")
	}
	if !core.NonNegative(in.Resources) {
		return "", "", errors.New("resource requests cannot be negative")
	}
	if in.Isolation != "" && !isValidOnboardingIsolation(in.Isolation) {
		return "", "", errors.New("unsupported isolation mode")
	}
	in.OS = strings.ToLower(strings.TrimSpace(in.OS))
	if in.OS != "" && !validTagName(in.OS) {
		return "", "", errors.New("invalid target os")
	}
	in.Arch = strings.ToLower(strings.TrimSpace(in.Arch))
	if in.Arch != "" && !validTagName(in.Arch) {
		return "", "", errors.New("invalid target arch")
	}
	if len(in.Labels) > 100 {
		return "", "", errors.New("labels cannot exceed 100 entries")
	}
	return parts[0], parts[1], nil
}

func isValidOnboardingIsolation(mode core.IsolationMode) bool {
	switch mode {
	case core.IsolationContainerTrusted, core.IsolationContainerDinD, core.IsolationHostPersistent, core.IsolationMicroVM, core.IsolationVMProvider:
		return true
	default:
		return false
	}
}

func buildOnboardingTargetSpec(owner, repo string, in onboardingPreflightRequest) (onboardingTargetSpec, error) {
	spec := presetTargetSpec(owner, repo, strings.ToLower(strings.TrimSpace(in.Profile)))
	if len(in.Tags) > 0 {
		selector, err := tagMap(in.Tags)
		if err != nil {
			return onboardingTargetSpec{}, err
		}
		if spec.Pool.HostSelector == nil {
			spec.Pool.HostSelector = map[string]string{}
		}
		for k, v := range selector {
			spec.Pool.HostSelector[k] = v
		}
		spec.Tags = sortedSelectorKeys(spec.Pool.HostSelector)
	}
	if in.Isolation != "" {
		spec.Pool.Isolation = in.Isolation
	}
	if in.OS != "" {
		spec.OS = in.OS
	}
	if in.Arch != "" {
		spec.Arch = in.Arch
	}
	if in.MaxConcurrency > 0 {
		spec.Pool.MaxConcurrency = in.MaxConcurrency
	}
	if hasPositiveResources(in.Resources) {
		if spec.Pool.Isolation == core.IsolationContainerDinD {
			spec.Pool.Resources = normalizePublisherResources(in.Resources, spec.Pool.Resources)
		} else {
			spec.Pool.Resources = normalizeConnectResources(in.Resources, spec.Pool.Resources)
		}
	}
	if name := strings.TrimSpace(in.ScaleSetName); name != "" {
		if len(name) > 64 || strings.ContainsAny(name, " \t\r\n") {
			return onboardingTargetSpec{}, errors.New("scaleSetName contains invalid characters or exceeds 64 characters")
		}
		spec.Pool.ScaleSetName = name
		spec.Pool.Labels = []string{name}
	}
	if len(in.Labels) > 0 {
		labels, err := normalizeOnboardingLabels(in.Labels)
		if err != nil {
			return onboardingTargetSpec{}, err
		}
		spec.Pool.Labels = labels
		if strings.TrimSpace(in.ScaleSetName) == "" {
			spec.Pool.ScaleSetName = labels[0]
		}
	}
	if spec.Pool.ScaleSetName == windowsScaleSetName {
		spec.Pool.HostSelector = windowsProfileSelector(windowsScaleSetName, spec.Pool.HostSelector)
		spec.Tags = sortedSelectorKeys(spec.Pool.HostSelector)
	}
	spec.ConfigErr = validateOnboardingPoolCandidate(spec.Pool)
	return spec, nil
}

func presetTargetSpec(owner, repo, profile string) onboardingTargetSpec {
	scope := core.GitHubScope{Kind: core.ScopeRepository, Owner: owner, Repository: repo}
	base := core.RunnerPool{
		ID:             "preflight",
		Name:           runnerPoolName(owner, repo),
		Scope:          scope,
		Labels:         []string{"runnerhub"},
		ScaleSetName:   "runnerhub",
		Isolation:      core.IsolationContainerTrusted,
		Resources:      normalizeConnectResources(core.Resources{}, core.Resources{}),
		MaxConcurrency: 2,
		RunnerGroupID:  1,
		Image:          images.DefaultRunnerImage,
	}
	switch profile {
	case "", "standard", "runnerhub":
		return onboardingTargetSpec{Profile: "standard", Pool: base}
	case "publisher", publisherScaleSetName:
		base.Name = runnerPoolName(owner, repo, "publisher")
		base.ScaleSetName = publisherScaleSetName
		base.Labels = []string{publisherScaleSetName}
		base.Isolation = core.IsolationContainerDinD
		base.Resources = normalizePublisherResources(core.Resources{}, core.Resources{})
		return onboardingTargetSpec{Profile: "publisher", Pool: base}
	case "vercel", "runnerhub-vercel":
		base.Name = runnerPoolName(owner, repo, "vercel")
		base.ScaleSetName = "runnerhub-vercel"
		base.Labels = []string{"runnerhub-vercel"}
		base.HostSelector = map[string]string{"vercel": "true"}
		base.Resources = core.Resources{CPUMillis: 2000, MemoryBytes: 4 << 30, DiskBytes: 20 << 30}
		base.MaxConcurrency = 1
		return onboardingTargetSpec{Profile: "vercel", Pool: base, Tags: []string{"vercel"}}
	case "fast", "runnerhub-fast":
		base.Name = runnerPoolName(owner, repo, "fast")
		base.ScaleSetName = "runnerhub-fast"
		base.Labels = []string{"runnerhub-fast"}
		base.HostSelector = map[string]string{"fast": "true"}
		return onboardingTargetSpec{Profile: "fast", Pool: base, Tags: []string{"fast"}}
	case "android-emulator", core.AndroidEmulatorScaleSet:
		base.Name = runnerPoolName(owner, repo, "android-emulator")
		base.ScaleSetName = core.AndroidEmulatorScaleSet
		base.Labels = []string{core.AndroidEmulatorScaleSet}
		base.Isolation = core.IsolationHostPersistent
		base.HostSelector = map[string]string{"android-emulator": "true", core.AndroidEmulatorCapabilityTag: "true"}
		base.Resources = core.Resources{CPUMillis: 4000, MemoryBytes: 8 << 30, DiskBytes: 20 << 30}
		base.MaxConcurrency = 1
		return onboardingTargetSpec{
			Profile: "android-emulator", Pool: base,
			Tags: []string{"android-emulator", core.AndroidEmulatorCapabilityTag},
			OS:   "linux", Arch: "amd64",
		}
	case "windows", windowsScaleSetName:
		base.Name = runnerPoolName(owner, repo, "windows")
		base.ScaleSetName = windowsScaleSetName
		base.Labels = []string{windowsScaleSetName}
		base.Isolation = core.IsolationHostPersistent
		base.HostSelector = windowsProfileSelector(windowsScaleSetName, nil)
		base.Resources = core.Resources{CPUMillis: 4000, MemoryBytes: 16 << 30, DiskBytes: 20 << 30}
		base.MaxConcurrency = 1
		return onboardingTargetSpec{
			Profile: "windows", Pool: base,
			Tags: []string{"arch", "os"}, OS: "windows", Arch: "amd64",
		}
	default:
		name := profile
		if !strings.HasPrefix(name, "runnerhub-") && name != "custom" {
			name = "runnerhub-" + name
		}
		if name == "custom" {
			name = "runnerhub-custom"
		}
		base.Name = runnerPoolName(owner, repo, strings.TrimPrefix(name, "runnerhub-"))
		base.ScaleSetName = name
		base.Labels = []string{name}
		return onboardingTargetSpec{Profile: "custom", Pool: base}
	}
}

// onboardingSavedPool returns the pool that saving the target would store. The
// forms edit the repository's matching pool, which keeps its network profile.
func onboardingSavedPool(target onboardingTargetSpec, pools []core.RunnerPool, repositoryID int64) core.RunnerPool {
	name, scope := target.Pool.ScaleSetName, target.Pool.Scope
	existing := repositoryPool(pools, scope.Owner, scope.Repository, repositoryID, func(p core.RunnerPool) bool {
		switch target.Profile {
		case "standard":
			return isStandardPool(p)
		case "publisher":
			return isPublisherPool(p)
		}
		return strings.EqualFold(strings.TrimSpace(p.ScaleSetName), name)
	})
	if existing == nil {
		p := target.Pool
		p.SetRepositoryID(scope.Owner+"/"+scope.Repository, repositoryID)
		return p
	}
	p := *existing
	p.SetRepositoryID(p.Repositories()[0], repositoryID)
	if target.Profile == "standard" {
		renameRepositoryScaleSet(&p, name)
	} else {
		p.Labels, p.ScaleSetName = []string{name}, name
	}
	p.ScaleSetDisabled = false
	return p
}

func validateOnboardingPoolCandidate(pool core.RunnerPool) error {
	if err := core.ValidateRunnerPool(pool); err != nil {
		return err
	}
	if !isStandardPool(pool) && !isPublisherPool(pool) {
		return requireDedicatedNativeProfile(pool.ScaleSetName, pool.Isolation)
	}
	return nil
}

func normalizeOnboardingLabels(raw []string) ([]string, error) {
	out := make([]string, 0, len(raw))
	seen := map[string]bool{}
	for _, entry := range raw {
		v := strings.TrimSpace(entry)
		if v == "" {
			return nil, errors.New("runner labels cannot be empty")
		}
		key := strings.ToLower(v)
		if !seen[key] {
			seen[key] = true
			out = append(out, v)
		}
	}
	if len(out) == 0 {
		return nil, errors.New("at least one runner label is required")
	}
	return out, nil
}

func hasPositiveResources(r core.Resources) bool {
	return r.CPUMillis > 0 || r.MemoryBytes > 0 || r.DiskBytes > 0 || r.GPUs > 0
}

func sortedSelectorKeys(sel map[string]string) []string {
	keys := make([]string, 0, len(sel))
	for k := range sel {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func formatRunsOnYAML(label string) string {
	b, _ := json.Marshal(strings.TrimSpace(label))
	return "runs-on: " + string(b)
}

func (s *Service) snapshotScaleSetStatuses() map[string]scaleSetStatusResponse {
	s.scaleSetStatusMu.RLock()
	defer s.scaleSetStatusMu.RUnlock()
	out := make(map[string]scaleSetStatusResponse, len(s.scaleSetStatuses))
	for k, v := range s.scaleSetStatuses {
		out[k] = v
	}
	return out
}

func matchingRepositoryPools(owner, repo string, pools []core.RunnerPool) []core.RunnerPool {
	fullName := owner + "/" + repo
	var matched []core.RunnerPool
	for _, p := range pools {
		switch p.Scope.Kind {
		case core.ScopeRepository:
			if strings.EqualFold(p.Scope.Owner, owner) && strings.EqualFold(p.Scope.Repository, repo) {
				matched = append(matched, p)
			}
		case core.ScopeOrganization:
			if strings.EqualFold(p.Scope.Owner, owner) && (slices.ContainsFunc(p.AllowedRepositories, func(r string) bool { return strings.EqualFold(strings.TrimSpace(r), fullName) })) {
				matched = append(matched, p)
			}
		}
	}
	sort.Slice(matched, func(i, j int) bool { return matched[i].ID < matched[j].ID })
	return matched
}

func (s *Service) inspectOnboardingGitHub(r *http.Request, owner, repoName string, requestedInstall int64, repoPools []core.RunnerPool) (onboardingGitHubStatus, []onboardingFix) {
	fullName := owner + "/" + repoName
	status := onboardingGitHubStatus{Status: "unverified", Repository: fullName}
	var fixes []onboardingFix

	if s.GitHubAuth != nil {
		if repos, err := s.GitHubAuth.ConnectedRepositories(r); err == nil {
			session, fixes := s.evaluateSessionGitHub(r, owner, fullName, requestedInstall, repos)
			if session.Status == "ready" {
				// Session metadata can outlive a visibility change.
				live, liveFixes := s.evaluateBackendGitHub(r.Context(), owner, repoName, session.InstallationID, repoPools)
				if live.Status != "ready" {
					return live, liveFixes
				}
				session.Warnings = append(session.Warnings, live.Warnings...)
			}
			return session, fixes
		} else if !strings.Contains(strings.ToLower(err.Error()), "github login required") {
			status.Status = "blocked"
			msg := safeMCPText(publicerr.Reason("onboarding preflight for "+fullName, err), 240)
			status.Blockers = append(status.Blockers, msg)
			fixes = append(fixes, onboardingFix{
				Code:   "github-session-error",
				Title:  "Refresh GitHub App session",
				Detail: msg,
				Action: "install_github_app",
				Href:   "/auth/github/install",
			})
			return status, fixes
		}
	}

	return s.evaluateBackendGitHub(r.Context(), owner, repoName, requestedInstall, repoPools)
}

func (s *Service) evaluateSessionGitHub(r *http.Request, owner, fullName string, requestedInstall int64, repos []githubauth.ConnectedRepository) (onboardingGitHubStatus, []onboardingFix) {
	status := onboardingGitHubStatus{Status: "ready", Repository: fullName}
	var fixes []onboardingFix

	matched, ok := findConnectedRepo(repos, fullName, requestedInstall)
	if !ok {
		status.Status = "blocked"
		installs, _ := s.GitHubAuth.AccessibleInstallations(r)
		if inst, hasInst := findAccountInstallation(installs, owner); hasInst {
			status.InstallationID = inst.ID
			status.Account = inst.Account
			status.AccountType = inst.AccountType
			status.Blockers = append(status.Blockers, fmt.Sprintf("repository %s is not granted to the RunnerHub GitHub App installation for @%s", fullName, inst.Account))
			fixes = append(fixes, onboardingFix{
				Code:   "github-repo-not-granted",
				Title:  "Grant repository access in GitHub App",
				Detail: fmt.Sprintf("Add %s to the RunnerHub GitHub App installation for @%s.", fullName, inst.Account),
				Action: "grant_repo_access",
				Href:   "/auth/github/install",
			})
			return status, fixes
		}
		status.Blockers = append(status.Blockers, fmt.Sprintf("no RunnerHub GitHub App installation is available for @%s", owner))
		fixes = append(fixes, onboardingFix{
			Code:   "github-app-not-installed",
			Title:  "Install the RunnerHub GitHub App",
			Detail: fmt.Sprintf("Install RunnerHub on @%s and grant access to %s.", owner, fullName),
			Action: "install_github_app",
			Href:   "/auth/github/install",
		})
		return status, fixes
	}

	priv := matched.Private
	status.Private = &priv
	status.repositoryID = matched.ID
	status.InstallationID = matched.InstallationID
	status.Account = matched.Account
	status.AccountType = matched.AccountType
	status.DefaultBranch = matched.DefaultBranch
	status.ActionsPermission = matched.ActionsPermission
	status.PermissionsKnown = matched.PermissionsKnown

	if requestedInstall > 0 && matched.InstallationID != requestedInstall {
		status.Status = "blocked"
		status.Blockers = append(status.Blockers, fmt.Sprintf("repository belongs to installation %d, not requested installation %d", matched.InstallationID, requestedInstall))
		fixes = append(fixes, onboardingFix{
			Code:   "github-installation-mismatch",
			Title:  "Use the matching GitHub App installation",
			Detail: fmt.Sprintf("Reconnect %s using installation ID %d.", fullName, matched.InstallationID),
			Action: "reconnect_repository",
			Href:   "/auth/github/install",
		})
	}
	if !matched.Private {
		status.Status = "blocked"
		status.Blockers = append(status.Blockers, "repository is public; RunnerHub trusted self-hosted runners require a private repository")
		fixes = append(fixes, onboardingFix{
			Code:   "public-repository-unsupported",
			Title:  "Use a private repository",
			Detail: "Public repositories and fork pull requests are blocked to prevent untrusted code execution on self-hosted runners.",
			Action: "select_private_repo",
		})
	}
	if matched.PermissionsKnown && !actionsPermissionSufficient(matched.ActionsPermission) {
		status.Status = "blocked"
		status.Blockers = append(status.Blockers, fmt.Sprintf("GitHub App installation lacks Actions read/write permission (observed: %q)", firstNonEmpty(matched.ActionsPermission, "none")))
		fixes = append(fixes, onboardingFix{
			Code:   "github-actions-permission",
			Title:  "Approve Actions permission on GitHub App",
			Detail: fmt.Sprintf("Approve at least Actions: read on the @%s GitHub App installation.", firstNonEmpty(matched.Account, owner)),
			Action: "approve_actions_permission",
			Href:   "/auth/github/install",
		})
	}
	return status, fixes
}

func (s *Service) evaluateBackendGitHub(ctx context.Context, owner, repoName string, requestedInstall int64, repoPools []core.RunnerPool) (onboardingGitHubStatus, []onboardingFix) {
	fullName := owner + "/" + repoName
	status := onboardingGitHubStatus{Status: "unverified", Repository: fullName}
	var fixes []onboardingFix

	installID := requestedInstall
	if installID <= 0 {
		for _, p := range repoPools {
			if p.GitHubInstallationID > 0 {
				installID = p.GitHubInstallationID
				break
			}
		}
	}
	status.InstallationID = installID

	if s.Catalog != nil {
		repo, err := s.Catalog.GetRepository(ctx, owner, repoName)
		if err == nil && !strings.EqualFold(repo.FullName, fullName) {
			err = fmt.Errorf("repository identity mismatch")
		}
		if err != nil {
			status.Status = "blocked"
			msg := safeMCPText(publicerr.Reason("onboarding preflight for "+fullName, err), 240)
			status.Blockers = append(status.Blockers, "GitHub catalog lookup failed: "+msg)
			fixes = append(fixes, onboardingFix{
				Code:   "github-repository-inaccessible",
				Title:  "Verify GitHub App repository access",
				Detail: "Confirm the RunnerHub GitHub App is installed and granted access to " + fullName + ".",
				Action: "grant_repo_access",
				Href:   "/auth/github/install",
			})
			return status, fixes
		}
		priv := repo.Private
		status.Private = &priv
		status.repositoryID = repo.ID
		status.DefaultBranch = repo.DefaultBranch
		if !repo.Private {
			status.Status = "blocked"
			status.Blockers = append(status.Blockers, "repository is public; RunnerHub trusted self-hosted runners require a private repository")
			fixes = append(fixes, onboardingFix{
				Code:   "public-repository-unsupported",
				Title:  "Use a private repository",
				Detail: "Public repositories are blocked for trusted self-hosted RunnerHub runners.",
				Action: "select_private_repo",
			})
			return status, fixes
		}
		status.Status = "ready"
		status.Warnings = append(status.Warnings, s.forkWorkflowWarnings(ctx, owner, repoName)...)
	}

	if checker, ok := s.GitHub.(githubrunner.InstallationActionsReadBackend); ok && installID > 0 {
		scope := core.GitHubScope{Kind: core.ScopeRepository, Owner: owner, Repository: repoName}
		if err := checker.CheckInstallationActionsRead(ctx, scope, installID); err != nil {
			failure := safeQueueFailure(err)
			status.Status = "blocked"
			status.Blockers = append(status.Blockers, failure.Message)
			fixes = append(fixes, onboardingFix{
				Code:   failure.Code,
				Title:  "Check GitHub App installation permissions",
				Detail: failure.Message,
				Action: "approve_actions_permission",
				Href:   "/auth/github/install",
			})
			return status, fixes
		}
		status.ActionsPermission = "read"
		status.PermissionsKnown = true
	}
	if status.Status == "unverified" {
		status.Warnings = append(status.Warnings, "Sign in with GitHub or configure GitHub App credentials to verify installation permissions.")
		fixes = append(fixes, onboardingFix{
			Code:   "github-verification-unavailable",
			Title:  "Sign in with GitHub",
			Detail: "Sign in via GitHub OAuth to verify repository visibility, installation ID, and Actions permissions.",
			Action: "sign_in_github",
			Href:   "/auth/github/login",
		})
	}
	return status, fixes
}

func findConnectedRepo(repos []githubauth.ConnectedRepository, fullName string, requestedInstall int64) (githubauth.ConnectedRepository, bool) {
	var fallback githubauth.ConnectedRepository
	foundFallback := false
	for _, repo := range repos {
		if !strings.EqualFold(strings.TrimSpace(repo.FullName), fullName) {
			continue
		}
		if requestedInstall > 0 && repo.InstallationID == requestedInstall {
			return repo, true
		}
		if !foundFallback {
			fallback = repo
			foundFallback = true
		}
	}
	return fallback, foundFallback
}

func findAccountInstallation(installs []githubauth.Installation, owner string) (githubauth.Installation, bool) {
	for _, inst := range installs {
		if strings.EqualFold(strings.TrimSpace(inst.Account), owner) {
			return inst, true
		}
	}
	return githubauth.Installation{}, false
}

func actionsPermissionSufficient(perm string) bool {
	switch strings.ToLower(strings.TrimSpace(perm)) {
	case "read", "write", "admin":
		return true
	default:
		return false
	}
}

func analyzeOnboardingLabelRoutes(
	canonicalRepo string,
	targetPool core.RunnerPool,
	repoPools []core.RunnerPool,
	allPools []core.RunnerPool,
	hosts []core.Host,
	workers []core.Worker,
	statuses map[string]scaleSetStatusResponse,
) ([]onboardingLabelRoute, []onboardingLabelRoute, bool) {
	existing := make([]onboardingLabelRoute, 0, len(repoPools))
	byLabel := map[string][]onboardingLabelRoute{}
	now := time.Now().UTC()

	for _, pool := range repoPools {
		route := buildPoolRoute(pool, hosts, workers, statuses[pool.ID], now)
		existing = append(existing, route)
		for _, lbl := range poolEffectiveLabels(pool) {
			key := strings.ToLower(lbl)
			rCopy := route
			rCopy.Label = lbl
			rCopy.RunsOnYAML = formatRunsOnYAML(lbl)
			byLabel[key] = append(byLabel[key], rCopy)
		}
	}

	routes := make([]onboardingLabelRoute, 0, len(byLabel)+1)
	keys := make([]string, 0, len(byLabel))
	for k := range byLabel {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		matches := byLabel[k]
		// A pool that was moved to a shared pool stays stored but disabled. It
		// answers nothing, so it cannot make the label ambiguous.
		enabled := 0
		for _, match := range matches {
			if !match.Disabled {
				enabled++
			}
		}
		if enabled > 1 {
			for i := range matches {
				if matches[i].Disabled {
					continue
				}
				matches[i].Conflict = true
				matches[i].Status = "conflict"
				matches[i].Detail = fmt.Sprintf("Multiple pools serve %q for %s; keep one active pool per runs-on label.", matches[i].Label, canonicalRepo)
			}
		}
		routes = append(routes, matches...)
	}

	targetConflict := checkTargetLabelConflict(targetPool, repoPools, allPools)
	targetLabel := strings.TrimSpace(targetPool.ScaleSetName)
	if targetLabel != "" && len(byLabel[strings.ToLower(targetLabel)]) == 0 {
		routes = append(routes, onboardingLabelRoute{
			Label:      targetLabel,
			ScopeKind:  core.ScopeRepository,
			Isolation:  targetPool.Isolation,
			RunsOnYAML: formatRunsOnYAML(targetLabel),
			Status:     "missing",
			Detail:     fmt.Sprintf("No active pool serves %q yet; connecting will create this repository scale set.", targetLabel),
		})
	}
	return existing, routes, targetConflict
}

func buildPoolRoute(pool core.RunnerPool, hosts []core.Host, workers []core.Worker, status scaleSetStatusResponse, now time.Time) onboardingLabelRoute {
	label := strings.TrimSpace(pool.ScaleSetName)
	if label == "" && len(pool.Labels) > 0 {
		label = strings.TrimSpace(pool.Labels[0])
	}
	if label == "" {
		label = "runnerhub"
	}
	ev := queueListenerEvidence(pool, status, now)
	eligible := countEligibleHosts(hosts, workers, pool)

	route := onboardingLabelRoute{
		Label:              label,
		PoolID:             pool.ID,
		PoolName:           safeMCPText(pool.Name, 100),
		ScopeKind:          pool.Scope.Kind,
		Isolation:          pool.Isolation,
		InstallationID:     pool.GitHubInstallationID,
		Disabled:           pool.ScaleSetDisabled,
		ListenerState:      ev.ListenerState,
		ListenerDetail:     safeMCPText(status.Detail, 240),
		EligibleHostCount:  eligible,
		WorkflowRestricted: len(pool.AllowedWorkflows) > 0,
		RunsOnYAML:         formatRunsOnYAML(label),
		Status:             "ready",
	}
	switch {
	case pool.ScaleSetDisabled:
		route.Status = "disabled"
		route.Detail = "Pool is disabled; re-enable it to register its scale-set listener."
	case pool.GitHubInstallationID <= 0:
		route.Status = "blocked"
		route.Detail = missingInstallationDetail(pool)
	case ev.ListenerState == "error" || ev.ListenerState == "backing_off":
		route.Status = "blocked"
		route.Detail = firstNonEmpty(route.ListenerDetail, "Scale-set listener is reporting errors.")
	case eligible == 0:
		route.Status = "blocked"
		route.Detail = "No online host currently matches this pool's capabilities and resource reservation."
		if countEligibleHosts(core.IgnoreAvailability(hosts), workers, pool) > 0 {
			route.Detail = "Matching hosts are outside their availability schedules or in maintenance windows."
		}
	case ev.ListenerState != "ready":
		route.Status = "pending"
		route.Detail = "Listener state is " + ev.ListenerState + "; wait for readiness before dispatching workflows."
	}
	return route
}

func poolEffectiveLabels(pool core.RunnerPool) []string {
	seen := map[string]bool{}
	var out []string
	add := func(v string) {
		v = strings.TrimSpace(v)
		if v == "" {
			return
		}
		k := strings.ToLower(v)
		if !seen[k] {
			seen[k] = true
			out = append(out, v)
		}
	}
	add(pool.ScaleSetName)
	for _, lbl := range pool.Labels {
		add(lbl)
	}
	if len(out) == 0 {
		out = append(out, "runnerhub")
	}
	return out
}

func checkTargetLabelConflict(target core.RunnerPool, repoPools, allPools []core.RunnerPool) bool {
	for _, candidate := range allPools {
		if candidate.ScaleSetDisabled {
			continue
		}
		if candidate.Scope.Kind == core.ScopeOrganization && poolsHaveRoutingConflict(candidate, target) {
			return true
		}
	}
	_ = repoPools
	return false
}

func countEligibleHosts(hosts []core.Host, workers []core.Worker, pool core.RunnerPool) int {
	count := 0
	for _, decision := range scheduler.EvaluateHosts(hosts, workers, pool) {
		if decision.Host.State != core.HostArchived && decision.Reason == "" {
			count++
		}
	}
	return count
}

func evaluateOnboardingHosts(hosts []core.Host, workers []core.Worker, pool core.RunnerPool, reqOS, reqArch string) ([]onboardingHostCapabilityCheck, int) {
	unavailable := make(map[string]*core.HostUnavailability)
	activeHosts := make([]core.Host, 0, len(hosts))
	for _, h := range hosts {
		if h.State != core.HostArchived {
			activeHosts = append(activeHosts, h)
			unavailable[h.ID] = h.Unavailable
		}
	}
	activeHosts = core.IgnoreAvailability(activeHosts)
	decisions := scheduler.EvaluateHosts(activeHosts, workers, pool)
	accounting := scheduler.SummarizeHosts(activeHosts, workers)
	checks := make([]onboardingHostCapabilityCheck, 0, len(decisions))
	eligible := 0

	for _, d := range decisions {
		h := d.Host
		mismatches, reason := classifyHostMismatches(h, pool, d.Reason, reqOS, reqArch)
		ok := len(mismatches) == 0
		if ok {
			eligible++
		}
		acc := accounting[h.ID]
		avail := remainingHostResources(acc.SchedulableCapacity(), acc.Reserved)
		checks = append(checks, onboardingHostCapabilityCheck{
			HostID:            h.ID,
			HostName:          safeMCPText(firstNonEmpty(h.Name, h.ID), 100),
			Provider:          h.Provider,
			OS:                h.OS,
			Architecture:      h.Architecture,
			State:             h.State,
			Eligible:          ok,
			Unavailable:       unavailable[h.ID],
			Mismatches:        mismatches,
			Reason:            reason,
			EffectiveRequest:  scheduler.EffectivePoolResources(h, pool),
			AvailableCapacity: avail,
			AggregateDinD:     scheduler.HostSupportsAggregateResourceGroups(h),
		})
	}
	return checks, eligible
}

func classifyHostMismatches(h core.Host, pool core.RunnerPool, schedulerReason, reqOS, reqArch string) ([]string, string) {
	var mismatches []string
	var reasons []string
	add := func(cat, msg string) {
		if !slices.Contains(mismatches, cat) {
			mismatches = append(mismatches, cat)
		}
		if msg != "" {
			reasons = append(reasons, msg)
		}
	}
	if h.State != core.HostOnline {
		add("offline", "host state is "+string(h.State))
	}
	if h.SchedulingDisabled {
		add("scheduling-disabled", "host scheduling is paused")
	}
	if (pool.Isolation == core.IsolationContainerTrusted || pool.Isolation == core.IsolationContainerDinD) && h.Provider != "docker" {
		add("docker", fmt.Sprintf("host provider is %q, requires docker", h.Provider))
	}
	if pool.Isolation == core.IsolationContainerDinD && h.Tags["isolation.container-dind"] != "true" {
		add("dind", "host does not allow privileged Docker-in-Docker (isolation.container-dind=true missing)")
	}
	if reqOS != "" && !strings.EqualFold(strings.TrimSpace(h.OS), reqOS) {
		add("os", fmt.Sprintf("host OS is %q, requires %q", firstNonEmpty(h.OS, "unknown"), reqOS))
	}
	if reqArch != "" && !strings.EqualFold(strings.TrimSpace(h.Architecture), reqArch) {
		add("arch", fmt.Sprintf("host architecture is %q, requires %q", firstNonEmpty(h.Architecture, "unknown"), reqArch))
	}
	if core.IsAndroidEmulatorPool(pool) && (h.Provider != "process" || !strings.EqualFold(h.OS, "linux") || !strings.EqualFold(h.Architecture, "amd64") || h.SystemTags[core.AndroidEmulatorCapabilityTag] != "true") {
		add("kvm", "Android emulator requires a Linux amd64 native process host with verified hardware.kvm")
	}
	if missing := missingSelectorTags(h.Tags, pool.HostSelector); len(missing) > 0 {
		add("tags", "missing required host tag(s): "+strings.Join(missing, ", "))
	}
	if strings.Contains(schedulerReason, "exhausted") {
		add("resources", schedulerReason)
	} else if schedulerReason != "" && len(reasons) == 0 {
		add("capability", schedulerReason)
	}
	return mismatches, strings.Join(reasons, "; ")
}

func missingSelectorTags(tags, selector map[string]string) []string {
	var missing []string
	for k, want := range selector {
		if tags[k] != want {
			missing = append(missing, k+"="+want)
		}
	}
	sort.Strings(missing)
	return missing
}

func remainingHostResources(cap, used core.Resources) core.Resources {
	sub := func(total, reserved int64) int64 {
		if total <= 0 || reserved < 0 || reserved >= total {
			return 0
		}
		return total - reserved
	}
	gpus := max(cap.GPUs-used.GPUs, 0)
	return core.Resources{
		CPUMillis:   sub(cap.CPUMillis, used.CPUMillis),
		MemoryBytes: sub(cap.MemoryBytes, used.MemoryBytes),
		DiskBytes:   sub(cap.DiskBytes, used.DiskBytes),
		GPUs:        gpus,
	}
}

func evaluateOnboardingProfiles(
	owner, repo string,
	pol interface{ ValidatePool(core.RunnerPool) error },
	egressErr func(onboardingTargetSpec) error,
	ghStatus onboardingGitHubStatus,
	repoPools []core.RunnerPool,
	hosts []core.Host,
	workers []core.Worker,
) []onboardingProfilePreview {
	presets := []string{"standard", "publisher", "vercel", "fast", "android-emulator", "windows"}
	out := make([]onboardingProfilePreview, 0, len(presets))
	publicRepo := ghStatus.Private != nil && !*ghStatus.Private

	for _, name := range presets {
		spec := presetTargetSpec(owner, repo, name)
		checks, eligible := evaluateOnboardingHosts(hosts, workers, spec.Pool, spec.OS, spec.Arch)
		_ = checks
		var blockers []string
		status := "ready"
		if publicRepo {
			status = "unsupported"
			blockers = append(blockers, "public repositories are unsupported for trusted self-hosted runners")
		}
		if err := pol.ValidatePool(spec.Pool); err != nil {
			status = "unsupported"
			blockers = append(blockers, err.Error())
		}
		if err := egressErr(spec); err != nil {
			if status == "ready" {
				status = "blocked"
			}
			blockers = append(blockers, err.Error())
		}
		if eligible == 0 {
			if status == "ready" {
				status = "blocked"
			}
			blockers = append(blockers, noHostBlockerSummary(spec))
		}
		configured := slices.ContainsFunc(repoPools, func(p core.RunnerPool) bool {
			return !p.ScaleSetDisabled && p.GitHubInstallationID > 0 && strings.EqualFold(firstNonEmpty(p.ScaleSetName, "runnerhub"), spec.Pool.ScaleSetName)
		})
		out = append(out, onboardingProfilePreview{
			Profile:           spec.Profile,
			Label:             spec.Pool.ScaleSetName,
			RunsOnYAML:        formatRunsOnYAML(spec.Pool.ScaleSetName),
			Isolation:         spec.Pool.Isolation,
			RequiredTags:      spec.Tags,
			RequiredOS:        spec.OS,
			RequiredArch:      spec.Arch,
			Resources:         spec.Pool.Resources,
			MaxConcurrency:    spec.Pool.MaxConcurrency,
			Ready:             status == "ready" && ghStatus.Status != "blocked",
			Status:            status,
			AlreadyConfigured: configured,
			EligibleHostCount: eligible,
			Blockers:          blockers,
		})
	}
	return out
}

func noHostBlockerSummary(spec onboardingTargetSpec) string {
	switch spec.Profile {
	case "publisher":
		return "no online Docker host supports DinD with sufficient CPU/RAM/disk"
	case "android-emulator":
		return "requires an online Linux amd64 native process host with verified hardware.kvm and android-emulator tag"
	case "windows":
		return "requires an online native Windows amd64 host"
	default:
		if len(spec.Tags) > 0 {
			return "no online host satisfies required tags (" + strings.Join(spec.Tags, ", ") + ") and capacity"
		}
		return "no online compatible host with sufficient capacity"
	}
}

func buildOnboardingFixes(
	ghStatus onboardingGitHubStatus,
	ghFixes []onboardingFix,
	target onboardingTargetSpec,
	policyErr error,
	egressErr error,
	repoPools []core.RunnerPool,
	routes []onboardingLabelRoute,
	targetConflict bool,
	hostChecks []onboardingHostCapabilityCheck,
	eligibleHosts int,
) []onboardingFix {
	fixes := append([]onboardingFix(nil), ghFixes...)
	seen := map[string]bool{}
	for _, f := range fixes {
		seen[f.Code] = true
	}
	add := func(f onboardingFix) {
		if !seen[f.Code] {
			seen[f.Code] = true
			fixes = append(fixes, f)
		}
	}

	if target.ConfigErr != nil {
		add(onboardingFix{Code: "invalid-pool-config", Title: "Fix pool configuration", Detail: target.ConfigErr.Error(), Action: "edit_pool_settings"})
	}
	if policyErr != nil {
		add(onboardingFix{Code: "policy-blocked", Title: "Blocked by control-plane policy", Detail: policyErr.Error(), Action: "adjust_policy_or_profile"})
	}
	if egressErr != nil {
		add(onboardingFix{Code: "restricted-network-profile", Title: "Ask an admin to add this pool", Detail: egressErr.Error(), Action: "ask_admin"})
	}
	if targetConflict {
		add(onboardingFix{
			Code:   "label-routing-conflict",
			Title:  "Choose a distinct runs-on label",
			Detail: fmt.Sprintf("An active organization pool already serves %q for this repository.", target.Pool.ScaleSetName),
			Action: "choose_distinct_label",
		})
	}
	for _, pool := range repoPools {
		if !pool.ScaleSetDisabled && pool.GitHubInstallationID <= 0 {
			add(onboardingFix{
				Code:   "pool-installation-missing",
				Title:  "Restore missing GitHub installation mapping",
				Detail: fmt.Sprintf("Pool %s (%s) has no githubInstallationId; reconnect this repository to register its scale set.", pool.Name, firstNonEmpty(pool.ScaleSetName, "runnerhub")),
				Action: "reconnect_repository",
				Href:   "#repositories-section",
			})
		}
	}
	for _, r := range routes {
		if r.Conflict {
			add(onboardingFix{Code: "duplicate-label-route", Title: "Resolve duplicate label route", Detail: r.Detail, Action: "choose_distinct_label"})
		}
	}
	if eligibleHosts == 0 {
		addHostMismatchFixes(add, target, hostChecks)
	}
	_ = ghStatus
	return fixes
}

func addHostMismatchFixes(add func(onboardingFix), target onboardingTargetSpec, hostChecks []onboardingHostCapabilityCheck) {
	if len(hostChecks) == 0 {
		add(onboardingFix{
			Code:   "no-hosts-enrolled",
			Title:  "Enroll a compute host",
			Detail: "No active RunnerHub hosts are enrolled. Add a compatible machine under Compute.",
			Action: "enroll_host",
			Href:   "#compute-section",
		})
		return
	}
	cats := map[string]bool{}
	for _, hc := range hostChecks {
		for _, m := range hc.Mismatches {
			cats[m] = true
		}
	}
	if cats["docker"] {
		add(onboardingFix{Code: "missing-docker-host", Title: "Enroll or target a Docker host", Detail: "Container isolation requires an online Docker agent host.", Action: "enroll_docker_host", Href: "#compute-section"})
	}
	if cats["dind"] {
		add(onboardingFix{Code: "dind-host-required", Title: "Enable DinD on a Docker host", Detail: "Docker-in-Docker workloads require a Docker host enrolled with privileged publisher support (isolation.container-dind=true).", Action: "enable_dind", Href: "#compute-section"})
	}
	if cats["os"] || cats["arch"] {
		add(onboardingFix{Code: "os-arch-mismatch", Title: "Enroll a host matching target OS and architecture", Detail: fmt.Sprintf("Target requires os=%s arch=%s; RunnerHub will not route incompatible OS/architecture jobs to Linux hosts.", firstNonEmpty(target.OS, "any"), firstNonEmpty(target.Arch, "any")), Action: "enroll_matching_host", Href: "#compute-section"})
	}
	if cats["kvm"] {
		add(onboardingFix{Code: "kvm-host-required", Title: "Provision a native Linux amd64 KVM host", Detail: "Android emulator pools require a native process agent on Linux amd64 with verified /dev/kvm (hardware.kvm=true).", Action: "enroll_kvm_host", Href: "#compute-section"})
	}
	if cats["tags"] {
		add(onboardingFix{Code: "missing-host-tags", Title: "Apply required machine tags", Detail: "Tag an online host with: " + strings.Join(target.Tags, ", ") + ".", Action: "add_machine_tags", Href: "#compute-section"})
	}
	if cats["resources"] {
		add(onboardingFix{Code: "insufficient-host-capacity", Title: "Adjust CPU/RAM/disk reservation or add capacity", Detail: "No online host has enough free capacity for the requested runner reservation.", Action: "reduce_resources", Href: "#compute-section"})
	}
	if cats["offline"] || cats["scheduling-disabled"] {
		add(onboardingFix{Code: "hosts-offline-or-paused", Title: "Bring an enrolled host online and resume scheduling", Detail: "Existing hosts are offline or have scheduling paused.", Action: "check_hosts", Href: "#compute-section"})
	}
}
