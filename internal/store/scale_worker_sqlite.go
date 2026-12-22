//go:build !localtest

package store

import (
	"context"
	"fmt"

	"github.com/eutelic/runnerhub/internal/core"
)

// GetScaleWorker looks up a durable GitHub JIT runner identity by its pool and
// exact runner name, including deleted worker history. An ambiguous historical
// duplicate is an error, never permission to admit another worker.
func (s *SQLite) GetScaleWorker(ctx context.Context, poolID, runnerName string) (core.Worker, error) {
	workers, err := s.listScaleWorkers(ctx, poolID, runnerName, 2)
	if err != nil {
		return core.Worker{}, err
	}
	switch len(workers) {
	case 0:
		return core.Worker{}, ErrNotFound
	case 1:
		return workers[0], nil
	default:
		return core.Worker{}, fmt.Errorf("ambiguous scale worker identity for pool %q runner %q", poolID, runnerName)
	}
}

func (s *SQLite) ListScaleWorkers(ctx context.Context, poolID, runnerName string) ([]core.Worker, error) {
	return s.listScaleWorkers(ctx, poolID, runnerName, -1)
}

func (s *SQLite) listScaleWorkers(ctx context.Context, poolID, runnerName string, limit int) ([]core.Worker, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT data FROM workers
		WHERE json_extract(data, '$.poolId') = ?
		  AND json_extract(data, '$.runnerName') = ?
		  AND COALESCE(json_extract(data, '$.runnerName'), '') != ''
		ORDER BY updated_at DESC, id DESC LIMIT ?`, poolID, runnerName, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var workers []core.Worker
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		worker, err := decode[core.Worker](raw)
		if err != nil {
			return nil, err
		}
		workers = append(workers, worker)
	}
	return workers, rows.Err()
}
