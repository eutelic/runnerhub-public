package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/agent"
	"github.com/eutelic/runnerhub/internal/agenthub"
	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/provider"
	"github.com/eutelic/runnerhub/internal/store"
)

type scaleEventLookupGuardStore struct {
	store.Store
	store.ScaleWorkerEventReader
}

type scaleEventInterleavedWriter struct {
	*store.SQLite
	beforeWrite func()
}

func (s *scaleEventInterleavedWriter) UpsertWorker(ctx context.Context, worker core.Worker) error {
	s.beforeWrite()
	return s.SQLite.UpsertWorker(ctx, worker)
}

func (s *scaleEventInterleavedWriter) UpdateWorkerIfUnchanged(ctx context.Context, before, after core.Worker) (bool, error) {
	s.beforeWrite()
	return s.SQLite.UpdateWorkerIfUnchanged(ctx, before, after)
}

func (s scaleEventLookupGuardStore) ListWorkers(context.Context) ([]core.Worker, error) {
	return nil, errors.New("unexpected full worker-history scan")
}

func TestScaleEventLooksUpOnlyMatchingWorkerIdentity(t *testing.T) {
	st, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	reader, ok := any(st).(store.ScaleWorkerEventReader)
	if !ok {
		t.Skip("requires SQLite's indexed worker lookup")
	}
	for _, wk := range []core.Worker{
		{ID: "active-match", PoolID: "pool", RunnerName: "runner", State: core.WorkerCleanupPending},
		{ID: "deleted-match", PoolID: "pool", RunnerName: "runner", State: core.WorkerDeleted},
		{ID: "other-pool", PoolID: "other", RunnerName: "runner", State: core.WorkerCleanupPending},
	} {
		if err := st.UpsertWorker(context.Background(), wk); err != nil {
			t.Fatal(err)
		}
	}
	svc := &Service{Store: scaleEventLookupGuardStore{Store: st, ScaleWorkerEventReader: reader}}
	body := `{"poolId":"pool","runnerName":"runner","state":"completed"}`
	req := httptest.NewRequest(http.MethodPost, "/api/v1/scale-events", strings.NewReader(body))
	rec := httptest.NewRecorder()
	svc.scaleEvent(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"id":"active-match"`) {
		t.Fatalf("status=%d body=%s, want active worker from the exact pool", rec.Code, rec.Body.String())
	}
}

func TestScaleEventUnknownTerminalIsIdempotent(t *testing.T) {
	st, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	svc := &Service{Store: st}
	for _, state := range []string{"completed", "canceled", "idle-removed", "failed"} {
		t.Run(state, func(t *testing.T) {
			body := `{"poolId":"pool-publisher","runnerName":"runner-missing","state":"` + state + `"}`
			req := httptest.NewRequest(http.MethodPost, "/api/v1/scale-events", strings.NewReader(body))
			rec := httptest.NewRecorder()

			svc.scaleEvent(rec, req)

			if rec.Code != http.StatusOK {
				t.Fatalf("status=%d body=%s, want 200", rec.Code, rec.Body.String())
			}
		})
	}
}

func TestScaleEventIdleRemovalRequiresCurrentUnassignedRunner(t *testing.T) {
	for _, tc := range []struct {
		name       string
		worker     core.Worker
		runnerID   int64
		jobName    string
		wantStatus int
	}{
		{
			name:     "ready runner with matching GitHub identity",
			worker:   core.Worker{ID: "worker-idle", PoolID: "pool-idle", RunnerName: "runner-idle", GitHubRunnerID: 77, State: core.WorkerReady},
			runnerID: 77, wantStatus: http.StatusOK,
		},
		{
			name:     "runner already busy",
			worker:   core.Worker{ID: "worker-busy", PoolID: "pool-idle", RunnerName: "runner-idle", GitHubRunnerID: 77, State: core.WorkerBusy, JobID: "job-1", StartedAt: time.Now().UTC()},
			runnerID: 77, wantStatus: http.StatusConflict,
		},
		{
			name:     "runner ID mismatch",
			worker:   core.Worker{ID: "worker-id-mismatch", PoolID: "pool-idle", RunnerName: "runner-idle", GitHubRunnerID: 77, State: core.WorkerReady},
			runnerID: 78, wantStatus: http.StatusConflict,
		},
		{
			name:     "event contains job identity",
			worker:   core.Worker{ID: "worker-event-job", PoolID: "pool-idle", RunnerName: "runner-idle", GitHubRunnerID: 77, State: core.WorkerReady},
			runnerID: 77, jobName: "build", wantStatus: http.StatusConflict,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			st, err := store.OpenSQLite(":memory:")
			if err != nil {
				t.Fatal(err)
			}
			defer st.Close()
			if err := st.UpsertWorker(ctx, tc.worker); err != nil {
				t.Fatal(err)
			}
			svc := &Service{Store: st}
			body := fmt.Sprintf(`{"poolId":"pool-idle","runnerName":"runner-idle","state":"idle-removed","githubRunnerId":%d,"jobName":%q}`, tc.runnerID, tc.jobName)
			rec := httptest.NewRecorder()
			svc.scaleEvent(rec, httptest.NewRequest(http.MethodPost, "/api/v1/scale-events", strings.NewReader(body)))
			if rec.Code != tc.wantStatus {
				t.Fatalf("status=%d body=%s, want %d", rec.Code, rec.Body.String(), tc.wantStatus)
			}
			got, err := st.GetWorker(ctx, tc.worker.ID)
			if err != nil {
				t.Fatal(err)
			}
			if tc.wantStatus == http.StatusOK {
				if got.State != core.WorkerCompleted || got.JobResult != "idle-removed" || got.CompletedAt.IsZero() {
					t.Fatalf("worker was not claimed for cleanup: %+v", got)
				}
				late := `{"poolId":"pool-idle","runnerName":"runner-idle","state":"busy","workflowRunId":99,"jobId":"late-job"}`
				lateRec := httptest.NewRecorder()
				svc.scaleEvent(lateRec, httptest.NewRequest(http.MethodPost, "/api/v1/scale-events", strings.NewReader(late)))
				if lateRec.Code != http.StatusOK {
					t.Fatalf("late busy callback status=%d body=%s", lateRec.Code, lateRec.Body.String())
				}
				got, err = st.GetWorker(ctx, tc.worker.ID)
				if err != nil || got.State != core.WorkerCompleted || got.JobResult != "idle-removed" {
					t.Fatalf("late callback reopened idle removal: %+v %v", got, err)
				}
			} else if got.State != tc.worker.State || got.JobResult != tc.worker.JobResult {
				t.Fatalf("rejected idle-removal event mutated worker: %+v", got)
			}
		})
	}
}

func TestScaleEventUnknownBusyStillFails(t *testing.T) {
	st, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	svc := &Service{Store: st}
	body := `{"poolId":"pool-publisher","runnerName":"runner-missing","state":"busy"}`
	req := httptest.NewRequest(http.MethodPost, "/api/v1/scale-events", strings.NewReader(body))
	rec := httptest.NewRecorder()

	svc.scaleEvent(rec, req)

	if rec.Code != http.StatusNotFound {
		t.Fatalf("status=%d body=%s, want 404", rec.Code, rec.Body.String())
	}
}

// TestScaleEventTerminalReplayCannotResurrectCleanup verifies that valid late
// completion/cancellation callbacks do not overwrite the terminal outcome,
// restart deletion, or regress cleanup_pending/deleting to completed.
func TestScaleEventTerminalReplayCannotResurrectCleanup(t *testing.T) {
	for _, state := range []string{"completed", "canceled", "failed"} {
		for _, cleanup := range []core.WorkerState{core.WorkerCleanupPending, core.WorkerDeleting} {
			t.Run(string(cleanup)+"/"+state, func(t *testing.T) {
				ctx := context.Background()
				st, err := store.OpenSQLite(":memory:")
				if err != nil {
					t.Fatal(err)
				}
				defer st.Close()
				updated := time.Now().UTC().Add(-time.Minute).Truncate(time.Millisecond)
				completed := updated.Add(-time.Minute)
				original := core.Worker{
					ID: "worker-dedup", PoolID: "pool-dedup", RunnerName: "runner-dedup",
					Scope:      core.GitHubScope{Kind: core.ScopeRepository, Owner: "eutelic", Repository: "runnerhub"},
					Repository: "eutelic/runnerhub", WorkflowRef: ".github/workflows/ci.yml",
					WorkflowRunID: 42, JobID: "123", JobResult: "succeeded",
					ProviderHandle: "owned-container", State: cleanup, UpdatedAt: updated, CompletedAt: completed,
				}
				if err := st.UpsertWorker(ctx, original); err != nil {
					t.Fatal(err)
				}
				svc := &Service{Store: st}
				body := fmt.Sprintf(`{"poolId":"pool-dedup","runnerName":"runner-dedup","state":%q,"repository":"eutelic/runnerhub","workflowRef":".github/workflows/ci.yml","workflowRunId":42,"jobId":"123","result":"failed"}`, state)
				for i := 0; i < 3; i++ {
					req := httptest.NewRequest(http.MethodPost, "/api/v1/scale-events", strings.NewReader(body))
					rec := httptest.NewRecorder()
					svc.scaleEvent(rec, req)
					if rec.Code != http.StatusOK {
						t.Fatalf("replay %d status=%d body=%s", i, rec.Code, rec.Body.String())
					}
				}
				got, err := st.GetWorker(ctx, original.ID)
				if err != nil {
					t.Fatal(err)
				}
				if got.State != cleanup || got.JobResult != original.JobResult ||
					!got.CompletedAt.Equal(completed) || !got.UpdatedAt.Equal(updated) || got.ProviderHandle != original.ProviderHandle {
					t.Fatalf("replayed terminal event changed durable cleanup state: %#v", got)
				}
			})
		}
	}
}

func TestScaleEventCleanupReplayRejectsConflictingIdentity(t *testing.T) {
	ctx := context.Background()
	st, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	wk := core.Worker{
		ID: "worker-auth", PoolID: "pool-auth", RunnerName: "runner-auth",
		State: core.WorkerCleanupPending, Repository: "eutelic/runnerhub",
		WorkflowRef: ".github/workflows/ci.yml", WorkflowRunID: 42, JobID: "123",
		UpdatedAt: time.Now().UTC(),
	}
	if err := st.UpsertWorker(ctx, wk); err != nil {
		t.Fatal(err)
	}
	svc := &Service{Store: st}
	for _, mutation := range []string{
		`"jobId":"124"`, `"workflowRunId":43`,
		`"repository":"outside/other"`, `"workflowRef":"other.yml"`,
	} {
		body := `{"poolId":"pool-auth","runnerName":"runner-auth","state":"completed",` + mutation + `}`
		rec := httptest.NewRecorder()
		svc.scaleEvent(rec, httptest.NewRequest(http.MethodPost, "/api/v1/scale-events", strings.NewReader(body)))
		if rec.Code != http.StatusConflict {
			t.Fatalf("mismatch %s status=%d body=%s", mutation, rec.Code, rec.Body.String())
		}
	}
	got, err := st.GetWorker(ctx, wk.ID)
	if err != nil || got.State != core.WorkerCleanupPending {
		t.Fatalf("identity mismatch mutated worker: %+v %v", got, err)
	}
}

func TestScaleEventConcurrentTerminalReplaysRemainCleanupPending(t *testing.T) {
	ctx := context.Background()
	st, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	original := core.Worker{
		ID: "worker-race", PoolID: "pool-race", RunnerName: "runner-race",
		State: core.WorkerCleanupPending, WorkflowRunID: 42, JobID: "123",
		JobResult: "succeeded", UpdatedAt: time.Now().UTC(),
	}
	if err := st.UpsertWorker(ctx, original); err != nil {
		t.Fatal(err)
	}
	svc := &Service{Store: st}
	const count = 16
	results := make(chan int, count)
	var wg sync.WaitGroup
	for i := 0; i < count; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rec := httptest.NewRecorder()
			svc.scaleEvent(rec, httptest.NewRequest(http.MethodPost, "/api/v1/scale-events",
				strings.NewReader(`{"poolId":"pool-race","runnerName":"runner-race","state":"completed","workflowRunId":42,"jobId":"123","result":"failure"}`)))
			results <- rec.Code
		}()
	}
	wg.Wait()
	close(results)
	for code := range results {
		if code != http.StatusOK {
			t.Errorf("concurrent callback status=%d", code)
		}
	}
	got, err := st.GetWorker(ctx, original.ID)
	if err != nil || got.State != core.WorkerCleanupPending || got.JobResult != original.JobResult {
		t.Fatalf("concurrent callbacks regressed cleanup: %#v %v", got, err)
	}
}

func TestScaleEventLateStartedDoesNotReopenCleanup(t *testing.T) {
	ctx := context.Background()
	st, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	before := time.Now().UTC().Add(-time.Minute)
	wk := core.Worker{
		ID: "worker-late-start", PoolID: "pool-late-start", RunnerName: "runner-late-start",
		State: core.WorkerCleanupPending, Repository: "eutelic/runnerhub",
		WorkflowRef: ".github/workflows/ci.yml", JobID: "123", WorkflowRunID: 42,
		JobResult: "succeeded", CompletedAt: before, UpdatedAt: before,
	}
	if err := st.UpsertWorker(ctx, wk); err != nil {
		t.Fatal(err)
	}
	svc := &Service{Store: st}
	body := `{"poolId":"pool-late-start","runnerName":"runner-late-start","state":"busy","repository":"eutelic/runnerhub","workflowRef":".github/workflows/ci.yml","workflowRunId":42,"jobId":"123"}`
	for i := 0; i < 2; i++ {
		r := httptest.NewRecorder()
		svc.scaleEvent(r, httptest.NewRequest(http.MethodPost, "/api/v1/scale-events", strings.NewReader(body)))
		if r.Code != http.StatusOK {
			t.Fatalf("late started callback status=%d body=%s", r.Code, r.Body.String())
		}
	}
	got, err := st.GetWorker(ctx, wk.ID)
	if err != nil || got.State != core.WorkerCleanupPending || !got.CompletedAt.Equal(before) || got.JobResult != wk.JobResult || !got.StartedAt.IsZero() {
		t.Fatalf("late start mutated cleaned-up job: %+v %v", got, err)
	}
	for _, mismatch := range []string{
		`{"poolId":"pool-late-start","runnerName":"runner-late-start","state":"busy","workflowRunId":42,"jobId":"other"}`,
		`{"poolId":"pool-late-start","runnerName":"runner-late-start","state":"busy","workflowRunId":41,"jobId":"123"}`,
		`{"poolId":"pool-late-start","runnerName":"runner-late-start","state":"busy"}`,
	} {
		r := httptest.NewRecorder()
		svc.scaleEvent(r, httptest.NewRequest(http.MethodPost, "/api/v1/scale-events", strings.NewReader(mismatch)))
		if r.Code != http.StatusConflict {
			t.Fatalf("unverified started event status=%d body=%s", r.Code, r.Body.String())
		}
	}
}

func registeringScaleWorker() core.Worker {
	now := time.Now().UTC().Truncate(time.Millisecond)
	return core.Worker{
		ID: "worker-out-of-order", HostID: "host-out-of-order", PoolID: "pool-out-of-order",
		RunnerName: "runner-out-of-order", ProviderID: "docker", ProviderHandle: "container-out-of-order",
		Scope:      core.GitHubScope{Kind: core.ScopeRepository, Owner: "eutelic", Repository: "runnerhub"},
		Repository: "eutelic/runnerhub", WorkflowRef: "eutelic/runnerhub/.github/workflows/ci.yml@main",
		WorkflowRunID: 4200, JobID: "12345", State: core.WorkerRegistering,
		CreatedAt: now, UpdatedAt: now,
	}
}

func postScaleEventBody(svc *Service, body string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	svc.scaleEvent(rec, httptest.NewRequest(http.MethodPost, "/api/v1/scale-events", strings.NewReader(body)))
	return rec
}

func TestScaleEventCompletionBeforeStartedIsVerifiedAndCleansUpOnce(t *testing.T) {
	ctx := context.Background()
	st, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	wk := registeringScaleWorker()
	if err := st.UpsertHost(ctx, core.Host{ID: wk.HostID}); err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertWorker(ctx, wk); err != nil {
		t.Fatal(err)
	}
	hub, err := agenthub.New(st, "enrollment-secret-long-enough", "agent-secret-long-enough-for-hmac-and-encryption")
	if err != nil {
		t.Fatal(err)
	}
	svc := &Service{Store: st, Hub: hub}
	completedAt := time.Date(2026, 11, 18, 16, 0, 0, 0, time.UTC)
	body := fmt.Sprintf("{\"poolId\":%q,\"runnerName\":%q,\"state\":\"completed\",\"repository\":%q,\"workflowRef\":%q,\"workflowRunId\":4200,\"jobId\":\"12345\",\"completedAt\":%q,\"result\":\"success\"}",
		wk.PoolID, wk.RunnerName, wk.Repository, wk.WorkflowRef, completedAt.Format(time.RFC3339Nano))

	const callbacks = 16
	results := make(chan int, callbacks)
	var wg sync.WaitGroup
	for i := 0; i < callbacks; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			results <- postScaleEventBody(svc, body).Code
		}()
	}
	wg.Wait()
	close(results)
	for code := range results {
		if code != http.StatusOK {
			t.Errorf("completion callback status=%d, want 200", code)
		}
	}

	got, err := st.GetWorker(ctx, wk.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.State != core.WorkerCleanupPending || got.JobResult != "success" || !got.CompletedAt.Equal(completedAt) {
		t.Fatalf("terminal worker state/result/time = %s/%q/%s", got.State, got.JobResult, got.CompletedAt)
	}
	if !got.StartedAt.IsZero() || !got.RegisteredAt.IsZero() {
		t.Fatalf("out-of-order completion invented start/registration timestamps: started=%s registered=%s", got.StartedAt, got.RegisteredAt)
	}
	commands, err := st.LeaseCommands(ctx, wk.HostID, time.Now().UTC(), time.Now().UTC().Add(time.Minute), callbacks)
	if err != nil {
		t.Fatal(err)
	}
	if len(commands) != 1 {
		t.Fatalf("cleanup commands=%d, want exactly one", len(commands))
	}
}

func TestScaleEventCompletionAfterCleanProviderExit(t *testing.T) {
	for _, afterDelete := range []bool{false, true} {
		t.Run(fmt.Sprintf("after delete=%t", afterDelete), func(t *testing.T) {
			ctx := t.Context()
			st, err := store.OpenSQLite(":memory:")
			if err != nil {
				t.Fatal(err)
			}
			defer st.Close()
			wk := registeringScaleWorker()
			if err := st.UpsertHost(ctx, core.Host{ID: wk.HostID}); err != nil {
				t.Fatal(err)
			}
			if err := st.UpsertWorker(ctx, wk); err != nil {
				t.Fatal(err)
			}
			hub, err := agenthub.New(st, "enrollment-secret-long-enough", "agent-secret-long-enough-for-hmac-and-encryption")
			if err != nil {
				t.Fatal(err)
			}
			svc := &Service{Store: st, Hub: hub}
			hub.SetResultHandler(svc.HandleAgentResult)
			exitCode := 0
			if err := svc.HandleAgentResult(ctx, wk.HostID, agent.CommandResult{WorkerID: wk.ID, OK: true,
				State: &provider.WorkerState{State: core.WorkerCompleted, ExitCode: &exitCode}}); err != nil {
				t.Fatal(err)
			}
			commands := hub.Next(wk.HostID)
			if len(commands) != 1 || commands[0].Type != agent.CommandDelete {
				t.Fatalf("expected one delete command, got %+v", commands)
			}
			wantState := core.WorkerCleanupPending
			if afterDelete {
				if err := hub.HandleResult(ctx, wk.HostID, agent.CommandResult{CommandID: commands[0].ID, WorkerID: wk.ID, OK: true}); err != nil {
					t.Fatal(err)
				}
				wantState = core.WorkerDeleted
			}
			body := fmt.Sprintf(`{"poolId":%q,"runnerName":%q,"state":"completed","repository":%q,"workflowRef":%q,"workflowRunId":4200,"jobId":"12345","result":"success"}`,
				wk.PoolID, wk.RunnerName, wk.Repository, wk.WorkflowRef)
			if !afterDelete {
				mismatch := strings.Replace(body, `"jobId":"12345"`, `"jobId":"999"`, 1)
				if rec := postScaleEventBody(svc, mismatch); rec.Code != http.StatusConflict {
					t.Fatalf("conflicting completion status=%d body=%s", rec.Code, rec.Body.String())
				}
			}
			if rec := postScaleEventBody(svc, body); rec.Code != http.StatusOK {
				t.Fatalf("verified completion status=%d body=%s", rec.Code, rec.Body.String())
			}
			if rec := postScaleEventBody(svc, strings.Replace(body, `"success"`, `"failure"`, 1)); rec.Code != http.StatusOK {
				t.Fatalf("replayed completion status=%d body=%s", rec.Code, rec.Body.String())
			}
			if err := svc.HandleAgentResult(ctx, wk.HostID, agent.CommandResult{WorkerID: wk.ID, OK: true,
				State: &provider.WorkerState{State: core.WorkerCompleted, ExitCode: &exitCode}}); err != nil {
				t.Fatal(err)
			}
			got, err := st.GetWorker(ctx, wk.ID)
			if err != nil {
				t.Fatal(err)
			}
			if got.State != wantState || got.JobResult != "success" || got.CompletedAt.IsZero() || !got.StartedAtEstimated || !got.RegisteredAt.IsZero() || !got.FailedAt.IsZero() {
				t.Fatalf("completion lost job evidence or changed cleanup: %+v", got)
			}
			if extra := hub.Next(wk.HostID); len(extra) != 0 {
				t.Fatalf("completion requeued deletion: %+v", extra)
			}
		})
	}
}

func TestScaleEventDoesNotOverwriteConcurrentCleanup(t *testing.T) {
	ctx := t.Context()
	st, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	wk := registeringScaleWorker()
	if err := st.UpsertWorker(ctx, wk); err != nil {
		t.Fatal(err)
	}
	deleted := wk
	deleted.State, deleted.ProviderHandle, deleted.JobResult = core.WorkerDeleted, "", "failure"
	deleted.CompletedAt = time.Now().UTC()
	stWithRace := &scaleEventInterleavedWriter{SQLite: st, beforeWrite: sync.OnceFunc(func() {
		// The callback obtained the registering snapshot before another writer
		// recorded and removed the worker. Its save must use the newer row.
		if err := st.UpsertWorker(ctx, deleted); err != nil {
			t.Fatal(err)
		}
	})}
	body := fmt.Sprintf(`{"poolId":%q,"runnerName":%q,"state":"completed","repository":%q,"workflowRef":%q,"workflowRunId":4200,"jobId":"12345","result":"success"}`,
		wk.PoolID, wk.RunnerName, wk.Repository, wk.WorkflowRef)
	if rec := postScaleEventBody(&Service{Store: stWithRace}, body); rec.Code != http.StatusOK {
		t.Fatalf("racing completion status=%d body=%s", rec.Code, rec.Body.String())
	}
	got, err := st.GetWorker(ctx, wk.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.State != deleted.State || got.ProviderHandle != deleted.ProviderHandle || got.JobResult != deleted.JobResult || !got.CompletedAt.Equal(deleted.CompletedAt) {
		t.Fatalf("racing completion overwrote deleted worker: %+v", got)
	}
}

func TestScaleEventRegisteringCompletionRejectsMissingOrConflictingIdentity(t *testing.T) {
	base := "\"poolId\":\"pool-out-of-order\",\"runnerName\":\"runner-out-of-order\",\"state\":\"completed\",\"repository\":\"eutelic/runnerhub\",\"workflowRef\":\"eutelic/runnerhub/.github/workflows/ci.yml@main\",\"workflowRunId\":4200,\"jobId\":\"12345\""
	cases := []struct {
		name   string
		mutate func(string) string
	}{
		{"missing repository", func(body string) string { return strings.Replace(body, "\"repository\":\"eutelic/runnerhub\",", "", 1) }},
		{"missing workflow", func(body string) string {
			return strings.Replace(body, "\"workflowRef\":\"eutelic/runnerhub/.github/workflows/ci.yml@main\",", "", 1)
		}},
		{"missing run ID", func(body string) string { return strings.Replace(body, "\"workflowRunId\":4200,", "", 1) }},
		{"missing job ID", func(body string) string { return strings.Replace(body, ",\"jobId\":\"12345\"", "", 1) }},
		{"wrong repository", func(body string) string {
			return strings.Replace(body, "\"repository\":\"eutelic/runnerhub\"", "\"repository\":\"outside/other\"", 1)
		}},
		{"wrong workflow", func(body string) string {
			return strings.Replace(body, "\"workflowRef\":\"eutelic/runnerhub/.github/workflows/ci.yml@main\"", "\"workflowRef\":\"outside/other.yml\"", 1)
		}},
		{"wrong run ID", func(body string) string {
			return strings.Replace(body, "\"workflowRunId\":4200", "\"workflowRunId\":4201", 1)
		}},
		{"wrong job ID", func(body string) string {
			return strings.Replace(body, "\"jobId\":\"12345\"", "\"jobId\":\"12346\"", 1)
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			st, err := store.OpenSQLite(":memory:")
			if err != nil {
				t.Fatal(err)
			}
			defer st.Close()
			wk := registeringScaleWorker()
			if err := st.UpsertWorker(ctx, wk); err != nil {
				t.Fatal(err)
			}
			body := "{" + tc.mutate(base) + "}"
			rec := postScaleEventBody(&Service{Store: st}, body)
			if rec.Code != http.StatusConflict {
				t.Fatalf("status=%d body=%s, want 409", rec.Code, rec.Body.String())
			}
			got, err := st.GetWorker(ctx, wk.ID)
			if err != nil {
				t.Fatal(err)
			}
			if got.State != core.WorkerRegistering || got.JobResult != "" || !got.StartedAt.IsZero() || !got.CompletedAt.IsZero() {
				t.Fatalf("rejected callback mutated worker: %+v", got)
			}
		})
	}
}

func TestScaleEventCanceledBeforeStartedIsAccepted(t *testing.T) {
	ctx := context.Background()
	st, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	wk := registeringScaleWorker()
	if err := st.UpsertWorker(ctx, wk); err != nil {
		t.Fatal(err)
	}
	hub, err := agenthub.New(st, "enrollment-secret-long-enough", "agent-secret-long-enough-for-hmac-and-encryption")
	if err != nil {
		t.Fatal(err)
	}
	svc := &Service{Store: st, Hub: hub}
	body := fmt.Sprintf("{\"poolId\":%q,\"runnerName\":%q,\"state\":\"canceled\",\"repository\":%q,\"workflowRef\":%q,\"workflowRunId\":4200,\"jobId\":\"12345\",\"result\":\"cancelled\"}",
		wk.PoolID, wk.RunnerName, wk.Repository, wk.WorkflowRef)
	if rec := postScaleEventBody(svc, body); rec.Code != http.StatusOK {
		t.Fatalf("canceled completion status=%d body=%s", rec.Code, rec.Body.String())
	}
	got, err := st.GetWorker(ctx, wk.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.State != core.WorkerCleanupPending || got.JobResult != "cancelled" || !got.StartedAt.IsZero() || !got.RegisteredAt.IsZero() {
		t.Fatalf("out-of-order cancellation state/result/timestamps = %s/%q/%s/%s", got.State, got.JobResult, got.StartedAt, got.RegisteredAt)
	}
}

func TestScaleEventStartedReplayKeepsEarliestStart(t *testing.T) {
	ctx := context.Background()
	st, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	worker := core.Worker{ID: "worker-started", PoolID: "pool", RunnerName: "runner", State: core.WorkerReady}
	if err := st.UpsertWorker(ctx, worker); err != nil {
		t.Fatal(err)
	}

	svc := &Service{Store: st}
	busy := postScaleEventBody(svc, `{"poolId":"pool","runnerName":"runner","state":"busy","jobId":"123","workflowRunId":456}`)
	if busy.Code != http.StatusOK {
		t.Fatalf("busy status=%d body=%s", busy.Code, busy.Body.String())
	}
	observed, err := st.GetWorker(ctx, worker.ID)
	if err != nil || observed.StartedAt.IsZero() {
		t.Fatalf("expected approximate start from busy observation: %v, %v", observed.StartedAt, err)
	}
	start := observed.StartedAt.Add(-2 * time.Minute).Truncate(time.Second)
	for _, sentAt := range []time.Time{start, start.Add(time.Minute)} {
		body := fmt.Sprintf(`{"poolId":"pool","runnerName":"runner","state":"started","jobId":"123","workflowRunId":456,"startedAt":%q}`, sentAt.Format(time.RFC3339))
		req := httptest.NewRequest(http.MethodPost, "/api/v1/scale-events", strings.NewReader(body))
		rec := httptest.NewRecorder()
		svc.scaleEvent(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
		}
	}
	got, err := st.GetWorker(ctx, worker.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !got.StartedAt.Equal(start) {
		t.Fatalf("started at %v, want %v", got.StartedAt, start)
	}
}

func TestRegistrationCompletionBrokerIdentity(t *testing.T) {
	const broker = "b387886f-cb09-491b-b4ff-cf4442a90482"
	for _, tc := range []struct {
		id, recorded string
		want         int
	}{
		{broker, "", 200}, {broker, broker, 200}, {broker, "b387886f-cb09-491b-b4ff-cf4442a90483", 409},
		{"00000000-0000-0000-0000-000000000000", "", 409}, {"not-a-uuid", "", 409}, {"-1", "", 409},
	} {
		st, err := store.OpenSQLite(":memory:")
		if err != nil {
			t.Fatal(err)
		}
		wk := registeringScaleWorker()
		wk.JobID = tc.recorded
		wk.ProviderHandle = ""
		if tc.recorded != "" {
			wk.GitHubJobID = "123"
		}
		if err := st.UpsertWorker(t.Context(), wk); err != nil {
			t.Fatal(err)
		}
		body := fmt.Sprintf(`{"poolId":%q,"runnerName":%q,"state":"completed","repository":%q,"workflowRef":%q,"workflowRunId":4200,"jobId":%q,"result":"success"}`, wk.PoolID, wk.RunnerName, wk.Repository, wk.WorkflowRef, tc.id)
		rec := postScaleEventBody(&Service{Store: st}, body)
		got, err := st.GetWorker(t.Context(), wk.ID)
		st.Close()
		if err != nil || rec.Code != tc.want || got.GitHubJobID != wk.GitHubJobID {
			t.Fatalf("job %q recorded %q: %d %s %v", tc.id, tc.recorded, rec.Code, rec.Body.String(), err)
		}
		if tc.want == 200 && (got.JobID != broker || got.State != core.WorkerCompleted || !got.StartedAtEstimated) {
			t.Fatalf("incorrect completion: %+v", got)
		}
		if tc.want == 409 && got.State != core.WorkerRegistering {
			t.Fatal("conflict advanced worker")
		}
	}
}

// The host reports a created container separately from GitHub's job events, so
// either can arrive first. Refusing the event makes the listener exit and
// receive it again, which stops the whole pool.
func TestScaleEventBeforeCreateResultIsAccepted(t *testing.T) {
	for _, workerState := range []core.WorkerState{core.WorkerProvisioning, core.WorkerStarting} {
		for _, events := range [][]string{{"started"}, {"started", "completed"}, {"completed"}} {
			t.Run(fmt.Sprintf("%s/%s", workerState, strings.Join(events, "+")), func(t *testing.T) {
				ctx := context.Background()
				st, err := store.OpenSQLite(":memory:")
				if err != nil {
					t.Fatal(err)
				}
				defer st.Close()
				wk := registeringScaleWorker()
				wk.State, wk.ProviderHandle, wk.JobID, wk.WorkflowRunID = workerState, "", "", 0
				if err := st.UpsertHost(ctx, core.Host{ID: wk.HostID}); err != nil {
					t.Fatal(err)
				}
				if err := st.UpsertWorker(ctx, wk); err != nil {
					t.Fatal(err)
				}
				hub, err := agenthub.New(st, "enrollment-secret-long-enough", "agent-secret-long-enough-for-hmac-and-encryption")
				if err != nil {
					t.Fatal(err)
				}
				svc := &Service{Store: st, Hub: hub}
				if err := hub.Enqueue(wk.HostID, agent.Command{Type: agent.CommandCreate, WorkerID: wk.ID, Provider: wk.ProviderID}); err != nil {
					t.Fatal(err)
				}
				commands, err := st.LeaseCommands(ctx, wk.HostID, time.Now().UTC(), time.Now().UTC().Add(time.Minute), 1)
				if err != nil || len(commands) != 1 {
					t.Fatalf("leased %d creates: %v", len(commands), err)
				}
				for _, event := range events {
					body := fmt.Sprintf(`{"poolId":%q,"runnerName":%q,"state":%q,"repository":%q,"workflowRef":%q,"workflowRunId":4200,"jobId":"12345"}`,
						wk.PoolID, wk.RunnerName, event, wk.Repository, wk.WorkflowRef)
					if rec := postScaleEventBody(svc, body); rec.Code != http.StatusOK {
						t.Fatalf("%s status=%d body=%s", event, rec.Code, rec.Body)
					}
				}
				if err := svc.HandleAgentResult(ctx, wk.HostID, agent.CommandResult{
					CommandID: commands[0].ID, WorkerID: wk.ID, OK: true, Handle: &provider.WorkerHandle{ProviderID: "container", HostID: wk.HostID},
				}); err != nil {
					t.Fatal(err)
				}
				got, err := st.GetWorker(ctx, wk.ID)
				if err != nil {
					t.Fatal(err)
				}
				want := core.WorkerBusy
				if events[len(events)-1] == "completed" {
					want = core.WorkerCleanupPending
				}
				if got.State != want || got.ProviderHandle != "container" || got.JobID != "12345" {
					t.Fatalf("worker = %s handle=%q job=%q, want %s with the created container", got.State, got.ProviderHandle, got.JobID, want)
				}
			})
		}
	}
}

// A very short job's container can exit before GitHub's started event arrives.
func TestScaleEventFirstStartAfterExitIsIgnored(t *testing.T) {
	for _, state := range []core.WorkerState{core.WorkerFailed, core.WorkerCleanupPending, core.WorkerDeleting} {
		t.Run(string(state), func(t *testing.T) {
			st, err := store.OpenSQLite(":memory:")
			if err != nil {
				t.Fatal(err)
			}
			defer st.Close()
			wk := registeringScaleWorker()
			wk.State, wk.JobID, wk.WorkflowRunID = state, "", 0
			if err := st.UpsertWorker(t.Context(), wk); err != nil {
				t.Fatal(err)
			}
			svc := &Service{Store: st}
			body := `{"poolId":"pool-out-of-order","runnerName":"runner-out-of-order","state":"started"%s}`
			if rec := postScaleEventBody(svc, fmt.Sprintf(body, `,"workflowRunId":4200,"jobId":"12345"`)); rec.Code != http.StatusOK {
				t.Fatalf("status=%d body=%s", rec.Code, rec.Body)
			}
			if rec := postScaleEventBody(svc, fmt.Sprintf(body, "")); rec.Code != http.StatusConflict {
				t.Fatalf("event without a job: status=%d body=%s", rec.Code, rec.Body)
			}
			if got, err := st.GetWorker(t.Context(), wk.ID); err != nil || got.State != state || !got.StartedAt.IsZero() {
				t.Fatalf("late start changed the worker: %+v %v", got, err)
			}
		})
	}
}

// GitHub's completed event can arrive after the host reported the container's
// exit, and even after its removal. The job's result must still be recorded.
func TestScaleEventCompletionAfterExitRecordsResult(t *testing.T) {
	exitCode := 0
	exited := agent.CommandResult{OK: true, State: &provider.WorkerState{State: core.WorkerCompleted, ExitCode: &exitCode}}
	createFailed := agent.CommandResult{SafeError: "missing worker spec"}
	for _, tc := range []struct {
		name    string
		state   core.WorkerState
		started string // "before" or "after" the host's report, or neither
		result  agent.CommandResult
		deleted bool
		reason  string
	}{
		{name: "idle exit", state: core.WorkerReady, result: exited},
		{name: "idle exit then started", state: core.WorkerReady, started: "after", result: exited},
		{name: "idle exit then started, removed", state: core.WorkerReady, started: "after", result: exited, deleted: true},
		{name: "busy exit", state: core.WorkerReady, started: "before", result: exited},
		{name: "busy exit, removed", state: core.WorkerReady, started: "before", result: exited, deleted: true},
		{name: "create failed after the job started", state: core.WorkerProvisioning, started: "before", result: createFailed, reason: "missing worker spec"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			st, err := store.OpenSQLite(":memory:")
			if err != nil {
				t.Fatal(err)
			}
			defer st.Close()
			wk := registeringScaleWorker()
			wk.State, wk.JobID, wk.WorkflowRunID = tc.state, "", 0
			if tc.state == core.WorkerProvisioning {
				wk.ProviderHandle = ""
			}
			if err := st.UpsertHost(ctx, core.Host{ID: wk.HostID}); err != nil {
				t.Fatal(err)
			}
			if err := st.UpsertWorker(ctx, wk); err != nil {
				t.Fatal(err)
			}
			hub, err := agenthub.New(st, "enrollment-secret-long-enough", "agent-secret-long-enough-for-hmac-and-encryption")
			if err != nil {
				t.Fatal(err)
			}
			svc := &Service{Store: st, Hub: hub}
			hub.SetResultHandler(svc.HandleAgentResult)
			post := func(state, jobID string) int {
				return postScaleEventBody(svc, fmt.Sprintf(`{"poolId":%q,"runnerName":%q,"state":%q,"repository":%q,"workflowRef":%q,"workflowRunId":4200,"jobId":%q,"result":%q}`,
					wk.PoolID, wk.RunnerName, state, wk.Repository, wk.WorkflowRef, jobID, map[string]string{"completed": "succeeded"}[state])).Code
			}
			if tc.started == "before" && post("started", "12345") != http.StatusOK {
				t.Fatal("started event was refused")
			}
			res := tc.result
			res.WorkerID = wk.ID
			if err := svc.HandleAgentResult(ctx, wk.HostID, res); err != nil {
				t.Fatal(err)
			}
			if tc.started == "after" && post("started", "12345") != http.StatusOK {
				t.Fatal("late started event was refused")
			}
			if tc.deleted {
				commands := hub.Next(wk.HostID)
				if len(commands) != 1 || commands[0].Type != agent.CommandDelete {
					t.Fatalf("expected one delete, got %+v", commands)
				}
				if err := hub.HandleResult(ctx, wk.HostID, agent.CommandResult{CommandID: commands[0].ID, WorkerID: wk.ID, OK: true}); err != nil {
					t.Fatal(err)
				}
			}
			before, err := st.GetWorker(ctx, wk.ID)
			if err != nil {
				t.Fatal(err)
			}
			if tc.started == "before" && !tc.deleted && before.State == core.WorkerCleanupPending && post("completed", "999") != http.StatusConflict {
				t.Error("a different job's completion was accepted")
			}
			for range 2 {
				if code := post("completed", "12345"); code != http.StatusOK {
					t.Fatalf("completed event status=%d", code)
				}
			}
			got, err := st.GetWorker(ctx, wk.ID)
			if err != nil {
				t.Fatal(err)
			}
			if got.JobResult != "succeeded" || got.JobID != "12345" || got.WorkflowRunID != 4200 || got.FailureReason != tc.reason {
				t.Errorf("result=%q job=%q run=%d reason=%q", got.JobResult, got.JobID, got.WorkflowRunID, got.FailureReason)
			}
			if before.State != core.WorkerFailed && (got.State != before.State || got.CleanupOutcome != before.CleanupOutcome) {
				t.Errorf("completion changed cleanup: %s/%s to %s/%s", before.State, before.CleanupOutcome, got.State, got.CleanupOutcome)
			}
		})
	}
}

// A create that fails after its job already finished must not turn the
// finished job into a failure, with or without a handle left to clean up.
func TestFailedCreateKeepsFinishedJob(t *testing.T) {
	leftover := &provider.WorkerHandle{ProviderID: "leftover", HostID: "host-out-of-order"}
	for _, tc := range []struct {
		before, after core.WorkerState
		handle        *provider.WorkerHandle
	}{
		{core.WorkerCompleted, core.WorkerCompleted, nil},
		{core.WorkerCompleted, core.WorkerCleanupPending, leftover},
		{core.WorkerCleanupPending, core.WorkerCleanupPending, nil},
		{core.WorkerCleanupPending, core.WorkerCleanupPending, leftover},
	} {
		handle := tc.handle
		t.Run(fmt.Sprintf("%s/handle=%t", tc.before, handle != nil), func(t *testing.T) {
			ctx := t.Context()
			st, err := store.OpenSQLite(":memory:")
			if err != nil {
				t.Fatal(err)
			}
			defer st.Close()
			hub, err := agenthub.New(st, "enrollment-secret-long-enough", "agent-secret-long-enough-for-hmac-and-encryption")
			if err != nil {
				t.Fatal(err)
			}
			svc := &Service{Store: st, Hub: hub}
			hub.SetResultHandler(svc.HandleAgentResult)
			wk := registeringScaleWorker()
			if err := st.UpsertHost(ctx, core.Host{ID: wk.HostID, State: core.HostOnline}); err != nil {
				t.Fatal(err)
			}
			wk.State, wk.ProviderHandle = core.WorkerProvisioning, ""
			if err := hub.EnqueueWorkerCreate(ctx, wk, provider.WorkerSpec{WorkerID: wk.ID}); err != nil {
				t.Fatal(err)
			}
			create := hub.Next(wk.HostID)
			wk.State, wk.JobResult = tc.before, "succeeded"
			if err := st.UpsertWorker(ctx, wk); err != nil {
				t.Fatal(err)
			}
			if err := hub.HandleResult(ctx, wk.HostID, agent.CommandResult{CommandID: create[0].ID, WorkerID: wk.ID, SafeError: "create failed", Handle: handle}); err != nil {
				t.Fatal(err)
			}
			got, err := st.GetWorker(ctx, wk.ID)
			if err != nil || got.State != tc.after || got.JobResult != "succeeded" || got.FailureReason != "" || !got.FailedAt.IsZero() {
				t.Errorf("finished job changed: state=%s result=%q reason=%q err=%v", got.State, got.JobResult, got.FailureReason, err)
			}
			if deletes := hub.Next(wk.HostID); (len(deletes) == 1) != (handle != nil) {
				t.Errorf("queued deletes = %+v", deletes)
			}
		})
	}
}
