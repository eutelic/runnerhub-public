package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/githubrunner"
	"github.com/eutelic/runnerhub/internal/images"
	"github.com/eutelic/runnerhub/internal/store"
)

// A migration moves repositories between dedicated pools and one shared
// organization pool. It only edits RunnerHub's pool records: workers that
// already exist keep running, and workflows and GitHub runner groups are never
// touched. Every pool it changes is saved in one transaction.

const (
	migrateToShared    = "to-shared"
	migrateToDedicated = "to-dedicated"
)

type poolMigrationRequest struct {
	Direction string `json:"direction"`
	// PoolID names an existing shared pool. To move onto a new one, send the
	// same settings as POST organization-pools in Pool instead.
	PoolID       string                            `json:"poolId,omitempty"`
	Pool         *configureOrganizationPoolRequest `json:"pool,omitempty"`
	Repositories []string                          `json:"repositories"`

	// Apply is false for a preview. An apply repeats the preview's ID and the
	// IDs of the confirmations it showed.
	Apply       bool     `json:"apply,omitempty"`
	PreviewID   string   `json:"previewId,omitempty"`
	Acknowledge []string `json:"acknowledge,omitempty"`
}

// poolMigrationNotice is a blocker or a confirmation. Only a confirmation has
// an ID. It covers the text, so agreeing to a warning about one pool does not
// agree to a later warning that names another.
type poolMigrationNotice struct {
	ID     string `json:"id,omitempty"`
	Code   string `json:"code"`
	Detail string `json:"detail"`
}

type poolMigrationChange struct {
	Action         string `json:"action"` // create, enable, update or disable
	PoolID         string `json:"poolId,omitempty"`
	PoolName       string `json:"poolName"`
	Scope          string `json:"scope"`
	Label          string `json:"label"`
	MaxConcurrency int    `json:"maxConcurrency"`
	RunningJobs    int    `json:"runningJobs"`
	Detail         string `json:"detail"`
}

type poolMigrationPlan struct {
	Direction     string                `json:"direction"`
	PreviewID     string                `json:"previewId"`
	Ready         bool                  `json:"ready"`
	Applied       bool                  `json:"applied"`
	Organization  string                `json:"organization"`
	Label         string                `json:"label"`
	Repositories  []string              `json:"repositories"`
	Changes       []poolMigrationChange `json:"changes"`
	RunningJobs   int                   `json:"runningJobs"`
	Blockers      []poolMigrationNotice `json:"blockers"`
	Confirmations []poolMigrationNotice `json:"confirmations"`
	Notes         []string              `json:"notes"`
	// SharedPool has the settings the shared pool really uses, which can differ
	// from what the owner has in the form.
	SharedPool core.RunnerPool `json:"sharedPool"`
	// AllowedWorkflows is the limit that applies to the shared pool, whether the
	// pool or only its GitHub runner group sets it. Empty means all workflows
	// and null means that GitHub's answer is missing.
	AllowedWorkflows []string `json:"allowedWorkflows"`

	edits []poolEdit
	// shrinks is the enabled shared pool whose allowlist loses repositories.
	shrinks string
}

// poolEdit is one pool before and after. A created pool has no before.
type poolEdit struct {
	before *core.RunnerPool
	after  core.RunnerPool
}

func (p *poolMigrationPlan) block(code, format string, args ...any) {
	p.Blockers = append(p.Blockers, poolMigrationNotice{Code: code, Detail: fmt.Sprintf(format, args...)})
}

func (p *poolMigrationPlan) confirm(code, format string, args ...any) {
	p.confirmExactly(code, "", fmt.Sprintf(format, args...))
}

// confirmExactly puts facts in the ID that the text shortens, so a change to
// them needs a new confirmation too.
func (p *poolMigrationPlan) confirmExactly(code, facts, detail string) {
	sum := sha256.Sum256([]byte(code + "\n" + detail + "\n" + facts))
	p.Confirmations = append(p.Confirmations, poolMigrationNotice{ID: code + "-" + hex.EncodeToString(sum[:8]), Code: code, Detail: detail})
}

func (p *poolMigrationPlan) edit(action string, before *core.RunnerPool, after core.RunnerPool, detail string) {
	p.edits = append(p.edits, poolEdit{before, after})
	change := poolMigrationChange{
		Action: action, PoolName: after.Name, Scope: strings.TrimSuffix(after.Scope.Owner+"/"+after.Scope.Repository, "/"),
		Label: poolEffectiveLabels(after)[0], MaxConcurrency: after.MaxConcurrency, Detail: detail,
	}
	if before != nil {
		change.PoolID = before.ID
	}
	p.Changes = append(p.Changes, change)
}

// pools returns the pool list as it will be after the migration.
func (p *poolMigrationPlan) pools(current []core.RunnerPool) []core.RunnerPool {
	out := slices.Clone(current)
	for _, e := range p.edits {
		if e.before == nil {
			out = append(out, e.after)
			continue
		}
		for i := range out {
			if out[i].ID == e.after.ID {
				out[i] = e.after
			}
		}
	}
	return out
}

// id covers exactly what an apply would write, so an apply cannot act on pools
// that changed after the owner looked at them.
func (p *poolMigrationPlan) id() (string, error) {
	type edit struct {
		Before *core.RunnerPool
		After  core.RunnerPool
	}
	edits := make([]edit, 0, len(p.edits))
	for _, e := range p.edits {
		if e.before == nil {
			e.after.ID = "" // Random for every request.
		}
		edits = append(edits, edit{e.before, e.after})
	}
	raw, err := json.Marshal(struct {
		Direction string
		Edits     []edit
	}{p.Direction, edits})
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:16]), nil
}

func (s *Service) migrateOrganizationPool(w http.ResponseWriter, r *http.Request) {
	s.poolMutationMu.Lock()
	defer s.poolMutationMu.Unlock()
	r, ok := s.requireOrganizationOwner(w, r)
	if !ok {
		return
	}
	var in poolMigrationRequest
	if !decode(w, r, &in) {
		return
	}
	pools, err := s.Store.ListPools(r.Context())
	if err != nil {
		problem(w, http.StatusInternalServerError, err)
		return
	}
	plan, status, err := s.planPoolMigration(r, in, pools)
	if err != nil {
		problem(w, status, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	if !in.Apply {
		writeJSON(w, http.StatusOK, plan)
		return
	}
	if err := checkMigrationApply(plan, in); err != nil {
		problem(w, http.StatusConflict, err)
		return
	}
	if status, err := s.commitPoolMigration(r.Context(), plan); err != nil {
		problem(w, status, err)
		return
	}
	for _, e := range plan.edits {
		state, detail := "pending", "waiting for scale-set listener"
		if e.after.ScaleSetDisabled {
			state, detail = "disabled", "scale-set listener disabled by a pool migration; existing workers finish their jobs"
		}
		_, _ = s.setScaleSetStatus(e.after.ID, state, detail)
		_ = s.Store.AppendAudit(r.Context(), core.AuditEvent{Actor: actor(r.Context()), Action: "migrate_organization_pool", ResourceType: "pool", ResourceID: e.after.ID, Result: state, SafeDetail: truncate(plan.Direction + " " + plan.Label + " " + strings.Join(plan.Repositories, ","))})
	}
	plan.Applied = true
	writeJSON(w, http.StatusAccepted, plan)
}

func checkMigrationApply(plan *poolMigrationPlan, in poolMigrationRequest) error {
	if len(plan.Blockers) > 0 {
		details := make([]string, 0, len(plan.Blockers))
		for _, b := range plan.Blockers {
			details = append(details, b.Detail)
		}
		return errors.New(strings.Join(details, "; "))
	}
	if in.PreviewID != plan.PreviewID {
		return errors.New("the pools changed since the preview, or no preview was made; preview the migration again")
	}
	for _, c := range plan.Confirmations {
		if !slices.Contains(in.Acknowledge, c.ID) {
			return fmt.Errorf("confirm %q first: %s", c.Code, c.Detail)
		}
	}
	return nil
}

func (s *Service) planPoolMigration(r *http.Request, in poolMigrationRequest, pools []core.RunnerPool) (*poolMigrationPlan, int, error) {
	if len(in.Repositories) == 0 {
		return nil, http.StatusBadRequest, errors.New("select at least one repository to migrate")
	}
	if (in.PoolID == "") == (in.Pool == nil) {
		return nil, http.StatusBadRequest, errors.New("send either poolId or pool")
	}
	plan := &poolMigrationPlan{Direction: in.Direction, Changes: []poolMigrationChange{}, Blockers: []poolMigrationNotice{}, Confirmations: []poolMigrationNotice{}, Notes: []string{}}
	var status int
	var err error
	switch in.Direction {
	case migrateToShared:
		status, err = s.planToShared(r, in, pools, plan)
	case migrateToDedicated:
		status, err = s.planToDedicated(r.Context(), in, pools, plan)
	default:
		return nil, http.StatusBadRequest, fmt.Errorf("direction must be %q or %q", migrateToShared, migrateToDedicated)
	}
	if err != nil {
		return nil, status, err
	}
	if err := s.addMigrationActivity(r.Context(), plan); err != nil {
		return nil, http.StatusInternalServerError, err
	}
	if len(plan.edits) == 0 && len(plan.Blockers) == 0 {
		plan.block("nothing-to-change", "these repositories already use the requested pools")
	}
	if plan.PreviewID, err = plan.id(); err != nil {
		return nil, http.StatusInternalServerError, err
	}
	plan.Ready = len(plan.Blockers) == 0
	return plan, 0, nil
}

func trustedSharedPool(pools []core.RunnerPool, id string) (core.RunnerPool, error) {
	for _, p := range pools {
		if p.ID == id && p.Scope.Kind == core.ScopeOrganization && p.EffectiveTrust() == core.TrustTrusted {
			return p, nil
		}
	}
	return core.RunnerPool{}, errors.New("shared organization pool not found")
}

func (s *Service) planToShared(r *http.Request, in poolMigrationRequest, pools []core.RunnerPool, plan *poolMigrationPlan) (int, error) {
	var before *core.RunnerPool
	var shared core.RunnerPool
	if in.Pool != nil {
		created, status, err := s.newMigrationPool(r, in, pools)
		if err != nil {
			return status, err
		}
		shared = created
		plan.Repositories = created.AllowedRepositories
	} else {
		existing, err := trustedSharedPool(pools, in.PoolID)
		if err != nil {
			return http.StatusNotFound, err
		}
		var ids map[string]int64
		plan.Repositories, ids, err = s.validateOrganizationRepositories(r, configureOrganizationPoolRequest{
			Organization: existing.Scope.Owner, InstallationID: existing.GitHubInstallationID, AllowedRepositories: in.Repositories,
		})
		if err != nil {
			return http.StatusForbidden, err
		}
		before, shared = &existing, existing
		if existing.ScaleSetDisabled {
			for _, repo := range existing.AllowedRepositories {
				if !containsFold(plan.Repositories, repo) {
					plan.block("disabled-pool", "shared pool %q is disabled and also lists %s; include it in this migration, or save the pool with the right repositories first", existing.Name, repo)
				}
			}
		}
		shared.AllowedRepositories = slices.Clone(existing.AllowedRepositories)
		for _, repo := range plan.Repositories {
			if !containsFold(shared.AllowedRepositories, repo) {
				shared.AllowedRepositories = append(shared.AllowedRepositories, repo)
			} else if !existing.ScaleSetDisabled {
				continue // Not part of this move.
			}
			shared.SetRepositoryID(repo, ids[strings.ToLower(repo)])
		}
		shared.ScaleSetDisabled = false
	}
	stagePool(&shared)
	if before == nil {
		shared.AdmissionWeight = replacedWeight(shared, pools)
	}
	plan.Organization, plan.Label, plan.SharedPool = shared.Scope.Owner, shared.ScaleSetName, shared
	posture, problems := s.migrationPosture(r.Context(), shared)
	limited := shared
	plan.AllowedWorkflows = effectiveWorkflows(shared, posture.RunnerGroup)
	limited.AllowedWorkflows = plan.AllowedWorkflows

	replaced := 0
	for i := range pools {
		p := pools[i]
		if p.Scope.Kind != core.ScopeRepository || p.ScaleSetDisabled || !containsFold(plan.Repositories, p.Scope.Owner+"/"+p.Scope.Repository) {
			continue
		}
		if !poolsHaveRoutingConflict(shared, p) {
			if sameWorkloadClass(shared, p) {
				plan.Notes = append(plan.Notes, fmt.Sprintf("%s/%s keeps its dedicated pool on %s. Its jobs move only when you change its workflows to %s.", p.Scope.Owner, p.Scope.Repository, formatRunsOnYAML(poolEffectiveLabels(p)[0]), formatRunsOnYAML(shared.ScaleSetName)))
			}
			continue
		}
		if extra := labelsMissingFrom(p, shared); len(extra) > 0 {
			plan.block("label-conflict", "dedicated pool %q also answers %s, which the shared pool does not; give it a separate label first", p.Name, strings.Join(extra, ", "))
		}
		if p.Isolation != shared.Isolation {
			plan.block("isolation-differs", "dedicated pool %q uses %s but the shared pool uses %s, so its jobs could fail", p.Name, p.Isolation, shared.Isolation)
		}
		plan.compareSettings(p.Scope.Owner+"/"+p.Scope.Repository, p, limited)
		after := p
		after.ScaleSetDisabled = true
		plan.edit("disable", &pools[i], after, "stops taking new jobs; its settings are kept for a move back")
		replaced += p.MaxConcurrency
	}
	if before == nil || !reflect.DeepEqual(*before, shared) {
		action, detail := "update", "adds the repositories to the allowlist"
		if before == nil {
			action, detail = "create", "new shared pool for the selected repositories"
		} else if before.ScaleSetDisabled {
			action, detail = "enable", "enables the shared pool for the selected repositories"
		}
		plan.edit(action, before, shared, detail)
		plan.confirmRestriction(before, shared, pools)
	}
	if replaced > shared.MaxConcurrency {
		plan.confirm("less-concurrency", "the disabled pools could run %d jobs at once; the shared pool runs at most %d for all its repositories", replaced, shared.MaxConcurrency)
	}
	if len(plan.AllowedWorkflows) > 0 {
		plan.confirmExactly("workflow-allowlist", workflowKey(plan.AllowedWorkflows), fmt.Sprintf("the shared pool is limited to %s; other workflows of these repositories will wait", workflowText(plan.AllowedWorkflows)))
	}
	if err := s.checkOrganizationPool(shared, plan.pools(pools)); err != nil {
		plan.block("pool-conflict", "%s", err)
	}
	for _, reason := range problems {
		plan.block("runner-group", "%s", reason)
	}
	return 0, s.confirmMigrationHosts(r.Context(), plan, shared)
}

// replacedWeight is the admission weight for a new shared pool: that of the
// dedicated pools it replaces, or the default if theirs differ. The preview
// then names the change for each of them.
func replacedWeight(shared core.RunnerPool, pools []core.RunnerPool) int {
	weight, found := 0, false
	for _, p := range pools {
		if p.Scope.Kind != core.ScopeRepository || p.ScaleSetDisabled || !poolsHaveRoutingConflict(shared, p) {
			continue
		}
		if found && p.AdmissionWeight != weight {
			return 0
		}
		weight, found = p.AdmissionWeight, true
	}
	return weight
}

func (s *Service) newMigrationPool(r *http.Request, in poolMigrationRequest, pools []core.RunnerPool) (core.RunnerPool, int, error) {
	req := *in.Pool
	req.Organization = strings.TrimSpace(req.Organization)
	req.ScaleSetName = firstNonEmpty(strings.TrimSpace(req.ScaleSetName), "runnerhub")
	req.AllowedRepositories = in.Repositories
	if req.TrustClass == core.TrustUntrusted {
		return core.RunnerPool{}, http.StatusBadRequest, errors.New("only trusted shared pools can take over repositories")
	}
	if req.Organization == "" {
		return core.RunnerPool{}, http.StatusBadRequest, errors.New("organization is required")
	}
	for _, p := range pools {
		if p.Scope.Kind == core.ScopeOrganization && strings.EqualFold(p.Scope.Owner, req.Organization) && strings.EqualFold(p.ScaleSetName, req.ScaleSetName) {
			return core.RunnerPool{}, http.StatusConflict, fmt.Errorf("shared pool %q already exists; migrate to it by poolId", p.Name)
		}
	}
	pool, status, err := s.newOrganizationPool(r, req)
	if err != nil {
		return pool, status, err
	}
	req.apply(&pool)
	req.applyEgress(&pool)
	if err := core.ValidateRunnerPool(pool); err != nil {
		return pool, http.StatusBadRequest, err
	}
	return pool, 0, nil
}

func (s *Service) planToDedicated(ctx context.Context, in poolMigrationRequest, pools []core.RunnerPool, plan *poolMigrationPlan) (int, error) {
	if in.Pool != nil {
		return http.StatusBadRequest, errors.New("moving back to dedicated pools needs the poolId of the shared pool")
	}
	shared, err := trustedSharedPool(pools, in.PoolID)
	if err != nil {
		return http.StatusNotFound, err
	}
	plan.Organization, plan.Label, plan.SharedPool = shared.Scope.Owner, shared.ScaleSetName, shared
	for _, raw := range in.Repositories {
		i := slices.IndexFunc(shared.AllowedRepositories, func(repo string) bool { return strings.EqualFold(strings.TrimSpace(raw), repo) })
		if i < 0 {
			return http.StatusBadRequest, fmt.Errorf("%s is not in the shared pool's repository allowlist", strings.TrimSpace(raw))
		}
		if containsFold(plan.Repositories, shared.AllowedRepositories[i]) {
			return http.StatusBadRequest, errors.New("the same repository is listed twice")
		}
		plan.Repositories = append(plan.Repositories, shared.AllowedRepositories[i])
	}

	// Close the shared route first in the plan: a disabled shared pool keeps
	// its allowlist, which still identifies the jobs it is draining.
	var kept *core.RunnerPool
	if !shared.ScaleSetDisabled {
		after := shared
		var remaining []string
		for _, repo := range shared.AllowedRepositories {
			if !containsFold(plan.Repositories, repo) {
				remaining = append(remaining, repo)
			}
		}
		if len(remaining) == 0 {
			after.ScaleSetDisabled = true
			plan.edit("disable", &shared, after, "no repository is left; stops taking new jobs")
		} else {
			after.AllowedRepositories = remaining
			after.SetRepositoryID(remaining[0], after.RepositoryID(remaining[0])) // Drops the others.
			plan.edit("update", &shared, after, fmt.Sprintf("removes the repositories from the allowlist; %d remain", len(remaining)))
			plan.shrinks, kept = shared.ID, &after
		}
	}
	limits := s.sharedPoolLimits(ctx, shared, plan)
	for _, repo := range plan.Repositories {
		if err := s.planDedicatedPool(ctx, limits, repo, pools, plan); err != nil {
			return http.StatusInternalServerError, err
		}
	}
	if shared.ScaleSetDisabled {
		if left := repositoriesWithoutPool(shared, plan.pools(pools)); len(left) > 0 {
			plan.Notes = append(plan.Notes, fmt.Sprintf("The shared pool is disabled and this move does not enable it, so %s will have no enabled pool on %s. Move them back too if they need one.", strings.Join(left, ", "), formatRunsOnYAML(shared.ScaleSetName)))
		}
	}
	if kept != nil {
		_, reasons := s.migrationPosture(ctx, *kept)
		if err := s.checkOrganizationPool(*kept, plan.pools(pools)); err != nil {
			reasons = append(reasons, err.Error())
		}
		if len(reasons) > 0 {
			plan.confirm("shared-pool-pauses", "the shared pool takes no new jobs for its other repositories until this is fixed on GitHub: %s", strings.Join(reasons, "; "))
		}
	}
	return 0, nil
}

// sharedPoolLimits returns the shared pool with the workflow limit its jobs
// really have. A dedicated pool is not in the runner group and loses its limit.
func (s *Service) sharedPoolLimits(ctx context.Context, shared core.RunnerPool, plan *poolMigrationPlan) core.RunnerPool {
	var posture githubrunner.PoolSecurityPosture
	var err error
	if len(shared.AllowedWorkflows) == 0 {
		posture, err = s.inspectSecurity(ctx, shared)
	}
	plan.AllowedWorkflows = effectiveWorkflows(shared, posture.RunnerGroup)
	shared.AllowedWorkflows = plan.AllowedWorkflows
	switch {
	case plan.AllowedWorkflows != nil:
	case runsPrivileged(shared):
		plan.block("workflow-limit-unknown", "RunnerHub cannot tell whether the shared pool's runner group limits workflows, and a dedicated pool could not keep that limit on privileged runners%s", errorSuffix(err))
	default:
		plan.confirm("workflow-limit-unknown", "RunnerHub cannot tell whether the shared pool's runner group limits workflows; a dedicated pool cannot keep such a limit")
	}
	return shared
}

// effectiveWorkflows returns the workflows that a shared pool's runners accept.
// The GitHub runner group can limit them without the pool listing any. Empty
// means all workflows; nil means unknown, because the group could not be read.
func effectiveWorkflows(shared core.RunnerPool, group *githubrunner.RunnerGroup) []string {
	switch {
	case len(shared.AllowedWorkflows) > 0:
		return shared.AllowedWorkflows
	case group == nil:
		return nil
	case !group.RestrictedToWorkflows:
		return []string{}
	case len(group.SelectedWorkflows) == 0:
		return []string{"an empty workflow list"}
	}
	return group.SelectedWorkflows
}

// repositoriesWithoutPool lists the shared pool's repositories that no enabled
// pool serves on its label.
func repositoriesWithoutPool(shared core.RunnerPool, pools []core.RunnerPool) []string {
	var out []string
	for _, repo := range shared.AllowedRepositories {
		one := shared
		one.AllowedRepositories = []string{repo}
		if !slices.ContainsFunc(pools, func(p core.RunnerPool) bool { return !p.ScaleSetDisabled && poolsHaveRoutingConflict(one, p) }) {
			out = append(out, repo)
		}
	}
	return out
}

// planDedicatedPool restores the repository's own pool on the shared label. It
// reuses the disabled pool a move to the shared pool left behind, with its own
// settings, and creates one only if there is none.
func (s *Service) planDedicatedPool(ctx context.Context, shared core.RunnerPool, repo string, pools []core.RunnerPool, plan *poolMigrationPlan) error {
	reference := shared
	reference.AllowedRepositories = []string{repo}
	var candidates []core.RunnerPool
	for _, p := range pools {
		if p.Scope.Kind != core.ScopeRepository || !poolsHaveRoutingConflict(reference, p) {
			continue
		}
		if !p.ScaleSetDisabled {
			plan.Notes = append(plan.Notes, fmt.Sprintf("%s already has the enabled dedicated pool %q.", repo, p.Name))
			return nil
		}
		candidates = append(candidates, p)
	}
	if len(candidates) > 1 {
		plan.block("ambiguous-pool", "%s has %d disabled pools on this label; RunnerHub cannot tell which one to enable", repo, len(candidates))
		return nil
	}
	var before *core.RunnerPool
	var after core.RunnerPool
	if len(candidates) == 1 {
		before, after = &candidates[0], candidates[0]
		if after.Isolation != shared.Isolation {
			plan.block("isolation-differs", "dedicated pool %q uses %s but the shared pool uses %s, so its jobs could fail", after.Name, after.Isolation, shared.Isolation)
		}
		if missing := labelsMissingFrom(shared, after); len(missing) > 0 {
			plan.block("label-conflict", "dedicated pool %q does not answer %s", after.Name, strings.Join(missing, ", "))
		}
		after.ScaleSetDisabled = false
		if after.GitHubInstallationID <= 0 {
			after.GitHubInstallationID = shared.GitHubInstallationID
		}
		plan.edit("enable", before, after, "takes new jobs again with the settings it had"+lowerJobLimit(shared, after))
	} else {
		after = newDedicatedPool(shared, repo)
		plan.edit("create", nil, after, fmt.Sprintf("new dedicated pool with the shared pool's machine, size and network settings and its admission weight of %d", after.AdmissionTurnSize())+lowerJobLimit(shared, after))
	}
	plan.compareSettings(repo, shared, after)
	plan.confirmRestriction(before, after, pools)
	err := core.ValidateRunnerPool(after)
	if before != nil {
		err = core.ValidateRunnerPoolUpdate(*before, after)
	}
	if err == nil {
		err = s.Policy.ValidatePool(after)
	}
	if err != nil {
		plan.block("pool-invalid", "dedicated pool for %s: %s", repo, err)
	}
	for _, other := range plan.pools(pools) {
		if other.ID == after.ID || other.ScaleSetDisabled {
			continue
		}
		if other.Scope.Kind == core.ScopeOrganization && poolsHaveRoutingConflict(other, after) {
			plan.block("label-conflict", "enabled organization pool %q still answers this label for %s", other.Name, repo)
		}
	}
	_, problems := s.migrationPosture(ctx, after)
	for _, reason := range problems {
		plan.block("repository-check", "%s: %s", repo, reason)
	}
	return s.confirmMigrationHosts(ctx, plan, after)
}

// newDedicatedPool gives one repository a pool with the shared pool's settings.
// It has no workflow allowlist, which only a runner group can enforce, and
// keeps no warm runners, fixed or adaptive: one shared reserve would become one
// for each repository.
func newDedicatedPool(shared core.RunnerPool, repo string) core.RunnerPool {
	owner, name, _ := strings.Cut(repo, "/")
	var ids map[string]int64
	if id := shared.RepositoryID(repo); id != 0 {
		ids = map[string]int64{strings.ToLower(repo): id}
	}
	suffix := strings.TrimPrefix(strings.TrimPrefix(strings.ToLower(shared.ScaleSetName), "runnerhub"), "-")
	return core.RunnerPool{
		ID: "pool-" + randomID(), Name: runnerPoolName(owner, name, suffix), TrustClass: core.TrustTrusted,
		Scope:  core.GitHubScope{Kind: core.ScopeRepository, Owner: owner, Repository: name},
		Labels: slices.Clone(shared.Labels), ScaleSetName: shared.ScaleSetName, Isolation: shared.Isolation,
		Resources: shared.Resources, HostSelector: shared.HostSelector, Image: firstNonEmpty(shared.Image, images.DefaultRunnerImage),
		EgressPolicy: shared.EgressPolicy, EgressAllow: slices.Clone(shared.EgressAllow),
		AutoTuneResources: shared.AutoTuneResources, AdmissionWeight: shared.AdmissionWeight, MaxIdleAgeSeconds: shared.MaxIdleAgeSeconds,
		MaxConcurrency: repositoryConcurrency(0, 0), RunnerGroupID: 1, GitHubInstallationID: shared.GitHubInstallationID,
		GitHubRepositoryIDs: ids,
	}
}

// migrationPosture fails closed: a GitHub check that could not finish is a
// problem like any other.
func (s *Service) migrationPosture(ctx context.Context, p core.RunnerPool) (githubrunner.PoolSecurityPosture, []string) {
	posture, err := s.inspectSecurity(ctx, p)
	if err != nil {
		return posture, []string{"GitHub could not verify the pool: " + truncate(err.Error())}
	}
	problems := append(slices.Clone(posture.Reasons), posture.Warnings...)
	if !posture.Safe && len(problems) == 0 {
		problems = append(problems, "GitHub did not confirm that the pool is safe")
	}
	return posture, problems
}

func (s *Service) confirmMigrationHosts(ctx context.Context, plan *poolMigrationPlan, p core.RunnerPool) error {
	hosts, workers, err := s.Store.PlacementSnapshot(ctx)
	if err != nil {
		return errors.New("cannot inspect eligible RunnerHub hosts")
	}
	if countEligibleHosts(core.IgnoreAvailability(hosts), workers, p) == 0 {
		plan.confirm("no-host", "no host can start a runner for pool %q right now; its jobs will wait", p.Name)
	}
	return nil
}

// addMigrationActivity counts running jobs and looks for jobs GitHub has
// already handed to a pool that is about to stop taking them.
func (s *Service) addMigrationActivity(ctx context.Context, plan *poolMigrationPlan) error {
	workers, err := s.listNonDeletedWorkers(ctx)
	if err != nil {
		return err
	}
	now := time.Now().UTC()
	demand := s.warmDemandSnapshot(now)
	statuses := s.scaleSetStatusSnapshot()
	var waiting, unknown []string
	for i, e := range plan.edits {
		if e.before == nil {
			continue
		}
		activity := measurePoolActivity(e.before.ID, workers)
		plan.Changes[i].RunningJobs = activity.running
		plan.RunningJobs += activity.running
		closing := !e.before.ScaleSetDisabled && (e.after.ScaleSetDisabled || e.before.ID == plan.shrinks)
		if !closing {
			continue
		}
		jobs := freshListenerJobs(*e.before, statuses[e.before.ID], now)
		switch {
		case activity.starting > 0 || demand[e.before.ID].Target > activity.running || jobs != nil && jobs.Available > 0:
			if e.before.ID == plan.shrinks {
				// A shared listener stops on a job from a repository it no longer serves.
				plan.block("jobs-waiting", "jobs may be waiting on shared pool %q, which stays open for other repositories; migrate when nothing is queued, or disable the shared pool first", e.before.Name)
				break
			}
			waiting = append(waiting, e.before.Name)
		case jobs == nil:
			unknown = append(unknown, e.before.Name)
		}
		if e.before.ID == plan.shrinks && activity.unidentified > 0 {
			plan.block("unidentified-runners", "%s", errUnidentifiedRunners)
		}
	}
	if len(waiting) > 0 {
		plan.confirm("jobs-waiting", "jobs may already be waiting on %s. GitHub may not hand them to another pool, so they could wait until you move back or re-run them. It is safer to migrate when nothing is queued", strings.Join(waiting, ", "))
	}
	if len(unknown) > 0 {
		plan.confirm("queue-unknown", "RunnerHub does not know whether jobs are waiting on %s; check GitHub first", strings.Join(unknown, ", "))
	}
	return nil
}

// An organization runner's repository is known only once its job starts. If the
// allowlist lost that repository first, the job would look like a violation
// and its runner would be removed.
var errUnidentifiedRunners = errors.New("the shared pool has runners whose repository is not known yet, and removing a repository now could stop its job; wait until they start or finish, set the pool's minimum idle and adaptive maximum to 0, or disable the shared pool first")

type poolActivity struct {
	running, starting, unidentified int
}

func measurePoolActivity(poolID string, workers []core.Worker) poolActivity {
	var out poolActivity
	for _, wk := range workers {
		if wk.PoolID != poolID {
			continue
		}
		switch wk.State {
		case core.WorkerBusy:
			out.running++
		case core.WorkerRequested, core.WorkerProvisioning, core.WorkerStarting, core.WorkerRegistering, core.WorkerReady:
			if !wk.Warm {
				out.starting++
			}
		default:
			continue
		}
		if wk.Repository == "" {
			out.unidentified++
		}
	}
	return out
}

// freshListenerJobs returns nil if the listener has not reported recently.
func freshListenerJobs(p core.RunnerPool, status scaleSetStatusResponse, now time.Time) *listenerJobs {
	if queueListenerEvidence(p, status, now).ListenerState != "ready" {
		return nil
	}
	return status.Jobs
}

func (s *Service) commitPoolMigration(ctx context.Context, plan *poolMigrationPlan) (int, error) {
	batch, ok := s.Store.(store.PoolBatchWriter)
	if !ok {
		return http.StatusNotImplemented, errors.New("this store cannot save a migration in one step")
	}
	s.workerScheduleMu.Lock()
	defer s.workerScheduleMu.Unlock()
	after := make([]core.RunnerPool, 0, len(plan.edits))
	for _, e := range plan.edits {
		if e.before != nil {
			current, err := s.Store.GetPool(ctx, e.before.ID)
			if err != nil || !reflect.DeepEqual(current, *e.before) {
				return http.StatusConflict, errors.New("the pools changed since the preview; preview the migration again")
			}
		}
		after = append(after, e.after)
	}
	if plan.shrinks != "" {
		// A runner may have been admitted since the plan was made. None can be
		// admitted until this lock is released, and then only for the new pool.
		workers, err := s.listNonDeletedWorkers(ctx)
		if err != nil {
			return http.StatusInternalServerError, err
		}
		if measurePoolActivity(plan.shrinks, workers).unidentified > 0 {
			return http.StatusConflict, errUnidentifiedRunners
		}
	}
	if err := s.savePools(ctx, batch, after); err != nil {
		return http.StatusInternalServerError, err
	}
	for _, p := range after {
		delete(s.admissionIntents, p.ID)
	}
	return 0, nil
}

func containsFold(list []string, want string) bool {
	return slices.ContainsFunc(list, func(v string) bool { return strings.EqualFold(v, want) })
}

// labelsMissingFrom lists the labels of a that b does not answer.
func labelsMissingFrom(a, b core.RunnerPool) []string {
	var out []string
	for _, label := range poolEffectiveLabels(a) {
		if !containsFold(poolEffectiveLabels(b), label) {
			out = append(out, label)
		}
	}
	return out
}

// sameWorkloadClass reports whether a dedicated pool does the job the shared
// pool is meant to take over, whatever their labels.
func sameWorkloadClass(shared, dedicated core.RunnerPool) bool {
	if dedicated.Scope.Kind != core.ScopeRepository || shared.Isolation != dedicated.Isolation {
		return false
	}
	return poolsShareLabel(shared, dedicated) ||
		isPublisherPool(shared) && isPublisherPool(dedicated) ||
		!isPublisherPool(shared) && !isPublisherPool(dedicated) && isStandardPool(dedicated)
}

func poolsShareLabel(a, b core.RunnerPool) bool {
	return len(labelsMissingFrom(a, b)) < len(poolEffectiveLabels(a))
}

// runsPrivileged reports whether a pool's jobs get more of the machine than an
// ordinary container gives them.
func runsPrivileged(p core.RunnerPool) bool {
	return isPublisherPool(p) || p.Isolation == core.IsolationContainerDinD || p.Isolation == core.IsolationHostPersistent
}

// compareSettings reports what changes for a repository's jobs when they move
// between pools, in either direction. Each limit that gets weaker has its own
// code; everything else is one settings-differ entry.
func (p *poolMigrationPlan) compareSettings(repo string, from, to core.RunnerPool) {
	from.NormalizeEgress()
	to.NormalizeEgress()
	var raised, other []string

	if (core.Worker{EgressPolicy: to.EgressPolicy, EgressAllow: to.EgressAllow}).AllowsMoreEgress(from) {
		p.confirm("network-loosened", "jobs of %s get less strict network access: %s becomes %s", repo, egressText(from), egressText(to))
	} else if from.EgressPolicy != to.EgressPolicy || !slices.Equal(slices.Sorted(slices.Values(from.EgressAllow)), slices.Sorted(slices.Values(to.EgressAllow))) {
		other = append(other, "network access "+egressText(from)+" becomes "+egressText(to))
	}

	if !sameStringMap(from.HostSelector, to.HostSelector) {
		text := "required machine tags " + selectorText(from.HostSelector) + " become " + selectorText(to.HostSelector)
		if dropsTag(from.HostSelector, to.HostSelector) {
			p.confirm("machine-tags-loosened", "jobs of %s may run on machines they could not use before: %s", repo, text)
		} else {
			other = append(other, text)
		}
	}

	if len(from.AllowedWorkflows) > 0 && (len(to.AllowedWorkflows) == 0 || slices.ContainsFunc(to.AllowedWorkflows, func(w string) bool { return !containsFold(from.AllowedWorkflows, w) })) {
		after := "any workflow of the repository"
		if len(to.AllowedWorkflows) > 0 {
			after = workflowText(to.AllowedWorkflows)
		}
		if runsPrivileged(from) || runsPrivileged(to) {
			p.block("workflow-allowlist-lost", "privileged or publisher runners for %s are limited to %s; after the move %s could use them. Keep the repository where it is, or remove that limit yourself first", repo, workflowText(from.AllowedWorkflows), after)
		} else {
			p.confirmExactly("workflow-allowlist-lost", workflowKey(from.AllowedWorkflows)+"\n\n"+workflowKey(to.AllowedWorkflows),
				fmt.Sprintf("runners for %s are limited to %s; after the move %s can use them", repo, workflowText(from.AllowedWorkflows), after))
		}
	}

	// A CPU, memory or disk value of 0 means that no limit is set.
	limit := func(name string, before, after int64, unit string, zeroIsNone bool) {
		if before == after {
			return
		}
		value := func(v int64) string {
			if v == 0 && !zeroIsNone {
				return "not set"
			}
			return fmt.Sprintf("%d%s", v, unit)
		}
		text := fmt.Sprintf("%s %s becomes %s", name, value(before), value(after))
		if !zeroIsNone && after == 0 || after > before && (zeroIsNone || before != 0) {
			raised = append(raised, text)
		} else {
			other = append(other, text)
		}
	}
	limit("CPU", from.Resources.CPUMillis, to.Resources.CPUMillis, "m", false)
	limit("memory", from.Resources.MemoryBytes>>20, to.Resources.MemoryBytes>>20, " MiB", false)
	limit("disk", from.Resources.DiskBytes>>20, to.Resources.DiskBytes>>20, " MiB", false)
	limit("GPUs", int64(from.Resources.GPUs), int64(to.Resources.GPUs), "", true)
	if len(raised) > 0 {
		p.confirm("limits-raised", "jobs of %s can use more than before: %s", repo, strings.Join(raised, "; "))
	}

	if from.AutoTuneResources != to.AutoTuneResources {
		state := map[bool]string{true: "on", false: "off"}
		other = append(other, "automatic CPU and memory sizing "+state[from.AutoTuneResources]+" becomes "+state[to.AutoTuneResources])
	}
	if from.MinIdle != to.MinIdle {
		other = append(other, fmt.Sprintf("warm runners %d becomes %d", from.MinIdle, to.MinIdle))
	}
	if from.AdaptiveWarmMax != to.AdaptiveWarmMax {
		text := fmt.Sprintf("adaptive warm maximum %d becomes %d", from.AdaptiveWarmMax, to.AdaptiveWarmMax)
		if to.AdaptiveWarmMax == 0 {
			text = fmt.Sprintf("the adaptive warm maximum of %d is not carried over", from.AdaptiveWarmMax)
		}
		other = append(other, text)
	}
	if from.MaxIdleAgeSeconds != to.MaxIdleAgeSeconds && from.IdleLifetimeSeconds() != to.IdleLifetimeSeconds() {
		other = append(other, fmt.Sprintf("warm runner lifetime %d s becomes %d s", from.IdleLifetimeSeconds(), to.IdleLifetimeSeconds()))
	}
	if from.AdmissionTurnSize() != to.AdmissionTurnSize() {
		other = append(other, fmt.Sprintf("admission weight %d becomes %d", from.AdmissionTurnSize(), to.AdmissionTurnSize()))
	}
	if from.Image != to.Image {
		other = append(other, "runner image "+firstNonEmpty(from.Image, "chosen by the host")+" becomes "+firstNonEmpty(to.Image, "chosen by the host"))
	}
	if len(other) > 0 {
		p.confirm("settings-differ", "other settings change for jobs of %s: %s", repo, strings.Join(other, "; "))
	}
}

// confirmRestriction covers restricted pools that this move does not replace, such
// as one with another label or with the repository's earlier name. compareSettings
// covers the others.
func (p *poolMigrationPlan) confirmRestriction(before *core.RunnerPool, after core.RunnerPool, pools []core.RunnerPool) {
	others := slices.DeleteFunc(slices.Clone(pools), func(other core.RunnerPool) bool {
		return other.ID != after.ID && (other.ID == p.SharedPool.ID || slices.ContainsFunc(p.edits, func(e poolEdit) bool { return e.after.ID == other.ID }))
	})
	if notice := sharedRestrictionNotice(before, after, others); notice != "" {
		p.confirm("network-restriction", "%s", notice)
	}
}

// dropsTag reports whether a machine tag that from requires is not required by to.
func dropsTag(from, to map[string]string) bool {
	for key, value := range from {
		if got, ok := to[key]; !ok || got != value {
			return true
		}
	}
	return false
}

// lowerJobLimit completes a change's detail when the dedicated pool runs fewer
// jobs at once than the shared pool could.
func lowerJobLimit(shared, dedicated core.RunnerPool) string {
	if dedicated.MaxConcurrency >= shared.MaxConcurrency {
		return ""
	}
	return fmt.Sprintf("; its job limit is %d, the shared pool had %d", dedicated.MaxConcurrency, shared.MaxConcurrency)
}

func egressText(p core.RunnerPool) string {
	policy := firstNonEmpty(p.EgressPolicy, core.EgressOpen)
	if len(p.EgressAllow) > 0 {
		return policy + " (also allows " + strings.Join(p.EgressAllow, ", ") + ")"
	}
	return policy
}

// workflowKey is the whole list, whatever order it came in.
func workflowKey(workflows []string) string {
	return strings.Join(slices.Sorted(slices.Values(workflows)), "\n")
}

func workflowText(workflows []string) string {
	const shown = 3
	workflows = slices.Sorted(slices.Values(workflows))
	if len(workflows) <= shown {
		return strings.Join(workflows, ", ")
	}
	return fmt.Sprintf("%s and %d more", strings.Join(workflows[:shown], ", "), len(workflows)-shown)
}

func errorSuffix(err error) string {
	if err == nil {
		return ""
	}
	return ": " + truncate(err.Error())
}

func selectorText(selector map[string]string) string {
	if len(selector) == 0 {
		return "none"
	}
	out := make([]string, 0, len(selector))
	for k, v := range selector {
		out = append(out, k+"="+v)
	}
	sort.Strings(out)
	return strings.Join(out, ", ")
}
