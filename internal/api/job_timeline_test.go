//go:build !localtest

package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/agent"
	"github.com/eutelic/runnerhub/internal/auth"
	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/deployer"
	"github.com/eutelic/runnerhub/internal/provider"
	"github.com/eutelic/runnerhub/internal/scheduler"
	"github.com/eutelic/runnerhub/internal/store"
)

func timelineGet(t *testing.T, handler http.Handler, path string, want int, out any) string {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	req.Header.Set("Authorization", "Bearer viewer")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != want {
		t.Fatalf("%s: status %d, want %d: %s", path, rec.Code, want, rec.Body.String())
	}
	if out != nil {
		if err := json.Unmarshal(rec.Body.Bytes(), out); err != nil {
			t.Fatal(err)
		}
	}
	return rec.Body.String()
}

func seedTimelineWorker(t *testing.T, db *store.SQLite, now time.Time) {
	t.Helper()
	ctx := context.Background()
	wk := core.Worker{
		ID: "worker-1", HostID: "host-1", PoolID: "pool-1", RunnerName: "runner-1",
		Repository: "acme/app", WorkflowRunID: 7, JobID: "9001", JobName: "build",
		QueuedAt: now, AcquiredAt: now.Add(500 * time.Millisecond), CreatedAt: now.Add(time.Second), RegistrationStartedAt: now.Add(2 * time.Second),
		RegistrationObserved: true, RegisteredAt: now.Add(3 * time.Second), StartedAt: now.Add(4 * time.Second), CompletedAt: now.Add(5 * time.Second),
		JobResult: "succeeded", State: core.WorkerDeleted, UpdatedAt: now.Add(6 * time.Second),
		FailureReason: "provider worker disappeared before cleanup",
	}
	for _, c := range []agent.Command{
		{ID: "create", WorkerID: "worker-1", Type: agent.CommandCreate, CreatedAt: now.Add(time.Second)},
		{ID: "delete", WorkerID: "worker-1", Type: agent.CommandDelete, CreatedAt: now.Add(6 * time.Second)},
	} {
		if c.Type == agent.CommandDelete {
			seedDeleteCommand(t, db, "host-1", c)
			continue
		}
		if err := db.EnqueueCommand(ctx, "host-1", c); err != nil {
			t.Fatal(err)
		}
	}
	leased, err := db.LeaseCommands(ctx, wk.HostID, now.Add(time.Second), now.Add(time.Minute), 1)
	if err != nil || len(leased) != 1 || leased[0].ID != "create" {
		t.Fatalf("lease create: %+v, %v", leased, err)
	}
	if err := db.UpsertWorker(ctx, wk); err != nil {
		t.Fatal(err)
	}
	if err := db.AckCommand(ctx, "create", now.Add(1500*time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	for _, e := range []core.AuditEvent{
		{Actor: "listener", Action: "scale_request_worker", Result: "ok"},
		{Actor: "listener", Action: "scale_event", Result: "ok", SafeDetail: "completed"},
		{Actor: "control", Action: "cleanup_worker", Result: "queued", SafeDetail: "must-not-be-exposed"},
		{Actor: "agent:host-1", Action: "provider_delete_result", Result: "agent_reported_failure", SafeDetail: "must-not-be-exposed"},
		// A report from another host's agent must not count as cleanup evidence.
		{Actor: "agent:host-2", Action: "provider_delete_result", Result: "agent_reported_success", SafeDetail: "must-not-be-exposed"},
		{Actor: "listener", Action: "scale_event", Result: "ignored", SafeDetail: "late completed after cleanup"},
		{Actor: "reconciler", Action: "reconcile", Result: "must-not-be-exposed", SafeDetail: "must-not-be-exposed"},
	} {
		e.ResourceType, e.ResourceID = "worker", "worker-1"
		if err := db.AppendAudit(ctx, e); err != nil {
			t.Fatal(err)
		}
	}
}

func timelineStageByName(t *testing.T, tl jobTimeline, name string) jobTimelineStage {
	t.Helper()
	for _, s := range tl.Stages {
		if s.Stage == name {
			return s
		}
	}
	t.Fatalf("stage %s missing from %+v", name, tl.Stages)
	return jobTimelineStage{}
}

func TestJobTimelineIsServerDerivedSanitizedAndSurvivesRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "runnerhub.sqlite")
	db, err := store.OpenSQLite(path)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Second)
	seedTimelineWorker(t, db, now)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	// A fresh process: reopen the database and build a new service.
	db, err = store.OpenSQLite(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mgr := auth.New(auth.Config{APIKeys: map[string]auth.Principal{"viewer": {Role: auth.RoleViewer}}})
	handler := (&Service{Store: db, Auth: mgr}).Handler()

	var tl jobTimeline
	body := timelineGet(t, handler, "/api/v1/workers/worker-1/timeline", http.StatusOK, &tl)
	if strings.Contains(body, "must-not-be-exposed") {
		t.Fatal("timeline leaked raw audit details or results")
	}
	if tl.JobOutcome != "succeeded" || tl.CleanupOutcome != core.CleanupOutcomeFailed || tl.CleanupOutcomeSource != "derived" {
		t.Fatalf("job and cleanup outcomes must be independent: job=%s cleanup=%s", tl.JobOutcome, tl.CleanupOutcome)
	}
	if tl.CurrentStage != "done" || tl.ResponsibleSystem != "none" || tl.JobID != "9001" || tl.WorkflowRunID != 7 {
		t.Fatalf("unexpected identity/current stage %+v", tl)
	}
	if s := timelineStageByName(t, tl, "queued"); s.Status != stageRecorded || !s.At.Equal(now) || s.Source != "github-via-listener" {
		t.Fatalf("queued stage %+v", s)
	}
	if s := timelineStageByName(t, tl, "acquired"); s.Status != stageRecorded || s.At == nil || !s.At.Equal(now.Add(500*time.Millisecond)) || s.Source != "github-via-listener" {
		t.Fatalf("assignment stage %+v", s)
	}
	if s := timelineStageByName(t, tl, "registered"); s.Status != stageRecorded || s.At == nil || !s.At.Equal(now.Add(3*time.Second)) {
		t.Fatalf("registration stage %+v", s)
	}
	if s := timelineStageByName(t, tl, "provider-create-reported"); s.Status != stageRecorded || !s.At.Equal(now.Add(1500*time.Millisecond)) {
		t.Fatalf("create report stage %+v", s)
	}
	if s := timelineStageByName(t, tl, "cleanup-reported"); s.Status != stageUnknown {
		t.Fatalf("unacknowledged delete must be unknown: %+v", s)
	}
	for _, s := range tl.Stages {
		if s.Stage == "failed" {
			t.Fatal("failed stage must be omitted without a failure timestamp")
		}
	}
	classes := map[string]int{}
	for _, e := range tl.Events {
		classes[e.Classification]++
		if e.AuditID == 0 || e.At.IsZero() || e.Summary == "" {
			t.Fatalf("event missing identifiers: %+v", e)
		}
	}
	want := map[string]int{"admission": 1, "listener-callback": 1, "cleanup": 1, "cleanup-failure": 1, "late-duplicate": 1, "control-error": 1}
	for k, v := range want {
		if classes[k] != v {
			t.Fatalf("classification %s=%d, want %d (all %+v)", k, classes[k], v, classes)
		}
	}
	if len(tl.Events) != 6 {
		t.Fatalf("other-host delete report must be dropped: %+v", tl.Events)
	}

	var byJob jobTimelineResponse
	timelineGet(t, handler, "/api/v1/jobs/9001/timeline", http.StatusOK, &byJob)
	if byJob.JobID != "9001" || len(byJob.Attempts) != 1 || byJob.Attempts[0].WorkerID != "worker-1" || byJob.Note != "" {
		t.Fatalf("job lookup %+v", byJob)
	}
	var empty jobTimelineResponse
	timelineGet(t, handler, "/api/v1/jobs/12345/timeline", http.StatusOK, &empty)
	if len(empty.Attempts) != 0 || empty.Note == "" || empty.GeneratedAt.IsZero() {
		t.Fatalf("job without a worker must say so: %+v", empty)
	}
	timelineGet(t, handler, "/api/v1/jobs/bad%20id/timeline", http.StatusBadRequest, nil)
	timelineGet(t, handler, "/api/v1/workers/missing/timeline", http.StatusNotFound, nil)
}

func TestJobTimelineExpiredCreateIsNotAnAgentReport(t *testing.T) {
	ctx := context.Background()
	db := openOutcomeStore(t)
	now := time.Date(2026, 11, 4, 12, 0, 0, 0, time.UTC)
	wk := core.Worker{ID: "offline", HostID: "host-1", State: core.WorkerProvisioning, CreatedAt: now, UpdatedAt: now}
	cmd := agent.Command{ID: "create-offline", WorkerID: wk.ID, Type: agent.CommandCreate, CreatedAt: now, Spec: &provider.WorkerSpec{WorkerID: wk.ID}}
	if err := db.CreateWorkerWithCommand(ctx, wk, cmd); err != nil {
		t.Fatal(err)
	}
	expired := now.Add(15 * time.Minute)
	if err := db.ExpireUndeliveredCreates(ctx, expired); err != nil {
		t.Fatal(err)
	}
	tl := workerTimeline(t, db, wk.ID)
	for name, want := range map[string]time.Time{"provider-create-queued": now, "failed": expired} {
		if s := timelineStageByName(t, tl, name); s.At == nil || !s.At.Equal(want) {
			t.Fatalf("%s: %+v", name, s)
		}
	}
	if s := timelineStageByName(t, tl, "provider-create-reported"); s.Status != stageUnknown || s.At != nil {
		t.Fatalf("control-plane expiry appeared as an agent report: %+v", s)
	}
}

func TestJobTimelineCurrentWaitAndPendingCleanup(t *testing.T) {
	wk := core.Worker{ID: "w", HostID: "h", State: core.WorkerRegistering, CreatedAt: time.Now()}
	tl := buildJobTimeline(wk, store.WorkerTimelineRecords{})
	if tl.CurrentStage != "registration" || tl.ResponsibleSystem != "github" || tl.JobOutcome != "pending" || tl.CleanupOutcome != "not-started" {
		t.Fatalf("%+v", tl)
	}
	if s := timelineStageByName(t, tl, "queued"); s.Status != stageUnknown || s.At != nil {
		t.Fatalf("missing queue time must be unknown: %+v", s)
	}
	wk.State = core.WorkerDeleted
	if got, source := cleanupOutcome(wk, store.WorkerTimelineRecords{}); got != "deleted-without-agent-report" || source != "derived" {
		t.Fatalf("deleted without report: %s (%s)", got, source)
	}
	missing := core.AuditEvent{Action: "scale_event", Result: "ignored", SafeDetail: "late completed for unknown scale-set worker"}
	if c, _ := classifyScaleEvent(missing); c != "missing-correlation" {
		t.Fatalf("missing correlation classified as %s", c)
	}
}

func TestJobTimelineUnavailableWithoutReader(t *testing.T) {
	mgr := auth.New(auth.Config{APIKeys: map[string]auth.Principal{"viewer": {Role: auth.RoleViewer}}})
	handler := (&Service{Store: timelineLessStore{}, Auth: mgr}).Handler()
	timelineGet(t, handler, "/api/v1/jobs/1/timeline", http.StatusServiceUnavailable, nil)
}

// timelineLessStore hides the optional JobTimelineReader extension.
type timelineLessStore struct{ store.Store }

func operationsFor(t *testing.T, st store.OperationStore) map[string]store.Operation {
	t.Helper()
	ops, err := st.ListOperations(context.Background(), 100)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]store.Operation{}
	for _, op := range ops {
		out[op.ID] = op
	}
	return out
}

func TestMaintenanceDrainIsRecordedAsDurableOperation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "runnerhub.db")
	st, err := store.OpenSQLite(path)
	if err != nil {
		t.Fatal(err)
	}
	svc := &Service{Store: st, Scheduler: scheduler.Scheduler{Store: st},
		Auth: auth.New(auth.Config{APIKeys: map[string]auth.Principal{
			"maintenance-test-key": {Name: "test-admin", Role: auth.RoleAdmin},
		}}),
	}
	handler := svc.Handler()
	if err := st.UpsertWorker(context.Background(), core.Worker{ID: "w1", State: core.WorkerBusy}); err != nil {
		t.Fatal(err)
	}
	paused := maintenanceRequest(handler, http.MethodPost, "/api/v1/maintenance/pause", "")
	var status map[string]any
	if err := json.Unmarshal(paused.Body.Bytes(), &status); err != nil {
		t.Fatal(err)
	}
	generation, _ := status["generation"].(string)
	id := maintenanceOperationID(generation)
	op := operationsFor(t, st)[id]
	if op.Kind != store.OperationKindMaintenanceDrain || op.State != "waiting" || op.Step != maintenanceStepDraining || op.Actor != "test-admin" {
		t.Fatalf("drain operation %+v", op)
	}
	// Restart the control plane while workers are still draining.
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := store.OpenSQLite(path)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	svc.Store = reopened
	if got := operationsFor(t, reopened)[id]; got.State != "waiting" {
		t.Fatalf("drain must survive restart: %+v", got)
	}
	if err := reopened.UpsertWorker(context.Background(), core.Worker{ID: "w1", State: core.WorkerDeleted}); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ { // the drained milestone is recorded once
		maintenanceRequest(handler, http.MethodGet, "/api/v1/maintenance", "")
	}
	body, _ := json.Marshal(map[string]string{"generation": generation})
	if res := maintenanceRequest(handler, http.MethodPost, "/api/v1/maintenance/resume", string(body)); res.Code != 200 {
		t.Fatalf("resume %d", res.Code)
	}
	op = operationsFor(t, reopened)[id]
	steps := []string{}
	for _, e := range op.Events {
		steps = append(steps, e.Step)
	}
	if op.State != "succeeded" || op.EndedAt == nil ||
		strings.Join(steps, ",") != "draining-workers,ready-to-redeploy,admission-resumed" {
		t.Fatalf("drain timeline %s state=%s", strings.Join(steps, ","), op.State)
	}
}

func TestDeployerRepairIsRecordedAsOperation(t *testing.T) {
	db, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	svc := &Service{
		Store:             db,
		DeployerBootstrap: &deployer.BootstrapManager{Root: t.TempDir()},
		Auth:              auth.New(auth.Config{APIKeys: auth.ParseKeys("admin:admin:root")}),
	}
	req := httptest.NewRequest(http.MethodPost, "/api/v1/deployer/repair", nil)
	req.Header.Set("Authorization", "Bearer admin")
	rec := httptest.NewRecorder()
	svc.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusConflict {
		t.Fatalf("repair without bootstrap state: %d %s", rec.Code, rec.Body.String())
	}
	id := rec.Header().Get(operationIDHeader)
	op, err := db.GetOperation(context.Background(), id)
	if err != nil {
		t.Fatalf("operation %q: %v", id, err)
	}
	if op.Kind != store.OperationKindDeployerRepair || op.State != "failed" || op.Step != "deployer-repair-failed" ||
		op.EndedAt == nil || len(op.Events) != 2 {
		t.Fatalf("repair operation %+v", op)
	}
	// A failed repair no longer blocks a new attempt.
	rec = httptest.NewRecorder()
	svc.Handler().ServeHTTP(rec, req.Clone(context.Background()))
	if rec.Code != http.StatusConflict || rec.Header().Get(operationIDHeader) == id {
		t.Fatalf("second repair %d %s", rec.Code, rec.Header().Get(operationIDHeader))
	}
	// An active repair blocks concurrent install/repair with an explicit conflict.
	active := store.Operation{ID: "op-active", Kind: store.OperationKindDeployerRepair, Target: deployerTarget, State: "working",
		UpdatedAt: time.Now().UTC()}
	if _, _, err := db.StartOperation(context.Background(), active); err != nil {
		t.Fatal(err)
	}
	rec = httptest.NewRecorder()
	svc.Handler().ServeHTTP(rec, req.Clone(context.Background()))
	if rec.Code != http.StatusConflict || rec.Header().Get(operationIDHeader) != "op-active" ||
		!strings.Contains(rec.Body.String(), "still active") {
		t.Fatalf("concurrent repair %d %s", rec.Code, rec.Body.String())
	}
}

func TestJobTimelineTruncatedLegacyCleanup(t *testing.T) {
	ctx := context.Background()
	db := openOutcomeStore(t)
	wk := outcomeWorker(core.WorkerDeleted)
	wk.JobResult = "succeeded"
	if err := db.UpsertWorker(ctx, wk); err != nil {
		t.Fatal(err)
	}
	report := func(host, result string, at time.Time) {
		t.Helper()
		if err := db.AppendAudit(ctx, core.AuditEvent{
			ResourceType: "worker", ResourceID: wk.ID, Actor: "agent:" + host,
			Action: "provider_delete_result", Result: result, CreatedAt: at,
		}); err != nil {
			t.Fatal(err)
		}
	}
	// The only report for this host falls just outside the retained window.
	for i := 0; i < store.MaxWorkerTimelineAuditEvents; i++ {
		report("host-2", "agent_reported_success", wk.UpdatedAt)
	}
	report(wk.HostID, "agent_reported_failure", wk.UpdatedAt.Add(-time.Nanosecond))
	tl := workerTimeline(t, db, wk.ID)
	if !tl.EventsTruncated || tl.Events == nil || len(tl.Events) != 0 || tl.CleanupOutcome != "unknown" || tl.JobOutcome != "succeeded" {
		t.Fatalf("filtered window cannot rule out an earlier report: %+v", tl)
	}

	// Arrival order disagrees with event time. Only the newest retained
	// same-host report determines the legacy outcome.
	later := wk.UpdatedAt.Add(time.Second)
	report(wk.HostID, "agent_reported_failure", later.In(time.FixedZone("west", -5*3600)))
	report(wk.HostID, "agent_reported_success", later.Add(-time.Nanosecond))
	tl = workerTimeline(t, db, wk.ID)
	if !tl.EventsTruncated || len(tl.Events) != 2 || tl.Events[0].Classification != "cleanup-report" ||
		tl.Events[1].Classification != "cleanup-failure" || !tl.Events[1].At.Equal(later) ||
		tl.CleanupOutcome != core.CleanupOutcomeFailed || tl.CleanupOutcomeSource != "derived" {
		t.Fatalf("late arrival changed cleanup history: %+v", tl)
	}
}

func TestJobTimelineRepeatedCleanupKeepsFirstKnownStageTimes(t *testing.T) {
	now := time.Date(2026, 11, 4, 12, 0, 0, 0, time.UTC)
	zero := time.Time{}
	report := now.Add(3 * time.Second)
	commands := []store.WorkerCommandEvidence{
		{Type: "delete", QueuedAt: now},
		{Type: "delete", QueuedAt: now.Add(time.Second), ResultReportedAt: &zero, Attempts: 1},
		{Type: "delete", QueuedAt: now.Add(2 * time.Second), ResultReportedAt: &report, Attempts: 1},
	}
	for _, tc := range []struct {
		count  int
		status string
		at     *time.Time
	}{{1, stageUnknown, nil}, {2, stageRecorded, nil}, {3, stageRecorded, &report}} {
		tl := buildJobTimeline(core.Worker{}, store.WorkerTimelineRecords{Commands: commands[:tc.count]})
		if s := timelineStageByName(t, tl, "cleanup-queued"); s.At == nil || !s.At.Equal(now) {
			t.Fatalf("first queue time lost: %+v", s)
		}
		s := timelineStageByName(t, tl, "cleanup-reported")
		if (tc.count > 1) != (s.Note != "") {
			t.Fatalf("%d commands: unexpected retry note %q", tc.count, s.Note)
		}
		if s.Status != tc.status || (s.At == nil) != (tc.at == nil) || s.At != nil && !s.At.Equal(*tc.at) {
			t.Fatalf("%d commands: report %+v, want %s at %v", tc.count, s, tc.status, tc.at)
		}
	}
}

func TestJobTimelineSeparatesAttemptsFromUnmatchedCallbacks(t *testing.T) {
	ctx := context.Background()
	db := openOutcomeStore(t)
	now := time.Date(2026, 11, 4, 12, 0, 0, 0, time.UTC)
	active := core.Worker{ID: "replacement", HostID: "host-2", RunnerName: "runner-new", JobID: "9001",
		State: core.WorkerBusy, CreatedAt: now.Add(3 * time.Second), UpdatedAt: now.Add(4 * time.Second)}
	// Cleanup of the earlier attempt was recorded after replacement admission.
	old := core.Worker{ID: "original", HostID: "host-1", RunnerName: "runner-old", JobID: "9001",
		State: core.WorkerDeleted, CreatedAt: now, UpdatedAt: now.Add(6 * time.Second),
		CleanupOutcome: core.CleanupOutcomeRemoved}
	for _, wk := range []core.Worker{active, old} {
		if err := db.UpsertWorker(ctx, wk); err != nil {
			t.Fatal(err)
		}
	}
	for _, e := range []core.AuditEvent{
		{ResourceID: old.ID, SafeDetail: "late completed after cleanup; class=late-duplicate; job_id=9001; runner=runner-old;"},
		{ResourceID: active.ID, SafeDetail: "duplicate started replay; class=late-duplicate; job_id=9001; runner=runner-new;"},
		{ResourceID: "runner-other", SafeDetail: "late completed for unknown scale-set worker; class=missing-correlation; job_id=9001; runner=runner-other;"},
	} {
		e.Actor, e.Action, e.ResourceType, e.Result = "listener", "scale_event", "worker", "ignored"
		e.CreatedAt = now.Add(7 * time.Second)
		if err := db.AppendAudit(ctx, e); err != nil {
			t.Fatal(err)
		}
	}
	svc := &Service{Store: db, Auth: auth.New(auth.Config{APIKeys: map[string]auth.Principal{"viewer": {Role: auth.RoleViewer}}})}
	var out jobTimelineResponse
	timelineGet(t, svc.Handler(), "/api/v1/jobs/9001/timeline", http.StatusOK, &out)
	if len(out.Attempts) != 2 || len(out.UncorrelatedEvents) != 1 || out.Note != "" {
		t.Fatalf("unexpected job response: %+v", out)
	}
	for i, wk := range []core.Worker{old, active} {
		a := out.Attempts[i]
		if a.WorkerID != wk.ID || !a.LastUpdatedAt.Equal(wk.UpdatedAt) || len(a.Events) != 1 ||
			a.Events[0].Identifiers == nil || a.Events[0].Identifiers.RunnerName != wk.RunnerName {
			t.Fatalf("attempt %d: %+v", i, a)
		}
	}
	if out.Attempts[0].CleanupOutcome != core.CleanupOutcomeRemoved || out.Attempts[1].JobOutcome != "pending" ||
		out.Attempts[1].CleanupOutcome != "not-started" {
		t.Fatalf("outcomes crossed attempts: %+v", out.Attempts)
	}
	if e := out.UncorrelatedEvents[0]; e.Classification != "missing-correlation" || e.Identifiers == nil || e.Identifiers.RunnerName != "runner-other" {
		t.Fatalf("unexpected unmatched callback: %+v", e)
	}
}

func TestJobTimelineLegacyObservations(t *testing.T) {
	now := time.Now().UTC()
	wk := core.Worker{QueuedAt: now.Add(-time.Minute), RegisteredAt: now, StartedAt: now, CompletedAt: now.Add(time.Minute)}
	tl := buildJobTimeline(wk, store.WorkerTimelineRecords{})
	if s := timelineStageByName(t, tl, "acquired"); s.Status != stageNotReported || s.At != nil {
		t.Fatalf("missing assignment time: %+v", s)
	}
	if s := timelineStageByName(t, tl, "registered"); s.Status != stageUnknown || s.At != nil || s.Note == "" {
		t.Fatalf("backfill is not registration evidence: %+v", s)
	}
	for _, name := range []string{"started", "completed"} {
		if s := timelineStageByName(t, tl, name); s.Source != "worker-record" || s.Status != stageRecorded {
			t.Fatalf("unverified lifecycle observation: %+v", s)
		}
	}
	wk.GitHubStartedAt = now.Add(-time.Second)
	tl = buildJobTimeline(wk, store.WorkerTimelineRecords{})
	if s := timelineStageByName(t, tl, "started"); s.Source != "github-rest" || s.At == nil || !s.At.Equal(wk.GitHubStartedAt) {
		t.Fatalf("verified start: %+v", s)
	}
}

func TestJobTimelineCleanupOwnership(t *testing.T) {
	wk := core.Worker{State: core.WorkerCleanupPending, GitHubRunnerID: 42, ProviderHandle: "resource"}
	check := func(stage, owner string) {
		t.Helper()
		tl := buildJobTimeline(wk, store.WorkerTimelineRecords{})
		if tl.CurrentStage != stage || tl.ResponsibleSystem != owner {
			t.Fatalf("got %s/%s, want %s/%s", tl.CurrentStage, tl.ResponsibleSystem, stage, owner)
		}
	}
	check("cleanup", "host-agent")
	wk.ProviderHandle = ""
	check("cleanup", "runnerhub-control")
	wk.ConfirmProviderRemoval()
	check("github-deregistration", "runnerhub-control")
	wk.GitHubDeregistered = true
	check("done", "none")
	wk.GitHubDeregistered = false
	wk.GitHubDeregistrationRetry = nil // Historical deletion.
	check("done", "none")
}

func TestFailedWorkerDoesNotImplyControlPlaneFailure(t *testing.T) {
	wk := core.Worker{State: core.WorkerFailed, FailedAt: time.Now().UTC()}
	tl := buildJobTimeline(wk, store.WorkerTimelineRecords{})
	if tl.CurrentStage != "failed" || tl.ResponsibleSystem != "unknown" {
		t.Fatalf("failure without attribution: %s/%s", tl.CurrentStage, tl.ResponsibleSystem)
	}
	if s := timelineStageByName(t, tl, "failed"); s.Source != "worker-record" {
		t.Fatalf("failure source: %s", s.Source)
	}
}

func TestJobTimelineRecordsHostLostUnverifiedCleanupOutcome(t *testing.T) {
	ctx := context.Background()
	db := openOutcomeStore(t)
	now := time.Now().UTC().Truncate(time.Second)
	wk := outcomeWorker(core.WorkerBusy)
	wk.MarkHostLost(now)
	if err := db.UpsertWorker(ctx, wk); err != nil {
		t.Fatal(err)
	}
	if err := db.AppendAudit(ctx, core.AuditEvent{
		Actor: "reconciler", Action: "worker_host_lost", ResourceType: "worker", ResourceID: wk.ID,
		Result: "released", SafeDetail: "host host-1 unseen since ...; physical cleanup unverified; previous state busy",
		CreatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}

	tl := workerTimeline(t, db, wk.ID)
	if tl.CleanupOutcome != core.CleanupOutcomeUnverified || tl.CleanupOutcomeSource != "worker-record" {
		t.Fatalf("lost-host cleanup=%q source=%q, want %q/worker-record", tl.CleanupOutcome, tl.CleanupOutcomeSource, core.CleanupOutcomeUnverified)
	}
	lostEvents := eventsByClass(tl)["host-lost"]
	if len(lostEvents) != 1 || lostEvents[0].Action != "worker_host_lost" || lostEvents[0].Result != "released" || lostEvents[0].Source != "runnerhub-control" {
		t.Fatalf("unexpected worker_host_lost timeline event: %+v", tl.Events)
	}
}
