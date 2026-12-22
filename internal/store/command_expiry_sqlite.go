//go:build !localtest

package store

import (
	"context"
	"database/sql"
	"time"
)

const commandTimestampLayout = "2006-01-02T15:04:05.000000000Z"

// Existing queue writers used UTC RFC3339Nano. Pad fractions as text to
// preserve all nine digits without SQLite's floating-point date functions.
func (s *SQLite) migrateCommandTimestamps(ctx context.Context) error {
	_, err := s.db.ExecContext(ctx, `UPDATE agent_commands SET
created_at=substr(created_at,1,19) || '.' ||
    substr(substr(rtrim(created_at,'Z'),21) || '000000000',1,9) || 'Z',
lease_until=substr(lease_until,1,19) || '.' ||
    substr(substr(rtrim(lease_until,'Z'),21) || '000000000',1,9) || 'Z',
acked_at=substr(acked_at,1,19) || '.' ||
    substr(substr(rtrim(acked_at,'Z'),21) || '000000000',1,9) || 'Z'
WHERE length(created_at)<>30 OR length(lease_until)<>30 OR length(acked_at)<>30`)
	return err
}

const expireUndeliveredCreateFilter = `
command_type='create' AND attempts=0 AND acked_at IS NULL AND created_at<=?`

// Expiry removes command payloads, and the ACK retention sweep can later
// remove the row. Keep the reservation on the worker in the same transaction.
const preserveAttemptedCreate = `UPDATE workers
SET data=CAST(json_set(data,'$.unconfirmedCreate',json('true')) AS BLOB)
WHERE json_extract(data,'$.state')='deleted'
 AND json_extract(data,'$.hostLostAt') IS NULL
 AND COALESCE(json_extract(data,'$.cleanupOutcome'),'') NOT IN ('removed','already-gone')
 AND (id,json_extract(data,'$.hostId')) IN (
   SELECT worker_id,host_id FROM agent_commands WHERE command_type='create' AND attempts>0 AND `

// Backfill only explicit expirations retained from before this index existed.
// A scrubbed payload by itself cannot distinguish an ACK from an expiry.
func (s *SQLite) migrateUnconfirmedCreates(ctx context.Context) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var exists bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type='index' AND name='idx_workers_unconfirmed_create')`).Scan(&exists); err != nil || exists {
		return err
	}
	if _, err := tx.ExecContext(ctx, preserveAttemptedCreate+`expired=1 AND host_id NOT IN
	 (SELECT id FROM hosts WHERE json_extract(data,'$.state')='archived'))`); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `CREATE INDEX idx_workers_unconfirmed_create ON workers(id)
	 WHERE json_extract(data,'$.unconfirmedCreate')=1 AND json_extract(data,'$.state')='deleted'`); err != nil {
		return err
	}
	return tx.Commit()
}

// ExpireUndeliveredCreates also runs on the reconciliation tick, so a host
// does not need to return before its expired payloads are scrubbed.
func (s *SQLite) ExpireUndeliveredCreates(ctx context.Context, now time.Time) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := expireUndeliveredCreates(ctx, tx, now); err != nil {
		return err
	}
	return tx.Commit()
}

func expireUndeliveredCreates(ctx context.Context, tx *sql.Tx, now time.Time) error {
	stamp := now.UTC().Format(commandTimestampLayout)
	cutoff := now.Add(-undeliveredCreateTTL).UTC().Format(commandTimestampLayout)
	_, err := tx.ExecContext(ctx, `UPDATE workers AS w
SET data=CAST(json_set(data,'$.state','failed','$.failedAt',?,'$.updatedAt',?,
    '$.failureReason',?) AS BLOB), updated_at=?
WHERE json_extract(data,'$.state')='provisioning'
AND COALESCE(json_extract(data,'$.providerHandle'),'')=''
AND (w.id,json_extract(w.data,'$.hostId')) IN (SELECT worker_id,host_id FROM agent_commands
    WHERE `+expireUndeliveredCreateFilter+`)`,
		stamp, stamp, UndeliveredCreateReason, now.UTC().Format(time.RFC3339Nano), cutoff)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE agent_commands SET acked_at=?,expired=1,lease_until=NULL,payload='{}'
WHERE `+expireUndeliveredCreateFilter, stamp, cutoff)
	if err != nil {
		return err
	}
	lapsedCutoff := now.Add(-deletedCreateGrace).UTC().Format(commandTimestampLayout)
	if _, err := tx.ExecContext(ctx, preserveAttemptedCreate+`acked_at IS NULL AND (lease_until IS NULL OR lease_until<=?))`, lapsedCutoff); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE agent_commands SET acked_at=?,expired=1,lease_until=NULL,payload='{}'
WHERE command_type='create' AND acked_at IS NULL
AND (lease_until IS NULL OR lease_until<=?)
AND EXISTS (SELECT 1 FROM workers AS w WHERE w.id=agent_commands.worker_id
    AND json_extract(w.data,'$.state')='deleted')`, stamp, lapsedCutoff)
	return err
}

// Renewal fences a previous delivery after a new agent has leased the same
// command. A deleted worker must never reach provider Create on a replay.
func (s *SQLite) RenewCommandLease(ctx context.Context, hostID, commandID string, attempt int, now, until time.Time) (bool, error) {
	result, err := s.db.ExecContext(ctx, `UPDATE agent_commands AS c SET lease_until=?
WHERE id=? AND host_id=? AND attempts=? AND acked_at IS NULL AND lease_until>?
AND NOT EXISTS (SELECT 1 FROM workers AS w WHERE c.command_type='create' AND w.id=c.worker_id
    AND json_extract(w.data,'$.state')='deleted')`,
		until.UTC().Format(commandTimestampLayout), commandID, hostID, attempt, now.UTC().Format(commandTimestampLayout))
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	return n == 1, err
}
