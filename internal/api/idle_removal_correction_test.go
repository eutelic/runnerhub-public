package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/agenthub"
	"github.com/eutelic/runnerhub/internal/ciaudit"
	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/fleet"
	"github.com/eutelic/runnerhub/internal/reconcile"
	"github.com/eutelic/runnerhub/internal/store"
	"github.com/eutelic/runnerhub/internal/telemetry"
)

type idleRemovalCase struct {
	*testing.T
	path  string
	svc   *Service
	st    *store.SQLite
	at    time.Time // when GitHub assigned the job
	event map[string]any
}

// newIdleRemovalCase has a ready runner whose job started and ended before the
// listener handled any message about it.
func newIdleRemovalCase(t *testing.T) *idleRemovalCase {
	c := &idleRemovalCase{T: t, path: filepath.Join(t.TempDir(), "runnerhub.db"), at: time.Now().UTC().Add(-10 * time.Minute).Truncate(time.Millisecond)}
	c.open()
	host := core.Host{ID: "host", Name: "host", Provider: "docker", State: core.HostOnline, LastSeenAt: time.Now().UTC(), Capacity: core.Resources{CPUMillis: 8000, MemoryBytes: 32 << 30}}
	pool := core.RunnerPool{ID: "p", Name: "p", MaxConcurrency: 4, Resources: core.Resources{CPUMillis: 1000, MemoryBytes: 1 << 30}}
	if err := c.st.UpsertHost(t.Context(), host); err != nil {
		t.Fatal(err)
	}
	if err := c.st.UpsertPool(t.Context(), pool); err != nil {
		t.Fatal(err)
	}
	if err := c.st.UpsertWorker(t.Context(), core.Worker{ID: "w", HostID: host.ID, PoolID: "p", ProviderID: "docker", ProviderHandle: "container", RunnerName: "r", GitHubRunnerID: 7,
		State: core.WorkerReady, Scope: core.GitHubScope{Kind: core.ScopeRepository, Owner: "o", Repository: "r"}, Resources: pool.Resources,
		Usage:     core.ResourceUsageSummary{Samples: 3, PeakCPUMillis: 500, PeakMemoryBytes: 1 << 29, UpdatedAt: c.at.Add(time.Minute)},
		CreatedAt: c.at.Add(-time.Minute), RegisteredAt: c.at.Add(-30 * time.Second), UpdatedAt: c.at}); err != nil {
		t.Fatal(err)
	}
	c.event = map[string]any{"poolId": "p", "runnerName": "r", "state": "completed", "result": "succeeded", "repository": "o/r", "workflowRef": "o/r/.github/workflows/ci.yml@refs/heads/main",
		"workflowRunId": 42, "jobId": "123", "jobName": "build", "queuedAt": c.at.Add(-5 * time.Second), "acquiredAt": c.at, "completedAt": c.at.Add(2 * time.Minute)}
	return c
}

func (c *idleRemovalCase) open() {
	c.Helper()
	st, err := store.OpenSQLite(c.path)
	if err != nil {
		c.Fatal(err)
	}
	c.Cleanup(func() { _ = st.Close() })
	hub, err := agenthub.New(st, "enrollment-secret-long-enough", "agent-secret-long-enough-for-hmac-and-encryption")
	if err != nil {
		c.Fatal(err)
	}
	c.st, c.svc = st, &Service{Store: st, Hub: hub}
}

func (c *idleRemovalCase) worker() core.Worker {
	c.Helper()
	w, err := c.st.GetWorker(c.Context(), "w")
	if err != nil {
		c.Fatal(err)
	}
	return w
}

func (c *idleRemovalCase) post(want int, change map[string]any) {
	c.Helper()
	event := map[string]any{}
	for k, v := range c.event {
		event[k] = v
	}
	for k, v := range change {
		event[k] = v
	}
	raw, _ := json.Marshal(event)
	rec := httptest.NewRecorder()
	c.svc.scaleEvent(rec, httptest.NewRequest(http.MethodPost, "/api/v1/scale-events", strings.NewReader(string(raw))))
	if rec.Code != want {
		c.Fatalf("%v: status %d (%s), want %d", change, rec.Code, rec.Body, want)
	}
}

// removeIdle is the listener taking the vanished runner for an idle one.
func (c *idleRemovalCase) removeIdle(state core.WorkerState) core.Worker {
	c.Helper()
	full := c.event
	c.event = map[string]any{"poolId": "p", "runnerName": "r", "githubRunnerId": 7, "state": "idle-removed"}
	c.post(http.StatusOK, nil)
	c.event = full
	w := c.worker()
	if w.JobResult != idleRemovedResult || w.State != core.WorkerCleanupPending {
		c.Fatalf("not removed as idle: %+v", w)
	}
	if state != w.State {
		w.State = state
		if state == core.WorkerDeleted {
			w.ProviderHandle, w.CleanupOutcome = "", core.CleanupOutcomeRemoved
		}
		if err := c.st.UpsertWorker(c.Context(), w); err != nil {
			c.Fatal(err)
		}
	}
	return c.worker()
}

func TestCompletionCorrectsIdleRemoval(t *testing.T) {
	for _, state := range []core.WorkerState{core.WorkerCompleted, core.WorkerCleanupPending, core.WorkerDeleting, core.WorkerDeleted} {
		for _, result := range []string{"succeeded", "failed", "canceled", ""} {
			for _, restart := range []bool{false, true} {
				t.Run(string(state)+"/"+result+map[bool]string{true: "/restart"}[restart], func(t *testing.T) {
					c := newIdleRemovalCase(t)
					before := c.removeIdle(state)
					// The late started event carries the time it was handled.
					started := http.StatusOK
					if state == core.WorkerDeleted {
						started = http.StatusNotFound // the listener accepts this
					}
					c.post(started, map[string]any{"state": "busy", "result": "", "completedAt": time.Time{}, "startedAt": time.Now().UTC()})
					if got := c.worker(); !reflect.DeepEqual(got, before) {
						t.Fatalf("started event changed\n%+v\nto\n%+v", before, got)
					}
					if restart {
						_ = c.st.Close()
						c.open()
					}
					c.post(http.StatusOK, map[string]any{"result": result})
					got := c.worker()
					want := result
					if want == "" {
						want = "completed"
					}
					if got.JobResult != want || got.JobID != "123" || got.WorkflowRunID != 42 || got.Repository != "o/r" || got.JobName != "build" ||
						!got.StartedAt.Equal(c.at) || !got.StartedAtEstimated || !got.CompletedAt.Equal(c.at.Add(2*time.Minute)) {
						t.Errorf("not corrected: %+v", got)
					}
					wantState := state
					if state == core.WorkerCompleted {
						wantState = core.WorkerCleanupPending // cleanup is queued as usual
					}
					if got.State != wantState || got.ProviderHandle != before.ProviderHandle || got.CleanupOutcome != before.CleanupOutcome && state != core.WorkerCompleted ||
						!got.FailedAt.IsZero() || got.FailureReason != "" {
						t.Errorf("cleanup or failure changed:\n%+v\n%+v", before, got)
					}

					// Nothing changes it again.
					c.post(http.StatusOK, nil)
					c.post(http.StatusOK, map[string]any{"result": "failed"})
					other := http.StatusConflict
					if state == core.WorkerDeleted {
						other = http.StatusOK // acknowledged and ignored
					}
					c.post(other, map[string]any{"jobId": "999"})
					if again := c.worker(); !reflect.DeepEqual(again, got) {
						t.Errorf("a repeated or foreign completion changed\n%+v\nto\n%+v", got, again)
					}
				})
			}
		}
	}
}

func TestUnverifiedCompletionKeepsIdleRemoval(t *testing.T) {
	for name, change := range map[string]map[string]any{
		"another pool":         {"poolId": "q"},
		"another runner":       {"runnerName": "s"},
		"another runner ID":    {"githubRunnerId": 8},
		"another repository":   {"repository": "o/other"},
		"no repository":        {"repository": ""},
		"no workflow":          {"workflowRef": ""},
		"no run":               {"workflowRunId": 0},
		"no job":               {"jobId": ""},
		"job ID not GitHub's":  {"jobId": "x; y"},
		"still called idle":    {"result": "idle-removed"},
		"started, not ended":   {"state": "started", "result": ""},
		"failed without proof": {"state": "failed", "detail": "x"},
	} {
		for _, state := range []core.WorkerState{core.WorkerCleanupPending, core.WorkerDeleted} {
			t.Run(name+"/"+string(state), func(t *testing.T) {
				c := newIdleRemovalCase(t)
				before := c.removeIdle(state)
				status := http.StatusOK
				if name == "started, not ended" && state == core.WorkerDeleted {
					status = http.StatusNotFound
				}
				c.post(status, change)
				if got := c.worker(); !reflect.DeepEqual(got, before) {
					t.Errorf("changed\n%+v\nto\n%+v", before, got)
				}
			})
		}
	}
}

// Whatever reads the result must see the job once, and neither a retry nor an
// alert may follow from the correction.
func TestIdleRemovalCorrectionReachesReports(t *testing.T) {
	for _, result := range []string{"succeeded", "failed", "canceled"} {
		t.Run(result, func(t *testing.T) {
			ctx := t.Context()
			c := newIdleRemovalCase(t)
			host, err := c.st.UpdateHost(ctx, "host", func(h *core.Host) error { h.LastAutoWake = &core.AutoWakeRecord{Attempts: 2}; return nil })
			if err != nil || host.AutoWakeAttempts() != 2 {
				t.Fatal(host, err)
			}
			c.removeIdle(core.WorkerDeleted)
			c.post(http.StatusOK, map[string]any{"result": result})
			c.post(http.StatusOK, map[string]any{"result": result})

			now := time.Now().UTC()
			candidates, err := c.st.ListCIWorkerCandidates(ctx, now.Add(-time.Hour), now)
			if err != nil || len(candidates) != 1 {
				t.Fatalf("%d CI candidates (%v)", len(candidates), err)
			}
			if job, ok := ciaudit.ExecutionFromWorker(candidates[0]); !ok || job.CompletedAt.Sub(job.StartedAt) != 2*time.Minute {
				t.Errorf("CI execution %+v ok=%v", job, ok)
			}
			report := doJSONGet(t, c.svc.Handler(), "/api/v1/repositories/o/r/ci-efficiency?window=7d")
			if report["jobs"] != 1.0 {
				t.Errorf("CI efficiency counts %v jobs", report["jobs"])
			}

			w := c.worker()
			sized := 0
			if result == "succeeded" {
				sized = 1
			}
			if got := telemetry.RecommendResources(core.RunnerPool{ID: "p", Resources: w.Resources}, []core.Worker{w}).Jobs; got != sized {
				t.Errorf("sizing learned from %d jobs, want %d", got, sized)
			}
			health := fleet.PoolRuntimeHealth("p", []core.Worker{w}, now)
			if health.RecentFailures != 0 || health.State != "healthy" || !health.LastJobCompletedAt.Equal(w.CompletedAt) {
				t.Errorf("runtime health %+v", health)
			}
			if err := (&reconcile.Reconciler{Store: c.st, Hub: c.svc.Hub, Now: time.Now}).Once(ctx); err != nil {
				t.Fatal(err)
			}
			if err := c.svc.reconcileFleetAlertsAt(ctx, now); err != nil {
				t.Fatal(err)
			}
			alerts, err := c.st.ListFleetAlerts(ctx)
			if err != nil {
				t.Fatal(err)
			}
			for _, a := range alerts {
				if strings.HasSuffix(a.ID, ":p") {
					t.Errorf("alert %+v", a)
				}
			}
			losses, err := c.st.ListInfraRetries(ctx)
			if err != nil || len(losses) != 0 {
				t.Errorf("retries %+v (%v)", losses, err)
			}
			if h, err := c.st.GetHost(ctx, "host"); err != nil || h.AutoWakeAttempts() != 0 {
				t.Errorf("the host still counts %d failed wakes (%v)", h.AutoWakeAttempts(), err)
			}
		})
	}
}

// An organization runner's job must come from a repository its pool allows.
func TestIdleRemovalCorrectionObeysAllowlist(t *testing.T) {
	for repository, want := range map[string]string{"o/r": "succeeded", "o/other": idleRemovedResult, "x/r": idleRemovedResult} {
		for _, state := range []core.WorkerState{core.WorkerCleanupPending, core.WorkerDeleted} {
			t.Run(repository+"/"+string(state), func(t *testing.T) {
				c := newIdleRemovalCase(t)
				scope := core.GitHubScope{Kind: core.ScopeOrganization, Owner: "o"}
				w := c.worker()
				w.Scope = scope
				if err := c.st.UpsertWorker(t.Context(), w); err != nil {
					t.Fatal(err)
				}
				if err := c.st.UpsertPool(t.Context(), core.RunnerPool{ID: "p", Name: "p", Scope: scope, AllowedRepositories: []string{"o/r"}}); err != nil {
					t.Fatal(err)
				}
				c.removeIdle(state)
				c.post(http.StatusOK, map[string]any{"repository": repository})
				if got := c.worker(); got.JobResult != want || got.State != state {
					t.Errorf("result %q in state %s, want %q", got.JobResult, got.State, want)
				}
			})
		}
	}
}
