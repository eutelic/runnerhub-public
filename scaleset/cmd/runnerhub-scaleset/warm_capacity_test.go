package main

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/actions/scaleset"
)

func TestWarmCapacityRequiresExplicitPermission(t *testing.T) {
	for _, tc := range []struct {
		name          string
		health        string
		minIdle, jobs int
		wantWarm      []bool
	}{
		{"idle pool", `{"healthy":true,"warmAllowed":true,"capacityLimit":1,"warmSlots":1,"maxIdleAgeSeconds":1800}`, 1, 0, []bool{true}},
		{"warm allowed", `{"healthy":true,"warmAllowed":true,"capacityLimit":2,"warmSlots":1,"maxIdleAgeSeconds":1800}`, 1, 1, []bool{false, true}},
		{"at physical limit", `{"healthy":true,"warmAllowed":true,"capacityLimit":1,"warmSlots":1,"maxIdleAgeSeconds":1800}`, 1, 1, []bool{false}},
		{"no current slots", `{"healthy":true,"warmAllowed":true,"capacityLimit":2,"warmSlots":0,"maxIdleAgeSeconds":1800}`, 1, 0, nil},
		{"no bounded lifetime", `{"healthy":true,"warmAllowed":true,"capacityLimit":2,"warmSlots":1}`, 1, 0, nil},
		{"no capacity ceiling", `{"healthy":true,"warmAllowed":true,"warmSlots":1,"maxIdleAgeSeconds":1800}`, 1, 0, nil},
		{"warm blocked", `{"healthy":true,"warmAllowed":false}`, 1, 1, []bool{false}},
		{"field missing", `{"healthy":true}`, 1, 1, []bool{false}},
		{"warm blocked without jobs", `{"healthy":true,"warmAllowed":false}`, 1, 0, nil},
		{"zero warm target with jobs", `{"healthy":true,"warmAllowed":true}`, 0, 1, []bool{false}},
		{"zero warm target without jobs", `{"healthy":true,"warmAllowed":true}`, 0, 0, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			var createdWarm []bool
			var reports []int
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				switch r.URL.Path {
				case "/api/v1/workers":
					_ = json.NewEncoder(w).Encode([]workerResponse{})
				case "/api/v1/pools/p/health":
					_, _ = w.Write([]byte(tc.health))
				case "/api/v1/pools/p/scale-admission":
					var in struct {
						Target int
						Warm   bool
					}
					_ = json.NewDecoder(r.Body).Decode(&in)
					if !in.Warm {
						reports = append(reports, in.Target)
					}
					_, _ = w.Write([]byte(`{"enabled":false,"verified":true,"healthy":true}`))
				case "/api/v1/pools/p/scale-workers":
					var in struct {
						RunnerName     string
						GitHubRunnerID int64
						Warm           bool
						RequireDemand  bool
					}
					_ = json.NewDecoder(r.Body).Decode(&in)
					if in.RequireDemand {
						t.Error("fair admission was disabled")
					}
					createdWarm = append(createdWarm, in.Warm)
					_ = json.NewEncoder(w).Encode(workerResponse{
						ID: in.RunnerName, PoolID: "p", State: "provisioning",
						RunnerName: in.RunnerName, GitHubRunnerID: in.GitHubRunnerID,
					})
				default:
					http.NotFound(w, r)
				}
			}))
			defer server.Close()
			gh := &fakeScaleSetRunnerClient{jit: &scaleset.RunnerScaleSetJitRunnerConfig{
				Runner: &scaleset.RunnerReference{ID: 25}, EncodedJITConfig: "jit",
			}}
			s := &scaler{
				min: tc.minIdle, max: 3, github: gh, logger: slog.Default(),
				hub: runnerHubClient{base: server.URL, poolID: "p", http: server.Client()},
			}
			got, err := s.HandleDesiredRunnerCount(context.Background(), tc.jobs)
			mu.Lock()
			defer mu.Unlock()
			if err != nil || got != len(tc.wantWarm) || !slices.Equal(createdWarm, tc.wantWarm) || gh.generateCalls != got {
				t.Fatalf("count=%d err=%v warm=%v JIT calls=%d; want warm=%v", got, err, createdWarm, gh.generateCalls, tc.wantWarm)
			}
			wantReports := []int(nil)
			if tc.jobs > 0 {
				wantReports = []int{tc.jobs, 0}
			}
			if !slices.Equal(reports, wantReports) {
				t.Fatalf("admission demand=%v; want %v", reports, wantReports)
			}
		})
	}
}

type rotationGitHub struct {
	fakeScaleSetRunnerClient
}

func (g *rotationGitHub) RemoveRunner(ctx context.Context, id int64) error {
	_ = g.fakeScaleSetRunnerClient.RemoveRunner(ctx, id)
	if id == 5 {
		return scaleset.JobStillRunningError
	}
	return nil
}

func TestIdleAgeRotationSkipsBusyAndReplacesOldReadyWorker(t *testing.T) {
	now := time.Now()
	old := now.Add(-5 * time.Minute)
	workers := []workerResponse{
		{ID: "1", RunnerName: "rotate", GitHubRunnerID: 1, State: "ready", RegisteredAt: old},
		{ID: "2", RunnerName: "young", GitHubRunnerID: 2, State: "ready", RegisteredAt: now},
		{ID: "3", RunnerName: "busy", GitHubRunnerID: 3, State: "busy", RegisteredAt: old},
		{ID: "4", RunnerName: "assigned", GitHubRunnerID: 4, State: "ready", RegisteredAt: old, AcquiredAt: old},
		{ID: "5", RunnerName: "github-busy", GitHubRunnerID: 5, State: "ready", RegisteredAt: old.Add(-time.Second)},
	}
	for i := range workers {
		workers[i].PoolID = "p"
	}
	var mu sync.Mutex
	var retired []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch r.URL.Path {
		case "/api/v1/workers":
			_ = json.NewEncoder(w).Encode(workers)
		case "/api/v1/pools/p/health":
			_, _ = w.Write([]byte(`{"healthy":true,"warmAllowed":true,"capacityLimit":5,"warmSlots":1,"maxIdleAgeSeconds":90}`))
		case "/api/v1/pools/p/scale-admission":
			_ = json.NewEncoder(w).Encode(scaleAdmissionResponse{Verified: true, Healthy: true})
		case "/api/v1/scale-events":
			var event scaleEvent
			_ = json.NewDecoder(r.Body).Decode(&event)
			if event.State != "idle-removed" || event.Detail != "scale-set runner exceeded maximum idle age" {
				t.Errorf("unexpected event %+v", event)
			}
			retired = append(retired, event.RunnerName)
		case "/api/v1/pools/p/scale-workers":
			var in struct {
				RunnerName string
				Warm       bool
			}
			_ = json.NewDecoder(r.Body).Decode(&in)
			if !in.Warm {
				t.Error("idle replacement should be warm capacity")
			}
			_ = json.NewEncoder(w).Encode(workerResponse{
				ID: "replacement", PoolID: "p", RunnerName: in.RunnerName, GitHubRunnerID: 25, State: "provisioning",
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	gh := &rotationGitHub{}
	gh.jit = &scaleset.RunnerScaleSetJitRunnerConfig{Runner: &scaleset.RunnerReference{ID: 25}, EncodedJITConfig: "jit"}
	s := &scaler{
		min: 2, max: 5, github: gh, logger: slog.Default(),
		hub: runnerHubClient{base: server.URL, poolID: "p", http: server.Client()},
	}
	got, err := s.HandleDesiredRunnerCount(context.Background(), 3)
	mu.Lock()
	defer mu.Unlock()
	if err != nil || got != 5 || !slices.Equal(retired, []string{"rotate"}) ||
		!slices.Equal(gh.removeCalls, []int64{5, 1}) || gh.generateCalls != 1 {
		t.Fatalf("count=%d err=%v retired=%v removed=%v replacements=%d", got, err, retired, gh.removeCalls, gh.generateCalls)
	}
}

func TestRestartAdoptsWarmOwnerWithoutDuplicateJIT(t *testing.T) {
	for _, state := range []string{"provisioning", "registering", "ready"} {
		t.Run(state, func(t *testing.T) {
			worker := workerResponse{ID: "existing", PoolID: "p", RunnerName: "warm", GitHubRunnerID: 17, State: state, Warm: true, RegisteredAt: time.Now()}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/v1/workers":
					_ = json.NewEncoder(w).Encode([]workerResponse{worker})
				case "/api/v1/pools/p/health":
					// Even if a stale health read suggests room, use the durable owner.
					_, _ = w.Write([]byte(`{"healthy":true,"warmAllowed":true,"warmSlots":1,"capacityLimit":4,"maxIdleAgeSeconds":1800}`))
				default:
					t.Errorf("unexpected request %s", r.URL.Path)
					http.NotFound(w, r)
				}
			}))
			defer server.Close()
			journal := registrationJournal(t.TempDir())
			if err := journal.save(registration{Name: "warm", ID: 17}); err != nil {
				t.Fatal(err)
			}
			gh := &fakeScaleSetRunnerClient{}
			s := &scaler{min: 1, max: 4, journal: journal, github: gh, logger: slog.Default(), hub: runnerHubClient{poolID: "p", base: server.URL, http: server.Client()}}
			if err := s.syncActiveWorkers(t.Context()); err != nil {
				t.Fatal(err)
			}
			if err := s.Scale(t.Context(), &scaleset.RunnerScaleSetMessage{Statistics: &scaleset.RunnerScaleSetStatistic{}}); err != nil {
				t.Fatal(err)
			}
			if err := s.Scale(t.Context(), nil); err != nil {
				t.Fatal(err)
			}
			if s.count() != 1 || gh.generateCalls != 0 || len(gh.removeCalls) != 0 {
				t.Fatalf("active=%d generated=%d removed=%v", s.count(), gh.generateCalls, gh.removeCalls)
			}
		})
	}
}

func TestWarmOptOutStillAsksGitHubBeforeCleanup(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/workers":
			_, _ = w.Write([]byte(`[{"id":"w","poolId":"p","runnerName":"warm","githubRunnerId":9,"state":"ready","warm":true}]`))
		case "/api/v1/pools/p/health":
			_, _ = w.Write([]byte(`{"healthy":true,"warmAllowed":false,"warmSlots":0,"capacityLimit":4}`))
		default:
			t.Errorf("unexpected request while GitHub reports a job: %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	gh := &fakeScaleSetRunnerClient{removeErr: scaleset.JobStillRunningError}
	s := &scaler{min: 0, max: 4, github: gh, logger: slog.Default(), hub: runnerHubClient{poolID: "p", base: server.URL, http: server.Client()}}
	n, err := s.HandleDesiredRunnerCount(t.Context(), 0)
	if err != nil || n != 1 || !slices.Equal(gh.removeCalls, []int64{9}) || gh.generateCalls != 0 {
		t.Fatalf("count=%d err=%v removed=%v generated=%d", n, err, gh.removeCalls, gh.generateCalls)
	}
}

func TestWarmFullReserve409CleansGeneratedJITRunner(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/workers":
			_, _ = w.Write([]byte(`[]`))
		case "/api/v1/pools/p/health":
			_, _ = w.Write([]byte(`{"healthy":true,"warmAllowed":true,"capacityLimit":2,"warmSlots":1,"maxIdleAgeSeconds":1800}`))
		case "/api/v1/pools/p/scale-admission":
			_ = json.NewEncoder(w).Encode(scaleAdmissionResponse{Verified: true, Healthy: true})
		case "/api/v1/pools/p/scale-workers":
			w.WriteHeader(http.StatusConflict)
			_, _ = w.Write([]byte(`{"error":"warm reserve is full"}`))
		default:
			t.Errorf("unexpected request %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	gh := &fakeScaleSetRunnerClient{jit: &scaleset.RunnerScaleSetJitRunnerConfig{
		Runner: &scaleset.RunnerReference{ID: 33}, EncodedJITConfig: "jit",
	}}
	s := &scaler{min: 1, max: 2, github: gh, logger: slog.Default(), hub: runnerHubClient{poolID: "p", base: server.URL, http: server.Client()}}
	n, err := s.HandleDesiredRunnerCount(t.Context(), 0)
	if err != nil || n != 0 || gh.generateCalls != 1 || !slices.Equal(gh.removeCalls, []int64{33}) {
		t.Fatalf("count=%d err=%v generated=%d removed=%v", n, err, gh.generateCalls, gh.removeCalls)
	}
}

func TestTransientPoolHealthErrorPreservesWarmCapacity(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/workers":
			_, _ = w.Write([]byte(`[{"id":"w1","poolId":"p","runnerName":"warm-1","githubRunnerId":11,"state":"ready","warm":true}]`))
		case "/api/v1/pools/p/health":
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"error":"transient"}`))
		case "/api/v1/pools/p/scale-admission":
			_, _ = w.Write([]byte(`{"enabled":false}`))
		default:
			t.Errorf("unexpected request %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	gh := &fakeScaleSetRunnerClient{}
	s := &scaler{min: 1, max: 3, github: gh, logger: slog.Default(), hub: runnerHubClient{poolID: "p", base: server.URL, http: server.Client()}}
	n, err := s.HandleDesiredRunnerCount(t.Context(), 0)
	if err != nil || n != 1 || len(gh.removeCalls) != 0 || gh.generateCalls != 0 {
		t.Fatalf("warm reserve shrunk on health error: count=%d err=%v removed=%v generated=%d", n, err, gh.removeCalls, gh.generateCalls)
	}
	if _, err := s.HandleDesiredRunnerCount(t.Context(), 2); err == nil {
		t.Fatal("expected error when assigned jobs exceed active runners during health failure")
	}
}
