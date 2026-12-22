package reconcile

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/store"
)

// DefaultHostLostAfter is deliberately generous: a host that was merely
// partitioned, rebooting or in maintenance may still be running its workers,
// and releasing their capacity early could oversubscribe a reachable machine.
const DefaultHostLostAfter = 2 * time.Hour

// MinHostLostAfter bounds a configured threshold so a typo cannot abandon
// workers of a host that is only briefly late.
const MinHostLostAfter = 10 * time.Minute

func (r *Reconciler) hostLostAfter() time.Duration {
	switch {
	case r.HostLostAfter <= 0:
		return DefaultHostLostAfter
	case r.HostLostAfter < MinHostLostAfter:
		return MinHostLostAfter
	default:
		return r.HostLostAfter
	}
}

// hostLost reports whether a host has gone unseen beyond the threshold while
// the control plane was listening. A host that never reported a heartbeat, or
// that is still marked online, is never lost.
func (r *Reconciler) hostLost(ctx context.Context, h core.Host, now time.Time, after time.Duration) bool {
	switch h.State {
	case core.HostOnline, core.HostArchived:
		return false
	}
	return !h.LastSeenAt.IsZero() && now.Sub(h.LastSeenAt) >= after && r.heardFor(ctx, h.LastSeenAt, now) >= after
}

// Release pool slots but retain physical reservations until manual resolution.
// A timed-out create can already be logically deleted. Its outstanding lease
// is evidence the provider may have allocated resources without returning a handle.
func (r *Reconciler) releaseLostHostWorkers(ctx context.Context, workers []core.Worker) error {
	releaser, ok := r.Store.(store.LostHostWorkerReleaser)
	if !ok {
		if len(workers) == 0 {
			return nil
		}
		return errors.New("store cannot atomically release lost-host workers")
	}
	deleted, err := releaser.ListDeletedWorkersWithUnconfirmedCreate(ctx)
	if err != nil {
		return err
	}
	if len(workers)+len(deleted) == 0 {
		return nil
	}
	now := r.Now()
	lostAfter := r.hostLostAfter()
	lostBefore := now.Add(-lostAfter)
	hosts, err := r.Store.ListHosts(ctx)
	if err != nil {
		return err
	}
	byID := make(map[string]core.Host, len(hosts))
	for _, host := range hosts {
		byID[host.ID] = host
	}
	released := map[string]int{}
	expired := map[string]int{}
	var errs []error
	for i, before := range append(workers, deleted...) {
		host, ok := byID[before.HostID]
		deferred := before.State != core.WorkerDeleted && !before.HostLostAt.IsZero()
		if !ok || host.State == core.HostArchived || (deferred && host.LostCleanupFull()) {
			continue
		}
		release := store.LostWorkerRelease{Before: before, LostBefore: lostBefore, Now: now}
		if !deferred && !r.hostLost(ctx, host, now, lostAfter) {
			// An outstanding lease can still return normally. Only move
			// reservations persisted by expiry, including after reconnect.
			if !before.UnconfirmedCreate || host.State == core.HostOffline {
				continue
			}
			release.QuarantineOnly = true
		}
		res, err := releaser.ReleaseLostHostWorker(ctx, release)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if !res.Saved {
			continue // Changed concurrently or host came back online.
		}
		w := res.Worker
		if i < len(workers) {
			workers[i] = w
		}
		if deferred {
			continue
		}
		if release.QuarantineOnly {
			result := "quarantined"
			if !res.Quarantined {
				result = "quarantine_full"
			}
			_ = r.Store.AppendAudit(ctx, core.AuditEvent{Actor: "reconciler", Action: "unconfirmed_create", ResourceType: "worker", ResourceID: w.ID, Result: result, SafeDetail: "Create expired without a result. Physical capacity remains reserved."})
			continue
		}
		released[w.HostID]++
		expired[w.HostID] += res.CommandsExpired
		r.clearGitHubPoll(w.ID)
		detail := fmt.Sprintf("host %s unseen since %s; physical cleanup unverified; previous state %s", host.ID, host.LastSeenAt.UTC().Format(time.RFC3339), before.State)
		if res.Quarantined {
			detail += "; resources quarantined until an admin resolves them"
		} else if w.State != core.WorkerDeleted {
			detail += "; quarantine full, reservation held on worker"
		}
		_ = r.Store.AppendAudit(ctx, core.AuditEvent{Actor: "reconciler", Action: "worker_host_lost", ResourceType: "worker", ResourceID: w.ID, Result: "released", SafeDetail: truncate(detail)})
	}
	for hostID, n := range released {
		_ = r.Store.AppendAudit(ctx, core.AuditEvent{Actor: "reconciler", Action: "host_lost", ResourceType: "host", ResourceID: hostID, Result: "released",
			SafeDetail: fmt.Sprintf("released %d workers; expired %d undeliverable commands", n, expired[hostID])})
	}
	return errors.Join(errs...)
}
