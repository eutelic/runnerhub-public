//go:build !localtest

package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/eutelic/runnerhub/internal/agent"
	"github.com/eutelic/runnerhub/internal/core"
)

func (s *SQLite) EnqueueCommand(ctx context.Context, hostID string, c agent.Command) error {
	_, err := s.EnqueueCommandReport(ctx, hostID, c)
	return err
}

// EnqueueCommandReport returns false for duplicate or stale commands.
func (s *SQLite) EnqueueCommandReport(ctx context.Context, hostID string, c agent.Command) (bool, error) {
	if hostID == "" || c.ID == "" || c.WorkerID == "" || c.Type == "" {
		return false, errors.New("command host, id, worker and type are required")
	}
	if c.Type != agent.CommandDelete {
		return insertCommand(ctx, s.db, hostID, c)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	w, err := get[core.Worker](ctx, tx, "workers", c.WorkerID)
	if errors.Is(err, ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	host, err := get[hostRecord](ctx, tx, "hosts", hostID)
	if errors.Is(err, ErrNotFound) {
		return false, nil
	}
	if err != nil || host.ID != hostID || !deleteAllowed(host.host(), w, c) {
		return false, err
	}
	inserted, err := insertCommand(ctx, tx, hostID, c)
	if err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return inserted, nil
}

func insertCommand(ctx context.Context, db execer, hostID string, c agent.Command) (bool, error) {
	b, err := json.Marshal(c)
	if err != nil {
		return false, err
	}
	res, err := db.ExecContext(ctx, `INSERT OR IGNORE INTO agent_commands(id,host_id,worker_id,command_type,payload,created_at) VALUES(?,?,?,?,?,?)`, c.ID, hostID, c.WorkerID, string(c.Type), b, c.CreatedAt.UTC().Format(commandTimestampLayout))
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}
func (s *SQLite) LeaseCommands(ctx context.Context, hostID string, now, leaseUntil time.Time, limit int) ([]agent.Command, error) {
	return s.LeaseCommandsFiltered(ctx, hostID, now, leaseUntil, CommandLeaseFilter{Limit: limit})
}

type leasedCommandRow struct {
	id  string
	cmd agent.Command
}

func (s *SQLite) LeaseCommandsFiltered(ctx context.Context, hostID string, now, leaseUntil time.Time, filter CommandLeaseFilter) ([]agent.Command, error) {
	limit := filter.Limit
	if limit <= 0 || limit > 100 {
		limit = 20
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if err := expireUndeliveredCreates(ctx, tx, now); err != nil {
		return nil, err
	}
	nowStamp := now.UTC().Format(commandTimestampLayout)
	got, err := queryLeasableCommands(ctx, tx, hostID, nowStamp, limit, filter)
	if err != nil {
		return nil, err
	}
	leaseStamp := leaseUntil.UTC().Format(commandTimestampLayout)
	for _, item := range got {
		if _, err := tx.ExecContext(ctx, `UPDATE agent_commands SET lease_until=?,attempts=attempts+1 WHERE id=? AND acked_at IS NULL`, leaseStamp, item.id); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	out := make([]agent.Command, 0, len(got))
	for _, item := range got {
		out = append(out, item.cmd)
	}
	return out, nil
}

func queryLeasableCommands(ctx context.Context, tx *sql.Tx, hostID, nowStamp string, limit int, filter CommandLeaseFilter) ([]leasedCommandRow, error) {
	var wakes, mutations []leasedCommandRow
	var err error
	if wakeLimit := filter.inspectLimit(limit, 0); wakeLimit > 0 {
		wakes, err = scanLeasableCommands(ctx, tx, `SELECT id,payload,attempts FROM agent_commands
WHERE host_id=? AND acked_at IS NULL AND (lease_until IS NULL OR lease_until<=?)
AND command_type='wake-host'
ORDER BY created_at,id LIMIT ?`, hostID, nowStamp, wakeLimit)
		if err != nil {
			return nil, err
		}
	}
	if mutationLimit := limit - len(wakes); !filter.InspectOnly && mutationLimit > 0 {
		if filter.MaxMutations > 0 {
			mutationLimit = min(mutationLimit, filter.MaxMutations)
		}
		mutations, err = scanLeasableCommands(ctx, tx, `SELECT id,payload,attempts FROM agent_commands AS c
WHERE host_id=? AND acked_at IS NULL AND (lease_until IS NULL OR lease_until<=?)
AND command_type NOT IN ('inspect','wake-host')
AND NOT EXISTS (SELECT 1 FROM workers AS w WHERE c.command_type='create' AND w.id=c.worker_id
    AND json_extract(w.data,'$.state')='deleted')
ORDER BY created_at,id LIMIT ?`, hostID, nowStamp, mutationLimit)
		if err != nil {
			return nil, err
		}
	}
	got := append(wakes, mutations...)
	remaining := filter.inspectLimit(limit, len(mutations)) - len(wakes)
	if remaining <= 0 {
		return got, nil
	}
	// A same-worker inspect cannot start renewing its lease while waiting
	// for a mutation. Exclude pending mutations regardless of lease time so
	// this covers both the batch above and mutations already in flight.
	inspects, err := scanLeasableCommands(ctx, tx, `SELECT id,payload,attempts FROM agent_commands AS c
WHERE host_id=? AND acked_at IS NULL AND (lease_until IS NULL OR lease_until<=?)
AND command_type='inspect'
AND NOT EXISTS (SELECT 1 FROM agent_commands AS m
    WHERE m.host_id=c.host_id AND m.worker_id=c.worker_id
    AND m.acked_at IS NULL AND m.command_type!='inspect')
ORDER BY created_at,id LIMIT ?`, hostID, nowStamp, remaining)
	if err != nil {
		return nil, err
	}
	return append(got, inspects...), nil
}

func scanLeasableCommands(ctx context.Context, tx *sql.Tx, query string, hostID, nowStamp string, limit int) ([]leasedCommandRow, error) {
	rows, err := tx.QueryContext(ctx, query, hostID, nowStamp, limit)
	if err != nil {
		return nil, err
	}
	var got []leasedCommandRow
	for rows.Next() {
		var id string
		var payload []byte
		var attempts int
		if err := rows.Scan(&id, &payload, &attempts); err != nil {
			rows.Close()
			return nil, err
		}
		var c agent.Command
		if err := json.Unmarshal(payload, &c); err != nil {
			rows.Close()
			return nil, err
		}
		c.LeaseAttempt = attempts + 1
		got = append(got, leasedCommandRow{id: id, cmd: c})
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return got, nil
}

func (s *SQLite) CountPendingCommands(ctx context.Context, hostID string) (int, error) {
	return countPendingCommands(ctx, s.db, hostID)
}

func countPendingCommands(ctx context.Context, db workerDB, hostID string) (n int, err error) {
	err = db.QueryRowContext(ctx, "SELECT COUNT(*) FROM agent_commands WHERE host_id=? AND acked_at IS NULL", hostID).Scan(&n)
	return n, err
}

func (s *SQLite) GetCommand(ctx context.Context, id string) (CommandRecord, error) {
	return getCommand(ctx, s.db, id)
}

func getCommand(ctx context.Context, db workerDB, id string) (CommandRecord, error) {
	var hostID, workerID, typ string
	var payload []byte
	var lease, ack sql.NullString
	var attempts int
	var expired bool
	err := db.QueryRowContext(ctx, `SELECT host_id,worker_id,command_type,payload,lease_until,attempts,acked_at,expired FROM agent_commands WHERE id=?`, id).Scan(&hostID, &workerID, &typ, &payload, &lease, &attempts, &ack, &expired)
	if errors.Is(err, sql.ErrNoRows) {
		return CommandRecord{}, ErrNotFound
	}
	if err != nil {
		return CommandRecord{}, err
	}
	c := agent.Command{ID: id, WorkerID: workerID, Type: agent.CommandType(typ)}
	if len(payload) > 0 {
		var stored agent.Command
		if json.Unmarshal(payload, &stored) == nil {
			c = stored
			c.ID = id
			c.WorkerID = workerID
			c.Type = agent.CommandType(typ)
		}
	}
	rec := CommandRecord{HostID: hostID, Command: c, Attempts: attempts, Expired: expired}
	if lease.Valid {
		rec.LeaseUntil, _ = time.Parse(time.RFC3339Nano, lease.String)
	}
	if ack.Valid {
		rec.AckedAt, _ = time.Parse(time.RFC3339Nano, ack.String)
	}
	return rec, nil
}
func (s *SQLite) AckCommand(ctx context.Context, id string, at time.Time) error {
	stamp := at.UTC().Format(commandTimestampLayout)
	res, err := s.db.ExecContext(ctx, `UPDATE agent_commands SET acked_at=?,lease_until=NULL,payload='{}' WHERE id=? AND acked_at IS NULL`, stamp, id)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		var ack sql.NullString
		err := s.db.QueryRowContext(ctx, "SELECT acked_at FROM agent_commands WHERE id=?", id).Scan(&ack)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
	}
	cutoff := at.Add(-24 * time.Hour).UTC().Format(commandTimestampLayout)
	// An expired create stays while its result is still open, also in quarantine.
	// A late result needs the record: otherwise nobody removes the container it
	// reports, or releases the reservation if there is none. That is decided
	// without the clock, which can jump.
	_, _ = s.db.ExecContext(ctx, `DELETE FROM agent_commands WHERE acked_at IS NOT NULL AND acked_at<?
AND NOT (expired=1 AND command_type='create' AND (
    EXISTS(SELECT 1 FROM workers AS w WHERE w.id=agent_commands.worker_id AND (json_extract(w.data,'$.unconfirmedCreate')=1
        OR (json_extract(w.data,'$.cleanupOutcome')='unverified' AND json_extract(w.data,'$.state')='cleanup_pending')))
    OR worker_id IN (SELECT json_extract(q.value,'$.workerId') FROM hosts AS h, json_each(h.data,'$.pendingLostCleanup') AS q
        WHERE json_extract(q.value,'$.workerId') IS NOT NULL)))`, cutoff)
	return nil
}

// ReleaseFailedCreate serializes a late failure with expiry, quarantine,
// manual resolution and archive. Normal ACKs need no reservation change.
func (s *SQLite) ReleaseFailedCreate(ctx context.Context, hostID, workerID, commandID string, at time.Time) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	rec, err := getCommand(ctx, tx, commandID)
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	if err != nil || !rec.expiredAttempt(hostID, workerID) {
		return err
	}
	w, err := get[core.Worker](ctx, tx, "workers", workerID)
	if err != nil {
		return err
	}
	record, err := get[hostRecord](ctx, tx, "hosts", hostID)
	if err != nil {
		return err
	}
	h := record.host()
	before := w
	event, changed := releaseFailedCreate(&h, &w, at)
	if !changed {
		return nil
	}
	if saved, err := updateWorkerIfUnchanged(ctx, tx, before, w); err != nil || !saved {
		if err != nil {
			return err
		}
		return errors.New("worker changed while releasing failed create")
	}
	if len(h.PendingLostCleanup) != len(record.PendingLostCleanup) {
		if err := saveHost(ctx, tx, h, at); err != nil {
			return err
		}
	}
	if err := insertAudit(ctx, tx, event); err != nil {
		return err
	}
	return tx.Commit()
}
