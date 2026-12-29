//go:build !localtest

package store

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/eutelic/runnerhub/internal/core"
)

// PlacementSnapshot prevents a release between the two reads from hiding
// both the old worker reservation and its replacement on the host.
func (s *SQLite) PlacementSnapshot(ctx context.Context) ([]core.Host, []core.Worker, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, nil, err
	}
	defer tx.Rollback()
	hosts, err := txHosts(ctx, tx)
	if err != nil {
		return nil, nil, err
	}
	workers, err := txWorkers(ctx, tx, "")
	if err != nil {
		return nil, nil, err
	}
	for i := range hosts {
		hosts[i] = s.withAvailability(hosts[i])
	}
	if err := holdRefusedRunners(ctx, tx, hosts, s.clock()); err != nil {
		return nil, nil, err
	}
	return hosts, workers, tx.Commit()
}

// Read the longer history only for an explicit version refusal. Failed
// starts need less, and only while the latest one can still delay a retry.
func holdRefusedRunners(ctx context.Context, tx *sql.Tx, hosts []core.Host, now time.Time) error {
	cutoff := windowCutoff(now.Add(-core.RunnerRefusalWindow))
	var refused bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM workers
WHERE updated_at >= ? AND json_extract(data,'$.refusedRunnerVersion') IS NOT NULL)`, cutoff).Scan(&refused); err != nil {
		return err
	}
	if !refused {
		latest := windowCutoff(now.Add(-core.RunnerStartRetryDelay))
		var failed bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM workers
WHERE updated_at >= ? AND json_extract(data,'$.failedAt') > ?
 AND (json_extract(data,'$.createFailed') = 1 OR json_extract(data,'$.providerExitCode') NOT IN (130,137,143)))`, latest, latest).Scan(&failed); err != nil || !failed {
			return err
		}
		cutoff = windowCutoff(now.Add(-core.RunnerStartWindow))
	}
	rows, err := tx.QueryContext(ctx, recentWorkersWindowQuery, cutoff)
	if err != nil {
		return err
	}
	workers, err := scanWorkers(rows)
	if err != nil {
		return err
	}
	if refused {
		core.HoldRefusedRunners(hosts, workers, now)
	}
	core.HoldFailedStarts(hosts, workers, now)
	return nil
}

// UpdatePlacementDomainsTx runs plan and its writes in one transaction. The
// store uses a single connection, so the transaction also excludes every other
// store read and write until it commits or rolls back.
func (s *SQLite) UpdatePlacementDomainsTx(ctx context.Context, plan PlacementDomainPlan) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	hosts, err := txHosts(ctx, tx)
	if err != nil {
		return err
	}
	workers, err := txWorkers(ctx, tx, "")
	if err != nil {
		return err
	}
	moves, err := plan(hosts, workers)
	if err != nil {
		return err
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	for id, domain := range moves {
		res, err := tx.ExecContext(ctx, `UPDATE hosts SET data=json_set(data,'$.placementDomainId',?),updated_at=?
 WHERE id=? AND json_extract(data,'$.state')!='archived'`, domain, now, id)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil || n != 1 {
			return fmt.Errorf("%w: host %s", ErrHostArchived, id)
		}
	}
	return tx.Commit()
}

func txHosts(ctx context.Context, tx *sql.Tx) ([]core.Host, error) {
	rows, err := tx.QueryContext(ctx, "SELECT data FROM hosts ORDER BY updated_at DESC")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []core.Host
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		var h core.Host
		if err := decodeHostInto(raw, &h); err != nil {
			return nil, err
		}
		out = append(out, h)
	}
	return out, rows.Err()
}

func txWorkers(ctx context.Context, tx *sql.Tx, hostID string) ([]core.Worker, error) {
	live := nonDeletedWorkersQuery
	deleted := unconfirmedDeletedQuery
	var args []any
	if hostID != "" {
		live = hostArchiveNonDeletedWorkersQuery
		deleted += " AND json_extract(data,'$.hostId')=?"
		args = []any{hostID, hostID}
	}
	rows, err := tx.QueryContext(ctx, `SELECT w.data, EXISTS(SELECT 1 FROM agent_commands c
WHERE c.host_id=json_extract(w.data,'$.hostId') AND c.worker_id=json_extract(w.data,'$.id')
 AND c.command_type='create' AND c.attempts>0 AND c.acked_at IS NULL)
FROM (`+live+`) w
UNION ALL SELECT data,1 FROM (`+deleted+`)`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []core.Worker
	for rows.Next() {
		var raw []byte
		var attempted bool
		if err := rows.Scan(&raw, &attempted); err != nil {
			return nil, err
		}
		w, err := decode[core.Worker](raw)
		if err != nil {
			return nil, err
		}
		w.UnconfirmedCreate = w.UnconfirmedCreate || attempted
		out = append(out, w)
	}
	return out, rows.Err()
}
