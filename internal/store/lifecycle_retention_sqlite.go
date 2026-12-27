//go:build !localtest

package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"log"
	"time"

	"github.com/eutelic/runnerhub/internal/core"
	"modernc.org/sqlite"
)

// Use the live ledger's parsers inside the bounded SQL aggregate. SQLite's
// date functions accept non-RFC3339 values and lose sub-millisecond precision.
func init() {
	sqlite.MustRegisterDeterministicScalarFunction("runnerhub_observed_utc", 1, func(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
		raw, _ := args[0].(string)
		at, err := time.Parse(time.RFC3339Nano, raw)
		if err != nil {
			return nil, nil
		}
		return at.UTC().Format(commandTimestampLayout), nil
	})
	sqlite.MustRegisterDeterministicScalarFunction("runnerhub_delete_duration", 1, func(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
		detail, _ := args[0].(string)
		return providerDeleteDuration(detail), nil
	})
}

func (s *SQLite) migrateLifecycleRetention(ctx context.Context) error {
	// Legacy ACKs also scrubbed their payload. Never infer expiry from it.
	var hasExpired bool
	if err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM pragma_table_info('agent_commands') WHERE name='expired')`).Scan(&hasExpired); err != nil {
		return err
	}
	if !hasExpired {
		if _, err := s.db.ExecContext(ctx, `ALTER TABLE agent_commands ADD COLUMN expired INTEGER NOT NULL DEFAULT 0`); err != nil {
			return err
		}
	}
	_, err := s.db.ExecContext(ctx, `
CREATE TABLE IF NOT EXISTS provider_delete_summary(
  id INTEGER PRIMARY KEY CHECK(id=1),
  reports INTEGER NOT NULL DEFAULT 0,
  failures INTEGER NOT NULL DEFAULT 0,
  measured INTEGER NOT NULL DEFAULT 0,
  duration_total_nanos INTEGER NOT NULL DEFAULT 0,
  first_observed_at TEXT,
  last_observed_at TEXT
);
CREATE INDEX IF NOT EXISTS idx_agent_commands_acked_at ON agent_commands(acked_at) WHERE acked_at IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_workers_host_non_deleted ON workers(json_extract(data,'$.hostId')) WHERE COALESCE(json_extract(data,'$.state'),'') != 'deleted' AND json_extract(data,'$.hostId') IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_workers_job_diagnostics ON workers(json_extract(data,'$.jobDiagnostics.capturedAt'),id) WHERE json_extract(data,'$.jobDiagnostics.capturedAt') IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_provider_delete_results_observed_at ON provider_delete_results(observed_at);
`)
	return err
}

// A lost ACK makes a result replayable regardless of its age or row rank.
const deleteClaimPrunable = `NOT EXISTS (
  SELECT 1 FROM agent_commands AS c WHERE c.id=r.command_id AND c.acked_at IS NULL
)`

// PruneRetention removes audit_events and provider_delete_results beyond the
// configured age and row caps in bounded per-batch transactions, rolling older
// provider_delete_result rows into provider_delete_summary via SQL aggregates.
// It deletes other finished records only if opts.HistoryRetention is set.
func (s *SQLite) PruneRetention(ctx context.Context, now time.Time, opts RetentionOptions) (RetentionPruneResult, error) {
	opts = opts.withDefaults()
	// Neither sweep may keep the other from running.
	cleared, diagnosticsErr := s.pruneJobDiagnostics(ctx, now, opts)
	if diagnosticsErr != nil {
		diagnosticsErr = fmt.Errorf("prune job diagnostics: %w", diagnosticsErr)
	}
	out, err := s.pruneAuditRetention(ctx, now, opts)
	out.JobDiagnosticsCleared = cleared
	var historyErr error
	if opts.HistoryRetention > 0 {
		out.History, historyErr = s.pruneHistory(ctx, now, opts)
		if historyErr != nil {
			historyErr = fmt.Errorf("prune history: %w", historyErr)
		}
	}
	return out, errors.Join(diagnosticsErr, err, historyErr)
}

func (s *SQLite) pruneAuditRetention(ctx context.Context, now time.Time, opts RetentionOptions) (RetentionPruneResult, error) {
	var out RetentionPruneResult

	if opts.AuditRetention > 0 {
		cutoff := now.Add(-opts.AuditRetention).UTC().Format(time.RFC3339Nano)
		n, err := s.pruneInBatches(ctx, opts.BatchSize, func(ctx context.Context, tx *sql.Tx, limit int) (int64, error) {
			return deleteBatch(ctx, tx, `DELETE FROM audit_events WHERE id IN (
SELECT id FROM audit_events WHERE action!='provider_delete_result' AND created_at < ? ORDER BY id LIMIT ?)`, cutoff, limit)
		})
		out.AuditEventsDeleted += n
		if err != nil {
			return out, err
		}
	}

	if opts.AuditMaxRows > 0 {
		n, err := s.pruneAuditCap(ctx, opts.AuditMaxRows, opts.BatchSize)
		out.AuditEventsDeleted += n
		if err != nil {
			return out, err
		}
	}

	if opts.DeleteResultRetention > 0 {
		cutoff := now.Add(-opts.DeleteResultRetention).UTC().Format(time.RFC3339Nano)
		n, err := s.pruneInBatches(ctx, opts.BatchSize, func(ctx context.Context, tx *sql.Tx, limit int) (int64, error) {
			return pruneProviderDeleteAuditBatch(ctx, tx, cutoff, limit)
		})
		out.AuditEventsDeleted += n
		if err != nil {
			return out, err
		}

		n, err = s.pruneInBatches(ctx, opts.BatchSize, func(ctx context.Context, tx *sql.Tx, limit int) (int64, error) {
			return deleteBatch(ctx, tx, `DELETE FROM provider_delete_results WHERE rowid IN (
SELECT rowid FROM provider_delete_results AS r
WHERE observed_at < ? AND `+deleteClaimPrunable+` ORDER BY observed_at, command_id LIMIT ?)`, cutoff, limit)
		})
		out.ProviderDeleteResultsDeleted += n
		if err != nil {
			return out, err
		}
	}

	if opts.DeleteResultMaxRows > 0 {
		// Keep those written last. Their times can be wrong.
		n, err := s.pruneInBatches(ctx, opts.BatchSize, func(ctx context.Context, tx *sql.Tx, limit int) (int64, error) {
			return deleteBatch(ctx, tx, `DELETE FROM provider_delete_results WHERE rowid IN (
SELECT rid FROM (
  SELECT rowid AS rid, command_id FROM provider_delete_results
  ORDER BY rowid DESC LIMIT -1 OFFSET ?
) AS r WHERE `+deleteClaimPrunable+` LIMIT ?)`, opts.DeleteResultMaxRows, limit)
		})
		out.ProviderDeleteResultsDeleted += n
		if err != nil {
			return out, err
		}
	}

	return out, nil
}

// pruneJobDiagnostics clears captures past the age or row limit. It leaves
// updated_at alone so that history order and date filters do not change.
func (s *SQLite) pruneJobDiagnostics(ctx context.Context, now time.Time, opts RetentionOptions) (int64, error) {
	const captured = `json_extract(data,'$.jobDiagnostics.capturedAt')`
	var cleared int64
	clearAll := func(query string, args ...any) error {
		workers, err := s.queryWorkers(ctx, query, args...)
		if err != nil {
			return err
		}
		for _, before := range workers {
			after := before
			after.JobDiagnostics = nil
			// A worker that changed meanwhile is picked up by the next sweep.
			saved, err := s.UpdateWorkerIfUnchanged(ctx, before, after)
			if err != nil {
				return err
			}
			if saved {
				cleared++
			}
		}
		return nil
	}
	if opts.JobDiagnosticsRetention > 0 {
		cutoff := now.Add(-opts.JobDiagnosticsRetention).UTC().Format(time.RFC3339)
		if err := clearAll(`SELECT data FROM workers WHERE `+captured+` IS NOT NULL AND `+captured+` < ? ORDER BY `+captured+`,id LIMIT ?`, cutoff, opts.BatchSize); err != nil {
			return cleared, err
		}
	}
	if opts.JobDiagnosticsMaxRows > 0 {
		// The order in which captures were written is not stored. A time in the
		// future comes from a clock that was ahead, so those go first. Otherwise
		// they would push out every new capture.
		future := now.Add(core.ListeningGap).UTC().Format(time.RFC3339)
		if err := clearAll(`SELECT data FROM workers WHERE rowid IN (SELECT rowid FROM workers WHERE `+captured+` IS NOT NULL
ORDER BY `+captured+`>?,`+captured+` DESC,id DESC LIMIT ? OFFSET ?)`, future, opts.BatchSize, opts.JobDiagnosticsMaxRows); err != nil {
			return cleared, err
		}
	}
	return cleared, nil
}

func (s *SQLite) pruneAuditCap(ctx context.Context, maxRows, batchSize int) (int64, error) {
	var keepFromID int64
	err := s.db.QueryRowContext(ctx, `SELECT id FROM audit_events WHERE action!='provider_delete_result' ORDER BY id DESC LIMIT 1 OFFSET ?`, maxRows-1).Scan(&keepFromID)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	if keepFromID <= 0 {
		return 0, nil
	}
	return s.pruneInBatches(ctx, batchSize, func(ctx context.Context, tx *sql.Tx, limit int) (int64, error) {
		return deleteBatch(ctx, tx, `DELETE FROM audit_events WHERE id IN (
SELECT id FROM audit_events WHERE action!='provider_delete_result' AND id < ? ORDER BY id LIMIT ?)`, keepFromID, limit)
	})
}

func (s *SQLite) pruneInBatches(ctx context.Context, batchSize int, fn func(context.Context, *sql.Tx, int) (int64, error)) (int64, error) {
	var total int64
	for {
		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			return total, err
		}
		n, err := fn(ctx, tx, batchSize)
		if err != nil {
			_ = tx.Rollback()
			return total, err
		}
		if err := tx.Commit(); err != nil {
			return total, err
		}
		total += n
		if n < int64(batchSize) {
			return total, nil
		}
	}
}

func deleteBatch(ctx context.Context, tx *sql.Tx, query string, args ...any) (int64, error) {
	res, err := tx.ExecContext(ctx, query, args...)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

func pruneProviderDeleteAuditBatch(ctx context.Context, tx *sql.Tx, cutoff string, limit int) (int64, error) {
	var (
		reports        int64
		failures       int64
		measured       int64
		durationNanos  int64
		firstRaw       sql.NullString
		lastRaw        sql.NullString
		malformedCount int64
		maxID          sql.NullInt64
	)
	err := tx.QueryRowContext(ctx, `WITH batch AS (
  SELECT id, result, safe_detail, created_at
  FROM audit_events
  WHERE action='provider_delete_result' AND created_at < ?
  ORDER BY id
  LIMIT ?
),
parsed AS MATERIALIZED (
  SELECT id, result, runnerhub_observed_utc(created_at) AS valid_created_at,
         runnerhub_delete_duration(safe_detail) AS dur
  FROM batch
)
SELECT
  COUNT(valid_created_at),
  COUNT(valid_created_at) FILTER (WHERE result='agent_reported_failure'),
  COUNT(valid_created_at) FILTER (WHERE dur > 0),
  COALESCE(SUM(dur) FILTER (WHERE valid_created_at IS NOT NULL), 0),
  MIN(valid_created_at),
  MAX(valid_created_at),
  COUNT(*) - COUNT(valid_created_at),
  MAX(id)
FROM parsed`, cutoff, limit).Scan(&reports, &failures, &measured, &durationNanos, &firstRaw, &lastRaw, &malformedCount, &maxID)
	if err != nil {
		return 0, err
	}
	if !maxID.Valid {
		return 0, nil
	}
	if malformedCount > 0 {
		log.Printf("store: skipped %d malformed created_at timestamps during provider_delete_result retention rollup", malformedCount)
	}

	delta := ProviderDeleteSummary{
		Reports:            reports,
		Failures:           failures,
		Measured:           measured,
		DurationTotalNanos: durationNanos,
	}
	if firstRaw.Valid {
		if t, err := time.Parse(time.RFC3339Nano, firstRaw.String); err == nil {
			delta.FirstObservedAt = &t
		}
	}
	if lastRaw.Valid {
		if t, err := time.Parse(time.RFC3339Nano, lastRaw.String); err == nil {
			delta.LastObservedAt = &t
		}
	}

	if err := upsertProviderDeleteSummaryRollup(ctx, tx, delta); err != nil {
		return 0, err
	}
	return deleteBatch(ctx, tx, `DELETE FROM audit_events WHERE action='provider_delete_result' AND created_at < ? AND id <= ?`, cutoff, maxID.Int64)
}

func upsertProviderDeleteSummaryRollup(ctx context.Context, tx *sql.Tx, delta ProviderDeleteSummary) error {
	existing, err := readProviderDeleteSummaryRollup(ctx, tx)
	if err != nil {
		return err
	}
	merged := mergeProviderDeleteSummaries(existing, delta)
	var firstStr, lastStr sql.NullString
	if merged.FirstObservedAt != nil {
		firstStr = sql.NullString{String: merged.FirstObservedAt.UTC().Format(time.RFC3339Nano), Valid: true}
	}
	if merged.LastObservedAt != nil {
		lastStr = sql.NullString{String: merged.LastObservedAt.UTC().Format(time.RFC3339Nano), Valid: true}
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO provider_delete_summary(id,reports,failures,measured,duration_total_nanos,first_observed_at,last_observed_at)
VALUES(1,?,?,?,?,?,?)
ON CONFLICT(id) DO UPDATE SET
  reports=excluded.reports,
  failures=excluded.failures,
  measured=excluded.measured,
  duration_total_nanos=excluded.duration_total_nanos,
  first_observed_at=excluded.first_observed_at,
  last_observed_at=excluded.last_observed_at`,
		merged.Reports, merged.Failures, merged.Measured, merged.DurationTotalNanos, firstStr, lastStr)
	return err
}

func readProviderDeleteSummaryRollup(ctx context.Context, q *sql.Tx) (ProviderDeleteSummary, error) {
	var summary ProviderDeleteSummary
	var firstStr, lastStr sql.NullString
	err := q.QueryRowContext(ctx, `SELECT reports,failures,measured,duration_total_nanos,first_observed_at,last_observed_at FROM provider_delete_summary WHERE id=1`).
		Scan(&summary.Reports, &summary.Failures, &summary.Measured, &summary.DurationTotalNanos, &firstStr, &lastStr)
	if errors.Is(err, sql.ErrNoRows) {
		return summary, nil
	}
	if err != nil {
		return summary, err
	}
	if firstStr.Valid {
		t, err := time.Parse(time.RFC3339Nano, firstStr.String)
		if err != nil {
			log.Printf("store: ignoring malformed first_observed_at in provider_delete_summary: %v", err)
		} else {
			summary.FirstObservedAt = &t
		}
	}
	if lastStr.Valid {
		t, err := time.Parse(time.RFC3339Nano, lastStr.String)
		if err != nil {
			log.Printf("store: ignoring malformed last_observed_at in provider_delete_summary: %v", err)
		} else {
			summary.LastObservedAt = &t
		}
	}
	return summary, nil
}

func accumulateProviderDeleteRow(summary *ProviderDeleteSummary, result, detail string, observedAt time.Time) {
	summary.Reports++
	if result == "agent_reported_failure" {
		summary.Failures++
	}
	if summary.FirstObservedAt == nil || observedAt.Before(*summary.FirstObservedAt) {
		t := observedAt
		summary.FirstObservedAt = &t
	}
	if summary.LastObservedAt == nil || observedAt.After(*summary.LastObservedAt) {
		t := observedAt
		summary.LastObservedAt = &t
	}
	if durationNanos := providerDeleteDuration(detail); durationNanos > 0 {
		summary.Measured++
		summary.DurationTotalNanos = addSaturatedInt64(summary.DurationTotalNanos, durationNanos)
	}
}

func mergeProviderDeleteSummaries(a, b ProviderDeleteSummary) ProviderDeleteSummary {
	out := ProviderDeleteSummary{
		Reports:            a.Reports + b.Reports,
		Failures:           a.Failures + b.Failures,
		Measured:           a.Measured + b.Measured,
		DurationTotalNanos: addSaturatedInt64(a.DurationTotalNanos, b.DurationTotalNanos),
		FirstObservedAt:    a.FirstObservedAt,
		LastObservedAt:     a.LastObservedAt,
	}
	if b.FirstObservedAt != nil && (out.FirstObservedAt == nil || b.FirstObservedAt.Before(*out.FirstObservedAt)) {
		t := *b.FirstObservedAt
		out.FirstObservedAt = &t
	}
	if b.LastObservedAt != nil && (out.LastObservedAt == nil || b.LastObservedAt.After(*out.LastObservedAt)) {
		t := *b.LastObservedAt
		out.LastObservedAt = &t
	}
	return out
}

func addSaturatedInt64(a, b int64) int64 {
	const maxInt64 = int64(^uint64(0) >> 1)
	if b > maxInt64-a {
		return maxInt64
	}
	return a + b
}
