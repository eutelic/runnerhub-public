package reconcile

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/agent"
	"github.com/eutelic/runnerhub/internal/agenthub"
	"github.com/eutelic/runnerhub/internal/api"
	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/provider"
	"github.com/eutelic/runnerhub/internal/scheduler"
	"github.com/eutelic/runnerhub/internal/store"
	"github.com/eutelic/runnerhub/internal/store/storetest"
)

// Pause a real callback just after cleanup_pending commits. It will resume
// with a snapshot taken before the competing transaction.
func TestDelayedCleanupCannotQueueStaleDelete(t *testing.T) {
	for _, change := range []string{"lost host", "failed delete", "replacement handle", "quarantined handle"} {
		t.Run(change, func(t *testing.T) {
			ctx := t.Context()
			st, r, _, _ := lostHostFixture(t, "proxmox", "104")
			if err := st.AckCommand(ctx, "c-old", time.Now()); err != nil {
				t.Fatal(err)
			}
			hook := &provisioningTimeoutCASStore{Store: st}
			paused := false
			hook.afterCAS = func(ctx context.Context) error {
				w, err := st.GetWorker(ctx, "w-lost")
				if err != nil || w.State != core.WorkerCleanupPending {
					return err
				}
				paused = true
				switch change {
				case "lost host":
					return r.Once(ctx)
				case "failed delete":
					// A second controller got there first and the provider
					// already rejected its delete.
					if err := r.Hub.Enqueue(w.HostID, agent.Command{Type: agent.CommandDelete, WorkerID: w.ID, Provider: w.ProviderID,
						Handle: &provider.WorkerHandle{HostID: w.HostID, ProviderID: w.ProviderHandle}}); err != nil {
						return err
					}
					cmds := r.Hub.Next(w.HostID)
					if len(cmds) != 1 {
						t.Fatalf("expected first delete: %+v", cmds)
					}
					return r.Hub.HandleResult(ctx, w.HostID, agent.CommandResult{CommandID: cmds[0].ID, WorkerID: w.ID, SafeError: "busy"})
				case "replacement handle":
					w.ProviderHandle = "105"
					return st.UpsertWorker(ctx, w)
				default:
					_, err := st.UpdateHost(ctx, w.HostID, func(h *core.Host) error {
						h.AddPendingLostCleanup(core.LostWorkerCleanup{WorkerID: "prior", ProviderID: w.ProviderID, ProviderHandle: w.ProviderHandle})
						return nil
					})
					return err
				}
			}
			// The hub must get the real insertion result even through a
			// wrapper that only embeds the store interface.
			hub, err := agenthub.New(hook, "1234567890123456", "12345678901234567890123456789012")
			if err != nil {
				t.Fatal(err)
			}
			svc := &api.Service{Store: hook, Hub: hub}
			if err := svc.HandleAgentResult(ctx, "A", agent.CommandResult{WorkerID: "w-lost", OK: true, State: &provider.WorkerState{State: core.WorkerCompleted}}); err != nil {
				t.Fatal(err)
			}
			if !paused {
				t.Fatal("cleanup callback did not reach the interleaving")
			}
			w, _ := st.GetWorker(ctx, "w-lost")
			h, _ := st.GetHost(ctx, "A")
			if change == "lost host" && (w.State != core.WorkerDeleted || len(h.PendingLostCleanup) != 1 || h.PendingLostCleanup[0].ProviderHandle != "104") {
				t.Fatalf("missing quarantine: %+v %+v", w, h)
			}
			if change == "failed delete" && (w.CleanupRetry == nil || w.CleanupRetry.NextAttemptAt.Sub(w.UpdatedAt) != 30*time.Second) {
				t.Fatalf("retry not persisted: %+v", w)
			}
			if err := r.Hub.Heartbeat(ctx, agent.Heartbeat{HostID: "A", Capabilities: provider.Capabilities{Provider: "proxmox"}}); err != nil {
				t.Fatal(err)
			}
			if got := r.Hub.Next("A"); len(got) > 0 || countAudit(t, st, "cleanup_worker") != 0 {
				t.Fatalf("stale callback queued or audited a delete: %+v", got)
			}
		})
	}
}

// Reproduce the old split read by moving the reservation after the host
// read. A combined snapshot must account for it on either side of release.
type releaseDuringPlacement struct {
	*reconnectHookStore
}

func (s releaseDuringPlacement) PlacementSnapshot(ctx context.Context) ([]core.Host, []core.Worker, error) {
	hosts, workers, err := s.SQLite.PlacementSnapshot(ctx)
	if s.onListHosts != nil {
		hook := s.onListHosts
		s.onListHosts = nil
		hook()
	}
	return hosts, workers, err
}

func TestSharedDomainNeverLosesReservationDuringRelease(t *testing.T) {
	ctx := t.Context()
	st, r, now, pool := lostHostFixture(t, "docker", "c1")
	if _, err := st.UpdateHost(ctx, "A", func(h *core.Host) error { h.PlacementDomainID = "shared"; return nil }); err != nil {
		t.Fatal(err)
	}
	b := core.Host{ID: "B", Provider: "docker", State: core.HostOnline, LastSeenAt: now, PlacementDomainID: "shared", Capacity: pool.Resources}
	if err := st.UpsertHost(ctx, b); err != nil {
		t.Fatal(err)
	}
	hooked := releaseDuringPlacement{&reconnectHookStore{SQLite: st, onListHosts: func() {
		if err := r.Once(ctx); err != nil {
			t.Fatal(err)
		}
	}}}
	s := scheduler.Scheduler{Store: hooked}
	for range 2 {
		if d, err := s.SelectHost(ctx, pool); !errors.Is(err, scheduler.ErrNoCapacity) {
			t.Fatalf("admitted sibling in full domain: %+v err=%v", d, err)
		}
	}
	h, _ := st.GetHost(ctx, "A")
	if len(h.PendingLostCleanup) != 1 {
		t.Fatalf("release did not commit: %+v", h)
	}
	if _, err := st.ResolveLostCleanup(ctx, store.LostCleanupResolution{HostID: "A", WorkerID: "w-lost", ProviderID: "docker", ProviderHandle: "c1", Actor: "admin", Note: "removed"}); err != nil {
		t.Fatal(err)
	}
	if d, err := s.SelectHost(ctx, pool); err != nil || d.Host.ID != "B" {
		t.Fatalf("expected B after resolution: %+v err=%v", d, err)
	}
}

func TestAttemptedCreatesRemainReservedAndQuarantinedWithoutResult(t *testing.T) {
	for _, providerID := range []string{"docker", "proxmox"} {
		for _, timeoutFirst := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/timeoutFirst=%t", providerID, timeoutFirst), func(t *testing.T) {
				ctx := t.Context()
				st, hub, _ := newTestHub(t)
				now := time.Now().UTC()
				h := core.Host{ID: "A", Provider: providerID, State: core.HostOffline, LastSeenAt: now}
				if err := st.UpsertHost(ctx, h); err != nil {
					t.Fatal(err)
				}
				var commands []agent.Command
				// Expiring one worker must not erase the attempted-create
				// evidence for the next one.
				for _, id := range []string{"w1", "w2"} {
					w := core.Worker{ID: id, HostID: h.ID, ProviderID: providerID, State: core.WorkerProvisioning, UpdatedAt: now, Resources: core.Resources{CPUMillis: 1000}}
					if err := hub.EnqueueWorkerCreate(ctx, w, provider.WorkerSpec{WorkerID: id}); err != nil {
						t.Fatal(err)
					}
					leased := hub.Next(h.ID)
					if len(leased) != 1 || leased[0].Type != agent.CommandCreate {
						t.Fatalf("create not leased: %+v", leased)
					}
					commands = append(commands, leased[0])
				}
				r := &Reconciler{Store: st, Hub: hub, Now: func() time.Time { return now }}
				if timeoutFirst {
					now = now.Add(11 * time.Minute)
					storetest.Listened(t, st, now, time.Hour)
					// Fail provisioning, logically delete, then let the lease
					// grace period sweep scrub the secret before host loss.
					for range 3 {
						if err := r.Once(ctx); err != nil {
							t.Fatal(err)
						}
					}
					if w, _ := st.GetWorker(ctx, "w1"); w.State != core.WorkerDeleted || !w.UnconfirmedCreate {
						t.Fatalf("timeout did not delete: %+v", w)
					}
					hosts, workers, err := st.PlacementSnapshot(ctx)
					if err != nil || scheduler.SummarizeHosts(hosts, workers)["A"].Reserved.CPUMillis != 2000 {
						t.Fatalf("missing reservation before threshold: %+v err=%v", workers, err)
					}
				}
				now = now.Add(DefaultHostLostAfter)
				storetest.Listened(t, st, now, 4*time.Hour)
				for range 2 {
					if err := r.Once(ctx); err != nil {
						t.Fatal(err)
					}
				}
				h, _ = st.GetHost(ctx, h.ID)
				if len(h.PendingLostCleanup) != 2 || scheduler.SummarizeHosts([]core.Host{h}, nil)["A"].Reserved.CPUMillis != 2000 {
					t.Fatalf("lost create reservations: %+v", h)
				}
				for _, cmd := range commands {
					rec, err := st.GetCommand(ctx, cmd.ID)
					if err != nil || !rec.Expired || rec.AckedAt.IsZero() || !rec.LeaseUntil.IsZero() || rec.Command.Spec != nil {
						t.Fatalf("attempted create not expired: %+v err=%v", rec, err)
					}
					// A result already in flight must not reopen cleanup after
					// the loss fence, even for a genuinely expired command.
					if err := hub.HandleResult(ctx, h.ID, agent.CommandResult{CommandID: cmd.ID, WorkerID: cmd.WorkerID, OK: true, Handle: &provider.WorkerHandle{HostID: h.ID, ProviderID: "104"}}); err != nil {
						t.Fatal(err)
					}
					if cmds := hub.Next(h.ID); len(cmds) != 0 {
						t.Fatalf("replayed late create after loss: %+v", cmds)
					}
					w, _ := st.GetWorker(ctx, cmd.WorkerID)
					if w.State != core.WorkerDeleted || w.UnconfirmedCreate || w.HostLostAt.IsZero() || w.CleanupOutcome != core.CleanupOutcomeUnverified {
						t.Fatalf("worker not marked lost: %+v", w)
					}
					if _, err := st.ResolveLostCleanup(ctx, store.LostCleanupResolution{HostID: h.ID, WorkerID: w.ID, ProviderID: providerID, ProviderHandle: "", Actor: "admin", Note: "checked inventory"}); err != nil {
						t.Fatal(err)
					}
				}
				if _, err := st.ArchiveHost(ctx, h.ID, "", now); err != nil {
					t.Fatalf("create still blocks archive: %v", err)
				}
			})
		}
	}
}

func TestFullQuarantineBlocksAdmissionAndRetainsOverflow(t *testing.T) {
	ctx := t.Context()
	st, r, _, pool := lostHostFixture(t, "proxmox", "104")
	if _, err := st.UpdateHost(ctx, "A", func(h *core.Host) error {
		for i := range core.MaxPendingLostCleanup {
			h.AddPendingLostCleanup(core.LostWorkerCleanup{WorkerID: fmt.Sprint(i), ProviderID: h.Provider})
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := r.Once(ctx); err != nil {
		t.Fatal(err)
	}
	h, _ := st.GetHost(ctx, "A")
	w, _ := st.GetWorker(ctx, "w-lost")
	if len(h.PendingLostCleanup) != core.MaxPendingLostCleanup || w.HostLostAt.IsZero() || w.ProviderHandle != "104" || !scheduler.OccupiesHostResources(w) {
		t.Fatalf("overflow reservation lost: entries=%d worker=%+v", len(h.PendingLostCleanup), w)
	}
	caps := provider.Capabilities{Provider: h.Provider, Capacity: h.Capacity, IsolationModes: []core.IsolationMode{pool.Isolation}}
	if err := r.Hub.Heartbeat(ctx, agent.Heartbeat{HostID: h.ID, Capabilities: caps}); err != nil {
		t.Fatal(err)
	}
	if err := r.Once(ctx); err != nil {
		t.Fatal(err)
	}
	if cmds := r.Hub.Next(h.ID); len(cmds) > 0 {
		t.Fatalf("replayed command for unverified resource: %+v", cmds)
	}
	hosts, workers, err := st.PlacementSnapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if sum := scheduler.SummarizeCapacity(pool, hosts, workers); sum.AdditionalWorkers != 0 {
		t.Fatalf("full quarantine advertised capacity: %+v", sum)
	}
	if _, err := (scheduler.Scheduler{Store: st}).SelectHost(ctx, pool); !errors.Is(err, scheduler.ErrNoCapacity) {
		t.Fatalf("full quarantine was schedulable: %v", err)
	}
	if _, err := st.ResolveLostCleanup(ctx, store.LostCleanupResolution{HostID: h.ID, WorkerID: "0", ProviderID: h.Provider, Actor: "admin", Note: "removed"}); err != nil {
		t.Fatal(err)
	}
	if err := r.Once(ctx); err != nil {
		t.Fatal(err)
	}
	h, _ = st.GetHost(ctx, h.ID)
	w, _ = st.GetWorker(ctx, w.ID)
	if w.State != core.WorkerDeleted || len(h.PendingLostCleanup) != core.MaxPendingLostCleanup || h.PendingLostCleanup[len(h.PendingLostCleanup)-1].ProviderHandle != "104" {
		t.Fatalf("overflow did not move into quarantine: entries=%d worker=%+v", len(h.PendingLostCleanup), w)
	}
}
