//go:build !localtest

package store

import (
	"context"
	"database/sql"
	"time"

	"github.com/eutelic/runnerhub/internal/core"
)

// migrateJobTimeline adds lookup indexes only; it stores no new timestamps.
func (s *SQLite) migrateJobTimeline(ctx context.Context) error {
	_, err := s.db.ExecContext(ctx, `
CREATE INDEX IF NOT EXISTS idx_workers_job_id ON workers(json_extract(data,'$.jobId'));
CREATE INDEX IF NOT EXISTS idx_workers_github_job_id ON workers(json_extract(data,'$.githubJobId')) WHERE json_extract(data,'$.githubJobId') IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_audit_worker_resource ON audit_events(resource_id,id) WHERE resource_type='worker';
`)
	return err
}

func (s *SQLite) ReadWorkerTimelineRecords(ctx context.Context, workerID, hostID string) (WorkerTimelineRecords, error) {
	records := WorkerTimelineRecords{Commands: []WorkerCommandEvidence{}, Audit: []core.AuditEvent{}}
	commands, err := s.readWorkerCommandEvidence(ctx, workerID, hostID)
	if err != nil {
		return WorkerTimelineRecords{}, err
	}
	records.Commands = commands
	// Read one extra row to detect truncation, newest first, then reverse.
	// Audit timestamps can include offsets. Normalize whole seconds separately
	// so SQLite never rounds fractional seconds to milliseconds. The remaining
	// fraction (without the zone suffix) sorts lexically at nanosecond precision.
	rows, err := s.db.QueryContext(ctx, `WITH events AS (
    SELECT *, CASE WHEN substr(created_at,-1)='Z' THEN 'Z' ELSE substr(created_at,-6) END AS zone
    FROM audit_events WHERE resource_type='worker' AND resource_id=?
)
SELECT id,actor,action,resource_type,resource_id,result,safe_detail,created_at
FROM events
ORDER BY unixepoch(substr(created_at,1,19) || zone) DESC,
         substr(created_at,20,length(created_at)-19-length(zone)) DESC,
         id DESC LIMIT ?`,
		workerID, MaxWorkerTimelineAuditEvents+1)
	if err != nil {
		return WorkerTimelineRecords{}, err
	}
	defer rows.Close()
	for rows.Next() {
		var e core.AuditEvent
		var created string
		if err := rows.Scan(&e.ID, &e.Actor, &e.Action, &e.ResourceType, &e.ResourceID, &e.Result, &e.SafeDetail, &created); err != nil {
			return WorkerTimelineRecords{}, err
		}
		if e.CreatedAt, err = time.Parse(time.RFC3339Nano, created); err != nil {
			return WorkerTimelineRecords{}, err
		}
		records.Audit = append(records.Audit, e)
	}
	if err := rows.Err(); err != nil {
		return WorkerTimelineRecords{}, err
	}
	if len(records.Audit) > MaxWorkerTimelineAuditEvents {
		records.Audit = records.Audit[:MaxWorkerTimelineAuditEvents]
		records.Truncated = true
	}
	for i, j := 0, len(records.Audit)-1; i < j; i, j = i+1, j-1 {
		records.Audit[i], records.Audit[j] = records.Audit[j], records.Audit[i]
	}
	return records, nil
}

func (s *SQLite) readWorkerCommandEvidence(ctx context.Context, workerID, hostID string) ([]WorkerCommandEvidence, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT command_type,created_at,acked_at,attempts FROM agent_commands
WHERE worker_id=? AND host_id=? ORDER BY rowid LIMIT 50`, workerID, hostID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []WorkerCommandEvidence{}
	for rows.Next() {
		var c WorkerCommandEvidence
		var created string
		var acked sql.NullString
		if err := rows.Scan(&c.Type, &created, &acked, &c.Attempts); err != nil {
			return nil, err
		}
		if c.QueuedAt, err = time.Parse(time.RFC3339Nano, created); err != nil {
			return nil, err
		}
		if acked.Valid {
			at, err := time.Parse(time.RFC3339Nano, acked.String)
			if err != nil {
				return nil, err
			}
			c.ResultReportedAt = &at
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

const workerJobIDMatch = `(json_extract(data,'$.jobId')=? OR json_extract(data,'$.githubJobId')=?)`
const workersByJobIDQuery = `SELECT data FROM workers WHERE ` + workerJobIDMatch + `
ORDER BY rtrim(updated_at,'Z') DESC,id DESC LIMIT ?`

// ListWorkersByJobID returns every worker attempt recorded for a GitHub job,
// newest first, including deleted historical workers.
func (s *SQLite) ListWorkersByJobID(ctx context.Context, jobID string, limit int) ([]core.Worker, error) {
	if limit < 1 || limit > 20 {
		limit = 20
	}
	// Worker writes use UTC RFC3339Nano. Strip the trailing Z so a shorter
	// fractional prefix sorts before its longer, later extension.
	rows, err := s.db.QueryContext(ctx, workersByJobIDQuery, jobID, jobID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []core.Worker{}
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		worker, err := decode[core.Worker](raw)
		if err != nil {
			return nil, err
		}
		out = append(out, worker)
	}
	return out, rows.Err()
}
