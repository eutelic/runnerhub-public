//go:build !localtest

package store

import (
	"context"
	"strings"
	"time"

	"github.com/eutelic/runnerhub/internal/core"
)

// scaleEventJobIDExpr extracts the "; job_id=<id>;" token the scale-event
// handler writes into an ignored callback's audit detail, or NULL when the row
// has none. Job IDs are validated to exclude ';' before they are written, so
// the token boundary is exact. The index and the lookup query must use this
// identical expression for SQLite to use the index.
const scaleEventJobIDExpr = `(CASE WHEN instr(safe_detail,'; job_id=') > 0 THEN ` +
	`substr(safe_detail, instr(safe_detail,'; job_id=') + 9, ` +
	`instr(substr(safe_detail, instr(safe_detail,'; job_id=') + 9), ';') - 1) END)`

// migrateUnmatchedScaleEvents adds a partial expression index only (additive):
// no table or column changes, and existing audit rows are indexed in place.
func (s *SQLite) migrateUnmatchedScaleEvents(ctx context.Context) error {
	_, err := s.db.ExecContext(ctx, `CREATE INDEX IF NOT EXISTS idx_audit_scale_event_job
ON audit_events(`+scaleEventJobIDExpr+`, id) WHERE action='scale_event' AND result='ignored';`)
	return err
}

func unmatchedScaleEventsQuery(jobID string, excludeResourceIDs []string, limit int) (string, []any) {
	query := `SELECT id,actor,action,resource_type,resource_id,result,safe_detail,created_at
FROM audit_events WHERE action='scale_event' AND result='ignored' AND ` + scaleEventJobIDExpr + ` = ?`
	args := []any{jobID}
	if len(excludeResourceIDs) > 0 {
		query += ` AND resource_id NOT IN (?` + strings.Repeat(`,?`, len(excludeResourceIDs)-1) + `)`
		for _, id := range excludeResourceIDs {
			args = append(args, id)
		}
	}
	return query + ` ORDER BY id DESC LIMIT ?`, append(args, limit)
}

// ListUnmatchedScaleEvents looks up ignored listener callbacks by the exact
// job_id token through idx_audit_scale_event_job.
func (s *SQLite) ListUnmatchedScaleEvents(ctx context.Context, jobID string, excludeResourceIDs []string, limit int) ([]core.AuditEvent, error) {
	if limit < 1 || limit > MaxUnmatchedScaleEvents {
		limit = MaxUnmatchedScaleEvents
	}
	query, args := unmatchedScaleEventsQuery(jobID, excludeResourceIDs, limit)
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
