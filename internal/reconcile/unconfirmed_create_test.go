package reconcile

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/agent"
	"github.com/eutelic/runnerhub/internal/api"
	"github.com/eutelic/runnerhub/internal/auth"
	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/provider"
	"github.com/eutelic/runnerhub/internal/scheduler"
	"github.com/eutelic/runnerhub/internal/store"
	"github.com/eutelic/runnerhub/internal/store/storetest"
)

func timedOutCreate(t *testing.T) (*store.SQLite, *Reconciler, *api.Service, agent.Command) {
	t.Helper()
	ctx := t.Context()
	st, hub, svc := newTestHub(t)
	now := time.Now().UTC()
	h := core.Host{ID: "A", Provider: "proxmox", State: core.HostOnline, LastSeenAt: now}
	if err := st.UpsertHost(ctx, h); err != nil {
		t.Fatal(err)
	}
	w := core.Worker{ID: "w", HostID: h.ID, ProviderID: h.Provider, State: core.WorkerProvisioning, Resources: core.Resources{CPUMillis: 1000}}
	if err := hub.EnqueueWorkerCreate(ctx, w, provider.WorkerSpec{WorkerID: w.ID}); err != nil {
		t.Fatal(err)
	}
	cmds := hub.Next(h.ID)
	if len(cmds) != 1 || cmds[0].Type != agent.CommandCreate {
		t.Fatalf("expected leased create: %+v", cmds)
	}
	w.State, w.FailureReason = core.WorkerDeleted, "provisioning timed out"
	if err := st.UpsertWorker(ctx, w); err != nil {
		t.Fatal(err)
	}
	r := &Reconciler{Store: st, Hub: hub, Now: func() time.Time { return now.Add(15 * time.Minute) }}
	return st, r, svc, cmds[0]
}

func TestExpiredCreateOnReachableHostCanBeResolved(t *testing.T) {
	for _, reconnect := range []bool{false, true} {
		t.Run(fmt.Sprintf("reconnect=%t", reconnect), func(t *testing.T) {
			ctx := t.Context()
			st, r, svc, cmd := timedOutCreate(t)
			if reconnect {
				if _, err := st.UpdateHost(ctx, "A", func(h *core.Host) error { h.State = core.HostOffline; return nil }); err != nil {
					t.Fatal(err)
				}
				if err := r.Once(ctx); err != nil {
					t.Fatal(err)
				}
				if err := r.Hub.Heartbeat(ctx, agent.Heartbeat{HostID: "A"}); err != nil {
					t.Fatal(err)
				}
			}
			if err := r.Hub.Enqueue("A", agent.Command{ID: "other", WorkerID: "live", Type: agent.CommandInspect}); err != nil {
				t.Fatal(err)
			}
			for range 2 {
				if err := r.Once(ctx); err != nil {
					t.Fatal(err)
				}
			}
			hosts, workers, err := st.PlacementSnapshot(ctx)
			if err != nil || len(hosts) != 1 || len(hosts[0].PendingLostCleanup) != 1 || len(workers) != 0 ||
				scheduler.SummarizeHosts(hosts, workers)["A"].Reserved.CPUMillis != 1000 {
				t.Fatalf("reservation not transferred exactly once: hosts=%+v workers=%+v err=%v", hosts, workers, err)
			}
			if countAudit(t, st, "unconfirmed_create") != 1 || countAudit(t, st, "host_lost") != 0 {
				t.Fatal("unexpected quarantine or host loss audits")
			}
			if err := r.Hub.HandleResult(ctx, "A", agent.CommandResult{CommandID: cmd.ID, WorkerID: cmd.WorkerID, OK: true, Handle: &provider.WorkerHandle{HostID: "A", ProviderID: "104"}}); err != nil {
				t.Fatal(err)
			}
			if got := r.Hub.Next("A"); len(got) != 1 || got[0].ID != "other" || len(r.Hub.Next("A")) != 0 {
				t.Fatalf("unrelated command expired or delete queued: %+v", got)
			}
			svc.Auth = auth.New(auth.Config{APIKeys: map[string]auth.Principal{"admin-key": {Name: "admin", Role: auth.RoleAdmin}}})
			req := httptest.NewRequest(http.MethodPost, "/api/v1/hosts/A/lost-cleanup/w/resolve", strings.NewReader(`{"providerId":"proxmox","providerHandle":"","note":"checked VM inventory"}`))
			req.Header.Set("Authorization", "Bearer admin-key")
			req.Header.Set("Content-Type", "application/json")
			rr := httptest.NewRecorder()
			svc.Handler().ServeHTTP(rr, req)
			if rr.Code != http.StatusOK || countAudit(t, st, "resolve_lost_cleanup") != 1 {
				t.Fatalf("resolution failed: %d %s", rr.Code, rr.Body.String())
			}
			if err := r.Once(ctx); err != nil {
				t.Fatal(err)
			}
			hosts, workers, err = st.PlacementSnapshot(ctx)
			if err != nil || len(hosts[0].PendingLostCleanup) != 0 || len(workers) != 0 {
				t.Fatalf("reservation reappeared: %+v %+v %v", hosts, workers, err)
			}
		})
	}
}

func TestCleanExpiredCreateFailureReleasesOnlyItsReservation(t *testing.T) {
	for _, stage := range []string{"expired", "quarantine", "overflow"} {
		t.Run(stage, func(t *testing.T) {
			ctx := t.Context()
			st, r, _, cmd := timedOutCreate(t)
			other := 1
			if stage == "overflow" {
				other = core.MaxPendingLostCleanup
			}
			if _, err := st.UpdateHost(ctx, "A", func(h *core.Host) error {
				for i := range other {
					h.AddPendingLostCleanup(core.LostWorkerCleanup{WorkerID: fmt.Sprint(i), ProviderID: h.Provider})
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if err := st.ExpireUndeliveredCreates(ctx, r.Now()); err != nil {
				t.Fatal(err)
			}
			if stage != "expired" {
				if err := r.Once(ctx); err != nil {
					t.Fatal(err)
				}
			}
			// The clock jumps ahead, and another acknowledgement clears old commands.
			clear := func(id string) {
				t.Helper()
				if err := r.Hub.Enqueue("A", agent.Command{ID: id, WorkerID: id, Type: agent.CommandInspect}); err != nil {
					t.Fatal(err)
				}
				if err := st.AckCommand(ctx, id, r.Now().AddDate(1, 0, 0)); err != nil {
					t.Fatal(err)
				}
			}
			clear("other")
			result := agent.CommandResult{WorkerID: cmd.WorkerID, CommandID: cmd.ID, OK: false}
			if err := r.Hub.HandleResult(ctx, "wrong-host", result); err == nil {
				t.Fatal("accepted mismatched command")
			}
			hosts, workers, err := st.PlacementSnapshot(ctx)
			if err != nil || scheduler.SummarizeHosts(hosts, workers)["A"].Reserved.CPUMillis != 1000 {
				t.Fatalf("missing reservation: %+v %v", workers, err)
			}
			if stage == "overflow" && (len(workers) != 1 || workers[0].State != core.WorkerCleanupPending || !hosts[0].LostCleanupFull()) {
				t.Fatal("full quarantine did not retain overflow on the worker")
			}
			for range 2 {
				if err := r.Hub.HandleResult(ctx, "A", result); err != nil {
					t.Fatal(err)
				}
			}
			if err := r.Once(ctx); err != nil {
				t.Fatal(err)
			}
			hosts, workers, err = st.PlacementSnapshot(ctx)
			if err != nil || len(workers) != 0 || len(hosts[0].PendingLostCleanup) != other || countAudit(t, st, "create_failed_without_handle") != 1 {
				t.Fatalf("failure did not release exactly once: pending=%d workers=%+v err=%v", len(hosts[0].PendingLostCleanup), workers, err)
			}
			w, err := st.GetWorker(ctx, cmd.WorkerID)
			if err != nil || w.State != core.WorkerDeleted || w.UnconfirmedCreate || w.FailureReason != "provisioning timed out" || len(r.Hub.Next("A")) != 0 {
				t.Fatalf("unexpected cleanup after clean failure: %+v err=%v", w, err)
			}
			clear("last") // Nothing is open any more.
			if _, err := st.GetCommand(ctx, cmd.ID); !errors.Is(err, store.ErrNotFound) {
				t.Fatalf("the finished create was kept: %v", err)
			}
		})
	}
}

func TestCreateExpiryBetweenResultAndAck(t *testing.T) {
	ctx := t.Context()
	st, r, svc, cmd := timedOutCreate(t)
	// The hub and the service both observed an unexpired lease. An expiry
	// pass transfers the reservation just before the hub commits the ACK.
	r.Hub.SetResultHandler(func(ctx context.Context, hostID string, result agent.CommandResult) error {
		if err := svc.HandleAgentResult(ctx, hostID, result); err != nil {
			return err
		}
		return r.Once(ctx)
	})
	if err := r.Hub.HandleResult(ctx, "A", agent.CommandResult{WorkerID: cmd.WorkerID, CommandID: cmd.ID, OK: false}); err != nil {
		t.Fatal(err)
	}
	hosts, workers, err := st.PlacementSnapshot(ctx)
	if err != nil || len(workers) != 0 || len(hosts[0].PendingLostCleanup) != 0 || countAudit(t, st, "create_failed_without_handle") != 1 {
		t.Fatalf("expiry raced past the failure: hosts=%+v workers=%+v err=%v", hosts, workers, err)
	}
}

// GitHub can report a job finished before the host reports creating its
// container. The worker must stay until that report arrives: the command of a
// deleted worker is never delivered again, so its container would remain.
func TestFinishedJobWaitsForItsCreateResult(t *testing.T) {
	for _, created := range []bool{true, false} {
		t.Run(fmt.Sprintf("created=%t", created), func(t *testing.T) {
			ctx := t.Context()
			st, r, _, cmd := timedOutCreate(t)
			w, err := st.GetWorker(ctx, "w")
			if err != nil {
				t.Fatal(err)
			}
			w.State, w.FailureReason, w.JobID, w.JobResult = core.WorkerCompleted, "", "123", "succeeded"
			if err := st.UpsertWorker(ctx, w); err != nil {
				t.Fatal(err)
			}
			for range 2 {
				if err := r.Once(ctx); err != nil {
					t.Fatal(err)
				}
			}
			if w, _ = st.GetWorker(ctx, "w"); w.State != core.WorkerCleanupPending {
				t.Fatalf("worker is %s while its create is outstanding", w.State)
			}
			res := agent.CommandResult{CommandID: cmd.ID, WorkerID: cmd.WorkerID, SafeError: "create failed"}
			if created {
				res = agent.CommandResult{CommandID: cmd.ID, WorkerID: cmd.WorkerID, OK: true, Handle: &provider.WorkerHandle{HostID: "A", ProviderID: "104"}}
			}
			if err := r.Hub.HandleResult(ctx, "A", res); err != nil {
				t.Fatal(err)
			}
			for range 2 {
				if err := r.Once(ctx); err != nil {
					t.Fatal(err)
				}
			}
			w, err = st.GetWorker(ctx, "w")
			if err != nil || w.JobResult != "succeeded" {
				t.Fatalf("job outcome lost: %+v %v", w, err)
			}
			commands := r.Hub.Next("A")
			if !created {
				if w.State != core.WorkerDeleted || len(commands) != 0 {
					t.Fatalf("worker is %s with %d commands after a failed create", w.State, len(commands))
				}
				return
			}
			if len(commands) != 1 || commands[0].Type != agent.CommandDelete || commands[0].Handle.ProviderID != "104" {
				t.Fatalf("created container is not being deleted: %+v", commands)
			}
		})
	}
}

// An online host that never reports the create must not hold a finished worker
// forever. After the host-lost threshold the existing quarantine takes over,
// and the capacity stays reserved the whole time.
func TestFinishedJobStopsWaitingForItsCreateResult(t *testing.T) {
	ctx := t.Context()
	st, r, _, _ := timedOutCreate(t)
	w, err := st.GetWorker(ctx, "w")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	w.State, w.FailureReason, w.JobID, w.JobResult, w.UpdatedAt = core.WorkerCompleted, "", "123", "succeeded", now
	if err := st.UpsertWorker(ctx, w); err != nil {
		t.Fatal(err)
	}
	check := func(at time.Duration, state core.WorkerState) {
		t.Helper()
		r.Now = func() time.Time { return now.Add(at) }
		storetest.Listened(t, st, r.Now(), at+time.Hour)
		if _, err := st.UpdateHost(ctx, "A", func(h *core.Host) error { h.LastSeenAt = r.Now(); return nil }); err != nil {
			t.Fatal(err)
		}
		if err := r.Once(ctx); err != nil {
			t.Fatal(err)
		}
		w, err := st.GetWorker(ctx, "w")
		if err != nil || w.State != state {
			t.Fatalf("at %s worker is %s, want %s (%v)", at, w.State, state, err)
		}
		hosts, workers, err := st.PlacementSnapshot(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if cpu := scheduler.SummarizeHosts(hosts, workers)["A"].Reserved.CPUMillis; cpu != 1000 {
			t.Fatalf("at %s the host reserves %d CPU, want 1000", at, cpu)
		}
	}
	check(0, core.WorkerCleanupPending)
	check(DefaultHostLostAfter-time.Minute, core.WorkerCleanupPending)
	check(DefaultHostLostAfter+time.Minute, core.WorkerDeleted)
	check(DefaultHostLostAfter+2*time.Minute, core.WorkerDeleted)
	h, err := st.GetHost(ctx, "A")
	if err != nil || h.State != core.HostOnline || len(h.PendingLostCleanup) != 1 {
		t.Fatalf("container was not quarantined: %+v %v", h, err)
	}
}
