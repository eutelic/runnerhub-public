package fleet

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/scheduler"
	"github.com/eutelic/runnerhub/internal/store"
)

func TestPoolHealthSurfacesCapacityDimension(t *testing.T) {
	now := time.Now().UTC()
	pool := core.RunnerPool{
		ID:             "pool",
		Isolation:      core.IsolationContainerDinD,
		Resources:      core.Resources{CPUMillis: 2500, MemoryBytes: 8 << 30, DiskBytes: 20 << 30},
		MaxConcurrency: 2,
	}
	hosts := []core.Host{{
		ID: "host", Name: "truenas-docker", Provider: "docker", State: core.HostOnline,
		LastSeenAt: now,
		Tags:       map[string]string{"isolation.container-dind": "true"},
		Capacity:   core.Resources{CPUMillis: 6000, MemoryBytes: 16 << 30, DiskBytes: 30 << 30},
	}}
	workers := []core.Worker{{
		ID: "existing", HostID: "host", PoolID: "other", State: core.WorkerBusy,
		ProviderID: "docker", ProviderHandle: "container-existing",
		Isolation: core.IsolationContainerDinD,
		Resources: core.Resources{CPUMillis: 2500, MemoryBytes: 8 << 30, DiskBytes: 20 << 30},
	}}

	health := PoolHealth(pool, hosts, workers, now)
	if health.Healthy {
		t.Fatalf("health unexpectedly healthy: %+v", health)
	}
	reason := strings.Join(health.Reasons, " ")
	if !strings.Contains(reason, "disk exhausted") {
		t.Fatalf("health reasons=%q, want disk exhaustion detail", reason)
	}
}

func TestPoolHealthDoesNotTreatTrustedTmpfsAsHostDisk(t *testing.T) {
	now := time.Now().UTC()
	pool := core.RunnerPool{
		ID: "pool", Isolation: core.IsolationContainerTrusted,
		Resources:      core.Resources{CPUMillis: 2500, MemoryBytes: 8 << 30, DiskBytes: 20 << 30},
		MaxConcurrency: 2,
	}
	hosts := []core.Host{{
		ID: "host", Name: "truenas-docker", Provider: "docker", State: core.HostOnline,
		LastSeenAt: now,
		Tags:       map[string]string{"isolation.container-trusted": "true"},
		Capacity:   core.Resources{CPUMillis: 6000, MemoryBytes: 20 << 30, DiskBytes: 25 << 30},
	}}
	workers := []core.Worker{{
		ID: "existing", HostID: "host", PoolID: "other", State: core.WorkerBusy,
		ProviderID: "docker", ProviderHandle: "container-existing",
		Isolation: core.IsolationContainerTrusted,
		Resources: core.Resources{CPUMillis: 2500, MemoryBytes: 8 << 30, DiskBytes: 20 << 30},
	}}
	health := PoolHealth(pool, hosts, workers, now)
	if !health.Healthy {
		t.Fatalf("trusted tmpfs workdir incorrectly made pool unhealthy: %+v", health)
	}
}

func TestPoolHealthSharedAliasMatchesPlacement(t *testing.T) {
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	pool := core.RunnerPool{
		ID: "pool", Isolation: core.IsolationContainerDinD, MaxConcurrency: 4,
		Resources: core.Resources{DiskBytes: 20 << 30},
	}
	live := core.Host{
		ID: "live", Name: "live", Provider: "docker", State: core.HostOnline,
		LastSeenAt: now, PlacementDomainID: "machine",
		Tags:     map[string]string{"isolation.container-dind": "true"},
		Capacity: core.Resources{DiskBytes: 50 << 30},
	}
	for _, tc := range []struct {
		name      string
		disabled  bool
		stale     bool
		reserved  int64
		wantSlots int
	}{
		{name: "disabled alias", disabled: true, wantSlots: 2},
		{name: "stale alias at cutoff", stale: true, wantSlots: 2},
		{name: "disabled alias with reservation", disabled: true, reserved: 35 << 30},
		{name: "stale alias with reservation", stale: true, reserved: 35 << 30},
		{name: "fresh enabled alias still caps capacity"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			alias := live
			alias.ID, alias.Name = "alias", "alias"
			alias.Capacity.DiskBytes = 10 << 30
			alias.SchedulingDisabled = tc.disabled
			if tc.stale {
				alias.LastSeenAt = now.Add(-time.Minute)
			}
			var workers []core.Worker
			if tc.reserved > 0 {
				workers = []core.Worker{{
					ID: "existing", HostID: alias.ID, PoolID: "other",
					State: core.WorkerBusy, ProviderID: "docker", ProviderHandle: "existing-container",
					Isolation: pool.Isolation, Resources: core.Resources{DiskBytes: tc.reserved},
				}}
			}

			health := PoolHealth(pool, []core.Host{alias, live}, workers, now)
			if tc.stale {
				alias.State = core.HostOffline
			}
			// The scheduler consumes host state from the store. Model the
			// heartbeat cutoff independently of the health calculation.
			ctx := t.Context()
			st, err := store.OpenSQLite(":memory:")
			if err != nil {
				t.Fatal(err)
			}
			defer st.Close()
			for _, host := range []core.Host{alias, live} {
				if err := st.UpsertHost(ctx, host); err != nil {
					t.Fatal(err)
				}
			}
			for _, worker := range workers {
				if err := st.UpsertWorker(ctx, worker); err != nil {
					t.Fatal(err)
				}
			}
			admitted, err := (scheduler.Scheduler{Store: st}).SelectHost(ctx, pool)
			if err != nil && !errors.Is(err, scheduler.ErrNoCapacity) {
				t.Fatal(err)
			}
			if health.Healthy != (err == nil) || (err == nil && admitted.Host.ID != live.ID) {
				t.Errorf("health %+v disagrees with admission to the live host: %+v, %v", health, admitted, err)
			}
			if health.Healthy != (tc.wantSlots > 0) || health.CapacityLimit != tc.wantSlots {
				t.Errorf("health = %+v, want healthy=%t and capacity=%d", health, tc.wantSlots > 0, tc.wantSlots)
			}
		})
	}
}

func TestPoolHealthDistinguishesLostWorkerReservations(t *testing.T) {
	now := time.Now().UTC()
	host := core.Host{ID: "agent", Provider: "docker", State: core.HostOnline, LastSeenAt: now,
		Capacity: core.Resources{CPUMillis: 4000}, PlacementDomainID: "shared"}
	other := core.Host{ID: "alias", State: core.HostOffline, PlacementDomainID: "shared",
		PendingLostCleanup: []core.LostWorkerCleanup{{WorkerID: "lost", Resources: core.Resources{CPUMillis: 2000}}}}
	busy := core.Worker{HostID: "agent", State: core.WorkerBusy, Resources: core.Resources{CPUMillis: 1000}}
	for _, tc := range []struct {
		cpu  int64
		want string
	}{
		{1000, ""}, {2000, "full"}, {3000, "lost-worker"}, {5000, "too-large"},
	} {
		pool := core.RunnerPool{ID: "pool", Isolation: core.IsolationContainerTrusted, Resources: core.Resources{CPUMillis: tc.cpu}}
		h := PoolHealth(pool, []core.Host{host, other}, []core.Worker{busy}, now)
		if h.HostBlocker != tc.want {
			t.Errorf("request %d: got %+v, want %q", tc.cpu, h, tc.want)
		}
	}
}

// The pool still lists the workers of a host that is gone, so the blocker must
// not depend on the pool's limit or on unrelated hosts.
func TestHostBlockerNamesWhyTheMatchingHostIsClosed(t *testing.T) {
	now := time.Now()
	pool := core.RunnerPool{ID: "pool", MaxConcurrency: 1, Isolation: core.IsolationContainerTrusted,
		HostSelector: map[string]string{"gpu": "yes"}, Resources: core.Resources{CPUMillis: 1000}}
	other := core.Host{ID: "other", State: core.HostOnline, LastSeenAt: now, Capacity: core.Resources{CPUMillis: 8000}}
	full := make([]core.LostWorkerCleanup, core.MaxPendingLostCleanup)
	for want, change := range map[string]func(*core.Host){
		"":         func(*core.Host) {},
		"offline":  func(h *core.Host) { h.LastSeenAt = now.Add(-time.Hour) },
		"sleeping": func(h *core.Host) { h.State, h.Sleep = core.HostOffline, &core.SleepRequest{} },
		"draining": func(h *core.Host) { h.State = core.HostDraining },
		"disabled": func(h *core.Host) { h.SchedulingDisabled = true },
		"scheduled": func(h *core.Host) {
			h.Unavailable = &core.HostUnavailability{Kind: core.UnavailableSchedule, Reason: "outside its schedule"}
		},
		"cleanup-full":   func(h *core.Host) { h.PendingLostCleanup = full },
		"incompatible":   func(h *core.Host) { delete(h.Tags, "gpu") },
		"runner-refused": nil,
	} {
		host := core.Host{ID: "gpu", State: core.HostOnline, LastSeenAt: now, Provider: "docker",
			Tags: map[string]string{"gpu": "yes", "isolation.container-trusted": "true"}, Capacity: core.Resources{CPUMillis: 4000}}
		if change != nil {
			change(&host)
		}
		busy := core.Worker{PoolID: "pool", HostID: "gpu", State: core.WorkerBusy, Resources: pool.Resources}
		h := PoolHealth(pool, []core.Host{other, host}, []core.Worker{busy}, now)
		if change == nil {
			h.ApplyRunnerRefusal(core.RunnerRefusal{Version: "2.337.0", Refused: 100, LastAt: now}, now)
		}
		if h.HostBlocker != want {
			t.Errorf("blocker %q, want %q (%v)", h.HostBlocker, want, h.Reasons)
		}
	}
	// A host closed on purpose does not hide that the working one is down.
	host := core.Host{State: core.HostOnline, LastSeenAt: now, Provider: "docker",
		Tags: map[string]string{"gpu": "yes", "isolation.container-trusted": "true"}, Capacity: core.Resources{CPUMillis: 4000}}
	crashed, disabled, draining, held := host, host, host, host
	crashed.LastSeenAt = now.Add(-time.Hour)
	disabled.SchedulingDisabled = true
	draining.State = core.HostDraining
	held.HeldRunners = map[core.IsolationMode]string{pool.Isolation: "GitHub refuses this runner"}
	for want, hosts := range map[string][]core.Host{
		"offline":        {disabled, draining, held, crashed},
		"runner-refused": {disabled, draining, held},
		"draining":       {disabled, draining},
	} {
		if h := PoolHealth(pool, hosts, nil, now); h.HostBlocker != want {
			t.Errorf("several hosts: blocker %q, want %q", h.HostBlocker, want)
		}
	} // While another host works, a failing one is named but the pool is healthy.
	failing, working := host, host
	failing.Name = "failing"
	failing.RunnerStartRetries = map[core.RunnerStartKey]time.Time{{PoolID: pool.ID, Image: "runner:1", Isolation: pool.Isolation}: now}
	starts := pool
	starts.Image = "runner:1"
	if h := PoolHealth(starts, []core.Host{failing, working}, nil, now); !h.Healthy || len(h.HostNotes) != 1 || !strings.HasPrefix(h.HostNotes[0], "failing: Runners keep failing") {
		t.Errorf("one failing host: %+v", h)
	}
	failing.SchedulingDisabled = true
	if h := PoolHealth(starts, []core.Host{failing, working}, nil, now); len(h.HostNotes) != 0 {
		t.Errorf("a disabled host promises a retry: %v", h.HostNotes)
	}
	failing.SchedulingDisabled = false
	if h := PoolHealth(starts, []core.Host{failing}, nil, now); h.Healthy || h.HostBlocker != "runner-start-retry" || len(h.HostNotes) != 0 {
		t.Errorf("only a failing host: %+v", h)
	}

	if h := PoolHealth(pool, nil, nil, now); h.HostBlocker != "no-hosts" {
		t.Errorf("no hosts: %q", h.HostBlocker)
	}
}
