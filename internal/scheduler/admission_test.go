package scheduler

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/store"
)

func TestFairAdmissionPlacement(t *testing.T) {
	now := time.Now()
	host := core.Host{
		ID: "primary", Name: "primary", Provider: "docker", State: core.HostOnline,
		Tags:     map[string]string{"isolation.container-trusted": "true", "zone": "primary"},
		Capacity: core.Resources{CPUMillis: 2000, MemoryBytes: 2 << 30}, LastSeenAt: now,
		Priority: 10,
	}
	alternate := host
	alternate.ID, alternate.Name, alternate.Priority = "alternate", "alternate", 0
	alternate.Tags = map[string]string{"isolation.container-trusted": "true", "zone": "alternate"}
	alias := alternate
	alias.PlacementDomainID = "shared"
	shared := host
	shared.PlacementDomainID = alias.PlacementDomainID
	small := testPool()
	small.ID = "small"
	large := small
	large.ID, large.Resources.CPUMillis = "large", 2000
	oversized := large
	oversized.Resources.MemoryBytes = 4 << 30
	full := large
	full.MaxConcurrency = 1
	constrained := small
	constrained.HostSelector = map[string]string{"zone": "primary"}
	primaryOnly := large
	primaryOnly.HostSelector = constrained.HostSelector
	unlimited := small
	unlimited.MaxConcurrency = 0
	unreachable := large
	unreachable.HostSelector = map[string]string{"zone": "missing"}
	memoryOnly := small
	memoryOnly.Resources = core.Resources{MemoryBytes: 1 << 30}
	cpuOnly := large
	cpuOnly.Resources = core.Resources{CPUMillis: 2000}
	partial := core.Worker{ID: "occupant", PoolID: "other", HostID: host.ID, State: core.WorkerBusy, Resources: small.Resources}
	activeElsewhere := partial
	activeElsewhere.PoolID, activeElsewhere.HostID = full.ID, "elsewhere"
	cleaning := partial
	cleaning.HostID, cleaning.State, cleaning.ProviderHandle = alias.ID, core.WorkerCleanupPending, "still-present"
	island := alternate
	island.ID, island.Name = "island", "island"
	island.Tags = map[string]string{"isolation.container-trusted": "true", "zone": "island"}
	islandPool := large
	islandPool.ID = "island-pool"
	islandPool.HostSelector = map[string]string{"zone": "island"}
	flexible := large
	flexible.HostSelector = map[string]string{}
	first := flexible
	first.ID = "first"
	roomy := alternate
	roomy.Capacity.CPUMillis = 3000
	alternateOnly := small
	alternateOnly.HostSelector = map[string]string{"zone": "alternate"}
	islandOccupant := partial
	islandOccupant.HostID = island.ID
	stale := alternate
	stale.LastSeenAt = now.Add(-time.Minute)

	cases := []struct {
		name        string
		pool, other core.RunnerPool
		extra       *core.RunnerPool
		hosts       []core.Host
		workers     []core.Worker
		age         time.Duration
		wantHost    string
		wantReason  string
	}{
		{name: "single fitting turn", pool: small, other: large, wantReason: "older pool's admission turn"},
		{name: "another slot fits too", pool: small, other: small, wantHost: host.ID},
		{name: "young heavyweight backfill", pool: small, other: large, workers: []core.Worker{partial}, age: admissionAge - time.Nanosecond, wantHost: host.ID},
		{name: "age boundary stops replenishment", pool: small, other: large, workers: []core.Worker{partial}, age: admissionAge, wantReason: "accumulate capacity"},
		{name: "aged infeasible footprint", pool: small, other: oversized, age: admissionAge, wantHost: host.ID},
		{name: "aged unmet selector", pool: small, other: unreachable, age: admissionAge, wantHost: host.ID},
		{name: "aged can borrow unrelated resource", pool: memoryOnly, other: cpuOnly, workers: []core.Worker{partial}, age: admissionAge, wantHost: host.ID},
		{name: "select unclaimed alternate when older pool requires primary", pool: small, other: primaryOnly, hosts: []core.Host{host, alternate}, wantHost: alternate.ID},
		{name: "prefer higher priority when older pool is flexible", pool: small, other: large, hosts: []core.Host{host, alternate}, wantHost: host.ID},
		{name: "zero means unlimited pool concurrency", pool: unlimited, other: oversized, wantHost: host.ID},
		{name: "move older flexible claim to alternate", pool: constrained, other: large, hosts: []core.Host{host, alternate}, wantHost: host.ID},
		{name: "unrelated aged claim permits alternate placement", pool: constrained, other: flexible, extra: &islandPool, hosts: []core.Host{host, alternate, island}, workers: []core.Worker{islandOccupant}, wantHost: host.ID},
		// The first pool can move to the alternate, so primary-only demand
		// has a turn even before it ages. A third pool cannot take its escape route.
		{name: "preserve alternate for older flexible pool", pool: alternateOnly, other: primaryOnly, extra: &first, hosts: []core.Host{host, alternate}, age: time.Second, wantReason: "older pool's admission turn"},
		{name: "preserve alternate at age boundary", pool: alternateOnly, other: primaryOnly, extra: &first, hosts: []core.Host{host, alternate}, age: admissionAge, wantReason: "older pool's admission turn"},
		{name: "use spare capacity after moving flexible claim", pool: alternateOnly, other: primaryOnly, extra: &first, hosts: []core.Host{host, roomy}, age: admissionAge, wantHost: roomy.ID},
		{name: "aged primary claim protects alternate alias during cleanup", pool: alternateOnly, other: primaryOnly, hosts: []core.Host{shared, alias}, workers: []core.Worker{cleaning}, age: admissionAge, wantReason: "accumulate capacity"},
		{name: "stale host cannot take another claim", pool: constrained, other: large, hosts: []core.Host{host, stale}, wantReason: "older pool's admission turn"},
		{name: "pool at limit cannot hold a claim", pool: small, other: full, workers: []core.Worker{activeElsewhere}, age: admissionAge, wantHost: host.ID},
		{name: "request still respects its pool limit", pool: full, other: small, workers: []core.Worker{activeElsewhere}, wantReason: "pool concurrency exhausted"},
		{name: "aliases share one admission budget", pool: small, other: large, hosts: []core.Host{shared, alias}, wantReason: "older pool's admission turn"},
		{name: "alias cleanup still holds resources", pool: large, other: small, hosts: []core.Host{shared, alias}, workers: []core.Worker{cleaning}, wantReason: "cpu exhausted"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			st, err := store.OpenSQLite(":memory:")
			if err != nil {
				t.Fatal(err)
			}
			defer st.Close()
			if tc.hosts == nil {
				tc.hosts = []core.Host{host}
			}
			for _, h := range tc.hosts {
				if err := st.UpsertHost(ctx, h); err != nil {
					t.Fatal(err)
				}
			}
			for _, w := range tc.workers {
				if err := st.UpsertWorker(ctx, w); err != nil {
					t.Fatal(err)
				}
			}
			if tc.other.ID == tc.pool.ID {
				tc.other.ID = "another"
			}
			if err := st.UpsertPool(ctx, tc.other); err != nil {
				t.Fatal(err)
			}
			demand := map[string]AdmissionDemand{
				tc.other.ID: {WaitingSince: now.Add(-tc.age), Target: 5},
				tc.pool.ID:  {WaitingSince: now, Target: 5},
			}
			if tc.extra != nil {
				if err := st.UpsertPool(ctx, *tc.extra); err != nil {
					t.Fatal(err)
				}
				demand[tc.extra.ID] = AdmissionDemand{WaitingSince: now.Add(-admissionAge), Target: 5}
			}
			got, err := (Scheduler{Store: st}).SelectAdmissionHost(ctx, tc.pool, demand, true, now)
			if tc.wantReason != "" {
				if !errors.Is(err, ErrNoCapacity) || !strings.Contains(err.Error(), tc.wantReason) {
					t.Fatalf("decision=%+v error=%v, want %q", got, err, tc.wantReason)
				}
				return
			}
			if err != nil || got.Host.ID != tc.wantHost {
				t.Fatalf("decision=%+v error=%v, want host %s", got, err, tc.wantHost)
			}
		})
	}
}

func TestFairAdmissionAlternatesSaturatedPools(t *testing.T) {
	ctx := context.Background()
	st, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	now := time.Now()
	host := core.Host{ID: "h", Name: "h", State: core.HostOnline, Provider: "docker", LastSeenAt: now,
		Tags: map[string]string{"isolation.container-trusted": "true"}, Capacity: testPool().Resources}
	if err := st.UpsertHost(ctx, host); err != nil {
		t.Fatal(err)
	}
	order := []string{"a", "b", "c"}
	pools := make(map[string]core.RunnerPool)
	demand := make(map[string]AdmissionDemand)
	for _, id := range order {
		pool := testPool()
		pool.ID = id
		pools[id] = pool
		if err := st.UpsertPool(ctx, pool); err != nil {
			t.Fatal(err)
		}
		demand[id] = AdmissionDemand{WaitingSince: now, Target: 2}
	}

	s := Scheduler{Store: st}
	worker := core.Worker{ID: "runner", HostID: host.ID, Resources: host.Capacity}
	for turn := range 9 {
		now = now.Add(time.Second)
		next := order[turn%len(order)]
		// Issue the newest pool's request first to distinguish admission order
		// from the order in which HTTP requests arrive.
		for i := len(order) - 1; i >= 0; i-- {
			id := order[i]
			if id == next {
				continue
			}
			if _, err := s.SelectAdmissionHost(ctx, pools[id], demand, true, now); !errors.Is(err, ErrNoCapacity) {
				t.Fatalf("turn %d pool %s bypassed %s: %v", turn, id, next, err)
			}
		}
		if _, err := s.SelectAdmissionHost(ctx, pools[next], demand, true, now); err != nil {
			t.Fatalf("turn %d pool %s was starved: %v", turn, next, err)
		}
		worker.PoolID, worker.State = next, core.WorkerProvisioning
		if err := st.UpsertWorker(ctx, worker); err != nil {
			t.Fatal(err)
		}
		demand[next] = AdmissionDemand{WaitingSince: now, Target: 2}
		for _, id := range order {
			if _, err := s.SelectAdmissionHost(ctx, pools[id], demand, true, now); !errors.Is(err, ErrNoCapacity) {
				t.Fatalf("turn %d pool %s exceeded the physical budget: %v", turn, id, err)
			}
		}
		worker.State = core.WorkerDeleted
		if err := st.UpsertWorker(ctx, worker); err != nil {
			t.Fatal(err)
		}
	}
}
