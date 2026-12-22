package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/githubrunner"
	"github.com/eutelic/runnerhub/internal/store"
)

func TestMatchWorkflowJobRequiresConsistentAssignedRunnerAndName(t *testing.T) {
	wk := core.Worker{RunnerName: "runnerhub-abc", JobName: "test"}
	jobs := []githubrunner.WorkflowJob{
		{ID: 1, Name: "test", RunnerName: "runnerhub-other"},
		{ID: 2, Name: "different display name", RunnerName: "runnerhub-abc"},
	}
	if got, ok := matchWorkflowJob(wk, jobs); ok {
		t.Fatalf("mismatched runner/name was accepted: %+v", got)
	}
	jobs[1].Name = "test"
	got, ok := matchWorkflowJob(wk, jobs)
	if !ok || got.ID != 2 {
		t.Fatalf("exact assigned runner not matched: %+v ok=%v", got, ok)
	}
}

func TestSummarizeWorkflowJobStepProgress(t *testing.T) {
	wk := core.Worker{ID: "worker-1", WorkflowRunID: 77}
	job := githubrunner.WorkflowJob{
		ID: 123, Status: "in_progress",
		Steps: []githubrunner.JobStep{
			{Name: "Set up job", Status: "completed", Conclusion: "success"},
			{Name: "Run tests", Status: "in_progress"},
			{Name: "Complete job", Status: "queued"},
		},
	}
	got := summarizeWorkflowJob(wk, job)
	if !got.Available || got.CompletedSteps != 1 || got.TotalSteps != 3 || got.Percent != 33 || got.CurrentStep != "Run tests" {
		t.Fatalf("unexpected progress: %+v", got)
	}
}

type progressMockBackend struct {
	mu           sync.Mutex
	delay        time.Duration
	inFlight     atomic.Int32
	maxInFlight  atomic.Int32
	listCalls    map[int64]int
	attemptCalls map[string]int
	jobsByKey    map[string][]githubrunner.WorkflowJob
}

func (b *progressMockBackend) GenerateJITConfig(context.Context, githubrunner.JITConfigRequest) (githubrunner.JITConfig, error) {
	return githubrunner.JITConfig{}, nil
}

func (b *progressMockBackend) GetRunner(context.Context, core.GitHubScope, int64) (githubrunner.Runner, error) {
	return githubrunner.Runner{}, nil
}

func (b *progressMockBackend) DeleteRunner(context.Context, core.GitHubScope, int64) error {
	return nil
}

func (b *progressMockBackend) trackFlight() func() {
	cur := b.inFlight.Add(1)
	for {
		prev := b.maxInFlight.Load()
		if cur <= prev || b.maxInFlight.CompareAndSwap(prev, cur) {
			break
		}
	}
	if b.delay > 0 {
		time.Sleep(b.delay)
	}
	return func() {
		b.inFlight.Add(-1)
	}
}

func (b *progressMockBackend) ListWorkflowJobs(_ context.Context, _ core.GitHubScope, runID int64) ([]githubrunner.WorkflowJob, error) {
	done := b.trackFlight()
	defer done()
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.listCalls == nil {
		b.listCalls = map[int64]int{}
	}
	b.listCalls[runID]++
	key := fmt.Sprintf("%d:0", runID)
	return append([]githubrunner.WorkflowJob(nil), b.jobsByKey[key]...), nil
}

func (b *progressMockBackend) GetWorkflowRun(context.Context, core.GitHubScope, int64) (githubrunner.WorkflowRunMetadata, error) {
	return githubrunner.WorkflowRunMetadata{}, nil
}

func (b *progressMockBackend) GetWorkflowRunAttempt(context.Context, core.GitHubScope, int64, int) (githubrunner.WorkflowRunMetadata, error) {
	return githubrunner.WorkflowRunMetadata{}, nil
}

func (b *progressMockBackend) ListWorkflowJobsAttempt(_ context.Context, _ core.GitHubScope, runID int64, attempt int) ([]githubrunner.WorkflowJob, error) {
	done := b.trackFlight()
	defer done()
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.attemptCalls == nil {
		b.attemptCalls = map[string]int{}
	}
	key := fmt.Sprintf("%d:%d", runID, attempt)
	b.attemptCalls[key]++
	return append([]githubrunner.WorkflowJob(nil), b.jobsByKey[key]...), nil
}

func (b *progressMockBackend) GetPullRequest(context.Context, core.GitHubScope, int) (githubrunner.PullRequestMetadata, error) {
	return githubrunner.PullRequestMetadata{}, nil
}

func (b *progressMockBackend) GetRepositoryFile(context.Context, core.GitHubScope, string, string) (githubrunner.RepositoryFile, error) {
	return githubrunner.RepositoryFile{}, nil
}

func TestWorkerProgressCachesAttemptsAndFetchesGroupsConcurrently(t *testing.T) {
	ctx := context.Background()
	db, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	scope := core.GitHubScope{Kind: core.ScopeRepository, Owner: "eutelic", Repository: "runnerhub"}
	workers := []core.Worker{
		{ID: "w-deleted", State: core.WorkerDeleted, Scope: scope, WorkflowRunID: 999, WorkflowRunAttempt: 1, RunnerName: "r-del", JobName: "del"},
		{ID: "w-3", State: core.WorkerBusy, Scope: scope, WorkflowRunID: 100, WorkflowRunAttempt: 1, RunnerName: "r-100-a1", JobName: "build"},
		{ID: "w-1", State: core.WorkerBusy, Scope: scope, WorkflowRunID: 100, WorkflowRunAttempt: 2, RunnerName: "r-100-a2", JobName: "build"},
		{ID: "w-2", State: core.WorkerBusy, Scope: scope, WorkflowRunID: 100, WorkflowRunAttempt: 2, RunnerName: "r-100-a2-b", JobName: "lint"},
		{ID: "w-4", State: core.WorkerBusy, Scope: scope, WorkflowRunID: 200, WorkflowRunAttempt: 1, RunnerName: "r-200-a1", JobName: "test"},
		{ID: "w-5", State: core.WorkerBusy, Scope: scope, WorkflowRunID: 300, WorkflowRunAttempt: 0, RunnerName: "r-300", JobName: "deploy"},
		{ID: "w-6", State: core.WorkerBusy, Scope: scope, WorkflowRunID: 400, WorkflowRunAttempt: 1, RunnerName: "r-400-a1", JobName: "package"},
		{ID: "w-7", State: core.WorkerBusy, Scope: scope, WorkflowRunID: 500, WorkflowRunAttempt: 0, RunnerName: "r-500", JobName: "verify"},
	}
	for _, wk := range workers {
		if err := db.UpsertWorker(ctx, wk); err != nil {
			t.Fatal(err)
		}
	}

	backend := &progressMockBackend{
		delay: 30 * time.Millisecond,
		jobsByKey: map[string][]githubrunner.WorkflowJob{
			"100:1": {{ID: 1001, Name: "build", RunnerName: "r-100-a1", Status: "in_progress", Steps: []githubrunner.JobStep{{Name: "Attempt1", Status: "in_progress"}}}},
			"100:2": {
				{ID: 1002, Name: "build", RunnerName: "r-100-a2", Status: "in_progress", Steps: []githubrunner.JobStep{{Name: "Setup", Status: "completed"}, {Name: "Attempt2", Status: "in_progress"}}},
				{ID: 1003, Name: "lint", RunnerName: "r-100-a2-b", Status: "in_progress", Steps: []githubrunner.JobStep{{Name: "Linting", Status: "in_progress"}}},
			},
			"200:1": {{ID: 2001, Name: "test", RunnerName: "r-200-a1", Status: "in_progress", Steps: []githubrunner.JobStep{{Name: "Unit", Status: "in_progress"}}}},
			"300:0": {{ID: 3001, Name: "deploy", RunnerName: "r-300", Status: "in_progress", Steps: []githubrunner.JobStep{{Name: "Ship", Status: "in_progress"}}}},
			"400:1": {{ID: 4001, Name: "package", RunnerName: "r-400-a1", Status: "in_progress", Steps: []githubrunner.JobStep{{Name: "Pack", Status: "in_progress"}}}},
			"500:0": {{ID: 5001, Name: "verify", RunnerName: "r-500", Status: "in_progress", Steps: []githubrunner.JobStep{{Name: "Check", Status: "in_progress"}}}},
		},
	}

	svc := &Service{Store: db, GitHub: backend}
	fetch := func() []workerProgressResponse {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/api/v1/workers/progress", nil)
		rr := httptest.NewRecorder()
		svc.Handler().ServeHTTP(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("GET /api/v1/workers/progress status=%d body=%s", rr.Code, rr.Body.String())
		}
		var got []workerProgressResponse
		if err := json.Unmarshal(rr.Body.Bytes(), &got); err != nil {
			t.Fatal(err)
		}
		return got
	}

	first := fetch()
	if len(first) != 7 {
		t.Fatalf("got %d entries, want 7: %+v", len(first), first)
	}
	for i, wantID := range []string{"w-1", "w-2", "w-3", "w-4", "w-5", "w-6", "w-7"} {
		if first[i].WorkerID != wantID {
			t.Fatalf("entry %d workerId=%q, want %q", i, first[i].WorkerID, wantID)
		}
	}
	if first[0].CurrentStep != "Attempt2" || first[2].CurrentStep != "Attempt1" {
		t.Fatalf("attempt cache keys collided: w-1=%+v w-3=%+v", first[0], first[2])
	}
	maxConcurrent := backend.maxInFlight.Load()
	if maxConcurrent < 2 || maxConcurrent > 4 {
		t.Fatalf("expected bounded concurrency in [2,4], got %d", maxConcurrent)
	}
	backend.mu.Lock()
	for _, key := range []string{"100:1", "100:2", "200:1", "400:1"} {
		if backend.attemptCalls[key] != 1 {
			t.Fatalf("attemptCalls[%s]=%d, want 1", key, backend.attemptCalls[key])
		}
	}
	for _, runID := range []int64{300, 500} {
		if backend.listCalls[runID] != 1 {
			t.Fatalf("listCalls[%d]=%d, want 1", runID, backend.listCalls[runID])
		}
	}
	backend.mu.Unlock()

	// Second request within TTL must hit cache for both attempt and non-attempt runs.
	second := fetch()
	if len(second) != len(first) {
		t.Fatalf("second fetch len=%d, want %d", len(second), len(first))
	}
	backend.mu.Lock()
	for _, key := range []string{"100:1", "100:2", "200:1", "400:1"} {
		if backend.attemptCalls[key] != 1 {
			t.Fatalf("cached attemptCalls[%s]=%d, want 1", key, backend.attemptCalls[key])
		}
	}
	for _, runID := range []int64{300, 500} {
		if backend.listCalls[runID] != 1 {
			t.Fatalf("cached listCalls[%d]=%d, want 1", runID, backend.listCalls[runID])
		}
	}
	backend.mu.Unlock()
}

func TestBrokerProgressNeedsExactAttemptOrAllAttempts(t *testing.T) {
	backend := &progressMockBackend{jobsByKey: map[string][]githubrunner.WorkflowJob{
		"7:0": {{ID: 100, Name: "smoke", RunnerName: "runner"}},
		"7:2": {{ID: 42, Name: "smoke", RunnerName: "runner"}},
	}}
	svc := Service{GitHub: backend}
	w := core.Worker{RunnerName: "runner", JobName: "smoke", WorkflowRunID: 7,
		JobID: "b387886f-cb09-491b-b4ff-cf4442a90482",
		Scope: core.GitHubScope{Kind: core.ScopeRepository, Owner: "acme", Repository: "app"}}
	if _, err := svc.cachedWorkflowJobs(t.Context(), w.Scope, 7); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.cachedWorkflowJobsAttempt(t.Context(), w); err == nil {
		t.Fatal("used the latest attempt cache despite unknown broker attempt")
	}
	w.WorkflowRunAttempt = 2
	jobs, err := svc.cachedWorkflowJobsAttempt(t.Context(), w)
	if err != nil {
		t.Fatal(err)
	}
	job, ok := matchWorkflowJob(w, jobs)
	if !ok || job.ID != 42 {
		t.Fatalf("expected attempt 2 job: %+v", job)
	}
	w.GitHubJobID = "100"
	if _, ok := matchWorkflowJob(w, jobs); ok {
		t.Fatal("ignored conflicting REST identity")
	}
}

func TestBrokerDiagnosticsLinksLiveJobBeforeMetadataBackfill(t *testing.T) {
	st, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	w := core.Worker{ID: "local-worker", RunnerName: "runner", JobName: "smoke", WorkflowRunID: 7, WorkflowRunAttempt: 2,
		JobID: "b387886f-cb09-491b-b4ff-cf4442a90482", Scope: core.GitHubScope{Kind: core.ScopeRepository, Owner: "acme", Repository: "app"}}
	if err := st.UpsertWorker(t.Context(), w); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ runner, url string }{{"runner", "https://github.com/acme/app/actions/runs/7/job/42"}, {"other", ""}} {
		svc := Service{Store: st, GitHub: &progressMockBackend{jobsByKey: map[string][]githubrunner.WorkflowJob{
			"7:2": {{ID: 42, Name: "smoke", RunnerName: tc.runner, Status: "completed"}},
		}}}
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		r.SetPathValue("id", w.ID)
		rec := httptest.NewRecorder()
		svc.mcpJobDiagnostics(rec, r)
		var out mcpJobDiagnosticsResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		if rec.Code != http.StatusOK || out.JobURL != tc.url || out.JobID != w.JobID {
			t.Fatalf("diagnostics: %+v", out)
		}
	}
	persisted, err := st.GetWorker(t.Context(), w.ID)
	if err != nil || persisted.GitHubJobID != "" {
		t.Fatal("diagnostic read changed worker identity", err)
	}
}
