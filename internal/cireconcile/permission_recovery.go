package cireconcile

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/store"
)

const (
	// PermissionRecoveryRunsPerPass bounds how many permission-quarantined
	// runs are released for a recheck per pass (one pass per minute) once
	// access is proven. Each run costs a few GitHub requests, and scale-set
	// listeners share the installation's request quota, so catch-up after a
	// permission grant is spread out rather than done in one burst.
	PermissionRecoveryRunsPerPass = 5
	// PermissionProbeInterval is how often a repository whose runs are all
	// quarantined for missing permission gets one canary recheck. Canaries
	// count against PermissionRecoveryRunsPerPass. Permission
	// is granted per installation and repository, so one successful read
	// proves every other permission_denied quarantine for it is stale.
	PermissionProbeInterval = 15 * time.Minute
)

const permissionDeniedReason = "permission_denied"

// permissionRecovery collects, for one pass, the evidence needed to release
// permission quarantines early instead of waiting out their backoff.
type permissionRecovery struct {
	// parked holds permission_denied quarantines that were still waiting.
	parked map[string][]store.CIWorkflowRunQuarantine
	// readable marks repositories with at least one successful run read.
	readable map[string]bool
	// denied marks repositories that returned a new permission denial.
	denied map[string]bool
}

func newPermissionRecovery() *permissionRecovery {
	return &permissionRecovery{
		parked:   map[string][]store.CIWorkflowRunQuarantine{},
		readable: map[string]bool{},
		denied:   map[string]bool{},
	}
}

func (p *permissionRecovery) park(repository string, record store.CIWorkflowRunQuarantine) {
	if record.Reason != permissionDeniedReason {
		return
	}
	record.Repository = repository
	p.parked[repository] = append(p.parked[repository], record)
}

func (p *permissionRecovery) quarantined(repository, reason string) {
	if reason == permissionDeniedReason {
		p.denied[repository] = true
	}
}

// releasePermissionQuarantines makes selected permission quarantines due
// immediately; the next pass rechecks them. All releases share one per-pass
// budget, newest runs first:
//   - a repository that proved readable this pass may use the remaining
//     budget;
//   - a repository with no proof gets a single canary, at most once per
//     PermissionProbeInterval after its last release;
//   - a repository that was denied again this pass, or whose account was
//     rate-limited, releases nothing.
//
// Readable repositories are served before canaries, except that one slot is
// kept for a canary whenever one is due. Within each group the repository
// released least recently goes first, so no repository starves when many
// are blocked.
func (r *Reconciler) releasePermissionQuarantines(ctx context.Context, metadataStore store.CIMetadataStore, now time.Time, p *permissionRecovery, gate *rateLimitGate) error {
	var readable, probes []string
	for repository, records := range p.parked {
		// A rate-limited account gets no releases this pass; they would only
		// add requests to a quota that is already exhausted.
		if len(records) == 0 || p.denied[repository] || (gate != nil && gate.limitedRepository(repository)) {
			continue
		}
		if p.readable[repository] {
			readable = append(readable, repository)
		} else if now.Sub(r.lastPermissionRelease[repository]) >= PermissionProbeInterval {
			probes = append(probes, repository)
		}
	}
	leastRecentFirst := func(repositories []string) {
		sort.Slice(repositories, func(i, j int) bool {
			a, b := r.lastPermissionRelease[repositories[i]], r.lastPermissionRelease[repositories[j]]
			if !a.Equal(b) {
				return a.Before(b)
			}
			return repositories[i] < repositories[j]
		})
	}
	leastRecentFirst(readable)
	leastRecentFirst(probes)

	budget := PermissionRecoveryRunsPerPass
	var errs []error
	release := func(repository string, limit int, why string) {
		records := p.parked[repository]
		sort.Slice(records, func(i, j int) bool { return records[i].RunID > records[j].RunID })
		released := 0
		for _, record := range records {
			if released == limit {
				break
			}
			// Keep the failure count so a run that is still denied backs off
			// further instead of restarting at the first delay. The store
			// requires the retry to follow the last failure.
			record.RetryAfter = now
			if !record.RetryAfter.After(record.LastFailureAt) {
				record.RetryAfter = record.LastFailureAt.Add(time.Nanosecond)
			}
			if err := metadataStore.UpsertCIWorkflowRunQuarantine(ctx, record); err != nil {
				errs = append(errs, err)
				continue
			}
			released++
		}
		if released == 0 {
			return
		}
		budget -= released
		if r.lastPermissionRelease == nil {
			r.lastPermissionRelease = map[string]time.Time{}
		}
		r.lastPermissionRelease[repository] = now
		if r.Store != nil {
			_ = r.Store.AppendAudit(ctx, core.AuditEvent{
				Actor: "ci-reconciler", Action: "release_workflow_run_quarantine", ResourceType: "ci_workflow_run",
				ResourceID: repository, Result: "released",
				SafeDetail: fmt.Sprintf("%s; rechecking %d of %d permission-denied run(s)", why, released, len(records)),
			})
		}
	}
	// Keep one slot for the longest-waiting canary so a large readable
	// backlog cannot delay probes for other repositories indefinitely.
	reserved := 0
	if len(probes) > 0 {
		reserved = 1
	}
	for _, repository := range readable {
		if budget-reserved <= 0 {
			break
		}
		release(repository, budget-reserved, "repository is readable again")
	}
	for _, repository := range probes {
		if budget <= 0 {
			break
		}
		release(repository, 1, "probing whether access was granted")
	}
	return errors.Join(errs...)
}
