//go:build !localtest

package store

import (
	"context"
	"time"

	"github.com/eutelic/runnerhub/internal/agent"
	"github.com/eutelic/runnerhub/internal/core"
)

// CreateWorkerWithCommand commits the reservation and its dispatch together.
// A failed write must leave neither a phantom worker nor an executable command.
func (s *SQLite) CreateWorkerWithCommand(ctx context.Context, worker core.Worker, cmd agent.Command) error {
	if err := validateWorkerCreateCommand(worker, cmd); err != nil {
		return err
	}
	workerData, err := marshal(worker)
	if err != nil {
		return err
	}
	commandData, err := marshal(cmd)
	if err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `INSERT INTO workers(id,data,updated_at) VALUES(?,?,?)`,
		worker.ID, workerData, time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO agent_commands(id,host_id,worker_id,command_type,payload,created_at) VALUES(?,?,?,?,?,?)`,
		cmd.ID, worker.HostID, worker.ID, string(cmd.Type), commandData, cmd.CreatedAt.UTC().Format(commandTimestampLayout)); err != nil {
		return err
	}
	return tx.Commit()
}
