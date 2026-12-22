//go:build localtest

package store

import (
	"context"
	"errors"

	"github.com/eutelic/runnerhub/internal/agent"
	"github.com/eutelic/runnerhub/internal/core"
)

func (s *SQLite) CreateWorkerWithCommand(ctx context.Context, worker core.Worker, cmd agent.Command) error {
	if err := validateWorkerCreateCommand(worker, cmd); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if _, exists := s.workers[worker.ID]; exists {
		return errors.New("worker already exists")
	}
	if _, exists := s.commands[cmd.ID]; exists {
		return errors.New("command already exists")
	}
	for _, rec := range s.commands {
		if rec.AckedAt.IsZero() && rec.HostID == worker.HostID && rec.Command.WorkerID == worker.ID && rec.Command.Type == cmd.Type {
			return errors.New("active create command already exists")
		}
	}
	s.workers[worker.ID] = worker
	s.commands[cmd.ID] = CommandRecord{HostID: worker.HostID, Command: cmd}
	return nil
}
