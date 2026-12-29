package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/eutelic/runnerhub/internal/agent"
	"github.com/eutelic/runnerhub/internal/agenthub"
	"github.com/eutelic/runnerhub/internal/auth"
	cachepkg "github.com/eutelic/runnerhub/internal/cache"
	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/fleet"
	"github.com/eutelic/runnerhub/internal/githubrunner"
	"github.com/eutelic/runnerhub/internal/policy"
	"github.com/eutelic/runnerhub/internal/provider"
	"github.com/eutelic/runnerhub/internal/scheduler"
	"github.com/eutelic/runnerhub/internal/store"
	"github.com/eutelic/runnerhub/internal/telemetry"
	"log"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"
)

type failingCommandStore struct {
	store.Store
	fail bool
}

func (s *failingCommandStore) EnqueueCommand(ctx context.Context, hostID string, c agent.Command) error {
	if s.fail {
		return errors.New("write 10.9.8.6: /run/private/control.db is full")
	}
	return s.Store.EnqueueCommand(ctx, hostID, c)
}

type apiFakeGH struct {
	deleted   []int64
	deleteErr error
}

func (g *apiFakeGH) GenerateJITConfig(_ context.Context, r githubrunner.JITConfigRequest) (githubrunner.JITConfig, error) {
	return githubrunner.JITConfig{RunnerID: 77, RunnerName: r.RunnerName, EncodedConfig: "jit-secret"}, nil
}
func (g *apiFakeGH) GetRunner(context.Context, core.GitHubScope, int64) (githubrunner.Runner, error) {
	return githubrunner.Runner{}, githubrunner.ErrNotFound
}
func (g *apiFakeGH) DeleteRunner(_ context.Context, _ core.GitHubScope, id int64) error {
	g.deleted = append(g.deleted, id)
	return g.deleteErr
}

type apiFakeCatalog struct{}

func (apiFakeCatalog) ListRepositories(context.Context, core.GitHubScope) ([]githubrunner.Repository, error) {
	return []githubrunner.Repository{{ID: 1, FullName: "acme/app", Private: true}}, nil
}
func (apiFakeCatalog) GetRepository(_ context.Context, owner, name string) (githubrunner.Repository, error) {
	return githubrunner.Repository{ID: 1, FullName: owner + "/" + name, Private: true}, nil
}
func (apiFakeCatalog) ListRunnerGroups(context.Context, string) ([]githubrunner.RunnerGroup, error) {
	return nil, nil
}
func (apiFakeCatalog) GetRunnerGroup(context.Context, string, int64) (githubrunner.RunnerGroup, error) {
	return githubrunner.RunnerGroup{}, nil
}
func (apiFakeCatalog) ListRunnerGroupRepositories(context.Context, string, int64) ([]githubrunner.Repository, error) {
	return nil, nil
}
func TestCreateWorkerCleansGitHubRunnerWhenCommandPersistenceFails(t *testing.T) {
	ctx := context.Background()
	raw, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	st := &failingCommandStore{Store: raw}
	hub, err := agenthub.New(st, "0123456789abcdef", "0123456789abcdef0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	enrolled, err := hub.Enroll(ctx, "0123456789abcdef", agent.EnrollRequest{Name: "host", Provider: "docker", Capabilities: provider.Capabilities{Provider: "docker", Capacity: core.Resources{CPUMillis: 4000, MemoryBytes: 8 << 30}, IsolationModes: []core.IsolationMode{core.IsolationContainerTrusted}, Labels: map[string]string{"isolation.container-trusted": "true"}}})
	if err != nil {
		t.Fatal(err)
	}
	if enrolled.HostID == "" {
		t.Fatal("missing host id")
	}
	pool := core.RunnerPool{ID: "pool", Name: "secure", Scope: core.GitHubScope{Kind: core.ScopeRepository, Owner: "acme", Repository: "app"}, Labels: []string{"secure"}, Isolation: core.IsolationContainerTrusted, Resources: core.Resources{CPUMillis: 1000, MemoryBytes: 1 << 30}, MaxConcurrency: 1, RunnerGroupID: 1, Image: "img"}
	if err := st.UpsertPool(ctx, pool); err != nil {
		t.Fatal(err)
	}
	gh := &apiFakeGH{deleteErr: errors.New("dial tcp 10.9.8.7:443: open /run/private/app.pem")}
	svc := &Service{Store: st, GitHub: gh, Catalog: apiFakeCatalog{}, Hub: hub, Scheduler: scheduler.Scheduler{Store: st}, Policy: policy.Engine{AllowedImages: map[string]struct{}{"img": {}}}}
	st.fail = true
	var logged bytes.Buffer
	previous := log.Writer()
	log.SetOutput(&logged)
	defer log.SetOutput(previous)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/pools/pool/workers", bytes.NewBufferString(`{"repository":"acme/app"}`))
	req.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()
	svc.Handler().ServeHTTP(rr, req)
	if rr.Code != http.StatusInternalServerError {
		t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
	}
	if len(gh.deleted) != 1 || gh.deleted[0] != 77 {
		t.Fatalf("GitHub cleanup=%v", gh.deleted)
	}
	workers, err := st.ListWorkers(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(workers) != 1 || workers[0].State != core.WorkerFailed {
		t.Fatalf("worker state=%+v", workers)
	}
	for _, text := range []string{workers[0].FailureReason, rr.Body.String()} {
		if !strings.Contains(text, "see the RunnerHub server log") || strings.Contains(text, "10.9.8.6") || strings.Contains(text, "/run/private") {
			t.Errorf("no usable or private reason: %s", text)
		}
	}
	events, err := st.ListAudit(ctx, 10)
	if err != nil || len(events) != 2 || events[1].Action != "request_worker" || events[0].Action != "remove_refused_runner" || !strings.Contains(events[0].SafeDetail, "GitHub runner 77") || !strings.Contains(events[0].SafeDetail, "The GitHub lookup failed") {
		t.Fatalf("audit=%+v err=%v", events, err)
	}
	for where, text := range map[string]string{"reply": rr.Body.String(), "removal audit": events[0].SafeDetail, "request audit": events[1].SafeDetail} {
		if strings.Contains(text, "10.9.8.6") || strings.Contains(text, "10.9.8.7") || strings.Contains(text, "/run/private") {
			t.Errorf("%s has a raw error, GitHub's or the store's: %s", where, text)
		}
	}
	if !strings.Contains(logged.String(), gh.deleteErr.Error()) {
		t.Errorf("server log lacks the raw error: %s", logged.String())
	}
}
func TestCacheOversizeReturns413(t *testing.T) {
	cache := &cachepkg.Store{Root: t.TempDir(), MaxBytes: 4}
	svc := &Service{Cache: cache}
	req := httptest.NewRequest(http.MethodPut, "/api/v1/cache", bytes.NewBufferString("hello"))
	rr := httptest.NewRecorder()
	svc.Handler().ServeHTTP(rr, req)
	if rr.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
	}
}
func TestUnexpectedProviderDeletionMarksWorkerFailed(t *testing.T) {
	ctx := context.Background()
	st, _ := store.OpenSQLite(":memory:")
	defer st.Close()
	wk := core.Worker{ID: "w", State: core.WorkerReady, UpdatedAt: time.Now().UTC()}
	_ = st.UpsertWorker(ctx, wk)
	svc := &Service{Store: st}
	state := provider.WorkerState{State: core.WorkerDeleted}
	if err := svc.HandleAgentResult(ctx, "host", agent.CommandResult{WorkerID: "w", OK: true, State: &state}); err != nil {
		t.Fatal(err)
	}
	got, _ := st.GetWorker(ctx, "w")
	if got.State != core.WorkerFailed || got.FailureReason == "" {
		t.Fatalf("unexpected state=%+v", got)
	}
}

func TestScaleSetStatusRoundTrip(t *testing.T) {
	ctx := context.Background()
	st, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	pool := core.RunnerPool{ID: "pool-status", Name: "status", Scope: core.GitHubScope{Kind: core.ScopeRepository, Owner: "acme", Repository: "app"}, Labels: []string{"runnerhub"}, Isolation: core.IsolationContainerTrusted, Resources: core.Resources{CPUMillis: 1000, MemoryBytes: 1 << 30}, MaxConcurrency: 1, RunnerGroupID: 1, GitHubInstallationID: 123, ScaleSetName: "runnerhub", Image: "img"}
	if err := st.UpsertPool(ctx, pool); err != nil {
		t.Fatal(err)
	}
	svc := &Service{Store: st}
	req := httptest.NewRequest(http.MethodPost, "/api/v1/scalesets/status", bytes.NewBufferString(`{"poolId":"pool-status","state":"ready"}`))
	req.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()
	svc.Handler().ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("post status=%d body=%s", rr.Code, rr.Body.String())
	}
	req = httptest.NewRequest(http.MethodGet, "/api/v1/scalesets/status", nil)
	rr = httptest.NewRecorder()
	svc.Handler().ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("get status=%d body=%s", rr.Code, rr.Body.String())
	}
	var got []scaleSetStatusResponse
	if err := json.NewDecoder(rr.Body).Decode(&got); err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].PoolID != "pool-status" || got[0].State != "ready" {
		t.Fatalf("statuses=%+v", got)
	}
}
func TestScaleSetStatusRejectsUnknownPool(t *testing.T) {
	st, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	svc := &Service{Store: st}
	req := httptest.NewRequest(http.MethodPost, "/api/v1/scalesets/status", bytes.NewBufferString(`{"poolId":"missing","state":"error","detail":"boom"}`))
	req.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()
	svc.Handler().ServeHTTP(rr, req)
	if rr.Code != http.StatusNotFound {
		t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
	}
}

func TestNormalizeConnectResourcesDefaultsAndOverrides(t *testing.T) {
	got := normalizeConnectResources(core.Resources{}, core.Resources{})
	if got.CPUMillis != 2500 || got.MemoryBytes != 4<<30 || got.DiskBytes != 20<<30 {
		t.Fatalf("defaults=%+v", got)
	}
	fallback := core.Resources{CPUMillis: 1000, MemoryBytes: 2 << 30, DiskBytes: 10 << 30}
	got = normalizeConnectResources(core.Resources{CPUMillis: 3000, MemoryBytes: 6 << 30}, fallback)
	if got.CPUMillis != 3000 || got.MemoryBytes != 6<<30 || got.DiskBytes != 10<<30 {
		t.Fatalf("override=%+v", got)
	}
}

func TestUpdatePoolResources(t *testing.T) {
	ctx := context.Background()
	st, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	pool := core.RunnerPool{ID: "pool-resources", Name: "resources", Scope: core.GitHubScope{Kind: core.ScopeRepository, Owner: "acme", Repository: "app"}, Labels: []string{"runnerhub"}, Isolation: core.IsolationContainerTrusted, Resources: core.Resources{CPUMillis: 1000, MemoryBytes: 1 << 30, DiskBytes: 20 << 30}, MaxConcurrency: 1, RunnerGroupID: 1}
	if err := st.UpsertPool(ctx, pool); err != nil {
		t.Fatal(err)
	}
	svc := &Service{Store: st, Catalog: apiFakeCatalog{}}
	req := httptest.NewRequest(http.MethodPatch, "/api/v1/pools/pool-resources/resources", bytes.NewBufferString(`{"resources":{"cpuMillis":2500,"memoryBytes":4294967296},"maxConcurrency":2}`))
	req.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()
	svc.Handler().ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
	}
	got, err := st.GetPool(ctx, "pool-resources")
	if err != nil {
		t.Fatal(err)
	}
	if got.Resources.CPUMillis != 2500 || got.Resources.MemoryBytes != 4<<30 || got.Resources.DiskBytes != 20<<30 || got.MaxConcurrency != 2 {
		t.Fatalf("pool=%+v", got)
	}
	if got.LearningResetAt.IsZero() {
		t.Fatalf("resource change did not reset learning: %+v", got)
	}
}

func TestRuntimeHealthEndpointSeparatesRuntimeEvidenceFromListenerState(t *testing.T) {
	ctx := context.Background()
	st, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	now := time.Now().UTC()
	pool := core.RunnerPool{ID: "pool-runtime", Name: "runtime", Scope: core.GitHubScope{Kind: core.ScopeRepository, Owner: "acme", Repository: "app"}, Labels: []string{"runnerhub"}, Isolation: core.IsolationContainerTrusted, Resources: core.Resources{CPUMillis: 1000, MemoryBytes: 1 << 30}, MaxConcurrency: 1, RunnerGroupID: 1}
	if err := st.UpsertPool(ctx, pool); err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertWorker(ctx, core.Worker{ID: "done", PoolID: pool.ID, State: core.WorkerDeleted, RegisteredAt: now.Add(-3 * time.Minute), StartedAt: now.Add(-2 * time.Minute), CompletedAt: now.Add(-time.Minute)}); err != nil {
		t.Fatal(err)
	}
	svc := &Service{Store: st}
	svc.setScaleSetStatus(pool.ID, "ready", "listener connected")
	req := httptest.NewRequest(http.MethodGet, "/api/v1/runtime-health", nil)
	rr := httptest.NewRecorder()
	svc.Handler().ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
	}
	var got []fleet.RuntimeHealth
	if err := json.NewDecoder(rr.Body).Decode(&got); err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].PoolID != pool.ID || got[0].State != "healthy" {
		t.Fatalf("runtime=%+v", got)
	}
}

func TestScalerWorkerViewOmitsProviderDiagnostics(t *testing.T) {
	ctx := context.Background()
	st, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.UpsertWorker(ctx, core.Worker{ID: "w-secret", State: core.WorkerFailed, ProviderDiagnostics: "redacted startup evidence"}); err != nil {
		t.Fatal(err)
	}
	authm := auth.New(auth.Config{APIKeys: auth.ParseKeys("scale:scaler:listener,admin:admin:local")})
	svc := &Service{Store: st, Auth: authm}

	req := httptest.NewRequest(http.MethodGet, "/api/v1/workers", nil)
	req.Header.Set("Authorization", "Bearer scale")
	rr := httptest.NewRecorder()
	svc.Handler().ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("scaler status=%d body=%s", rr.Code, rr.Body.String())
	}
	if bytes.Contains(rr.Body.Bytes(), []byte("redacted startup evidence")) {
		t.Fatalf("scaler response exposed diagnostics: %s", rr.Body.String())
	}

	req = httptest.NewRequest(http.MethodGet, "/api/v1/workers", nil)
	req.Header.Set("Authorization", "Bearer admin")
	rr = httptest.NewRecorder()
	svc.Handler().ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("admin status=%d body=%s", rr.Code, rr.Body.String())
	}
	if !bytes.Contains(rr.Body.Bytes(), []byte("redacted startup evidence")) {
		t.Fatalf("admin response omitted diagnostics: %s", rr.Body.String())
	}
}

func TestPublisherPoolClassification(t *testing.T) {
	standard := core.RunnerPool{ScaleSetName: "runnerhub", Labels: []string{"runnerhub"}}
	if isPublisherPool(standard) {
		t.Fatal("standard pool classified as publisher")
	}
	byName := core.RunnerPool{ScaleSetName: publisherScaleSetName}
	if !isPublisherPool(byName) {
		t.Fatal("publisher scale-set name not detected")
	}
	byLabel := core.RunnerPool{Labels: []string{publisherScaleSetName}}
	if !isPublisherPool(byLabel) {
		t.Fatal("publisher label not detected")
	}
}

func TestPublisherMaxConcurrencyDefaultsToTwoAndPreservesExistingChoice(t *testing.T) {
	if got := publisherMaxConcurrency(0, nil); got != 2 {
		t.Fatalf("new publisher default=%d, want 2", got)
	}
	existing := core.RunnerPool{MaxConcurrency: 1}
	if got := publisherMaxConcurrency(0, &existing); got != 1 {
		t.Fatalf("existing publisher max=%d, want preserved 1", got)
	}
	if got := publisherMaxConcurrency(3, &existing); got != 3 {
		t.Fatalf("requested publisher max=%d, want 3", got)
	}
}

func TestNormalizePublisherResourcesDefaultsAndOverrides(t *testing.T) {
	got := normalizePublisherResources(core.Resources{}, core.Resources{})
	if got.CPUMillis != 2500 || got.MemoryBytes != 8<<30 || got.DiskBytes != 40<<30 {
		t.Fatalf("defaults=%+v", got)
	}
	fallback := core.Resources{CPUMillis: 1500, MemoryBytes: 6 << 30, DiskBytes: 30 << 30}
	got = normalizePublisherResources(core.Resources{CPUMillis: 3000, MemoryBytes: 12 << 30}, fallback)
	if got.CPUMillis != 3000 || got.MemoryBytes != 12<<30 || got.DiskBytes != 30<<30 {
		t.Fatalf("override=%+v", got)
	}
}

func TestScaleEventTreatsLateTerminalEventForDeletedWorkerAsSuccess(t *testing.T) {
	ctx := context.Background()
	st, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	now := time.Now().UTC()
	wk := core.Worker{ID: "w-late", PoolID: "pool-late", RunnerName: "runner-late", State: core.WorkerDeleted, UpdatedAt: now, CompletedAt: now.Add(-time.Second)}
	if err := st.UpsertWorker(ctx, wk); err != nil {
		t.Fatal(err)
	}
	svc := &Service{Store: st}
	req := httptest.NewRequest(http.MethodPost, "/api/v1/scale-events", bytes.NewBufferString(`{"poolId":"pool-late","runnerName":"runner-late","state":"completed","result":"succeeded"}`))
	req.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()
	svc.Handler().ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
	}
	got, err := st.GetWorker(ctx, "w-late")
	if err != nil {
		t.Fatal(err)
	}
	if got.State != core.WorkerDeleted {
		t.Fatalf("late completion resurrected worker: %+v", got)
	}
}

func TestScaleEventNormalizesCompletionBeforeStart(t *testing.T) {
	ctx := context.Background()
	st, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	started := time.Now().UTC().Add(-2 * time.Second)
	wk := core.Worker{ID: "w-skew", PoolID: "pool-skew", RunnerName: "runner-skew", State: core.WorkerBusy, StartedAt: started, RegisteredAt: started.Add(-time.Second), UpdatedAt: started}
	if err := st.UpsertWorker(ctx, wk); err != nil {
		t.Fatal(err)
	}
	svc := &Service{Store: st}
	completed := started.Add(-500 * time.Millisecond).Format(time.RFC3339Nano)
	body := fmt.Sprintf(`{"poolId":"pool-skew","runnerName":"runner-skew","state":"completed","completedAt":%q,"result":"succeeded"}`, completed)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/scale-events", bytes.NewBufferString(body))
	req.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()
	svc.Handler().ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
	}
	got, err := st.GetWorker(ctx, "w-skew")
	if err != nil {
		t.Fatal(err)
	}
	if got.CompletedAt.Before(got.StartedAt) {
		t.Fatalf("completion precedes start: start=%s completion=%s", got.StartedAt, got.CompletedAt)
	}
}

func TestRecordWorkerUsageRejectsImpossibleConfiguredUsage(t *testing.T) {
	now := time.Date(2026, 9, 24, 12, 0, 0, 0, time.UTC)
	trusted := core.Worker{Isolation: core.IsolationContainerTrusted, Resources: core.Resources{CPUMillis: 2500, MemoryBytes: 4 << 30}}
	recordWorkerUsage(&trusted, &provider.WorkerUsage{CPUMillis: 12000, MemoryBytes: 1 << 30, EnvelopeCPUMillis: 12000, EnvelopeMemoryBytes: 1 << 30}, now, true)
	if trusted.Usage.Samples != 0 || trusted.Usage.PeakCPUMillis != 0 {
		t.Fatalf("accepted impossible trusted usage: %+v", trusted.Usage)
	}
	if !trusted.Usage.UpdatedAt.Equal(now) {
		t.Fatalf("usage heartbeat not recorded: %+v", trusted.Usage)
	}

	dind := core.Worker{Isolation: core.IsolationContainerDinD, Resources: core.Resources{CPUMillis: 2500, MemoryBytes: 4 << 30}}
	recordWorkerUsage(&dind, &provider.WorkerUsage{CPUMillis: 4500, MemoryBytes: 3 << 30, EnvelopeCPUMillis: 2400, EnvelopeMemoryBytes: 2 << 30}, now, true)
	if dind.Usage.Samples != 1 || dind.Usage.PeakCPUMillis != 4500 || dind.Usage.PeakEnvelopeCPUMillis != 2400 {
		t.Fatalf("rejected valid DinD aggregate usage: %+v", dind.Usage)
	}
	recordWorkerUsage(&dind, &provider.WorkerUsage{CPUMillis: 12000, MemoryBytes: 3 << 30, EnvelopeCPUMillis: 6000, EnvelopeMemoryBytes: 2 << 30}, now.Add(time.Second), true)
	if dind.Usage.Samples != 1 || dind.Usage.PeakCPUMillis != 4500 {
		t.Fatalf("impossible DinD sample changed history: %+v", dind.Usage)
	}
}

func TestPoolRecommendationsUsePoolSpecificQueueAndCapacity(t *testing.T) {
	ctx := context.Background()
	st, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	fast := core.RunnerPool{ID: "fast", Name: "fast", Isolation: core.IsolationContainerTrusted, HostSelector: map[string]string{"lane": "fast"}, Resources: core.Resources{CPUMillis: 2500, MemoryBytes: 4 << 30}, MaxConcurrency: 1}
	slow := core.RunnerPool{ID: "slow", Name: "slow", Isolation: core.IsolationContainerTrusted, HostSelector: map[string]string{"lane": "slow"}, Resources: core.Resources{CPUMillis: 2500, MemoryBytes: 4 << 30}, MaxConcurrency: 2}
	if err := st.UpsertPool(ctx, fast); err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertPool(ctx, slow); err != nil {
		t.Fatal(err)
	}
	for _, h := range []core.Host{
		{ID: "fast-host", Name: "fast-host", Provider: "docker", State: core.HostOnline, LastSeenAt: time.Now(), Tags: map[string]string{"lane": "fast", "isolation.container-trusted": "true"}, Capacity: core.Resources{CPUMillis: 6000, MemoryBytes: 16 << 30}},
		{ID: "slow-host", Name: "slow-host", Provider: "docker", State: core.HostOnline, LastSeenAt: time.Now(), Tags: map[string]string{"lane": "slow", "isolation.container-trusted": "true"}, Capacity: core.Resources{CPUMillis: 6000, MemoryBytes: 16 << 30}},
	} {
		if err := st.UpsertHost(ctx, h); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.UpsertWorker(ctx, core.Worker{ID: "slow-worker", PoolID: "slow", HostID: "slow-host", ProviderID: "docker", Isolation: core.IsolationContainerTrusted, State: core.WorkerBusy, Resources: slow.Resources, CreatedAt: time.Now().Add(-time.Minute), UpdatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}

	metrics := &telemetry.Metrics{}
	metrics.Queue("fast", 2*time.Second)
	metrics.Queue("slow", 90*time.Second)
	svc := &Service{Store: st, Metrics: metrics}

	read := func(poolID string) map[string]any {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/pools/"+poolID+"/recommendation", nil)
		rr := httptest.NewRecorder()
		svc.Handler().ServeHTTP(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("%s status=%d body=%s", poolID, rr.Code, rr.Body.String())
		}
		var got map[string]any
		if err := json.NewDecoder(rr.Body).Decode(&got); err != nil {
			t.Fatal(err)
		}
		return got
	}
	fastRec := read("fast")
	slowRec := read("slow")
	if int(fastRec["recommended"].(float64)) != 1 {
		t.Fatalf("fast recommendation=%v", fastRec)
	}
	if int(slowRec["recommended"].(float64)) != 2 {
		t.Fatalf("slow recommendation=%v", slowRec)
	}
	if fastRec["averageQueue"] == slowRec["averageQueue"] {
		t.Fatalf("pool queue averages should differ: fast=%v slow=%v", fastRec, slowRec)
	}
	slowCapacity := slowRec["capacity"].(map[string]any)
	if int(slowCapacity["additionalWorkers"].(float64)) != 1 || int(slowCapacity["capacityLimit"].(float64)) != 2 {
		t.Fatalf("slow capacity=%v", slowCapacity)
	}
}

func TestPoolRecommendationsBatchMatchesPerPool(t *testing.T) {
	ctx := context.Background()
	st, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	svcEmpty := &Service{Store: st}
	emptyReq := httptest.NewRequest(http.MethodGet, "/api/v1/pools/recommendations", nil)
	emptyRR := httptest.NewRecorder()
	svcEmpty.Handler().ServeHTTP(emptyRR, emptyReq)
	if emptyRR.Code != http.StatusOK || strings.TrimSpace(emptyRR.Body.String()) != "{}" {
		t.Fatalf("empty batch status=%d body=%s", emptyRR.Code, emptyRR.Body.String())
	}

	now := time.Now().UTC()
	fast := core.RunnerPool{ID: "fast", Name: "fast", Isolation: core.IsolationContainerTrusted, HostSelector: map[string]string{"lane": "fast"}, Resources: core.Resources{CPUMillis: 2500, MemoryBytes: 4 << 30}, MaxConcurrency: 1, AutoTuneResources: true}
	slow := core.RunnerPool{ID: "slow", Name: "slow", Isolation: core.IsolationContainerTrusted, HostSelector: map[string]string{"lane": "slow"}, Resources: core.Resources{CPUMillis: 2500, MemoryBytes: 4 << 30}, MaxConcurrency: 2}
	for _, p := range []core.RunnerPool{fast, slow} {
		if err := st.UpsertPool(ctx, p); err != nil {
			t.Fatal(err)
		}
	}
	for _, h := range []core.Host{
		{ID: "fast-host", Name: "fast-host", Provider: "docker", State: core.HostOnline, LastSeenAt: time.Now(), Tags: map[string]string{"lane": "fast", "isolation.container-trusted": "true"}, Capacity: core.Resources{CPUMillis: 6000, MemoryBytes: 16 << 30}},
		{ID: "slow-host", Name: "slow-host", Provider: "docker", State: core.HostOnline, LastSeenAt: time.Now(), Tags: map[string]string{"lane": "slow", "isolation.container-trusted": "true"}, Capacity: core.Resources{CPUMillis: 6000, MemoryBytes: 16 << 30}},
	} {
		if err := st.UpsertHost(ctx, h); err != nil {
			t.Fatal(err)
		}
	}
	for _, wk := range []core.Worker{
		{
			ID: "slow-busy", PoolID: "slow", HostID: "slow-host", ProviderID: "docker",
			Isolation: core.IsolationContainerTrusted, State: core.WorkerBusy, Resources: slow.Resources,
			CreatedAt: now.Add(-2 * time.Minute), QueuedAt: now.Add(-90 * time.Second), StartedAt: now.Add(-60 * time.Second), UpdatedAt: now,
		},
		{
			ID: "fast-deleted", PoolID: "fast", HostID: "fast-host", ProviderID: "docker",
			Isolation: core.IsolationContainerTrusted, State: core.WorkerDeleted, Resources: fast.Resources,
			CreatedAt: now.Add(-5 * time.Minute), RegistrationStartedAt: now.Add(-4*time.Minute - 50*time.Second),
			RegisteredAt: now.Add(-4*time.Minute - 45*time.Second), QueuedAt: now.Add(-4 * time.Minute),
			StartedAt: now.Add(-3*time.Minute - 50*time.Second), CompletedAt: now.Add(-2 * time.Minute),
			UpdatedAt: now.Add(-1*time.Minute - 55*time.Second),
			Usage:     core.ResourceUsageSummary{Samples: 2, PeakCPUMillis: 1200, PeakMemoryBytes: 2 << 30},
		},
	} {
		if err := st.UpsertWorker(ctx, wk); err != nil {
			t.Fatal(err)
		}
	}

	metrics := &telemetry.Metrics{}
	metrics.Queue("fast", 2*time.Second)
	metrics.Queue("slow", 90*time.Second)
	svc := &Service{Store: st, Metrics: metrics}
	handler := svc.Handler()

	batchReq := httptest.NewRequest(http.MethodGet, "/api/v1/pools/recommendations", nil)
	batchRR := httptest.NewRecorder()
	handler.ServeHTTP(batchRR, batchReq)
	if batchRR.Code != http.StatusOK {
		t.Fatalf("batch status=%d body=%s", batchRR.Code, batchRR.Body.String())
	}
	var batch map[string]map[string]any
	if err := json.Unmarshal(batchRR.Body.Bytes(), &batch); err != nil {
		t.Fatal(err)
	}
	if len(batch) != 2 {
		t.Fatalf("expected 2 pools in batch, got %d: %+v", len(batch), batch)
	}

	normalizeQueueWindow := func(rec map[string]any) {
		lat, ok := rec["latencies"].(map[string]any)
		if !ok {
			return
		}
		if rq, ok := lat["recentQueue"].(map[string]any); ok {
			delete(rq, "windowStart")
			delete(rq, "windowEnd")
		}
	}

	for _, poolID := range []string{"fast", "slow"} {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/pools/"+poolID+"/recommendation", nil)
		rr := httptest.NewRecorder()
		handler.ServeHTTP(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("%s status=%d body=%s", poolID, rr.Code, rr.Body.String())
		}
		var single map[string]any
		if err := json.Unmarshal(rr.Body.Bytes(), &single); err != nil {
			t.Fatal(err)
		}
		gotBatch := batch[poolID]
		if gotBatch == nil {
			t.Fatalf("missing pool %s in batch response", poolID)
		}
		normalizeQueueWindow(single)
		normalizeQueueWindow(gotBatch)
		if !reflect.DeepEqual(gotBatch, single) {
			t.Fatalf("pool %s mismatch:\nbatch=%#v\nsingle=%#v", poolID, gotBatch, single)
		}
	}
}

func TestFleetVersionsIgnoresDeletedWorkers(t *testing.T) {
	ctx := context.Background()
	st, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	if err := st.UpsertPool(ctx, core.RunnerPool{ID: "p1", Name: "p1", Image: "ghcr.io/eutelic/runner:v1"}); err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertHost(ctx, core.Host{ID: "h1", Name: "h1", Provider: "docker", State: core.HostOnline, AgentVersion: "1.0.0"}); err != nil {
		t.Fatal(err)
	}
	for _, wk := range []core.Worker{
		{ID: "w-live", PoolID: "p1", HostID: "h1", State: core.WorkerBusy, Image: "ghcr.io/eutelic/runner:v1", GitHubRunnerVersion: "2.337.0"},
		{ID: "w-old", PoolID: "p1", HostID: "h1", State: core.WorkerDeleted, Image: "ghcr.io/eutelic/runner:old", GitHubRunnerVersion: "2.100.0"},
	} {
		if err := st.UpsertWorker(ctx, wk); err != nil {
			t.Fatal(err)
		}
	}

	svc := &Service{Store: st}
	req := httptest.NewRequest(http.MethodGet, "/api/v1/fleet/versions", nil)
	rr := httptest.NewRecorder()
	svc.Handler().ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("versions status=%d body=%s", rr.Code, rr.Body.String())
	}
	var body struct {
		Fleet fleet.VersionSummary `json:"fleet"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body.Fleet.RunnerVersions["2.100.0"] != 0 || body.Fleet.Images["ghcr.io/eutelic/runner:old"] != 0 {
		t.Fatalf("deleted worker leaked into fleet versions: %+v", body.Fleet)
	}
	if body.Fleet.RunnerVersions["2.337.0"] != 1 || body.Fleet.Images["ghcr.io/eutelic/runner:v1"] != 1 {
		t.Fatalf("unexpected live fleet versions: %+v", body.Fleet)
	}
}

func TestSummarizePoolLatenciesSeparatesLifecyclePhases(t *testing.T) {
	base := time.Date(2026, 9, 19, 12, 0, 0, 0, time.UTC)
	metrics := &telemetry.Metrics{}
	metrics.Queue("p", 40*time.Second)
	workers := []core.Worker{{
		PoolID: "p", State: core.WorkerDeleted, CreatedAt: base, RegistrationStartedAt: base.Add(5 * time.Second), RegisteredAt: base.Add(8 * time.Second),
		StartedAt: base.Add(50 * time.Second), CompletedAt: base.Add(2 * time.Minute), UpdatedAt: base.Add(2*time.Minute + 7*time.Second),
	}}
	got := summarizePoolLatencies("p", workers, metrics)
	if got.Queue != "40s" || got.Provision != "5s" || got.Registration != "3s" || got.Execution != "1m10s" || got.Cleanup != "7s" {
		t.Fatalf("latencies=%+v", got)
	}
}

func TestRecordWorkerUsageTracksCurrentPeakAndAverage(t *testing.T) {
	var wk core.Worker
	now := time.Date(2026, 9, 20, 2, 0, 0, 0, time.UTC)
	recordWorkerUsage(&wk, &provider.WorkerUsage{CPUMillis: 1000, MemoryBytes: 2 << 30, EnvelopeCPUMillis: 900, EnvelopeMemoryBytes: 1536 << 20}, now, true)
	recordWorkerUsage(&wk, &provider.WorkerUsage{CPUMillis: 2000, MemoryBytes: 4 << 30, EnvelopeCPUMillis: 1800, EnvelopeMemoryBytes: 3 << 30}, now.Add(time.Second), true)
	if wk.Usage.Samples != 2 {
		t.Fatalf("samples=%d", wk.Usage.Samples)
	}
	if wk.Usage.CurrentCPUMillis != 2000 || wk.Usage.PeakCPUMillis != 2000 || wk.Usage.AverageCPUMillis != 1500 {
		t.Fatalf("cpu usage=%+v", wk.Usage)
	}
	if wk.Usage.CurrentMemoryBytes != 4<<30 || wk.Usage.PeakMemoryBytes != 4<<30 || wk.Usage.AverageMemoryBytes != 3<<30 {
		t.Fatalf("memory usage=%+v", wk.Usage)
	}
	if wk.Usage.PeakEnvelopeCPUMillis != 1800 || wk.Usage.PeakEnvelopeMemoryBytes != 3<<30 {
		t.Fatalf("envelope usage=%+v", wk.Usage)
	}
}

func TestAutoTunePoolUsesObservedCompletedJobs(t *testing.T) {
	t.Run("open host", func(t *testing.T) { testAutoTunePool(t, nil) })
	t.Run("host outside its schedule", func(t *testing.T) {
		testAutoTunePool(t, &core.AvailabilitySchedule{TimeZone: "UTC", Windows: []core.ScheduleWindow{{Days: []string{"tue"}, Start: "00:00", End: "24:00"}}})
	})
}

func testAutoTunePool(t *testing.T, schedule *core.AvailabilitySchedule) {
	ctx := context.Background()
	st, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	st.Now = func() time.Time { return time.Date(2026, 1, 5, 12, 0, 0, 0, time.UTC) } // A Monday.
	pool := core.RunnerPool{ID: "auto", Name: "auto", Scope: core.GitHubScope{Kind: core.ScopeRepository, Owner: "eutelic", Repository: "runnerhub"}, Isolation: core.IsolationContainerTrusted, Resources: core.Resources{CPUMillis: 2000, MemoryBytes: 4 << 30, DiskBytes: 20 << 30}, MaxConcurrency: 2, RunnerGroupID: 1, Labels: []string{"runnerhub"}, AutoTuneResources: true}
	if err := st.UpsertPool(ctx, pool); err != nil {
		t.Fatal(err)
	}
	host := core.Host{ID: "host", Name: "host", Provider: "docker", State: core.HostOnline, LastSeenAt: time.Now(), Capacity: core.Resources{CPUMillis: 6000, MemoryBytes: 32 << 30, DiskBytes: 100 << 30}, AvailabilitySchedule: schedule}
	if err := st.UpsertHost(ctx, host); err != nil {
		t.Fatal(err)
	}
	cpu := []int64{1000, 1200, 1400, 1600, 2000}
	mem := []int64{2 << 30, 5 << 29, 3 << 30, 7 << 29, 4 << 30}
	base := time.Now().UTC().Add(-time.Hour)
	for i := range cpu {
		wk := core.Worker{ID: fmt.Sprintf("auto-%d", i), PoolID: pool.ID, HostID: host.ID, State: core.WorkerDeleted, StartedAt: base.Add(time.Duration(i) * time.Minute), CompletedAt: base.Add(time.Duration(i)*time.Minute + 30*time.Second), Usage: core.ResourceUsageSummary{PeakCPUMillis: cpu[i], PeakMemoryBytes: mem[i], Samples: 2}}
		if err := st.UpsertWorker(ctx, wk); err != nil {
			t.Fatal(err)
		}
	}
	svc := &Service{Store: st, Policy: policy.Engine{}}
	if err := svc.maybeAutoTunePool(ctx, pool.ID); err != nil {
		t.Fatal(err)
	}
	got, err := st.GetPool(ctx, pool.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Resources.CPUMillis != 2500 {
		t.Fatalf("cpu=%d, want 2500", got.Resources.CPUMillis)
	}
	if got.Resources.MemoryBytes != 5<<30 {
		t.Fatalf("memory=%d, want %d", got.Resources.MemoryBytes, int64(5<<30))
	}
}

func TestAutoTunePoolCapsCPUToFitConfiguredConcurrency(t *testing.T) {
	ctx := context.Background()
	st, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	// CPU-bound builds saturate whatever quota they get, so peak+headroom
	// would keep ratcheting. Four concurrent workers on an 8-CPU host must cap
	// the auto-sized CPU request at 2 CPU.
	pool := core.RunnerPool{ID: "ratchet", Name: "ratchet", Scope: core.GitHubScope{Kind: core.ScopeRepository, Owner: "eutelic", Repository: "runnerhub"}, Isolation: core.IsolationContainerTrusted, Resources: core.Resources{CPUMillis: 2000, MemoryBytes: 4 << 30, DiskBytes: 20 << 30}, MaxConcurrency: 4, RunnerGroupID: 1, Labels: []string{"runnerhub"}, AutoTuneResources: true}
	if err := st.UpsertPool(ctx, pool); err != nil {
		t.Fatal(err)
	}
	host := core.Host{ID: "host", Name: "host", Provider: "docker", State: core.HostOnline, LastSeenAt: time.Now(), Capacity: core.Resources{CPUMillis: 8000, MemoryBytes: 32 << 30, DiskBytes: 100 << 30}}
	if err := st.UpsertHost(ctx, host); err != nil {
		t.Fatal(err)
	}
	base := time.Now().UTC().Add(-time.Hour)
	if rec := telemetry.RecommendResources(pool, nil); rec.Ready {
		t.Fatal("empty history unexpectedly ready")
	}
	for i := 0; i < 5; i++ {
		wk := core.Worker{ID: fmt.Sprintf("ratchet-%d", i), PoolID: pool.ID, HostID: host.ID, State: core.WorkerDeleted, StartedAt: base.Add(time.Duration(i) * time.Minute), CompletedAt: base.Add(time.Duration(i)*time.Minute + 30*time.Second), Usage: core.ResourceUsageSummary{PeakCPUMillis: 2000, PeakMemoryBytes: 2 << 30, Samples: 4}}
		if err := st.UpsertWorker(ctx, wk); err != nil {
			t.Fatal(err)
		}
	}
	workers, err := st.ListWorkers(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if uncapped := telemetry.RecommendResources(pool, workers); !uncapped.Ready || uncapped.Recommended.CPUMillis <= pool.Resources.CPUMillis {
		t.Fatalf("fixture does not exercise the ceiling: %+v", uncapped)
	}
	svc := &Service{Store: st, Policy: policy.Engine{}}
	if err := svc.maybeAutoTunePool(ctx, pool.ID); err != nil {
		t.Fatal(err)
	}
	got, err := st.GetPool(ctx, pool.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Resources.CPUMillis != 2000 {
		t.Fatalf("saturated CPU ratcheted past concurrency ceiling: cpu=%d, want 2000", got.Resources.CPUMillis)
	}
	if got.Resources.MemoryBytes != 4<<30 { // too few jobs to downsize memory
		t.Fatalf("memory=%d, want %d", got.Resources.MemoryBytes, int64(4<<30))
	}
}

func TestRunnerPoolNameSanitizesRepositoryNames(t *testing.T) {
	cases := map[string]string{
		runnerPoolName("eutelic", "sample_tool"):      "eutelic-sample-tool",
		runnerPoolName("EUTELIC", "My Repo...__Name"): "eutelic-my-repo-name",
		runnerPoolName("owner", "---repo---"):         "owner-repo",
	}
	for got, want := range cases {
		if got != want {
			t.Fatalf("runnerPoolName=%q want %q", got, want)
		}
	}
}

func TestRunnerPoolNameFitsValidationLimit(t *testing.T) {
	got := runnerPoolName("owner", strings.Repeat("repo_name_", 20))
	if len(got) == 0 || len(got) > 63 {
		t.Fatalf("runnerPoolName length=%d value=%q", len(got), got)
	}
	if strings.HasPrefix(got, "-") || strings.HasSuffix(got, "-") || strings.Contains(got, "_") {
		t.Fatalf("invalid runner pool name %q", got)
	}
}

func TestResetPoolLearningPreservesWorkerHistory(t *testing.T) {
	ctx := context.Background()
	st, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	pool := core.RunnerPool{ID: "learn", Name: "learn", Isolation: core.IsolationContainerTrusted, Resources: core.Resources{CPUMillis: 2500, MemoryBytes: 4 << 30}, MaxConcurrency: 1}
	if err := st.UpsertPool(ctx, pool); err != nil {
		t.Fatal(err)
	}
	worker := core.Worker{ID: "history", PoolID: pool.ID, State: core.WorkerDeleted, StartedAt: time.Now().Add(-time.Minute), CompletedAt: time.Now().Add(-30 * time.Second), Usage: core.ResourceUsageSummary{PeakCPUMillis: 1000, PeakMemoryBytes: 2 << 30, Samples: 2}}
	if err := st.UpsertWorker(ctx, worker); err != nil {
		t.Fatal(err)
	}
	svc := &Service{Store: st}
	req := httptest.NewRequest(http.MethodPost, "/api/v1/pools/learn/learning/reset", nil)
	rr := httptest.NewRecorder()
	svc.Handler().ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
	}
	got, err := st.GetPool(ctx, pool.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.LearningResetAt.IsZero() {
		t.Fatal("learning reset timestamp was not persisted")
	}
	workers, err := st.ListWorkers(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(workers) != 1 || workers[0].ID != "history" {
		t.Fatalf("worker history changed: %+v", workers)
	}
	rec := telemetry.RecommendResources(got, workers)
	if rec.Jobs != 0 || rec.Ready {
		t.Fatalf("pre-reset sample still influenced learning: %+v", rec)
	}
}

func TestResourceLearningConfigChangeTracksExecutionEnvironment(t *testing.T) {
	base := core.RunnerPool{Resources: core.Resources{CPUMillis: 2500, MemoryBytes: 4 << 30, DiskBytes: 20 << 30}, Isolation: core.IsolationContainerTrusted, MaxConcurrency: 1, Image: "img-v1", HostSelector: map[string]string{"lane": "fast"}}
	same := base
	same.MaxConcurrency = 3
	same.AutoTuneResources = true
	if resourceLearningConfigChanged(base, same) {
		t.Fatal("concurrency/autotune toggle should not invalidate CPU/RAM learning")
	}
	changed := base
	changed.Resources.CPUMillis = 3000
	if !resourceLearningConfigChanged(base, changed) {
		t.Fatal("CPU change should invalidate learning")
	}
	changed = base
	changed.Resources.MemoryBytes = 8 << 30
	if !resourceLearningConfigChanged(base, changed) {
		t.Fatal("RAM change should invalidate learning")
	}
	changed = base
	changed.Resources.GPUs = 1
	if !resourceLearningConfigChanged(base, changed) {
		t.Fatal("GPU change should invalidate learning")
	}
	changed = base
	changed.Isolation = core.IsolationContainerDinD
	if !resourceLearningConfigChanged(base, changed) {
		t.Fatal("isolation change should invalidate learning")
	}
	changed = base
	changed.Image = "img-v2"
	if !resourceLearningConfigChanged(base, changed) {
		t.Fatal("runner image change should invalidate learning")
	}
	changed = base
	changed.HostSelector = map[string]string{"lane": "gpu"}
	if !resourceLearningConfigChanged(base, changed) {
		t.Fatal("host selector change should invalidate learning")
	}
}

func TestAutoTunePublisherIgnoresLegacyAggregateSamples(t *testing.T) {
	ctx := context.Background()
	st, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	pool := core.RunnerPool{ID: "publisher-auto", Name: "publisher-auto", Isolation: core.IsolationContainerDinD, Resources: core.Resources{CPUMillis: 2500, MemoryBytes: 8 << 30, DiskBytes: 40 << 30}, MaxConcurrency: 1, AutoTuneResources: true}
	if err := st.UpsertPool(ctx, pool); err != nil {
		t.Fatal(err)
	}
	host := core.Host{ID: "host", Name: "host", Provider: "docker", State: core.HostOnline, Tags: map[string]string{"isolation.container-dind": "true"}, Capacity: core.Resources{CPUMillis: 32000, MemoryBytes: 64 << 30, DiskBytes: 500 << 30}}
	if err := st.UpsertHost(ctx, host); err != nil {
		t.Fatal(err)
	}
	base := time.Date(2026, 9, 21, 1, 0, 0, 0, time.UTC)
	for i := 0; i < 5; i++ {
		wk := core.Worker{ID: fmt.Sprintf("legacy-pub-%d", i), PoolID: pool.ID, HostID: host.ID, Isolation: core.IsolationContainerDinD, State: core.WorkerDeleted, StartedAt: base.Add(time.Duration(i) * time.Minute), CompletedAt: base.Add(time.Duration(i)*time.Minute + 30*time.Second), JobResult: "succeeded", Resources: pool.Resources, Usage: core.ResourceUsageSummary{PeakCPUMillis: 12070, PeakMemoryBytes: 2 << 30, Samples: 2}}
		if err := st.UpsertWorker(ctx, wk); err != nil {
			t.Fatal(err)
		}
	}
	svc := &Service{Store: st, Policy: policy.Engine{}}
	if err := svc.maybeAutoTunePool(ctx, pool.ID); err != nil {
		t.Fatal(err)
	}
	got, err := st.GetPool(ctx, pool.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Resources.CPUMillis != 2500 || got.Resources.MemoryBytes != 8<<30 {
		t.Fatalf("legacy aggregate changed publisher sizing: %+v", got.Resources)
	}
}

func TestEnablingAutoTuneStartsFreshLearningWindow(t *testing.T) {
	before := core.RunnerPool{Resources: core.Resources{CPUMillis: 2500, MemoryBytes: 4 << 30}, Isolation: core.IsolationContainerTrusted, AutoTuneResources: false}
	after := before
	after.AutoTuneResources = true
	resetLearningForConfigChange(&before, &after)
	if after.LearningResetAt.IsZero() {
		t.Fatal("enabling auto-size should start a fresh learning window")
	}
}

func TestScaleSetConfigsReportsMissingInstallationMapping(t *testing.T) {
	ctx := context.Background()
	st, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	missing := core.RunnerPool{
		ID:             "pool-missing-installation",
		Name:           "Sample Tool publisher",
		Scope:          core.GitHubScope{Kind: core.ScopeRepository, Owner: "eutelic", Repository: "sample_tool"},
		Labels:         []string{publisherScaleSetName},
		Isolation:      core.IsolationContainerDinD,
		MaxConcurrency: 1,
		ScaleSetName:   publisherScaleSetName,
	}
	disabled := missing
	disabled.ID = "pool-disabled"
	disabled.ScaleSetDisabled = true
	valid := missing
	valid.ID = "pool-valid"
	valid.GitHubInstallationID = 42
	valid.ScaleSetDisabled = false
	for _, pool := range []core.RunnerPool{missing, disabled, valid} {
		if err := st.UpsertPool(ctx, pool); err != nil {
			t.Fatal(err)
		}
	}

	svc := &Service{Store: st, Catalog: apiFakeCatalog{}, Policy: policy.Engine{AllowPrivileged: true}}
	req := httptest.NewRequest(http.MethodGet, "/api/v1/scalesets/configs", nil)
	rr := httptest.NewRecorder()
	svc.Handler().ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("configs status=%d body=%s", rr.Code, rr.Body.String())
	}
	var configs []scaleSetConfigResponse
	if err := json.NewDecoder(rr.Body).Decode(&configs); err != nil {
		t.Fatal(err)
	}
	if len(configs) != 1 || configs[0].PoolID != valid.ID || configs[0].AppInstallationID != 42 {
		t.Fatalf("configs=%+v, want only valid registration", configs)
	}

	req = httptest.NewRequest(http.MethodGet, "/api/v1/scalesets/status", nil)
	rr = httptest.NewRecorder()
	svc.Handler().ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("statuses status=%d body=%s", rr.Code, rr.Body.String())
	}
	var statuses []scaleSetStatusResponse
	if err := json.NewDecoder(rr.Body).Decode(&statuses); err != nil {
		t.Fatal(err)
	}
	var got *scaleSetStatusResponse
	disabledFound := false
	for i := range statuses {
		if statuses[i].PoolID == missing.ID {
			got = &statuses[i]
		}
		if statuses[i].PoolID == disabled.ID {
			disabledFound = true
			if statuses[i].State != "disabled" || !strings.Contains(statuses[i].Detail, "re-enable") {
				t.Fatalf("disabled pool status=%+v", statuses[i])
			}
		}
	}
	if !disabledFound {
		t.Fatal("disabled pool lost its disabled status")
	}
	if got == nil || got.State != "error" || !strings.Contains(got.Detail, "GitHub App installation mapping is missing") {
		t.Fatalf("missing-installation status=%+v, all statuses=%+v", got, statuses)
	}
	route := buildPoolRoute(missing, nil, nil, *got, time.Now())
	if route.Status != "blocked" || route.Detail != got.Detail || !strings.Contains(got.Detail, "Publisher runner") {
		t.Fatalf("publisher recovery mismatch: route=%+v listener=%+v", route, got)
	}
	standard := missing
	standard.ScaleSetName, standard.Labels = "runnerhub", nil
	if !strings.Contains(missingInstallationDetail(standard), "reconnect this repository") {
		t.Fatal("standard runner lost its reconnect instructions")
	}
}
func TestUpdateHostPlacementDomain(t *testing.T) {
	ctx := context.Background()
	st, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	host := core.Host{ID: "host-1", Name: "compute", Provider: "docker", State: core.HostOnline, Capacity: core.Resources{CPUMillis: 32000}}
	if err := st.UpsertHost(ctx, host); err != nil {
		t.Fatal(err)
	}
	svc := &Service{Store: st}
	request := httptest.NewRequest(http.MethodPatch, "/api/v1/hosts/host-1", bytes.NewBufferString(`{"placementDomainId":"machine-01"}`))
	response := httptest.NewRecorder()
	svc.Handler().ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
	updated, err := st.GetHost(ctx, "host-1")
	if err != nil {
		t.Fatal(err)
	}
	if updated.PlacementDomainID != "machine-01" {
		t.Fatalf("placement domain=%q", updated.PlacementDomainID)
	}

	request = httptest.NewRequest(http.MethodPatch, "/api/v1/hosts/host-1", bytes.NewBufferString(`{"placementDomainId":""}`))
	response = httptest.NewRecorder()
	svc.Handler().ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("clear status=%d body=%s", response.Code, response.Body.String())
	}
	updated, err = st.GetHost(ctx, "host-1")
	if err != nil {
		t.Fatal(err)
	}
	if updated.PlacementDomainID != "" {
		t.Fatalf("placement domain was not cleared: %q", updated.PlacementDomainID)
	}
}
