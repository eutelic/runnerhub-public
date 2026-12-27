package api

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/eutelic/runnerhub/internal/agent"
	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/githubrunner"
	"github.com/eutelic/runnerhub/internal/publicerr"
	"github.com/eutelic/runnerhub/internal/scheduler"
)

// egressSettingsRequest is shared by every pool edit. An omitted policy keeps
// the pool's current one, so an older client or a bootstrap script that
// re-posts a pool cannot lift a restriction by accident. "open" lifts it.
type egressSettingsRequest struct {
	EgressPolicy string    `json:"egressPolicy,omitempty"`
	EgressAllow  *[]string `json:"egressAllow,omitempty"`
}

func (in egressSettingsRequest) egressSettings() egressSettingsRequest { return in }

func (in egressSettingsRequest) applyEgress(p *core.RunnerPool) {
	if policy := strings.TrimSpace(in.EgressPolicy); policy != "" {
		p.EgressPolicy = policy
		if policy == core.EgressOpen {
			p.EgressAllow = nil
		}
	}
	if in.EgressAllow != nil {
		p.EgressAllow = *in.EgressAllow
	}
	p.NormalizeEgress()
}

// decodePoolEdit decodes a pool edit and requires an admin for its egress
// settings: the profile is a security boundary, like the warm reserve is a
// capacity one.
func (s *Service) decodePoolEdit(w http.ResponseWriter, r *http.Request, in interface {
	egressSettings() egressSettingsRequest
}) bool {
	if !decode(w, r, in) {
		return false
	}
	settings := in.egressSettings()
	if (settings.EgressPolicy != "" || settings.EgressAllow != nil) && !s.canEditWarmSettings(r) {
		problem(w, http.StatusForbidden, errEgressAdmin)
		return false
	}
	return true
}

var errEgressAdmin = errors.New("admin role required to update the network egress policy")

// keepPoolEgress applies the same rules to POST /pools, which is a full upsert.
func (s *Service) keepPoolEgress(r *http.Request, before core.RunnerPool, p *core.RunnerPool) error {
	if p.EffectiveTrust() != core.TrustTrusted || before.EffectiveTrust() != core.TrustTrusted {
		return nil // An untrusted policy is only a reference; its pool stays disabled.
	}
	if p.EgressPolicy == "" && len(p.EgressAllow) == 0 {
		p.EgressPolicy, p.EgressAllow = before.EgressPolicy, before.EgressAllow
	}
	p.NormalizeEgress()
	if (p.EgressPolicy != before.EgressPolicy || !slices.Equal(p.EgressAllow, before.EgressAllow)) && !s.canEditWarmSettings(r) {
		return errEgressAdmin
	}
	return nil
}

// checkEgressCoverage keeps a non-admin from giving a repository a looser profile
// than one of its restricted pools, such as by adding a second, open pool. An
// admin may do that; see egressNotice.
func (s *Service) checkEgressCoverage(r *http.Request, p core.RunnerPool, pools []core.RunnerPool) error {
	if s.canEditWarmSettings(r) {
		return nil
	}
	if reason, tolerated := egressConflict(p, pools); reason != "" && !tolerated {
		return errors.New("admin role required: " + reason)
	}
	return nil
}

// egressNotice tells an admin what the save does to a restriction. Others are
// refused for the same reason.
func (s *Service) egressNotice(r *http.Request, p core.RunnerPool, pools []core.RunnerPool) string {
	if !s.canEditWarmSettings(r) {
		return ""
	}
	reason, _ := egressConflict(p, pools)
	if reason == "" {
		return ""
	}
	return "Check the network access: " + reason
}

const keepRestrictionHint = "To keep the restriction, restrict or disable this pool instead"

// egressConflict says how saving p would get around a restricted pool. A disabled
// one counts too, because an operator may disable it first. The pools come from
// identifyRestrictedPools. A conflict is tolerated if the repository already has
// this pool and only GitHub's confirmation is missing.
func egressConflict(p core.RunnerPool, pools []core.RunnerPool) (reason string, tolerated bool) {
	reason, tolerated = restrictionConflict(p, pools)
	before := storedPool(pools, p.ID)
	if p.EffectiveTrust() != core.TrustTrusted || before == nil || before.RestrictsEgress() && !sameRepositoryScope(*before, p) {
		return reason, tolerated
	}
	if other, ok := looserPoolAtNewName(*before, p, pools, false); ok {
		return fmt.Sprintf("pool %q already has the new name of this repository, and allows more network access than this pool. It would run the repository's jobs next to this pool. Restrict or disable that pool first", other.Name), false
	}
	return reason, tolerated
}

// restrictionConflict is egressConflict without the looser pools that a
// restricted p would join.
func restrictionConflict(p core.RunnerPool, pools []core.RunnerPool) (reason string, tolerated bool) {
	if p.EffectiveTrust() != core.TrustTrusted {
		return "", false
	}
	kept := false
	for _, before := range pools {
		if before.ID != p.ID {
			continue
		}
		sameScope := sameRepositoryScope(before, p)
		if !sameScope && before.RestrictsEgress() {
			return "this moves a pool with a restricted network profile to another repository, so the previous one loses that restriction", false
		}
		newName := !strings.EqualFold(registeredName(p), registeredName(before))
		newLabel := slices.ContainsFunc(registeredLabels(p), func(label string) bool {
			return !slices.ContainsFunc(registeredLabels(before), func(old string) bool { return strings.EqualFold(old, label) })
		})
		// The repository already has this pool, so other edits stay possible.
		// A new name or label could take over the restricted pool's jobs.
		kept = sameScope && !newName && !newLabel && !before.ScaleSetDisabled && !p.AllowsMoreEgress(before)
		if added := addedRepositories(before, p); kept && len(added) > 0 {
			p.AllowedRepositories, kept = added, false
		}
		if kept && len(missingRepositoryIDs(before)) == 0 {
			return "", false
		}
	}
	unconfirmed := ""
	for _, other := range pools {
		if other.ID == p.ID || other.EffectiveTrust() != core.TrustTrusted || !p.AllowsMoreEgress(other) {
			continue
		}
		if kept && poolsShareName(p, other) {
			continue
		}
		shared, known := poolsShareRepository(p, other)
		if shared {
			return fmt.Sprintf("pool %q restricts the network access of this repository, and this change gives its jobs more. %s", other.Name, keepRestrictionHint), false
		}
		if !known && unconfirmed == "" {
			unconfirmed = other.Name
		}
	}
	if unconfirmed != "" {
		return fmt.Sprintf("GitHub did not confirm whether pool %q restricts the network access of this repository. Try again later, or restrict or disable this pool", unconfirmed), kept
	}
	return "", false
}

// addedRepositories lists what a shared pool serves only since this edit. A name
// that now belongs to another repository, or whose ID was unknown, counts too.
func addedRepositories(before, p core.RunnerPool) []string {
	if p.Scope.Kind != core.ScopeOrganization {
		return nil
	}
	return slices.DeleteFunc(slices.Clone(p.AllowedRepositories), func(name string) bool {
		return servesName(before, name) && before.RepositoryID(name) == p.RepositoryID(name)
	})
}

// sharedRestrictionNotice tells the owner, who may do this, how saving a shared
// pool or moving repositories gets around a restriction. A new pool has no before.
func sharedRestrictionNotice(before *core.RunnerPool, p core.RunnerPool, pools []core.RunnerPool) string {
	if before == nil {
		before = &core.RunnerPool{Scope: core.GitHubScope{Kind: core.ScopeOrganization}}
	}
	var notices []string
	// Nothing else tells the owner of an open pool that a shared one now joins,
	// even if both were saved for the same repository.
	if other, ok := looserPoolAtNewName(*before, p, pools, p.Scope.Kind == core.ScopeOrganization); ok {
		notices = append(notices, fmt.Sprintf("pool %q serves a repository that is new in this pool, and allows its jobs more. To restrict them, restrict or disable that pool", other.Name))
	}
	if reason, tolerated := restrictionConflict(p, pools); reason != "" && !tolerated {
		notices = append(notices, reason)
	}
	if len(notices) == 0 {
		return ""
	}
	return "Check the network access: " + strings.Join(notices, ". Also: ")
}

// registeredName and registeredLabels are what the listener registers at GitHub.
// They stay apart, because a manual worker registers with the labels only: a
// label that repeats the pool's own scale-set name still gets it new jobs.
func registeredName(p core.RunnerPool) string {
	return firstNonEmpty(strings.TrimSpace(p.ScaleSetName), "runnerhub")
}

func registeredLabels(p core.RunnerPool) []string {
	if len(p.Labels) == 0 {
		return []string{registeredName(p)}
	}
	return p.Labels
}

// otherRepository stands for a repository that is not the one being compared,
// although its ID is not known.
const otherRepository = -1

// sameRepository compares GitHub's IDs, which survive a rename. Without both IDs
// an equal name counts as the same repository, and other names are not known to
// be different.
func sameRepository(name string, id int64, otherName string, otherID int64) (same, known bool) {
	if id != 0 && otherID != 0 {
		return id == otherID, true
	}
	same = strings.EqualFold(strings.TrimSpace(name), strings.TrimSpace(otherName))
	return same, same
}

// sameRepositoryScope reports whether an edit keeps the pool's repository. A new
// name for the same repository does.
func sameRepositoryScope(before, p core.RunnerPool) bool {
	if before.Scope.Kind != p.Scope.Kind {
		return false
	}
	if p.Scope.Kind == core.ScopeOrganization {
		return strings.EqualFold(before.Scope.Owner, p.Scope.Owner)
	}
	old, name := before.Repositories()[0], p.Repositories()[0]
	same, _ := sameRepository(old, before.RepositoryID(old), name, p.RepositoryID(name))
	return same
}

// poolsShareRepository also matches the name when the IDs differ: a restricted
// pool still serves a new repository that took over the name of its old one.
func poolsShareRepository(a, b core.RunnerPool) (shared, known bool) {
	known = true
	for _, name := range a.Repositories() {
		for _, other := range b.Repositories() {
			same, sure := sameRepository(name, a.RepositoryID(name), other, b.RepositoryID(other))
			if same {
				return true, true
			}
			known = known && sure
		}
	}
	return poolsShareName(a, b), known || poolsShareName(a, b)
}

func poolsShareName(a, b core.RunnerPool) bool {
	return slices.ContainsFunc(a.Repositories(), func(name string) bool { return servesName(b, name) })
}

func servesName(p core.RunnerPool, name string) bool {
	return slices.ContainsFunc(p.Repositories(), func(other string) bool {
		return strings.EqualFold(strings.TrimSpace(name), strings.TrimSpace(other))
	})
}

// restrictedElsewhere finds a restricted pool that was saved for the repository
// with this ID under another name than the given one, and allows less than p.
func restrictedElsewhere(p core.RunnerPool, name string, id int64, pools []core.RunnerPool) (core.RunnerPool, bool) {
	i := slices.IndexFunc(pools, func(other core.RunnerPool) bool {
		return other.ID != p.ID && other.EffectiveTrust() == core.TrustTrusted && p.AllowsMoreEgress(other) && !servesName(other, name) &&
			slices.ContainsFunc(other.Repositories(), func(saved string) bool { return other.RepositoryID(saved) == id })
	})
	if i < 0 {
		return core.RunnerPool{}, false
	}
	return pools[i], true
}

// repositoryIdentifyTimeout bounds the lookups for one request. What is still
// unknown then counts as restricted.
const repositoryIdentifyTimeout = 10 * time.Second

// identifyRestrictedPools returns pools in which every restricted one can be
// compared with p by repository ID. Pools saved by an older version have only a
// name, which may be the one from before a rename. GitHub redirects such a name,
// and the installation on p's repository sees the target if it is p's repository.
func (s *Service) identifyRestrictedPools(ctx context.Context, p core.RunnerPool, pools []core.RunnerPool) []core.RunnerPool {
	if p.Scope.Kind != core.ScopeRepository {
		return pools
	}
	name := p.Repositories()[0]
	id := p.RepositoryID(name)
	resolver, ok := s.Catalog.(githubrunner.RepositoryResolver)
	if !ok || id == 0 {
		return pools
	}
	ctx, cancel := context.WithTimeout(ctx, repositoryIdentifyTimeout)
	defer cancel()
	pools = slices.Clone(pools)
	for i := range pools {
		if !pools[i].RestrictsEgress() || pools[i].EffectiveTrust() != core.TrustTrusted {
			continue
		}
		for _, old := range pools[i].Repositories() {
			if pools[i].RepositoryID(old) != 0 || strings.EqualFold(strings.TrimSpace(old), name) {
				continue
			}
			found, err := resolver.ResolveRepository(ctx, p.Scope, 0, strings.TrimSpace(old))
			if err != nil {
				publicerr.Log("identify repository of pool "+pools[i].ID, err)
				if !githubrunner.RateLimitRetryAt(err).IsZero() {
					return pools
				}
				continue
			}
			if found == 0 {
				found = otherRepository
			}
			pools[i].SetRepositoryID(old, found)
		}
	}
	return pools
}

// repositoryPool finds the pool that a form edits: the one with the repository's
// name, or else the one that was saved for it under an earlier name. That one
// follows the repository to its new name with all its settings.
func repositoryPool(pools []core.RunnerPool, owner, repo string, id int64, matches func(core.RunnerPool) bool) *core.RunnerPool {
	var renamed *core.RunnerPool
	for _, p := range pools {
		if p.Scope.Kind != core.ScopeRepository || !matches(p) {
			continue
		}
		if strings.EqualFold(p.Scope.Owner, owner) && strings.EqualFold(p.Scope.Repository, repo) {
			return &p
		}
		if renamed == nil && id > 0 && p.RepositoryID(p.Repositories()[0]) == id {
			p.Scope.Owner, p.Scope.Repository = owner, repo
			p.SetRepositoryID(owner+"/"+repo, id)
			renamed = &p
		}
	}
	return renamed
}

// storedPool returns a pool as saved. Disabling one that repositoryPool found by
// ID must not move it to the new name, because nothing checks that move.
func storedPool(pools []core.RunnerPool, id string) *core.RunnerPool {
	for _, p := range pools {
		if p.ID == id {
			return &p
		}
	}
	return nil
}

// looserPoolAtNewName finds a pool that a restricted one would join by following
// its repository to a new name. While the restricted pool has the old name, the
// other one is stopped or noted, because it was not saved for this repository.
// Afterwards nothing would tell it from a neighbour that an admin accepted. With
// sameID, a pool that was saved for this repository counts too.
func looserPoolAtNewName(before, p core.RunnerPool, pools []core.RunnerPool, sameID bool) (core.RunnerPool, bool) {
	if !p.RestrictsEgress() {
		return core.RunnerPool{}, false
	}
	for _, name := range p.Repositories() {
		if servesName(before, name) {
			continue
		}
		for _, other := range pools {
			if other.ID != p.ID && other.EffectiveTrust() == core.TrustTrusted && !other.ScaleSetDisabled && other.AllowsMoreEgress(p) &&
				servesName(other, name) && (sameID || other.RepositoryID(name) != p.RepositoryID(name)) {
				return other, true
			}
		}
	}
	return core.RunnerPool{}, false
}

// restrictedByOther finds a restricted pool of the repository that now has p's
// name, if that is not the repository p was saved for, or p never recorded which
// one that was.
func (s *Service) restrictedByOther(ctx context.Context, p core.RunnerPool, live int64) (string, error) {
	if p.Scope.Kind != core.ScopeRepository || live == 0 {
		return "", nil
	}
	name := p.Repositories()[0]
	switch p.RepositoryID(name) {
	case live:
		return "", nil
	case 0: // A restricted pool with p's name is an ordinary neighbour.
	default:
		name = ""
	}
	pools, err := s.Store.ListPools(ctx)
	if err != nil {
		return "", err
	}
	other, _ := restrictedElsewhere(p, name, live, pools)
	return other.Name, nil
}

// takenNameReason explains a name that now belongs to another pool's restricted
// repository. Reconnecting looks like the obvious repair, so say what it does.
func takenNameReason(other string) string {
	return fmt.Sprintf("this name now belongs to a repository whose network access pool %q restricts. To keep the restriction, restrict or disable this pool. If an admin reconnects the repository instead, its jobs get the network access of this pool", other)
}

func egressAuditDetail(p core.RunnerPool) string {
	if !p.RestrictsEgress() {
		return "egress=" + core.EgressOpen
	}
	return "egress=" + p.EgressPolicy + " allow=[" + strings.Join(p.EgressAllow, ",") + "]"
}

// outdatedEgressWorkers names the pool's idle workers that were created under a
// looser profile, so that tightening one does not leave open runners waiting
// for jobs.
func outdatedEgressWorkers(pool core.RunnerPool, workers []core.Worker) []string {
	var ids []string
	for _, w := range workers {
		if w.PoolID == pool.ID && w.State == core.WorkerReady && w.AllowsMoreEgress(pool) {
			ids = append(ids, w.ID)
		}
	}
	return ids
}

// egressPoolsLifetime bounds how long a saved profile goes unnoticed by
// heartbeats. Saving one also requests a check directly.
const egressPoolsLifetime = 30 * time.Second

// restrictedPools lists the enabled restricted pools. Every Docker heartbeat
// asks, so the list is shared for a short time instead of read each time.
func (s *Service) restrictedPools(ctx context.Context) ([]core.RunnerPool, error) {
	s.egressChecksMu.Lock()
	pools, fresh := s.egressPools, !s.egressPoolsAt.IsZero() && time.Since(s.egressPoolsAt) < egressPoolsLifetime
	s.egressChecksMu.Unlock()
	if fresh {
		return pools, nil
	}
	pools, err := s.Store.ListPools(ctx)
	if err != nil {
		return nil, err
	}
	pools = slices.DeleteFunc(pools, func(p core.RunnerPool) bool { return p.ScaleSetDisabled || !p.RestrictsEgress() })
	s.egressChecksMu.Lock()
	s.egressPools, s.egressPoolsAt = pools, time.Now()
	s.egressChecksMu.Unlock()
	return pools, nil
}

// egressRequestLifetime gives an admin time to repeat a preflight that found
// only unverified hosts.
const egressRequestLifetime = 10 * time.Minute

// requestEgressCheck asks a host to verify enforcement for a pool that is not
// saved yet. Saving a profile needs an eligible host, so without this the first
// restricted profile could never be created.
func (s *Service) requestEgressCheck(host core.Host, pool core.RunnerPool) {
	if !scheduler.WantsEgressCheck(host, pool) {
		return
	}
	s.egressChecksMu.Lock()
	defer s.egressChecksMu.Unlock()
	if s.egressChecks == nil {
		s.egressChecks = map[string]time.Time{}
	}
	s.egressChecks[host.ID] = time.Now().Add(egressRequestLifetime)
}

// wantsEgressCheck reports whether this heartbeat's host has to verify
// internet-only egress. Hosts that no restricted pool could use are left alone.
func (s *Service) wantsEgressCheck(ctx context.Context, b agent.Heartbeat) bool {
	if b.Capabilities.Provider != "docker" {
		return false
	}
	s.egressChecksMu.Lock()
	until, requested := s.egressChecks[b.HostID]
	if requested && time.Now().After(until) {
		delete(s.egressChecks, b.HostID)
		requested = false
	}
	s.egressChecksMu.Unlock()
	if requested {
		return true
	}
	pools, err := s.restrictedPools(ctx)
	if err != nil {
		log.Printf("egress check for host %s: %v", b.HostID, err)
		return false
	}
	if len(pools) == 0 {
		return false
	}
	host, err := s.Store.GetHost(ctx, b.HostID)
	if err != nil {
		log.Printf("egress check for host %s: %v", b.HostID, err)
		return false
	}
	return slices.ContainsFunc(pools, func(p core.RunnerPool) bool { return scheduler.WantsEgressCheck(host, p) })
}
