package main

import (
	"cmp"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/actions/scaleset"
)

func TestLoadConfigRepositoryScaleSet(t *testing.T) {
	key := filepath.Join(t.TempDir(), "app.pem")
	if err := os.WriteFile(key, []byte("test-key"), 0o600); err != nil {
		t.Fatal(err)
	}

	t.Setenv("RUNNERHUB_GITHUB_URL", "https://github.com/acme/app")
	t.Setenv("RUNNERHUB_SCALESET_NAME", "runnerhub")
	t.Setenv("RUNNERHUB_POOL_ID", "pool-docker")
	t.Setenv("RUNNERHUB_CONTROL_URL", "http://127.0.0.1:8080")
	t.Setenv("RUNNERHUB_CONTROL_TOKEN", "admin")
	t.Setenv("RUNNERHUB_GITHUB_APP_CLIENT_ID", "Iv1.test")
	t.Setenv("RUNNERHUB_GITHUB_APP_INSTALLATION_ID", "1234")
	t.Setenv("RUNNERHUB_GITHUB_APP_PRIVATE_KEY_FILE", key)
	t.Setenv("RUNNERHUB_MIN_RUNNERS", "0")
	t.Setenv("RUNNERHUB_MAX_RUNNERS", "2")

	cfg, err := loadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.RegistrationURL != "https://github.com/acme/app" {
		t.Fatalf("registration URL=%q", cfg.RegistrationURL)
	}
	if cfg.ControlURL != "http://127.0.0.1:8080" {
		t.Fatalf("control URL=%q", cfg.ControlURL)
	}
	if cfg.AppInstallationID != 1234 {
		t.Fatalf("installation id=%d", cfg.AppInstallationID)
	}
	if cfg.MinRunners != 0 || cfg.MaxRunners != 2 {
		t.Fatalf("min/max=%d/%d", cfg.MinRunners, cfg.MaxRunners)
	}
	if cfg.RunnerGroup != scaleset.DefaultRunnerGroup {
		t.Fatalf("runner group=%q", cfg.RunnerGroup)
	}
}

func TestLoadConfigRejectsUnprotectedRemoteControl(t *testing.T) {
	t.Setenv("RUNNERHUB_GITHUB_URL", "https://github.com/acme/app")
	t.Setenv("RUNNERHUB_SCALESET_NAME", "runnerhub")
	t.Setenv("RUNNERHUB_POOL_ID", "pool-docker")
	t.Setenv("RUNNERHUB_CONTROL_URL", "http://runnerhub.example.com:8080")

	if _, err := loadConfig(); err == nil {
		t.Fatal("remote plain HTTP control URL was accepted")
	}
}

func TestLoadConfigRejectsInvalidRunnerBounds(t *testing.T) {
	t.Setenv("RUNNERHUB_GITHUB_URL", "https://github.com/acme/app")
	t.Setenv("RUNNERHUB_SCALESET_NAME", "runnerhub")
	t.Setenv("RUNNERHUB_POOL_ID", "pool-docker")
	t.Setenv("RUNNERHUB_CONTROL_URL", "http://127.0.0.1:8080")
	t.Setenv("RUNNERHUB_MIN_RUNNERS", "3")
	t.Setenv("RUNNERHUB_MAX_RUNNERS", "2")

	if _, err := loadConfig(); err == nil {
		t.Fatal("min runners greater than max runners was accepted")
	}
}

func TestValidateExistingScaleSet(t *testing.T) {
	set := &scaleset.RunnerScaleSet{
		ID:            8,
		RunnerGroupID: 1,
		Labels:        []scaleset.Label{{Name: "linux"}, {Name: "runnerhub"}},
	}
	want := []scaleset.Label{{Name: "runnerhub"}, {Name: "linux"}}
	if err := validateExistingScaleSet(nil, 1, want); err == nil {
		t.Fatal("missing scale set accepted")
	}
	if err := validateExistingScaleSet(set, 1, want); err != nil {
		t.Fatalf("matching scale set rejected: %v", err)
	}
	if err := validateExistingScaleSet(set, 2, want); err == nil {
		t.Fatal("runner-group mismatch accepted")
	}
	if err := validateExistingScaleSet(set, 1, []scaleset.Label{{Name: "other"}}); err == nil {
		t.Fatal("label mismatch accepted")
	}
}

func TestSyncActiveWorkersDropsFailedAndRecoversLiveWorkers(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/workers" {
			http.NotFound(w, r)
			return
		}
		if got := r.URL.Query().Get("excludeDeleted"); got != "true" {
			t.Fatalf("scale-set worker recovery did not request the indexed snapshot: %q", got)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer admin" {
			t.Fatalf("authorization=%q", got)
		}
		_ = json.NewEncoder(w).Encode([]workerResponse{
			{ID: "live-id", PoolID: "pool-docker", RunnerName: "live", State: "registering"},
			{ID: "failed-id", PoolID: "pool-docker", RunnerName: "failed", State: "failed"},
			{ID: "other-id", PoolID: "other", RunnerName: "other", State: "busy"},
		})
	}))
	defer srv.Close()

	s := &scaler{
		names: map[string]string{"stale": "stale-id"},
		hub: runnerHubClient{
			base:   srv.URL,
			token:  "admin",
			poolID: "pool-docker",
			http:   srv.Client(),
		},
	}
	if err := s.syncActiveWorkers(context.Background()); err != nil {
		t.Fatal(err)
	}
	if s.count() != 1 {
		t.Fatalf("active count=%d names=%v", s.count(), s.names)
	}
	if got := s.names["live"]; got != "live-id" {
		t.Fatalf("live worker not recovered: %v", s.names)
	}
	if _, ok := s.names["stale"]; ok {
		t.Fatalf("stale local worker was retained: %v", s.names)
	}
	if _, ok := s.names["failed"]; ok {
		t.Fatalf("failed RunnerHub worker was counted as active: %v", s.names)
	}
}

func TestHelpers(t *testing.T) {
	if !activeState("registering") || !activeState("busy") || activeState("failed") {
		t.Fatal("active worker state classification is incorrect")
	}
	if got := repoName("acme", "app"); got != "acme/app" {
		t.Fatalf("repoName=%q", got)
	}
	if err := requireProtectedURL("http://127.0.0.1:8080", false, "control"); err != nil {
		t.Fatalf("loopback HTTP rejected: %v", err)
	}
	if err := requireProtectedURL("http://runnerhub.example.com", false, "control"); err == nil {
		t.Fatal("remote HTTP accepted")
	}
}

func TestScaleAcknowledgesRecoverableJobCompletionEvent(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/v1/scale-events" {
			t.Fatalf("unexpected request %s %s", r.Method, r.URL.Path)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer admin" {
			t.Fatalf("authorization=%q", got)
		}
		var event scaleEvent
		if err := json.NewDecoder(r.Body).Decode(&event); err != nil {
			t.Fatal(err)
		}
		if event.PoolID != "pool-a" || event.RunnerName != "runner-a" || event.State != "completed" ||
			event.Repository != "acme/app" || event.WorkflowRunID != 1234 || event.JobID != "5678" ||
			event.WorkflowRef != "acme/app/.github/workflows/build.yml@main" {
			t.Fatalf("completion event identity=%+v", event)
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	s := &scaler{
		names: map[string]string{"runner-a": "worker-a"},
		hub:   runnerHubClient{base: srv.URL, token: "admin", poolID: "pool-a", http: srv.Client()},
	}
	info := &scaleset.JobCompleted{RunnerName: "runner-a", OwnerName: "acme", RepositoryName: "app", JobWorkflowRef: "acme/app/.github/workflows/build.yml@main", WorkflowRunID: 1234, JobID: "5678", JobDisplayName: "build", FinishTime: time.Now().UTC(), Result: "success"}
	message := &scaleset.RunnerScaleSetMessage{
		JobCompletedMessages: []*scaleset.JobCompleted{info},
	}
	if err := s.Scale(context.Background(), message); err != nil {
		t.Fatalf("recoverable completion callback failed: %v", err)
	}
	if got := s.count(); got != 0 {
		t.Fatalf("completed runner remains in listener state: count=%d", got)
	}
}

func TestHandleJobCompletedPropagatesRealControlPlaneConflict(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/v1/scale-events" {
			t.Fatalf("unexpected request %s %s", r.Method, r.URL.Path)
		}
		w.WriteHeader(http.StatusConflict)
		_, _ = w.Write([]byte(`{"error":"Conflict","detail":"job identity mismatch; secret-token"}`))
	}))
	defer srv.Close()
	s := &scaler{
		names: map[string]string{"runner-a": "worker-a"},
		hub:   runnerHubClient{base: srv.URL, token: "admin", poolID: "pool-a", http: srv.Client()},
	}
	info := &scaleset.JobCompleted{RunnerName: "runner-a", OwnerName: "acme", RepositoryName: "app", JobWorkflowRef: "acme/app/.github/workflows/build.yml@main", WorkflowRunID: 1234, JobID: "5678", Result: "success"}
	message := &scaleset.RunnerScaleSetMessage{
		JobCompletedMessages: []*scaleset.JobCompleted{info},
	}
	err := s.Scale(context.Background(), message)
	if !isRunnerHubConflict(err) {
		t.Fatal("control-plane identity conflict was suppressed")
	}
	if got := listenerFailureSummary(err); got != "RunnerHub scale-event conflict (409)" {
		t.Fatalf("listener diagnostic did not identify the control-plane conflict safely: %q", got)
	}
	if got := s.count(); got != 1 {
		t.Fatalf("conflicting completion removed runner from local state: count=%d", got)
	}
}

func TestAllDesiredListenersReady(t *testing.T) {
	if !allDesiredListenersReady(map[string]managedConfig{}, map[string]managedListener{}) {
		t.Fatal("zero desired listeners should be ready")
	}
	desired := map[string]managedConfig{"pool-a": {PoolID: "pool-a"}}
	if allDesiredListenersReady(desired, map[string]managedListener{}) {
		t.Fatal("missing listener reported ready")
	}
	active := map[string]managedListener{"pool-a": {ready: false}}
	if allDesiredListenersReady(desired, active) {
		t.Fatal("starting listener reported ready")
	}
	active["pool-a"] = managedListener{ready: true}
	if !allDesiredListenersReady(desired, active) {
		t.Fatal("ready listener was not recognized")
	}
	desired["pool-b"] = managedConfig{PoolID: "pool-b"}
	if allDesiredListenersReady(desired, active) {
		t.Fatal("partially ready listener set reported ready")
	}
}

func TestAllDesiredListenersReadyThirtyFourPoolMatrix(t *testing.T) {
	desired := make(map[string]managedConfig, 34)
	active := make(map[string]managedListener, 34)
	for i := 0; i < 34; i++ {
		id := fmt.Sprintf("pool-%02d", i)
		desired[id] = managedConfig{PoolID: id}
		active[id] = managedListener{ready: true}
	}
	if !allDesiredListenersReady(desired, active) {
		t.Fatal("34/34 ready listeners reported degraded")
	}
	delete(active, "pool-17")
	if allDesiredListenersReady(desired, active) {
		t.Fatal("33/34 ready listeners reported fully ready")
	}
	active["pool-17"] = managedListener{ready: false}
	if allDesiredListenersReady(desired, active) {
		t.Fatal("blocked listener reported fully ready")
	}
	for id := range active {
		delete(active, id)
	}
	if allDesiredListenersReady(desired, active) {
		t.Fatal("0/34 available listeners reported fully ready")
	}
	if !allDesiredListenersReady(map[string]managedConfig{}, map[string]managedListener{}) {
		t.Fatal("zero configured pools should not block manager readiness")
	}
}

func TestScaleSetStatusPostsPoolState(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/v1/scalesets/status" {
			t.Fatalf("unexpected request %s %s", r.Method, r.URL.Path)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer admin" {
			t.Fatalf("authorization=%q", got)
		}
		var body map[string]string
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatal(err)
		}
		if body["poolId"] != "pool-a" || body["state"] != "error" || body["detail"] != "boom" {
			t.Fatalf("body=%v", body)
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	client := runnerHubClient{base: srv.URL, token: "admin", http: srv.Client()}
	if err := client.scaleSetStatus(context.Background(), "pool-a", "error", "boom"); err != nil {
		t.Fatal(err)
	}
}

type fakeScaleSetRunnerClient struct {
	generateCalls int
	removeCalls   []int64
	jit           *scaleset.RunnerScaleSetJitRunnerConfig
	generateErr   error
	removeErr     error
	removeErrs    map[int64]error
	named         map[string]*scaleset.RunnerReference
	namedErr      error
	namedCalls    []string
}

func (f *fakeScaleSetRunnerClient) GenerateJitRunnerConfig(_ context.Context, _ *scaleset.RunnerScaleSetJitRunnerSetting, _ int) (*scaleset.RunnerScaleSetJitRunnerConfig, error) {
	f.generateCalls++
	if f.generateErr != nil {
		return nil, f.generateErr
	}
	return f.jit, nil
}

func (f *fakeScaleSetRunnerClient) GetRunner(context.Context, int) (*scaleset.RunnerReference, error) {
	return nil, scaleset.RunnerNotFoundError
}

func (f *fakeScaleSetRunnerClient) GetRunnerByName(_ context.Context, name string) (*scaleset.RunnerReference, error) {
	f.namedCalls = append(f.namedCalls, name)
	return f.named[name], f.namedErr
}

func (f *fakeScaleSetRunnerClient) RemoveRunner(_ context.Context, id int64) error {
	f.removeCalls = append(f.removeCalls, id)
	return cmp.Or(f.removeErrs[id], f.removeErr)
}

func TestHandleDesiredRunnerCountWaitsForCapacityBeforeGeneratingJIT(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/workers":
			_ = json.NewEncoder(w).Encode([]workerResponse{})
		case "/api/v1/pools/pool-docker/scale-admission":
			_ = json.NewEncoder(w).Encode(scaleAdmissionResponse{Verified: true})
		case "/api/v1/pools/pool-docker/health":
			_ = json.NewEncoder(w).Encode(poolHealthResponse{Healthy: false, Reasons: []string{"no online compatible hosts with requested capacity"}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	gh := &fakeScaleSetRunnerClient{
		jit: &scaleset.RunnerScaleSetJitRunnerConfig{
			Runner:           &scaleset.RunnerReference{ID: 123, Name: "runner"},
			EncodedJITConfig: "jit",
		},
	}
	s := &scaler{
		names:      map[string]string{},
		min:        0,
		max:        2,
		scaleSetID: 7,
		github:     gh,
		hub: runnerHubClient{
			base:   srv.URL,
			poolID: "pool-docker",
			http:   srv.Client(),
		},
		logger: slog.Default(),
	}
	got, err := s.HandleDesiredRunnerCount(context.Background(), 1)
	if err != nil {
		t.Fatal(err)
	}
	if got != 0 {
		t.Fatalf("active runners=%d, want 0", got)
	}
	if gh.generateCalls != 0 {
		t.Fatalf("generated %d JIT runners despite no capacity", gh.generateCalls)
	}
}

// The control plane reports a pool unhealthy while GitHub refuses its runner
// version. The listener then asks for no runner, so GitHub keeps the job
// queued, and it takes the job once the pool has a newer image.
func TestScaleKeepsJobsQueuedWhileRunnerVersionIsRefused(t *testing.T) {
	refused := true
	created := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/workers":
			_ = json.NewEncoder(w).Encode([]workerResponse{})
		case "/api/v1/pools/pool-a/scale-admission":
			_ = json.NewEncoder(w).Encode(scaleAdmissionResponse{Healthy: !refused, Verified: true, Reasons: []string{"GitHub refuses runner version 2.337.0"}})
		case "/api/v1/pools/pool-a/health":
			limit := 2
			if refused {
				limit = 0
			}
			_ = json.NewEncoder(w).Encode(poolHealthResponse{Healthy: !refused, CapacityLimit: &limit, Reasons: []string{"GitHub refuses runner version 2.337.0"}})
		case "/api/v1/pools/pool-a/scale-workers":
			var in struct {
				RunnerName string `json:"runnerName"`
			}
			if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
				t.Error(err)
			}
			created++
			w.WriteHeader(http.StatusAccepted)
			_ = json.NewEncoder(w).Encode(workerResponse{ID: "w1", PoolID: "pool-a", State: "requested", RunnerName: in.RunnerName, GitHubRunnerID: 123})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	gh := &fakeScaleSetRunnerClient{jit: &scaleset.RunnerScaleSetJitRunnerConfig{
		Runner: &scaleset.RunnerReference{ID: 123, Name: "runner"}, EncodedJITConfig: "jit"}}
	s := &scaler{names: map[string]string{}, max: 2, scaleSetID: 7, github: gh, logger: slog.Default(),
		hub: runnerHubClient{base: srv.URL, poolID: "pool-a", http: srv.Client()}}
	for range 3 {
		if _, err := s.HandleDesiredRunnerCount(t.Context(), 1); err != nil {
			t.Fatal(err)
		}
	}
	if gh.generateCalls != 0 || created != 0 {
		t.Fatalf("generated %d JIT configurations and %d workers for a refused runner", gh.generateCalls, created)
	}
	refused = false
	if _, err := s.HandleDesiredRunnerCount(t.Context(), 1); err != nil {
		t.Fatal(err)
	}
	if gh.generateCalls != 1 || created != 1 {
		t.Fatalf("after the update: %d JIT configurations and %d workers, want 1 and 1", gh.generateCalls, created)
	}
}

func TestScaleEmptyPollRemovesOnlyExcessIdleRunner(t *testing.T) {
	removed := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/workers":
			_ = json.NewEncoder(w).Encode([]workerResponse{
				{ID: "busy-worker", PoolID: "pool-a", RunnerName: "busy-runner", GitHubRunnerID: 101, State: "busy", JobID: "job-1", WorkflowRunID: 99},
				{ID: "idle-worker", PoolID: "pool-a", RunnerName: "idle-runner", GitHubRunnerID: 102, State: "ready", RegisteredAt: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)},
			})
		case "/api/v1/scale-events":
			var event scaleEvent
			if err := json.NewDecoder(r.Body).Decode(&event); err != nil {
				t.Fatal(err)
			}
			if event.PoolID != "pool-a" || event.RunnerName != "idle-runner" || event.GitHubRunnerID != 102 || event.State != "idle-removed" {
				t.Fatalf("scale-down event=%+v", event)
			}
			removed = true
			w.WriteHeader(http.StatusOK)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	gh := &fakeScaleSetRunnerClient{}
	s := &scaler{
		names:            map[string]string{},
		min:              0,
		max:              3,
		github:           gh,
		hasAssignedStats: true,
		lastAssignedJobs: 0,
		hub:              runnerHubClient{base: srv.URL, poolID: "pool-a", http: srv.Client()},
		logger:           slog.Default(),
	}

	if err := s.Scale(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	if !removed {
		t.Fatal("empty poll did not remove the excess idle runner")
	}
	if got := s.count(); got != 1 {
		t.Fatalf("active runner count=%d, want busy runner only", got)
	}
	if len(gh.removeCalls) != 1 || gh.removeCalls[0] != 102 {
		t.Fatalf("GitHub runner removals=%v, want [102]", gh.removeCalls)
	}
}

func TestHandleDesiredRunnerCountCleansJITRunnerOnCapacityRace(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/workers":
			_ = json.NewEncoder(w).Encode([]workerResponse{})
		case "/api/v1/pools/pool-docker/scale-admission":
			_ = json.NewEncoder(w).Encode(scaleAdmissionResponse{Verified: true})
		case "/api/v1/pools/pool-docker/health":
			_ = json.NewEncoder(w).Encode(poolHealthResponse{Healthy: true})
		case "/api/v1/pools/pool-docker/scale-workers":
			http.Error(w, `{"detail":"no compatible host capacity: resources exhausted"}`, http.StatusConflict)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	gh := &fakeScaleSetRunnerClient{
		jit: &scaleset.RunnerScaleSetJitRunnerConfig{
			Runner:           &scaleset.RunnerReference{ID: 456, Name: "runner"},
			EncodedJITConfig: "jit",
		},
	}
	s := &scaler{
		names:      map[string]string{},
		min:        0,
		max:        2,
		scaleSetID: 7,
		github:     gh,
		hub: runnerHubClient{
			base:   srv.URL,
			poolID: "pool-docker",
			http:   srv.Client(),
		},
		logger: slog.Default(),
	}
	got, err := s.HandleDesiredRunnerCount(context.Background(), 1)
	if err != nil {
		t.Fatal(err)
	}
	if got != 0 {
		t.Fatalf("active runners=%d, want 0", got)
	}
	if gh.generateCalls != 1 {
		t.Fatalf("generated JIT calls=%d, want 1", gh.generateCalls)
	}
	if len(gh.removeCalls) != 1 || gh.removeCalls[0] != 456 {
		t.Fatalf("removed runners=%v, want [456]", gh.removeCalls)
	}
}

func TestRunnerHubClientCreateSendsGitHubRunnerID(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/pools/pool-docker/scale-workers" {
			http.NotFound(w, r)
			return
		}
		var body struct {
			RunnerName     string `json:"runnerName"`
			JITConfig      string `json:"jitConfig"`
			GitHubRunnerID int64  `json:"githubRunnerId"`
			RequireDemand  *bool  `json:"requireDemand"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatal(err)
		}
		if body.RunnerName != "runner-1" || body.JITConfig != "jit" || body.GitHubRunnerID != 789 || body.RequireDemand != nil {
			t.Fatalf("body=%+v", body)
		}
		_ = json.NewEncoder(w).Encode(workerResponse{ID: "worker-1", PoolID: "pool-docker", RunnerName: body.RunnerName, State: "provisioning"})
	}))
	defer srv.Close()

	client := runnerHubClient{base: srv.URL, poolID: "pool-docker", http: srv.Client()}
	got, err := client.create(context.Background(), "runner-1", "jit", 789, false, false)
	if err != nil {
		t.Fatal(err)
	}
	if got.ID != "worker-1" {
		t.Fatalf("worker=%+v", got)
	}
}

func TestListenerRetryDelayIsBoundedAndJittered(t *testing.T) {
	first := listenerRetryDelay(1, "pool-a")
	if first < 10*time.Second || first > 12500*time.Millisecond {
		t.Fatalf("first delay=%s outside expected jitter window", first)
	}
	second := listenerRetryDelay(2, "pool-a")
	if second < 20*time.Second || second > 25*time.Second {
		t.Fatalf("second delay=%s outside expected jitter window", second)
	}
	if got := listenerRetryDelayWithJitter(1, func(int64) int64 { return 0 }); got != 10*time.Second {
		t.Fatalf("zero jitter delay=%s, want 10s", got)
	}
	if got := listenerRetryDelayWithJitter(1, func(n int64) int64 { return n - 1 }); got != 12500*time.Millisecond {
		t.Fatalf("maximum jitter delay=%s, want 12.5s", got)
	}
	if got := listenerRetryDelay(20, "pool-a"); got > 5*time.Minute {
		t.Fatalf("retry delay exceeded cap: %s", got)
	}
}

func TestChangedListenerRetiresBeforeReplacementCanStart(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cancelCalls := 0
	active := map[string]managedListener{
		"pool-a": {
			cancel: func() {
				cancelCalls++
				cancel()
			},
			fingerprint: "old-config",
			ready:       true,
		},
	}

	if !beginListenerStop(active, "pool-a") {
		t.Fatal("changed listener was not marked stopping")
	}
	running := active["pool-a"]
	if !running.stopping || running.ready {
		t.Fatalf("retiring listener state=%+v, want stopping and not ready", running)
	}
	if listenerMayStart("pool-a", active) {
		t.Fatal("replacement listener could start before old message session closed")
	}
	if beginListenerStop(active, "pool-a") {
		t.Fatal("already stopping listener was canceled twice")
	}
	if cancelCalls != 1 {
		t.Fatalf("cancel calls=%d, want one", cancelCalls)
	}

	// The manager removes the old entry only after runListener returns, after
	// its deferred MessageSession.Close has run.
	delete(active, "pool-a")
	if !listenerMayStart("pool-a", active) {
		t.Fatal("replacement remained blocked after old listener exited")
	}
	if ctx.Err() == nil {
		t.Fatal("test listener cancellation was not observed")
	}
}

func TestScaleSetSessionOwnershipSurvivesPoolReplacement(t *testing.T) {
	first := managedConfig{
		PoolID: "pool-a", RegistrationURL: "https://github.com/Eutelic/RunnerHub",
		Name: "runnerhub", AppInstallationID: 11,
	}
	replacement := managedConfig{
		PoolID: "pool-b", RegistrationURL: "https://github.com/eutelic/runnerhub/",
		Name: "RunnerHub", RunnerGroup: "Default", AppInstallationID: 22,
	}
	active := map[string]managedListener{
		first.PoolID: {identity: first.scaleSetIdentity(), ready: true},
	}
	if owner := scaleSetSessionOwner(active, replacement.scaleSetIdentity()); owner != first.PoolID {
		t.Fatalf("replacement failed to detect active owner: %q", owner)
	}
	beginListenerStop(active, first.PoolID)
	if owner := scaleSetSessionOwner(active, replacement.scaleSetIdentity()); owner != first.PoolID {
		t.Fatalf("replacement can start during session shutdown: %q", owner)
	}
	other := replacement
	other.Name = "runnerhub-publisher"
	if owner := scaleSetSessionOwner(active, other.scaleSetIdentity()); owner != "" {
		t.Fatalf("unrelated scale set is blocked by %q", owner)
	}
	delete(active, first.PoolID)
	if owner := scaleSetSessionOwner(active, replacement.scaleSetIdentity()); owner != "" {
		t.Fatalf("replacement remains blocked after release by %q", owner)
	}
}

func TestListenerMayClaimScaleSetRejectsCrossPoolOverlap(t *testing.T) {
	var statuses []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/scalesets/status" || r.Method != http.MethodPost {
			t.Errorf("unexpected status request: %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
			return
		}
		var body struct {
			PoolID string `json:"poolId"`
			State  string `json:"state"`
			Detail string `json:"detail"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode status: %v", err)
		}
		if body.PoolID != "pool-b" || body.State != "error" || !strings.Contains(body.Detail, "pool-a") {
			t.Errorf("unexpected ownership diagnostic: %+v", body)
		}
		statuses = append(statuses, body.Detail)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	first := managedConfig{PoolID: "pool-a", RegistrationURL: "https://github.com/eutelic/runnerhub", Name: "runnerhub"}
	replacement := managedConfig{PoolID: "pool-b", RegistrationURL: "https://github.com/Eutelic/RunnerHub/", Name: "RunnerHub"}
	active := map[string]managedListener{"pool-a": {identity: first.scaleSetIdentity(), ready: true}}
	hub := runnerHubClient{base: srv.URL, http: srv.Client()}
	ctx := context.Background()
	if listenerMayClaimScaleSet(ctx, hub, active, "pool-b", replacement.scaleSetIdentity()) {
		t.Fatal("replacement claimed an active GitHub message session")
	}
	beginListenerStop(active, "pool-a")
	if listenerMayClaimScaleSet(ctx, hub, active, "pool-b", replacement.scaleSetIdentity()) {
		t.Fatal("replacement claimed a session while prior listener is stopping")
	}
	other := replacement
	other.Name = "other-scale-set"
	if !listenerMayClaimScaleSet(ctx, hub, active, "pool-c", other.scaleSetIdentity()) {
		t.Fatal("unrelated scale set was blocked")
	}
	delete(active, "pool-a")
	if !listenerMayClaimScaleSet(ctx, hub, active, "pool-b", replacement.scaleSetIdentity()) {
		t.Fatal("replacement remained blocked after old listener exited")
	}
	if len(statuses) != 2 {
		t.Fatalf("status calls=%v, want two blocked-owner diagnostics", statuses)
	}
}

func TestFailedSessionCloseBlocksListenerReplacement(t *testing.T) {
	active := map[string]managedListener{
		"pool-a": {fingerprint: "old-config", ready: true},
	}
	resultErr := messageSessionCloseResult(context.Canceled, errors.New("broker returned conflict"))
	if !errors.Is(resultErr, context.Canceled) || !errors.Is(resultErr, errMessageSessionClose) {
		t.Fatalf("session close error did not preserve cancellation and close failure: %v", resultErr)
	}
	if !blockListenerOnSessionCloseFailure(active, "pool-a", resultErr) {
		t.Fatal("session close failure did not block the listener")
	}
	if listenerMayStart("pool-a", active) {
		t.Fatal("replacement listener started after message session close failed")
	}
	if running := active["pool-a"]; !running.stopping || running.ready {
		t.Fatalf("blocked listener state=%+v, want stopping and not ready", running)
	}
	if blockListenerOnSessionCloseFailure(active, "pool-a", errors.New("ordinary listener error")) {
		t.Fatal("ordinary listener error was mistaken for a session close failure")
	}
}

func TestRateLimitTrackerUsesResetAndRetryAfter(t *testing.T) {
	now := time.Now()
	resp := &http.Response{StatusCode: http.StatusForbidden, Header: make(http.Header)}
	resp.Header.Set("X-RateLimit-Resource", "actions_runner_registration")
	resp.Header.Set("X-RateLimit-Limit", "100")
	resp.Header.Set("X-RateLimit-Remaining", "0")
	resp.Header.Set("X-RateLimit-Reset", fmt.Sprintf("%d", now.Add(2*time.Minute).Unix()))
	resp.Header.Set("Retry-After", "30")
	resp.Header.Set("X-GitHub-Request-Id", "req-123")
	tracker := &githubRateLimitTracker{}
	tracker.observe(resp)
	until, ok := tracker.cooldown(now)
	if !ok || until.Before(now.Add(90*time.Second)) {
		t.Fatalf("cooldown=%s ok=%v, expected reset-based cooldown", until, ok)
	}
	detail := tracker.detail(now)
	for _, want := range []string{"resource=actions_runner_registration", "remaining=0/100", "requestId=req-123"} {
		if !strings.Contains(detail, want) {
			t.Fatalf("detail=%q missing %q", detail, want)
		}
	}
}

func TestScaleSetClientConstructionDoesNotPanicOnCustomRetries(t *testing.T) {
	// The SDK validates GitHub App credentials during client construction.
	// Use a real ephemeral RSA key so this test exercises the retry transport
	// rather than failing prematurely on an invalid placeholder credential.
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate test GitHub App key: %v", err)
	}
	privateKey := pem.EncodeToMemory(&pem.Block{
		Type:  "RSA PRIVATE KEY",
		Bytes: x509.MarshalPKCS1PrivateKey(key),
	})
	cfg := config{
		RegistrationURL:   "https://github.com/eutelic/sample-ingest",
		AppClientID:       "Iv1.test",
		AppInstallationID: 123,
		AppPrivateKey:     string(privateKey),
		rateLimit:         &githubRateLimitTracker{},
	}
	client, err := cfg.client()
	if err != nil {
		t.Fatalf("construct scale-set client: %v", err)
	}
	if client == nil {
		t.Fatal("scale-set client is nil")
	}
	if _, ok := newGitHubRetryClient(cfg.rateLimit).HTTPClient.Transport.(*http.Transport); !ok {
		t.Fatal("retry client must preserve concrete *http.Transport for actions/scaleset")
	}
}

func TestGitHubRetryClientTracksRateLimitWithoutTransportWrapper(t *testing.T) {
	tracker := &githubRateLimitTracker{}
	client := newGitHubRetryClient(tracker)
	now := time.Now()
	limited := &http.Response{StatusCode: http.StatusForbidden, Header: make(http.Header)}
	limited.Header.Set("X-RateLimit-Remaining", "0")
	limited.Header.Set("X-RateLimit-Reset", fmt.Sprintf("%d", now.Add(2*time.Minute).Unix()))
	limited.Header.Set("X-GitHub-Request-Id", "retry-test")

	retry, err := client.CheckRetry(context.Background(), limited, nil)
	if err != nil || !retry {
		t.Fatalf("rate-limited GitHub 403: retry=%v err=%v", retry, err)
	}
	if until, ok := tracker.cooldown(now); !ok || until.Before(now.Add(time.Minute)) {
		t.Fatalf("missing shared installation cooldown: until=%v active=%v", until, ok)
	}
	if got := tracker.detail(now); !strings.Contains(got, "requestId=retry-test") {
		t.Fatalf("lost GitHub rate-limit metadata: %q", got)
	}

	forbidden := &http.Response{StatusCode: http.StatusForbidden, Header: make(http.Header)}
	retry, err = client.CheckRetry(context.Background(), forbidden, nil)
	if err != nil || retry {
		t.Fatalf("ordinary GitHub 403 should not retry: retry=%v err=%v", retry, err)
	}
	tooMany := &http.Response{StatusCode: http.StatusTooManyRequests, Header: make(http.Header)}
	retry, err = client.CheckRetry(context.Background(), tooMany, nil)
	if err != nil || !retry {
		t.Fatalf("GitHub 429 should retry: retry=%v err=%v", retry, err)
	}
}

func TestGitHubCooldownWaitRespectsCancellation(t *testing.T) {
	tracker := &githubRateLimitTracker{}
	limited := &http.Response{StatusCode: http.StatusTooManyRequests, Header: make(http.Header)}
	limited.Header.Set("Retry-After", "3600")
	tracker.observe(limited)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	done := make(chan struct{})
	go func() {
		waitForGitHubCooldown(ctx, tracker, false)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("cancelled request remained blocked by GitHub rate-limit cooldown")
	}
}

func TestListenerRetryStatusRetainsRootCause(t *testing.T) {
	retry := listenerRetryState{
		attempt:     3,
		nextAttempt: time.Date(2026, 11, 4, 23, 22, 0, 0, time.UTC),
		lastFailure: "handle started job: runnerhub /api/v1/scale-events returned 404: scale-set worker not found",
	}
	detail := listenerRetryStatus(retry)
	for _, want := range []string{"attempt=3", "2026-11-04T23:22:00Z", "scale-set worker not found"} {
		if !strings.Contains(detail, want) {
			t.Fatalf("listener status lost %q: %q", want, detail)
		}
	}
	if got := listenerFailureSummary(fmt.Errorf("failed to handle stale event")); got != "listener operation failed (details withheld)" {
		t.Fatalf("unexpected failure classification: %q", got)
	}
	if got := listenerFailureSummary(fmt.Errorf("upstream 404 scale-set worker not found; Authorization: Bearer secret-token")); got != "scale-set worker not found (404)" {
		t.Fatalf("unsafe stale worker classification: %q", got)
	}
	for _, detail := range []string{"409 conflict", "403 forbidden", "429 too many requests", "network failure"} {
		got := listenerFailureSummary(fmt.Errorf("%s token=super-secret", detail))
		if strings.Contains(got, "super-secret") || strings.Contains(got, "token=") {
			t.Fatalf("credential leaked into listener diagnostics: %q", got)
		}
	}
	if got := listenerFailureSummary(nil); got != "" {
		t.Fatalf("nil failure summary = %q", got)
	}
}

func TestScaleLateStartedJobDoesNotCrashListener(t *testing.T) {
	tests := []struct {
		name          string
		eventStatus   int
		workerStatus  int
		activeWorkers []workerResponse
		wantError     bool
		wantLookup    bool
		wantTracked   bool
	}{
		{name: "stale missing worker", eventStatus: http.StatusNotFound, workerStatus: http.StatusOK, wantLookup: true},
		{
			name:          "404 but worker still active",
			eventStatus:   http.StatusNotFound,
			workerStatus:  http.StatusOK,
			activeWorkers: []workerResponse{{ID: "live", PoolID: "pool-docker", RunnerName: "runner-1", State: "busy"}},
			wantError:     true, wantLookup: true, wantTracked: true,
		},
		{
			name:         "404 and lookup unavailable",
			eventStatus:  http.StatusNotFound,
			workerStatus: http.StatusInternalServerError,
			wantError:    true, wantLookup: true, wantTracked: true,
		},
		{name: "non 404 error", eventStatus: http.StatusInternalServerError, wantError: true, wantTracked: true},
		{name: "normal started job", eventStatus: http.StatusOK, wantTracked: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var events, lookups int
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/v1/scale-events":
					events++
					if r.Method != http.MethodPost {
						t.Errorf("wrong event method: %s", r.Method)
					}
					var ev scaleEvent
					if err := json.NewDecoder(r.Body).Decode(&ev); err != nil {
						t.Errorf("decode event: %v", err)
					}
					if ev.PoolID != "pool-docker" || ev.RunnerName != "runner-1" || ev.State != "busy" {
						t.Errorf("wrong event: %+v", ev)
					}
					w.WriteHeader(tc.eventStatus)
					if tc.eventStatus != http.StatusOK {
						_, _ = w.Write([]byte(`{"detail":"scale-set worker not found"}`))
					}
				case "/api/v1/workers":
					lookups++
					if r.URL.Query().Get("excludeDeleted") != "true" {
						t.Errorf("missing indexed active-worker filter")
					}
					if tc.workerStatus != http.StatusOK {
						w.WriteHeader(tc.workerStatus)
						return
					}
					_ = json.NewEncoder(w).Encode(tc.activeWorkers)
				default:
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()
			sc := &scaler{
				names:  map[string]string{"runner-1": "old-worker"},
				hub:    runnerHubClient{base: srv.URL, poolID: "pool-docker", http: srv.Client()},
				logger: slog.Default(),
			}
			message := &scaleset.RunnerScaleSetMessage{
				JobStartedMessages: []*scaleset.JobStarted{{RunnerName: "runner-1", WorkflowRunID: 123}},
			}
			err := sc.Scale(context.Background(), message)
			if (err != nil) != tc.wantError {
				t.Fatalf("Scale err=%v, want error=%v", err, tc.wantError)
			}
			if events != 1 {
				t.Errorf("event requests=%d, want 1", events)
			}
			if (lookups != 0) != tc.wantLookup {
				t.Errorf("active-worker lookups=%d, want lookup=%v", lookups, tc.wantLookup)
			}
			sc.mu.Lock()
			_, tracked := sc.names["runner-1"]
			sc.mu.Unlock()
			if tracked != tc.wantTracked {
				t.Errorf("tracked=%v, want %v", tracked, tc.wantTracked)
			}
		})
	}
}

func TestManagedScaleSetIdentityScopeIsolation(t *testing.T) {
	base := managedConfig{
		RegistrationURL: "https://github.com/eutelic/runnerhub",
		RunnerGroup:     "Default",
		Name:            "runnerhub",
	}
	owner := base.scaleSetIdentity()
	for _, tc := range []struct {
		name string
		edit func(*managedConfig)
	}{
		{"repository", func(c *managedConfig) { c.RegistrationURL = "https://github.com/eutelic/other" }},
		{"runner group", func(c *managedConfig) { c.RunnerGroup = "isolated" }},
		{"scale set", func(c *managedConfig) { c.Name = "runnerhub-dev" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			other := base
			tc.edit(&other)
			if other.scaleSetIdentity() == owner {
				t.Fatal("different GitHub registration scope shares session ownership identity")
			}
		})
	}
	normalized := base
	normalized.RegistrationURL = " HTTPS://GITHUB.COM/EUTELIC/RUNNERHUB/ "
	normalized.RunnerGroup = " default "
	normalized.Name = " RunnerHub "
	if normalized.scaleSetIdentity() != owner {
		t.Fatalf("equivalent GitHub registration scopes differ: got %+v want %+v", normalized.scaleSetIdentity(), owner)
	}
}

func TestJobStartedForwardsScaleSetAcquisitionTime(t *testing.T) {
	for _, tc := range []struct {
		name   string
		assign time.Time
	}{
		{"recorded", time.Date(2026, 12, 3, 10, 0, 5, 0, time.UTC)},
		{"missing", time.Time{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var body map[string]any
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/api/v1/scale-events" {
					http.NotFound(w, r)
					return
				}
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Errorf("decode event: %v", err)
				}
				w.WriteHeader(http.StatusOK)
			}))
			defer srv.Close()
			sc := &scaler{
				names:  map[string]string{"runner-1": "worker-1"},
				hub:    runnerHubClient{base: srv.URL, poolID: "pool-docker", http: srv.Client()},
				logger: slog.Default(),
			}
			job := &scaleset.JobStarted{RunnerName: "runner-1"}
			job.QueueTime = time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)
			job.ScaleSetAssignTime = tc.assign
			if err := sc.HandleJobStarted(context.Background(), job); err != nil {
				t.Fatal(err)
			}
			got, present := body["acquiredAt"]
			if tc.assign.IsZero() {
				if present {
					t.Fatalf("missing acquisition time must be omitted, got %v", got)
				}
				return
			}
			if got != "2026-12-03T10:00:05Z" {
				t.Fatalf("acquiredAt = %v", got)
			}
		})
	}
}

func TestScaleEventRetriesWithoutAcquiredAtForOlderControlPlane(t *testing.T) {
	var bodies []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		bodies = append(bodies, body)
		if _, ok := body["acquiredAt"]; ok {
			http.Error(w, `{"error":"json: unknown field \"acquiredAt\""}`, http.StatusBadRequest)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	c := runnerHubClient{base: srv.URL, token: "t", poolID: "pool-1", http: srv.Client()}
	err := c.event(context.Background(), scaleEvent{RunnerName: "r", State: "started", AcquiredAt: time.Now()})
	if err != nil {
		t.Fatalf("event should succeed after dropping acquiredAt: %v", err)
	}
	if len(bodies) != 2 {
		t.Fatalf("expected one retry, got %d requests", len(bodies))
	}
	if _, ok := bodies[1]["acquiredAt"]; ok {
		t.Fatal("retry still sent acquiredAt")
	}
}

func TestScaleEventSendsRunnerRequestIDAndDropsItForOlderControlPlane(t *testing.T) {
	var bodies []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		bodies = append(bodies, body)
		for _, field := range []string{"acquiredAt", "runnerRequestId"} {
			if _, ok := body[field]; ok {
				http.Error(w, `{"error":"json: unknown field \"`+field+`\""}`, http.StatusBadRequest)
				return
			}
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	sc := &scaler{
		names:  map[string]string{"runner-1": "worker-1"},
		hub:    runnerHubClient{base: srv.URL, token: "t", poolID: "pool-1", http: srv.Client()},
		logger: slog.Default(),
	}
	job := &scaleset.JobCompleted{RunnerName: "runner-1", Result: "succeeded"}
	job.RunnerRequestID = 4242
	job.ScaleSetAssignTime = time.Date(2026, 12, 3, 10, 0, 5, 0, time.UTC)
	if err := sc.HandleJobCompleted(context.Background(), job); err != nil {
		t.Fatalf("completion must be delivered without optional evidence: %v", err)
	}
	if len(bodies) != 3 {
		t.Fatalf("expected one retry per rejected optional field, got %d requests", len(bodies))
	}
	if got := bodies[0]["runnerRequestId"]; got != float64(4242) {
		t.Fatalf("runnerRequestId = %v, want 4242", got)
	}
	if _, ok := bodies[2]["runnerRequestId"]; ok {
		t.Fatal("final retry still sent runnerRequestId")
	}
	if _, ok := bodies[2]["acquiredAt"]; ok {
		t.Fatal("final retry still sent acquiredAt")
	}
}

func TestRegistrationCooldownOnlyDelaysTokenRequests(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		now := time.Now()
		tracker := &githubRateLimitTracker{}
		h := make(http.Header)
		h.Set("X-RateLimit-Resource", "actions_runner_registration")
		h.Set("X-RateLimit-Remaining", "0")
		h.Set("X-RateLimit-Reset", fmt.Sprint(now.Add(time.Hour).Unix()))
		h.Set("Retry-After", "30")
		tracker.observe(&http.Response{StatusCode: 403, Header: h})
		tracker.observe(&http.Response{StatusCode: 200})
		if detail := tracker.detail(now); !strings.Contains(detail, "resource=actions_runner_registration") {
			t.Fatalf("lost cooldown evidence: %s", detail)
		}
		client := newGitHubRetryClient(tracker)
		for _, tc := range []struct {
			path    string
			elapsed time.Duration
		}{
			{"/messages", 30 * time.Second},
			{"/api/v3/repos/example/repo/actions/runners/registration-token", time.Hour},
		} {
			req := httptest.NewRequest(http.MethodPost, tc.path, nil)
			client.RequestLogHook(nil, req, 0)
			if got := time.Since(now); got != tc.elapsed {
				t.Errorf("%s elapsed %v, want %v", tc.path, got, tc.elapsed)
			}
		}
	})
}

func TestMalformedCooldownCannotStrandInstallation(t *testing.T) {
	now := time.Now()
	h := make(http.Header)
	h.Set("X-RateLimit-Remaining", "0")
	h.Set("X-RateLimit-Reset", fmt.Sprint(now.Add(365*24*time.Hour).Unix()))
	h.Set("Retry-After", "9999999")
	if delay := githubRetryBackoff(time.Second, time.Minute, 0, &http.Response{StatusCode: 429, Header: h}); delay != time.Second {
		t.Fatalf("implausible request delay %v", delay)
	}
	tracker := &githubRateLimitTracker{}
	tracker.observe(&http.Response{StatusCode: 403, Header: h})
	if until, limited := tracker.cooldown(now); limited {
		t.Fatalf("implausible installation cooldown until %v", until)
	}
}

func TestJobEventsNameTheGitHubRunner(t *testing.T) {
	var events []scaleEvent
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		var event scaleEvent
		_ = json.NewDecoder(r.Body).Decode(&event)
		events = append(events, event)
	}))
	defer srv.Close()
	sc := &scaler{names: map[string]string{}, logger: slog.Default(), hub: runnerHubClient{base: srv.URL, token: "t", poolID: "p", http: srv.Client()}}
	if err := sc.HandleJobStarted(t.Context(), &scaleset.JobStarted{RunnerID: 42, RunnerName: "r"}); err != nil {
		t.Fatal(err)
	}
	if err := sc.HandleJobCompleted(t.Context(), &scaleset.JobCompleted{RunnerID: 42, RunnerName: "r", Result: "succeeded"}); err != nil {
		t.Fatal(err)
	}
	if len(events) != 2 || events[0].State != "busy" || events[0].GitHubRunnerID != 42 || events[1].State != "completed" || events[1].GitHubRunnerID != 42 {
		t.Errorf("events %+v", events)
	}
}
