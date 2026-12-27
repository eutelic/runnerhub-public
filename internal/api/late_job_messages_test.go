package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/agent"
	"github.com/eutelic/runnerhub/internal/ciaudit"
	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/fleet"
	"github.com/eutelic/runnerhub/internal/githubrunner"
	"github.com/eutelic/runnerhub/internal/provider"
	"github.com/eutelic/runnerhub/internal/store"
	"github.com/eutelic/runnerhub/internal/telemetry"
)

func (c *idleRemovalCase) start(at time.Time) {
	c.Helper()
	c.post(http.StatusOK, map[string]any{"state": "busy", "result": "", "completedAt": time.Time{}, "startedAt": at})
}

func (c *idleRemovalCase) change(change func(*core.Worker)) {
	c.Helper()
	w := c.worker()
	change(&w)
	if err := c.st.UpsertWorker(c.Context(), w); err != nil {
		c.Fatal(err)
	}
}

func toJSON(t *testing.T, v any) string {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func getBody(t *testing.T, handler http.Handler, path string) string {
	t.Helper()
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET %s: %d %s", path, rec.Code, rec.Body)
	}
	return rec.Body.String()
}

func (c *idleRemovalCase) exit() {
	c.Helper()
	code := 0
	if err := c.svc.HandleAgentResult(c.Context(), "host", agent.CommandResult{WorkerID: "w", OK: true, State: &provider.WorkerState{State: core.WorkerCompleted, ExitCode: &code}}); err != nil {
		c.Fatal(err)
	}
}

// A job's messages can all be handled after it ended. Its times must be right
// even so, and an estimated start must be marked.
func TestLateStartIsEstimated(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(*idleRemovalCase)
	}{
		{"started handled after the end", func(c *idleRemovalCase) { c.start(time.Now().UTC()) }},
		{"started never sent", func(*idleRemovalCase) {}},
		{"host reported the exit first", func(c *idleRemovalCase) { c.exit(); c.start(time.Now().UTC()) }},
		{"started handled, then exit", func(c *idleRemovalCase) { c.start(time.Now().UTC()); c.exit() }},
		{"container not reported yet", func(c *idleRemovalCase) {
			c.change(func(w *core.Worker) { w.State, w.RegisteredAt = core.WorkerRegistering, time.Time{} })
			c.start(time.Now().UTC())
		}},
		{"runner given up", func(c *idleRemovalCase) {
			c.change(func(w *core.Worker) {
				w.State, w.FailureReason, w.FailedAt = core.WorkerFailed, core.RunnerGoneReason, time.Now().UTC()
			})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newIdleRemovalCase(t)
			tc.setup(c)
			c.post(http.StatusOK, nil)
			got := c.worker()
			if !got.StartedAt.Equal(c.at) || !got.StartedAtEstimated || !got.CompletedAt.Equal(c.at.Add(2*time.Minute)) || got.JobResult != "succeeded" {
				t.Fatalf("start %v estimated=%v, end %v, result %q; want %v to %v", got.StartedAt, got.StartedAtEstimated, got.CompletedAt, got.JobResult, c.at, c.at.Add(2*time.Minute))
			}
			c.post(http.StatusOK, nil)
			if again := c.worker(); !again.StartedAt.Equal(got.StartedAt) || !again.CompletedAt.Equal(got.CompletedAt) || !again.StartedAtEstimated {
				t.Errorf("a repeated completion changed the times: %+v", again)
			}
		})
	}
	t.Run("clock skew", func(t *testing.T) {
		c := newIdleRemovalCase(t)
		created := c.at.Add(time.Minute)
		c.change(func(w *core.Worker) { w.CreatedAt = created })
		c.post(http.StatusOK, nil)
		if got := c.worker(); !got.StartedAt.Equal(created) || !got.StartedAtEstimated {
			t.Errorf("start %v, want the worker's creation %v", got.StartedAt, created)
		}
	})
}

func TestStartInTimeIsNotEstimated(t *testing.T) {
	c := newIdleRemovalCase(t)
	started := c.at.Add(3 * time.Second)
	c.start(started)
	c.post(http.StatusOK, nil)
	if got := c.worker(); !got.StartedAt.Equal(started) || got.StartedAtEstimated || !got.CompletedAt.Equal(c.at.Add(2*time.Minute)) {
		t.Errorf("start %v estimated=%v, end %v", got.StartedAt, got.StartedAtEstimated, got.CompletedAt)
	}
}

// Queue times leave an estimate out. Runtimes and sizing use it.
func TestEstimatedStartInReports(t *testing.T) {
	c := newIdleRemovalCase(t)
	c.start(time.Now().UTC())
	c.post(http.StatusOK, nil)
	w, now := c.worker(), time.Now().UTC()

	if q := summarizeRecentPoolQueue("p", []core.Worker{w}, now); q.StartedJobs != 1 || q.Samples != 0 {
		t.Errorf("pool queue: %+v", q)
	}
	latency := summarizeLatency([]core.Worker{w}, nil, now, "", "", []string{"7d"}).Overall["7d"]
	if latency.StartedJobs != 1 || latency.QueueToStart.Samples != 0 || latency.Missing["job_started"] != 1 || latency.InvalidJobs != 0 ||
		latency.CompleteJobs != 0 || latency.Stages["queued_to_acquired"].Samples != 1 {
		t.Errorf("latency: %+v", latency)
	}
	report := doJSONGet(t, c.svc.Handler(), "/api/v1/repositories/o/r/ci-efficiency?window=7d")
	coverage := report["coverage"].(map[string]any)
	if report["jobs"] != 1.0 || report["execution"].(map[string]any)["runnerSeconds"] != 120.0 || coverage["estimatedStartJobs"] != 1.0 || coverage["queueSamples"] != 0.0 {
		t.Errorf("CI efficiency: %v", report)
	}
	if !strings.Contains(toJSON(t, coverage["gaps"]), "1 of them have only an estimated start") {
		t.Errorf("CI efficiency gaps: %v", coverage["gaps"])
	}
	w.JobName, w.GitHubJobID = "build", "123"
	if _, ok := ciaudit.AttemptJobDurations([]core.Worker{w}); ok {
		t.Error("the critical path uses an estimated duration")
	}
	measured := w
	measured.StartedAtEstimated = false
	if d, ok := ciaudit.AttemptJobDurations([]core.Worker{measured}); !ok || d["build"] != 120 {
		t.Errorf("measured duration: %v %v", d, ok)
	}
	if got := summarizePoolLatenciesAt("p", []core.Worker{w}, nil, now); got.ExecutionSamples != 1 || got.Execution != "2m0s" {
		t.Errorf("execution average: %+v", got)
	}
	if got := telemetry.RecommendResources(core.RunnerPool{ID: "p", Resources: w.Resources}, []core.Worker{w}).Jobs; got != 1 {
		t.Errorf("sizing learned from %d jobs", got)
	}

	for _, stage := range buildJobTimelineStages(w, store.WorkerTimelineRecords{}) {
		if stage.Estimated != (stage.Stage == "started") {
			t.Errorf("timeline stage %+v", stage)
		}
		if stage.Stage == "started" && (stage.At == nil || !stage.At.Equal(c.at) || !strings.HasPrefix(stage.Note, "Estimated.")) {
			t.Errorf("timeline start %+v", stage)
		}
	}
	verified := w
	verified.StartedAt, verified.GitHubStartedAt = c.at.Add(time.Second), c.at.Add(time.Second)
	if q := summarizeRecentPoolQueue("p", []core.Worker{verified}, now); q.Samples != 1 {
		t.Errorf("a start that GitHub verified is left out: %+v", q)
	}

	if body := getBody(t, c.svc.Handler(), "/api/v1/workers"); !strings.Contains(body, `"startedAtEstimated":true`) {
		t.Errorf("worker API: %s", body)
	}
	for path, handle := range map[string]http.HandlerFunc{"worker": c.svc.mcpWorker, "job diagnostics": c.svc.mcpJobDiagnostics} {
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.SetPathValue("id", "w")
		rec := httptest.NewRecorder()
		handle(rec, req)
		if !strings.Contains(rec.Body.String(), `"startedAtEstimated":true`) || path == "worker" && !strings.Contains(rec.Body.String(), `"estimated":true`) {
			t.Errorf("MCP %s: %s", path, rec.Body)
		}
	}
}

// GitHub's own start replaces an estimate when the queue backfill reads the job.
func TestQueueBackfillReplacesEstimatedStart(t *testing.T) {
	c := newIdleRemovalCase(t)
	delete(c.event, "queuedAt")
	c.post(http.StatusOK, nil)
	w := c.worker()
	if !w.StartedAtEstimated || !w.QueuedAt.IsZero() {
		t.Fatalf("%+v", w)
	}
	started := c.at.Add(20 * time.Second)
	c.svc.GitHub = &reconcileFakeGH{}
	c.change(func(w *core.Worker) { w.WorkflowRunAttempt = 1 })
	c.svc.applyQueueBackfill(t.Context(), []core.Worker{c.worker()}, []githubrunner.WorkflowJob{{ID: 123, Name: "build", RunnerName: "r",
		CreatedAt: c.at.Add(10 * time.Second), StartedAt: started, CompletedAt: c.at.Add(2 * time.Minute)}}, map[string]time.Time{})
	if got := c.worker(); !got.StartedAt.Equal(started) || got.StartedAtEstimated || !got.GitHubStartedAt.Equal(started) || !got.QueuedAt.Equal(c.at.Add(10*time.Second)) {
		t.Errorf("%+v", got)
	}
}

// The runner's registration was gone for so long that its worker was failed.
// The job's completion then clears that failure, wherever the cleanup is.
func TestCompletionClearsRunnerGoneFailure(t *testing.T) {
	for _, state := range []core.WorkerState{core.WorkerFailed, core.WorkerCleanupPending, core.WorkerDeleting, core.WorkerDeleted} {
		for _, result := range []string{"succeeded", "failed"} {
			t.Run(string(state)+"/"+result, func(t *testing.T) {
				c := newIdleRemovalCase(t)
				c.change(func(w *core.Worker) {
					w.State, w.FailureReason, w.FailedAt = state, core.RunnerGoneReason, time.Now().UTC()
				})
				if h := fleet.PoolRuntimeHealth("p", []core.Worker{c.worker()}, time.Now().UTC()); h.State == "healthy" {
					t.Fatalf("the failure does not show: %+v", h)
				}
				c.post(http.StatusOK, map[string]any{"result": result})
				got := c.worker()
				if got.JobResult != result || got.FailureReason != "" || !got.FailedAt.IsZero() {
					t.Errorf("result %q reason %q failed %v", got.JobResult, got.FailureReason, got.FailedAt)
				}
				if h := fleet.PoolRuntimeHealth("p", []core.Worker{got}, time.Now().UTC()); h.State != "healthy" || h.RecentFailures != 0 {
					t.Errorf("runtime health %+v", h)
				}
			})
		}
	}
}

// GitHub does not promise that a job event has the ID from the registration. A
// different one is recorded, but the job is handled as usual.
func TestJobEventsWithAnotherRunnerIDCount(t *testing.T) {
	for name, tc := range map[string]struct {
		id   int64
		want int // audit entries about it
	}{"other ID": {8, 1}, "same ID": {7, 0}, "older listener": {0, 0}} {
		t.Run(name, func(t *testing.T) {
			c := newIdleRemovalCase(t)
			second := c.worker()
			second.ID, second.RunnerName, second.ProviderHandle = "w2", "r2", "container2"
			if err := c.st.UpsertWorker(t.Context(), second); err != nil {
				t.Fatal(err)
			}
			c.event["githubRunnerId"] = tc.id
			started := c.at.Add(time.Second)
			c.start(started)
			if got := c.worker(); got.State != core.WorkerBusy || got.JobID != "123" || !got.StartedAt.Equal(started) {
				t.Fatalf("not started: %+v", got)
			}
			c.post(http.StatusOK, nil)
			if got := c.worker(); got.JobResult != "succeeded" || got.State != core.WorkerCleanupPending || got.GitHubRunnerID != 7 ||
				!got.StartedAt.Equal(started) || got.StartedAtEstimated || !got.CompletedAt.Equal(c.at.Add(2*time.Minute)) {
				t.Errorf("not completed: %+v", got)
			}
			c.post(http.StatusOK, map[string]any{"runnerName": "r2", "jobId": "124"})
			mismatches := func() (n int) {
				events, err := c.st.ListAudit(t.Context(), 100)
				if err != nil {
					t.Fatal(err)
				}
				for _, e := range events {
					if e.Action == "github_runner_id_mismatch" {
						n++
						if !strings.Contains(e.SafeDetail, "GitHub runner 8, but the worker has 7") {
							t.Errorf("detail %q", e.SafeDetail)
						}
					}
				}
				return n
			}
			if n := mismatches(); n != tc.want {
				t.Errorf("%d audit entries for three events, want %d", n, tc.want)
			}
			if tc.want == 1 {
				c.svc.runnerIDMismatches["p"] = time.Now().Add(-runnerIDMismatchAuditInterval)
				c.post(http.StatusOK, nil)
				if n := mismatches(); n != 2 {
					t.Errorf("%d audit entries after an hour, want 2", n)
				}
			}
		})
	}
}

// Without a started message, a job that did not succeed may never have run.
func TestJobWithoutStartGetsNoRuntimeUnlessItSucceeded(t *testing.T) {
	for result, estimated := range map[string]bool{"succeeded": true, "": true, "failed": false, "canceled": false} {
		t.Run(result, func(t *testing.T) {
			c := newIdleRemovalCase(t)
			c.post(http.StatusOK, map[string]any{"result": result})
			w := c.worker()
			if w.StartedAtEstimated != estimated || w.StartedAt.IsZero() == estimated {
				t.Fatalf("start %v estimated=%v", w.StartedAt, w.StartedAtEstimated)
			}
			want := 0
			if estimated {
				want = 1
			}
			if got := summarizePoolLatenciesAt("p", []core.Worker{w}, nil, time.Now().UTC()); int(got.ExecutionSamples) != want {
				t.Errorf("%d runtime samples, want %d", got.ExecutionSamples, want)
			}
			if _, ok := ciaudit.ExecutionFromWorker(w); ok != estimated {
				t.Errorf("CI efficiency uses it: %v", ok)
			}
		})
	}
}

// A completion without a result counts as a success, so a failure to clean up
// afterwards is not a failed job.
func TestMissingResultIsNotAFailedJob(t *testing.T) {
	now := time.Now().UTC()
	for result, failures := range map[string]int{"completed": 0, "succeeded": 0, "failed": 1} {
		t.Run(result, func(t *testing.T) {
			w := core.Worker{ID: "w", PoolID: "p", State: core.WorkerDeleted, JobID: "1", JobResult: result, CompletedAt: now.Add(-time.Minute), FailedAt: now}
			if h := fleet.PoolRuntimeHealth("p", []core.Worker{w}, now); h.RecentFailures != failures {
				t.Errorf("runtime health %+v", h)
			}
			var p prometheusText
			writeWorkerMetrics(&p, []core.RunnerPool{{ID: "p", Name: "p"}}, nil, []core.Worker{w}, now)
			if got := strings.Contains(p.String(), `phase="job"} 1`); got != (failures == 1) {
				t.Errorf("metrics: %s", p.String())
			}
			w.State, w.FailedAt = core.WorkerCompleted, time.Time{}
			applyProviderAbsent(&w, now)
			if failed := w.State == core.WorkerFailed; failed != (failures == 1) {
				t.Errorf("a missing container left the worker %s", w.State)
			}
		})
	}
	// Without any result, the job's outcome is still to come.
	w := core.Worker{ID: "w", State: core.WorkerCompleted, CompletedAt: now}
	if applyProviderAbsent(&w, now); w.State != core.WorkerFailed || w.FailureReason != providerDisappearedBeforeCleanup {
		t.Errorf("%s %q", w.State, w.FailureReason)
	}
}
