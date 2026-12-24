//go:build !localtest

package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/eutelic/runnerhub/internal/core"
)

const hostArchiveNonDeletedWorkersQuery = "SELECT data FROM workers WHERE json_extract(data,'$.hostId')=? AND COALESCE(json_extract(data,'$.state'),'')!='deleted' AND json_extract(data,'$.hostId') IS NOT NULL"

// ArchiveHost checks every blocker and persists the archived state within one transaction.
// It does not delete historical hosts or jobs.
func (s *SQLite) ArchiveHost(ctx context.Context, id, targetID string, now time.Time) (core.Host, error) {
	host, _, err := s.archiveHost(ctx, id, targetID, now, false, "")
	return host, err
}

// ForceArchiveHost archives an offline host even when workers or commands
// remain, abandoning them instead of rejecting the archive.
func (s *SQLite) ForceArchiveHost(ctx context.Context, id, targetID, actor string, now time.Time) (core.Host, ForceArchiveReport, error) {
	return s.archiveHost(ctx, id, targetID, now, true, actor)
}

// ReleaseLostHostWorker commits the worker change and its quarantine entry
// together. Only a host still past the loss threshold can have its other
// commands expired. A concurrent worker change aborts either kind of release.
func (s *SQLite) ReleaseLostHostWorker(ctx context.Context, r LostWorkerRelease) (LostWorkerReleaseResult, error) {
	var res LostWorkerReleaseResult
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return res, err
	}
	defer tx.Rollback()
	rec, err := get[hostRecord](ctx, tx, "hosts", r.Before.HostID)
	if errors.Is(err, ErrNotFound) {
		return res, nil
	}
	if err != nil {
		return res, err
	}
	host := rec.host()
	var attempted bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM agent_commands WHERE host_id=? AND worker_id=? AND command_type='create' AND attempts>0 AND acked_at IS NULL)`, host.ID, r.Before.ID).Scan(&attempted); err != nil {
		return res, err
	}
	listening, err := readListening(ctx, tx)
	if err != nil {
		return res, err
	}
	plan, ok := r.plan(&host, listening, attempted)
	if !ok {
		return res, nil
	}
	saved, err := updateWorkerIfUnchanged(ctx, tx, r.Before, plan.Worker)
	if err != nil || !saved {
		return res, err
	}
	if plan.Quarantined {
		if err := saveHost(ctx, tx, host, r.Now); err != nil {
			return res, err
		}
	}
	if !r.QuarantineOnly && !r.Unassigned && r.Before.HostLostAt.IsZero() {
		plan.CommandsExpired, err = expireHostCommands(ctx, tx, host.ID, r.Before.ID, r.Now)
		if err != nil {
			return res, err
		}
	}
	if err := tx.Commit(); err != nil {
		return res, err
	}
	plan.Saved = true
	return plan, nil
}

// Use the partial indexes for pending leases and persisted reservations.
// A worker can be seen in either set as the command grace period elapses.
const unconfirmedDeletedQuery = `SELECT data FROM workers WHERE id IN (
 SELECT w.id FROM agent_commands c INDEXED BY idx_agent_commands_active_semantic
 CROSS JOIN workers w ON w.id=c.worker_id
 WHERE c.acked_at IS NULL AND c.command_type='create' AND c.attempts>0
 AND json_extract(w.data,'$.hostId')=c.host_id AND json_extract(w.data,'$.state')='deleted'
 UNION
 SELECT id FROM workers WHERE json_extract(data,'$.unconfirmedCreate')=1 AND json_extract(data,'$.state')='deleted'
)`

func (s *SQLite) ListDeletedWorkersWithUnconfirmedCreate(ctx context.Context) ([]core.Worker, error) {
	return s.queryWorkers(ctx, unconfirmedDeletedQuery)
}

type execer interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

// Other attempted creates must keep their evidence until their own release
// commits. An empty workerID is reserved for the atomic force archive.
func expireHostCommands(ctx context.Context, db execer, hostID, workerID string, now time.Time) (int, error) {
	res, err := db.ExecContext(ctx, `UPDATE agent_commands SET acked_at=?,expired=(command_type='create'),lease_until=NULL,payload='{}' WHERE host_id=? AND acked_at IS NULL
AND (?='' OR worker_id=? OR command_type!='create' OR attempts=0)`,
		now.UTC().Format(commandTimestampLayout), hostID, workerID, workerID)
	if err != nil {
		return 0, err
	}
	n, err := res.RowsAffected()
	return int(n), err
}

func (s *SQLite) archiveHost(ctx context.Context, id, targetID string, now time.Time, force bool, actor string) (core.Host, ForceArchiveReport, error) {
	var report ForceArchiveReport
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return core.Host{}, report, err
	}
	defer tx.Rollback()

	host, done, err := loadArchivableHost(ctx, tx, id, targetID, now)
	if err != nil {
		return host, report, err
	}
	if done {
		report.AlreadyArchived = true
		return host, report, nil
	}
	workers, err := txWorkers(ctx, tx, id)
	if err != nil {
		return core.Host{}, report, err
	}
	blockers, err := archiveBlockers(host, workers, force)
	if err != nil {
		return core.Host{}, report, err
	}
	if force {
		if report, err = abandonHostWork(ctx, tx, &host, blockers, now); err != nil {
			return core.Host{}, report, err
		}
	}

	var pending int
	if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM agent_commands WHERE host_id=? AND acked_at IS NULL", id).Scan(&pending); err != nil {
		return core.Host{}, report, err
	}
	if pending > 0 {
		return core.Host{}, report, fmt.Errorf("%w: %d unacknowledged agent commands remain", ErrHostNotArchivable, pending)
	}

	if err := withdrawWake(ctx, tx, &host, now); err != nil {
		return core.Host{}, report, err
	}
	host.State = core.HostArchived
	host.ArchivedAt = now.UTC()
	host.MergedIntoHostID = targetID
	if err := saveHost(ctx, tx, host, now); err != nil {
		return core.Host{}, report, err
	}
	if force {
		if err := insertAudit(ctx, tx, forceArchiveAudit(host, report, actor)); err != nil {
			return core.Host{}, report, err
		}
	}
	if err := tx.Commit(); err != nil {
		return core.Host{}, report, err
	}
	return host, report, nil
}

// withdrawWake keeps a queued command from waking the archived host or blocking
// the archival of the host that would send the packet.
func withdrawWake(ctx context.Context, tx *sql.Tx, host *core.Host, now time.Time) error {
	if host.WakeAttempt == nil {
		return nil
	}
	_, err := tx.ExecContext(ctx, `UPDATE agent_commands SET acked_at=?,lease_until=NULL,payload='{}' WHERE id=? AND acked_at IS NULL`,
		now.UTC().Format(commandTimestampLayout), host.WakeAttempt.CommandID)
	host.WakeAttempt = nil
	return err
}

// loadArchivableHost validates the host and merge target. done reports an
// idempotent retry of an already archived host.
func loadArchivableHost(ctx context.Context, tx *sql.Tx, id, targetID string, now time.Time) (host core.Host, done bool, err error) {
	var payload []byte
	if err := tx.QueryRowContext(ctx, "SELECT data FROM hosts WHERE id=?", id).Scan(&payload); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return core.Host{}, false, ErrNotFound
		}
		return core.Host{}, false, err
	}
	if err := decodeHostInto(payload, &host); err != nil {
		return core.Host{}, false, err
	}
	if host.State == core.HostArchived {
		if targetID != host.MergedIntoHostID {
			return core.Host{}, false, fmt.Errorf("%w: archived identity cannot be re-merged into another host", ErrHostNotArchivable)
		}
		return host, true, nil
	}
	if err := validateHostArchive(host, now); err != nil {
		return core.Host{}, false, err
	}
	if targetID == "" {
		return host, false, nil
	}
	var raw []byte
	if err := tx.QueryRowContext(ctx, "SELECT data FROM hosts WHERE id=?", targetID).Scan(&raw); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return core.Host{}, false, fmt.Errorf("%w: merge target not found", ErrHostNotArchivable)
		}
		return core.Host{}, false, err
	}
	var target core.Host
	if err := decodeHostInto(raw, &target); err != nil {
		return core.Host{}, false, err
	}
	return host, false, validateMergeTarget(host, target, now)
}

// abandonHostWork marks the workers lost and expires the host's commands.
func abandonHostWork(ctx context.Context, tx *sql.Tx, host *core.Host, workers []core.Worker, now time.Time) (ForceArchiveReport, error) {
	var report ForceArchiveReport
	for _, worker := range workers {
		worker = archiveWorker(host, worker, now)
		data, err := marshal(worker)
		if err != nil {
			return report, err
		}
		if err := requireOneRow(tx.ExecContext(ctx, "UPDATE workers SET data=?,updated_at=? WHERE id=?", data, now.UTC().Format(time.RFC3339Nano), worker.ID)); err != nil {
			return report, err
		}
		report.WorkersReleased = append(report.WorkersReleased, worker.ID)
	}
	expired, err := expireHostCommands(ctx, tx, host.ID, "", now)
	report.CommandsExpired = expired
	return report, err
}

func saveHost(ctx context.Context, tx *sql.Tx, host core.Host, now time.Time) error {
	payload, err := encodeHost(host)
	if err != nil {
		return err
	}
	return requireOneRow(tx.ExecContext(ctx, "UPDATE hosts SET data=?,updated_at=? WHERE id=?", payload, now.UTC().Format(time.RFC3339Nano), host.ID))
}

func (s *SQLite) ResolveLostCleanup(ctx context.Context, r LostCleanupResolution) (core.LostWorkerCleanup, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return core.LostWorkerCleanup{}, err
	}
	defer tx.Rollback()
	rec, err := get[hostRecord](ctx, tx, "hosts", r.HostID)
	if err != nil {
		return core.LostWorkerCleanup{}, err
	}
	host := rec.host()
	entry, event, err := r.apply(&host)
	if err != nil {
		return core.LostWorkerCleanup{}, err
	}
	if err := saveHost(ctx, tx, host, event.CreatedAt); err != nil {
		return core.LostWorkerCleanup{}, err
	}
	if err := insertAudit(ctx, tx, event); err != nil {
		return core.LostWorkerCleanup{}, err
	}
	return entry, tx.Commit()
}
