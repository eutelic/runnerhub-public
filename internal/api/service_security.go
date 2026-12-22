package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/githubrunner"
)

// Discovery polls every ten seconds. Cache positive repository visibility
// only for that listing. Onboarding and every real admission always go to
// GitHub and invalidate any earlier discovery result, including on error.
type discoveryVisibility struct {
	repo    githubrunner.Repository
	expires time.Time
}

type visibilityCatalog struct {
	githubrunner.Catalog
	s         *Service
	discovery bool
}

func (c visibilityCatalog) GetRepository(ctx context.Context, owner, name string) (githubrunner.Repository, error) {
	key := strings.ToLower(owner + "/" + name)
	s := c.s
	if c.discovery {
		s.visibilityMu.Lock()
		entry := s.visibility[key]
		s.visibilityMu.Unlock()
		if time.Now().Before(entry.expires) {
			return entry.repo, nil
		}
	}
	s.visibilityMu.Lock()
	generation, epoch := s.visibilityGen[key], s.visibilityEpoch
	s.visibilityMu.Unlock()
	start := time.Now()
	repo, err := c.Catalog.GetRepository(ctx, owner, name)
	s.visibilityMu.Lock()
	defer s.visibilityMu.Unlock()
	if !c.discovery {
		// A real admission or onboarding lookup supersedes any older in-flight
		// discovery lookup, which must not repopulate stale visibility.
		s.bumpVisibilityGeneration(key)
		generation, epoch = s.visibilityGen[key], s.visibilityEpoch
	}
	if err != nil || !repo.Private || !strings.EqualFold(repo.FullName, key) {
		delete(s.visibility, key)
		if c.discovery {
			s.bumpVisibilityGeneration(key)
		}
	} else if s.visibilityGen[key] == generation && s.visibilityEpoch == epoch {
		if s.visibility == nil || len(s.visibility) >= 1024 {
			s.visibility = make(map[string]discoveryVisibility)
		}
		s.visibility[key] = discoveryVisibility{repo: repo, expires: start.Add(time.Minute)}
	}
	return repo, err
}

// Caller holds visibilityMu. The generation map is bounded like the cache.
func (s *Service) bumpVisibilityGeneration(key string) {
	if s.visibilityGen == nil || len(s.visibilityGen) >= 4096 {
		// Dropping the counters invalidates every in-flight lookup via the epoch.
		s.visibilityGen = make(map[string]uint64)
		s.visibilityEpoch++
	}
	s.visibilityGen[key]++
}

func (s *Service) inspectSecurity(ctx context.Context, p core.RunnerPool) (githubrunner.PoolSecurityPosture, error) {
	return s.checkAssignment(ctx, p, false)
}

// checkAssignment fails closed when no catalog is configured: InspectPoolSecurity
// rejects a nil catalog rather than treating the pool as unverified-but-safe.

func (s *Service) checkAssignment(ctx context.Context, p core.RunnerPool, discovery bool) (githubrunner.PoolSecurityPosture, error) {
	catalog := s.Catalog
	if catalog != nil && p.Scope.Kind == core.ScopeRepository {
		catalog = visibilityCatalog{Catalog: catalog, s: s, discovery: discovery}
	}
	posture, err := githubrunner.InspectPoolSecurity(ctx, catalog, p)
	if err != nil && p.Scope.Kind == core.ScopeOrganization {
		return posture, orgRunnerAccessError(err)
	}
	return posture, err
}

// Apply after validating the requested profile, including any selector.
func stagePool(p *core.RunnerPool) {
	p.TrustClass = p.EffectiveTrust()
	if p.TrustClass == core.TrustUntrusted {
		p.ScaleSetDisabled = true
		p.HostSelector = map[string]string{core.UntrustedDedicatedTag: "true"}
	}
}

// Check all pools, including disabled ones. Reusing an existing identity can
// otherwise rebind a still-live listener or a delayed worker command.
func checkPoolBinding(p core.RunnerPool, pools []core.RunnerPool) error {
	for _, other := range pools {
		if p.ID == other.ID {
			if p.EffectiveTrust() != other.EffectiveTrust() {
				return errors.New("pool trust class is immutable")
			}
			continue
		}
		if p.EffectiveTrust() == core.TrustTrusted && other.EffectiveTrust() == core.TrustTrusted {
			continue
		}
		if p.Scope.Kind == core.ScopeOrganization && other.Scope.Kind == core.ScopeOrganization &&
			strings.EqualFold(p.Scope.Owner, other.Scope.Owner) &&
			(p.RunnerGroupID == other.RunnerGroupID || strings.EqualFold(p.ScaleSetName, other.ScaleSetName)) {
			return errors.New("untrusted runner group and scale set must be dedicated to one pool")
		}
	}
	return nil
}

func (s *Service) checkPoolWrite(w http.ResponseWriter, r *http.Request, p core.RunnerPool) bool {
	posture, err := s.inspectSecurity(r.Context(), p)
	if err != nil {
		problem(w, http.StatusBadGateway, err)
		return false
	}
	if !posture.Safe {
		problem(w, http.StatusConflict, errors.New(strings.Join(posture.Reasons, "; ")))
		return false
	}
	return true
}

func (s *Service) requireSafeSecurity(ctx context.Context, p core.RunnerPool, repository string) error {
	if p.Scope.Kind == core.ScopeOrganization && p.ScaleSetDisabled {
		return errors.New("organization scale set is disabled")
	}
	posture, err := s.inspectSecurity(ctx, p)
	if err != nil {
		return err
	}
	if !posture.Safe {
		return errors.New(strings.Join(posture.Reasons, "; "))
	}
	if p.EffectiveTrust() != core.TrustTrusted {
		return core.ErrUntrustedIsolation
	}
	if p.Scope.Kind == core.ScopeOrganization {
		pools, err := s.Store.ListPools(ctx)
		if err != nil {
			return err
		}
		if err := s.checkOrganizationPool(p, pools); err != nil {
			return err
		}
	}
	if repository == "" {
		return nil // No job assigned yet. GitHub enforces the inspected scope.
	}
	if p.Scope.Kind == core.ScopeRepository {
		if !strings.EqualFold(repository, p.Scope.Owner+"/"+p.Scope.Repository) {
			return errors.New("worker repository differs from the inspected pool")
		}
		return nil
	}
	owner, name, ok := strings.Cut(repository, "/")
	if !ok || !validQueueRepository(owner, name) || !strings.EqualFold(owner, p.Scope.Owner) {
		return errors.New("worker repository is outside the inspected organization")
	}
	if strings.EqualFold(posture.RunnerGroup.Visibility, "selected") {
		if !slices.ContainsFunc(posture.AccessibleRepositories, func(allowed string) bool { return strings.EqualFold(allowed, repository) }) {
			return errors.New("worker repository is outside the selected GitHub runner group")
		}
	}
	repo, err := s.Catalog.GetRepository(ctx, owner, name)
	if err != nil || !repo.Private || !strings.EqualFold(repo.FullName, repository) {
		return errors.New("could not verify private worker repository")
	}
	return nil
}

// Check both directions of a migration, including the generic pool upsert.
// Caller serializes pool mutations through poolMutationMu.
func (s *Service) checkRepositoryPool(w http.ResponseWriter, r *http.Request, p core.RunnerPool, pools []core.RunnerPool) bool {
	for _, other := range pools {
		if other.Scope.Kind != core.ScopeOrganization {
			continue
		}
		if other.ID == p.ID && (other.EffectiveTrust() != core.TrustUntrusted || p.EffectiveTrust() != core.TrustUntrusted) {
			problem(w, http.StatusForbidden, errors.New("use organization-pools to update an organization pool"))
			return false
		}
		if !p.ScaleSetDisabled && !other.ScaleSetDisabled && poolsHaveRoutingConflict(other, p) {
			problem(w, http.StatusConflict, fmt.Errorf("an enabled organization pool %q already routes this repository on the same label; disable it or choose a distinct label", other.Name))
			return false
		}
	}
	return s.checkPoolWrite(w, r, p)
}

// checkOrganizationIsolation is an explicit allowlist. Shared organization
// pools run jobs from several repositories, so only ephemeral trusted
// containers qualify; container-dind is reserved for the single shared
// publisher scale set and still needs policy approval for privileged
// workers. Untrusted pools are held to core.ValidatePoolTrust's disposable
// VM or microVM requirement. Everything else, including host-persistent, is
// rejected.
func (s *Service) checkOrganizationIsolation(pool core.RunnerPool) error {
	if pool.EffectiveTrust() == core.TrustUntrusted {
		return core.ValidatePoolTrust(pool)
	}
	switch pool.Isolation {
	case core.IsolationContainerTrusted:
		if isPublisherPool(pool) {
			return errors.New("the shared publisher label requires explicit container-dind isolation")
		}
		return nil
	case core.IsolationContainerDinD:
		if !strings.EqualFold(pool.ScaleSetName, publisherScaleSetName) || len(pool.Labels) != 1 || !strings.EqualFold(pool.Labels[0], publisherScaleSetName) {
			return fmt.Errorf("restricted shared publisher pools must use only the %q label", publisherScaleSetName)
		}
		if !s.Policy.AllowPrivileged {
			return errors.New("container-dind requires privileged worker mode to be enabled")
		}
		return nil
	default:
		return fmt.Errorf("organization pools support only %s isolation (or %s for the %q publisher scale set); %q is not allowed", core.IsolationContainerTrusted, core.IsolationContainerDinD, publisherScaleSetName, pool.Isolation)
	}
}

func (s *Service) checkOrganizationPool(pool core.RunnerPool, pools []core.RunnerPool) error {
	if err := core.ValidateRunnerPool(pool); err != nil {
		return err
	}
	if err := s.Policy.ValidatePool(pool); err != nil {
		return err
	}
	if strings.TrimSpace(pool.ScaleSetName) == "" {
		return errors.New("organization pool requires a scale-set name")
	}
	if err := s.checkOrganizationIsolation(pool); err != nil {
		return err
	}
	if err := checkPoolBinding(pool, pools); err != nil {
		return err
	}
	for _, other := range pools {
		if other.ID == pool.ID || other.ScaleSetDisabled {
			continue
		}
		if other.Scope.Kind == core.ScopeOrganization && strings.EqualFold(other.Scope.Owner, pool.Scope.Owner) {
			if strings.EqualFold(other.ScaleSetName, pool.ScaleSetName) {
				return errors.New("duplicate organization scale-set configuration exists; disable it before onboarding")
			}
			if other.RunnerGroupID == pool.RunnerGroupID && other.Isolation != pool.Isolation {
				return errors.New("use separate GitHub runner groups for different isolation modes")
			}
		}
		if poolsHaveRoutingConflict(pool, other) {
			return fmt.Errorf("scale-set label %q already routes an allowed repository through pool %q; choose a distinct label before migrating workflows", pool.ScaleSetName, other.Name)
		}
	}
	return nil
}
