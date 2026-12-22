//go:build !localtest

package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"sort"
)

// ListAgentUpdateLeases returns the most recently updated lease of each host,
// newest first. It is read-only and includes terminal and review states.
// The table holds one row per host, so rows are ordered in Go by their
// recorded time: stored RFC3339Nano text has variable width and does not
// sort chronologically, and SQLite's julianday() only keeps milliseconds.
func (s *SQLite) ListAgentUpdateLeases(ctx context.Context, limit int) ([]AgentUpdateLease, error) {
	if limit < 1 || limit > 100 {
		limit = 25
	}
	rows, err := s.db.QueryContext(ctx, `SELECT data FROM agent_update_leases`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []AgentUpdateLease{}
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		var l AgentUpdateLease
		if err := json.Unmarshal(raw, &l); err != nil {
			return nil, err
		}
		out = append(out, l)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	sort.SliceStable(out, func(i, j int) bool {
		if !out[i].UpdatedAt.Equal(out[j].UpdatedAt) {
			return out[i].UpdatedAt.After(out[j].UpdatedAt)
		}
		return out[i].HostID < out[j].HostID
	})
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

// GetAgentUpdateLeaseByOperation returns the lease recorded for an exact
// operation ID. A lease replaced by a newer update on the same host is gone.
func (s *SQLite) GetAgentUpdateLeaseByOperation(ctx context.Context, operationID string) (AgentUpdateLease, error) {
	var raw []byte
	err := s.db.QueryRowContext(ctx, `SELECT data FROM agent_update_leases WHERE operation_id=?`, operationID).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return AgentUpdateLease{}, ErrNotFound
	}
	if err != nil {
		return AgentUpdateLease{}, err
	}
	var l AgentUpdateLease
	err = json.Unmarshal(raw, &l)
	return l, err
}
