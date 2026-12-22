package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/fleet"
	"github.com/eutelic/runnerhub/internal/store"
)

func TestPoolHealthBatchUsesLiveHostCapacityAcrossPools(t *testing.T) {
	ctx := context.Background()
	db, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	now := time.Now().UTC()
	for _, id := range []string{"standard", "publisher"} {
		pool := core.RunnerPool{
			ID: id, Name: id, Scope: core.GitHubScope{Kind: core.ScopeRepository, Owner: "eutelic", Repository: id},
			Labels: []string{"runnerhub"}, Isolation: core.IsolationContainerTrusted,
			Resources:      core.Resources{CPUMillis: 1000, MemoryBytes: 1 << 30, DiskBytes: 1 << 30},
			MaxConcurrency: 3, RunnerGroupID: 1, GitHubInstallationID: 42,
		}
		if err := db.UpsertPool(ctx, pool); err != nil {
			t.Fatal(err)
		}
	}
	host := core.Host{
		ID: "compute", Name: "compute", Provider: "docker", State: core.HostOnline,
		LastSeenAt: now, Tags: map[string]string{"isolation.container-trusted": "true"},
		Capacity: core.Resources{CPUMillis: 4000, MemoryBytes: 8 << 30, DiskBytes: 50 << 30},
	}
	if err := db.UpsertHost(ctx, host); err != nil {
		t.Fatal(err)
	}
	busy := core.Worker{
		ID: "w1", HostID: host.ID, PoolID: "standard", State: core.WorkerBusy,
		ProviderID: "docker", ProviderHandle: "container", Isolation: core.IsolationContainerTrusted,
		Resources: core.Resources{CPUMillis: 3500, MemoryBytes: 3 << 30, DiskBytes: 1 << 30},
	}
	if err := db.UpsertWorker(ctx, busy); err != nil {
		t.Fatal(err)
	}
	if err := db.UpsertWorker(ctx, core.Worker{
		ID: "old", HostID: host.ID, PoolID: "publisher", State: core.WorkerDeleted,
		Resources: core.Resources{CPUMillis: 100000},
	}); err != nil {
		t.Fatal(err)
	}
	service := &Service{Store: db}
	fetch := func() map[string]fleet.Health {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/api/v1/pools/health", nil)
		res := httptest.NewRecorder()
		service.Handler().ServeHTTP(res, req)
		if res.Code != http.StatusOK {
			t.Fatalf("status=%d body=%s", res.Code, res.Body.String())
		}
		var rows []fleet.Health
		if err := json.Unmarshal(res.Body.Bytes(), &rows); err != nil {
			t.Fatal(err)
		}
		if len(rows) != 2 {
			t.Fatalf("expected two pools: %+v", rows)
		}
		byID := map[string]fleet.Health{}
		for _, row := range rows {
			byID[row.PoolID] = row
		}
		return byID
	}
	first := fetch()
	if first["standard"].ActiveWorkers != 1 || first["publisher"].ActiveWorkers != 0 ||
		first["publisher"].Healthy || first["publisher"].OnlineHosts != 0 {
		t.Fatalf("expected cross-pool capacity blocker: %+v", first)
	}
	if !strings.Contains(strings.ToLower(strings.Join(first["publisher"].Reasons, ";")), "cpu") {
		t.Fatalf("missing CPU reason: %+v", first["publisher"])
	}
	// A timed-out create no longer counts toward pool concurrency, but its
	// physical reservation must block other pools in both diagnostics.
	busy.State = core.WorkerDeleted
	busy.ProviderHandle = ""
	busy.UnconfirmedCreate = true
	busy.UpdatedAt = now
	if err := db.UpsertWorker(ctx, busy); err != nil {
		t.Fatal(err)
	}
	pool, err := db.GetPool(ctx, "publisher")
	if err != nil {
		t.Fatal(err)
	}
	queueHealth := func() fleet.Health {
		t.Helper()
		evidence := service.queuePoolEvidence(ctx, []string{"repo"}, map[string][]core.RunnerPool{"repo": {pool}}, now)
		if evidence[pool.ID].Capacity == nil {
			t.Fatal("missing queue capacity")
		}
		return *evidence[pool.ID].Capacity
	}
	blocked := fetch()
	if blocked["standard"].ActiveWorkers != 0 {
		t.Fatal("deleted worker counted toward pool concurrency")
	}
	for source, health := range map[string]fleet.Health{"batch": blocked[pool.ID], "queue": queueHealth()} {
		if health.Healthy || health.OnlineHosts != 0 || health.CapacityLimit != 0 {
			t.Errorf("%s ignored unconfirmed create: %+v", source, health)
		}
	}
	busy.UnconfirmedCreate = false
	if err := db.UpsertWorker(ctx, busy); err != nil {
		t.Fatal(err)
	}
	if health := queueHealth(); !health.Healthy || health.OnlineHosts != 1 || health.CapacityLimit == 0 {
		t.Fatalf("queue did not reflect released reservation: %+v", health)
	}
	after := fetch()
	if !after["standard"].Healthy || !after["publisher"].Healthy ||
		after["publisher"].OnlineHosts != 1 || after["standard"].ActiveWorkers != 0 {
		t.Fatalf("capacity release not reflected: %+v", after)
	}
	// A maintenance pause overrides placement capacity in *all* health
	// endpoints so diagnostics and scale-set admission agree.
	if err := db.SetMaintenance(ctx, store.MaintenanceState{
		Paused: true, Generation: "mnt-health-test",
	}); err != nil {
		t.Fatal(err)
	}
	paused := fetch()
	for id, health := range paused {
		if health.Healthy || !strings.Contains(strings.Join(health.Reasons, ";"), "maintenance") {
			t.Fatalf("pool %s stayed healthy during admission pause: %+v", id, health)
		}
	}
	if err := db.SetMaintenance(ctx, store.MaintenanceState{Paused: false}); err != nil {
		t.Fatal(err)
	}
	resumed := fetch()
	if !resumed["standard"].Healthy || !resumed["publisher"].Healthy {
		t.Fatalf("batch pool health did not recover after maintenance: %+v", resumed)
	}
}
