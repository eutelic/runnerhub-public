package api

import (
	"context"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/githubrunner"
)

const (
	// The pause after each lookup bounds GitHub load for the whole service.
	installationRecoveryTick     = 10 * time.Second
	installationRecoveryCooldown = 5 * time.Minute
	installationRecoveryTimeout  = 5 * time.Second
)

// installationRecoverer repairs repository pools whose GitHub App installation
// ID is missing, or is suspect because their listener is failing (the App may
// have been reinstalled). GitHub is asked with the App's own identity, so this
// can only bind a pool to an installation of this App on this repository.
// Discovery's policy and visibility checks still decide whether it is served.
//
// It is not safe for concurrent use; RunInstallationRecovery is its only caller.
type installationRecoverer struct {
	s         *Service
	attempted map[string]time.Time // pool ID -> last lookup
	returned  time.Time            // when someone last came back from installing the App
}

// RunInstallationRecovery runs until ctx is cancelled.
func (s *Service) RunInstallationRecovery(ctx context.Context) {
	r := installationRecoverer{s: s, attempted: map[string]time.Time{}}
	for {
		if err := r.once(ctx, time.Now()); err != nil && ctx.Err() == nil {
			log.Printf("installation recovery: %q", truncate(err.Error()))
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(installationRecoveryTick):
		}
	}
}

// once looks up at most one pool: the one that has waited longest, so
// persistently failing pools cannot starve the others.
func (r *installationRecoverer) once(ctx context.Context, now time.Time) error {
	resolver, ok := r.s.Catalog.(githubrunner.InstallationResolver)
	if !ok {
		return nil
	}
	pools, err := r.s.Store.ListPools(ctx)
	if err != nil {
		return err
	}
	if r.s.installationReturned.Swap(false) {
		r.returned = now
	}
	statuses := r.s.scaleSetStatusSnapshot()
	var next *core.RunnerPool
	for i, p := range pools {
		last := r.attempted[p.ID]
		if !needsInstallationRecovery(p, statuses[p.ID].State) || now.Sub(last) < installationRecoveryCooldown && !last.Before(r.returned) {
			continue
		}
		if next == nil || last.Before(r.attempted[next.ID]) {
			next = &pools[i]
		}
	}
	if next == nil {
		return nil
	}
	r.attempted[next.ID] = now
	lookup, cancel := context.WithTimeout(ctx, installationRecoveryTimeout)
	defer cancel()
	id, err := resolver.ResolveInstallation(lookup, next.Scope)
	if err != nil {
		return fmt.Errorf("pool %s: %w", next.ID, err)
	}
	if id == next.GitHubInstallationID {
		return nil
	}
	if err := r.s.saveRecoveredInstallation(ctx, *next, id); err != nil {
		return fmt.Errorf("pool %s: save: %w", next.ID, err)
	}
	return nil
}

func needsInstallationRecovery(p core.RunnerPool, listenerState string) bool {
	if p.Scope.Kind != core.ScopeRepository || p.ScaleSetDisabled || p.EffectiveTrust() != core.TrustTrusted {
		return false
	}
	return p.GitHubInstallationID <= 0 || listenerState == "error" || listenerState == "backing_off"
}

// saveRecoveredInstallation re-reads the pool under the mutation lock so a
// concurrent disable or reconnect always wins.
func (s *Service) saveRecoveredInstallation(ctx context.Context, seen core.RunnerPool, id int64) error {
	s.poolMutationMu.Lock()
	defer s.poolMutationMu.Unlock()
	current, err := s.Store.GetPool(ctx, seen.ID)
	if err != nil {
		return err
	}
	if current.ScaleSetDisabled || current.Scope != seen.Scope || current.GitHubInstallationID != seen.GitHubInstallationID {
		return nil
	}
	// Discovery must verify the repository again through the new installation.
	s.forgetVisibility(current.Scope)
	current.GitHubInstallationID = id
	if err := s.savePool(ctx, current); err != nil {
		return err
	}
	_ = s.Store.AppendAudit(ctx, core.AuditEvent{
		Actor: "control", Action: "recover_installation", ResourceType: "pool", ResourceID: current.ID, Result: "ok",
		SafeDetail: fmt.Sprintf("GitHub App installation %d -> %d", seen.GitHubInstallationID, id),
	})
	return nil
}

func (s *Service) forgetVisibility(scope core.GitHubScope) {
	key := strings.ToLower(scope.Owner + "/" + scope.Repository)
	s.visibilityMu.Lock()
	defer s.visibilityMu.Unlock()
	delete(s.visibility, key)
	s.bumpVisibilityGeneration(key)
}
