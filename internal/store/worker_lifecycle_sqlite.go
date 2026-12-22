//go:build !localtest

package store

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

func (s *SQLite) ReadWorkerLifecycle(ctx context.Context, workerID, hostID string) (WorkerLifecycleEvidence, error) {
	evidence := WorkerLifecycleEvidence{DeleteReports: []DeleteReport{}}
	for _, command := range []struct {
		kind   string
		target **time.Time
	}{
		{"create", &evidence.CreateRequestedAt},
		{"delete", &evidence.DeleteRequestedAt},
	} {
		var raw string
		err := s.db.QueryRowContext(ctx, `SELECT created_at FROM agent_commands
WHERE worker_id=? AND host_id=? AND command_type=? ORDER BY rowid LIMIT 1`, workerID, hostID, command.kind).Scan(&raw)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return WorkerLifecycleEvidence{}, err
		}
		at, err := time.Parse(time.RFC3339Nano, raw)
		if err != nil {
			return WorkerLifecycleEvidence{}, err
		}
		*command.target = &at
	}
	rows, err := s.db.QueryContext(ctx, `SELECT created_at,result FROM audit_events
WHERE action='provider_delete_result' AND resource_type='worker' AND resource_id=? AND actor=?
AND result IN ('agent_reported_success','agent_reported_failure')
ORDER BY id DESC LIMIT 20`, workerID, "agent:"+hostID)
	if err != nil {
		return WorkerLifecycleEvidence{}, err
	}
	defer rows.Close()
	for rows.Next() {
		var report DeleteReport
		var raw string
		if err := rows.Scan(&raw, &report.Outcome); err != nil {
			return WorkerLifecycleEvidence{}, err
		}
		report.At, err = time.Parse(time.RFC3339Nano, raw)
		if err != nil {
			return WorkerLifecycleEvidence{}, err
		}
		evidence.DeleteReports = append(evidence.DeleteReports, report)
	}
	return evidence, rows.Err()
}
