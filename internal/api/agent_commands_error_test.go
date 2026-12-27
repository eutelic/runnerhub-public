package api

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/agent"
	"github.com/eutelic/runnerhub/internal/agenthub"
	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/provider"
	"github.com/eutelic/runnerhub/internal/store"
)

type failingCommandLeaseStore struct {
	store.Store
	err error
}

func (f failingCommandLeaseStore) LeaseCommands(context.Context, string, time.Time, time.Time, int) ([]agent.Command, error) {
	return nil, f.err
}

func TestAgentCommandsEndpointReturns500OnStoreError(t *testing.T) {
	st, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	wrapped := failingCommandLeaseStore{Store: st, err: errors.New("database is locked")}
	hub, err := agenthub.New(wrapped, "0123456789abcdef", "0123456789abcdef0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	enrolled, err := hub.Enroll(context.Background(), "0123456789abcdef", agent.EnrollRequest{
		Name:         "host-1",
		Provider:     "docker",
		Capabilities: provider.Capabilities{Provider: "docker", OS: "linux", Architecture: "amd64"},
	})
	if err != nil {
		t.Fatal(err)
	}

	svc := &Service{Store: wrapped, Hub: hub}
	req := httptest.NewRequest(http.MethodGet, "/api/v1/agent/commands?host_id="+enrolled.HostID, nil)
	req.Header.Set("Authorization", "Bearer "+enrolled.AgentToken)
	rec := httptest.NewRecorder()
	svc.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500; body=%s", rec.Code, rec.Body.String())
	}
}

func TestLateCreateResultAfterDeletedWorkerExpiryStillQueuesDelete(t *testing.T) {
	testLateCreateResult(t, func(*store.SQLite, string) {})
}

// The clock jumps ahead after the create expired, and the acknowledgement of
// another command clears old ones.
func TestLateCreateResultAfterClockJumpStillQueuesDelete(t *testing.T) {
	testLateCreateResult(t, func(st *store.SQLite, hostID string) {
		ctx, now := t.Context(), time.Now()
		for _, id := range []string{"done", "other"} {
			if err := st.EnqueueCommand(ctx, hostID, agent.Command{ID: id, WorkerID: id, Type: agent.CommandInspect, CreatedAt: now}); err != nil {
				t.Fatal(err)
			}
		}
		if err := st.AckCommand(ctx, "done", now); err != nil {
			t.Fatal(err)
		}
		if err := st.AckCommand(ctx, "other", now.AddDate(1, 0, 0)); err != nil {
			t.Fatal(err)
		}
		if _, err := st.GetCommand(ctx, "done"); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("an old finished command was kept: %v", err)
		}
	})
}

func testLateCreateResult(t *testing.T, afterExpiry func(st *store.SQLite, hostID string)) {
	t.Helper()
	ctx := context.Background()
	st, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	hub, err := agenthub.New(st, "0123456789abcdef", "0123456789abcdef0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	enrolled, err := hub.Enroll(ctx, "0123456789abcdef", agent.EnrollRequest{
		Name:         "host-1",
		Provider:     "docker",
		Capabilities: provider.Capabilities{Provider: "docker", OS: "linux", Architecture: "amd64"},
	})
	if err != nil {
		t.Fatal(err)
	}

	svc := &Service{Store: st, Hub: hub}
	hub.SetResultHandler(svc.HandleAgentResult)

	worker := core.Worker{
		ID:         "w-late",
		HostID:     enrolled.HostID,
		PoolID:     "p1",
		ProviderID: "docker",
		State:      core.WorkerProvisioning,
	}
	if err := hub.EnqueueWorkerCreate(ctx, worker, provider.WorkerSpec{
		WorkerID:  worker.ID,
		JITConfig: "enc:v1:secret",
	}); err != nil {
		t.Fatal(err)
	}

	// Agent leases create, then image pull takes longer than provision timeout + lease grace.
	cmds := hub.Next(enrolled.HostID)
	if len(cmds) != 1 {
		t.Fatalf("expected 1 create command, got %d", len(cmds))
	}

	worker.State = core.WorkerDeleted
	if err := st.UpsertWorker(ctx, worker); err != nil {
		t.Fatal(err)
	}
	if err := st.ExpireUndeliveredCreates(ctx, time.Now().UTC().Add(10*time.Minute)); err != nil {
		t.Fatal(err)
	}

	afterExpiry(st, enrolled.HostID)

	// Late result arrives with a created container handle: must still queue CommandDelete.
	if err := hub.HandleResult(ctx, enrolled.HostID, agent.CommandResult{
		CommandID: cmds[0].ID,
		WorkerID:  worker.ID,
		OK:        true,
		Handle:    &provider.WorkerHandle{ProviderID: "ctr-late", HostID: enrolled.HostID},
		At:        time.Now().UTC(),
	}); err != nil {
		t.Fatalf("HandleResult failed: %v", err)
	}

	next := hub.Next(enrolled.HostID)
	if len(next) != 1 || next[0].Type != agent.CommandDelete || next[0].Handle == nil || next[0].Handle.ProviderID != "ctr-late" {
		t.Fatalf("expected delete command for ctr-late, got %+v", next)
	}

	// Its result is known now, so the record goes like any other.
	if err := st.EnqueueCommand(ctx, enrolled.HostID, agent.Command{ID: "last", WorkerID: "last", Type: agent.CommandInspect, CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if err := st.AckCommand(ctx, "last", time.Now().AddDate(0, 0, 2)); err != nil {
		t.Fatal(err)
	}
	if _, err := st.GetCommand(ctx, cmds[0].ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("the finished create was kept: %v", err)
	}
}
