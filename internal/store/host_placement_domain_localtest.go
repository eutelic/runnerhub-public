//go:build localtest

package store

import (
	"context"

	"github.com/eutelic/runnerhub/internal/core"
)

// SetHostPlacementDomain mirrors the production targeted update.
func (s *SQLite) SetHostPlacementDomain(_ context.Context, id, domain string) (core.Host, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	host, ok := s.hosts[id]
	if !ok {
		return core.Host{}, ErrNotFound
	}
	if host.State == core.HostArchived {
		return core.Host{}, ErrHostArchived
	}
	host.PlacementDomainID = domain
	s.hosts[id] = host
	return host, nil
}
