//go:build !localtest

package store

import "context"

// CreatePending reports whether a host received the worker's create command and
// has not reported the result, so it may hold a resource nobody can name yet.
func (s *SQLite) CreatePending(ctx context.Context, hostID, workerID string) (bool, error) {
	var pending bool
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM agent_commands
WHERE host_id=? AND worker_id=? AND command_type='create' AND attempts>0 AND acked_at IS NULL)`, hostID, workerID).Scan(&pending)
	return pending, err
}
