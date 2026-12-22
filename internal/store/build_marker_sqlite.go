//go:build !localtest

package store

import (
	"context"
	"time"

	"github.com/eutelic/runnerhub/migrations"
)

// RecordBuild notes which control-plane build has migrated this database. The
// next start compares it to decide whether to take a pre-upgrade snapshot.
// recorded_at changes on every start that gets this far. A snapshot with the
// same one was taken since, so by an upgrade that has not finished.
func (s *SQLite) RecordBuild(ctx context.Context, revision string) error {
	if _, err := s.db.ExecContext(ctx, migrations.ControlPlaneBuildUp); err != nil {
		return err
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO control_plane_build(id,revision,recorded_at) VALUES(1,?,?)
 ON CONFLICT(id) DO UPDATE SET revision=excluded.revision,recorded_at=excluded.recorded_at`,
		revision, time.Now().UTC().Format(time.RFC3339Nano))
	return err
}
