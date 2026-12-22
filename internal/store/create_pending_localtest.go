//go:build localtest

package store

import "context"

func (s *SQLite) CreatePending(_ context.Context, hostID, workerID string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.workers[workerID].HostID == hostID && s.attemptedCreatesLocked()[workerID], nil
}
