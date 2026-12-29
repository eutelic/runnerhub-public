//go:build localtest

package store

import (
	"context"
	"fmt"

	"github.com/eutelic/runnerhub/internal/core"
)

// UpdatePlacementDomainsTx mirrors the production transaction under the
// in-memory store's mutex: plan sees one consistent snapshot and all moves
// apply together or not at all.
func (s *SQLite) UpdatePlacementDomainsTx(_ context.Context, plan PlacementDomainPlan) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	hosts, workers := s.placementSnapshotLocked()
	moves, err := plan(hosts, workers)
	if err != nil {
		return err
	}
	for id := range moves {
		if h, ok := s.hosts[id]; !ok || h.State == core.HostArchived {
			return fmt.Errorf("%w: host %s", ErrHostArchived, id)
		}
	}
	for id, domain := range moves {
		h := s.hosts[id]
		h.PlacementDomainID = domain
		s.hosts[id] = h
	}
	return nil
}

func (s *SQLite) PlacementSnapshot(context.Context) ([]core.Host, []core.Worker, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	hosts, workers := s.placementSnapshotLocked()
	for i := range hosts {
		hosts[i] = s.withAvailability(hosts[i])
	}
	recent := make([]core.Worker, 0, len(s.workers))
	for _, w := range s.workers {
		recent = append(recent, w)
	}
	now := s.clock()
	core.HoldRefusedRunners(hosts, recent, now)
	core.HoldFailedStarts(hosts, recent, now)
	return hosts, workers, nil
}

func (s *SQLite) placementSnapshotLocked() ([]core.Host, []core.Worker) {
	hosts := make([]core.Host, 0, len(s.hosts))
	for _, h := range s.hosts {
		hosts = append(hosts, h)
	}
	workers := make([]core.Worker, 0, len(s.workers))
	attempted := s.attemptedCreatesLocked()
	for _, w := range s.workers {
		w.UnconfirmedCreate = w.UnconfirmedCreate || attempted[w.ID]
		if w.State != core.WorkerDeleted || w.UnconfirmedCreate {
			workers = append(workers, w)
		}
	}
	return hosts, workers
}
