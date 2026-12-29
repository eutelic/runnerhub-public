package scheduler

import (
	"errors"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/store"
	"github.com/eutelic/runnerhub/internal/store/storetest"
)

func TestLostWorkerKeepsEffectiveReservation(t *testing.T) {
	for _, tc := range []struct {
		name      string
		isolation core.IsolationMode
		aggregate bool
		want      core.Resources
	}{
		{"two containers", core.IsolationContainerDinD, false, core.Resources{CPUMillis: 2000, MemoryBytes: 2 << 30, DiskBytes: 4 << 30}},
		{"aggregate", core.IsolationContainerDinD, true, core.Resources{CPUMillis: 1000, MemoryBytes: 1 << 30, DiskBytes: 4 << 30}},
		{"tmpfs", core.IsolationContainerTrusted, false, core.Resources{CPUMillis: 1000, MemoryBytes: 1 << 30}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, now := t.Context(), time.Now().UTC()
			st, err := store.OpenSQLite(":memory:")
			if err != nil {
				t.Fatal(err)
			}
			defer st.Close()
			storetest.Listened(t, st, now, 20*time.Minute)
			lost := core.Host{ID: "lost", Provider: "docker", PlacementDomainID: "machine", State: core.HostOffline, LastSeenAt: now.Add(-time.Hour)}
			live := core.Host{ID: "live", Provider: "docker", PlacementDomainID: "machine", State: core.HostOnline, LastSeenAt: now,
				Capacity: core.Resources{CPUMillis: 2000, MemoryBytes: 4 << 30, DiskBytes: 4 << 30}}
			for _, h := range []core.Host{live, lost} {
				if err := st.UpsertHost(ctx, h); err != nil {
					t.Fatal(err)
				}
			}
			w := core.Worker{ID: "worker", PoolID: "other", HostID: lost.ID, State: core.WorkerBusy, ProviderID: lost.Provider,
				ProviderHandle: "container", Isolation: tc.isolation, AggregateResources: tc.aggregate,
				Resources: core.Resources{CPUMillis: 1000, MemoryBytes: 1 << 30, DiskBytes: 4 << 30}}
			if err := st.UpsertWorker(ctx, w); err != nil {
				t.Fatal(err)
			}
			check := func(stage string, want core.Resources) {
				t.Helper()
				hosts, workers, err := st.PlacementSnapshot(ctx)
				if err != nil {
					t.Fatal(err)
				}
				if got := SummarizeHosts(hosts, workers)[live.ID].Reserved; got != want {
					t.Errorf("%s: reserved %+v, want %+v", stage, got, want)
				}
				_, err = (Scheduler{Store: st}).SelectFreshHost(ctx, testPool(), now)
				if (err == nil) != (want.CPUMillis < live.Capacity.CPUMillis) {
					t.Errorf("%s: admission with %dm reserved: %v", stage, want.CPUMillis, err)
				}
			}
			check("before", tc.want)
			result, err := st.ReleaseLostHostWorker(ctx, store.LostWorkerRelease{Before: w, Now: now, LostBefore: now.Add(-10 * time.Minute)})
			if err != nil || !result.Saved || !result.Quarantined {
				t.Fatalf("release: %+v, %v", result, err)
			}
			check("quarantined", tc.want)
			lost.State, lost.LastSeenAt, lost.Capacity = core.HostOnline, now, live.Capacity
			if err := st.UpsertHost(ctx, lost); err != nil {
				t.Fatal(err)
			}
			check("reconnected", tc.want)
			if _, err := st.ResolveLostCleanup(ctx, store.LostCleanupResolution{HostID: lost.ID, WorkerID: w.ID, ProviderID: w.ProviderID, ProviderHandle: w.ProviderHandle}); err != nil {
				t.Fatal(err)
			}
			check("resolved", core.Resources{})
		})
	}
}

func TestFairAdmissionDoesNotWaitForManualCleanup(t *testing.T) {
	now := time.Now()
	small, large := testPool(), testPool()
	large.ID, large.Resources.CPUMillis = "large", 2000
	host := core.Host{ID: "live", Provider: "docker", State: core.HostOnline, PlacementDomainID: "machine", LastSeenAt: now,
		Capacity: core.Resources{CPUMillis: 2000, MemoryBytes: 4 << 30}}
	lost := core.Host{ID: "lost", State: core.HostOffline, PlacementDomainID: "machine"}
	demand := map[string]AdmissionDemand{large.ID: {Target: 1, WaitingSince: now.Add(-admissionAge)}}
	check := func(stage string, workers []core.Worker, allow bool) {
		t.Helper()
		s := newPlacementSnapshot([]core.Host{host, lost}, workers)
		choices, err := s.rank(small)
		if err != nil {
			t.Fatal(err)
		}
		_, err = s.selectFairHost(small, choices, []core.RunnerPool{large}, demand, now, now)
		if (err == nil) != allow || (err != nil && !errors.Is(err, ErrNoCapacity)) {
			t.Errorf("%s: want allow=%t, got %v", stage, allow, err)
		}
	}
	lost.PendingLostCleanup = []core.LostWorkerCleanup{{WorkerID: "w", Resources: small.Resources}}
	check("quarantined", nil, true)
	lost.PendingLostCleanup = nil
	check("overflow", []core.Worker{{ID: "w", HostID: lost.ID, State: core.WorkerCleanupPending, Resources: small.Resources, HostLostAt: now}}, true)
	check("resolved", nil, false)
	check("ordinary cleanup", []core.Worker{{ID: "w", HostID: host.ID, State: core.WorkerCleanupPending, Resources: small.Resources, ProviderHandle: "container"}}, false)
}

// A busy machine loses its overcommit only while its workers run. A large job
// that needs the overcommit to fit beside a quarantine must stay protected.
func TestFairAdmissionLooksPastSaturation(t *testing.T) {
	now := time.Now()
	small, large := overcommitPool(1000, gib), overcommitPool(32000, gib)
	small.ID, large.ID = "small", "large"
	demand := map[string]AdmissionDemand{large.ID: {Target: 1, WaitingSince: now.Add(-admissionAge)}}
	for _, tc := range []struct {
		name        string
		percent     int
		busy        *int
		quarantined int64
		allow       bool
	}{
		{"fits once drained", 150, busyAt(95), 4000, false},
		{"same machine when idle", 150, busyAt(10), 4000, false},
		{"never fits beside the quarantine", 125, busyAt(95), 9000, true},
		{"no overcommit", 100, busyAt(95), 4000, true},
		{"no CPU reading", 150, nil, 4000, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			host := overcommitHost("h", 32, tc.percent, tc.busy)
			host.PendingLostCleanup = []core.LostWorkerCleanup{{WorkerID: "w", ProviderID: "docker", Isolation: core.IsolationContainerTrusted, Resources: core.Resources{CPUMillis: tc.quarantined}}}
			s := newPlacementSnapshot([]core.Host{host}, workersOn("h", 20, small.Resources))
			choices, err := s.rank(small)
			if err != nil {
				t.Fatal(err)
			}
			_, err = s.selectFairHost(small, choices, []core.RunnerPool{large}, demand, now, now)
			if (err == nil) != tc.allow || (err != nil && !errors.Is(err, ErrNoCapacity)) {
				t.Errorf("want allow=%t, got %v", tc.allow, err)
			}
		})
	}
}
