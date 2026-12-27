package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/agenthub"
	"github.com/eutelic/runnerhub/internal/auth"
	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/images"
	"github.com/eutelic/runnerhub/internal/scheduler"
	"github.com/eutelic/runnerhub/internal/store"
)

func TestPatchPoolWarmSettings(t *testing.T) {
	ctx := context.Background()
	db, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	pool := core.RunnerPool{
		ID: "p", Name: "pool", Scope: core.GitHubScope{Kind: core.ScopeRepository, Owner: "acme", Repository: "app"},
		Labels: []string{"runnerhub"}, Isolation: core.IsolationContainerTrusted, MaxConcurrency: 2, RunnerGroupID: 1,
	}
	if err := db.UpsertPool(ctx, pool); err != nil {
		t.Fatal(err)
	}
	handler := (&Service{Store: db, Catalog: apiFakeCatalog{}, Auth: auth.New(auth.Config{APIKeys: auth.ParseKeys("admin:admin,operator:operator")})}).Handler()
	for _, tc := range []struct {
		body, token       string
		status, idle, age int
	}{
		{`{"minIdle":2,"maxIdleAgeSeconds":900}`, "admin", 200, 2, 900},
		{`{"maxIdleAgeSeconds":-1}`, "admin", 400, 2, 900},
		{`{"minIdle":-1}`, "admin", 400, 2, 900},
		{`{"minIdle":3}`, "admin", 400, 2, 900},
		{`{"minIdle":5,"maxConcurrency":10}`, "admin", 400, 2, 900},
		{`{"maxConcurrency":1}`, "admin", 400, 2, 900},
		{`{"minIdle":0}`, "operator", 403, 2, 900},
		{`{"autoTuneResources":true}`, "operator", 200, 2, 900},
		{`{"minIdle":0}`, "admin", 200, 0, 900},
		{`{"maxIdleAgeSeconds":0}`, "admin", 200, 0, 0},
	} {
		req := httptest.NewRequest(http.MethodPatch, "/api/v1/pools/p/resources", strings.NewReader(tc.body))
		req.Header.Set("Authorization", "Bearer "+tc.token)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		if w.Code != tc.status {
			t.Fatalf("PATCH %s as %s returned %d: %s", tc.body, tc.token, w.Code, w.Body.String())
		}
		got, err := db.GetPool(ctx, pool.ID)
		if err != nil || got.MinIdle != tc.idle || got.MaxIdleAgeSeconds != tc.age {
			t.Fatalf("PATCH %s stored minIdle=%d age=%d, err=%v", tc.body, got.MinIdle, got.MaxIdleAgeSeconds, err)
		}
	}
}

func TestPoolHealthWarmSuppression(t *testing.T) {
	ctx := context.Background()
	db, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	hub, err := agenthub.New(db, "0123456789abcdef", "0123456789abcdef0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	svc := &Service{Store: db, Hub: hub, Catalog: apiFakeCatalog{}, Scheduler: scheduler.Scheduler{Store: db}}
	handler := svc.Handler()
	now := time.Now()
	resources := core.Resources{CPUMillis: 1000, MemoryBytes: 1 << 30}
	hosts := []core.Host{
		{ID: "first", State: core.HostOnline, PlacementDomainID: "shared", LastSeenAt: now, Capacity: resources,
			Tags: map[string]string{"isolation.container-trusted": "true", "lane": "first"}},
		{ID: "second", State: core.HostOnline, PlacementDomainID: "shared", LastSeenAt: now, Capacity: resources,
			Tags: map[string]string{"isolation.container-trusted": "true", "lane": "second"}},
	}
	for i, id := range []string{"first", "second"} {
		pool := core.RunnerPool{
			ID: id, Name: id, Scope: core.GitHubScope{Kind: core.ScopeRepository, Owner: "acme", Repository: id},
			Isolation: core.IsolationContainerTrusted, MaxConcurrency: 2, Resources: resources,
			HostSelector: map[string]string{"lane": id},
		}
		if i == 0 {
			pool.MinIdle, pool.MaxIdleAgeSeconds = 1, 300
		}
		if err := db.UpsertPool(ctx, pool); err != nil {
			t.Fatal(err)
		}
		if err := db.UpsertHost(ctx, hosts[i]); err != nil {
			t.Fatal(err)
		}
	}
	check := func(wantReason string) {
		t.Helper()
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/v1/pools/first/health", nil))
		var got struct {
			WarmAllowed *bool  `json:"warmAllowed"`
			Reason      string `json:"warmBlockedReason"`
			MaxAge      int    `json:"maxIdleAgeSeconds"`
		}
		if err := json.NewDecoder(w.Body).Decode(&got); err != nil || w.Code != 200 ||
			got.WarmAllowed == nil || *got.WarmAllowed != (wantReason == "") || got.MaxAge != 300 ||
			(wantReason == "" && got.Reason != "") || !strings.Contains(got.Reason, wantReason) {
			t.Fatalf("want reason %q, got %+v status=%d err=%v", wantReason, got, w.Code, err)
		}
	}
	check("")
	post := func(path, body string, status int) string {
		t.Helper()
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/v1/pools/"+path, strings.NewReader(body)))
		if w.Code != status {
			t.Fatalf("POST %s: status=%d, want %d: %s", path, w.Code, status, w.Body.String())
		}
		return w.Body.String()
	}
	post("second/scale-admission", `{"target":1}`, http.StatusOK)
	check("waiting for admission")
	warmRequest := `{"runnerName":"warm","githubRunnerId":42,"jitConfig":"` + encodeTestScaleJITConfig(t, 42, "warm", 1, "https://github.com/acme/first") + `","warm":true}`
	result := post("first/scale-workers", warmRequest, http.StatusConflict)
	if !strings.Contains(result, "waiting for admission") {
		t.Fatalf("warm worker admission did not enforce contention: %s", result)
	}
	if workers, err := svc.listNonDeletedWorkers(ctx); err != nil || len(workers) != 0 {
		t.Fatalf("blocked reservation left workers=%+v, err=%v", workers, err)
	}
	if commands := hub.Next("first"); len(commands) != 0 {
		t.Fatalf("blocked reservation queued commands=%+v", commands)
	}

	// Only the competing pool's compatible host stops reporting. Its demand
	// remains live and should block again as soon as the host returns.
	setHeartbeat := func(at time.Time) {
		t.Helper()
		hosts[1].LastSeenAt = at
		if err := db.UpsertHost(ctx, hosts[1]); err != nil {
			t.Fatal(err)
		}
	}
	setHeartbeat(now.Add(-2 * time.Minute))
	check("")
	setHeartbeat(now)
	check("waiting for admission")

	worker := core.Worker{ID: "second-worker", State: core.WorkerBusy, PoolID: "second", HostID: "second", Resources: resources}
	if err := db.UpsertWorker(ctx, worker); err != nil {
		t.Fatal(err)
	}
	check("")
	worker.State = core.WorkerDeleted
	if err := db.UpsertWorker(ctx, worker); err != nil {
		t.Fatal(err)
	}
	// UpsertHost preserves stored placement domains (#209); change it explicitly.
	if _, err := db.SetHostPlacementDomain(ctx, hosts[1].ID, "separate"); err != nil {
		t.Fatal(err)
	}
	check("")
	if _, err := db.SetHostPlacementDomain(ctx, hosts[1].ID, "shared"); err != nil {
		t.Fatal(err)
	}
	check("waiting for admission")

	// Expire the competing report between health and create. A retry must
	// recheck demand under the reservation lock without another health read.
	svc.workerScheduleMu.Lock()
	svc.recordAdmissionIntent("second", 1, now.Add(-admissionDemandTTL))
	svc.workerScheduleMu.Unlock()
	result = post("first/scale-workers", warmRequest, http.StatusAccepted)
	var warm core.Worker
	if err := json.Unmarshal([]byte(result), &warm); err != nil || warm.ID == "" || warm.HostID != "first" {
		t.Fatalf("warm reservation after expiry=%+v, err=%v", warm, err)
	}
	if commands := hub.Next("first"); len(commands) != 1 || commands[0].WorkerID != warm.ID {
		t.Fatalf("want one create for %s, got %+v", warm.ID, commands)
	}
	check("")

	hosts[1].PlacementDomainID, hosts[1].State = "shared", core.HostDraining
	if err := db.UpsertHost(ctx, hosts[1]); err != nil {
		t.Fatal(err)
	}
	check("draining")
	if err := db.SetMaintenance(ctx, store.MaintenanceState{Paused: true}); err != nil {
		t.Fatal(err)
	}
	check("maintenance")
}

func TestPoolWarmUpsertRequiresAdminAndDefaultsToBoundedAge(t *testing.T) {
	db, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	handler := (&Service{Store: db, Catalog: apiFakeCatalog{}, Auth: auth.New(auth.Config{APIKeys: auth.ParseKeys("admin:admin,operator:operator")})}).Handler()
	pool := core.RunnerPool{ID: "p", Name: "pool", Scope: core.GitHubScope{Kind: core.ScopeRepository, Owner: "acme", Repository: "app"},
		Labels: []string{"runnerhub"}, Isolation: core.IsolationContainerTrusted, MaxConcurrency: 4, RunnerGroupID: 1}
	post := func(idle int, token string, status int) {
		t.Helper()
		pool.MinIdle = idle
		body, err := json.Marshal(pool)
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest(http.MethodPost, "/api/v1/pools", strings.NewReader(string(body)))
		req.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		if w.Code != status {
			t.Fatalf("POST idle=%d as %s: %d %s", idle, token, w.Code, w.Body.String())
		}
	}
	post(0, "operator", 201)
	post(1, "operator", 403)
	post(3, "admin", 400)
	post(1, "admin", 201)
	post(0, "operator", 403)
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/pools/p/health", nil)
	req.Header.Set("Authorization", "Bearer operator")
	handler.ServeHTTP(w, req)
	var status poolWarmStatus
	if err := json.Unmarshal(w.Body.Bytes(), &status); err != nil || status.WarmSlots != 1 || status.MaxIdleAgeSeconds != 1800 {
		t.Fatalf("warm health: %d %s", w.Code, w.Body.String())
	}
}

func TestWarmWorkerAdmissionRechecksDurableSlotsAndEphemeralJIT(t *testing.T) {
	pool := core.RunnerPool{ID: "p", Name: "pool", Scope: core.GitHubScope{Kind: core.ScopeRepository, Owner: "acme", Repository: "app"},
		Isolation: core.IsolationContainerTrusted, MaxConcurrency: 4, MinIdle: 1, RunnerGroupID: 1, Resources: core.Resources{CPUMillis: 500, MemoryBytes: 1 << 30}}
	svc, db := setupScaleJITTestService(t, pool)
	post := func(service *Service, name string, id int64, ephemeral any, want int) core.Worker {
		t.Helper()
		jit := encodeTestScaleJITConfigWithEphemeral(t, id, name, 1, "https://github.com/acme/app", ephemeral)
		body, err := json.Marshal(createScaleWorkerRequest{Warm: true, RunnerName: name, GitHubRunnerID: id, JITConfig: jit})
		if err != nil {
			t.Fatal(err)
		}
		w := httptest.NewRecorder()
		service.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/v1/pools/p/scale-workers", strings.NewReader(string(body))))
		if w.Code != want {
			t.Fatalf("want %d, got %d %s", want, w.Code, w.Body.String())
		}
		var worker core.Worker
		if w.Code == 202 {
			if err := json.Unmarshal(w.Body.Bytes(), &worker); err != nil || !worker.Warm || worker.ID == "" {
				t.Fatalf("warm worker: %s", w.Body.String())
			}
		}
		return worker
	}
	for _, tc := range []struct {
		name      string
		ephemeral any
		runnerID  int64
		want      int
	}{
		{"persistent bool", false, 40, 403},
		{"persistent string", "false", 45, 403},
		{"missing ephemeral", nil, 46, 403},
	} {
		post(svc, tc.name, tc.runnerID, tc.ephemeral, tc.want)
	}
	worker := post(svc, "warm", 41, "True", 202)
	restarted := &Service{Store: db, Hub: svc.Hub, Catalog: svc.Catalog, Scheduler: svc.Scheduler}
	if replay := post(restarted, "warm", 41, "true", 202); replay.ID != worker.ID {
		t.Fatal("duplicate admission after restart")
	}
	post(restarted, "other", 42, true, 409)
	worker.State = core.WorkerBusy
	worker.StartedAt = time.Now()
	if err := db.UpsertWorker(t.Context(), worker); err != nil {
		t.Fatal(err)
	}
	post(restarted, "replacement", 43, true, 202)
	pool.MinIdle = 0
	if err := db.UpsertPool(t.Context(), pool); err != nil {
		t.Fatal(err)
	}
	post(restarted, "disabled", 44, true, 409)
	if workers, err := db.ListWorkers(t.Context()); err != nil || len(workers) != 2 {
		t.Fatalf("persisted workers=%d, err=%v", len(workers), err)
	}
}

func TestWarmDinDRequiresFreshSharedDomainHeadroom(t *testing.T) {
	ctx := t.Context()
	pool := core.RunnerPool{ID: "p", MinIdle: 1, MaxConcurrency: 4, Isolation: core.IsolationContainerDinD,
		Resources: core.Resources{CPUMillis: 1000, MemoryBytes: 1 << 30, DiskBytes: 1 << 30}}
	svc, db := setupScaleJITTestService(t, pool)
	now := time.Now()
	host := core.Host{ID: "dind", Provider: "docker", PlacementDomainID: "shared", State: core.HostOnline,
		Tags: map[string]string{"isolation.container-dind": "true"}, Capacity: core.Resources{CPUMillis: 2000, MemoryBytes: 2 << 30, DiskBytes: 1 << 30}, LastSeenAt: now.Add(-time.Hour)}
	if err := db.UpsertHost(ctx, host); err != nil {
		t.Fatal(err)
	}
	check := func(want bool) {
		t.Helper()
		decision, err := svc.selectWarmHost(ctx, pool, now)
		if (err == nil) != want || (want && decision.Host.PlacementDomainID != host.PlacementDomainID) {
			t.Fatalf("want admission=%t, host=%s err=%v", want, decision.Host.ID, err)
		}
	}
	check(false)
	host.LastSeenAt = now
	if err := db.UpsertHost(ctx, host); err != nil {
		t.Fatal(err)
	}
	check(true)
	alias := host
	alias.ID = "alias"
	if err := db.UpsertHost(ctx, alias); err != nil {
		t.Fatal(err)
	}
	other := core.Worker{ID: "cleanup", PoolID: "q", HostID: "alias", ProviderHandle: "container", State: core.WorkerCleanupPending,
		Resources: core.Resources{CPUMillis: 500, MemoryBytes: 1 << 29}}
	if err := db.UpsertWorker(ctx, other); err != nil {
		t.Fatal(err)
	}
	check(false)
	other.ConfirmProviderRemoval()
	if err := db.UpsertWorker(ctx, other); err != nil {
		t.Fatal(err)
	}
	check(true)
}

func TestPoolReadinessCountsAndReservation(t *testing.T) {
	pool := core.RunnerPool{ID: "p", MinIdle: 1, MaxConcurrency: 8}
	svc, db := setupScaleJITTestService(t, pool)
	ready := core.Worker{ID: "ready", PoolID: "p", State: core.WorkerReady, RegistrationObserved: true, RegisteredAt: time.Now(), GitHubRunnerID: 5,
		ProviderID: "docker", Isolation: core.IsolationContainerDinD, Resources: core.Resources{CPUMillis: 1000, MemoryBytes: 1 << 30, DiskBytes: 1 << 30}}
	assigned := ready
	assigned.ID = "assigned"
	assigned.AcquiredAt = time.Now()
	for _, worker := range []core.Worker{ready, assigned,
		{ID: "legacy", PoolID: "p", State: core.WorkerReady, RegisteredAt: time.Now()},
		{ID: "busy", PoolID: "p", State: core.WorkerBusy},
		{ID: "registering", PoolID: "p", State: core.WorkerRegistering},
		{ID: "provisioning", PoolID: "p", State: core.WorkerProvisioning},
		{ID: "done", PoolID: "p", State: core.WorkerCompleted},
		{ID: "other", PoolID: "q", State: core.WorkerBusy},
	} {
		if err := db.UpsertWorker(t.Context(), worker); err != nil {
			t.Fatal(err)
		}
	}
	want := scheduler.PoolWorkerCounts{ActiveWorkers: 6, ReadyIdleWorkers: 1, ProvisioningWorkers: 2, BusyWorkers: 1, UnconfirmedWorkers: 2,
		ReadyIdleReserved: core.Resources{CPUMillis: 2000, MemoryBytes: 2 << 30, DiskBytes: 1 << 30}}
	for _, path := range []string{"p/health", "p/recommendation", "health"} {
		w := httptest.NewRecorder()
		svc.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/v1/pools/"+path, nil))
		var got struct {
			scheduler.PoolWorkerCounts
			Capacity scheduler.PoolWorkerCounts
		}
		raw := w.Body.Bytes()
		if path == "health" {
			var batch []json.RawMessage
			if err := json.Unmarshal(raw, &batch); err != nil || len(batch) != 1 {
				t.Fatalf("batch: %s", raw)
			}
			raw = batch[0]
		}
		if err := json.Unmarshal(raw, &got); err != nil {
			t.Fatal(err)
		}
		if path == "p/recommendation" {
			got.PoolWorkerCounts = got.Capacity
		}
		if got.PoolWorkerCounts != want {
			t.Fatalf("%s: got %+v, want %+v", path, got.PoolWorkerCounts, want)
		}
	}
}

func TestHealthHidesWarmBlockedReasonWhenDisabled(t *testing.T) {
	pool := core.RunnerPool{ID: "p", Name: "pool", MinIdle: 0, MaxConcurrency: 2}
	svc, _ := setupScaleJITTestService(t, pool)
	w := httptest.NewRecorder()
	svc.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/v1/pools/p/health", nil))
	var got poolWarmStatus
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || w.Code != 200 {
		t.Fatalf("health: status=%d err=%v body=%s", w.Code, err, w.Body.String())
	}
	if got.WarmAllowed || got.WarmBlockedReason != "" {
		t.Fatalf("disabled warm pool should omit blocked reason, got %+v", got)
	}
}

func TestSelectWarmHostIgnoresUnrelatedPoolChanges(t *testing.T) {
	ctx := t.Context()
	res := core.Resources{CPUMillis: 1000, MemoryBytes: 1 << 30}
	pool := core.RunnerPool{
		ID: "p", Name: "pool", Scope: core.GitHubScope{Kind: core.ScopeRepository, Owner: "acme", Repository: "app"},
		Isolation: core.IsolationContainerTrusted, MaxConcurrency: 2, MinIdle: 1, RunnerGroupID: 1, Resources: res,
		HostSelector: map[string]string{},
	}
	svc, db := setupScaleJITTestService(t, pool)
	now := time.Now()
	if err := db.UpsertHost(ctx, core.Host{
		ID: "h1", State: core.HostOnline, LastSeenAt: now, Capacity: res,
		Tags: map[string]string{"isolation.container-trusted": "true"},
	}); err != nil {
		t.Fatal(err)
	}
	snapshot := pool
	snapshot.HostSelector = nil
	snapshot.AutoTuneResources = true
	snapshot.LearningResetAt = now
	snapshot.Name = "renamed"
	if _, err := svc.selectWarmHost(ctx, snapshot, now); err != nil {
		t.Fatalf("selectWarmHost rejected unrelated pool difference: %v", err)
	}
	snapshot.MinIdle = 2
	if _, err := svc.selectWarmHost(ctx, snapshot, now); err == nil {
		t.Fatal("expected selectWarmHost to reject changed MinIdle")
	}
}

func TestLegacyPoolAllowsUnrelatedImageAndResourceEdits(t *testing.T) {
	ctx := t.Context()
	db, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	legacy := core.RunnerPool{
		ID: "legacy", Name: "legacy", Scope: core.GitHubScope{Kind: core.ScopeRepository, Owner: "acme", Repository: "app"},
		Labels: []string{"runnerhub"}, Isolation: core.IsolationContainerTrusted, MaxConcurrency: 6, RunnerGroupID: 1,
		MinIdle: 4, MaxIdleAgeSeconds: 30, Resources: core.Resources{CPUMillis: 1000, MemoryBytes: 1 << 30},
	}
	if err := db.UpsertPool(ctx, legacy); err != nil {
		t.Fatal(err)
	}
	handler := (&Service{Store: db, Catalog: apiFakeCatalog{}, Auth: auth.New(auth.Config{APIKeys: auth.ParseKeys("admin:admin")})}).Handler()

	req := httptest.NewRequest(http.MethodPut, "/api/v1/pools/legacy/image", strings.NewReader(`{"image":"ghcr.io/actions/runner:2.323.0"}`))
	req.Header.Set("Authorization", "Bearer admin")
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("image update on legacy pool: %d %s", w.Code, w.Body.String())
	}

	// The bootstrap of an older Compose file still sends the earlier built-in image.
	req = httptest.NewRequest(http.MethodPut, "/api/v1/pools/legacy/image", strings.NewReader(`{"image":"ghcr.io/actions/actions-runner:2.337.0@sha256:e5496277be5d09bc968b3d64911b74e219ac4a3f2edce956a3ecf9271bea1ef4"}`))
	req.Header.Set("Authorization", "Bearer admin")
	w = httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	if got, err := db.GetPool(ctx, "legacy"); w.Code != http.StatusOK || err != nil || got.Image != images.DefaultRunnerImage {
		t.Fatalf("retired image: %d image=%q err=%v", w.Code, got.Image, err)
	}

	req = httptest.NewRequest(http.MethodPatch, "/api/v1/pools/legacy/resources", strings.NewReader(`{"resources":{"cpuMillis":2000}}`))
	req.Header.Set("Authorization", "Bearer admin")
	w = httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("resource update on legacy pool: %d %s", w.Code, w.Body.String())
	}

	req = httptest.NewRequest(http.MethodPatch, "/api/v1/pools/legacy/resources", strings.NewReader(`{"minIdle":3}`))
	req.Header.Set("Authorization", "Bearer admin")
	w = httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("out-of-range minIdle change should fail, got %d %s", w.Code, w.Body.String())
	}
}
