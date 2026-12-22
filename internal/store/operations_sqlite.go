//go:build !localtest

package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"
)

// processBoundOperationFilter excludes operations whose progress is durable
// server state (see DurableOperationKinds) from restart and expiry sweeps.
const processBoundOperationFilter = " AND kind NOT IN ('" + OperationKindMaintenanceDrain + "')"

func (s *SQLite) migrateOperations(ctx context.Context) error {
	_, err := s.db.ExecContext(ctx, `
CREATE TABLE IF NOT EXISTS operations(
	id TEXT PRIMARY KEY,
	kind TEXT NOT NULL,
	target TEXT NOT NULL,
	state TEXT NOT NULL,
	data BLOB NOT NULL,
	updated_at TEXT NOT NULL
);
CREATE UNIQUE INDEX IF NOT EXISTS operations_one_active_target
	ON operations(kind,target) WHERE state IN ('queued','working','waiting');
CREATE INDEX IF NOT EXISTS operations_recent ON operations(updated_at DESC);
`)
	if err != nil {
		return err
	}
	if err := s.normalizeOperationTimes(ctx); err != nil {
		return err
	}
	return s.markInterruptedOnStartup(ctx)
}

// operationTimeLayout is fixed-width UTC with nanoseconds, so updated_at
// text sorts and compares chronologically (the listing index and the expiry
// cutoff both rely on text order). Variable-width RFC3339Nano does not:
// "10:00:00.12Z" sorts above the later "10:00:00.123Z".
const operationTimeLayout = "2006-01-02T15:04:05.000000000Z"

func operationTime(t time.Time) string { return t.UTC().Format(operationTimeLayout) }

// normalizeOperationTimes rewrites updated_at values stored by earlier
// releases in variable-width RFC3339Nano. Unparseable values are left as is.
func (s *SQLite) normalizeOperationTimes(ctx context.Context) error {
	fixed, err := s.legacyOperationTimes(ctx)
	if err != nil {
		return err
	}
	return s.rewriteOperationTimes(ctx, fixed)
}

// legacyOperationTimes returns id -> {stored, canonical} for rows whose
// updated_at is not already in operationTimeLayout.
func (s *SQLite) legacyOperationTimes(ctx context.Context) (map[string][2]string, error) {
	// Canonical values are 30 characters with '.' at 20 and a trailing 'Z';
	// anything else (variable width, or an offset such as -05:00) is legacy.
	rows, err := s.db.QueryContext(ctx, `SELECT id,updated_at FROM operations
WHERE length(updated_at) != ? OR substr(updated_at,20,1) != '.' OR substr(updated_at,30,1) != 'Z'`, len(operationTimeLayout))
	if err != nil {
		return nil, err
	}
	fixed := map[string][2]string{} // id -> {stored, canonical}
	for rows.Next() {
		var id, at string
		if err := rows.Scan(&id, &at); err != nil {
			rows.Close()
			return nil, err
		}
		if parsed, err := time.Parse(time.RFC3339Nano, at); err == nil && operationTime(parsed) != at {
			fixed[id] = [2]string{at, operationTime(parsed)}
		}
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	return fixed, rows.Err()
}

// rewriteOperationTimes stores canonical values in one transaction.
func (s *SQLite) rewriteOperationTimes(ctx context.Context, fixed map[string][2]string) error {
	if len(fixed) == 0 {
		return nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for id, at := range fixed {
		// Only rewrite the value that was read: a concurrent writer may have
		// stored a newer timestamp (and data) since.
		if _, err := tx.ExecContext(ctx, `UPDATE operations SET updated_at=? WHERE id=? AND updated_at=?`, at[1], id, at[0]); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// A process restart loses the in-memory SSH subprocess and its credentials.
// Recovered operations cannot truthfully remain "working"; their remote
// outcome must be checked before another enrollment is attempted.
func (s *SQLite) markInterruptedOnStartup(ctx context.Context) error {
	rows, err := s.db.QueryContext(ctx, `SELECT data FROM operations WHERE state IN ('queued','working','waiting')`+processBoundOperationFilter)
	if err != nil {
		return err
	}
	var active []Operation
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			rows.Close()
			return err
		}
		var op Operation
		if err := json.Unmarshal(raw, &op); err != nil {
			rows.Close()
			return err
		}
		active = append(active, op)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	for _, op := range active {
		now := time.Now().UTC()
		op.State = "unknown"
		op.Step = "server-restarted"
		op.Detail = interruptedOperationDetail(op.Kind)
		op.UpdatedAt = now
		op.EndedAt = &now
		op.Events = append(op.Events, OperationEvent{State: "unknown", Step: op.Step, At: now})
		raw, err := json.Marshal(op)
		if err != nil {
			return err
		}
		_, err = s.db.ExecContext(ctx, `UPDATE operations SET state='unknown',data=?,updated_at=? WHERE id=? AND state IN ('queued','working','waiting')`,
			raw, operationTime(now), op.ID)
		if err != nil {
			return err
		}
	}
	return nil
}

func (s *SQLite) expireInterruptedOperations(ctx context.Context) error {
	// The bootstrap worker has an eight-minute hard timeout. Only after twelve
	// minutes without a state transition can a preexisting operation be marked
	// unknown, allowing an operator to investigate before another attempt.
	cutoff := operationTime(time.Now().Add(-12 * time.Minute))
	rows, err := s.db.QueryContext(ctx,
		`SELECT data FROM operations WHERE state IN ('queued','working','waiting') AND updated_at < ?`+processBoundOperationFilter, cutoff)
	if err != nil {
		return err
	}
	var stale []Operation
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			rows.Close()
			return err
		}
		var op Operation
		if err := json.Unmarshal(raw, &op); err != nil {
			rows.Close()
			return err
		}
		stale = append(stale, op)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	for _, op := range stale {
		op.State = "unknown"
		op.Detail = "No progress was recorded before the server-side operation expired. Verify the host before retrying."
		op.Step = "outcome-unknown"
		now := time.Now().UTC()
		op.UpdatedAt = now
		op.EndedAt = &now
		op.Events = append(op.Events, OperationEvent{State: op.State, Step: op.Step, At: now})
		raw, err := json.Marshal(op)
		if err != nil {
			return err
		}
		// Conditional update avoids overwriting a concurrent active stage.
		_, err = s.db.ExecContext(ctx, `
UPDATE operations SET state='unknown',data=?,updated_at=?
WHERE id=? AND state IN ('queued','working','waiting') AND updated_at < ?`,
			raw, operationTime(now), op.ID, cutoff)
		if err != nil {
			return err
		}
	}
	return nil
}

func (s *SQLite) StartOperation(ctx context.Context, op Operation) (Operation, bool, error) {
	if err := s.expireInterruptedOperations(ctx); err != nil {
		return Operation{}, false, err
	}
	raw, err := json.Marshal(op)
	if err != nil {
		return Operation{}, false, err
	}
	_, err = s.db.ExecContext(ctx, `
INSERT INTO operations(id,kind,target,state,data,updated_at) VALUES(?,?,?,?,?,?)`,
		op.ID, op.Kind, op.Target, op.State, raw, operationTime(op.UpdatedAt))
	if err == nil {
		return op, false, nil
	}
	// A unique active-target collision means an enrollment already started.
	var current []byte
	lookupErr := s.db.QueryRowContext(ctx, `
SELECT data FROM operations WHERE kind=? AND target=? AND state IN ('queued','working','waiting')`,
		op.Kind, op.Target).Scan(&current)
	if lookupErr == nil {
		var existing Operation
		if decodeErr := json.Unmarshal(current, &existing); decodeErr != nil {
			return Operation{}, false, decodeErr
		}
		return existing, true, nil
	}
	return Operation{}, false, err
}

func (s *SQLite) GetOperation(ctx context.Context, id string) (Operation, error) {
	if err := s.expireInterruptedOperations(ctx); err != nil {
		return Operation{}, err
	}
	var raw []byte
	err := s.db.QueryRowContext(ctx, `SELECT data FROM operations WHERE id=?`, id).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return Operation{}, ErrNotFound
	}
	if err != nil {
		return Operation{}, err
	}
	var op Operation
	err = json.Unmarshal(raw, &op)
	return op, err
}

func (s *SQLite) ListOperations(ctx context.Context, limit int) ([]Operation, error) {
	if err := s.expireInterruptedOperations(ctx); err != nil {
		return nil, err
	}
	if limit < 1 || limit > 100 {
		limit = 25
	}
	rows, err := s.db.QueryContext(ctx, `
SELECT data FROM operations ORDER BY updated_at DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	ops := []Operation{}
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		var op Operation
		if err := json.Unmarshal(raw, &op); err != nil {
			return nil, err
		}
		ops = append(ops, op)
	}
	return ops, rows.Err()
}

func (s *SQLite) UpdateOperation(ctx context.Context, op Operation) error {
	raw, err := json.Marshal(op)
	if err != nil {
		return err
	}
	result, err := s.db.ExecContext(ctx, `
UPDATE operations SET state=?,data=?,updated_at=? WHERE id=?`,
		op.State, raw, operationTime(op.UpdatedAt), op.ID)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}
