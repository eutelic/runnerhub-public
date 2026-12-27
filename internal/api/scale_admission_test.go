package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/agent"
	"github.com/eutelic/runnerhub/internal/agenthub"
	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/provider"
	"github.com/eutelic/runnerhub/internal/scheduler"
	"github.com/eutelic/runnerhub/internal/store"
)

func TestScaleAdmissionRedeliveryIsIdempotentAcrossControllerRestart(t *testing.T) {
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
	host, err := hub.Enroll(ctx, "0123456789abcdef", agent.EnrollRequest{
		Name: "compute", Provider: "docker", Capabilities: provider.Capabilities{
			Provider:       "docker",
			Capacity:       core.Resources{CPUMillis: 4000, MemoryBytes: 8 << 30, DiskBytes: 100 << 30},
			IsolationModes: []core.IsolationMode{core.IsolationContainerTrusted},
			Labels:         map[string]string{"isolation.container-trusted": "true"},
		},
	})
	if err != nil || host.HostID == "" {
		t.Fatalf("enroll: %+v %v", host, err)
	}
	pool := core.RunnerPool{
		ID: "pool-docker", Name: "test", Scope: core.GitHubScope{Kind: core.ScopeRepository, Owner: "acme", Repository: "app"},
		Labels: []string{"runnerhub"}, Isolation: core.IsolationContainerTrusted,
		Resources:      core.Resources{CPUMillis: 1000, MemoryBytes: 1 << 30},
		MaxConcurrency: 1, RunnerGroupID: 1, Image: "img",
	}
	if err := db.UpsertPool(ctx, pool); err != nil {
		t.Fatal(err)
	}
	pool, err = db.GetPool(ctx, pool.ID) // Admission compares it with the saved one.
	if err != nil {
		t.Fatal(err)
	}
	newService := func() *Service {
		return &Service{Store: db, Hub: hub, Scheduler: scheduler.Scheduler{Store: db}}
	}

	first, err := newService().enqueueWorker(ctx, pool, "jit-runner-abc", 123, "encoded-jit", "acme/app", "", false, false)
	if err != nil {
		t.Fatal(err)
	}
	if first.ID == "" || first.HostID != host.HostID {
		t.Fatalf("first worker: %+v", first)
	}

	// A new control plane receives the same request after losing its response.
	restarted := newService()
	replay, err := restarted.enqueueWorker(ctx, pool, "jit-runner-abc", 123, "encoded-jit", "acme/app", "", false, false)
	if err != nil {
		t.Fatalf("retry should return the previous admission: %v", err)
	}
	if replay.ID != first.ID {
		t.Fatalf("retry generated a duplicate worker %q != %q", replay.ID, first.ID)
	}
	commands := hub.Next(host.HostID)
	if len(commands) != 1 || commands[0].Type != agent.CommandCreate || commands[0].WorkerID != first.ID {
		t.Fatal("admission and redelivery must produce one create command for the worker")
	}
	persisted, err := db.GetCommand(ctx, commands[0].ID)
	if err != nil || persisted.Command.Spec == nil || !strings.HasPrefix(persisted.Command.Spec.JITConfig, "enc:v1:") {
		t.Fatal("create command must persist its JIT configuration encrypted")
	}
	if commands[0].Spec == nil || commands[0].Spec.JITConfig != "encoded-jit" {
		t.Fatal("agent must receive the decoded JIT configuration")
	}

	// A second GitHub runner must never borrow a slot using an existing name.
	if _, err := restarted.enqueueWorker(ctx, pool, "jit-runner-abc", 456, "different-jit", "acme/app", "", false, false); err == nil ||
		!strings.Contains(err.Error(), "identity conflict") {
		t.Fatalf("different GitHub runner reused the admission: %v", err)
	}
	// Returning a terminal worker as 202 success would make the listener
	// count a non-existent runner and delay actual job pickup. All terminal
	// lifecycle states must reject the replay without creating new records.
	for _, state := range []core.WorkerState{
		core.WorkerFailed, core.WorkerCompleted, core.WorkerCleanupPending,
		core.WorkerDeleting, core.WorkerDeleted,
	} {
		first.State = state
		if err := db.UpsertWorker(ctx, first); err != nil {
			t.Fatal(err)
		}
		if _, err := restarted.enqueueWorker(ctx, pool, "jit-runner-abc", 123, "encoded-jit", "acme/app", "", false, false); err == nil ||
			!strings.Contains(err.Error(), "admission is terminal") {
			t.Fatalf("terminal %s replay accepted: %v", state, err)
		}
		workers, err := db.ListWorkers(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if len(workers) != 1 {
			t.Fatalf("duplicate scale worker records after %s: %+v", state, workers)
		}
	}
	// The replay blocker remains durable even when no host capacity is
	// reserved for the old worker.
	first.State = core.WorkerDeleted
	if err := db.UpsertWorker(ctx, first); err != nil {
		t.Fatal(err)
	}
	newRunner, err := restarted.enqueueWorker(ctx, pool, "jit-runner-new", 456, "new-jit", "acme/app", "", false, false)
	if err != nil {
		t.Fatalf("new runner should be admitted after cleanup: %v", err)
	}
	if newRunner.ID == first.ID {
		t.Fatal("new job reused a terminal worker ID")
	}
}

func singleSlotAdmissionService(t *testing.T) (*Service, []core.RunnerPool) {
	t.Helper()
	ctx := context.Background()
	db, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	hub, err := agenthub.New(db, "0123456789abcdef", "0123456789abcdef0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"docker-a", "docker-b"} {
		_, err = hub.Enroll(ctx, "0123456789abcdef", agent.EnrollRequest{
			Name: name, Provider: "docker", PlacementDomainID: "one-physical-host", Capabilities: provider.Capabilities{
				Provider:       "docker",
				Capacity:       core.Resources{CPUMillis: 1000, MemoryBytes: 1 << 30},
				IsolationModes: []core.IsolationMode{core.IsolationContainerTrusted},
				Labels:         map[string]string{"isolation.container-trusted": "true"},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	pools := []core.RunnerPool{
		{ID: "pool-a", Name: "a", Scope: core.GitHubScope{Kind: core.ScopeRepository, Owner: "acme", Repository: "a"}, Labels: []string{"runnerhub"}, Isolation: core.IsolationContainerTrusted, Resources: core.Resources{CPUMillis: 1000, MemoryBytes: 1 << 30}, MaxConcurrency: 1, RunnerGroupID: 1, Image: "img"},
		{ID: "pool-b", Name: "b", Scope: core.GitHubScope{Kind: core.ScopeRepository, Owner: "acme", Repository: "b"}, Labels: []string{"runnerhub"}, Isolation: core.IsolationContainerTrusted, Resources: core.Resources{CPUMillis: 1000, MemoryBytes: 1 << 30}, MaxConcurrency: 1, RunnerGroupID: 1, Image: "img"},
	}
	for _, pool := range pools {
		if err := db.UpsertPool(ctx, pool); err != nil {
			t.Fatal(err)
		}
	}
	service := &Service{Store: db, Hub: hub, Scheduler: scheduler.Scheduler{Store: db}, AdmissionFairness: true}
	return service, pools
}

func TestScaleAdmissionRepeatedReportsAndWithdrawal(t *testing.T) {
	svc, pools := singleSlotAdmissionService(t)
	a, b := pools[0], pools[1]
	// Keep the host fresh while advancing demand through its three-minute lease.
	now := time.Now()
	start := now.Add(-3 * time.Minute)
	svc.recordAdmissionIntent(b.ID, 1, start.Add(-time.Minute))
	svc.recordAdmissionIntent(b.ID, 1, start)
	svc.recordAdmissionIntent(a.ID, 1, start.Add(time.Minute))
	for _, offset := range []time.Duration{2 * time.Minute, 2*time.Minute + 10*time.Second} {
		svc.recordAdmissionIntent(a.ID, 1, start.Add(offset))
	}

	check := func(at time.Time, pool core.RunnerPool, reason string) {
		t.Helper()
		_, err := svc.selectAdmissionHost(context.Background(), pool, true, at)
		if reason == "" {
			if err != nil {
				t.Fatalf("%s should get the slot: %v", pool.ID, err)
			}
		} else if err == nil || !strings.Contains(err.Error(), reason) {
			t.Fatalf("%s: got %v, want deferral containing %q", pool.ID, err, reason)
		}
	}
	check(now.Add(-time.Nanosecond), a, "older pool")
	check(now, b, "no current scale-set demand")
	check(now, a, "")

	// B rejoins behind A. Refreshing A after B returns must preserve A's turn.
	svc.recordAdmissionIntent(b.ID, 1, now)
	svc.recordAdmissionIntent(a.ID, 2, now.Add(time.Second))
	check(now.Add(time.Second), b, "older pool")
	for range 2 {
		req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"target":0}`))
		req.SetPathValue("id", a.ID)
		w := httptest.NewRecorder()
		svc.scaleAdmission(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("withdrawal: %d %s", w.Code, w.Body.String())
		}
	}
	check(now.Add(2*time.Second), a, "no current scale-set demand")
	check(now.Add(2*time.Second), b, "")
	svc.recordAdmissionIntent(a.ID, 1, now.Add(3*time.Second))
	check(now.Add(3*time.Second), a, "older pool")
}

func TestSimultaneousScaleSetDemandsCannotDoubleReserveOnePhysicalSlot(t *testing.T) {
	ctx := context.Background()
	service, pools := singleSlotAdmissionService(t)
	now := time.Now()
	for i, pool := range pools {
		service.recordAdmissionIntent(pool.ID, 1, now)
		saved, err := service.Store.GetPool(ctx, pool.ID)
		if err != nil {
			t.Fatal(err)
		}
		pools[i] = saved
	}
	type result struct {
		worker core.Worker
		err    error
	}
	results := make(chan result, len(pools))
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i, pool := range pools {
		wg.Add(1)
		go func(i int, pool core.RunnerPool) {
			defer wg.Done()
			<-start
			worker, err := service.enqueueWorker(ctx, pool, "runner-"+pool.ID, int64(100+i), "encoded-jit", pool.Scope.Owner+"/"+pool.Scope.Repository, "", true, false)
			results <- result{worker: worker, err: err}
		}(i, pool)
	}
	close(start)
	wg.Wait()
	close(results)
	admitted := 0
	rejected := 0
	for item := range results {
		if item.err == nil {
			if item.worker.PoolID != pools[0].ID {
				t.Fatalf("tie-break admitted pool %q ahead of %q", item.worker.PoolID, pools[0].ID)
			}
			admitted++
			if item.worker.HostID == "" {
				t.Fatalf("admitted worker has no host: %+v", item.worker)
			}
		} else {
			rejected++
		}
	}
	if admitted != 1 || rejected != 1 {
		t.Fatalf("two pools contending for one physical slot: admitted=%d rejected=%d", admitted, rejected)
	}
	workers, err := service.Store.ListWorkers(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(workers) != 1 || !scheduler.OccupiesHostResources(workers[0]) {
		t.Fatalf("unexpected physical reservation ledger: %+v", workers)
	}
}

func TestScaleAdmissionIdentityRejectsMissingGitHubRunnerID(t *testing.T) {
	worker := core.Worker{PoolID: "pool", RunnerName: "runner", GitHubRunnerID: 123, Repository: "acme/app"}
	if sameScaleWorkerIdentity(worker, "pool", "runner", 0, "acme/app", "") {
		t.Fatal("name-only retry should not authenticate a JIT runner identity")
	}
	worker.WorkflowRef = "refs/heads/main/.github/workflows/ci.yml"
	if !sameScaleWorkerIdentity(worker, "pool", "runner", 123, "acme/app", "") {
		t.Fatal("successful job metadata enrichment should not break retry identity")
	}
	if sameScaleWorkerIdentity(worker, "other", "runner", 123, "acme/app", "") ||
		sameScaleWorkerIdentity(worker, "pool", "runner", 123, "attacker/app", "") {
		t.Fatal("cross-pool or cross-repository identity was accepted")
	}
}

func TestAbandonMissingScaleAdmissionSurvivesRestart(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "workers.db")
	db, err := store.OpenSQLite(path)
	if err != nil {
		t.Fatal(err)
	}
	pool := core.RunnerPool{ID: "p", Scope: core.GitHubScope{Kind: core.ScopeRepository, Owner: "acme", Repository: "app"}}
	if err := db.UpsertPool(ctx, pool); err != nil {
		t.Fatal(err)
	}
	service := &Service{Store: db, Catalog: apiFakeCatalog{}}
	handler := service.Handler()
	post := func(body string, status int) *httptest.ResponseRecorder {
		t.Helper()
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/pools/p/scale-workers", strings.NewReader(body)))
		if rec.Code != status {
			t.Fatalf("recovery response %d, want %d: %s", rec.Code, status, rec.Body)
		}
		return rec
	}
	post(`{"runnerName":"pending","githubRunnerId":42,"abandonIfMissing":true,"jitConfig":"unexpected"}`, http.StatusBadRequest)
	for range 2 {
		rec := post(`{"runnerName":"pending","githubRunnerId":42,"abandonIfMissing":true}`, http.StatusOK)
		var reply struct {
			PoolID, RunnerName string
			GitHubRunnerID     int64
			Abandoned          bool
		}
		if err := json.NewDecoder(rec.Body).Decode(&reply); err != nil || !reply.Abandoned || reply.PoolID != pool.ID || reply.RunnerName != "pending" || reply.GitHubRunnerID != 42 {
			t.Fatalf("unconfirmed recovery %+v: %v", reply, err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err = store.OpenSQLite(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	restarted := &Service{Store: db}
	_, err = restarted.enqueueWorker(ctx, pool, "pending", 42, "jit", "acme/app", "", false, false)
	if err == nil || !strings.Contains(err.Error(), "admission is terminal") {
		t.Fatalf("delayed submission after restart: %v", err)
	}
	workers, err := db.ListWorkers(ctx)
	if err != nil || len(workers) != 1 || workers[0].State != core.WorkerDeleted || scheduler.OccupiesHostResources(workers[0]) {
		t.Fatalf("expected one terminal reservation-free record: %+v, %v", workers, err)
	}
	if err := restarted.fenceScaleAdmission(ctx, pool, "pending", 43); err == nil {
		t.Fatal("accepted a different registration")
	}
}

func TestAbandonScaleAdmissionPreservesCommittedWorker(t *testing.T) {
	db, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	s := &Service{Store: db}
	w := core.Worker{ID: "w", PoolID: "p", RunnerName: "r", GitHubRunnerID: 42, State: core.WorkerProvisioning}
	if err := db.UpsertWorker(t.Context(), w); err != nil {
		t.Fatal(err)
	}
	if err := s.fenceScaleAdmission(t.Context(), core.RunnerPool{ID: "p"}, "r", 42); err == nil {
		t.Fatal("recovery claimed a committed registration")
	}
	got, err := db.GetWorker(t.Context(), "w")
	if err != nil || got.State != w.State || got.GitHubRunnerID != w.GitHubRunnerID {
		t.Fatalf("admission changed: %+v %v", got, err)
	}
}
