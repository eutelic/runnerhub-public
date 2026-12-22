package fleet

import (
	"strings"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/core"
)

func TestEligibleCapacityCeilingTracksFreshHostsAndSharedReservations(t *testing.T) {
	now := time.Now().UTC()
	pool := core.RunnerPool{
		ID: "pool-a", Isolation: core.IsolationContainerTrusted,
		Resources:      core.Resources{CPUMillis: 1000, MemoryBytes: 1 << 30},
		MaxConcurrency: 4,
	}
	host := core.Host{
		ID: "compute", Name: "compute", Provider: "docker",
		State: core.HostOnline, LastSeenAt: now,
		Tags:     map[string]string{"isolation.container-trusted": "true"},
		Capacity: core.Resources{CPUMillis: 3000, MemoryBytes: 4 << 30},
	}
	if got := EligibleCapacityCeiling(pool, []core.Host{host}, nil, now); got != 3 {
		t.Fatalf("advertised empty-host capacity=%d, want 3 physical slots", got)
	}
	busy := core.Worker{
		ID: "other-worker", PoolID: "pool-b", HostID: host.ID,
		State: core.WorkerBusy, Isolation: core.IsolationContainerTrusted,
		ProviderID: "docker", ProviderHandle: "docker-other",
		Resources: core.Resources{CPUMillis: 2000, MemoryBytes: 2 << 30},
	}
	if got := EligibleCapacityCeiling(pool, []core.Host{host}, []core.Worker{busy}, now); got != 1 {
		t.Fatalf("shared-host contention capacity=%d, want 1", got)
	}
	host.LastSeenAt = now.Add(-2 * time.Minute)
	if got := EligibleCapacityCeiling(pool, []core.Host{host}, nil, now); got != 0 {
		t.Fatalf("stale host advertised capacity=%d, want 0", got)
	}
	host.LastSeenAt = now
	host.State = core.HostDraining
	if got := EligibleCapacityCeiling(pool, []core.Host{host}, nil, now); got != 0 {
		t.Fatalf("draining host advertised capacity=%d, want 0", got)
	}
	host.State = core.HostOnline
	ourWorker := core.Worker{
		ID: "ours", PoolID: pool.ID, HostID: host.ID, State: core.WorkerBusy,
		ProviderID: "docker", ProviderHandle: "docker-ours",
		Isolation: core.IsolationContainerTrusted, Resources: pool.Resources,
	}
	host.LastSeenAt = now.Add(-2 * time.Minute)
	// Existing reservations are still counted when the host goes offline,
	// but the unavailable machine must not add phantom fresh capacity.
	if got := EligibleCapacityCeiling(pool, []core.Host{host}, []core.Worker{ourWorker}, now); got != 1 {
		t.Fatalf("stale host with running worker capacity=%d, want 1", got)
	}
}

func TestEligibleCapacityCeilingHonorsPoolLimitAndDinDAccounting(t *testing.T) {
	now := time.Now().UTC()
	pool := core.RunnerPool{
		ID: "dind", Isolation: core.IsolationContainerDinD,
		Resources:      core.Resources{CPUMillis: 2500, MemoryBytes: 8 << 30},
		MaxConcurrency: 4,
	}
	host := core.Host{
		ID: "compute", Name: "compute", Provider: "docker",
		State: core.HostOnline, LastSeenAt: now,
		Tags:     map[string]string{"isolation.container-dind": "true"},
		Capacity: core.Resources{CPUMillis: 10000, MemoryBytes: 32 << 30},
	}
	// Conservative non-aggregate DinD reservations count twice per worker:
	// 10 CPUs / (2 x 2.5 CPUs) = 2, not 4.
	if got := EligibleCapacityCeiling(pool, []core.Host{host}, nil, now); got != 2 {
		t.Fatalf("non-aggregate DinD capacity=%d, want 2", got)
	}
	host.Tags["feature.aggregateResourceGroups"] = "true"
	if got := EligibleCapacityCeiling(pool, []core.Host{host}, nil, now); got != 4 {
		t.Fatalf("verified aggregate DinD capacity=%d, want pool max 4", got)
	}
	pool.MaxConcurrency = 1
	if got := EligibleCapacityCeiling(pool, []core.Host{host}, nil, now); got != 1 {
		t.Fatalf("pool concurrency cap=%d, want 1", got)
	}
}

func TestEligibleCapacityCeilingPreservesStaleAndArchivedHostReservations(t *testing.T) {
	now := time.Now().UTC()
	pool := core.RunnerPool{
		ID: "pool-a", Isolation: core.IsolationContainerTrusted,
		Resources:      core.Resources{CPUMillis: 1000, MemoryBytes: 1 << 30},
		MaxConcurrency: 4,
	}
	live := core.Host{
		ID: "current-agent", Name: "current-agent", Provider: "docker",
		State: core.HostOnline, LastSeenAt: now,
		PlacementDomainID: "physical-compute",
		Tags:              map[string]string{"isolation.container-trusted": "true"},
		Capacity:          core.Resources{CPUMillis: 3000, MemoryBytes: 4 << 30},
	}
	old := live
	old.ID = "stale-agent"
	old.Name = "stale-agent"
	old.LastSeenAt = now.Add(-2 * time.Minute)

	// An existing worker belongs to a stale enrollment for the SAME
	// physical machine. Its CPU reservation must reduce current free slots.
	reserved := core.Worker{
		ID: "other-worker", PoolID: "other-pool", HostID: old.ID,
		State: core.WorkerBusy, ProviderID: "docker",
		ProviderHandle: "old-container",
		Isolation:      core.IsolationContainerTrusted,
		Resources:      core.Resources{CPUMillis: 2000, MemoryBytes: 2 << 30},
	}
	if got := EligibleCapacityCeiling(pool, []core.Host{old, live}, []core.Worker{reserved}, now); got != 1 {
		t.Fatalf("stale-alias worker reservation lost: capacity=%d, want 1", got)
	}

	// Host merge/archive must retain the old enrollment's mapping through
	// MergedIntoHostID, even though the archived host is ineligible to start.
	old.State = core.HostArchived
	old.PlacementDomainID = ""
	old.MergedIntoHostID = live.ID
	if got := EligibleCapacityCeiling(pool, []core.Host{old, live}, []core.Worker{reserved}, now); got != 1 {
		t.Fatalf("archived-alias worker reservation lost: capacity=%d, want 1", got)
	}
}

func TestPoolHealthReservationsAndAvailableSlots(t *testing.T) {
	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	pool := core.RunnerPool{
		ID: "pool", Isolation: core.IsolationContainerTrusted, MaxConcurrency: 4,
		Resources: core.Resources{CPUMillis: 1000},
	}
	host := core.Host{
		ID: "host", Name: "compute", Provider: "docker", State: core.HostOnline,
		LastSeenAt: now, Tags: map[string]string{"isolation.container-trusted": "true"},
		Capacity: core.Resources{CPUMillis: 2000},
	}
	busy := core.Worker{
		ID: "busy", PoolID: pool.ID, HostID: host.ID, State: core.WorkerBusy,
		ProviderID: "docker", ProviderHandle: "running",
		Isolation: pool.Isolation, Resources: pool.Resources,
	}

	// One busy worker always counts toward the ceiling, even when the
	// second physical slot cannot accept a new worker.
	for _, tc := range []struct {
		name       string
		offline    bool
		age        time.Duration
		second     core.WorkerState
		handle     string
		wantLimit  int
		wantReason string
	}{
		{name: "fresh just before cutoff", age: time.Minute - time.Nanosecond, wantLimit: 2},
		{name: "offline despite recent heartbeat", offline: true, wantLimit: 1, wantReason: "not online"},
		{name: "stale at cutoff", age: time.Minute, wantLimit: 1, wantReason: "no recently online hosts"},
		{name: "saturated by ready worker", second: core.WorkerReady, handle: "ready", wantLimit: 2, wantReason: "cpu exhausted"},
		{name: "cleanup holds last slot", second: core.WorkerCleanupPending, handle: "pending", wantLimit: 1, wantReason: "cpu exhausted"},
		{name: "deleting holds last slot", second: core.WorkerDeleting, handle: "deleting", wantLimit: 1, wantReason: "cpu exhausted"},
		{name: "cleanup released handle", second: core.WorkerCleanupPending, wantLimit: 2},
		{name: "deleted with old handle", second: core.WorkerDeleted, handle: "old", wantLimit: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := host
			if tc.offline {
				h.State = core.HostOffline
			}
			h.LastSeenAt = now.Add(-tc.age)
			workers := []core.Worker{busy}
			if tc.second != "" {
				second := busy
				second.ID, second.State, second.ProviderHandle = "second", tc.second, tc.handle
				workers = append(workers, second)
			}

			got := PoolHealth(pool, []core.Host{h}, workers, now)
			wantActive := 1
			if tc.second == core.WorkerReady {
				wantActive++
			}
			if got.ActiveWorkers != wantActive || got.BusyWorkers != 1 || got.CapacityLimit != tc.wantLimit {
				t.Errorf("health = %+v, want %d active, 1 busy and limit %d", got, wantActive, tc.wantLimit)
			}
			if tc.wantReason == "" {
				if !got.Healthy || got.OnlineHosts != 1 || len(got.Reasons) != 0 {
					t.Errorf("health = %+v, want one available host and no rejections", got)
				}
			} else if got.Healthy || got.OnlineHosts != 0 || len(got.Reasons) != 1 || !strings.Contains(got.Reasons[0], tc.wantReason) {
				t.Errorf("health = %+v, want no available hosts and reason containing %q", got, tc.wantReason)
			}
		})
	}
}
