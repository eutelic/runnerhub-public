package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/githubrunner"
	"github.com/eutelic/runnerhub/internal/store"
)

func TestWorkerQueueBackfillBatchesAndMatchesAssignedRunners(t *testing.T) {
	ctx := context.Background()
	st, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	now := time.Now().UTC()
	started := now.Add(-time.Minute)
	queued := started.Add(-20 * time.Second)
	listenerQueued := started.Add(-time.Minute)
	scope := core.GitHubScope{Kind: core.ScopeOrganization, Owner: "acme"}
	for _, wk := range []core.Worker{
		{ID: "one", RunnerName: "runner-one", WorkflowRunID: 101},
		{ID: "two", RunnerName: "runner-two", WorkflowRunID: 101},
		{ID: "invalid", RunnerName: "runner-invalid", WorkflowRunID: 101},
		{ID: "missing", RunnerName: "runner-missing", WorkflowRunID: 101},
		{ID: "other-run", RunnerName: "runner-one", WorkflowRunID: 202, WorkflowRunAttempt: 2},
		{ID: "listener", RunnerName: "runner-listener", WorkflowRunID: 101, QueuedAt: listenerQueued},
	} {
		wk.Scope, wk.Repository, wk.PoolID = scope, "acme/app", "pool"
		if wk.ID == "listener" {
			wk.PoolID = "listener-pool"
		}
		wk.JobID, wk.JobName = "b387886f-cb09-491b-b4ff-cf4442a90482", "matrix job"
		wk.State, wk.StartedAt = core.WorkerDeleted, started
		if err := st.UpsertWorker(ctx, wk); err != nil {
			t.Fatal(err)
		}
	}
	backend := &progressMockBackend{jobsByKey: map[string][]githubrunner.WorkflowJob{
		"101:0": {
			{ID: 12, Name: "matrix job", RunnerName: "unrelated", CreatedAt: listenerQueued},
			{ID: 13, Name: "other display name", RunnerName: "runner-one", CreatedAt: queued},
			{ID: 14, RunnerName: "runner-two", CreatedAt: queued},
			{ID: 15, RunnerName: "runner-invalid", CreatedAt: started.Add(time.Second)},
			{ID: 16, RunnerName: "runner-missing"},
			{ID: 17, RunnerName: "runner-listener", CreatedAt: queued},
		},
	}}
	svc := &Service{Store: st, GitHub: backend}
	before, err := st.ListWorkers(ctx)
	if err != nil {
		t.Fatal(err)
	}
	retryAfter := make(map[string]time.Time)
	svc.backfillWorkerQueueTimes(ctx, now, retryAfter)

	workers, err := st.ListWorkers(ctx)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]time.Time{"one": queued, "two": queued, "listener": listenerQueued}
	for _, worker := range workers {
		if !worker.QueuedAt.Equal(want[worker.ID]) {
			t.Errorf("worker %s queued at %v, want %v", worker.ID, worker.QueuedAt, want[worker.ID])
		}
	}
	if backend.listCalls[101] != 1 || backend.attemptCalls["202:2"] != 1 {
		t.Errorf("workflow job calls = %v, attempt calls = %v, want one per run", backend.listCalls, backend.attemptCalls)
	}
	// Runs listed successfully are not re-listed for their unmatched workers
	// once the ordinary retry delay (and the job cache) has expired.
	svc.backfillWorkerQueueTimes(ctx, now.Add(workerQueueBackfillRetry+time.Minute), retryAfter)
	if backend.listCalls[101] != 1 || backend.attemptCalls["202:2"] != 1 {
		t.Errorf("unmatched workers re-listed their runs: calls = %v, attempt calls = %v", backend.listCalls, backend.attemptCalls)
	}
	initial := summarizeRecentPoolQueue("pool", before, now)
	summary := summarizeRecentPoolQueue("pool", workers, now)
	if initial.Samples != 0 || summary.StartedJobs != 5 || summary.Samples != 2 || summary.CoveragePercent != 40 {
		t.Errorf("queue summary before = %+v, after = %+v", initial, summary)
	}
}

type queueBackfillTokenSource struct{}

func (queueBackfillTokenSource) Token(context.Context, core.GitHubScope) (string, error) {
	return "test-token", nil
}

func TestWorkerQueueBackfillGitHubErrorDoesNotAffectScaleEvent(t *testing.T) {
	ctx := context.Background()
	st, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	var calls atomic.Int32
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.URL.Path != "/repos/acme/app/actions/runs/101/jobs" || r.URL.Query().Get("filter") != "all" {
			t.Errorf("unexpected workflow jobs URL %s", r.URL)
		}
		w.Header().Set("Retry-After", "120")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer remote.Close()
	backend, err := githubrunner.NewHTTPBackendWithBaseURL(remote.Client(), queueBackfillTokenSource{}, remote.URL)
	if err != nil {
		t.Fatal(err)
	}
	svc := &Service{Store: st, GitHub: backend}
	wk := core.Worker{
		ID: "worker", RunnerName: "runner", PoolID: "pool", State: core.WorkerReady,
		Scope: core.GitHubScope{Kind: core.ScopeRepository, Owner: "acme", Repository: "app"},
	}
	if err := st.UpsertWorker(ctx, wk); err != nil {
		t.Fatal(err)
	}

	body := `{"poolId":"pool","runnerName":"runner","state":"started","workflowRunId":101,"jobId":"broker-uuid"}`
	res := httptest.NewRecorder()
	svc.scaleEvent(res, httptest.NewRequest(http.MethodPost, "/api/v1/scale-events", strings.NewReader(body)))
	if res.Code != http.StatusOK {
		t.Fatalf("scale event status = %d, body = %s", res.Code, res.Body)
	}
	if calls.Load() != 0 {
		t.Errorf("scale event made %d workflow jobs calls", calls.Load())
	}
	var before core.Worker
	if err := json.Unmarshal(res.Body.Bytes(), &before); err != nil {
		t.Fatal(err)
	}
	if before.State != core.WorkerBusy || before.StartedAt.IsZero() {
		t.Fatalf("scale event did not record the start: %+v", before)
	}

	now := time.Now().UTC()
	retryAt := svc.backfillWorkerQueueTimes(ctx, now, make(map[string]time.Time))
	if calls.Load() != 1 {
		t.Errorf("workflow jobs calls = %d after backfill, want 1", calls.Load())
	}
	if retryAt.Before(now.Add(2 * time.Minute)) {
		t.Errorf("backfill retry at %v, want GitHub's Retry-After of 120 seconds", retryAt)
	}
	after, err := st.GetWorker(ctx, wk.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !after.QueuedAt.IsZero() || after.State != before.State ||
		!after.StartedAt.Equal(before.StartedAt) || !after.UpdatedAt.Equal(before.UpdatedAt) {
		t.Errorf("GitHub error changed worker, before = %+v, after = %+v", before, after)
	}
}

func TestBackfillRequiresCompleteEvidenceForBrokerRESTID(t *testing.T) {
	now := time.Now().UTC()
	for _, all := range []bool{false, true} {
		st, err := store.OpenSQLite(":memory:")
		if err != nil {
			t.Fatal(err)
		}
		worker := busyReconcileWorker()
		worker.JobID = "b387886f-cb09-491b-b4ff-cf4442a90482"
		worker.StartedAt = now.Add(-time.Minute)
		if err := st.UpsertWorker(t.Context(), worker); err != nil {
			t.Fatal(err)
		}
		backend := &reconcileFakeGH{jobs: []githubrunner.WorkflowJob{{ID: 42, Name: worker.JobName, RunnerName: worker.RunnerName, CreatedAt: now.Add(-2 * time.Minute), StartedAt: worker.StartedAt.Add(-time.Second)}}}
		svc := Service{Store: st, GitHub: backend}
		want := ""
		if all {
			svc.GitHub = &brokerHistoryGH{backend}
			want = "42"
		}
		svc.backfillWorkerQueueTimes(t.Context(), now, map[string]time.Time{})
		got, err := st.GetWorker(t.Context(), worker.ID)
		st.Close()
		if err != nil || got.JobID != worker.JobID || got.GitHubJobID != want || got.QueuedAt.IsZero() || got.GitHubStartedAt.IsZero() == all {
			t.Fatalf("all attempts=%v: REST ID=%q queued=%v err=%v", all, got.GitHubJobID, got.QueuedAt, err)
		}
	}
}

func TestWorkerQueueBackfillBoundsRunsPerPass(t *testing.T) {
	ctx := context.Background()
	st, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	now := time.Now().UTC()
	started := now.Add(-time.Minute)
	jobs := map[string][]githubrunner.WorkflowJob{}
	for run := int64(1); run <= workerQueueBackfillRuns+2; run++ {
		name := "runner-" + strconv.FormatInt(run, 10)
		wk := core.Worker{ID: "w" + strconv.FormatInt(run, 10), RunnerName: name, WorkflowRunID: run,
			Scope: core.GitHubScope{Kind: core.ScopeRepository, Owner: "acme", Repository: "app"}, Repository: "acme/app",
			PoolID: "pool", State: core.WorkerDeleted, StartedAt: started}
		if err := st.UpsertWorker(ctx, wk); err != nil {
			t.Fatal(err)
		}
		jobs[strconv.FormatInt(run, 10)+":0"] = []githubrunner.WorkflowJob{{ID: run, RunnerName: name, CreatedAt: started.Add(-time.Second)}}
	}
	backend := &progressMockBackend{jobsByKey: jobs}
	svc := &Service{Store: st, GitHub: backend}
	svc.backfillWorkerQueueTimes(ctx, now, make(map[string]time.Time))
	listed := 0
	for _, calls := range backend.listCalls {
		listed += calls
	}
	if listed != workerQueueBackfillRuns {
		t.Fatalf("listed %d runs in one pass, want %d", listed, workerQueueBackfillRuns)
	}
}

func TestQueueReportsExcludeListenerDeliveryDelay(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	for _, wait := range []time.Duration{0, 10 * time.Second} {
		t.Run(wait.String(), func(t *testing.T) {
			st, err := store.OpenSQLite(":memory:")
			if err != nil {
				t.Fatal(err)
			}
			defer st.Close()
			w := busyReconcileWorker()
			w.JobID = "b387886f-cb09-491b-b4ff-cf4442a90482"
			w.State = core.WorkerDeleted
			w.StartedAt = now.Add(-time.Minute)
			w.CompletedAt = now.Add(-time.Second)
			queued := w.StartedAt.Add(-43*time.Second - wait)
			start := queued.Add(wait)
			if err := st.UpsertWorker(t.Context(), w); err != nil {
				t.Fatal(err)
			}
			backend := &reconcileFakeGH{jobs: []githubrunner.WorkflowJob{{ID: 42, Name: w.JobName, RunnerName: w.RunnerName, CreatedAt: queued, StartedAt: start}}}
			svc := Service{Store: st, GitHub: &brokerHistoryGH{backend}}
			svc.backfillWorkerQueueTimes(t.Context(), now, map[string]time.Time{})
			got, err := st.GetWorker(t.Context(), w.ID)
			if err != nil || !got.StartedAt.Equal(w.StartedAt) {
				t.Fatalf("listener start changed: %v, err %v", got.StartedAt, err)
			}
			for _, stage := range buildJobTimelineStages(got, store.WorkerTimelineRecords{}) {
				if stage.Stage == "started" && (stage.Source != "github-rest" || stage.At == nil || !stage.At.Equal(start)) {
					t.Errorf("unexpected job start: %+v", stage)
				}
			}
			workers := []core.Worker{got}
			pool := summarizeRecentPoolQueue(w.PoolID, workers, now)
			repo := summarizeCIEfficiencyAt(w.Repository, "7d", poolQueueWindow, now, workers, nil, nil, true)
			latency := measureLatencyJob(latencyJobFromWorker(got))
			for name, value := range map[string]*float64{"pool": pool.P95Seconds, "repository": repo.Queue.Overall.P95Seconds, "latency": latency.total} {
				if value == nil {
					t.Errorf("%s missing", name)
				} else if *value != wait.Seconds() {
					t.Errorf("%s = %v, want %v", name, *value, wait.Seconds())
				}
			}
		})
	}
}

func TestQueueStartRejectsInconsistentEvidence(t *testing.T) {
	now := time.Now().UTC()
	w := core.Worker{QueuedAt: now.Add(-time.Minute), StartedAt: now}
	for _, at := range []time.Time{{}, now.Add(time.Second), w.QueuedAt.Add(-time.Second)} {
		w.GitHubStartedAt = at
		if !queueStart(w).Equal(now) {
			t.Errorf("used inconsistent GitHub time %v", at)
		}
	}
}

func TestWorkerQueueBackfillRespectsAttemptAndRESTJobID(t *testing.T) {
	const broker = "b387886f-cb09-491b-b4ff-cf4442a90482"
	now := time.Now().UTC().Truncate(time.Second)
	started := now.Add(-time.Minute)
	job := githubrunner.WorkflowJob{
		ID: 42, Name: "matrix", RunnerName: "reused",
		CreatedAt: started.Add(-time.Minute), StartedAt: started.Add(-time.Second),
	}
	other := job
	other.ID = 41
	other.CreatedAt = started.Add(-time.Hour)
	missing := job
	missing.ID = 0
	for _, tc := range []struct {
		name, jobID, githubID string
		jobs                  []githubrunner.WorkflowJob
		want                  bool
	}{
		{"exact attempt", broker, "", []githubrunner.WorkflowJob{job}, true},
		{"verified ID disambiguates", broker, "42", []githubrunner.WorkflowJob{other, job}, true},
		{"legacy ID disambiguates", "42", "", []githubrunner.WorkflowJob{job, other}, true},
		{"unverified repeated runner", broker, "", []githubrunner.WorkflowJob{other, job}, false},
		{"verified ID conflict", broker, "42", []githubrunner.WorkflowJob{other}, false},
		{"legacy ID conflict", "42", "", []githubrunner.WorkflowJob{other}, false},
		{"missing response ID", broker, "42", []githubrunner.WorkflowJob{missing}, false},
		{"malformed worker ID", "bad-id", "", []githubrunner.WorkflowJob{job}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st, err := store.OpenSQLite(":memory:")
			if err != nil {
				t.Fatal(err)
			}
			defer st.Close()
			w := busyReconcileWorker()
			w.WorkflowRunID, w.WorkflowRunAttempt = 101, 2
			w.JobID, w.GitHubJobID = tc.jobID, tc.githubID
			w.JobName, w.RunnerName, w.StartedAt = job.Name, job.RunnerName, started
			if err := st.UpsertWorker(t.Context(), w); err != nil {
				t.Fatal(err)
			}
			backend := &progressMockBackend{jobsByKey: map[string][]githubrunner.WorkflowJob{
				"101:0": {other}, "101:1": {other}, "101:2": tc.jobs,
			}}
			svc := Service{Store: st, GitHub: backend}
			svc.backfillWorkerQueueTimes(t.Context(), now, map[string]time.Time{})
			if len(backend.listCalls) != 0 || len(backend.attemptCalls) != 1 || backend.attemptCalls["101:2"] != 1 {
				t.Fatalf("unexpected lookups: latest=%v attempts=%v", backend.listCalls, backend.attemptCalls)
			}
			got, err := st.GetWorker(t.Context(), w.ID)
			if err != nil {
				t.Fatal(err)
			}
			if tc.want {
				w.QueuedAt, w.GitHubStartedAt = job.CreatedAt, job.StartedAt
				if w.JobID == broker {
					w.GitHubJobID = "42"
				}
			}
			if got.JobID != w.JobID || got.GitHubJobID != w.GitHubJobID || !got.QueuedAt.Equal(w.QueuedAt) || !got.GitHubStartedAt.Equal(w.GitHubStartedAt) {
				t.Fatalf("job=%q REST=%q queue=%v start=%v, want %q %q %v %v", got.JobID, got.GitHubJobID, got.QueuedAt, got.GitHubStartedAt, w.JobID, w.GitHubJobID, w.QueuedAt, w.GitHubStartedAt)
			}
		})
	}
}

func TestWorkerQueueBackfillRepositoryCooldown(t *testing.T) {
	ctx := context.Background()
	st, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	now := time.Now().UTC()
	for i, repo := range []string{"blocked", "Blocked", "healthy"} {
		name := "runner-" + strconv.Itoa(i)
		wk := core.Worker{ID: name, RunnerName: name, WorkflowRunID: int64(i + 1),
			Scope:  core.GitHubScope{Kind: core.ScopeRepository, Owner: "acme", Repository: repo},
			PoolID: "pool", State: core.WorkerDeleted, StartedAt: now.Add(-time.Minute)}
		if err := st.UpsertWorker(ctx, wk); err != nil {
			t.Fatal(err)
		}
	}
	var denied, healthy atomic.Int32
	var restored atomic.Bool
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/healthy/") {
			healthy.Add(1)
		} else {
			denied.Add(1)
			if !restored.Load() {
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte(`{"message":"Resource not accessible by integration"}`))
				return
			}
		}
		_, _ = w.Write([]byte(`{"total_count":0,"jobs":[]}`))
	}))
	defer remote.Close()
	backend, err := githubrunner.NewHTTPBackendWithBaseURL(remote.Client(), queueBackfillTokenSource{}, remote.URL)
	if err != nil {
		t.Fatal(err)
	}
	svc := &Service{Store: st, GitHub: backend}
	retries := make(map[string]time.Time)
	for _, at := range []time.Time{now, now.Add(time.Minute)} {
		if until := svc.backfillWorkerQueueTimes(ctx, at, retries); !until.IsZero() {
			t.Fatalf("permission denial paused all repositories until %v", until)
		}
	}
	if denied.Load() != 1 || healthy.Load() != 1 {
		t.Fatalf("denied calls=%d healthy calls=%d", denied.Load(), healthy.Load())
	}
	restored.Store(true)
	svc.backfillWorkerQueueTimes(ctx, now.Add(workerQueueBackfillRetry), retries)
	if denied.Load() != 3 {
		t.Fatalf("expected both runs to retry after recovery, total calls=%d", denied.Load())
	}
}

func TestSelectQueueBackfillRunsSkipsCooledRepositoryBeforeBudget(t *testing.T) {
	now := time.Now().UTC()
	started := now.Add(-time.Minute)
	workers := make([]core.Worker, 0, workerQueueBackfillRuns+3)
	for i := 0; i < workerQueueBackfillRuns+3; i++ {
		repo := "blocked"
		if i >= workerQueueBackfillRuns+1 {
			repo = "healthy"
		}
		workers = append(workers, core.Worker{
			ID: strconv.Itoa(i), RunnerName: "runner-" + strconv.Itoa(i),
			WorkflowRunID: int64(i + 1), StartedAt: started,
			Scope: core.GitHubScope{Kind: core.ScopeRepository, Owner: "acme", Repository: repo},
		})
	}
	retries := map[string]time.Time{
		queueBackfillRepoKey(core.GitHubScope{Owner: "ACME", Repository: "BLOCKED"}): now.Add(time.Minute),
	}
	keys, runs := selectQueueBackfillRuns(workers, now.Add(-poolQueueWindow), now, retries)
	if len(keys) != 2 {
		t.Fatalf("selected %d runs, want two healthy runs despite blocked runs occupying the input prefix", len(keys))
	}
	for _, key := range keys {
		if len(runs[key]) != 1 || runs[key][0].Scope.Repository != "healthy" {
			t.Fatalf("selected cooled-down repository for key %q: %+v", key, runs[key])
		}
	}
}

func TestSelectQueueBackfillRunsOrganizationScopeCooldown(t *testing.T) {
	now := time.Now().UTC()
	workers := []core.Worker{
		{ID: "blocked", RunnerName: "runner-blocked", WorkflowRunID: 1,
			StartedAt: now.Add(-time.Minute), Repository: "Acme/Blocked",
			Scope: core.GitHubScope{Kind: core.ScopeOrganization, Owner: "acme"}},
		{ID: "healthy", RunnerName: "runner-healthy", WorkflowRunID: 2,
			StartedAt: now.Add(-time.Minute), Repository: "acme/healthy",
			Scope: core.GitHubScope{Kind: core.ScopeOrganization, Owner: "acme"}},
	}
	retries := map[string]time.Time{
		queueBackfillRepoKey(core.GitHubScope{Owner: "ACME", Repository: "blocked"}): now.Add(time.Minute),
	}
	keys, runs := selectQueueBackfillRuns(workers, now.Add(-poolQueueWindow), now, retries)
	if len(keys) != 1 || len(runs[keys[0]]) != 1 || runs[keys[0]][0].ID != "healthy" {
		t.Fatalf("organization-scoped cooldown should preserve healthy repository: keys=%v runs=%v", keys, runs)
	}
}

func TestSelectQueueBackfillRunsSharesBudgetAcrossRepositories(t *testing.T) {
	now := time.Now().UTC()
	workers := make([]core.Worker, 0, workerQueueBackfillRuns+3)
	for i := 0; i < workerQueueBackfillRuns+3; i++ {
		repo := "denied"
		if i >= workerQueueBackfillRuns+1 {
			repo = "healthy"
		}
		workers = append(workers, core.Worker{
			ID: strconv.Itoa(i), RunnerName: "runner-" + strconv.Itoa(i),
			WorkflowRunID: int64(i + 1), StartedAt: now.Add(-time.Minute),
			Scope: core.GitHubScope{Kind: core.ScopeRepository, Owner: "acme", Repository: repo},
		})
	}
	keys, groups := selectQueueBackfillRuns(workers, now.Add(-poolQueueWindow), now, map[string]time.Time{})
	if len(keys) != workerQueueBackfillRuns {
		t.Fatalf("selected %d runs, want %d", len(keys), workerQueueBackfillRuns)
	}
	var healthy int
	for _, key := range keys {
		if len(groups[key]) != 1 {
			t.Fatalf("run %s contains duplicate workers: %+v", key, groups[key])
		}
		if groups[key][0].Scope.Repository == "healthy" {
			healthy++
		}
	}
	if healthy == 0 {
		t.Fatal("denied repository exhausted the lookup budget before healthy repository")
	}
}

func TestSelectQueueBackfillRunsPreservesAllWorkersInSelectedRun(t *testing.T) {
	now := time.Now().UTC()
	scope := core.GitHubScope{Kind: core.ScopeRepository, Owner: "acme", Repository: "shared"}
	workers := []core.Worker{
		{ID: "first", RunnerName: "runner-first", WorkflowRunID: 11, StartedAt: now.Add(-time.Minute), Scope: scope},
		{ID: "second", RunnerName: "runner-second", WorkflowRunID: 11, StartedAt: now.Add(-time.Minute), Scope: scope},
		{ID: "other", RunnerName: "runner-other", WorkflowRunID: 12, StartedAt: now.Add(-time.Minute), Scope: scope},
	}
	keys, groups := selectQueueBackfillRuns(workers, now.Add(-poolQueueWindow), now, map[string]time.Time{})
	if len(keys) != 2 {
		t.Fatalf("selected %d runs, want 2", len(keys))
	}
	firstKey := workflowJobsAttemptCacheKey(scope, 11, 0)
	if got := groups[firstKey]; len(got) != 2 || got[0].ID != "first" || got[1].ID != "second" {
		t.Fatalf("two workers sharing one selected run must each be backfilled once: %+v", got)
	}
}

func TestSelectQueueBackfillRunsKeepsLateWorkersAfterBudgetExhaustion(t *testing.T) {
	now := time.Now().UTC()
	scope := core.GitHubScope{Kind: core.ScopeRepository, Owner: "acme", Repository: "first"}
	workers := []core.Worker{
		{ID: "early", RunnerName: "runner-early", WorkflowRunID: 1, StartedAt: now.Add(-time.Minute), Scope: scope},
	}
	for i := 0; i < workerQueueBackfillRuns; i++ {
		workers = append(workers, core.Worker{
			ID: "other-" + strconv.Itoa(i), RunnerName: "runner-other-" + strconv.Itoa(i),
			WorkflowRunID: int64(i + 2), StartedAt: now.Add(-time.Minute),
			Scope: core.GitHubScope{Kind: core.ScopeRepository, Owner: "acme", Repository: "repo-" + strconv.Itoa(i)},
		})
	}
	// This worker belongs to the first selected run but appears after the
	// lookup budget is exhausted. It must still receive the same job listing.
	workers = append(workers, core.Worker{
		ID: "late", RunnerName: "runner-late", WorkflowRunID: 1,
		StartedAt: now.Add(-time.Minute), Scope: scope,
	})
	keys, groups := selectQueueBackfillRuns(workers, now.Add(-poolQueueWindow), now, map[string]time.Time{})
	if len(keys) != workerQueueBackfillRuns {
		t.Fatalf("selected %d runs, want %d", len(keys), workerQueueBackfillRuns)
	}
	firstKey := workflowJobsAttemptCacheKey(scope, 1, 0)
	got := groups[firstKey]
	if len(got) != 2 || got[0].ID != "early" || got[1].ID != "late" {
		t.Fatalf("late worker from selected run lost after budget exhaustion: %+v", got)
	}
}

func TestBackfillRejectsGitHubStartBeforeJobCreation(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	st, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	worker := busyReconcileWorker()
	worker.JobID = "b387886f-cb09-491b-b4ff-cf4442a90482"
	worker.StartedAt = now.Add(-time.Minute)
	if err := st.UpsertWorker(t.Context(), worker); err != nil {
		t.Fatal(err)
	}
	created := worker.StartedAt.Add(-20 * time.Second)
	backend := &reconcileFakeGH{jobs: []githubrunner.WorkflowJob{{
		ID: 42, Name: worker.JobName, RunnerName: worker.RunnerName,
		CreatedAt: created, StartedAt: created.Add(-time.Second),
	}}}
	svc := Service{Store: st, GitHub: &brokerHistoryGH{backend}}
	svc.backfillWorkerQueueTimes(t.Context(), now, map[string]time.Time{})
	got, err := st.GetWorker(t.Context(), worker.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !got.QueuedAt.IsZero() || !got.GitHubStartedAt.IsZero() {
		t.Fatalf("accepted inconsistent GitHub job chronology: queued=%v started=%v", got.QueuedAt, got.GitHubStartedAt)
	}
}

func TestSelectQueueBackfillRunsPerRunRetryDoesNotBlockRepository(t *testing.T) {
	now := time.Now().UTC()
	scope := core.GitHubScope{Kind: core.ScopeRepository, Owner: "acme", Repository: "app"}
	workers := []core.Worker{
		{ID: "failed-run", RunnerName: "runner-failed", WorkflowRunID: 11, StartedAt: now.Add(-time.Minute), Scope: scope},
		{ID: "eligible-run", RunnerName: "runner-eligible", WorkflowRunID: 12, StartedAt: now.Add(-time.Minute), Scope: scope},
	}
	retries := map[string]time.Time{
		workflowJobsAttemptCacheKey(scope, 11, 0): now.Add(workerQueueBackfillRetry),
	}
	keys, groups := selectQueueBackfillRuns(workers, now.Add(-poolQueueWindow), now, retries)
	want := workflowJobsAttemptCacheKey(scope, 12, 0)
	if len(keys) != 1 || keys[0] != want || len(groups[want]) != 1 || groups[want][0].ID != "eligible-run" {
		t.Fatalf("per-run retry must not suppress other runs in the same repository: keys=%v groups=%v", keys, groups)
	}
}

func TestWorkerQueueBackfillRateLimitDoesNotBecomeRepositoryDenial(t *testing.T) {
	ctx := context.Background()
	st, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	now := time.Now().UTC()
	for i, repo := range []string{"healthy", "throttled"} {
		name := "runner-" + strconv.Itoa(i)
		wk := core.Worker{
			ID: name, RunnerName: name, WorkflowRunID: int64(i + 1),
			Scope:  core.GitHubScope{Kind: core.ScopeRepository, Owner: "acme", Repository: repo},
			PoolID: "pool", State: core.WorkerDeleted, StartedAt: now.Add(-time.Minute),
		}
		if err := st.UpsertWorker(ctx, wk); err != nil {
			t.Fatal(err)
		}
	}
	var throttled, healthy atomic.Int32
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/throttled/") {
			throttled.Add(1)
			w.Header().Set("Retry-After", "120")
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"message":"Resource not accessible by integration"}`))
			return
		}
		healthy.Add(1)
		_, _ = w.Write([]byte(`{"total_count":0,"jobs":[]}`))
	}))
	defer remote.Close()
	backend, err := githubrunner.NewHTTPBackendWithBaseURL(remote.Client(), queueBackfillTokenSource{}, remote.URL)
	if err != nil {
		t.Fatal(err)
	}
	svc := &Service{Store: st, GitHub: backend}
	retries := make(map[string]time.Time)
	until := svc.backfillWorkerQueueTimes(ctx, now, retries)
	if until.Before(time.Now().Add(110 * time.Second)) {
		t.Fatalf("throttled Actions request did not propagate Retry-After: %v", until)
	}
	if throttled.Load() != 1 || healthy.Load() != 0 {
		t.Fatalf("backfill continued after throttle: throttled=%d healthy=%d", throttled.Load(), healthy.Load())
	}
	if _, denied := retries[queueBackfillRepoKey(core.GitHubScope{Owner: "acme", Repository: "throttled"})]; denied {
		t.Fatal("rate limit incorrectly recorded as repository permission denial")
	}
}

func TestSelectQueueBackfillRunsRepositoryCooldownIsOwnerScoped(t *testing.T) {
	now := time.Now().UTC()
	workers := []core.Worker{
		{ID: "denied", RunnerName: "runner-denied", WorkflowRunID: 101,
			StartedAt: now.Add(-time.Minute),
			Scope:     core.GitHubScope{Kind: core.ScopeRepository, Owner: "blocked-org", Repository: "shared"}},
		{ID: "allowed", RunnerName: "runner-allowed", WorkflowRunID: 102,
			StartedAt: now.Add(-time.Minute),
			Scope:     core.GitHubScope{Kind: core.ScopeRepository, Owner: "healthy-org", Repository: "shared"}},
	}
	retries := map[string]time.Time{
		queueBackfillRepoKey(workers[0].Scope): now.Add(workerQueueBackfillRetry),
	}
	keys, groups := selectQueueBackfillRuns(workers, now.Add(-poolQueueWindow), now, retries)
	want := workflowJobsAttemptCacheKey(workers[1].Scope, 102, 0)
	if len(keys) != 1 || keys[0] != want || len(groups[want]) != 1 || groups[want][0].ID != "allowed" {
		t.Fatalf("cooldown must not block same-named repository in another owner: keys=%v groups=%v", keys, groups)
	}
}

func TestWorkerQueueBackfillTransientFailureDoesNotBlockSameRepository(t *testing.T) {
	ctx := context.Background()
	st, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	now := time.Now().UTC()
	scope := core.GitHubScope{Kind: core.ScopeRepository, Owner: "acme", Repository: "shared"}
	for i := 1; i <= 2; i++ {
		wk := core.Worker{
			ID: "worker-" + strconv.Itoa(i), RunnerName: "runner-" + strconv.Itoa(i),
			WorkflowRunID: int64(i), Scope: scope, PoolID: "pool",
			State: core.WorkerDeleted, StartedAt: now.Add(-time.Minute),
		}
		if err := st.UpsertWorker(ctx, wk); err != nil {
			t.Fatal(err)
		}
	}
	var failed, succeeded atomic.Int32
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/acme/shared/actions/runs/1/jobs":
			failed.Add(1)
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"message":"temporary backend failure"}`))
		case "/repos/acme/shared/actions/runs/2/jobs":
			succeeded.Add(1)
			_, _ = w.Write([]byte(`{"total_count":0,"jobs":[]}`))
		default:
			t.Errorf("unexpected workflow jobs URL %s", r.URL)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer remote.Close()
	backend, err := githubrunner.NewHTTPBackendWithBaseURL(remote.Client(), queueBackfillTokenSource{}, remote.URL)
	if err != nil {
		t.Fatal(err)
	}
	svc := &Service{Store: st, GitHub: backend}
	retries := make(map[string]time.Time)
	if until := svc.backfillWorkerQueueTimes(ctx, now, retries); !until.IsZero() {
		t.Fatalf("transient failure globally paused backfill until %v", until)
	}
	if failed.Load() != 1 || succeeded.Load() != 1 {
		t.Fatalf("transient failure suppressed another run in the same repository: failed=%d succeeded=%d", failed.Load(), succeeded.Load())
	}
	if !retries[queueBackfillRepoKey(scope)].IsZero() {
		t.Fatalf("transient failure incorrectly set repository denial cooldown: %v", retries)
	}
	if !retries[workflowJobsAttemptCacheKey(scope, 1, 0)].After(now) {
		t.Fatalf("transient failure did not set per-run retry: %v", retries)
	}
}
