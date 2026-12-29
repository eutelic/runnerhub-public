package api

import (
	"errors"
	"fmt"
	"github.com/eutelic/runnerhub/internal/auth"
	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/images"
	"github.com/eutelic/runnerhub/internal/scheduler"
	"net/http"
	"strings"
	"time"
)

func sameStringMap(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}
func resourceLearningConfigChanged(before, after core.RunnerPool) bool {
	return before.Resources.CPUMillis != after.Resources.CPUMillis ||
		before.Resources.MemoryBytes != after.Resources.MemoryBytes ||
		before.Resources.GPUs != after.Resources.GPUs ||
		before.Isolation != after.Isolation ||
		before.Image != after.Image ||
		!sameStringMap(before.HostSelector, after.HostSelector)
}
func resetLearningForConfigChange(before *core.RunnerPool, after *core.RunnerPool) {
	if before == nil || after == nil {
		return
	}
	// Enabling automation should never immediately act on an arbitrary backlog
	// gathered while the feature was off. Begin with a fresh cohort.
	enabledNow := !before.AutoTuneResources && after.AutoTuneResources
	if resourceLearningConfigChanged(*before, *after) || enabledNow {
		after.LearningResetAt = time.Now().UTC()
	}
}
func (s *Service) resetPoolLearning(w http.ResponseWriter, r *http.Request) {
	s.poolMutationMu.Lock()
	defer s.poolMutationMu.Unlock()
	p, err := s.Store.GetPool(r.Context(), r.PathValue("id"))
	if err != nil {
		problem(w, 404, err)
		return
	}
	if p.Scope.Kind == core.ScopeOrganization {
		var ok bool
		if r, ok = s.requireOrganizationOwner(w, r); !ok {
			return
		}
	}
	p.LearningResetAt = time.Now().UTC()
	if err := s.storePool(r, p); err != nil {
		problem(w, 500, err)
		return
	}
	_ = s.Store.AppendAudit(r.Context(), core.AuditEvent{Actor: actor(r.Context()), Action: "reset_resource_learning", ResourceType: "pool", ResourceID: p.ID, Result: "ok", SafeDetail: "resource learning reset; historical worker records retained"})
	writeJSON(w, 200, map[string]any{"poolId": p.ID, "resetAt": p.LearningResetAt})
}

type warmSettingsRequest struct {
	MinIdle           *int `json:"minIdle,omitempty"`
	MaxIdleAgeSeconds *int `json:"maxIdleAgeSeconds,omitempty"`
	AdaptiveWarmMax   *int `json:"adaptiveWarmMax,omitempty"`
}

func (in warmSettingsRequest) apply(p *core.RunnerPool) {
	if in.MinIdle != nil {
		p.MinIdle = *in.MinIdle
	}
	if in.MaxIdleAgeSeconds != nil {
		p.MaxIdleAgeSeconds = *in.MaxIdleAgeSeconds
	}
	if in.AdaptiveWarmMax != nil {
		p.AdaptiveWarmMax = *in.AdaptiveWarmMax
	}
}

func (s *Service) allowWarmEdit(w http.ResponseWriter, r *http.Request, in warmSettingsRequest) bool {
	if (in.MinIdle != nil || in.MaxIdleAgeSeconds != nil || in.AdaptiveWarmMax != nil) && !s.canEditWarmSettings(r) {
		problem(w, http.StatusForbidden, errors.New("admin role required to update warm runner settings"))
		return false
	}
	return true
}

type updatePoolResourcesRequest struct {
	warmSettingsRequest
	egressSettingsRequest
	Resources         core.Resources     `json:"resources,omitempty"`
	MaxConcurrency    int                `json:"maxConcurrency,omitempty"`
	Isolation         core.IsolationMode `json:"isolation,omitempty"`
	AutoTuneResources *bool              `json:"autoTuneResources,omitempty"`
	AdmissionWeight   *int               `json:"admissionWeight,omitempty"`
}

var errAdmissionWeightAdmin = errors.New("admin role required to update the admission weight")

// setAdmissionWeight stores the default as an omitted field, so pools that
// never use weights keep the record that older controllers wrote.
func setAdmissionWeight(p *core.RunnerPool, weight int) error {
	if weight < 1 || weight > core.MaxAdmissionWeight {
		return fmt.Errorf("admission weight must be between 1 and %d", core.MaxAdmissionWeight)
	}
	if weight == 1 {
		weight = 0
	}
	p.AdmissionWeight = weight
	return nil
}

func (s *Service) canEditWarmSettings(r *http.Request) bool {
	return s.Auth == nil || auth.PrincipalFrom(r.Context()).IsAdmin()
}

func (s *Service) updatePoolResources(w http.ResponseWriter, r *http.Request) {
	s.poolMutationMu.Lock()
	defer s.poolMutationMu.Unlock()
	p, err := s.Store.GetPool(r.Context(), r.PathValue("id"))
	if err != nil {
		problem(w, 404, err)
		return
	}
	if p.Scope.Kind == core.ScopeOrganization {
		var ok bool
		if r, ok = s.requireOrganizationOwner(w, r); !ok {
			return
		}
	}
	before := p
	var in updatePoolResourcesRequest
	if !s.decodePoolEdit(w, r, &in) {
		return
	}
	if !s.allowWarmEdit(w, r, in.warmSettingsRequest) {
		return
	}
	in.apply(&p)
	in.applyEgress(&p)
	if in.AdmissionWeight != nil {
		if !s.canEditWarmSettings(r) {
			problem(w, http.StatusForbidden, errAdmissionWeightAdmin)
			return
		}
		if err := setAdmissionWeight(&p, *in.AdmissionWeight); err != nil {
			problem(w, 400, err)
			return
		}
	}
	if !core.NonNegative(in.Resources) {
		problem(w, 400, errors.New("resource requests cannot be negative"))
		return
	}
	if in.MaxConcurrency < 0 {
		problem(w, 400, errors.New("max concurrency cannot be negative"))
		return
	}
	if in.Resources.CPUMillis > 0 {
		p.Resources.CPUMillis = in.Resources.CPUMillis
	}
	if in.Resources.MemoryBytes > 0 {
		p.Resources.MemoryBytes = in.Resources.MemoryBytes
	}
	if in.Resources.DiskBytes > 0 {
		p.Resources.DiskBytes = in.Resources.DiskBytes
	}
	if in.Resources.GPUs > 0 {
		p.Resources.GPUs = in.Resources.GPUs
	}
	if in.MaxConcurrency > 0 {
		p.MaxConcurrency = in.MaxConcurrency
	}
	if in.Isolation != "" {
		if p.Scope.Kind == core.ScopeOrganization && p.Isolation != in.Isolation {
			problem(w, http.StatusForbidden, errors.New("use organization-pools to change shared pool isolation"))
			return
		}
		p.Isolation = in.Isolation
	}
	if in.AutoTuneResources != nil {
		p.AutoTuneResources = *in.AutoTuneResources
	}
	resetLearningForConfigChange(&before, &p)
	if err := core.ValidateRunnerPoolUpdate(before, p); err != nil {
		problem(w, 400, err)
		return
	}
	if err := s.Policy.ValidatePool(p); err != nil {
		problem(w, 403, err)
		return
	}
	notice, ok := s.commitPoolUpdate(w, r, before, p)
	if !ok {
		return
	}
	adaptive := ""
	if before.AdaptiveWarmMax != 0 || p.AdaptiveWarmMax != 0 {
		adaptive = fmt.Sprintf(" adaptiveWarmMax=%d", p.AdaptiveWarmMax)
	}
	_ = s.Store.AppendAudit(r.Context(), core.AuditEvent{Actor: actor(r.Context()), Action: "update_pool_resources", ResourceType: "pool", ResourceID: p.ID, Result: "ok", SafeDetail: fmt.Sprintf("cpu=%dm memory=%d max=%d isolation=%s minIdle=%d maxIdleAgeSeconds=%d admissionWeight=%d", p.Resources.CPUMillis, p.Resources.MemoryBytes, p.MaxConcurrency, p.Isolation, p.MinIdle, p.MaxIdleAgeSeconds, p.AdmissionTurnSize()) + adaptive + " " + egressAuditDetail(p)})
	writeJSON(w, 200, savedPool{p, notice})
}

// commitPoolUpdate verifies and saves an edit to an existing pool. The
// GitHub preflight always runs and fails closed without a catalog. An
// organization pool also gets the shared-pool checks used by onboarding and
// is committed under the admission lock so in-flight admissions are fenced.
// The notice tells an admin when a looser profile gets around a restriction.
func (s *Service) commitPoolUpdate(w http.ResponseWriter, r *http.Request, before, p core.RunnerPool) (notice string, ok bool) {
	pools, err := s.Store.ListPools(r.Context())
	if err != nil {
		problem(w, http.StatusInternalServerError, err)
		return "", false
	}
	if p.Scope.Kind == core.ScopeOrganization {
		if err := s.checkOrganizationPool(p, pools); err != nil {
			problem(w, http.StatusConflict, err)
			return "", false
		}
	}
	posture, err := s.inspectSecurity(r.Context(), p)
	if !checkPoolWrite(w, posture, err) {
		return "", false
	}
	if p.AllowsMoreEgress(before) {
		notice = s.egressNotice(r, p, s.identifyRestrictedPools(r.Context(), p, pools))
	}
	if err := s.storePool(r, p); err != nil {
		problem(w, http.StatusInternalServerError, err)
		return "", false
	}
	return notice, true
}

func (s *Service) storePool(r *http.Request, p core.RunnerPool) error {
	if p.Scope.Kind == core.ScopeOrganization {
		return s.saveOrganizationPool(r, p)
	}
	return s.savePool(r.Context(), p)
}

// savedPool is the reply to a saved pool.
type savedPool struct {
	core.RunnerPool
	Notice string `json:"notice,omitempty"`
}

type connectRepositoryRequest struct {
	warmSettingsRequest
	egressSettingsRequest
	InstallationID    int64              `json:"installationId"`
	Repository        string             `json:"repository"`
	ScaleSetName      string             `json:"scaleSetName,omitempty"`
	MaxConcurrency    int                `json:"maxConcurrency,omitempty"`
	Isolation         core.IsolationMode `json:"isolation,omitempty"`
	Resources         core.Resources     `json:"resources,omitempty"`
	AutoTuneResources *bool              `json:"autoTuneResources,omitempty"`
	// CreateOnly refuses to change a repository that is already connected, for
	// callers that offer "Connect" and may be looking at an outdated pool list.
	CreateOnly bool `json:"createOnly,omitempty"`
}

func normalizeConnectResources(requested, fallback core.Resources) core.Resources {
	if fallback.CPUMillis <= 0 {
		fallback.CPUMillis = 2500
	}
	if fallback.MemoryBytes <= 0 {
		fallback.MemoryBytes = 4 << 30
	}
	if fallback.DiskBytes <= 0 {
		fallback.DiskBytes = 20 << 30
	}
	if requested.CPUMillis > 0 {
		fallback.CPUMillis = requested.CPUMillis
	}
	if requested.MemoryBytes > 0 {
		fallback.MemoryBytes = requested.MemoryBytes
	}
	if requested.DiskBytes > 0 {
		fallback.DiskBytes = requested.DiskBytes
	}
	if requested.GPUs > 0 {
		fallback.GPUs = requested.GPUs
	}
	return fallback
}
func runnerPoolName(parts ...string) string {
	raw := strings.ToLower(strings.Join(parts, "-"))
	var b strings.Builder
	hyphen := false
	for _, r := range raw {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
			hyphen = false
			continue
		}
		if b.Len() > 0 && !hyphen {
			b.WriteByte('-')
			hyphen = true
		}
	}
	name := strings.Trim(b.String(), "-")
	if name == "" {
		name = "runnerhub"
	}
	if len(name) > 63 {
		name = strings.TrimRight(name[:63], "-")
		if name == "" {
			name = "runnerhub"
		}
	}
	return name
}

const publisherScaleSetName = "runnerhub-publisher"
const defaultPublisherMaxConcurrency = 2

func publisherMaxConcurrency(requested int, existing *core.RunnerPool) int {
	if requested > 0 {
		return requested
	}
	if existing != nil && existing.MaxConcurrency > 0 {
		return existing.MaxConcurrency
	}
	return defaultPublisherMaxConcurrency
}
func isPublisherPool(p core.RunnerPool) bool {
	if strings.EqualFold(strings.TrimSpace(p.ScaleSetName), publisherScaleSetName) {
		return true
	}
	for _, label := range p.Labels {
		if strings.EqualFold(strings.TrimSpace(label), publisherScaleSetName) {
			return true
		}
	}
	return false
}
func isStandardPool(p core.RunnerPool) bool {
	name := strings.ToLower(strings.TrimSpace(p.ScaleSetName))
	if name == "" {
		for _, label := range p.Labels {
			if strings.EqualFold(strings.TrimSpace(label), "runnerhub") {
				return true
			}
		}
		return true
	}
	return name == "runnerhub"
}
func profileName(raw string) (string, error) {
	name := strings.ToLower(strings.TrimSpace(raw))
	if name == "" {
		return "", errors.New("profile name is required")
	}
	if !strings.HasPrefix(name, "runnerhub-") {
		name = "runnerhub-" + name
	}
	if name == "runnerhub-publisher" {
		return "", errors.New("runnerhub-publisher is reserved")
	}
	if len(name) > 64 {
		return "", errors.New("profile name is too long")
	}
	for _, r := range name {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' || r == '_' || r == '.' {
			continue
		}
		return "", errors.New("profile name contains unsupported characters")
	}
	return name, nil
}

func profileIsolation(requested core.IsolationMode, existing *core.RunnerPool) (core.IsolationMode, error) {
	isolation := requested
	if isolation == "" && existing != nil {
		isolation = existing.Isolation
	}
	if isolation == "" {
		isolation = core.IsolationContainerTrusted
	}
	if isolation != core.IsolationContainerTrusted && isolation != core.IsolationContainerDinD && isolation != core.IsolationHostPersistent {
		return "", errors.New("custom runner profile isolation must be container-trusted, container-dind, or host-persistent")
	}
	return isolation, nil
}

// A native process profile has direct access to the host OS account and must
// not be selectable as a generic alternative to the isolated Docker profiles.
func requireDedicatedNativeProfile(name string, isolation core.IsolationMode) error {
	if isolation == core.IsolationHostPersistent && name != core.AndroidEmulatorScaleSet && name != windowsScaleSetName {
		return errors.New("host-persistent native execution requires a dedicated Android emulator or Windows profile")
	}
	if name == windowsScaleSetName && isolation != core.IsolationHostPersistent {
		return errors.New("runnerhub-windows requires host-persistent isolation on a native Windows host")
	}
	return nil
}

const windowsScaleSetName = "runnerhub-windows"

func windowsProfileSelector(name string, selector map[string]string) map[string]string {
	if name != windowsScaleSetName {
		return selector
	}
	if selector == nil {
		selector = map[string]string{}
	}
	selector["os"] = "windows"
	selector["arch"] = "amd64"
	return selector
}
func normalizePublisherResources(requested, fallback core.Resources) core.Resources {
	if fallback.CPUMillis <= 0 {
		fallback.CPUMillis = 2500
	}
	if fallback.MemoryBytes <= 0 {
		fallback.MemoryBytes = 8 << 30
	}
	if fallback.DiskBytes <= 0 {
		fallback.DiskBytes = 40 << 30
	}
	if requested.CPUMillis > 0 {
		fallback.CPUMillis = requested.CPUMillis
	}
	if requested.MemoryBytes > 0 {
		fallback.MemoryBytes = requested.MemoryBytes
	}
	if requested.DiskBytes > 0 {
		fallback.DiskBytes = requested.DiskBytes
	}
	if requested.GPUs > 0 {
		fallback.GPUs = requested.GPUs
	}
	return fallback
}

type configurePublisherRepositoryRequest struct {
	egressSettingsRequest
	InstallationID    int64          `json:"installationId"`
	Repository        string         `json:"repository"`
	Enabled           bool           `json:"enabled"`
	MaxConcurrency    int            `json:"maxConcurrency,omitempty"`
	Resources         core.Resources `json:"resources,omitempty"`
	AutoTuneResources *bool          `json:"autoTuneResources,omitempty"`
}

func (s *Service) configurePublisherRepository(w http.ResponseWriter, r *http.Request) {
	s.poolMutationMu.Lock()
	defer s.poolMutationMu.Unlock()
	if s.GitHubAuth == nil {
		problem(w, 503, errors.New("github browser authentication is not configured"))
		return
	}
	var in configurePublisherRepositoryRequest
	if !s.decodePoolEdit(w, r, &in) {
		return
	}
	if !core.NonNegative(in.Resources) {
		problem(w, 400, errors.New("resource requests cannot be negative"))
		return
	}
	if in.MaxConcurrency < 0 {
		problem(w, 400, errors.New("max concurrency cannot be negative"))
		return
	}
	repo, err := s.GitHubAuth.ValidateRepository(r, in.InstallationID, in.Repository)
	if err != nil {
		problem(w, 403, err)
		return
	}
	if !repo.Private {
		problem(w, 403, errors.New("RunnerHub publisher runners require a private repository"))
		return
	}
	parts := strings.Split(repo.FullName, "/")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		problem(w, 400, errors.New("github returned an invalid repository name"))
		return
	}
	pools, err := s.Store.ListPools(r.Context())
	if err != nil {
		problem(w, 500, err)
		return
	}
	existing := repositoryPool(pools, parts[0], parts[1], repo.ID, isPublisherPool)
	if !in.Enabled {
		if existing == nil {
			writeJSON(w, 200, map[string]any{"enabled": false})
			return
		}
		existing = storedPool(pools, existing.ID)
		existing.GitHubInstallationID = 0
		existing.ScaleSetDisabled = true
		if err := s.savePool(r.Context(), *existing); err != nil {
			problem(w, 500, err)
			return
		}
		_, _ = s.setScaleSetStatus(existing.ID, "disabled", "publisher disabled")
		_ = s.Store.AppendAudit(r.Context(), core.AuditEvent{Actor: actor(r.Context()), Action: "disable_publisher", ResourceType: "pool", ResourceID: existing.ID, Result: "ok", SafeDetail: repo.FullName})
		writeJSON(w, 200, map[string]any{"enabled": false, "pool": existing})
		return
	}
	max := publisherMaxConcurrency(in.MaxConcurrency, existing)
	fallback := core.Resources{}
	if existing != nil {
		fallback = existing.Resources
	}
	resources := normalizePublisherResources(in.Resources, fallback)
	p := core.RunnerPool{}
	if existing != nil {
		p = *existing
	} else {
		p = core.RunnerPool{ID: "pool-" + randomID(), Name: runnerPoolName(parts[0], parts[1], "publisher"), Scope: core.GitHubScope{Kind: core.ScopeRepository, Owner: parts[0], Repository: parts[1]}, RunnerGroupID: 1, Image: images.DefaultRunnerImage}
	}
	p.Name = runnerPoolName(parts[0], parts[1], "publisher")
	p.Labels = []string{publisherScaleSetName}
	p.Isolation = core.IsolationContainerDinD
	p.Resources = resources
	p.MaxConcurrency = max
	in.applyEgress(&p)
	p.GitHubInstallationID = in.InstallationID
	p.ScaleSetDisabled = false
	p.ScaleSetName = publisherScaleSetName
	if in.AutoTuneResources != nil {
		p.AutoTuneResources = *in.AutoTuneResources
	}
	resetLearningForConfigChange(existing, &p)
	if existing != nil {
		err = core.ValidateRunnerPoolUpdate(*existing, p)
	} else {
		err = core.ValidateRunnerPool(p)
	}
	if err != nil {
		problem(w, 400, err)
		return
	}
	if err := s.Policy.ValidatePool(p); err != nil {
		problem(w, 403, fmt.Errorf("publisher runners unavailable: %w", err))
		return
	}
	egressNotice, ok := s.checkRepositoryPool(w, r, &p, pools)
	if !ok {
		return
	}
	if err := s.savePool(r.Context(), p); err != nil {
		problem(w, 500, err)
		return
	}
	_, _ = s.setScaleSetStatus(p.ID, "pending", "waiting for publisher scale-set listener")
	_ = s.Store.AppendAudit(r.Context(), core.AuditEvent{Actor: actor(r.Context()), Action: "enable_publisher", ResourceType: "pool", ResourceID: p.ID, Result: "ok", SafeDetail: repo.FullName + " " + egressAuditDetail(p)})
	out := map[string]any{"enabled": true, "pool": p}
	if egressNotice != "" {
		out["notice"] = egressNotice
	}
	writeJSON(w, 202, out)
}

type configureRunnerProfileRequest struct {
	egressSettingsRequest
	InstallationID    int64              `json:"installationId"`
	Repository        string             `json:"repository"`
	Name              string             `json:"name"`
	Enabled           bool               `json:"enabled"`
	ValidateOnly      bool               `json:"validateOnly,omitempty"`
	Tags              []string           `json:"tags,omitempty"`
	Isolation         core.IsolationMode `json:"isolation,omitempty"`
	MaxConcurrency    int                `json:"maxConcurrency,omitempty"`
	Resources         core.Resources     `json:"resources,omitempty"`
	AutoTuneResources *bool              `json:"autoTuneResources,omitempty"`
}

func (s *Service) configureRunnerProfile(w http.ResponseWriter, r *http.Request) {
	s.poolMutationMu.Lock()
	defer s.poolMutationMu.Unlock()
	if s.GitHubAuth == nil {
		problem(w, 503, errors.New("github browser authentication is not configured"))
		return
	}
	var in configureRunnerProfileRequest
	if !s.decodePoolEdit(w, r, &in) {
		return
	}
	name, err := profileName(in.Name)
	if err != nil {
		problem(w, 400, err)
		return
	}
	if !core.NonNegative(in.Resources) || in.MaxConcurrency < 0 {
		problem(w, 400, errors.New("invalid profile resource request"))
		return
	}
	selector, err := tagMap(in.Tags)
	if err != nil {
		problem(w, 400, err)
		return
	}
	if in.Enabled && len(selector) == 0 && name != windowsScaleSetName {
		problem(w, 400, errors.New("custom runner profile requires at least one machine tag"))
		return
	}
	repo, err := s.GitHubAuth.ValidateRepository(r, in.InstallationID, in.Repository)
	if err != nil {
		problem(w, 403, err)
		return
	}
	if !repo.Private {
		problem(w, 403, errors.New("RunnerHub custom profiles require a private repository"))
		return
	}
	parts := strings.Split(repo.FullName, "/")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		problem(w, 400, errors.New("github returned an invalid repository name"))
		return
	}
	pools, err := s.Store.ListPools(r.Context())
	if err != nil {
		problem(w, 500, err)
		return
	}
	existing := repositoryPool(pools, parts[0], parts[1], repo.ID, func(p core.RunnerPool) bool {
		return strings.EqualFold(strings.TrimSpace(p.ScaleSetName), name)
	})
	if !in.Enabled {
		if existing != nil {
			existing = storedPool(pools, existing.ID)
		}
		s.disableRunnerProfile(w, r, existing, name, repo.FullName, in.ValidateOnly)
		return
	}
	isolation, err := profileIsolation(in.Isolation, existing)
	if err != nil {
		problem(w, 400, err)
		return
	}
	if err := requireDedicatedNativeProfile(name, isolation); err != nil {
		problem(w, 400, err)
		return
	}
	selector = windowsProfileSelector(name, selector)
	max := in.MaxConcurrency
	if max <= 0 && existing != nil {
		max = existing.MaxConcurrency
	}
	if max <= 0 {
		max = 2
	}
	fallback := core.Resources{}
	if existing != nil {
		fallback = existing.Resources
	}
	resources := normalizeConnectResources(in.Resources, fallback)
	if isolation == core.IsolationContainerDinD {
		if existing != nil && existing.Isolation != core.IsolationContainerDinD && in.Resources.DiskBytes <= 0 {
			fallback.DiskBytes = 0
		}
		resources = normalizePublisherResources(in.Resources, fallback)
	}
	p := core.RunnerPool{}
	if existing != nil {
		p = *existing
	} else {
		p = core.RunnerPool{ID: "pool-" + randomID(), Name: runnerPoolName(parts[0], parts[1], strings.TrimPrefix(name, "runnerhub-")), Scope: core.GitHubScope{Kind: core.ScopeRepository, Owner: parts[0], Repository: parts[1]}, RunnerGroupID: 1, Image: images.DefaultRunnerImage}
	}
	p.Name = runnerPoolName(parts[0], parts[1], strings.TrimPrefix(name, "runnerhub-"))
	p.Labels = []string{name}
	p.HostSelector = selector
	p.Isolation = isolation
	p.Resources = resources
	p.MaxConcurrency = max
	in.applyEgress(&p)
	p.GitHubInstallationID = in.InstallationID
	p.ScaleSetDisabled = false
	p.ScaleSetName = name
	if in.AutoTuneResources != nil {
		p.AutoTuneResources = *in.AutoTuneResources
	}
	resetLearningForConfigChange(existing, &p)
	if existing != nil {
		err = core.ValidateRunnerPoolUpdate(*existing, p)
	} else {
		err = core.ValidateRunnerPool(p)
	}
	if err != nil {
		problem(w, 400, err)
		return
	}
	if err := s.Policy.ValidatePool(p); err != nil {
		problem(w, 403, err)
		return
	}
	egressNotice, ok := s.checkRepositoryPool(w, r, &p, pools)
	if !ok {
		return
	}
	notice, ok := s.checkRunnerProfileHosts(w, r, p, in.ValidateOnly, egressNotice)
	if !ok {
		return
	}
	if err := s.savePool(r.Context(), p); err != nil {
		problem(w, 500, err)
		return
	}
	_, _ = s.setScaleSetStatus(p.ID, "pending", "waiting for custom profile scale-set listener")
	_ = s.Store.AppendAudit(r.Context(), core.AuditEvent{Actor: actor(r.Context()), Action: "configure_runner_profile", ResourceType: "pool", ResourceID: p.ID, Result: "ok", SafeDetail: name + " " + repo.FullName + " " + egressAuditDetail(p)})
	out := map[string]any{"enabled": true, "pool": p}
	if notice != "" {
		out["notice"] = notice
	}
	writeJSON(w, 202, out)
}

func (s *Service) disableRunnerProfile(w http.ResponseWriter, r *http.Request, existing *core.RunnerPool, name, repository string, validateOnly bool) {
	if validateOnly {
		writeJSON(w, http.StatusOK, map[string]any{"valid": true, "enabled": false, "name": name})
		return
	}
	if existing == nil {
		writeJSON(w, 200, map[string]any{"enabled": false, "name": name})
		return
	}
	existing.GitHubInstallationID = 0
	existing.ScaleSetDisabled = true
	if err := s.savePool(r.Context(), *existing); err != nil {
		problem(w, 500, err)
		return
	}
	_, _ = s.setScaleSetStatus(existing.ID, "disabled", "custom runner profile disabled")
	_ = s.Store.AppendAudit(r.Context(), core.AuditEvent{Actor: actor(r.Context()), Action: "disable_runner_profile", ResourceType: "pool", ResourceID: existing.ID, Result: "ok", SafeDetail: name + " " + repository})
	writeJSON(w, 200, map[string]any{"enabled": false, "pool": existing})
}

// checkRunnerProfileHosts reports current placement eligibility. A successful save
// rechecks eligibility after the browser's read-only preflight. A host that is
// only outside its schedule or in maintenance is eligible; the notice says so
// when no other host is, because jobs then wait for it to open. It includes the
// earlier notice.
func (s *Service) checkRunnerProfileHosts(w http.ResponseWriter, r *http.Request, p core.RunnerPool, validateOnly bool, earlier string) (notice string, ok bool) {
	hosts, workers, err := s.Store.PlacementSnapshot(r.Context())
	if err != nil {
		problem(w, http.StatusInternalServerError, errors.New("cannot inspect eligible RunnerHub hosts"))
		return "", false
	}
	eligibleHosts := make([]string, 0, len(hosts))
	var hostBlockers, closedHosts []string
	closed := make(map[string]string)
	for _, host := range hosts {
		if host.Unavailable != nil {
			closed[host.ID] = host.Unavailable.Reason
		}
	}
	hosts = core.IgnoreAvailability(hosts)
	for i := range hosts {
		// The wait after failed starts ends by itself and says nothing about
		// the settings that are being saved.
		hosts[i].RunnerStartRetries = nil
	}
	for _, decision := range scheduler.EvaluateHosts(hosts, workers, p) {
		host := decision.Host
		if decision.Reason == "" {
			eligibleHosts = append(eligibleHosts, host.Name)
			if reason := closed[host.ID]; reason != "" {
				closedHosts = append(closedHosts, host.Name+" is "+reason)
			}
		} else if host.State != core.HostArchived {
			label := strings.TrimSpace(host.Name)
			if label == "" {
				label = host.ID
			}
			hostBlockers = append(hostBlockers, label+": "+decision.Reason)
			s.requestEgressCheck(host, p)
		}
	}
	if len(eligibleHosts) == 0 {
		reason := "no online host currently matches the requested tags, isolation, OS/device requirements, and CPU/RAM reservation"
		if len(hostBlockers) > 0 {
			reason += "; " + strings.Join(hostBlockers, "; ")
		} else {
			reason += "; no hosts are enrolled"
		}
		if validateOnly {
			writeJSON(w, http.StatusOK, map[string]any{"valid": false, "reason": reason})
			return "", false
		}
		problem(w, http.StatusConflict, errors.New(reason))
		return "", false
	}
	if len(closedHosts) == len(eligibleHosts) {
		notice = "No matching host takes new work right now, so jobs will wait: " + strings.Join(closedHosts, "; ")
	}
	if earlier != "" && notice != "" {
		notice = earlier + ". " + notice
	} else {
		notice = earlier + notice
	}
	if validateOnly {
		out := map[string]any{"valid": true, "eligibleHostCount": len(eligibleHosts), "eligibleHosts": eligibleHosts}
		if notice != "" {
			out["notice"] = notice
		}
		writeJSON(w, http.StatusOK, out)
		return "", false
	}
	return notice, true
}

// connected reports whether a create-only caller must be refused, because the
// pool already serves the repository under its current name. A pool found by ID
// under an older name isn't refused: connecting is how it follows a rename.
func (in *connectRepositoryRequest) connected(stored core.RunnerPool, repository string) bool {
	return in.CreateOnly && stored.GitHubInstallationID > 0 && !stored.ScaleSetDisabled && servesName(stored, repository)
}

// A create-only caller sends a new pool's defaults. They are dropped for a pool
// that exists, whether it was disabled or follows a renamed repository, so that
// its size, isolation, own name and learned sizing survive. It returns the name
// the pool should have.
func (in *connectRepositoryRequest) keepExistingSettings(stored core.RunnerPool, repository, name string) string {
	if !in.CreateOnly || !stored.ScaleSetDisabled && servesName(stored, repository) {
		return name
	}
	in.Resources, in.MaxConcurrency, in.Isolation, in.AutoTuneResources = core.Resources{}, 0, "", nil
	if stored.Name == runnerPoolName(stored.Scope.Owner, stored.Scope.Repository) {
		return name
	}
	return firstNonEmpty(stored.Name, name)
}

func (s *Service) connectRepository(w http.ResponseWriter, r *http.Request) {
	s.poolMutationMu.Lock()
	defer s.poolMutationMu.Unlock()
	if s.GitHubAuth == nil {
		problem(w, 503, errors.New("github browser authentication is not configured"))
		return
	}
	var in connectRepositoryRequest
	if !s.decodePoolEdit(w, r, &in) || !s.allowWarmEdit(w, r, in.warmSettingsRequest) {
		return
	}
	if !core.NonNegative(in.Resources) {
		problem(w, 400, errors.New("resource requests cannot be negative"))
		return
	}
	if in.MaxConcurrency < 0 {
		problem(w, 400, errors.New("max concurrency cannot be negative"))
		return
	}
	repo, err := s.GitHubAuth.ValidateRepository(r, in.InstallationID, in.Repository)
	if err != nil {
		problem(w, 403, err)
		return
	}
	if !repo.Private {
		problem(w, 403, errors.New("RunnerHub trusted self-hosted runners require a private repository"))
		return
	}
	parts := strings.Split(repo.FullName, "/")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		problem(w, 400, errors.New("github returned an invalid repository name"))
		return
	}
	pools, err := s.Store.ListPools(r.Context())
	if err != nil {
		problem(w, 500, err)
		return
	}
	if found := repositoryPool(pools, parts[0], parts[1], repo.ID, isStandardPool); found != nil {
		existing := *found
		stored := *storedPool(pools, existing.ID)
		if in.connected(stored, repo.FullName) {
			problem(w, 409, errors.New("this repository is already connected; reload and change its settings instead"))
			return
		}
		name := in.keepExistingSettings(stored, repo.FullName, runnerPoolName(parts[0], parts[1]))
		before := existing
		scaleSetName := strings.TrimSpace(in.ScaleSetName)
		if scaleSetName == "" {
			scaleSetName = existing.ScaleSetName
		}
		if scaleSetName == "" {
			scaleSetName = "runnerhub"
		}
		max := repositoryConcurrency(in.MaxConcurrency, existing.MaxConcurrency)
		isolation := in.Isolation
		if isolation == "" {
			isolation = existing.Isolation
		}
		if isolation == "" {
			isolation = core.IsolationContainerTrusted
		}
		existing.Name = name
		existing.GitHubInstallationID = in.InstallationID
		existing.ScaleSetDisabled = false
		renameRepositoryScaleSet(&existing, scaleSetName)
		existing.MaxConcurrency = max
		in.apply(&existing)
		in.applyEgress(&existing)
		existing.Isolation = isolation
		existing.Resources = normalizeConnectResources(in.Resources, existing.Resources)
		if in.AutoTuneResources != nil {
			existing.AutoTuneResources = *in.AutoTuneResources
		}
		resetLearningForConfigChange(&before, &existing)
		if err := core.ValidateRunnerPoolUpdate(before, existing); err != nil {
			problem(w, 400, err)
			return
		}
		if err := s.Policy.ValidatePool(existing); err != nil {
			problem(w, 403, err)
			return
		}
		egressNotice, ok := s.checkRepositoryPool(w, r, &existing, pools)
		if !ok {
			return
		}
		if err := s.savePool(r.Context(), existing); err != nil {
			problem(w, 500, err)
			return
		}
		_, _ = s.setScaleSetStatus(existing.ID, "pending", "waiting for scale-set listener")
		_ = s.Store.AppendAudit(r.Context(), core.AuditEvent{Actor: actor(r.Context()), Action: "configure_repository", ResourceType: "pool", ResourceID: existing.ID, Result: "ok", SafeDetail: repo.FullName + " " + egressAuditDetail(existing)})
		writeJSON(w, 202, savedPool{existing, egressNotice})
		return
	}
	scaleSetName := strings.TrimSpace(in.ScaleSetName)
	if scaleSetName == "" {
		scaleSetName = "runnerhub"
	}
	max := repositoryConcurrency(in.MaxConcurrency, 0)
	isolation := in.Isolation
	if isolation == "" {
		isolation = core.IsolationContainerTrusted
	}
	p := core.RunnerPool{ID: "pool-" + randomID(), Name: runnerPoolName(parts[0], parts[1]), Scope: core.GitHubScope{Kind: core.ScopeRepository, Owner: parts[0], Repository: parts[1]}, Labels: []string{scaleSetName}, Isolation: isolation, Resources: normalizeConnectResources(in.Resources, core.Resources{}), MaxConcurrency: max, RunnerGroupID: 1, GitHubInstallationID: in.InstallationID, ScaleSetName: scaleSetName, Image: images.DefaultRunnerImage}
	in.apply(&p)
	in.applyEgress(&p)
	if in.AutoTuneResources != nil {
		p.AutoTuneResources = *in.AutoTuneResources
	}
	if err := core.ValidateRunnerPool(p); err != nil {
		problem(w, 400, err)
		return
	}
	if err := s.Policy.ValidatePool(p); err != nil {
		problem(w, 403, err)
		return
	}
	egressNotice, ok := s.checkRepositoryPool(w, r, &p, pools)
	if !ok {
		return
	}
	if err := s.savePool(r.Context(), p); err != nil {
		problem(w, 500, err)
		return
	}
	_, _ = s.setScaleSetStatus(p.ID, "pending", "waiting for scale-set listener")
	_ = s.Store.AppendAudit(r.Context(), core.AuditEvent{Actor: actor(r.Context()), Action: "connect_repository", ResourceType: "pool", ResourceID: p.ID, Result: "ok", SafeDetail: repo.FullName + " " + egressAuditDetail(p)})
	writeJSON(w, 202, savedPool{p, egressNotice})
}

// A dashboard-created standard pool uses its name as its single label.
// Retaining the old label during migration would keep both routes active.
func renameRepositoryScaleSet(p *core.RunnerPool, name string) {
	if len(p.Labels) == 1 && strings.EqualFold(p.Labels[0], firstNonEmpty(p.ScaleSetName, "runnerhub")) {
		p.Labels = []string{name}
	}
	p.ScaleSetName = name
}

func repositoryConcurrency(requested, existing int) int {
	if requested > 0 {
		return requested
	}
	if existing > 0 {
		return existing
	}
	return 2
}
