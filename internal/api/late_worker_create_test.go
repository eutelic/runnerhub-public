package api

import (
	"context"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/agent"
	"github.com/eutelic/runnerhub/internal/agenthub"
	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/provider"
	"github.com/eutelic/runnerhub/internal/scheduler"
	"github.com/eutelic/runnerhub/internal/store"
)

func TestLateCreateResultRestoresCleanupForTerminalWorker(t *testing.T) {
	for _, state := range []core.WorkerState{core.WorkerFailed, core.WorkerDeleted} {
		t.Run(string(state), func(t *testing.T) {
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
			svc := &Service{Store: st, Hub: hub}
			hub.SetResultHandler(svc.HandleAgentResult)
			original := core.Worker{ID: "worker", HostID: "host", ProviderID: "docker", State: state,
				FailureReason: "provisioning timed out", FailedAt: time.Now().UTC().Add(-time.Minute)}
			if err := st.UpsertHost(ctx, core.Host{ID: original.HostID}); err != nil {
				t.Fatal(err)
			}
			if err := st.UpsertWorker(ctx, original); err != nil {
				t.Fatal(err)
			}
			if err := hub.Enqueue(original.HostID, agent.Command{ID: "create", WorkerID: original.ID, Type: agent.CommandCreate}); err != nil {
				t.Fatal(err)
			}
			if state == core.WorkerFailed {
				// An overlapping agent can lease the create again while the
				// first invocation is still returning its provider handle.
				now := time.Now().UTC()
				for attempt := 1; attempt <= 2; attempt++ {
					cmds, err := st.LeaseCommands(ctx, original.HostID, now, now.Add(time.Minute), 1)
					if err != nil || len(cmds) != 1 || cmds[0].LeaseAttempt != attempt {
						t.Fatalf("lease %d: %+v, %v", attempt, cmds, err)
					}
					now = now.Add(time.Minute)
				}
				if renewed, err := hub.RenewCommandLease(ctx, original.HostID, "create", 1); err != nil || renewed {
					t.Fatalf("stale lease renewal = %v, %v", renewed, err)
				}
			}
			late := agent.CommandResult{CommandID: "create", WorkerID: original.ID, OK: true,
				Handle: &provider.WorkerHandle{ProviderID: "late-container"}}
			if err := hub.HandleResult(ctx, original.HostID, late); err != nil {
				t.Fatal(err)
			}
			if renewed, err := hub.RenewCommandLease(ctx, original.HostID, "create", 2); err != nil || renewed {
				t.Fatalf("replacement renewed an acknowledged create: %v, %v", renewed, err)
			}
			got, err := st.GetWorker(ctx, original.ID)
			if err != nil || got.State != core.WorkerCleanupPending || got.ProviderHandle != "late-container" ||
				!scheduler.OccupiesHostResources(got) || got.FailureReason != original.FailureReason || !got.FailedAt.Equal(original.FailedAt) {
				t.Fatalf("late resource must be reserved for cleanup with failure history intact: %+v, %v", got, err)
			}
			commands := hub.Next(original.HostID)
			if len(commands) != 1 || commands[0].Type != agent.CommandDelete || commands[0].Handle == nil || commands[0].Handle.ProviderID != "late-container" {
				t.Fatalf("expected an exact provider delete command: %+v", commands)
			}
			if err := hub.HandleResult(ctx, original.HostID, agent.CommandResult{
				CommandID: commands[0].ID, WorkerID: original.ID, OK: true,
			}); err != nil {
				t.Fatal(err)
			}
			if err := hub.HandleResult(ctx, original.HostID, late); err != nil {
				t.Fatal(err)
			}
			got, err = st.GetWorker(ctx, original.ID)
			if err != nil || got.State != core.WorkerDeleted || got.ProviderHandle != "" || scheduler.OccupiesHostResources(got) || len(hub.Next(original.HostID)) != 0 {
				t.Fatalf("acknowledged create replay reopened completed cleanup: %+v, %v", got, err)
			}
		})
	}
}

func TestCreateReplayCannotChangeActiveWorker(t *testing.T) {
	for _, expiry := range []bool{false, true} {
		name := "acknowledged"
		if expiry {
			name = "expired"
		}
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			st, err := store.OpenSQLite(":memory:")
			if err != nil {
				t.Fatal(err)
			}
			defer st.Close()
			hub, err := agenthub.New(st, "0123456789abcdef", "0123456789abcdef0123456789abcdef")
			if err != nil {
				t.Fatal(err)
			}
			svc := &Service{Store: st, Hub: hub}
			calls := 0
			hub.SetResultHandler(func(ctx context.Context, host string, res agent.CommandResult) error {
				calls++
				return svc.HandleAgentResult(ctx, host, res)
			})
			wk := core.Worker{ID: "worker", HostID: "host", ProviderID: "docker", State: core.WorkerProvisioning}
			if err := hub.EnqueueWorkerCreate(ctx, wk, provider.WorkerSpec{WorkerID: wk.ID}); err != nil {
				t.Fatal(err)
			}
			cmds := hub.Next(wk.HostID)
			if len(cmds) != 1 {
				t.Fatalf("leased %d commands", len(cmds))
			}
			id := cmds[0].ID
			if expiry {
				wk.State = core.WorkerDeleted
				if err := st.UpsertWorker(ctx, wk); err != nil {
					t.Fatal(err)
				}
				if err := st.ExpireUndeliveredCreates(ctx, time.Now().Add(time.Hour)); err != nil {
					t.Fatal(err)
				}
			} else if err := st.AckCommand(ctx, id, time.Now()); err != nil {
				t.Fatal(err)
			}

			// A callback can also be waiting for the service lock when the
			// command is acknowledged or the worker changes state.
			wk.State, wk.ProviderHandle = core.WorkerBusy, "live"
			if expiry {
				// A non-terminal state alone must fence an expired replay.
				wk.State, wk.ProviderHandle = core.WorkerProvisioning, ""
			}
			if err := st.UpsertWorker(ctx, wk); err != nil {
				t.Fatal(err)
			}
			for _, ok := range []bool{true, false} {
				res := agent.CommandResult{CommandID: id, WorkerID: wk.ID, OK: ok,
					Handle: &provider.WorkerHandle{ProviderID: "stale"}}
				for _, deliver := range []func(context.Context, string, agent.CommandResult) error{hub.HandleResult, svc.HandleAgentResult} {
					if err := deliver(ctx, wk.HostID, res); err != nil {
						t.Fatal(err)
					}
					got, err := st.GetWorker(ctx, wk.ID)
					if err != nil || got.State != wk.State || got.ProviderHandle != wk.ProviderHandle || !got.UpdatedAt.Equal(wk.UpdatedAt) {
						t.Fatalf("replay (ok=%t) changed active worker: %+v, %v", ok, got, err)
					}
				}
			}
			if !expiry && calls != 0 {
				t.Fatalf("hub forwarded %d ordinary acknowledged replays", calls)
			}
			if cmds := hub.Next(wk.HostID); len(cmds) != 0 {
				t.Fatalf("replay queued cleanup: %+v", cmds)
			}
		})
	}
}
