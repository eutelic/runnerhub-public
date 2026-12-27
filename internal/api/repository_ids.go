package api

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/githubrunner"
	"github.com/eutelic/runnerhub/internal/publicerr"
)

// repositoryIDBackfill records GitHub's repository IDs for pools that an older
// version saved. Until then a rename is only noticed through GitHub's redirect,
// which ends when another repository takes the old name.
//
// It is not safe for concurrent use; RunRepositoryIDBackfill is its only caller.
type repositoryIDBackfill struct {
	s         *Service
	attempted map[string]time.Time        // pool ID -> last lookup
	answered  map[string]repositoryAnswer // by pool, installation and repository name
	paused    time.Time                   // no lookups before this, because GitHub asked to wait
}

// repositoryAnswer counts GitHub's answers that did not lead to a saved ID, mostly
// "not found".
type repositoryAnswer struct {
	count int
	last  time.Time
}

// These bound the pause before a repository that GitHub does not find is looked
// up again. While a restricted pool has no ID, open pools wait for it, and one
// under the repository's new name keeps running.
const (
	repositoryIDMaxWait           = 24 * time.Hour
	restrictedRepositoryIDMaxWait = time.Hour
)

// wait doubles with every answer, from five minutes to p's limit.
func (a repositoryAnswer) wait(p core.RunnerPool) time.Duration {
	limit := repositoryIDMaxWait
	if p.RestrictsEgress() {
		limit = restrictedRepositoryIDMaxWait
	}
	if a.count > 9 { // Five minutes, doubled nine times, are more than a day.
		return limit
	}
	return min(installationRecoveryCooldown<<(a.count-1), limit)
}

func answerKey(p core.RunnerPool, name string) string {
	return fmt.Sprintf("%s\x00%d\x00%s", p.ID, p.GitHubInstallationID, strings.ToLower(name))
}

// due lists the repositories to look up now.
func (b *repositoryIDBackfill) due(p core.RunnerPool, now time.Time) []string {
	return slices.DeleteFunc(missingRepositoryIDs(p), func(name string) bool {
		answer, ok := b.answered[answerKey(p, name)]
		return ok && now.Before(answer.last.Add(answer.wait(p)))
	})
}

// postpone notes the answers. A failed lookup has none, so it is repeated soon.
func (b *repositoryIDBackfill) postpone(p core.RunnerPool, answers map[string]int64, now time.Time) {
	if b.answered == nil {
		b.answered = map[string]repositoryAnswer{}
	}
	for name := range answers {
		key := answerKey(p, name)
		b.answered[key] = repositoryAnswer{b.answered[key].count + 1, now}
	}
}

// RunRepositoryIDBackfill runs until ctx is cancelled. It asks GitHub only about
// pools without an ID, with the same pauses as the installation recovery.
func (s *Service) RunRepositoryIDBackfill(ctx context.Context) {
	b := repositoryIDBackfill{s: s, attempted: map[string]time.Time{}}
	for {
		if err := b.once(ctx, time.Now()); err != nil && ctx.Err() == nil {
			publicerr.Log("repository ID backfill", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(installationRecoveryTick):
		}
	}
}

// once looks up at most one pool, the one that has waited longest. Open pools wait
// until every restricted one has its IDs: only then is it known whether an open
// pool's name now belongs to a restricted repository.
func (b *repositoryIDBackfill) once(ctx context.Context, now time.Time) error {
	if now.Before(b.paused) {
		return nil
	}
	pools, err := b.s.Store.ListPools(ctx)
	if err != nil {
		return err
	}
	pools = slices.DeleteFunc(pools, func(p core.RunnerPool) bool {
		return p.EffectiveTrust() != core.TrustTrusted || len(missingRepositoryIDs(p)) == 0
	})
	restrictedLeft := slices.ContainsFunc(pools, core.RunnerPool.RestrictsEgress)
	var next *core.RunnerPool
	for i, p := range pools {
		if restrictedLeft && !p.RestrictsEgress() || now.Sub(b.attempted[p.ID]) < installationRecoveryCooldown || len(b.due(p, now)) == 0 {
			continue
		}
		if next == nil || b.attempted[p.ID].Before(b.attempted[next.ID]) {
			next = &pools[i]
		}
	}
	if next == nil {
		return nil
	}
	b.attempted[next.ID] = now
	lookup, cancel := context.WithTimeout(ctx, repositoryIdentifyTimeout)
	defer cancel()
	due := b.due(*next, now)
	found, err := b.s.lookUpRepositoryIDs(lookup, *next, due)
	b.postpone(*next, found, now)
	if retryAt := githubrunner.RateLimitRetryAt(err); !retryAt.IsZero() {
		b.paused = retryAt
	} else {
		b.s.noteMissingRepositories(*next, due, found)
	}
	// A shared pool may have many repositories, so keep what was found.
	if err := errors.Join(err, b.s.saveRepositoryIDs(ctx, *next, found)); err != nil {
		return fmt.Errorf("pool %s: %w", next.ID, err)
	}
	return nil
}

func missingRepositoryIDs(p core.RunnerPool) []string {
	var missing []string
	for _, name := range p.Repositories() {
		if p.RepositoryID(name) == 0 {
			missing = append(missing, strings.TrimSpace(name))
		}
	}
	return missing
}

// lookUpRepositoryIDs returns GitHub's answers by name, 0 for a repository that it
// does not find. A name whose lookup failed is missing.
func (s *Service) lookUpRepositoryIDs(ctx context.Context, p core.RunnerPool, names []string) (map[string]int64, error) {
	catalog := s.Catalog
	if organizations, ok := catalog.(githubrunner.OrganizationCatalog); ok && p.Scope.Kind == core.ScopeOrganization {
		bound, err := organizations.ForOrganizationInstallation(ctx, p.Scope, p.GitHubInstallationID)
		if err != nil {
			return nil, err
		}
		catalog = bound
	}
	resolver, ok := catalog.(githubrunner.RepositoryResolver)
	if !ok {
		return nil, nil
	}
	found := map[string]int64{}
	var failed error
	for _, name := range names {
		id, err := resolver.ResolveRepository(ctx, p.Scope, p.GitHubInstallationID, name)
		if err != nil {
			failed = err
			if !githubrunner.RateLimitRetryAt(err).IsZero() {
				break
			}
			continue
		}
		found[name] = id
	}
	return found, failed
}

// saveRepositoryIDs re-reads the pool under the mutation lock, so an edit made
// meanwhile wins and a recorded ID is never replaced. An ID that a more restricted
// pool has under another name is not saved but noted on the pool.
func (s *Service) saveRepositoryIDs(ctx context.Context, seen core.RunnerPool, found map[string]int64) error {
	if len(found) == 0 {
		return nil
	}
	s.poolMutationMu.Lock()
	defer s.poolMutationMu.Unlock()
	current, err := s.Store.GetPool(ctx, seen.ID)
	if err != nil {
		return err
	}
	if current.Scope != seen.Scope || current.GitHubInstallationID != seen.GitHubInstallationID {
		return nil
	}
	pools, err := s.Store.ListPools(ctx)
	if err != nil {
		return err
	}
	saved := 0
	for _, name := range missingRepositoryIDs(current) {
		if id := found[name]; id > 0 {
			if other, taken := restrictedElsewhere(current, name, id, pools); taken {
				// Recording it would accept that this pool serves the repository.
				s.noteRepository(current.ID, name, takenNameReason(other.Name))
				continue
			}
			current.SetRepositoryID(name, id)
			saved++
		}
	}
	if saved == 0 {
		return nil
	}
	return s.savePool(ctx, current)
}

// noteMissingRepositories records which repositories GitHub did not identify.
func (s *Service) noteMissingRepositories(p core.RunnerPool, names []string, found map[string]int64) {
	for _, name := range names {
		note := ""
		if found[name] == 0 {
			note = "RunnerHub could not read GitHub's ID of this repository, so it does not notice a rename. Check that the repository still exists under this name and that the GitHub App can access it"
		}
		s.noteRepository(p.ID, name, note)
	}
}

func (s *Service) noteRepository(poolID, name, note string) {
	s.repositoryNotesMu.Lock()
	defer s.repositoryNotesMu.Unlock()
	if s.repositoryNotes == nil {
		s.repositoryNotes = map[string]map[string]string{}
	}
	if s.repositoryNotes[poolID] == nil {
		s.repositoryNotes[poolID] = map[string]string{}
	}
	s.repositoryNotes[poolID][name] = note
}

// repositoryNote says why repositories of a pool have no ID. The notes are not
// stored: the next lookup after a restart writes them again.
func (s *Service) repositoryNote(p core.RunnerPool) string {
	s.repositoryNotesMu.Lock()
	defer s.repositoryNotesMu.Unlock()
	var notes []string
	for _, name := range missingRepositoryIDs(p) {
		if note := s.repositoryNotes[p.ID][name]; note != "" {
			notes = append(notes, name+": "+note)
		}
	}
	return strings.Join(notes, "; ")
}
