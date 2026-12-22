package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/store"
)

func latencyWorker(id, pool, repository string, queued, acquired, created, registered, started time.Time) core.Worker {
	return core.Worker{
		ID: id, PoolID: pool, Repository: repository, QueuedAt: queued, AcquiredAt: acquired, CreatedAt: created,
		RegisteredAt: registered, RegistrationObserved: !registered.IsZero(), StartedAt: started,
	}
}

func seconds(t *testing.T, value *float64) float64 {
	t.Helper()
	if value == nil {
		t.Fatal("expected a measured value")
	}
	return *value
}

func TestMeasureLatencyJobColdAndWarmWorkers(t *testing.T) {
	base := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	at := func(s int) time.Time { return base.Add(time.Duration(s) * time.Second) }

	cold := measureLatencyJob(latencyJobFromWorker(latencyWorker("cold", "p", "a/b", at(0), at(2), at(10), at(40), at(45))))
	if !cold.complete || cold.invalid || cold.warmWorkerJob {
		t.Fatalf("cold job outcome = %+v", cold)
	}
	for i, want := range []float64{2, 8, 30, 5} {
		if got := seconds(t, cold.stages[i]); got != want {
			t.Fatalf("stage %d = %v, want %v", i, got, want)
		}
	}
	if seconds(t, cold.total) != 45 {
		t.Fatalf("total = %v", *cold.total)
	}

	// A worker created and registered before acquisition contributes zero
	// creation and registration wait, and stages still sum to the total.
	warm := measureLatencyJob(latencyJobFromWorker(latencyWorker("warm", "p", "a/b", at(100), at(101), at(0), at(30), at(103))))
	if !warm.complete || !warm.warmWorkerJob {
		t.Fatalf("warm job outcome = %+v", warm)
	}
	sum := 0.0
	for i, want := range []float64{1, 0, 0, 2} {
		got := seconds(t, warm.stages[i])
		if got != want {
			t.Fatalf("warm stage %d = %v, want %v", i, got, want)
		}
		sum += got
	}
	if sum != seconds(t, warm.total) {
		t.Fatalf("stages %v do not sum to total %v", sum, *warm.total)
	}
}

func TestMeasureLatencyJobNeverManufacturesMissingStages(t *testing.T) {
	base := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	at := func(s int) time.Time { return base.Add(time.Duration(s) * time.Second) }

	// Historical record: no acquisition timestamp. Queue-to-start is still
	// measured, but no stage after GitHub queueing is.
	historical := measureLatencyJob(latencyJobFromWorker(latencyWorker("old", "p", "a/b", at(0), time.Time{}, at(5), at(20), at(30))))
	if historical.complete || seconds(t, historical.total) != 30 || !historical.missing[1] {
		t.Fatalf("historical outcome = %+v", historical)
	}
	for i, stage := range historical.stages {
		if stage != nil {
			t.Fatalf("stage %d must be missing, got %v", i, *stage)
		}
	}

	// A registration time backfilled at job start is not registration evidence.
	backfilled := latencyWorker("backfilled", "p", "a/b", at(0), at(1), at(5), at(30), at(30))
	backfilled.RegistrationObserved = false
	got := measureLatencyJob(latencyJobFromWorker(backfilled))
	if got.complete || got.stages[0] == nil || got.stages[1] == nil || got.stages[2] != nil || got.stages[3] != nil || !got.missing[3] {
		t.Fatalf("backfilled registration outcome = %+v", got)
	}

	// No queued time: nothing is measured and nothing becomes zero.
	unqueued := measureLatencyJob(latencyJobFromWorker(latencyWorker("unqueued", "p", "a/b", time.Time{}, at(1), at(2), at(3), at(4))))
	if unqueued.total != nil || unqueued.stages[0] != nil || unqueued.complete {
		t.Fatalf("unqueued outcome = %+v", unqueued)
	}

	// A measured zero remains a valid sample.
	zero := measureLatencyJob(latencyJobFromWorker(latencyWorker("zero", "p", "a/b", at(0), at(0), at(0), at(0), at(0))))
	if !zero.complete || seconds(t, zero.total) != 0 {
		t.Fatalf("zero outcome = %+v", zero)
	}

	// Clock skew: queued after start is invalid, not negative or zero.
	skew := measureLatencyJob(latencyJobFromWorker(latencyWorker("skew", "p", "a/b", at(10), at(11), at(0), at(1), at(5))))
	if !skew.invalid || skew.total != nil {
		t.Fatalf("skew outcome = %+v", skew)
	}

	// A registration observed after the start is not on this job's path.
	late := measureLatencyJob(latencyJobFromWorker(latencyWorker("late", "p", "a/b", at(0), at(1), at(2), at(50), at(10))))
	if late.complete || !late.missing[3] || late.stages[1] == nil {
		t.Fatalf("late registration outcome = %+v", late)
	}
}

func TestSummarizeLatencySeparatesPoolsRepositoriesAndWindows(t *testing.T) {
	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	workers := []core.Worker{}
	// Standard pool: fast, cold-start dominated by registration.
	for i := 0; i < 10; i++ {
		started := now.Add(-time.Duration(i+1) * time.Hour)
		q := started.Add(-40 * time.Second)
		workers = append(workers, latencyWorker(fmt.Sprintf("std-%d", i), "standard", "acme/app",
			q, q.Add(time.Second), q.Add(5*time.Second), q.Add(35*time.Second), started))
	}
	// Publisher pool: slow, dominated by capacity wait before worker creation.
	for i := 0; i < 4; i++ {
		started := now.Add(-time.Duration(i+1) * 24 * time.Hour)
		q := started.Add(-time.Duration(600+i*100) * time.Second)
		workers = append(workers, latencyWorker(fmt.Sprintf("pub-%d", i), "publisher", "Acme/Publisher",
			q, q.Add(2*time.Second), started.Add(-60*time.Second), started.Add(-10*time.Second), started))
	}
	// Historical publisher record without new evidence, 20 days ago.
	old := now.Add(-20 * 24 * time.Hour)
	workers = append(workers,
		core.Worker{ID: "pub-old", PoolID: "publisher", Repository: "acme/publisher", QueuedAt: old.Add(-time.Minute), CreatedAt: old.Add(-30 * time.Second), RegisteredAt: old, StartedAt: old},
		core.Worker{ID: "too-old", PoolID: "publisher", Repository: "acme/publisher", QueuedAt: now.Add(-100 * 24 * time.Hour), StartedAt: now.Add(-99 * 24 * time.Hour)},
		core.Worker{ID: "never-started", PoolID: "standard", Repository: "acme/app", QueuedAt: now.Add(-time.Hour)},
	)
	pools := []core.RunnerPool{{ID: "standard", Name: "Standard"}, {ID: "publisher", Name: "Publisher"}}

	got := summarizeLatency(workers, pools, now, "", "", []string{"7d", "30d", "90d"})
	if len(got.Pools) != 2 || len(got.Repositories) != 2 || got.Truncated {
		t.Fatalf("groups = %+v / %+v", got.Pools, got.Repositories)
	}
	overall7, overall30 := got.Overall["7d"], got.Overall["30d"]
	if overall7.StartedJobs != 14 || overall7.CompleteJobs != 14 || overall7.CoveragePercent != 100 {
		t.Fatalf("overall 7d = %+v", overall7)
	}
	if overall30.StartedJobs != 15 || overall30.CompleteJobs != 14 || overall30.Missing["listener_acquired"] != 1 || overall30.Missing["runner_registered"] != 1 {
		t.Fatalf("overall 30d = %+v", overall30)
	}
	if overall30.QueueToStart.Samples != 15 {
		t.Fatalf("historical queue-to-start must still be measured: %+v", overall30.QueueToStart)
	}

	byPool := map[string]latencyGroup{}
	for _, group := range got.Pools {
		byPool[group.PoolID] = group
	}
	standard, publisher := byPool["standard"].Windows["7d"], byPool["publisher"].Windows["7d"]
	if byPool["standard"].PoolName != "Standard" {
		t.Fatalf("pool name = %q", byPool["standard"].PoolName)
	}
	if standard.Bottleneck == nil || standard.Bottleneck.Stage != "created_to_registered" {
		t.Fatalf("standard bottleneck = %+v", standard.Bottleneck)
	}
	if publisher.Bottleneck == nil || publisher.Bottleneck.Stage != "acquired_to_created" {
		t.Fatalf("publisher bottleneck = %+v", publisher.Bottleneck)
	}
	if seconds(t, standard.QueueToStart.P50Seconds) != 40 || seconds(t, publisher.QueueToStart.P50Seconds) != 700 ||
		seconds(t, publisher.QueueToStart.P99Seconds) != 900 || seconds(t, publisher.QueueToStart.P90Seconds) != 900 {
		t.Fatalf("pool distributions: standard=%+v publisher=%+v", standard.QueueToStart, publisher.QueueToStart)
	}
	if byPool["publisher"].Windows["90d"].StartedJobs != 5 {
		t.Fatalf("90d window must exclude older jobs: %+v", byPool["publisher"].Windows["90d"])
	}

	filtered := summarizeLatency(workers, pools, now, "", "ACME/publisher", []string{"30d"})
	if len(filtered.Overall) != 1 || filtered.Overall["30d"].StartedJobs != 5 || len(filtered.Pools) != 1 || filtered.Pools[0].PoolID != "publisher" {
		t.Fatalf("repository filter = %+v", filtered)
	}
}

func TestSummarizeLatencyEmptyReportsUnavailable(t *testing.T) {
	got := summarizeLatency(nil, nil, time.Now(), "", "", []string{"7d"})
	summary := got.Overall["7d"]
	if summary.StartedJobs != 0 || summary.Bottleneck != nil || summary.QueueToStart.P50Seconds != nil {
		t.Fatalf("empty summary = %+v", summary)
	}
	data, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), `"p99Seconds":null`) || !strings.Contains(string(data), `"bottleneck":null`) {
		t.Fatalf("unavailable values must be explicit nulls: %s", data)
	}
}

func TestLatencyEndpointUsesScaleEventAcquisitionEvidence(t *testing.T) {
	ctx := context.Background()
	db, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	now := time.Now().UTC()
	worker := core.Worker{
		ID: "w-1", PoolID: "pool-a", RunnerName: "runner-1", State: core.WorkerReady,
		CreatedAt: now.Add(-50 * time.Second), RegisteredAt: now.Add(-20 * time.Second), RegistrationObserved: true,
	}
	if err := db.UpsertWorker(ctx, worker); err != nil {
		t.Fatal(err)
	}
	svc := &Service{Store: db}
	body := fmt.Sprintf(`{"poolId":"pool-a","runnerName":"runner-1","state":"started","repository":"acme/app","workflowRunId":7,"jobId":"9","queuedAt":%q,"acquiredAt":%q,"startedAt":%q}`,
		now.Add(-60*time.Second).Format(time.RFC3339Nano), now.Add(-55*time.Second).Format(time.RFC3339Nano), now.Add(-10*time.Second).Format(time.RFC3339Nano))
	// Replaying a start must not add another job to either breakdown.
	for range 2 {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/scale-events", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		res := httptest.NewRecorder()
		svc.Handler().ServeHTTP(res, req)
		if res.Code != http.StatusOK {
			t.Fatalf("scale event status=%d body=%s", res.Code, res.Body.String())
		}
	}
	saved, err := db.GetWorker(ctx, "w-1")
	if err != nil {
		t.Fatal(err)
	}
	if saved.AcquiredAt.IsZero() || !saved.RegistrationObserved {
		t.Fatalf("acquisition evidence was not persisted: %+v", saved)
	}

	res := httptest.NewRecorder()
	svc.Handler().ServeHTTP(res, httptest.NewRequest(http.MethodGet, "/api/v1/latency?window=7d&pool=pool-a", nil))
	if res.Code != http.StatusOK {
		t.Fatalf("latency status=%d body=%s", res.Code, res.Body.String())
	}
	var got latencyResponse
	if err := json.Unmarshal(res.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	summary := got.Overall["7d"]
	if summary.CompleteJobs != 1 || summary.Bottleneck == nil || summary.Bottleneck.Stage != "created_to_registered" {
		t.Fatalf("latency summary = %+v", summary)
	}
	if len(got.Repositories) != 1 || got.Repositories[0].Repository != "acme/app" {
		t.Fatalf("repositories = %+v", got.Repositories)
	}

	if len(got.Pools) != 1 || got.Pools[0].PoolID != "pool-a" {
		t.Fatalf("pools = %+v", got.Pools)
	}
	for _, window := range []latencyWindowSummary{summary, got.Pools[0].Windows["7d"], got.Repositories[0].Windows["7d"]} {
		if window.StartedJobs != 1 || window.QueueToStart.Samples != 1 || seconds(t, window.QueueToStart.P95Seconds) != 50 {
			t.Fatalf("replayed start = %+v", window)
		}
	}

	for _, query := range []string{"window=1d", "repository=acme"} {
		res = httptest.NewRecorder()
		svc.Handler().ServeHTTP(res, httptest.NewRequest(http.MethodGet, "/api/v1/latency?"+query, nil))
		if res.Code != http.StatusBadRequest {
			t.Fatalf("%s status=%d", query, res.Code)
		}
	}
}

func TestLatencyStatP95(t *testing.T) {
	var samples []float64
	for i := 20; i > 0; i-- {
		samples = append(samples, float64(i))
	}
	stat := latencyStatFor(samples, 25)
	if seconds(t, stat.P90Seconds) != 18 || seconds(t, stat.P95Seconds) != 19 || seconds(t, stat.P99Seconds) != 20 {
		t.Fatal("expected nearest ranks 18, 19 and 20 from the 20 measured jobs")
	}
	if latencyStatFor(nil, 25).P95Seconds != nil || seconds(t, latencyStatFor([]float64{0}, 25).P95Seconds) != 0 {
		t.Fatal("missing p95 and measured zero must remain distinct")
	}
}

func TestLatencyGroupLimitUsesRequestedWindow(t *testing.T) {
	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	for _, window := range latencyWindows[:2] {
		t.Run(window.Name, func(t *testing.T) {
			start := now.Add(-window.Duration)
			// These jobs started just outside the window, even though the
			// listener reported them inside it. They must not crowd out active groups.
			var workers []core.Worker
			for i := range maxLatencyGroups {
				id := fmt.Sprintf("a-%d", i)
				workers = append(workers, core.Worker{
					ID: id, PoolID: id, Repository: "acme/" + id,
					QueuedAt: start.Add(-time.Minute), GitHubStartedAt: start.Add(-time.Second), StartedAt: start,
				})
			}
			workers = append(workers, core.Worker{
				ID: "active", PoolID: "z", Repository: "Acme/Z",
				QueuedAt: start.Add(-10 * time.Second), GitHubStartedAt: start, StartedAt: start.Add(time.Second),
			})
			got := summarizeLatency(workers, nil, now, "", "", []string{window.Name})
			if got.Truncated || len(got.Pools) != 1 || len(got.Repositories) != 1 || got.Pools[0].PoolID != "z" || got.Repositories[0].Repository != "acme/z" {
				t.Fatalf("pools=%d repositories=%d truncated=%v", len(got.Pools), len(got.Repositories), got.Truncated)
			}
			for _, summary := range []latencyWindowSummary{got.Overall[window.Name], got.Pools[0].Windows[window.Name], got.Repositories[0].Windows[window.Name]} {
				if summary.StartedJobs != 1 || summary.CompleteJobs != 0 || summary.Missing["listener_acquired"] != 1 ||
					summary.QueueToStart.Samples != 1 || seconds(t, summary.QueueToStart.P95Seconds) != 10 || summary.Bottleneck != nil {
					t.Fatalf("partial evidence at window start = %+v", summary)
				}
			}
		})
	}
}
