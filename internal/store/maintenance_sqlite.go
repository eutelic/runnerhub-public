//go:build !localtest

package store

import (
	"context"
	"database/sql"
	"errors"
)

// GetMaintenance returns the persisted global scheduling pause state.
func (s *SQLite) GetMaintenance(ctx context.Context) (MaintenanceState, error) {
	var raw []byte
	err := s.db.QueryRowContext(ctx, "SELECT data FROM deployment_maintenance WHERE id=1").Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return MaintenanceState{}, nil
	}
	if err != nil {
		return MaintenanceState{}, err
	}
	return decode[MaintenanceState](raw)
}

// SetMaintenance updates the singleton row without affecting the worker ledger.
// Pausing or resuming also withdraws fleet alerts not yet sent: the evidence
// behind them predates the change, however short the pause was. An alert whose
// condition persists is queued again by a later sample.
func (s *SQLite) SetMaintenance(ctx context.Context, state MaintenanceState) error {
	raw, err := marshal(state)
	if err != nil {
		return err
	}
	return s.fleetAlertTx(ctx, func(tx *sql.Tx) error {
		var previous MaintenanceState
		var old []byte
		err := tx.QueryRowContext(ctx, "SELECT data FROM deployment_maintenance WHERE id=1").Scan(&old)
		if err == nil {
			previous, err = decode[MaintenanceState](old)
		}
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if previous.Paused != state.Paused || previous.Generation != state.Generation {
			if err := withdrawOpenEventsTx(ctx, tx, `SELECT data FROM fleet_alert_deliveries WHERE state='pending'`); err != nil {
				return err
			}
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO deployment_maintenance(id,data) VALUES(1,?)
 ON CONFLICT(id) DO UPDATE SET data=excluded.data`, raw)
		return err
	})
}
