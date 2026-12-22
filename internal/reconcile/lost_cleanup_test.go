package reconcile

import (
	"context"

	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/agent"
	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/provider"
	"github.com/eutelic/runnerhub/internal/scheduler"
	"github.com/eutelic/runnerhub/internal/store"
	"github.com/eutelic/runnerhub/internal/store/storetest"
)

// The release is fenced on the host still being lost: a host that reconnected
// keeps its workers, receives its new commands and gets no quarantine entry.
func TestReleaseLostHostWorkerFencesReturningHost(t *testing.T) {
	ctx := context.Background()
	st, hub, _ := newTestHub(t)
	now := time.Now().UTC()
	if err := st.UpsertHost(ctx, core.Host{ID: "A", Name: "box", Provider: "docker", State: core.HostOffline, LastSeenAt: now.Add(-3 * time.Hour)}); err != nil {
		t.Fatal(err)
	}
	if err := hub.Heartbeat(ctx, agent.Heartbeat{HostID: "A", Capabilities: provider.Capabilities{Provider: "docker"}}); err != nil {
		t.Fatal(err)
	}
	if err := hub.EnqueueWorkerCreate(ctx, core.Worker{ID: "w-new", HostID: "A", State: core.WorkerProvisioning}, provider.WorkerSpec{WorkerID: "w-new"}); err != nil {
		t.Fatal(err)
	}
	w := core.Worker{ID: "w-race", HostID: "A", ProviderID: "docker", ProviderHandle: "c1", State: core.WorkerReady}
	if err := st.UpsertWorker(ctx, w); err != nil {
		t.Fatal(err)
	}
	res, err := st.ReleaseLostHostWorker(ctx, store.LostWorkerRelease{
		Before:     w,
		LostBefore: now.Add(-DefaultHostLostAfter), Now: now,
	})
	if err != nil || res.Saved || res.CommandsExpired != 0 {
		t.Fatalf("release must refuse an online host: %+v err=%v", res, err)
	}
	if got, _ := st.GetHost(ctx, "A"); len(got.PendingLostCleanup) != 0 {
		t.Fatalf("no quarantine entry for a refused release: %+v", got.PendingLostCleanup)
	}
	if got, _ := st.GetWorker(ctx, w.ID); got.State != core.WorkerReady {
		t.Fatalf("worker must be untouched: %+v", got)
	}
	if cmds := hub.Next("A"); len(cmds) != 1 || cmds[0].WorkerID != "w-new" {
		t.Fatalf("new command on online host was expired: %+v", cmds)
	}
}

func lostHostFixture(t *testing.T, provider_, handle string) (*store.SQLite, *Reconciler, time.Time, core.RunnerPool) {
	t.Helper()
	ctx := context.Background()
	st, hub, _ := newTestHub(t)
	now := time.Now().UTC()
	capacity := core.Resources{CPUMillis: 4000, MemoryBytes: 4 << 30}
	if err := st.UpsertHost(ctx, core.Host{
		ID: "A", Name: "box", Provider: provider_, State: core.HostOffline, LastSeenAt: now.Add(-3 * time.Hour),
		Capacity: capacity, Tags: map[string]string{"isolation.container-trusted": "true"},
	}); err != nil {
		t.Fatal(err)
	}
	w := core.Worker{
		ID: "w-lost", HostID: "A", PoolID: "p", ProviderID: provider_, ProviderHandle: handle,
		State: core.WorkerBusy, Isolation: core.IsolationContainerTrusted,
		Resources: core.Resources{CPUMillis: 2000, MemoryBytes: 2 << 30}, StartedAt: now.Add(-4 * time.Hour),
	}
	if err := st.UpsertWorker(ctx, w); err != nil {
		t.Fatal(err)
	}
	if err := hub.Enqueue("A", agent.Command{ID: "c-old", Type: agent.CommandInspect, WorkerID: "w-lost"}); err != nil {
		t.Fatal(err)
	}
	pool := core.RunnerPool{ID: "p", Isolation: core.IsolationContainerTrusted, Resources: core.Resources{CPUMillis: 2000, MemoryBytes: 2 << 30}, MaxConcurrency: 4}
	storetest.Listened(t, st, now, 4*time.Hour)
	return st, &Reconciler{Store: st, Hub: hub, Now: func() time.Time { return now }}, now, pool
}

// Findings 1/2/6: release, quarantine entry and command expiry land together;
// reconnect never replays a stored handle (no delete for any provider) and the
// quarantined capacity stays reserved until an admin resolves it.
func TestLostWorkerIsQuarantinedAndNeverAutoDeletedOnReconnect(t *testing.T) {
	for _, tc := range []struct{ provider, handle string }{{"proxmox", "104"}, {"firecracker", "4242"}, {"docker", "abc123"}} {
		t.Run(tc.provider, func(t *testing.T) {
			ctx := context.Background()
			st, r, _, pool := lostHostFixture(t, tc.provider, tc.handle)
			if err := r.Once(ctx); err != nil {
				t.Fatal(err)
			}
			w, _ := st.GetWorker(ctx, "w-lost")
			if w.State != core.WorkerDeleted || w.CleanupOutcome != core.CleanupOutcomeUnverified {
				t.Fatalf("worker not released: %+v", w)
			}
			h, _ := st.GetHost(ctx, "A")
			if len(h.PendingLostCleanup) != 1 || h.PendingLostCleanup[0].WorkerID != "w-lost" ||
				h.PendingLostCleanup[0].ProviderID != tc.provider || h.PendingLostCleanup[0].ProviderHandle != tc.handle ||
				h.PendingLostCleanup[0].LostAt.IsZero() {
				t.Fatalf("quarantine entry missing or inexact: %+v", h.PendingLostCleanup)
			}
			// Repeated reconciles must not duplicate the entry.
			if err := r.Once(ctx); err != nil {
				t.Fatal(err)
			}
			if h, _ = st.GetHost(ctx, "A"); len(h.PendingLostCleanup) != 1 {
				t.Fatalf("entry duplicated: %+v", h.PendingLostCleanup)
			}

			caps := provider.Capabilities{Provider: tc.provider, Capacity: h.Capacity, IsolationModes: []core.IsolationMode{core.IsolationContainerTrusted}}
			if err := r.Hub.Heartbeat(ctx, agent.Heartbeat{HostID: "A", Capabilities: caps}); err != nil {
				t.Fatal(err)
			}
			if err := r.Once(ctx); err != nil {
				t.Fatal(err)
			}
			if cmds := r.Hub.Next("A"); len(cmds) != 0 {
				t.Fatalf("reconnect must not queue any command for a quarantined resource: %+v", cmds)
			}
			hosts, _ := st.ListHosts(ctx)
			if acc := scheduler.SummarizeHosts(hosts, nil)["A"]; acc.Reserved.CPUMillis != 2000 || acc.Reserved.MemoryBytes != 2<<30 {
				t.Fatalf("quarantined capacity must stay reserved: %+v", acc)
			}
			// 4000m host, 2000m quarantined, 2000m pool: exactly one slot remains, and
			// SelectHost and SummarizeCapacity agree.
			sum := scheduler.SummarizeCapacity(pool, hosts, nil)
			if _, err := (scheduler.Scheduler{Store: st}).SelectHost(ctx, pool); err != nil || sum.CapacityLimit != 1 {
				t.Fatalf("one slot should remain (select err=%v summary=%+v)", err, sum)
			}
		})
	}
}

// Finding 5: quarantined capacity is charged even when the host cannot be
// scheduled (offline, draining or scheduling disabled) and shares a domain.
func TestQuarantinedReservationSurvivesIneligibleHost(t *testing.T) {
	entry := core.LostWorkerCleanup{WorkerID: "w", Resources: core.Resources{CPUMillis: 3000, MemoryBytes: 3 << 30}, Isolation: core.IsolationContainerTrusted}
	live := core.Host{ID: "B", State: core.HostOnline, PlacementDomainID: "d", Capacity: core.Resources{CPUMillis: 4000, MemoryBytes: 4 << 30}}
	for name, mutate := range map[string]func(*core.Host){
		"scheduling-disabled": func(h *core.Host) { h.State = core.HostOnline; h.SchedulingDisabled = true },
		"offline":             func(h *core.Host) { h.State = core.HostOffline },
		"draining":            func(h *core.Host) { h.State = core.HostDraining },
	} {
		t.Run(name, func(t *testing.T) {
			dead := core.Host{ID: "A", PlacementDomainID: "d", Capacity: live.Capacity, PendingLostCleanup: []core.LostWorkerCleanup{entry}}
			mutate(&dead)
			acc := scheduler.SummarizeHosts([]core.Host{dead, live}, nil)["B"]
			if acc.Reserved.CPUMillis != 3000 {
				t.Fatalf("shared-domain reservation vanished: %+v", acc)
			}
		})
	}
}

// Archived identities carry no reservation.
func TestArchivedHostQuarantineDoesNotReserve(t *testing.T) {
	entry := core.LostWorkerCleanup{WorkerID: "w", Resources: core.Resources{CPUMillis: 3000, MemoryBytes: 3 << 30}}
	live := core.Host{ID: "B", State: core.HostOnline, PlacementDomainID: "d", Capacity: core.Resources{CPUMillis: 4000, MemoryBytes: 4 << 30}}
	gone := core.Host{ID: "A", State: core.HostArchived, PlacementDomainID: "d", PendingLostCleanup: []core.LostWorkerCleanup{entry}}
	if acc := scheduler.SummarizeHosts([]core.Host{gone, live}, nil)["B"]; acc.Reserved.CPUMillis != 0 {
		t.Fatalf("archived host reserved capacity: %+v", acc)
	}
}

// A stale host snapshot written by a heartbeat/enrollment path must not erase
// the quarantine.
func TestStaleHostUpsertPreservesQuarantine(t *testing.T) {
	ctx := context.Background()
	st, r, _, _ := lostHostFixture(t, "proxmox", "104")
	stale, _ := st.GetHost(ctx, "A")
	if err := r.Once(ctx); err != nil {
		t.Fatal(err)
	}
	stale.State = core.HostOnline
	if err := st.UpsertHost(ctx, stale); err != nil {
		t.Fatal(err)
	}
	if h, _ := st.GetHost(ctx, "A"); len(h.PendingLostCleanup) != 1 {
		t.Fatalf("stale upsert dropped the quarantine: %+v", h.PendingLostCleanup)
	}
}

func TestReleaseWithoutAtomicStoreFailsClosed(t *testing.T) {
	ctx := context.Background()
	st, r, _, _ := lostHostFixture(t, "docker", "x")
	r.Store = struct{ store.Store }{st}
	if err := r.Once(ctx); err != nil {
		t.Log(err) // Once logs the release error; it must not have mutated anything.
	}
	if w, _ := st.GetWorker(ctx, "w-lost"); w.State != core.WorkerBusy {
		t.Fatalf("worker mutated without an atomic store: %+v", w)
	}
}
