//go:build !localtest

package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// ProbeReadWrite proves that the database commits a write and reads it back.
// It overwrites one row, so repeated probes do not grow the database.
func (s *SQLite) ProbeReadWrite(ctx context.Context) error {
	want := time.Now().UTC().Format(time.RFC3339Nano)
	if _, err := s.db.ExecContext(ctx, `INSERT INTO readiness_probe(id,checked_at) VALUES(1,?)
 ON CONFLICT(id) DO UPDATE SET checked_at=excluded.checked_at`, want); err != nil {
		return fmt.Errorf("write probe: %w", err)
	}
	var got string
	if err := s.db.QueryRowContext(ctx, `SELECT checked_at FROM readiness_probe WHERE id=1`).Scan(&got); err != nil {
		return fmt.Errorf("read probe: %w", err)
	}
	if got != want {
		return errors.New("read probe returned a different value than was written")
	}
	// Also touch a table the control plane cannot work without.
	var id string
	if err := s.db.QueryRowContext(ctx, `SELECT id FROM pools LIMIT 1`).Scan(&id); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("read pools: %w", err)
	}
	return nil
}
