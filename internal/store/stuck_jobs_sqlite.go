//go:build !localtest

package store

import (
	"context"
	"sort"
	"time"

	"github.com/eutelic/runnerhub/internal/core"
)

// migrateStuckJobs is additive: a new table and a partial audit index.
func (s *SQLite) migrateStuckJobs(ctx context.Context) error {
	_, err := s.db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS stuck_job_actions(id TEXT PRIMARY KEY, data BLOB NOT NULL, updated_at TEXT NOT NULL);
CREATE INDEX IF NOT EXISTS idx_audit_stuck_jobs ON audit_events(id) WHERE actor='`+StuckJobActor+`';`)
	return err
}

func (s *SQLite) ClaimStuckJobAction(ctx context.Context, a StuckJobAction) (bool, error) {
	raw, err := marshal(a)
	if err != nil {
		return false, err
	}
	res, err := s.db.ExecContext(ctx, `INSERT INTO stuck_job_actions(id,data,updated_at) VALUES(?,?,?) ON CONFLICT(id) DO NOTHING`,
		a.ID, raw, a.UpdatedAt.UTC().Format(time.RFC3339Nano))
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

func (s *SQLite) UpdateStuckJobAction(ctx context.Context, a StuckJobAction) error {
	raw, err := marshal(a)
	if err != nil {
		return err
	}
	return requireOneRow(s.db.ExecContext(ctx, `UPDATE stuck_job_actions SET data=?,updated_at=? WHERE id=?`,
		raw, a.UpdatedAt.UTC().Format(time.RFC3339Nano), a.ID))
}

func (s *SQLite) DeleteStuckJobAction(ctx context.Context, id string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM stuck_job_actions WHERE id=?`, id)
	return err
}

func (s *SQLite) ListStuckJobActions(ctx context.Context) ([]StuckJobAction, error) {
	out, err := list[StuckJobAction](ctx, s.db, "stuck_job_actions")
	if err != nil {
		return nil, err
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.Before(out[j].CreatedAt)
		}
		return out[i].ID < out[j].ID
	})
	return out, nil
}

func (s *SQLite) ListStuckJobEvents(ctx context.Context, limit int) ([]core.AuditEvent, error) {
	return s.listAuditEvents(ctx, `SELECT id,actor,action,resource_type,resource_id,result,safe_detail,created_at
FROM audit_events WHERE actor='`+StuckJobActor+`' ORDER BY id DESC LIMIT ?`, limit)
}

func (s *SQLite) listAuditEvents(ctx context.Context, query string, args ...any) ([]core.AuditEvent, error) {
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []core.AuditEvent{}
	for rows.Next() {
		var e core.AuditEvent
		var created string
		if err := rows.Scan(&e.ID, &e.Actor, &e.Action, &e.ResourceType, &e.ResourceID, &e.Result, &e.SafeDetail, &created); err != nil {
			return nil, err
		}
		if e.CreatedAt, err = time.Parse(time.RFC3339Nano, created); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}
