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
