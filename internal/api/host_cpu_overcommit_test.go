package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/agent"
	"github.com/eutelic/runnerhub/internal/agenthub"
	"github.com/eutelic/runnerhub/internal/auth"
	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/fleet"
	"github.com/eutelic/runnerhub/internal/provider"
	"github.com/eutelic/runnerhub/internal/scheduler"
	"github.com/eutelic/runnerhub/internal/store"
)

func overcommitTestStore(t *testing.T) *store.SQLite {
	t.Helper()
	st, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	return st
}

func TestHostCPUOvercommitPermissionsAndValidation(t *testing.T) {
	ctx := context.Background()
	st := overcommitTestStore(t)
	for _, h := range []core.Host{{ID: "h1", State: core.HostOnline}, {ID: "old", State: core.HostArchived}} {
		if err := st.UpsertHost(ctx, h); err != nil {
			t.Fatal(err)
		}
	}
	handler := (&Service{Store: st, Auth: auth.New(auth.Config{APIKeys: auth.ParseKeys("a:admin:admin,o:operator:op,v:viewer:view,s:scaler:listener")})}).Handler()
	do := func(key, method, path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.RemoteAddr = "10.0.0.5:1234"
		if key != "" {
			req.Header.Set("Authorization", "Bearer "+key)
		}
		rr := httptest.NewRecorder()
		handler.ServeHTTP(rr, req)
		return rr
	}
	const path = "/api/v1/hosts/h1/cpu-overcommit"
	for _, tt := range []struct {
		key, path, body string
		status, stored  int
	}{
		{"", path, `{"cpuOvercommitPercent":125}`, 401, 0},
		{"v", path, `{"cpuOvercommitPercent":125}`, 403, 0},
		{"s", path, `{"cpuOvercommitPercent":125}`, 403, 0},
		{"o", path, `{"cpuOvercommitPercent":125}`, 403, 0},
		{"a", path, `{}`, 400, 0},
		{"a", path, `{"cpuOvercommitPercent":null}`, 400, 0},
		{"a", path, `{"cpuOvercommitPercent":99}`, 400, 0},
		{"a", path, `{"cpuOvercommitPercent":201}`, 400, 0},
		{"a", path, `{"cpuOvercommitPercent":1.25}`, 400, 0},
		{"a", "/api/v1/hosts/none/cpu-overcommit", `{"cpuOvercommitPercent":125}`, 404, 0},
		{"a", "/api/v1/hosts/old/cpu-overcommit", `{"cpuOvercommitPercent":125}`, 409, 0},
		{"a", path, `{"cpuOvercommitPercent":200}`, 200, 200},
		{"a", path, `{"cpuOvercommitPercent":125}`, 200, 125},
		{"a", path, `{"cpuOvercommitPercent":100}`, 200, 100},
	} {
		if rr := do(tt.key, http.MethodPut, tt.path, tt.body); rr.Code != tt.status {
			t.Errorf("%q %s %s: status %d %s, want %d", tt.key, tt.path, tt.body, rr.Code, rr.Body, tt.status)
		}
		if h, err := st.GetHost(ctx, "h1"); err != nil || h.CPUOvercommitPercent != tt.stored {
			t.Fatalf("%q %s: stored %d %v, want %d", tt.key, tt.body, h.CPUOvercommitPercent, err, tt.stored)
		}
	}
	// The operator-level host edit must not offer a way around the admin check.
	if rr := do("o", http.MethodPatch, "/api/v1/hosts/h1", `{"cpuOvercommitPercent":200}`); rr.Code != 400 {
		t.Errorf("PATCH accepted the factor: %d %s", rr.Code, rr.Body)
	}
	events, err := st.ListAudit(ctx, 10)
	if err != nil || len(events) != 3 {
		t.Fatalf("audit: %+v %v", events, err)
	}
	details := events[0].SafeDetail + events[1].SafeDetail + events[2].SafeDetail
	if !strings.Contains(details, "cpu overcommit 200% -> 125%") || events[0].Actor == "" {
		t.Errorf("audit: %+v", events)
	}
}

// End to end through real heartbeats: admission, advertised capacity, warm
// admission and the job's CPU weight follow the factor and the telemetry.
func TestCPUOvercommitFollowsHeartbeatTelemetry(t *testing.T) {
	ctx := context.Background()
	db := overcommitTestStore(t)
	const secret = "0123456789abcdef"
	hub, err := agenthub.New(db, secret, secret+secret)
	if err != nil {
		t.Fatal(err)
	}
	capabilities := provider.Capabilities{Provider: "docker", Capacity: core.Resources{CPUMillis: 4000, MemoryBytes: 64 << 30},
		IsolationModes: []core.IsolationMode{core.IsolationContainerTrusted}, Labels: map[string]string{"isolation.container-trusted": "true"}}
	enrolled, err := hub.Enroll(ctx, secret, agent.EnrollRequest{Name: "compute", Provider: "docker", Capabilities: capabilities})
	if err != nil {
		t.Fatal(err)
	}
	pool := core.RunnerPool{ID: "p", Name: "p", Scope: core.GitHubScope{Kind: core.ScopeRepository, Owner: "acme", Repository: "app"},
		Isolation: core.IsolationContainerTrusted, Resources: core.Resources{CPUMillis: 2000, MemoryBytes: 1 << 30}, Image: "img", MaxConcurrency: 10, MinIdle: 1}
	if err := db.UpsertPool(ctx, pool); err != nil {
		t.Fatal(err)
	}
	pool, err = db.GetPool(ctx, pool.ID) // Admission compares it with the saved one.
	if err != nil {
		t.Fatal(err)
	}
	svc := &Service{Store: db, Hub: hub, Scheduler: scheduler.Scheduler{Store: db}}
	handler := svc.Handler()
	heartbeat := func(busy string) {
		t.Helper()
		body, _ := json.Marshal(agent.Heartbeat{HostID: enrolled.HostID, Capabilities: capabilities})
		body = []byte(strings.TrimSuffix(string(body), "}") + busy + "}")
		req := httptest.NewRequest(http.MethodPost, "/api/v1/agent/heartbeat", strings.NewReader(string(body)))
		req.Header.Set("Authorization", "Bearer "+enrolled.AgentToken)
		rr := httptest.NewRecorder()
		handler.ServeHTTP(rr, req)
		if rr.Code != http.StatusNoContent || rr.Header().Get(agent.HostCPUHeader) != "1" {
			t.Fatalf("heartbeat: %d %s", rr.Code, rr.Body)
		}
	}
	setFactor := func(percent int) {
		t.Helper()
		if _, err := db.UpdateHost(ctx, enrolled.HostID, func(h *core.Host) error { h.CPUOvercommitPercent = percent; return nil }); err != nil {
			t.Fatal(err)
		}
	}
	limit := func() int {
		t.Helper()
		hosts, workers, err := db.PlacementSnapshot(ctx)
		if err != nil {
			t.Fatal(err)
		}
		host, _ := db.GetHost(ctx, enrolled.HostID)
		return fleet.PoolHealth(pool, hosts, workers, host.LastSeenAt).CapacityLimit
	}
	created := 0
	admit := func(warm bool) error {
		worker, err := svc.enqueueWorker(ctx, pool, "runner-"+string(rune('a'+created)), int64(created+1), "jit", "acme/app", "", false, warm)
		if err == nil {
			created++
			if worker.Warm != warm {
				t.Fatalf("worker warm=%v, want %v", worker.Warm, warm)
			}
		}
		return err
	}
	weight := func() int {
		t.Helper()
		commands := hub.Next(enrolled.HostID)
		if len(commands) != 1 || commands[0].Spec == nil {
			t.Fatalf("commands=%+v", commands)
		}
		return commands[0].Spec.CPUWeight
	}

	heartbeat(`,"hostCpuBusyPercent":10`)
	if err := admit(false); err != nil {
		t.Fatal(err)
	}
	if got := weight(); got != 0 {
		t.Fatalf("factor 1 sent weight %d", got)
	}
	setFactor(150)
	if err := admit(false); err != nil {
		t.Fatal(err)
	}
	if got := weight(); got != 20 {
		t.Fatalf("weight=%d, want 20", got)
	}
	// Two 2-core jobs fill 4 physical cores; the factor allows a third.
	for _, tt := range []struct {
		name, busy string
		limit      int
	}{
		{"old agent", ``, 2},
		{"saturated", `,"hostCpuBusyPercent":85`, 2},
		{"nonsense", `,"hostCpuBusyPercent":-1`, 2},
		{"still too busy to resume", `,"hostCpuBusyPercent":80`, 2},
		{"idle", `,"hostCpuBusyPercent":79`, 3},
		{"rising but not saturated", `,"hostCpuBusyPercent":84`, 3},
		{"reading withdrawn", ``, 2},
	} {
		heartbeat(tt.busy)
		if got := limit(); got != tt.limit {
			t.Fatalf("%s: capacity limit %d, want %d", tt.name, got, tt.limit)
		}
		if tt.limit == 2 {
			for _, warm := range []bool{false, true} {
				if err := admit(warm); !errors.Is(err, scheduler.ErrNoCapacity) {
					t.Fatalf("%s: want no capacity beyond physical CPU (warm=%v), got %v", tt.name, warm, err)
				}
			}
		}
	}
	heartbeat(`,"hostCpuBusyPercent":10`)
	if h, _ := db.GetHost(ctx, enrolled.HostID); h.CPUOvercommitPercent != 150 {
		t.Fatalf("heartbeat changed the factor to %d", h.CPUOvercommitPercent)
	}
	if err := admit(true); err != nil {
		t.Fatalf("warm admission: %v", err)
	}
	// Only selectWarmHost checks the reserve, so this proves the path.
	if err := admit(true); err == nil || err.Error() != "warm reserve is full" {
		t.Fatalf("second warm admission: %v", err)
	}
	setFactor(100)
	if got := limit(); got != 3 {
		t.Fatalf("limit after lowering=%d, want the 3 running workers", got)
	}
	if err := admit(false); err == nil {
		t.Fatal("admitted after lowering the factor")
	}
	workers, _ := db.ListWorkers(ctx)
	for _, w := range workers {
		if w.State != core.WorkerProvisioning {
			t.Errorf("lowering the factor moved %s to %s", w.ID, w.State)
		}
	}
}

func TestCPUDecreaseIsWithheldOnlyWithOvercommit(t *testing.T) {
	pool := core.RunnerPool{ID: "p", Isolation: core.IsolationContainerTrusted, Resources: core.Resources{CPUMillis: 5000, MemoryBytes: 8 << 30}, MaxConcurrency: 1}
	var workers []core.Worker
	for i := range 30 {
		workers = append(workers, core.Worker{ID: string(rune('A' + i)), PoolID: "p", State: core.WorkerDeleted, JobResult: "succeeded", StartedAt: time.Now().Add(-time.Hour), CompletedAt: time.Now().Add(-time.Duration(i+1) * time.Minute), Isolation: pool.Isolation, Resources: pool.Resources,
			Usage: core.ResourceUsageSummary{UpdatedAt: time.Now(), PeakCPUMillis: 1500, PeakEnvelopeCPUMillis: 1500, PeakEnvelopeMemoryBytes: 2 << 30, PeakMemoryBytes: 2 << 30, Samples: 20}})
	}
	host := core.Host{ID: "h", Provider: "docker", State: core.HostOnline, Capacity: core.Resources{CPUMillis: 32000, MemoryBytes: 64 << 30}}
	plain := cappedResourceRecommendation(pool, workers, []core.Host{host})
	if !plain.Ready || plain.Recommended.CPUMillis >= 5000 {
		t.Fatalf("expected a CPU decrease without overcommit: %+v", plain)
	}
	host.CPUOvercommitPercent = 125
	held := cappedResourceRecommendation(pool, workers, []core.Host{host})
	if held.Recommended.CPUMillis != 5000 || held.Recommended.MemoryBytes != plain.Recommended.MemoryBytes || !strings.Contains(held.Reason, "overcommits CPU") {
		t.Fatalf("held: %+v", held)
	}
}
