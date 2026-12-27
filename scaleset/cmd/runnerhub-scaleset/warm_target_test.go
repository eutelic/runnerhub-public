package main

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/actions/scaleset"
)

// warmController keeps workers like the control plane does: they survive a
// restart of either side.
type warmController struct {
	mu      sync.Mutex
	workers []workerResponse
	target  int
	down    bool
}

func (c *warmController) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.down {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	switch r.URL.Path {
	case "/api/v1/workers":
		_ = json.NewEncoder(w).Encode(c.workers)
	case "/api/v1/pools/p/health":
		unused := 0
		for _, worker := range c.workers {
			if worker.Warm && worker.State == "ready" {
				unused++
			}
		}
		_, _ = fmt.Fprintf(w, `{"healthy":true,"warmAllowed":%t,"warmTarget":%d,"warmSlots":%d,"capacityLimit":4,"maxIdleAgeSeconds":1800}`,
			c.target > 0, c.target, max(0, c.target-unused))
	case "/api/v1/pools/p/scale-admission":
		_ = json.NewEncoder(w).Encode(scaleAdmissionResponse{Verified: true, Healthy: true})
	case "/api/v1/pools/p/scale-workers":
		var in struct {
			RunnerName     string
			GitHubRunnerID int64
			Warm           bool
		}
		_ = json.NewDecoder(r.Body).Decode(&in)
		worker := workerResponse{ID: in.RunnerName, PoolID: "p", RunnerName: in.RunnerName, GitHubRunnerID: in.GitHubRunnerID,
			State: "ready", Warm: in.Warm, RegisteredAt: time.Now()}
		c.workers = append(c.workers, worker)
		_ = json.NewEncoder(w).Encode(worker)
	case "/api/v1/scale-events":
		var event scaleEvent
		_ = json.NewDecoder(r.Body).Decode(&event)
		c.workers = slices.DeleteFunc(c.workers, func(w workerResponse) bool {
			return w.RunnerName == event.RunnerName && event.State == "idle-removed"
		})
	default:
		http.NotFound(w, r)
	}
}

func (c *warmController) set(target int, down bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.target, c.down = target, down
}

func (c *warmController) count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.workers)
}

// The configured minimum is the most the pool may keep. The controller's target
// decides how much of it is used, and neither restart may add a runner.
func TestWarmTargetIsFollowedWithoutDuplicatesAcrossRestarts(t *testing.T) {
	controller := &warmController{target: 1}
	server := httptest.NewServer(controller)
	defer server.Close()
	journal := registrationJournal(t.TempDir())
	gh := &fakeScaleSetRunnerClient{jit: &scaleset.RunnerScaleSetJitRunnerConfig{
		Runner: &scaleset.RunnerReference{ID: 25}, EncodedJITConfig: "jit"}}
	var s *scaler
	startListener := func() {
		t.Helper()
		s = &scaler{min: 2, max: 4, journal: journal, github: gh, logger: slog.Default(),
			hub: runnerHubClient{poolID: "p", base: server.URL, http: server.Client()}}
		if err := s.syncActiveWorkers(t.Context()); err != nil {
			t.Fatal(err)
		}
		if err := s.Scale(t.Context(), &scaleset.RunnerScaleSetMessage{Statistics: &scaleset.RunnerScaleSetStatistic{}}); err != nil {
			t.Fatal(err)
		}
	}
	check := func(step string, workers, generated, removed int) {
		t.Helper()
		if s.count() != workers || controller.count() != workers || gh.generateCalls != generated || len(gh.removeCalls) != removed {
			t.Fatalf("%s: listener=%d controller=%d generated=%d removed=%v", step, s.count(), controller.count(), gh.generateCalls, gh.removeCalls)
		}
	}
	startListener()
	check("start", 1, 1, 0)
	for range 3 {
		startListener()
		if err := s.Scale(t.Context(), nil); err != nil {
			t.Fatal(err)
		}
	}
	check("listener restarts", 1, 1, 0)

	controller.set(1, true)
	if err := s.Scale(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
	controller.set(1, false)
	if err := s.Scale(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
	check("control plane restart", 1, 1, 0)

	gh.jit.Runner = &scaleset.RunnerReference{ID: 26}
	controller.set(2, false)
	if err := s.Scale(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
	check("raised", 2, 2, 0)
	controller.set(5, false)
	if err := s.Scale(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
	check("above the configured maximum", 2, 2, 0)

	controller.set(1, false)
	if err := s.Scale(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
	check("lowered to one", 1, 2, 1)
	controller.set(0, false)
	if err := s.Scale(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
	check("lowered to zero", 0, 2, 2)
	startListener()
	check("restart at zero", 0, 2, 2)
}
