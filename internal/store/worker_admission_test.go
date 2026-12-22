package store

import (
	"context"
	"errors"
	"testing"

	"github.com/eutelic/runnerhub/internal/agent"
	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/provider"
)

func TestCreateWorkerWithCommandRollsBackReservationOnCommandConflict(t *testing.T) {
	ctx := context.Background()
	s, err := OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	worker := core.Worker{ID: "new-worker", HostID: "host", State: core.WorkerProvisioning}
	cmd := agent.Command{ID: "duplicate-id", WorkerID: worker.ID, Type: agent.CommandCreate,
		Spec: &provider.WorkerSpec{WorkerID: worker.ID}}
	if err := s.EnqueueCommand(ctx, worker.HostID, agent.Command{
		ID: cmd.ID, WorkerID: "old-worker", Type: agent.CommandInspect,
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.CreateWorkerWithCommand(ctx, worker, cmd); err == nil {
		t.Fatal("duplicate command ID was accepted")
	}
	if _, err := s.GetWorker(ctx, worker.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("failed command left a worker reservation: %v", err)
	}
	cmd.ID = "fresh-id"
	if err := s.CreateWorkerWithCommand(ctx, worker, cmd); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GetWorker(ctx, worker.ID); err != nil {
		t.Fatalf("worker was not committed: %v", err)
	}
	stored, err := s.GetCommand(ctx, cmd.ID)
	if err != nil || stored.HostID != worker.HostID || stored.Command.WorkerID != worker.ID {
		t.Fatalf("create command missing or mismatched: %+v, %v", stored, err)
	}
}
