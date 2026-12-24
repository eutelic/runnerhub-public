//go:build !localtest

package store

import (
	"cmp"
	"context"
	"slices"
	"time"

	"github.com/eutelic/runnerhub/internal/core"
)

// migrateInfraRetries is additive: a new table and a partial audit index.
func (s *SQLite) migrateInfraRetries(ctx context.Context) error {
	_, err := s.db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS infra_retries(id TEXT PRIMARY KEY, data BLOB NOT NULL, updated_at TEXT NOT NULL);
CREATE INDEX IF NOT EXISTS idx_audit_infra_retries ON audit_events(id) WHERE actor='`+InfraRetryActor+`';`)
	return err
}

func (s *SQLite) ClaimInfraRetry(ctx context.Context, r InfraRetry) (bool, error) {
	raw, err := marshal(r)
	if err != nil {
		return false, err
	}
	res, err := s.db.ExecContext(ctx, `INSERT INTO infra_retries(id,data,updated_at) VALUES(?,?,?) ON CONFLICT(id) DO NOTHING`,
		r.ID, raw, r.UpdatedAt.UTC().Format(time.RFC3339Nano))
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

func (s *SQLite) UpdateInfraRetry(ctx context.Context, r InfraRetry) error {
	raw, err := marshal(r)
	if err != nil {
		return err
	}
	return requireOneRow(s.db.ExecContext(ctx, `UPDATE infra_retries SET data=?,updated_at=? WHERE id=?`,
		raw, r.UpdatedAt.UTC().Format(time.RFC3339Nano), r.ID))
}

func (s *SQLite) DeleteInfraRetry(ctx context.Context, id string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM infra_retries WHERE id=?`, id)
	return err
}

func (s *SQLite) ListInfraRetries(ctx context.Context) ([]InfraRetry, error) {
	out, err := list[InfraRetry](ctx, s.db, "infra_retries")
	if err != nil {
		return nil, err
	}
	slices.SortFunc(out, func(a, b InfraRetry) int {
		return cmp.Or(a.CreatedAt.Compare(b.CreatedAt), cmp.Compare(a.ID, b.ID))
	})
	return out, nil
}

func (s *SQLite) ListInfraRetryEvents(ctx context.Context, limit int) ([]core.AuditEvent, error) {
	return s.listAuditEvents(ctx, `SELECT id,actor,action,resource_type,resource_id,result,safe_detail,created_at
FROM audit_events WHERE actor='`+InfraRetryActor+`' ORDER BY id DESC LIMIT ?`, limit)
}
