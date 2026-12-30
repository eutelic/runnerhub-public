package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/store"
)

// hideRecentWorkerStore wraps a store.Store without exposing RecentWorkerReader,
// forcing Service endpoints onto the full-history ListWorkers fallback path.
type hideRecentWorkerStore struct {
	store.Store
}

// windowedSpyStore simulates SQLite.ListWorkersForWindow using Worker.UpdatedAt
// and records whether full-history ListWorkers was avoided.
type windowedSpyStore struct {
	store.Store
	listWorkersCalls          int
	listWorkersForWindowCalls int
	cutoff                    time.Time
}

func (s *windowedSpyStore) ListWorkers(ctx context.Context) ([]core.Worker, error) {
	s.listWorkersCalls++
	return s.Store.ListWorkers(ctx)
}

func (s *windowedSpyStore) ListNonDeletedWorkers(ctx context.Context) ([]core.Worker, error) {
	if live, ok := s.Store.(store.NonDeletedWorkerReader); ok {
		return live.ListNonDeletedWorkers(ctx)
	}
	return s.Store.ListWorkers(ctx)
}

func (s *windowedSpyStore) ListWorkersForWindow(ctx context.Context, cutoff time.Time) ([]core.Worker, error) {
	s.listWorkersForWindowCalls++
	s.cutoff = cutoff
	all, err := s.Store.ListWorkers(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]core.Worker, 0, len(all))
	for _, w := range all {
		if w.State != core.WorkerDeleted || !w.UpdatedAt.Before(cutoff) {
			out = append(out, w)
		}
	}
	return out, nil
}

func (s *windowedSpyStore) ListRecentPoolWorkers(ctx context.Context, poolID string, limit int) ([]core.Worker, error) {
	return s.Store.(store.PoolHistoryReader).ListRecentPoolWorkers(ctx, poolID, limit)
}

func (s *windowedSpyStore) ListLatestHostRunners(ctx context.Context, poolID string) ([]core.Worker, error) {
	return s.Store.(store.PoolHistoryReader).ListLatestHostRunners(ctx, poolID)
}

func (s *windowedSpyStore) ScanPoolWorkers(ctx context.Context, poolID string, cutoff time.Time, visit func(core.Worker, time.Time) bool) error {
	return s.Store.(store.PoolHistoryReader).ScanPoolWorkers(ctx, poolID, cutoff, visit)
}

func seedWindowEquivalenceData(t *testing.T, st store.Store, now time.Time) {
	t.Helper()
	ctx := context.Background()
	pool := core.RunnerPool{
		ID:             "pool-1",
		Name:           "Pool One",
		Scope:          core.GitHubScope{Kind: core.ScopeRepository, Owner: "eutelic", Repository: "runnerhub"},
		Labels:         []string{"runnerhub"},
		Isolation:      core.IsolationContainerTrusted,
		Resources:      core.Resources{CPUMillis: 1000, MemoryBytes: 1 << 30, DiskBytes: 1 << 30},
		MaxConcurrency: 4,
	}
	if err := st.UpsertPool(ctx, pool); err != nil {
		t.Fatal(err)
	}
	host := core.Host{
		ID:         "host-1",
		Name:       "host-1",
		Provider:   "docker",
		State:      core.HostOnline,
		LastSeenAt: now,
		Tags:       map[string]string{"isolation.container-trusted": "true"},
		Capacity:   core.Resources{CPUMillis: 8000, MemoryBytes: 16 << 30, DiskBytes: 100 << 30},
	}
	if err := st.UpsertHost(ctx, host); err != nil {
		t.Fatal(err)
	}

	workers := []core.Worker{
		// Old deleted workers well beyond 90d/30d/7d windows.
		{
			ID: "old-deleted-1", HostID: host.ID, PoolID: pool.ID, State: core.WorkerDeleted,
			Repository: "eutelic/runnerhub", WorkflowRunID: 1, JobID: "j-old-1", JobResult: "success",
			QueuedAt: now.Add(-120*24*time.Hour - 20*time.Second), StartedAt: now.Add(-120 * 24 * time.Hour),
			CompletedAt: now.Add(-120*24*time.Hour + time.Minute), UpdatedAt: now.Add(-120*24*time.Hour + 2*time.Minute),
		},
		{
			ID: "old-deleted-2", HostID: host.ID, PoolID: pool.ID, State: core.WorkerDeleted,
			Repository: "eutelic/runnerhub", WorkflowRunID: 2, JobID: "j-old-2", JobResult: "failure",
			QueuedAt: now.Add(-95*24*time.Hour - 10*time.Second), StartedAt: now.Add(-95 * 24 * time.Hour),
			FailedAt: now.Add(-95*24*time.Hour + time.Minute), UpdatedAt: now.Add(-95*24*time.Hour + 2*time.Minute),
		},
		// In-window deleted worker (within 7d, 30d, 90d).
		{
			ID: "recent-deleted", HostID: host.ID, PoolID: pool.ID, State: core.WorkerDeleted,
			Repository: "eutelic/runnerhub", WorkflowRunID: 3, JobID: "j-recent", JobResult: "success",
			QueuedAt: now.Add(-2*24*time.Hour - 15*time.Second), CreatedAt: now.Add(-2*24*time.Hour - 10*time.Second),
			RegistrationStartedAt: now.Add(-2*24*time.Hour - 8*time.Second), RegisteredAt: now.Add(-2*24*time.Hour - 5*time.Second),
			RegistrationObserved: true, StartedAt: now.Add(-2 * 24 * time.Hour),
			CompletedAt: now.Add(-2*24*time.Hour + 2*time.Minute), UpdatedAt: now.Add(-2*24*time.Hour + 3*time.Minute),
		},
		// In-window deleted worker between 7d and 30d (included in 30d/90d, excluded from 7d).
		{
			ID: "mid-deleted", HostID: host.ID, PoolID: pool.ID, State: core.WorkerDeleted,
			Repository: "eutelic/runnerhub", WorkflowRunID: 4, JobID: "j-mid", JobResult: "success",
			QueuedAt: now.Add(-20*24*time.Hour - 30*time.Second), StartedAt: now.Add(-20 * 24 * time.Hour),
			CompletedAt: now.Add(-20*24*time.Hour + time.Minute), UpdatedAt: now.Add(-20*24*time.Hour + 2*time.Minute),
		},
		// Live non-deleted worker (included regardless of age).
		{
			ID: "live-busy", HostID: host.ID, PoolID: pool.ID, State: core.WorkerBusy,
			Repository: "eutelic/runnerhub", WorkflowRunID: 5, JobID: "j-live",
			QueuedAt: now.Add(-10 * time.Second), StartedAt: now.Add(-5 * time.Second),
			UpdatedAt: now.Add(-5 * time.Second),
		},
	}
	for _, w := range workers {
		if err := st.UpsertWorker(ctx, w); err != nil {
			t.Fatal(err)
		}
	}
}

func doJSONGet(t *testing.T, h http.Handler, path string) map[string]any {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	res := httptest.NewRecorder()
	h.ServeHTTP(res, req)
	if res.Code != http.StatusOK {
		t.Fatalf("GET %s status=%d body=%s", path, res.Code, res.Body.String())
	}
	var out map[string]any
	if err := json.Unmarshal(res.Body.Bytes(), &out); err != nil {
		t.Fatalf("GET %s decode: %v", path, err)
	}
	return out
}

func doJSONGetSlice(t *testing.T, h http.Handler, path string) []map[string]any {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	res := httptest.NewRecorder()
	h.ServeHTTP(res, req)
	if res.Code != http.StatusOK {
		t.Fatalf("GET %s status=%d body=%s", path, res.Code, res.Body.String())
	}
	var out []map[string]any
	if err := json.Unmarshal(res.Body.Bytes(), &out); err != nil {
		t.Fatalf("GET %s decode: %v", path, err)
	}
	return out
}

func stripTimeKeys(v any) any {
	switch x := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, val := range x {
			switch k {
			case "generatedAt", "windowStart", "windowEnd":
				continue
			default:
				out[k] = stripTimeKeys(val)
			}
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, val := range x {
			out[i] = stripTimeKeys(val)
		}
		return out
	default:
		return v
	}
}

func TestWindowedEndpointsMatchFullHistoryListWorkers(t *testing.T) {
	db, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	now := time.Now().UTC()
	seedWindowEquivalenceData(t, db, now)

	spy := &windowedSpyStore{Store: db}
	windowedSvc := &Service{Store: spy}
	fullSvc := &Service{Store: hideRecentWorkerStore{Store: db}}

	t.Run("latency", func(t *testing.T) {
		spy.listWorkersCalls = 0
		spy.listWorkersForWindowCalls = 0
		got := stripTimeKeys(doJSONGet(t, windowedSvc.Handler(), "/api/v1/latency"))
		want := stripTimeKeys(doJSONGet(t, fullSvc.Handler(), "/api/v1/latency"))
		if spy.listWorkersForWindowCalls != 1 || spy.listWorkersCalls != 0 {
			t.Fatalf("unexpected store calls: window=%d list=%d", spy.listWorkersForWindowCalls, spy.listWorkersCalls)
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("latency mismatch:\ngot:  %#v\nwant: %#v", got, want)
		}
	})

	for _, window := range latencyWindows {
		t.Run("latency/"+window.Name, func(t *testing.T) {
			start := time.Now()
			path := "/api/v1/latency?window=" + window.Name
			got := stripTimeKeys(doJSONGet(t, windowedSvc.Handler(), path))
			readFrom := spy.cutoff.Add(window.Duration + workerWindowSkewMargin)
			if readFrom.Before(start) || readFrom.After(time.Now()) {
				t.Fatalf("wrong cutoff for %s: %v", window.Name, spy.cutoff)
			}
			if want := stripTimeKeys(doJSONGet(t, fullSvc.Handler(), path)); !reflect.DeepEqual(got, want) {
				t.Fatalf("latency mismatch for %s", window.Name)
			}
		})
	}

	t.Run("ci-efficiency", func(t *testing.T) {
		spy.listWorkersCalls = 0
		spy.listWorkersForWindowCalls = 0
		got := stripTimeKeys(doJSONGet(t, windowedSvc.Handler(), "/api/v1/repositories/eutelic/runnerhub/ci-efficiency?window=7d"))
		want := stripTimeKeys(doJSONGet(t, fullSvc.Handler(), "/api/v1/repositories/eutelic/runnerhub/ci-efficiency?window=7d"))
		if spy.listWorkersForWindowCalls != 1 || spy.listWorkersCalls != 0 {
			t.Fatalf("unexpected store calls: window=%d list=%d", spy.listWorkersForWindowCalls, spy.listWorkersCalls)
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("ci-efficiency mismatch:\ngot:  %#v\nwant: %#v", got, want)
		}
	})

	// A pool that last ran a job long ago keeps its state and evidence.
	idle := now.Add(-200 * 24 * time.Hour)
	if err := db.UpsertPool(context.Background(), core.RunnerPool{ID: "pool-idle", Name: "Idle", Isolation: core.IsolationContainerTrusted, MaxConcurrency: 1,
		Resources: core.Resources{CPUMillis: 1000, MemoryBytes: 1 << 30}}); err != nil {
		t.Fatal(err)
	}
	if err := db.UpsertWorker(context.Background(), core.Worker{ID: "idle-1", PoolID: "pool-idle", State: core.WorkerDeleted, JobResult: "succeeded",
		CreatedAt: idle, RegisteredAt: idle, StartedAt: idle, CompletedAt: idle.Add(time.Minute), UpdatedAt: idle.Add(time.Minute)}); err != nil {
		t.Fatal(err)
	}

	for name, path := range map[string]string{"runtime-health": "/api/v1/runtime-health", "workers-window": "/api/v1/workers?window=7d"} {
		t.Run(name, func(t *testing.T) {
			spy.listWorkersCalls, spy.listWorkersForWindowCalls = 0, 0
			got := doJSONGetSlice(t, windowedSvc.Handler(), path)
			want := doJSONGetSlice(t, fullSvc.Handler(), path)
			if spy.listWorkersForWindowCalls != 1 || spy.listWorkersCalls != 0 {
				t.Fatalf("unexpected store calls: window=%d list=%d", spy.listWorkersForWindowCalls, spy.listWorkersCalls)
			}
			if name == "workers-window" {
				if len(got) == 0 || len(got) >= len(want) {
					t.Fatalf("%d workers in the window, %d in all", len(got), len(want))
				}
				return
			}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("mismatch:\ngot:  %#v\nwant: %#v", got, want)
			}
		})
	}
	for _, path := range []string{"/api/v1/pools/recommendations", "/api/v1/pools/pool-idle/recommendation"} {
		t.Run(path, func(t *testing.T) {
			spy.listWorkersCalls = 0
			got := stripTimeKeys(doJSONGet(t, windowedSvc.Handler(), path))
			want := stripTimeKeys(doJSONGet(t, fullSvc.Handler(), path))
			if spy.listWorkersCalls != 0 || !reflect.DeepEqual(got, want) {
				t.Fatalf("read the whole history %d times\ngot:  %#v\nwant: %#v", spy.listWorkersCalls, got, want)
			}
		})
	}
	t.Run("fleet alerts and automatic sizing", func(t *testing.T) {
		spy.listWorkersCalls = 0
		if err := windowedSvc.reconcileFleetAlertsAt(context.Background(), now); err != nil {
			t.Fatal(err)
		}
		pool, err := db.GetPool(context.Background(), "pool-1")
		if err != nil {
			t.Fatal(err)
		}
		pool.AutoTuneResources = true
		if err := db.UpsertPool(context.Background(), pool); err != nil {
			t.Fatal(err)
		}
		if err := windowedSvc.maybeAutoTunePool(context.Background(), pool.ID); err != nil {
			t.Fatal(err)
		}
		if spy.listWorkersCalls != 0 {
			t.Fatalf("read the whole history %d times", spy.listWorkersCalls)
		}
	})

	t.Run("pools-health-include-queue", func(t *testing.T) {
		spy.listWorkersCalls = 0
		spy.listWorkersForWindowCalls = 0
		gotRaw := doJSONGetSlice(t, windowedSvc.Handler(), "/api/v1/pools/health?includeQueue=true")
		wantRaw := doJSONGetSlice(t, fullSvc.Handler(), "/api/v1/pools/health?includeQueue=true")
		if spy.listWorkersForWindowCalls != 1 || spy.listWorkersCalls != 0 {
			t.Fatalf("unexpected store calls: window=%d list=%d", spy.listWorkersForWindowCalls, spy.listWorkersCalls)
		}
		got := stripTimeKeys(toAnySlice(gotRaw))
		want := stripTimeKeys(toAnySlice(wantRaw))
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("pools/health mismatch:\ngot:  %#v\nwant: %#v", got, want)
		}
	})
}

func toAnySlice(in []map[string]any) []any {
	out := make([]any, len(in))
	for i, v := range in {
		out[i] = v
	}
	return out
}
