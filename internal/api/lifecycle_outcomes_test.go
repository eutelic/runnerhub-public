//go:build !localtest

package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/agent"
	"github.com/eutelic/runnerhub/internal/agenthub"
	"github.com/eutelic/runnerhub/internal/auth"
	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/provider"
	"github.com/eutelic/runnerhub/internal/store"
)

// Issue #198: the timeline must tell idempotent late/duplicate listener
// callbacks apart from missing correlations and real provider cleanup
// failures, and keep job outcome separate from provider cleanup outcome.

func postScaleEvent(t *testing.T, svc *Service, body string) {
	t.Helper()
	rec := httptest.NewRecorder()
	svc.scaleEvent(rec, httptest.NewRequest(http.MethodPost, "/api/v1/scale-events", strings.NewReader(body)))
	if rec.Code != http.StatusOK {
		t.Fatalf("scale event status=%d body=%s", rec.Code, rec.Body.String())
	}
}

func workerTimeline(t *testing.T, st *store.SQLite, workerID string) jobTimeline {
	t.Helper()
	wk, err := st.GetWorker(context.Background(), workerID)
	if err != nil {
		t.Fatal(err)
	}
	records, err := st.ReadWorkerTimelineRecords(context.Background(), wk.ID, wk.HostID)
	if err != nil {
		t.Fatal(err)
	}
	return buildJobTimeline(wk, records)
}

func eventsByClass(tl jobTimeline) map[string][]jobTimelineEvent {
	out := map[string][]jobTimelineEvent{}
	for _, e := range tl.Events {
		out[e.Classification] = append(out[e.Classification], e)
	}
	return out
}

func openOutcomeStore(t *testing.T) *store.SQLite {
	t.Helper()
	st, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err := st.UpsertHost(context.Background(), core.Host{ID: "host-1"}); err != nil {
		t.Fatal(err)
	}
	return st
}

const outcomeCompletedEvent = `{"poolId":"pool-o","runnerName":"runner-o","state":"completed","repository":"eutelic/runnerhub",` +
	`"workflowRef":"eutelic/runnerhub/.github/workflows/ci.yml@refs/heads/main","workflowRunId":42,` +
	`"jobId":"c6cb873c-34d0-55ee-8796-1744e1500958","result":"succeeded","runnerRequestId":777}`

func outcomeWorker(state core.WorkerState) core.Worker {
	now := time.Now().UTC()
	return core.Worker{
		ID: "worker-o", HostID: "host-1", PoolID: "pool-o", RunnerName: "runner-o", ProviderID: "docker",
		ProviderHandle: "container-o", Scope: core.GitHubScope{Kind: core.ScopeRepository, Owner: "eutelic", Repository: "runnerhub"},
		Repository: "eutelic/runnerhub", WorkflowRef: "eutelic/runnerhub/.github/workflows/ci.yml@refs/heads/main",
		WorkflowRunID: 42, JobID: "c6cb873c-34d0-55ee-8796-1744e1500958", State: state,
		CreatedAt: now.Add(-time.Minute), RegisteredAt: now.Add(-50 * time.Second), StartedAt: now.Add(-40 * time.Second), UpdatedAt: now,
	}
}

func TestDuplicateTerminalReplayIsClassifiedAsLateDuplicateWithIdentifiers(t *testing.T) {
	st := openOutcomeStore(t)
	wk := outcomeWorker(core.WorkerCleanupPending)
	wk.JobResult, wk.CompletedAt = "succeeded", time.Now().UTC()
	if err := st.UpsertWorker(context.Background(), wk); err != nil {
		t.Fatal(err)
	}
	postScaleEvent(t, &Service{Store: st}, outcomeCompletedEvent)

	tl := workerTimeline(t, st, wk.ID)
	dups := eventsByClass(tl)["late-duplicate"]
	if len(dups) != 1 || !strings.Contains(dups[0].Summary, "duplicate completed") {
		t.Fatalf("duplicate replay must be a late-duplicate event: %+v", tl.Events)
	}
	ids := dups[0].Identifiers
	if ids == nil || ids.JobID != wk.JobID || ids.WorkflowRunID != 42 || ids.RunnerRequestID != 777 || ids.RunnerName != "runner-o" {
		t.Fatalf("source identifiers missing: %+v", ids)
	}
	if tl.JobOutcome != "succeeded" {
		t.Fatalf("replay changed job outcome: %s", tl.JobOutcome)
	}
}

func TestLateCompletedAfterCleanupSeparatesDuplicateFromMissingCorrelation(t *testing.T) {
	for _, tc := range []struct {
		name, body, want string
	}{
		{"matching job is an idempotent duplicate", outcomeCompletedEvent, "late-duplicate"},
		{"different job is a missing correlation", strings.Replace(outcomeCompletedEvent, `"jobId":"c6cb873c-34d0-55ee-8796-1744e1500958"`, `"jobId":"other-job"`, 1), "missing-correlation"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := openOutcomeStore(t)
			wk := outcomeWorker(core.WorkerDeleted)
			wk.JobResult, wk.CompletedAt, wk.CleanupOutcome = "succeeded", time.Now().UTC(), core.CleanupOutcomeRemoved
			if err := st.UpsertWorker(context.Background(), wk); err != nil {
				t.Fatal(err)
			}
			postScaleEvent(t, &Service{Store: st}, tc.body)
			tl := workerTimeline(t, st, wk.ID)
			got := eventsByClass(tl)[tc.want]
			if len(got) != 1 || len(tl.Events) != 1 {
				t.Fatalf("want one %s event, got %+v", tc.want, tl.Events)
			}
			if tl.JobOutcome != "succeeded" || tl.CleanupOutcome != core.CleanupOutcomeRemoved || tl.CleanupOutcomeSource != "worker-record" {
				t.Fatalf("late callback changed outcomes: job=%s cleanup=%s/%s", tl.JobOutcome, tl.CleanupOutcome, tl.CleanupOutcomeSource)
			}
		})
	}
}

func TestUnknownWorkerCallbackIsMissingCorrelationOnJobTimeline(t *testing.T) {
	st := openOutcomeStore(t)
	svc := &Service{Store: st, Auth: auth.New(auth.Config{APIKeys: map[string]auth.Principal{"viewer": {Role: auth.RoleViewer}}})}
	postScaleEvent(t, svc, strings.Replace(outcomeCompletedEvent, "runner-o", "runner-unknown", 1))
	// The same job ID with a LIKE wildcard must not match unrelated rows.
	postScaleEvent(t, svc, strings.Replace(outcomeCompletedEvent, `"jobId":"c6cb873c-34d0-55ee-8796-1744e1500958"`, `"jobId":"c6cb873c_34d0"`, 1))

	var out jobTimelineResponse
	timelineGet(t, svc.Handler(), "/api/v1/jobs/c6cb873c-34d0-55ee-8796-1744e1500958/timeline", http.StatusOK, &out)
	if len(out.Attempts) != 0 || len(out.UncorrelatedEvents) != 1 {
		t.Fatalf("unknown-worker callback must be listed as uncorrelated: %+v", out)
	}
	e := out.UncorrelatedEvents[0]
	if e.Classification != "missing-correlation" || e.Identifiers == nil || e.Identifiers.RunnerName != "runner-unknown" ||
		e.Identifiers.RunnerRequestID != 777 || e.Identifiers.JobID != "c6cb873c-34d0-55ee-8796-1744e1500958" {
		t.Fatalf("uncorrelated event %+v identifiers %+v", e, e.Identifiers)
	}
}

func TestProviderDisappearedBeforeCleanupKeepsSuccessfulJobOutcome(t *testing.T) {
	ctx := context.Background()
	st := openOutcomeStore(t)
	hub, err := agenthub.New(st, "enrollment-secret", "agent-secret-that-is-at-least-thirty-two-bytes")
	if err != nil {
		t.Fatal(err)
	}
	svc := &Service{Store: st, Hub: hub}
	wk := outcomeWorker(core.WorkerBusy)
	if err := st.UpsertWorker(ctx, wk); err != nil {
		t.Fatal(err)
	}
	// The ephemeral runner exits and its container is gone before the listener
	// delivers JobCompleted.
	if err := svc.HandleAgentResult(ctx, "host-1", agent.CommandResult{WorkerID: wk.ID, OK: true,
		State: &provider.WorkerState{State: core.WorkerDeleted}}); err != nil {
		t.Fatal(err)
	}
	got, _ := st.GetWorker(ctx, wk.ID)
	if got.State != core.WorkerCleanupPending || got.CleanupOutcome != core.CleanupOutcomeAlreadyGone {
		t.Fatalf("disappearance must queue cleanup with outcome already-gone: %+v", got)
	}
	if tl := workerTimeline(t, st, wk.ID); tl.JobOutcome != "unknown" {
		t.Fatalf("a vanished provider worker alone must not decide the job outcome: %s", tl.JobOutcome)
	}
	cmds := hub.Next("host-1")
	if len(cmds) != 1 || cmds[0].Type != agent.CommandDelete {
		t.Fatalf("expected delete command, got %+v", cmds)
	}
	// The idempotent delete succeeds; the resource was already gone.
	if err := svc.HandleAgentResult(ctx, "host-1", agent.CommandResult{CommandID: cmds[0].ID, WorkerID: wk.ID, OK: true}); err != nil {
		t.Fatal(err)
	}
	postScaleEvent(t, svc, outcomeCompletedEvent)

	got, _ = st.GetWorker(ctx, wk.ID)
	if got.State != core.WorkerDeleted || got.JobResult != "succeeded" || got.FailureReason != "" || !got.FailedAt.IsZero() {
		t.Fatalf("late matching completion must record the job outcome: %+v", got)
	}
	tl := workerTimeline(t, st, wk.ID)
	if tl.JobOutcome != "succeeded" || tl.CleanupOutcome != core.CleanupOutcomeAlreadyGone || tl.CleanupOutcomeSource != "worker-record" {
		t.Fatalf("outcomes job=%s cleanup=%s/%s", tl.JobOutcome, tl.CleanupOutcome, tl.CleanupOutcomeSource)
	}
	classes := eventsByClass(tl)
	if len(classes["provider-already-gone"]) != 1 || len(classes["outcome-recovered"]) != 1 ||
		len(classes["cleanup-failure"]) != 0 || len(classes["cleanup-report"]) != 1 {
		t.Fatalf("classifications %+v", tl.Events)
	}
	if ids := classes["cleanup-report"][0].Identifiers; ids == nil || ids.CommandID != cmds[0].ID {
		t.Fatalf("cleanup report must carry its command ID: %+v", ids)
	}
	for _, stage := range tl.Stages {
		if stage.Stage == "failed" {
			t.Fatalf("recovered successful job must not show a worker failure stage: %+v", tl.Stages)
		}
	}
}

func TestProviderDeleteResultSetsDurableCleanupOutcome(t *testing.T) {
	for _, tc := range []struct {
		ok   bool
		want string
	}{{true, core.CleanupOutcomeRemoved}, {false, core.CleanupOutcomeFailed}} {
		ctx := context.Background()
		st := openOutcomeStore(t)
		hub, err := agenthub.New(st, "enrollment-secret", "agent-secret-that-is-at-least-thirty-two-bytes")
		if err != nil {
			t.Fatal(err)
		}
		svc := &Service{Store: st, Hub: hub}
		wk := outcomeWorker(core.WorkerCompleted)
		wk.JobResult = "succeeded"
		if err := st.UpsertWorker(ctx, wk); err != nil {
			t.Fatal(err)
		}
		if err := svc.enqueueTerminalCleanup(ctx, &wk); err != nil {
			t.Fatal(err)
		}
		if got, _ := st.GetWorker(ctx, wk.ID); got.CleanupOutcome != core.CleanupOutcomePending {
			t.Fatalf("queued cleanup outcome=%q", got.CleanupOutcome)
		}
		cmds := hub.Next("host-1")
		if err := svc.HandleAgentResult(ctx, "host-1", agent.CommandResult{CommandID: cmds[0].ID, WorkerID: wk.ID, OK: tc.ok, SafeError: "remove failed"}); err != nil {
			t.Fatal(err)
		}
		got, _ := st.GetWorker(ctx, wk.ID)
		if got.CleanupOutcome != tc.want || got.JobResult != "succeeded" {
			t.Fatalf("ok=%v cleanup=%q job=%q", tc.ok, got.CleanupOutcome, got.JobResult)
		}
		if tl := workerTimeline(t, st, wk.ID); tl.JobOutcome != "succeeded" || tl.CleanupOutcome != tc.want {
			t.Fatalf("timeline job=%s cleanup=%s", tl.JobOutcome, tl.CleanupOutcome)
		}
	}
}

func TestLegacyScaleEventDetailsStillClassify(t *testing.T) {
	for detail, want := range map[string]string{
		"late completed after cleanup":                    "late-duplicate",
		"late completed for unknown scale-set worker":     "missing-correlation",
		"late started event after idle scale-down":        "late-duplicate",
		"late completed after cleanup; class=bogus":       "late-duplicate",
		"duplicate canceled replay; class=late-duplicate": "late-duplicate",
	} {
		if got, _ := classifyScaleEvent(core.AuditEvent{Action: "scale_event", Result: "ignored", SafeDetail: detail}); got != want {
			t.Errorf("%q classified %s, want %s", detail, got, want)
		}
	}
	if ids := auditIdentifiers(map[string]string{"job_id": "bad id", "run_id": "-3", "command_id": "x;y"}); ids != nil {
		t.Fatalf("invalid identifiers must be dropped: %+v", ids)
	}
}

func postScaleEventStatus(svc *Service, body string) int {
	rec := httptest.NewRecorder()
	svc.scaleEvent(rec, httptest.NewRequest(http.MethodPost, "/api/v1/scale-events", strings.NewReader(body)))
	return rec.Code
}

func TestLateStartAfterIdleRemovalNamingAJobIsMissingCorrelation(t *testing.T) {
	for _, tc := range []struct{ name, body, want string }{
		{"names a job", `{"poolId":"pool-o","runnerName":"runner-o","state":"busy","workflowRunId":99,"jobId":"late-job"}`, "missing-correlation"},
		{"no job identity", `{"poolId":"pool-o","runnerName":"runner-o","state":"busy"}`, "late-duplicate"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := openOutcomeStore(t)
			now := time.Now().UTC()
			wk := core.Worker{ID: "worker-idle", HostID: "host-1", PoolID: "pool-o", RunnerName: "runner-o",
				State: core.WorkerCleanupPending, JobResult: "idle-removed", CompletedAt: now, UpdatedAt: now}
			if err := st.UpsertWorker(context.Background(), wk); err != nil {
				t.Fatal(err)
			}
			postScaleEvent(t, &Service{Store: st}, tc.body)
			tl := workerTimeline(t, st, wk.ID)
			if len(tl.Events) != 1 || tl.Events[0].Classification != tc.want {
				t.Fatalf("want %s, got %+v", tc.want, tl.Events)
			}
		})
	}
}

func TestUncorrelatedJobEventsAreNotHiddenByAttemptReplays(t *testing.T) {
	st := openOutcomeStore(t)
	svc := &Service{Store: st, Auth: auth.New(auth.Config{APIKeys: map[string]auth.Principal{"viewer": {Role: auth.RoleViewer}}})}
	wk := outcomeWorker(core.WorkerDeleted)
	wk.JobResult, wk.CompletedAt = "succeeded", time.Now().UTC()
	if err := st.UpsertWorker(context.Background(), wk); err != nil {
		t.Fatal(err)
	}
	// The oldest row is the real missing correlation; many newer replays of the
	// job's own (cleaned-up) worker must not push it past the limit.
	postScaleEvent(t, svc, strings.Replace(outcomeCompletedEvent, "runner-o", "runner-unknown", 1))
	for i := 0; i < maxUncorrelatedJobEvents+5; i++ {
		postScaleEvent(t, svc, outcomeCompletedEvent)
	}
	var out jobTimelineResponse
	timelineGet(t, svc.Handler(), "/api/v1/jobs/"+wk.JobID+"/timeline", http.StatusOK, &out)
	if len(out.Attempts) != 1 || len(out.UncorrelatedEvents) != 1 ||
		out.UncorrelatedEvents[0].Identifiers == nil || out.UncorrelatedEvents[0].Identifiers.RunnerName != "runner-unknown" {
		t.Fatalf("uncorrelated events %+v", out.UncorrelatedEvents)
	}
}

// disappearWorker records a provider inspection that finds the busy worker's
// container gone before the listener reports the job.
func disappearWorker(t *testing.T, svc *Service, st *store.SQLite) core.Worker {
	t.Helper()
	ctx := context.Background()
	if err := st.UpsertWorker(ctx, outcomeWorker(core.WorkerBusy)); err != nil {
		t.Fatal(err)
	}
	if err := svc.HandleAgentResult(ctx, "host-1", agent.CommandResult{WorkerID: "worker-o", OK: true,
		State: &provider.WorkerState{State: core.WorkerDeleted}}); err != nil {
		t.Fatal(err)
	}
	got, err := st.GetWorker(ctx, "worker-o")
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func TestProviderVanishedThenMismatchedCompletionDoesNotRecoverOutcome(t *testing.T) {
	mismatches := map[string]string{
		"job ID": strings.Replace(outcomeCompletedEvent, `"jobId":"c6cb873c-34d0-55ee-8796-1744e1500958"`, `"jobId":"other-job"`, 1),
		"run ID": strings.Replace(outcomeCompletedEvent, `"workflowRunId":42`, `"workflowRunId":43`, 1),
	}
	for name, body := range mismatches {
		t.Run(name+"/cleanup pending", func(t *testing.T) {
			st := openOutcomeStore(t)
			hub, err := agenthub.New(st, "enrollment-secret", "agent-secret-that-is-at-least-thirty-two-bytes")
			if err != nil {
				t.Fatal(err)
			}
			svc := &Service{Store: st, Hub: hub}
			if wk := disappearWorker(t, svc, st); wk.State != core.WorkerCleanupPending {
				t.Fatalf("setup state %s", wk.State)
			}
			if code := postScaleEventStatus(svc, body); code != http.StatusConflict {
				t.Fatalf("mismatched completion status=%d, want 409", code)
			}
			got, _ := st.GetWorker(context.Background(), "worker-o")
			if got.JobResult != "" || got.FailureReason != providerDisappearedBeforeCleanup {
				t.Fatalf("mismatched completion recovered an outcome: %+v", got)
			}
		})
		t.Run(name+"/deleted", func(t *testing.T) {
			st := openOutcomeStore(t)
			wk := disappearWorker(t, &Service{Store: st}, st)
			wk.State, wk.ProviderHandle = core.WorkerDeleted, ""
			if err := st.UpsertWorker(context.Background(), wk); err != nil {
				t.Fatal(err)
			}
			postScaleEvent(t, &Service{Store: st}, body)
			tl := workerTimeline(t, st, wk.ID)
			if tl.JobOutcome != "unknown" || tl.CleanupOutcome != core.CleanupOutcomeAlreadyGone ||
				len(eventsByClass(tl)["missing-correlation"]) != 1 || len(eventsByClass(tl)["outcome-recovered"]) != 0 {
				t.Fatalf("job=%s cleanup=%s events=%+v", tl.JobOutcome, tl.CleanupOutcome, tl.Events)
			}
		})
	}
}

func TestRecoveredOutcomeQueuesAtMostOneDelete(t *testing.T) {
	ctx := context.Background()
	t.Run("failed worker becomes completed", func(t *testing.T) {
		st := openOutcomeStore(t)
		// No hub when the disappearance is observed, so the worker stays failed.
		if wk := disappearWorker(t, &Service{Store: st}, st); wk.State != core.WorkerFailed || wk.CleanupOutcome != core.CleanupOutcomeAlreadyGone {
			t.Fatalf("setup %+v", wk)
		}
		hub, err := agenthub.New(st, "enrollment-secret", "agent-secret-that-is-at-least-thirty-two-bytes")
		if err != nil {
			t.Fatal(err)
		}
		svc := &Service{Store: st, Hub: hub}
		postScaleEvent(t, svc, outcomeCompletedEvent)
		got, _ := st.GetWorker(ctx, "worker-o")
		if got.State != core.WorkerCleanupPending || got.JobResult != "succeeded" || got.CleanupOutcome != core.CleanupOutcomeAlreadyGone {
			t.Fatalf("recovered worker %+v", got)
		}
		if cmds := hub.Next("host-1"); len(cmds) != 1 || cmds[0].Type != agent.CommandDelete {
			t.Fatalf("want exactly one idempotent delete, got %+v", cmds)
		}
		postScaleEvent(t, svc, outcomeCompletedEvent)
		if cmds := hub.Next("host-1"); len(cmds) != 0 {
			t.Fatalf("replay queued a second delete: %+v", cmds)
		}
	})
	t.Run("cleanup already queued", func(t *testing.T) {
		st := openOutcomeStore(t)
		hub, err := agenthub.New(st, "enrollment-secret", "agent-secret-that-is-at-least-thirty-two-bytes")
		if err != nil {
			t.Fatal(err)
		}
		svc := &Service{Store: st, Hub: hub}
		disappearWorker(t, svc, st)
		if cmds := hub.Next("host-1"); len(cmds) != 1 {
			t.Fatalf("disappearance should queue one delete, got %+v", cmds)
		}
		postScaleEvent(t, svc, outcomeCompletedEvent)
		if cmds := hub.Next("host-1"); len(cmds) != 0 {
			t.Fatalf("outcome recovery queued a second delete: %+v", cmds)
		}
		if got, _ := st.GetWorker(ctx, "worker-o"); got.JobResult != "succeeded" || got.State != core.WorkerCleanupPending {
			t.Fatalf("recovered worker %+v", got)
		}
	})
}

func TestInspectionDuringCleanupRecordsAlreadyGone(t *testing.T) {
	ctx := context.Background()
	st := openOutcomeStore(t)
	wk := outcomeWorker(core.WorkerCleanupPending)
	wk.JobResult, wk.CleanupOutcome = "succeeded", core.CleanupOutcomePending
	if err := st.UpsertWorker(ctx, wk); err != nil {
		t.Fatal(err)
	}
	if err := (&Service{Store: st}).HandleAgentResult(ctx, "host-1", agent.CommandResult{WorkerID: wk.ID, OK: true,
		State: &provider.WorkerState{State: core.WorkerDeleted}}); err != nil {
		t.Fatal(err)
	}
	got, _ := st.GetWorker(ctx, wk.ID)
	if got.State != core.WorkerDeleted || got.CleanupOutcome != core.CleanupOutcomeAlreadyGone {
		t.Fatalf("stored pending must not outlive deletion: %+v", got)
	}
}

func TestProviderVanishedBeforeJobStartedIsWorded(t *testing.T) {
	ctx := context.Background()
	st := openOutcomeStore(t)
	wk := outcomeWorker(core.WorkerRegistering)
	wk.StartedAt, wk.JobID, wk.WorkflowRunID = time.Time{}, "", 0
	if err := st.UpsertWorker(ctx, wk); err != nil {
		t.Fatal(err)
	}
	if err := (&Service{Store: st}).HandleAgentResult(ctx, "host-1", agent.CommandResult{WorkerID: wk.ID, OK: true,
		State: &provider.WorkerState{State: core.WorkerDeleted}}); err != nil {
		t.Fatal(err)
	}
	tl := workerTimeline(t, st, wk.ID)
	gone := eventsByClass(tl)["provider-already-gone"]
	if tl.JobOutcome != "worker-failed" || len(gone) != 1 || !strings.Contains(gone[0].Summary, "before any job started") {
		t.Fatalf("job=%s events=%+v", tl.JobOutcome, tl.Events)
	}
}

// The infrastructure-retry watchdog uses these times as proof that a worker was
// gone before its host came back.
func TestInspectionsRecordWhenTheWorkerWasSeen(t *testing.T) {
	inspect := func(t *testing.T, wk core.Worker, state core.WorkerState) core.Worker {
		t.Helper()
		st := openOutcomeStore(t)
		if err := st.UpsertWorker(t.Context(), wk); err != nil {
			t.Fatal(err)
		}
		if err := (&Service{Store: st}).HandleAgentResult(t.Context(), "host-1", agent.CommandResult{WorkerID: wk.ID, OK: true,
			State: &provider.WorkerState{State: state}}); err != nil {
			t.Fatal(err)
		}
		got, err := st.GetWorker(t.Context(), wk.ID)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	for _, state := range []core.WorkerState{core.WorkerReady, core.WorkerCompleted, core.WorkerFailed} {
		if got := inspect(t, outcomeWorker(core.WorkerBusy), state); got.ProviderSeenAt.IsZero() || !got.ProviderGoneAt.IsZero() {
			t.Errorf("%s: seen %v, gone %v", state, got.ProviderSeenAt, got.ProviderGoneAt)
		}
	}
	if got := inspect(t, outcomeWorker(core.WorkerBusy), core.WorkerDeleted); !got.ProviderSeenAt.IsZero() || got.ProviderGoneAt.IsZero() || !got.ProviderGoneBeforeCleanup {
		t.Errorf("absent: %+v", got)
	}
	reported := outcomeWorker(core.WorkerCompleted)
	reported.JobResult = "failed"
	if got := inspect(t, reported, core.WorkerDeleted); !got.ProviderGoneAt.IsZero() || !got.ProviderGoneBeforeCleanup {
		t.Errorf("absent after the job's result: %+v", got)
	}
}

func TestVanishedWorkerWithFailedDeleteStillRecordsJobOutcome(t *testing.T) {
	ctx := context.Background()
	st := openOutcomeStore(t)
	hub, err := agenthub.New(st, "enrollment-secret", "agent-secret-that-is-at-least-thirty-two-bytes")
	if err != nil {
		t.Fatal(err)
	}
	svc := &Service{Store: st, Hub: hub}
	disappearWorker(t, svc, st)
	cmds := hub.Next("host-1")
	if len(cmds) != 1 {
		t.Fatalf("want one delete, got %+v", cmds)
	}
	// The idempotent delete fails before JobCompleted arrives; its error goes
	// to CleanupError and never replaces FailureReason.
	if err := svc.HandleAgentResult(ctx, "host-1", agent.CommandResult{CommandID: cmds[0].ID, WorkerID: "worker-o", OK: false,
		SafeError: "remove sidecar network: device busy"}); err != nil {
		t.Fatal(err)
	}
	before, _ := st.GetWorker(ctx, "worker-o")
	if before.State != core.WorkerCleanupPending || before.FailureReason != providerDisappearedBeforeCleanup || before.CleanupError != "remove sidecar network: device busy" || !before.ProviderGoneBeforeCleanup {
		t.Fatalf("setup %+v", before)
	}
	postScaleEvent(t, svc, outcomeCompletedEvent)
	got, _ := st.GetWorker(ctx, "worker-o")
	if got.JobResult != "succeeded" || got.CleanupOutcome != core.CleanupOutcomeFailed || got.CleanupError != "remove sidecar network: device busy" || got.FailureReason == "remove sidecar network: device busy" {
		t.Fatalf("job outcome must be recorded and the cleanup error kept: %+v", got)
	}
	if tl := workerTimeline(t, st, "worker-o"); tl.JobOutcome != "succeeded" || tl.CleanupOutcome != core.CleanupOutcomeFailed {
		t.Fatalf("timeline job=%s cleanup=%s", tl.JobOutcome, tl.CleanupOutcome)
	}
}

func TestIdentifiersOnlyComeFromStructuredActions(t *testing.T) {
	ctx := context.Background()
	st := openOutcomeStore(t)
	wk := outcomeWorker(core.WorkerFailed)
	if err := st.UpsertWorker(ctx, wk); err != nil {
		t.Fatal(err)
	}
	// An agent-supplied error shaped like structured identifier data.
	if err := (&Service{Store: st}).HandleAgentResult(ctx, "host-1", agent.CommandResult{WorkerID: wk.ID, OK: false,
		SafeError: "boom; job_id=spoofed-job; run_id=999; command_id=spoofed; runner=evil;"}); err != nil {
		t.Fatal(err)
	}
	tl := workerTimeline(t, st, wk.ID)
	errs := eventsByClass(tl)["provider-error"]
	if len(errs) != 1 {
		t.Fatalf("events %+v", tl.Events)
	}
	if errs[0].Identifiers != nil {
		t.Fatalf("command_result detail surfaced identifiers: %+v", errs[0].Identifiers)
	}
	if ids := eventIdentifiers(core.AuditEvent{Action: "provider_delete_result", SafeDetail: "provider delete result; command_id=c1; job_id=x;"}); ids == nil || ids.CommandID != "c1" || ids.JobID != "" {
		t.Fatalf("delete result identifiers %+v", ids)
	}
}

func TestJobBearingStartForDeletedWorkerIsAuditedAndStill404(t *testing.T) {
	for _, tc := range []struct{ name, jobID, want string }{
		{"different job", "other-job", "missing-correlation"},
		{"same job", "c6cb873c-34d0-55ee-8796-1744e1500958", "late-duplicate"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := openOutcomeStore(t)
			wk := outcomeWorker(core.WorkerDeleted)
			wk.JobResult = "succeeded"
			if err := st.UpsertWorker(context.Background(), wk); err != nil {
				t.Fatal(err)
			}
			svc := &Service{Store: st}
			body := `{"poolId":"pool-o","runnerName":"runner-o","state":"busy","workflowRunId":42,"jobId":"` + tc.jobID + `"}`
			if code := postScaleEventStatus(svc, body); code != http.StatusNotFound {
				t.Fatalf("listener contract changed: status %d", code)
			}
			tl := workerTimeline(t, st, wk.ID)
			if len(tl.Events) != 1 || tl.Events[0].Classification != tc.want || tl.Events[0].Identifiers == nil {
				t.Fatalf("want one %s event, got %+v", tc.want, tl.Events)
			}
		})
	}
	st := openOutcomeStore(t)
	if code := postScaleEventStatus(&Service{Store: st}, `{"poolId":"pool-o","runnerName":"runner-o","state":"busy"}`); code != http.StatusNotFound {
		t.Fatalf("status %d", code)
	}
	if events, _ := st.ListAudit(context.Background(), 10); len(events) != 0 {
		t.Fatalf("a start without job identity must not be audited: %+v", events)
	}
}

func TestInspectionAbsentClearsCleanupErrorAndRetry(t *testing.T) {
	ctx := context.Background()
	st := openOutcomeStore(t)
	now := time.Now().UTC()
	wk := outcomeWorker(core.WorkerCleanupPending)
	wk.JobResult = "succeeded"
	wk.CleanupOutcome = core.CleanupOutcomeFailed
	wk.CleanupError = "device or resource busy"
	wk.CleanupRetry = &core.ProviderCleanupRetry{Attempts: 2, NextAttemptAt: now.Add(time.Minute)}
	if err := st.UpsertWorker(ctx, wk); err != nil {
		t.Fatal(err)
	}
	if err := (&Service{Store: st}).HandleAgentResult(ctx, "host-1", agent.CommandResult{
		WorkerID: wk.ID, OK: true, State: &provider.WorkerState{State: core.WorkerDeleted},
	}); err != nil {
		t.Fatal(err)
	}
	got, _ := st.GetWorker(ctx, wk.ID)
	if got.State != core.WorkerDeleted || got.CleanupOutcome != core.CleanupOutcomeAlreadyGone ||
		got.CleanupError != "" || got.CleanupRetry != nil {
		t.Fatalf("provider absence must clear cleanup error and retry: %+v", got)
	}
}

func TestHostLostWorkerRecoversLateScaleCompletion(t *testing.T) {
	ctx := context.Background()
	t.Run("matching started job", func(t *testing.T) {
		st := openOutcomeStore(t)
		now := time.Now().UTC()
		wk := outcomeWorker(core.WorkerBusy)
		wk.MarkHostLost(now)
		if wk.FailureReason != core.HostLostReason || wk.CleanupOutcome != core.CleanupOutcomeUnverified {
			t.Fatalf("setup %+v", wk)
		}
		if err := st.UpsertWorker(ctx, wk); err != nil {
			t.Fatal(err)
		}
		svc := &Service{Store: st}
		postScaleEvent(t, svc, outcomeCompletedEvent)
		got, _ := st.GetWorker(ctx, wk.ID)
		if got.State != core.WorkerDeleted || got.JobResult != "succeeded" ||
			got.FailureReason != "" || !got.FailedAt.IsZero() ||
			got.CleanupOutcome != core.CleanupOutcomeUnverified {
			t.Fatalf("host-lost worker did not recover job outcome cleanly: %+v", got)
		}
		tl := workerTimeline(t, st, wk.ID)
		if tl.JobOutcome != "succeeded" || tl.CleanupOutcome != core.CleanupOutcomeUnverified || len(eventsByClass(tl)["outcome-recovered"]) != 1 {
			t.Fatalf("timeline job=%s cleanup=%s events=%+v", tl.JobOutcome, tl.CleanupOutcome, tl.Events)
		}
	})
	t.Run("mismatched job does not recover", func(t *testing.T) {
		st := openOutcomeStore(t)
		wk := outcomeWorker(core.WorkerBusy)
		wk.MarkHostLost(time.Now().UTC())
		if err := st.UpsertWorker(ctx, wk); err != nil {
			t.Fatal(err)
		}
		body := strings.Replace(outcomeCompletedEvent, `"jobId":"c6cb873c-34d0-55ee-8796-1744e1500958"`, `"jobId":"other-job"`, 1)
		postScaleEvent(t, &Service{Store: st}, body)
		got, _ := st.GetWorker(ctx, wk.ID)
		if got.JobResult != "" || got.FailureReason != core.HostLostReason {
			t.Fatalf("mismatched completion modified host-lost worker: %+v", got)
		}
	})
}
