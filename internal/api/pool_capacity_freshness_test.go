package api

import (
	"fmt"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/fleet"
	"github.com/eutelic/runnerhub/internal/scheduler"
	"github.com/eutelic/runnerhub/internal/store"
)

func TestAdmissionUsesAdvertisedSharedCapacity(t *testing.T) {
	now := time.Now()
	pool := core.RunnerPool{ID: "waiting", Scope: core.GitHubScope{Kind: core.ScopeRepository}, Isolation: core.IsolationContainerTrusted, Resources: core.Resources{CPUMillis: 2000}, MaxConcurrency: 1}
	warm := pool
	warm.ID, warm.Resources.CPUMillis = "warm", 500
	busy := 10
	live := core.Host{ID: "live", State: core.HostOnline, Provider: "docker", LastSeenAt: now, PlacementDomainID: "machine", Capacity: core.Resources{CPUMillis: 6000}, CPUOvercommitPercent: 150, CPUBusyPercent: &busy}
	demand := map[string]scheduler.AdmissionDemand{pool.ID: {Target: 1, WaitingSince: now}}
	for _, tc := range []struct {
		name           string
		aliasCPU, used int64
		seen           time.Time
		want           bool
	}{
		{"stale smaller reading", 1000, 4000, now.Add(-time.Minute), true},
		{"stale missing telemetry", 6000, 6000, now.Add(-time.Minute), true},
		{"stale workers still count", 6000, 8000, now.Add(-time.Minute), false},
		{"reconnected lower limit", 1000, 0, now, false},
		{"reconnected missing telemetry", 6000, 6000, now, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			alias := live
			alias.ID, alias.Capacity.CPUMillis, alias.LastSeenAt, alias.CPUBusyPercent = "alias", tc.aliasCPU, tc.seen, nil
			db := &admissionSimStore{hosts: []core.Host{live, alias}, pools: []core.RunnerPool{pool, warm}}
			if tc.used > 0 {
				db.workers = []core.Worker{{ID: "old", HostID: alias.ID, State: core.WorkerCleanupPending, ProviderHandle: "container", Resources: core.Resources{CPUMillis: tc.used}}}
			}
			health := fleet.PoolHealth(pool, db.hosts, db.workers, now)
			if health.Healthy != tc.want || (health.CapacityLimit > 0) != tc.want {
				t.Fatalf("health=%+v, want available=%v", health, tc.want)
			}
			svc := Service{Scheduler: scheduler.Scheduler{Store: db}}
			rec := svc.computePoolRecommendation(pool, db.hosts, db.workers, nil, now)
			if got := rec["capacity"].(scheduler.CapacitySummary).CapacityLimit; got != health.CapacityLimit {
				t.Errorf("recommended capacity %d, advertised %d", got, health.CapacityLimit)
			}
			planner := scheduler.NewWakePlanner(db.hosts, db.workers, nil, now)
			if planner.AwakeHostFits(pool) != tc.want {
				t.Error("wake planner disagrees with pool health")
			}
			svc.recordAdmissionIntent(pool.ID, 1, now)
			for _, fair := range []bool{false, true} {
				svc.AdmissionFairness = fair
				d, err := svc.selectAdmissionHost(t.Context(), pool, fair, now)
				if (err == nil) != tc.want || (err == nil && (d.Host.ID != live.ID || d.Used.CPUMillis != tc.used)) {
					t.Errorf("fairness=%t: host=%s used=%d, error=%v", fair, d.Host.ID, d.Used.CPUMillis, err)
				}
			}
			diag := scheduler.NewAdmissionDiagnostics(db.pools, db.hosts, db.workers, demand, true, now).ForPool(pool, "ready")
			if (diag.WaitReason == "none") != tc.want {
				t.Errorf("unexpected wait reason %s", diag.WaitReason)
			}
			if tc.want && scheduler.WarmBlockedReason(warm, db.pools, db.hosts, db.workers, demand, now) == "" {
				t.Error("warm runner can take room needed for assigned work")
			}
			if db.hosts[1].State != core.HostOnline {
				t.Error("changed stored host state")
			}
		})
	}
}

func TestAutoTuneCannotOutgrowFreshHosts(t *testing.T) {
	ctx, now := t.Context(), time.Now().UTC()
	db, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	pool := core.RunnerPool{ID: "auto", Name: "auto", Scope: core.GitHubScope{Kind: core.ScopeRepository, Owner: "acme", Repository: "app"},
		RunnerGroupID: 1, Labels: []string{"runnerhub"}, MaxConcurrency: 1, AutoTuneResources: true, Isolation: core.IsolationContainerTrusted, Resources: core.Resources{CPUMillis: 2000, MemoryBytes: 4 << 30}}
	if err := db.UpsertPool(ctx, pool); err != nil {
		t.Fatal(err)
	}
	small := core.Host{ID: "small", Provider: "docker", State: core.HostOnline, Capacity: pool.Resources, LastSeenAt: now}
	big := small
	big.ID, big.Capacity, big.LastSeenAt = "big", core.Resources{CPUMillis: 32000, MemoryBytes: 64 << 30}, now.Add(-time.Minute)
	for _, h := range []core.Host{small, big} {
		if err := db.UpsertHost(ctx, h); err != nil {
			t.Fatal(err)
		}
	}
	for i := range 5 {
		at := now.Add(-time.Duration(i+1) * time.Minute)
		w := core.Worker{ID: fmt.Sprint(i), HostID: big.ID, PoolID: pool.ID, State: core.WorkerDeleted, StartedAt: at.Add(-30 * time.Second), CompletedAt: at,
			Usage: core.ResourceUsageSummary{Samples: 4, PeakCPUMillis: 2000, PeakMemoryBytes: 4 << 30}}
		if err := db.UpsertWorker(ctx, w); err != nil {
			t.Fatal(err)
		}
	}
	svc := Service{Store: db}
	check := func(stage string, wantMemory int64) {
		t.Helper()
		if err := svc.maybeAutoTunePool(ctx, pool.ID); err != nil {
			t.Fatal(err)
		}
		got, err := db.GetPool(ctx, pool.ID)
		if err != nil || got.Resources.MemoryBytes != wantMemory {
			t.Errorf("%s: resources=%+v, want memory=%d (%v)", stage, got.Resources, wantMemory, err)
		}
		if _, err := (scheduler.Scheduler{Store: db}).SelectFreshHost(ctx, got, now); err != nil {
			t.Errorf("%s: %v", stage, err)
		}
	}
	check("large host stale", 4<<30)
	big.LastSeenAt = now
	if err := db.UpsertHost(ctx, big); err != nil {
		t.Fatal(err)
	}
	check("large host returns", 5<<30)
}
