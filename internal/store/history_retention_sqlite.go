//go:build !localtest

package store

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/eutelic/runnerhub/internal/core"
)

// historyTables lists what a history sweep may delete. finished reports whether
// a record is over, old and no longer needed; it returns an error only if the
// database can't be read. ci_validation_certificates is left out on purpose:
// certificates are looked up without an age limit.
var historyTables = []struct {
	table, record, what string
	finished            func(context.Context, *historyBatch, historyRow) (bool, error)
}{
	{"operations", "data", "operations", finishedOperation},
	{"fleet_alerts", "data", "alerts", finishedFleetAlert},
	{"ci_findings", "interval_end_ns", "CI findings", finishedCIFinding},
	{"ci_pull_requests", "data", "CI pull requests", finishedCIPullRequest},
	{"ci_workflow_run_quarantines", "data", "CI run failures", finishedCIQuarantine},
	{"ci_workflow_runs", "data", "CI runs", finishedCIWorkflowRun},
	{"workers", "data", "workers", finishedWorker},
}

// pruneHistory runs one part of a history sweep, in batches that each hold the
// database only briefly. It stops after the batch that reaches maxRows old rows.
// Recent ones are skipped faster and count a tenth, so that they don't use up the
// few parts that fit in a day with a nightly stop.
func (s *SQLite) pruneHistory(ctx context.Context, now time.Time, opts RetentionOptions) (HistoryPruneResult, error) {
	out := HistoryPruneResult{Deleted: map[string]int64{}, Next: opts.HistoryCursor}
	if err := CheckHistoryRetention(opts.HistoryRetention); err != nil {
		return out, err
	}
	maxRows := historyMaxRows
	if opts.HistoryMaxRows > 0 {
		maxRows = opts.HistoryMaxRows
	}
	for _, ensure := range []func(context.Context) error{
		s.ensureCIMetadataSchema, s.ensureCIFindingSchema, s.ensureCIWorkflowRunQuarantineSchema,
	} {
		if err := ensure(ctx); err != nil {
			return out, err
		}
	}
	for checked, read := 0, 0; checked < maxRows && read < 10*maxRows && out.Next.Table < len(historyTables); {
		n, old, err := s.pruneHistoryBatch(ctx, now, now.Add(-opts.HistoryRetention), &out)
		if err != nil {
			return out, err
		}
		checked, read = checked+old, read+n
		if n < historyBatchSize {
			out.Next = HistoryCursor{Table: out.Next.Table + 1}
		}
	}
	if out.Next.Table >= len(historyTables) {
		out.Next = HistoryCursor{}
	}
	return out, nil
}

// pruneHistoryBatch checks and deletes in one transaction, so that a record
// can't change in between. It returns how many rows it read, and how many of
// those were old.
func (s *SQLite) pruneHistoryBatch(ctx context.Context, now, cutoff time.Time, out *HistoryPruneResult) (read, old int, err error) {
	t := historyTables[out.Next.Table]
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, 0, err
	}
	defer tx.Rollback()
	rows, err := oldHistoryRows(ctx, tx, `SELECT rowid,updated_at,`+t.record+` FROM `+t.table+` WHERE rowid>? ORDER BY rowid LIMIT ?`, out.Next.Row, historyBatchSize, cutoff)
	if err != nil {
		return 0, 0, err
	}
	batch := &historyBatch{tx: tx, now: now, cutoff: cutoff}
	var ids []any
	for _, row := range rows.old {
		finished := false
		if row.dated {
			if finished, err = t.finished(ctx, batch, row); err != nil {
				return 0, 0, err
			}
		}
		if finished {
			ids = append(ids, row.id)
		}
	}
	if len(ids) > 0 {
		n, err := deleteBatch(ctx, tx, `DELETE FROM `+t.table+` WHERE rowid IN (?`+strings.Repeat(",?", len(ids)-1)+`)`, ids...)
		if err != nil {
			return 0, 0, err
		}
		if n != int64(len(ids)) {
			return 0, 0, errors.New("history sweep deleted an unexpected number of rows")
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, 0, err
	}
	out.Deleted[t.what] += int64(len(ids))
	out.Kept += int64(len(rows.old) - len(ids))
	if rows.read > 0 {
		out.Next.Row = rows.last
	}
	return rows.read, len(rows.old), nil
}

type historyRow struct {
	id      int64
	updated string
	dated   bool // Whether updated could be read.
	record  []byte
}

type historyRows struct {
	old  []historyRow // Not known to be newer than the cutoff.
	read int
	last int64
}

func oldHistoryRows(ctx context.Context, tx *sql.Tx, query string, after int64, limit int, cutoff time.Time) (historyRows, error) {
	var out historyRows
	rows, err := tx.QueryContext(ctx, query, after, limit)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	for rows.Next() {
		var row historyRow
		if err := rows.Scan(&row.id, &row.updated, &row.record); err != nil {
			return out, err
		}
		out.read++
		out.last = row.id
		at, err := time.Parse(time.RFC3339Nano, row.updated)
		row.dated = err == nil && plausible(at)
		if !row.dated || at.Before(cutoff) {
			out.old = append(out.old, row)
		}
	}
	return out, rows.Err()
}

// plausible is false for a missing time, and for one written while the clock of
// the machine was not set yet.
func plausible(at time.Time) bool { return at.Year() >= 2020 }

// historyBatch holds what the records of one batch are checked against. Each
// value is read when first needed.
type historyBatch struct {
	tx          *sql.Tx
	now, cutoff time.Time

	hosts      map[string]core.HostState
	inUse      map[string]bool            // Workers that a host clean-up or a retry still refers to.
	poolLimits map[string]string          // The oldest kept update time of each pool.
	runners    map[string]map[string]bool // Workers that ListLatestHostRunners returns for each pool.
	alerts     map[string]bool            // Alerts that the audit log or a notification refers to.
}

// past reports whether every required time is known and all times lie before
// the cutoff.
func (b *historyBatch) past(required []time.Time, others ...time.Time) bool {
	return !slices.ContainsFunc(required, func(at time.Time) bool { return !plausible(at) || !at.Before(b.cutoff) }) &&
		!slices.ContainsFunc(others, func(at time.Time) bool { return !at.Before(b.cutoff) })
}

func finishedOperation(_ context.Context, b *historyBatch, row historyRow) (bool, error) {
	op, err := decode[Operation](row.record)
	// "blocked" and "unknown" ask an operator to check something.
	return err == nil && (op.State == "succeeded" || op.State == "failed") && op.EndedAt != nil &&
		b.past([]time.Time{op.StartedAt, op.UpdatedAt, *op.EndedAt}, op.LastProgressAt), nil
}

func finishedCIFinding(_ context.Context, b *historyBatch, row historyRow) (bool, error) {
	end, err := strconv.ParseInt(string(row.record), 10, 64)
	return err == nil && b.past([]time.Time{time.Unix(0, end)}), nil
}

// A deleted pull request is read from GitHub again if a new run needs it.
func finishedCIPullRequest(_ context.Context, b *historyBatch, row historyRow) (bool, error) {
	pr, err := decode[CIPullRequest](row.record)
	return err == nil && pr.State == "closed" && b.past(nil, pr.MergedAt), nil
}

func finishedCIQuarantine(_ context.Context, b *historyBatch, row historyRow) (bool, error) {
	q, err := decode[CIWorkflowRunQuarantine](row.record)
	return err == nil && b.past([]time.Time{q.LastFailureAt, q.RetryAfter}), nil
}

func finishedCIWorkflowRun(_ context.Context, b *historyBatch, row historyRow) (bool, error) {
	run, err := decode[CIWorkflowRun](row.record)
	return err == nil && run.Status == "completed" && b.past([]time.Time{run.CreatedAt}, run.RunStartedAt, run.UpdatedAt), nil
}

func finishedFleetAlert(ctx context.Context, b *historyBatch, row historyRow) (bool, error) {
	a, err := decode[FleetAlert](row.record)
	closed := a.State == FleetAlertGrouped || (a.State == FleetAlertResolved && !a.ResolvedAt.IsZero())
	if err != nil || !closed || !a.AcknowledgedAt.IsZero() || a.MutedUntil.After(b.now) ||
		!b.past([]time.Time{a.FirstSeenAt, a.LastSeenAt}, a.RecoveryStartedAt, a.ResolvedAt, a.SeveritySince) {
		return false, nil
	}
	if b.alerts == nil {
		b.alerts, err = idSet(ctx, b.tx, `SELECT resource_id FROM audit_events WHERE resource_type='fleet_alert'
UNION SELECT alert_id FROM fleet_alert_deliveries UNION SELECT alert_id FROM fleet_alert_announcements`)
	}
	return err == nil && !b.alerts[a.ID], err
}

func finishedWorker(ctx context.Context, b *historyBatch, row historyRow) (bool, error) {
	r, err := decode[workerRecord](row.record)
	if err != nil || !workerSettled(r) || !b.past([]time.Time{r.CreatedAt, r.UpdatedAt},
		r.RegistrationStartedAt, r.RegisteredAt, r.FailedAt, r.ForcedUpdateAt, r.QueuedAt, r.GitHubStartedAt,
		r.AcquiredAt, r.StartedAt, r.CompletedAt, r.ProviderSeenAt, r.ProviderGoneAt) {
		return false, nil
	}
	if err := b.loadHosts(ctx); err != nil {
		return false, err
	}
	// The agent of an unavailable host may still report on the worker, and gets
	// an error if RunnerHub no longer knows it.
	host, known := b.hosts[r.HostID]
	if b.inUse[r.ID] || (known && host != core.HostOnline && host != core.HostArchived) {
		return false, nil
	}
	recent, err := b.recentInPool(ctx, r.PoolID, row.updated)
	if err != nil || recent {
		return false, err
	}
	latest, err := b.latestHostRunner(ctx, r.PoolID, r.ID)
	if err != nil || latest {
		return false, err
	}
	var referenced bool
	err = b.tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM agent_commands WHERE worker_id=?1)
OR EXISTS(SELECT 1 FROM audit_events WHERE resource_type='worker' AND resource_id=?1)`, r.ID).Scan(&referenced)
	return err == nil && !referenced, err
}

// workerSettled reports whether nothing is left to do or to find out about a
// worker.
func workerSettled(r workerRecord) bool {
	switch r.CleanupOutcome {
	case core.CleanupOutcomeRemoved, core.CleanupOutcomeAlreadyGone:
	case "":
		// Nothing was ever created, or the record is older than this field. A
		// handle that is left can mean that the removal was never confirmed.
		if r.ProviderHandle != "" {
			return false
		}
	default:
		return false
	}
	return r.State == core.WorkerDeleted && r.HostLostAt.IsZero() && !r.UnconfirmedCreate &&
		r.CleanupRetry == nil && r.CleanupError == "" && r.GitHubDeregistrationRetry == nil && r.JobDiagnostics == nil
}

func (b *historyBatch) loadHosts(ctx context.Context) error {
	if b.hosts != nil {
		return nil
	}
	inUse, err := idSet(ctx, b.tx, `SELECT COALESCE(json_extract(data,'$.workerId'),'') FROM infra_retries`)
	if err != nil {
		return err
	}
	rows, err := b.tx.QueryContext(ctx, `SELECT data FROM hosts`)
	if err != nil {
		return err
	}
	defer rows.Close()
	hosts := map[string]core.HostState{}
	for rows.Next() {
		var data []byte
		if err := rows.Scan(&data); err != nil {
			return err
		}
		host, err := decode[core.Host](data)
		if err != nil {
			return err
		}
		hosts[host.ID] = host.State
		for _, lost := range host.PendingLostCleanup {
			inUse[lost.WorkerID] = true
		}
	}
	b.hosts, b.inUse = hosts, inUse
	return rows.Err()
}

// recentInPool reports whether a worker is among the newest of its pool.
func (b *historyBatch) recentInPool(ctx context.Context, poolID, updated string) (bool, error) {
	limit, ok := b.poolLimits[poolID]
	if !ok {
		err := b.tx.QueryRowContext(ctx, `SELECT updated_at FROM workers WHERE json_extract(data,'$.poolId')=?
ORDER BY updated_at DESC,id DESC LIMIT 1 OFFSET ?`, poolID, KeptPoolWorkers-1).Scan(&limit)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return false, err
		}
		if b.poolLimits == nil {
			b.poolLimits = map[string]string{}
		}
		b.poolLimits[poolID] = limit
	}
	return updated >= limit, nil
}

// latestHostRunner reports whether a worker is the latest that names the runner
// version of its host. The warning before GitHub ends support for a runner needs
// it, however long the host has been quiet. A pool that is turned off keeps its
// workers too, because it can be turned on again; pools are never deleted.
func (b *historyBatch) latestHostRunner(ctx context.Context, poolID, id string) (bool, error) {
	runners, ok := b.runners[poolID]
	if !ok {
		var err error
		if runners, err = idSet(ctx, b.tx, `SELECT json_extract(data,'$.id') FROM (`+latestHostRunnersQuery+`)`, poolID); err != nil {
			return false, err
		}
		if b.runners == nil {
			b.runners = map[string]map[string]bool{}
		}
		b.runners[poolID] = runners
	}
	return runners[id], nil
}

func idSet(ctx context.Context, tx *sql.Tx, query string, args ...any) (map[string]bool, error) {
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out[id] = true
	}
	return out, rows.Err()
}
