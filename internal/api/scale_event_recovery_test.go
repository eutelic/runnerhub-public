package api

import (
	"fmt"
	"net/http"
	"reflect"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/agent"
	"github.com/eutelic/runnerhub/internal/agenthub"
	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/provider"
	"github.com/eutelic/runnerhub/internal/reconcile"
	"github.com/eutelic/runnerhub/internal/store"
	"github.com/eutelic/runnerhub/internal/store/storetest"
)

func recoveryService(t *testing.T) (*Service, *store.SQLite) {
	t.Helper()
	st, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	hub, err := agenthub.New(st, "enrollment-secret-long-enough", "agent-secret-long-enough-for-hmac-and-encryption")
	if err != nil {
		t.Fatal(err)
	}
	svc := &Service{Store: st, Hub: hub}
	hub.SetResultHandler(svc.HandleAgentResult)
	return svc, st
}

func postJobEvent(svc *Service, wk core.Worker, state, jobID, result string) int {
	return postScaleEventBody(svc, fmt.Sprintf(`{"poolId":%q,"runnerName":%q,"state":%q,"repository":%q,"workflowRef":%q,"workflowRunId":4200,"jobId":%q,"result":%q}`,
		wk.PoolID, wk.RunnerName, state, "eutelic/runnerhub", "eutelic/runnerhub/.github/workflows/ci.yml@main", jobID, result)).Code
}

// The host can report a failed create, a missing container or nothing at all
// (host lost) before GitHub's started event. That event is not recorded, so
// the completion must still supply the result, without touching the cleanup.
func TestCompletionRecordsJobWhenWorkerEndedBeforeStarted(t *testing.T) {
	const createFailed, gone, hostLost = "create failed", "provider gone", "host lost"
	for _, failure := range []string{createFailed, createFailed + ", container left", gone, hostLost} {
		for _, removal := range []string{"deleted", "host lost"} {
			for _, completed := range []string{"before", "after"} {
				if failure == hostLost && (removal != "host lost" || completed == "before") {
					continue // Losing the host deletes the worker at once.
				}
				t.Run(failure+"/"+removal+"/completed "+completed, func(t *testing.T) {
					ctx := t.Context()
					svc, st := recoveryService(t)
					now := time.Now().UTC()
					wk := registeringScaleWorker()
					// Reserved for the scale set, before GitHub named a job.
					wk.JobID, wk.WorkflowRunID, wk.WorkflowRef = "", 0, ""
					if err := st.UpsertHost(ctx, core.Host{ID: wk.HostID, State: core.HostOnline, LastSeenAt: now}); err != nil {
						t.Fatal(err)
					}
					get := func() core.Worker {
						t.Helper()
						got, err := st.GetWorker(ctx, wk.ID)
						if err != nil {
							t.Fatal(err)
						}
						return got
					}
					reconciler := &reconcile.Reconciler{Store: st, Hub: svc.Hub, Now: func() time.Time { return now }}
					loseHost := func() {
						t.Helper()
						if _, err := st.UpdateHost(ctx, wk.HostID, func(h *core.Host) error {
							h.State, h.LastSeenAt = core.HostOffline, now.Add(-3*time.Hour)
							return nil
						}); err != nil {
							t.Fatal(err)
						}
						storetest.Listened(t, st, now, 4*time.Hour)
						if err := reconciler.Once(ctx); err != nil {
							t.Fatal(err)
						}
					}

					reason := failure
					switch failure {
					case gone, hostLost:
						wk.State = core.WorkerReady
						if err := st.UpsertWorker(ctx, wk); err != nil {
							t.Fatal(err)
						}
						reason = ""
						if failure == hostLost {
							loseHost()
							break
						}
						if err := svc.HandleAgentResult(ctx, wk.HostID, agent.CommandResult{WorkerID: wk.ID, OK: true, State: &provider.WorkerState{State: core.WorkerDeleted}}); err != nil {
							t.Fatal(err)
						}
					default:
						var left *provider.WorkerHandle
						if failure != createFailed {
							left = &provider.WorkerHandle{ProviderID: wk.ProviderHandle, HostID: wk.HostID}
						}
						wk.State, wk.ProviderHandle = core.WorkerProvisioning, ""
						if err := svc.Hub.EnqueueWorkerCreate(ctx, wk, provider.WorkerSpec{WorkerID: wk.ID}); err != nil {
							t.Fatal(err)
						}
						create := svc.Hub.Next(wk.HostID)
						if len(create) != 1 {
							t.Fatalf("commands %+v", create)
						}
						if err := svc.Hub.HandleResult(ctx, wk.HostID, agent.CommandResult{CommandID: create[0].ID, WorkerID: wk.ID, SafeError: failure, Handle: left}); err != nil {
							t.Fatal(err)
						}
					}

					wantStarted := http.StatusOK
					if failure == hostLost {
						wantStarted = http.StatusNotFound // The listener accepts this for a deleted worker.
					}
					if code := postJobEvent(svc, wk, "started", "12345", ""); code != wantStarted {
						t.Fatalf("started event status=%d", code)
					}

					complete := func() {
						t.Helper()
						before := get()
						for range 2 {
							if code := postJobEvent(svc, wk, "completed", "12345", "succeeded"); code != http.StatusOK {
								t.Fatalf("completed event status=%d", code)
							}
						}
						got := get()
						if before.State != core.WorkerFailed && got.State != before.State {
							t.Errorf("state changed from %s to %s", before.State, got.State)
						}
						if got.CleanupOutcome != before.CleanupOutcome || got.CleanupError != before.CleanupError || got.ProviderHandle != before.ProviderHandle ||
							got.ProviderGoneBeforeCleanup != before.ProviderGoneBeforeCleanup || !got.HostLostAt.Equal(before.HostLostAt) || got.UnconfirmedCreate != before.UnconfirmedCreate {
							t.Errorf("completion changed cleanup:\nbefore %+v\nafter  %+v", before, got)
						}
					}
					quarantine := func() []core.LostWorkerCleanup {
						t.Helper()
						h, err := st.GetHost(ctx, wk.HostID)
						if err != nil {
							t.Fatal(err)
						}
						return h.PendingLostCleanup
					}

					if completed == "before" {
						complete()
					}
					switch {
					case failure == hostLost:
					case removal == "host lost":
						loseHost()
					default:
						for range 3 {
							if err := reconciler.Once(ctx); err != nil {
								t.Fatal(err)
							}
							for _, cmd := range svc.Hub.Next(wk.HostID) {
								if cmd.Type != agent.CommandDelete {
									t.Fatalf("unexpected command %+v", cmd)
								}
								if err := svc.Hub.HandleResult(ctx, wk.HostID, agent.CommandResult{CommandID: cmd.ID, WorkerID: wk.ID, OK: true}); err != nil {
									t.Fatal(err)
								}
							}
						}
					}
					if got := get(); got.State != core.WorkerDeleted {
						t.Fatalf("worker was not deleted: %+v", got)
					}
					held := quarantine()
					if failure == hostLost && len(held) != 1 {
						t.Fatalf("quarantine %+v", held)
					}
					if completed == "after" {
						complete()
					}
					want := get()
					if want.JobResult != "succeeded" || want.JobID != "12345" || want.WorkflowRunID != 4200 || want.FailureReason != reason {
						t.Errorf("result=%q job=%q run=%d reason=%q", want.JobResult, want.JobID, want.WorkflowRunID, want.FailureReason)
					}
					// Another job's completion must not replace the recorded one.
					if code := postJobEvent(svc, wk, "completed", "999", "failed"); code != http.StatusOK {
						t.Errorf("other job's completion status=%d", code)
					}
					if got := get(); !reflect.DeepEqual(got, want) {
						t.Errorf("another job changed the worker:\nbefore %+v\nafter  %+v", want, got)
					}
					if got := quarantine(); !reflect.DeepEqual(got, held) {
						t.Errorf("quarantine changed from %+v to %+v", held, got)
					}
				})
			}
		}
	}
}

// A worker that already recorded a job accepts only that job's completion,
// even when its provider resource is gone or its host was lost.
func TestCompletionForAnotherJobIsNotRecordedAfterFailure(t *testing.T) {
	for _, reason := range []string{"create failed", providerDisappearedBeforeCleanup, core.HostLostReason} {
		for _, state := range []core.WorkerState{core.WorkerCleanupPending, core.WorkerDeleted} {
			t.Run(reason+"/"+string(state), func(t *testing.T) {
				svc, st := recoveryService(t)
				wk := registeringScaleWorker()
				wk.State, wk.FailureReason, wk.StartedAt = state, reason, wk.CreatedAt
				wk.ProviderGoneBeforeCleanup = reason == providerDisappearedBeforeCleanup
				assertCompletionNotRecorded(t, svc, st, wk, "999")
			})
		}
	}
}

// These workers never had a job of their own: a completion naming them must
// not be recorded as their result.
func TestCompletionIsNotRecordedForWorkersWithoutAJob(t *testing.T) {
	for _, state := range []core.WorkerState{core.WorkerFailed, core.WorkerCleanupPending, core.WorkerDeleting, core.WorkerDeleted} {
		for _, tc := range []struct {
			name, reason, result string
		}{
			{"allowlist quarantine", quarantinedScaleEvent(scaleEventRequest{}).Detail, "failed"},
			{"idle removal", "", "idle-removed"},
			{"admission abandoned", admissionAbandonedReason, ""},
			{"create never delivered", store.UndeliveredCreateReason, ""},
		} {
			t.Run(tc.name+"/"+string(state), func(t *testing.T) {
				svc, st := recoveryService(t)
				wk := registeringScaleWorker()
				wk.JobID, wk.WorkflowRunID, wk.WorkflowRef = "", 0, ""
				wk.State, wk.FailureReason, wk.JobResult = state, tc.reason, tc.result
				assertCompletionNotRecorded(t, svc, st, wk, "12345")
			})
		}
	}
}

func assertCompletionNotRecorded(t *testing.T, svc *Service, st *store.SQLite, wk core.Worker, jobID string) {
	t.Helper()
	if err := st.UpsertWorker(t.Context(), wk); err != nil {
		t.Fatal(err)
	}
	before, err := st.GetWorker(t.Context(), wk.ID)
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		postJobEvent(svc, wk, "completed", jobID, "succeeded")
	}
	got, err := st.GetWorker(t.Context(), wk.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, before) {
		t.Errorf("completion was recorded:\nbefore %+v\nafter  %+v", before, got)
	}
}

// The real expiry must leave the reason that excludes the worker.
func TestCompletionIsNotRecordedForExpiredCreate(t *testing.T) {
	ctx := t.Context()
	svc, st := recoveryService(t)
	wk := registeringScaleWorker()
	wk.JobID, wk.WorkflowRunID, wk.WorkflowRef = "", 0, ""
	wk.State, wk.ProviderHandle = core.WorkerProvisioning, ""
	if err := st.UpsertHost(ctx, core.Host{ID: wk.HostID, State: core.HostOnline}); err != nil {
		t.Fatal(err)
	}
	if err := svc.Hub.EnqueueWorkerCreate(ctx, wk, provider.WorkerSpec{WorkerID: wk.ID}); err != nil {
		t.Fatal(err)
	}
	if err := st.ExpireUndeliveredCreates(ctx, time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	expired, err := st.GetWorker(ctx, wk.ID)
	if err != nil || expired.State != core.WorkerFailed {
		t.Fatalf("create did not expire: %+v err=%v", expired, err)
	}
	expired.State = core.WorkerCleanupPending
	assertCompletionNotRecorded(t, svc, st, expired, "12345")
}

// An organization worker failed for running a disallowed repository's job must
// not record that job, nor one from an allowed repository, before or after
// its deletion.
func TestCompletionIsNotRecordedAfterAllowlistViolation(t *testing.T) {
	ctx := t.Context()
	p := sharedPool()
	svc, st := setupScaleJITTestService(t, p)
	wk := core.Worker{ID: "worker", PoolID: p.ID, Scope: p.Scope, RunnerName: "runner", State: core.WorkerReady}
	if err := st.UpsertWorker(ctx, wk); err != nil {
		t.Fatal(err)
	}
	const event = `{"poolId":"pool-org","runnerName":"runner","state":%q,"repository":%q,"workflowRef":"w.yml","jobId":"1","workflowRunId":9,"result":%q}`
	orgRequest(t, svc, "/api/v1/scale-events", fmt.Sprintf(event, "started", "acme/unlisted", ""), http.StatusOK)
	for _, state := range []core.WorkerState{core.WorkerCleanupPending, core.WorkerDeleted} {
		current, err := st.GetWorker(ctx, wk.ID)
		if err != nil || current.JobResult != "failed" {
			t.Fatalf("worker %+v err=%v", current, err)
		}
		current.State = state
		if err := st.UpsertWorker(ctx, current); err != nil {
			t.Fatal(err)
		}
		for _, repository := range []string{"acme/unlisted", "acme/app"} {
			orgRequest(t, svc, "/api/v1/scale-events", fmt.Sprintf(event, "completed", repository, "succeeded"), http.StatusOK)
			if got, _ := st.GetWorker(ctx, wk.ID); got.JobResult != "failed" || got.JobID != "" || got.Repository != "" {
				t.Fatalf("%s: %s completion was recorded: %+v", state, repository, got)
			}
		}
	}
}
