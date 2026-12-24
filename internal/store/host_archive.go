package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/eutelic/runnerhub/internal/core"
)

// Archiving is deliberately non-destructive: workers, audit and command history stay intact.
var ErrHostArchived = errors.New("archived host cannot be updated")
var ErrHostNotArchivable = errors.New("host cannot be archived safely")

// HostUpdater performs an atomic read-modify-write of one host row.
type HostUpdater interface {
	UpdateHost(ctx context.Context, id string, mutate func(*core.Host) error) (core.Host, error)
}

type HostArchiver interface {
	ArchiveHost(context.Context, string, string, time.Time) (core.Host, error)
}

// ForceArchiveReport describes what a forced archive abandoned on a dead host.
type ForceArchiveReport struct {
	WorkersReleased []string
	CommandsExpired int
	AlreadyArchived bool
}

// HostForceArchiver retires an unreachable host whose workers can no longer
// report. Workers that never reached deleted are marked lost (core.Worker
// MarkHostLost) and the host's undeliverable commands are expired, all in one
// atomic step. The same offline/heartbeat and merge-target checks apply.
type HostForceArchiver interface {
	ForceArchiveHost(ctx context.Context, id, targetID, actor string, now time.Time) (core.Host, ForceArchiveReport, error)
}

func forceArchiveAudit(host core.Host, report ForceArchiveReport, actor string) core.AuditEvent {
	detail := fmt.Sprintf("Force-archived unreachable host with %d unresolved quarantine entries, %d workers marked lost and %d commands expired. Physical cleanup unverified. Merge target %q. Workers %s",
		len(host.PendingLostCleanup), len(report.WorkersReleased), report.CommandsExpired, host.MergedIntoHostID, strings.Join(report.WorkersReleased, ","))
	return core.AuditEvent{Actor: actor, Action: "force_archive_host", ResourceType: "host", ResourceID: host.ID,
		Result: "ok", SafeDetail: detail[:min(len(detail), 512)], CreatedAt: host.ArchivedAt}
}

// LostCleanupResolver commits the exact match and the admin's evidence together.
type LostCleanupResolver interface {
	ResolveLostCleanup(context.Context, LostCleanupResolution) (core.LostWorkerCleanup, error)
}

type LostCleanupResolution struct {
	HostID, WorkerID, ProviderID, ProviderHandle string
	Actor, Note                                  string
}

func (r LostCleanupResolution) apply(host *core.Host) (core.LostWorkerCleanup, core.AuditEvent, error) {
	if host.State == core.HostArchived {
		return core.LostWorkerCleanup{}, core.AuditEvent{}, ErrHostArchived
	}
	entry, ok := host.ResolvePendingLostCleanup(r.WorkerID, r.ProviderID, r.ProviderHandle)
	if !ok {
		return core.LostWorkerCleanup{}, core.AuditEvent{}, ErrLostCleanupMismatch
	}
	detail := fmt.Sprintf("host %s provider %s handle %q: admin confirmed manual cleanup: %s", r.HostID, entry.ProviderID, entry.ProviderHandle, r.Note)
	return entry, core.AuditEvent{Actor: r.Actor, Action: "resolve_lost_cleanup", ResourceType: "worker", ResourceID: entry.WorkerID,
		Result: "ok", SafeDetail: detail[:min(len(detail), 512)], CreatedAt: time.Now().UTC()}, nil
}

// LostWorkerRelease transfers a physical reservation to the host quarantine.
type LostWorkerRelease struct {
	Before core.Worker
	// QuarantineOnly transfers an already expired create on a reachable
	// host. It must never expire other commands or abandon live workers.
	QuarantineOnly bool
	// Unassigned stops counting a worker that never took a job, once GitHub
	// confirmed that its registration is gone. The worker keeps its physical
	// reservation until the host deletes the container or is lost itself, and
	// no commands expire, as other workers on the host may still have jobs.
	Unassigned bool
	// LostBefore fences the release: the host must still be non-online and
	// unseen since then, and the control plane listening since then.
	LostBefore, Now time.Time
}

// LostWorkerReleaseResult reports what a committed release changed.
type LostWorkerReleaseResult struct {
	Saved           bool
	Worker          core.Worker
	Quarantined     bool
	CommandsExpired int
}

// LostHostWorkerReleaser atomically releases a worker of a lost host: the
// worker transition, its quarantine entry on the host and the expiry of the
// host's undeliverable commands commit together, or not at all, and only while
// the host is still lost. Expired creates can also be transferred alone.
type LostHostWorkerReleaser interface {
	ListDeletedWorkersWithUnconfirmedCreate(context.Context) ([]core.Worker, error)
	ReleaseLostHostWorker(ctx context.Context, r LostWorkerRelease) (LostWorkerReleaseResult, error)
}

// ErrLostCleanupMismatch means the pending entry no longer matches the exact
// host, worker, provider and handle the caller named.
var ErrLostCleanupMismatch = errors.New("pending lost cleanup does not match")

func validateHostArchive(host core.Host, now time.Time) error {
	if host.State != core.HostOffline {
		return fmt.Errorf("%w: host must be offline (current state: %s)", ErrHostNotArchivable, host.State)
	}
	if host.LastSeenAt.IsZero() || now.Sub(host.LastSeenAt) < 5*time.Minute {
		return fmt.Errorf("%w: last heartbeat must be known and at least five minutes old", ErrHostNotArchivable)
	}
	return nil
}

func validateMergeTarget(old, target core.Host, now time.Time) error {
	if old.ID == target.ID {
		return fmt.Errorf("%w: cannot merge host into itself", ErrHostNotArchivable)
	}
	if target.State != core.HostOnline {
		return fmt.Errorf("%w: merge target must be online", ErrHostNotArchivable)
	}
	if target.LastSeenAt.IsZero() || target.LastSeenAt.After(now.Add(time.Minute)) || now.Sub(target.LastSeenAt) > 2*time.Minute {
		return fmt.Errorf("%w: target must have a recent verified heartbeat", ErrHostNotArchivable)
	}
	if !strings.EqualFold(strings.TrimSpace(old.Name), strings.TrimSpace(target.Name)) || old.Provider != target.Provider {
		return fmt.Errorf("%w: merge target must have the same recorded name and provider", ErrHostNotArchivable)
	}
	return nil
}

// A full quarantine leaves the evidence on the worker itself, with no
// deliverable commands. Once an admin makes room, only the transfer of that
// existing reservation is allowed on a reconnected host.
func (r LostWorkerRelease) plan(h *core.Host, listening core.Listening, attemptedOnHost bool) (LostWorkerReleaseResult, bool) {
	w := r.Before
	attempted := attemptedOnHost || w.UnconfirmedCreate
	deferred := w.State != core.WorkerDeleted && !w.HostLostAt.IsZero()
	if h.State == core.HostArchived || h.ID != w.HostID || (w.State == core.WorkerDeleted && !attempted) {
		return LostWorkerReleaseResult{}, false
	}
	if r.Unassigned {
		if !w.AwaitingFirstJob() || r.hostHeard(h, listening) {
			return LostWorkerReleaseResult{}, false
		}
		w.AbandonUnassigned(r.Now)
		return LostWorkerReleaseResult{Worker: w}, true
	}
	if r.QuarantineOnly {
		if w.State != core.WorkerDeleted || !w.UnconfirmedCreate || attemptedOnHost {
			return LostWorkerReleaseResult{}, false
		}
	} else if deferred {
		if h.LostCleanupFull() {
			return LostWorkerReleaseResult{}, false
		}
	} else if r.hostHeard(h, listening) {
		return LostWorkerReleaseResult{}, false
	}
	after, quarantine := abandonWorker(w, attempted, r.Now)
	if quarantine && !h.AddPendingLostCleanup(lostEntry(w, after.HostLostAt)) {
		// Never drop a reservation just because the host record is full.
		after.State = core.WorkerCleanupPending
		after.ProviderHandle = w.ProviderHandle
		quarantine = false
	}
	return LostWorkerReleaseResult{Worker: after, Quarantined: quarantine}, true
}

// hostHeard reports whether the host was heard from since LostBefore, or might
// have been without the control plane listening.
func (r LostWorkerRelease) hostHeard(h *core.Host, listening core.Listening) bool {
	return h.State == core.HostOnline || h.LastSeenAt.IsZero() || h.LastSeenAt.After(r.LostBefore) || listening.SinceAt(r.Now).After(r.LostBefore)
}

func lostEntry(w core.Worker, at time.Time) core.LostWorkerCleanup {
	return core.LostWorkerCleanup{
		WorkerID: w.ID, ProviderID: w.ProviderID, ProviderHandle: strings.TrimSpace(w.ProviderHandle),
		LostAt: at.UTC(), Resources: w.Resources, AggregateResources: w.AggregateResources, Isolation: w.Isolation,
	}
}

// A worker that timed out before the loss threshold can already be deleted
// despite its create still awaiting a result. Preserve any earlier job failure.
func abandonWorker(w core.Worker, attempted bool, now time.Time) (core.Worker, bool) {
	after := w
	after.UnconfirmedCreate = false
	if w.State == core.WorkerDeleted || !w.HostLostAt.IsZero() {
		after.ConfirmProviderRemoval()
		after.CleanupOutcome = core.CleanupOutcomeUnverified
		if after.HostLostAt.IsZero() {
			after.HostLostAt = now.UTC()
		}
		after.UpdatedAt = now.UTC()
	} else {
		after.MarkHostLost(now)
	}
	return after, attempted || !w.HostLostAt.IsZero() || strings.TrimSpace(w.ProviderHandle) != "" || w.ProviderID == "docker"
}

// Forced archive retains existing records and fills remaining history slots.
// The explicit acknowledgment releases capacity even if the host was full.
func archiveWorker(host *core.Host, w core.Worker, now time.Time) core.Worker {
	after, quarantine := abandonWorker(w, w.UnconfirmedCreate, now)
	if quarantine {
		host.AddPendingLostCleanup(lostEntry(w, after.HostLostAt))
	}
	return after
}

func archiveBlockers(host core.Host, workers []core.Worker, force bool) ([]core.Worker, error) {
	if !force && len(host.PendingLostCleanup) > 0 {
		return nil, fmt.Errorf("%w: resolve %d pending lost cleanup entries or explicitly force archive", ErrHostNotArchivable, len(host.PendingLostCleanup))
	}
	var blockers []core.Worker
	for _, w := range workers {
		if w.HostID != host.ID {
			continue
		}
		if !force {
			return nil, fmt.Errorf("%w: worker %s still has an outstanding reservation (%s)", ErrHostNotArchivable, w.ID, w.State)
		}
		blockers = append(blockers, w)
	}
	return blockers, nil
}
