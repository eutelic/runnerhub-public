package api

import (
	"errors"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/store"
)

// The job timeline is derived on request from durable records (the worker
// row, retained agent commands and worker audit events). It copies no
// timestamps, so it survives a control-plane restart and stays consistent with
// the worker ledger. Raw audit details and command payloads are never exposed:
// every event summary is composed server-side from allowlisted values. The one
// exception is opt-in job diagnostics, which only operators receive.

const (
	stageRecorded    = "recorded"
	stageUnknown     = "unknown"
	stageNotReported = "not-reported"
)

type jobTimelineStage struct {
	Stage  string     `json:"stage"`
	Label  string     `json:"label"`
	Status string     `json:"status"`
	At     *time.Time `json:"at,omitempty"`
	Source string     `json:"source"`
	Note   string     `json:"note,omitempty"`
	// Estimated marks a time that was worked out, not reported.
	Estimated bool `json:"estimated,omitempty"`
}

type jobTimelineEvent struct {
	AuditID        int64                   `json:"auditId"`
	At             time.Time               `json:"at"`
	Action         string                  `json:"action"`
	Result         string                  `json:"result"`
	Source         string                  `json:"source"`
	Classification string                  `json:"classification"`
	Summary        string                  `json:"summary"`
	Identifiers    *jobTimelineIdentifiers `json:"identifiers,omitempty"`
}

// jobTimelineIdentifiers are the non-secret source identifiers recorded with
// an audit event. Each is parsed from an allowlisted key and validated.
type jobTimelineIdentifiers struct {
	JobID           string `json:"jobId,omitempty"`
	WorkflowRunID   int64  `json:"workflowRunId,omitempty"`
	RunnerRequestID int64  `json:"runnerRequestId,omitempty"`
	GitHubRunnerID  int64  `json:"githubRunnerId,omitempty"`
	RunnerName      string `json:"runnerName,omitempty"`
	CommandID       string `json:"commandId,omitempty"`
}

// CleanupOutcomeSource is "worker-record" when the cleanup outcome was recorded
// durably, or "derived" from audit evidence for records that predate it.
type jobTimeline struct {
	WorkerID             string             `json:"workerId"`
	HostID               string             `json:"hostId,omitempty"`
	PoolID               string             `json:"poolId,omitempty"`
	RunnerName           string             `json:"runnerName,omitempty"`
	Repository           string             `json:"repository,omitempty"`
	WorkflowRunID        int64              `json:"workflowRunId,omitempty"`
	JobID                string             `json:"jobId,omitempty"`
	JobName              string             `json:"jobName,omitempty"`
	WorkerState          core.WorkerState   `json:"workerState"`
	JobOutcome           string             `json:"jobOutcome"`
	CleanupOutcome       string             `json:"cleanupOutcome"`
	CleanupOutcomeSource string             `json:"cleanupOutcomeSource"`
	CurrentStage         string             `json:"currentStage"`
	ResponsibleSystem    string             `json:"responsibleSystem"`
	LastUpdatedAt        time.Time          `json:"lastUpdatedAt"`
	Stages               []jobTimelineStage `json:"stages"`
	Events               []jobTimelineEvent `json:"events"`
	EventsTruncated      bool               `json:"eventsTruncated"`
	// JobDiagnostics is present only for operators and administrators.
	JobDiagnostics *core.JobDiagnostics `json:"jobDiagnostics,omitempty"`
}

type jobTimelineResponse struct {
	JobID    string        `json:"jobId"`
	Attempts []jobTimeline `json:"attempts"`
	// UncorrelatedEvents are ignored listener callbacks that named this job
	// but could not be matched to any of the attempts above.
	UncorrelatedEvents []jobTimelineEvent `json:"uncorrelatedEvents"`
	Note               string             `json:"note,omitempty"`
	GeneratedAt        time.Time          `json:"generatedAt"`
}

func recordedAt(t time.Time) *time.Time {
	if t.IsZero() || t.Year() <= 1 {
		return nil
	}
	v := t.UTC()
	return &v
}

func timelineStage(stage, label, source string, at time.Time, note string) jobTimelineStage {
	s := jobTimelineStage{Stage: stage, Label: label, Source: source, Status: stageUnknown, Note: note}
	if p := recordedAt(at); p != nil {
		s.At, s.Status = p, stageRecorded
	}
	return s
}

func firstCommand(commands []store.WorkerCommandEvidence, kind string) *store.WorkerCommandEvidence {
	for i := range commands {
		if commands[i].Type == kind {
			return &commands[i]
		}
	}
	return nil
}

func commandStages(commands []store.WorkerCommandEvidence, kind, stage, label string) []jobTimelineStage {
	queued := jobTimelineStage{Stage: stage + "-queued", Label: label + " command queued", Source: "agent-command-queue", Status: stageUnknown}
	reported := jobTimelineStage{Stage: stage + "-reported", Label: label + " result reported by agent", Source: "host-agent", Status: stageUnknown}
	// Repeated cleanup requests can queue distinct commands. The first
	// queue and first report need not come from the same command.
	record := func(s *jobTimelineStage, at time.Time) {
		s.Status = stageRecorded
		if p := recordedAt(at); p != nil && (s.At == nil || p.Before(*s.At)) {
			s.At = p
		}
	}
	for _, c := range commands {
		if c.Type != kind {
			continue
		}
		if queued.Status == stageRecorded {
			reported.Note = "Multiple commands were queued. The earliest queue and report times may refer to different commands."
		}
		record(&queued, c.QueuedAt)
		// Expiry also acknowledges undelivered creates to scrub their payload.
		if c.ResultReportedAt != nil && (kind != "create" || c.Attempts > 0) {
			record(&reported, *c.ResultReportedAt)
		}
	}
	return []jobTimelineStage{queued, reported}
}

func buildJobTimelineStages(wk core.Worker, records store.WorkerTimelineRecords) []jobTimelineStage {
	started := queueStart(wk)
	source := "worker-record"
	queueSource := "github-via-listener"
	if hasVerifiedQueueStart(wk) {
		source = "github-rest"
		// A later listener callback can supply a more precise queue time.
		queueSource = "github"
	}
	start := timelineStage("started", "GitHub job started", source, started, "")
	if hasEstimatedQueueStart(wk) {
		start.Estimated = true
		start.Note = "Estimated. RunnerHub did not learn of the start before the job ended. The job started at this time or later."
	}
	acquired := timelineStage("acquired", "GitHub assigned job to scale set", "github-via-listener", wk.AcquiredAt, "")
	if acquired.At == nil {
		acquired.Status = stageNotReported
		acquired.Note = "No scale-set assignment time was reported for this worker."
	}
	registeredAt := wk.RegisteredAt
	registrationNote := ""
	if !wk.RegistrationObserved && recordedAt(registeredAt) != nil {
		registeredAt = time.Time{}
		registrationNote = "The stored time may have been backfilled at job start. No independent registration observation is confirmed."
	}
	stages := []jobTimelineStage{
		timelineStage("queued", "GitHub job queued", queueSource, wk.QueuedAt, "GitHub-reported queue time."),
		acquired,
		timelineStage("worker-created", "RunnerHub worker admitted", "runnerhub-scheduler", wk.CreatedAt, ""),
	}
	stages = append(stages, commandStages(records.Commands, "create", "provider-create", "Provider create")...)
	stages = append(stages,
		timelineStage("registration-started", "Runner registration started", "runnerhub-control", wk.RegistrationStartedAt, ""),
		timelineStage("registered", "Runner observed online before job start", "runnerhub-control", registeredAt, registrationNote),
		start,
		timelineStage("completed", "Worker completion recorded", "worker-record", wk.CompletedAt, ""),
	)
	if recordedAt(wk.FailedAt) != nil {
		stages = append(stages, timelineStage("failed", "Worker failed", "worker-record", wk.FailedAt, startupFailureReason(wk)))
	}
	stages = append(stages, commandStages(records.Commands, "delete", "cleanup", "Provider cleanup")...)
	return stages
}

func jobOutcome(wk core.Worker) string {
	if r := strings.TrimSpace(wk.JobResult); r != "" {
		return strings.ToLower(r)
	}
	if (wk.ProviderGoneBeforeCleanup || wk.FailureReason == providerDisappearedBeforeCleanup) && !wk.StartedAt.IsZero() {
		// The provider resource vanished during or after a started job; that
		// alone does not say the job failed. A matching listener completion
		// records the real outcome.
		return "unknown"
	}
	switch wk.State {
	case core.WorkerFailed:
		return "worker-failed"
	case core.WorkerRequested, core.WorkerProvisioning, core.WorkerStarting, core.WorkerRegistering, core.WorkerReady, core.WorkerBusy:
		return "pending"
	}
	return "unknown"
}

var recordedCleanupOutcomes = map[string]bool{
	core.CleanupOutcomePending: true, core.CleanupOutcomeRemoved: true,
	core.CleanupOutcomeAlreadyGone: true, core.CleanupOutcomeFailed: true,
	core.CleanupOutcomeUnverified: true,
}

// cleanupOutcome is reported independently of the job outcome. The durable
// worker field wins; older records fall back to audit and command evidence.
func cleanupOutcome(wk core.Worker, records store.WorkerTimelineRecords) (string, string) {
	if recordedCleanupOutcomes[wk.CleanupOutcome] {
		return wk.CleanupOutcome, "worker-record"
	}
	return derivedCleanupOutcome(wk, records), "derived"
}

// derivedCleanupOutcome reads legacy evidence. A delete report only counts
// when the audit actor is the agent of the worker's own host.
func derivedCleanupOutcome(wk core.Worker, records store.WorkerTimelineRecords) string {
	latest := ""
	for _, e := range records.Audit {
		if e.Action == "provider_delete_result" && e.Actor == "agent:"+wk.HostID &&
			(e.Result == "agent_reported_success" || e.Result == "agent_reported_failure") {
			latest = e.Result
		}
	}
	switch {
	case latest == "agent_reported_failure":
		return core.CleanupOutcomeFailed
	case wk.FailureReason == providerDisappearedBeforeCleanup:
		return core.CleanupOutcomeAlreadyGone
	case latest == "agent_reported_success":
		return core.CleanupOutcomeRemoved
	case wk.State == core.WorkerDeleted && records.Truncated:
		// An older delete result may have fallen outside the audit window.
		return "unknown"
	case firstCommand(records.Commands, "delete") != nil:
		return core.CleanupOutcomePending
	case wk.State == core.WorkerDeleted:
		return "deleted-without-agent-report"
	case wk.State == core.WorkerCleanupPending || wk.State == core.WorkerDeleting:
		return core.CleanupOutcomePending
	}
	return "not-started"
}

// responsibleSystem names the component the current wait or failure depends
// on, from the worker record; it does not guess step progress.
func responsibleSystem(wk core.Worker) (string, string) {
	switch wk.State {
	case core.WorkerRequested, core.WorkerProvisioning, core.WorkerStarting:
		return "provisioning", "host-agent"
	case core.WorkerRegistering:
		return "registration", "github"
	case core.WorkerReady:
		return "waiting-for-job", "github"
	case core.WorkerBusy:
		return "executing", "github"
	case core.WorkerCompleted, core.WorkerCleanupPending, core.WorkerDeleting:
		if wk.ProviderHandle == "" {
			return "cleanup", "runnerhub-control"
		}
		return "cleanup", "host-agent"
	case core.WorkerFailed:
		return "failed", "unknown"
	case core.WorkerDeleted:
		// Historical deletions without a retry record carry no explicit obligation.
		if wk.GitHubDeregistrationRetry != nil && wk.NeedsGitHubDeregistration() {
			return "github-deregistration", "runnerhub-control"
		}
		return "done", "none"
	}
	return "unknown", "unknown"
}

var timelineScaleStates = map[string]bool{"started": true, "busy": true, "completed": true, "canceled": true, "idle-removed": true, "failed": true}

// auditDetailTokens splits "head; key=value; ..." audit details. Callers only
// read allowlisted keys and validate every value before exposing it.
func auditDetailTokens(detail string) (string, map[string]string) {
	parts := strings.Split(detail, ";")
	tokens := map[string]string{}
	for _, part := range parts[1:] {
		if k, v, ok := strings.Cut(strings.TrimSpace(part), "="); ok {
			tokens[k] = v
		}
	}
	return strings.TrimSpace(parts[0]), tokens
}

func positiveAuditID(value string) int64 {
	n, err := strconv.ParseInt(value, 10, 64)
	if err != nil || n <= 0 {
		return 0
	}
	return n
}

func auditIdentifiers(tokens map[string]string) *jobTimelineIdentifiers {
	ids := jobTimelineIdentifiers{
		WorkflowRunID: positiveAuditID(tokens["run_id"]), RunnerRequestID: positiveAuditID(tokens["runner_request_id"]),
		GitHubRunnerID: positiveAuditID(tokens["github_runner_id"]),
	}
	if v := tokens["job_id"]; githubJobIDPattern.MatchString(v) {
		ids.JobID = v
	}
	if v := tokens["runner"]; githubJobIDPattern.MatchString(v) {
		ids.RunnerName = v
	}
	if v := tokens["command_id"]; githubJobIDPattern.MatchString(v) {
		ids.CommandID = v
	}
	if ids == (jobTimelineIdentifiers{}) {
		return nil
	}
	return &ids
}

// scaleEventState returns the allowlisted callback state named by a recorded
// "late <state> ..." or "duplicate <state> replay" detail.
func scaleEventState(head string) string {
	if fields := strings.Fields(head); len(fields) > 1 && timelineScaleStates[fields[1]] {
		return fields[1]
	}
	return "listener"
}

func classifyScaleEvent(e core.AuditEvent) (string, string) {
	head, tokens := auditDetailTokens(e.SafeDetail)
	class := tokens["class"]
	if e.Result == "ok" && timelineScaleStates[head] {
		if class == scaleEventOutcomeRecovered {
			return class, "Listener reported job " + head + " after its worker was already gone or removed as idle; the job outcome was recorded."
		}
		return "listener-callback", "Listener reported job " + head + "."
	}
	state := scaleEventState(head)
	switch {
	case strings.HasPrefix(head, "duplicate ") && strings.HasSuffix(head, " replay"):
		return scaleEventLateDuplicate, "A duplicate " + state + " callback repeated the recorded outcome and was ignored idempotently."
	case strings.HasPrefix(head, "late ") && strings.HasSuffix(head, " after cleanup"):
		if class == scaleEventMissingCorrelation {
			return class, "A late " + state + " callback named this cleaned-up runner with a job it never recorded; it was not applied."
		}
		return scaleEventLateDuplicate, "A late " + state + " callback arrived after cleanup and was ignored idempotently."
	case head == "late started event after idle scale-down" && class == scaleEventMissingCorrelation:
		return class, "A late started callback named a job for a runner already removed as idle; the job is not correlated to any worker."
	case head == "late started event after idle scale-down":
		return scaleEventLateDuplicate, "A late started callback after idle scale-down was ignored."
	case strings.HasSuffix(head, "for unknown scale-set worker"):
		return scaleEventMissingCorrelation, "A late " + state + " callback could not be correlated to any RunnerHub worker."
	}
	return "ignored-callback", "A listener callback was recorded but not applied."
}

func classifyTimelineEvent(e core.AuditEvent, hostID string) (string, string, bool) {
	switch e.Action {
	case "scale_event":
		c, s := classifyScaleEvent(e)
		return c, s, true
	case "request_worker", "scale_request_worker":
		if e.Result == "ok" {
			return "admission", "RunnerHub admitted the worker request.", true
		}
		return "admission-failed", "RunnerHub could not admit the worker request.", true
	case "command_result":
		return "provider-error", "The agent reported a provider command error; see the worker failure reason.", true
	case "cleanup_worker":
		return "cleanup", "Terminal provider cleanup was queued.", true
	case "provider_worker_absent":
		if e.Actor != "agent:"+hostID {
			return "", "", false
		}
		if _, tokens := auditDetailTokens(e.SafeDetail); tokens["job_outcome"] == "not-started" {
			return "provider-already-gone", "The host agent found the provider worker gone before any job started; " +
				"the worker failed, but this is not a provider cleanup failure.", true
		}
		return "provider-already-gone", "The host agent found the provider worker already gone before cleanup; " +
			"this is not a provider cleanup failure and does not decide the job outcome.", true
	case "provider_delete_result":
		if e.Actor != "agent:"+hostID {
			return "", "", false
		}
		if e.Result == "agent_reported_success" {
			return "cleanup-report", "The host agent reported provider deletion succeeded.", true
		}
		if e.Result == "agent_reported_failure" {
			return "cleanup-failure", "The host agent reported provider deletion failed.", true
		}
		return "", "", false
	case "reconcile_github_terminal", "reconcile_github_worker":
		return "reconciliation", "The reconciler verified the job outcome with GitHub.", true
	case "reconcile", "decrypt_command":
		return "control-error", "The control plane recorded an error while handling this worker.", true
	case "worker_deleted":
		return "cleanup", "The worker record was marked deleted.", true
	case "unassigned_worker_released":
		return "host-lost", "The host stayed offline before the runner took a job. GitHub confirmed that the runner's registration is gone, so its job can start on another host.", true
	case "worker_host_lost":
		return "host-lost", "The host stayed unreachable past the lost-host threshold; the worker reservation was released without verified physical cleanup.", true
	}
	return "other", "Audit event recorded.", true
}

var allowlistedTimelineResults = map[string]bool{
	"ok": true, "error": true, "ignored": true, "queued": true, "unknown": true,
	"agent_reported_success": true, "agent_reported_failure": true, "observed": true, "released": true,
}

func timelineEventSource(actor, hostID string) string {
	switch {
	case actor == "agent:"+hostID:
		return "host-agent"
	case strings.HasPrefix(actor, "agent:"):
		return "other-agent"
	case actor == "control" || actor == "reconciler" || actor == "agenthub":
		return "runnerhub-control"
	}
	return "api-client"
}

func timelineEvent(e core.AuditEvent, hostID, classification, summary string) jobTimelineEvent {
	result := e.Result
	if !allowlistedTimelineResults[result] {
		result = "recorded"
	}
	return jobTimelineEvent{
		AuditID: e.ID, At: e.CreatedAt.UTC(), Action: e.Action, Result: result,
		Source: timelineEventSource(e.Actor, hostID), Classification: classification, Summary: summary,
		Identifiers: eventIdentifiers(e),
	}
}

// identifierKeysByAction lists, per audit action, the identifier keys the
// server itself composes into SafeDetail from validated values. Details of any
// other action (for example agent-supplied command errors) are never parsed,
// so delimiter-shaped text there cannot surface as an identifier.
var identifierKeysByAction = map[string]map[string]bool{
	"scale_event":            {"job_id": true, "run_id": true, "runner_request_id": true, "github_runner_id": true, "runner": true},
	"provider_delete_result": {"command_id": true},
}

func eventIdentifiers(e core.AuditEvent) *jobTimelineIdentifiers {
	keys := identifierKeysByAction[e.Action]
	if keys == nil {
		return nil
	}
	_, tokens := auditDetailTokens(e.SafeDetail)
	for k := range tokens {
		if !keys[k] {
			delete(tokens, k)
		}
	}
	return auditIdentifiers(tokens)
}

func buildJobTimelineEvents(wk core.Worker, records store.WorkerTimelineRecords) []jobTimelineEvent {
	events := []jobTimelineEvent{}
	for _, e := range records.Audit {
		classification, summary, ok := classifyTimelineEvent(e, wk.HostID)
		if !ok {
			continue
		}
		events = append(events, timelineEvent(e, wk.HostID, classification, summary))
	}
	return events
}

// uncorrelatedJobEvents keeps ignored listener callbacks for a job that are
// not already shown on one of its worker attempts.
func uncorrelatedJobEvents(audit []core.AuditEvent, attempts []jobTimeline) []jobTimelineEvent {
	shown := map[string]bool{}
	for _, a := range attempts {
		shown[a.WorkerID] = true
	}
	events := []jobTimelineEvent{}
	for _, e := range audit {
		if e.Action != "scale_event" || shown[e.ResourceID] {
			continue
		}
		classification, summary := classifyScaleEvent(e)
		events = append(events, timelineEvent(e, "", classification, summary))
	}
	return events
}

func buildJobTimeline(wk core.Worker, records store.WorkerTimelineRecords) jobTimeline {
	stage, responsible := responsibleSystem(wk)
	cleanup, cleanupSource := cleanupOutcome(wk, records)
	return jobTimeline{
		WorkerID: wk.ID, HostID: wk.HostID, PoolID: wk.PoolID, RunnerName: wk.RunnerName,
		Repository: wk.Repository, WorkflowRunID: wk.WorkflowRunID, JobID: wk.JobID, JobName: wk.JobName,
		WorkerState: wk.State, JobOutcome: jobOutcome(wk), CleanupOutcome: cleanup, CleanupOutcomeSource: cleanupSource,
		CurrentStage: stage, ResponsibleSystem: responsible, LastUpdatedAt: wk.UpdatedAt.UTC(),
		Stages: buildJobTimelineStages(wk, records), Events: buildJobTimelineEvents(wk, records),
		EventsTruncated: records.Truncated,
	}
}

func (s *Service) jobTimelineReader(w http.ResponseWriter) (store.JobTimelineReader, bool) {
	reader, ok := s.Store.(store.JobTimelineReader)
	if !ok {
		problem(w, http.StatusServiceUnavailable, errors.New("job timelines are unavailable"))
	}
	return reader, ok
}

// GET /api/v1/workers/{id}/timeline
func (s *Service) workerJobTimeline(w http.ResponseWriter, r *http.Request) {
	reader, ok := s.jobTimelineReader(w)
	if !ok {
		return
	}
	wk, err := s.Store.GetWorker(r.Context(), r.PathValue("id"))
	if errors.Is(err, store.ErrNotFound) {
		problem(w, http.StatusNotFound, errors.New("worker not found"))
		return
	}
	if err != nil {
		problem(w, http.StatusInternalServerError, errors.New("cannot read worker"))
		return
	}
	records, err := reader.ReadWorkerTimelineRecords(r.Context(), wk.ID, wk.HostID)
	if err != nil {
		problem(w, http.StatusInternalServerError, errors.New("cannot read worker timeline records"))
		return
	}
	timeline := buildJobTimeline(wk, records)
	timeline.JobDiagnostics = visibleJobDiagnostics(r.Context(), wk)
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, timeline)
}

var githubJobIDPattern = regexp.MustCompile(`^[A-Za-z0-9._-]{1,128}$`)

const maxUncorrelatedJobEvents = 20

// GET /api/v1/jobs/{jobId}/timeline returns one timeline per worker attempt.
func (s *Service) githubJobTimeline(w http.ResponseWriter, r *http.Request) {
	reader, ok := s.jobTimelineReader(w)
	if !ok {
		return
	}
	jobID := strings.TrimSpace(r.PathValue("jobId"))
	if !githubJobIDPattern.MatchString(jobID) {
		problem(w, http.StatusBadRequest, errors.New("invalid GitHub job ID"))
		return
	}
	workers, err := reader.ListWorkersByJobID(r.Context(), jobID, 20)
	if err != nil {
		problem(w, http.StatusInternalServerError, errors.New("cannot look up workers for job"))
		return
	}
	out := jobTimelineResponse{JobID: jobID, Attempts: []jobTimeline{}, UncorrelatedEvents: []jobTimelineEvent{}, GeneratedAt: time.Now().UTC()}
	for _, wk := range workers {
		records, err := reader.ReadWorkerTimelineRecords(r.Context(), wk.ID, wk.HostID)
		if err != nil {
			problem(w, http.StatusInternalServerError, errors.New("cannot read worker timeline records"))
			return
		}
		attempt := buildJobTimeline(wk, records)
		attempt.JobDiagnostics = visibleJobDiagnostics(r.Context(), wk)
		out.Attempts = append(out.Attempts, attempt)
	}
	if unmatchedReader, ok := s.Store.(store.UnmatchedScaleEventReader); ok {
		attemptIDs := make([]string, 0, len(out.Attempts))
		for _, a := range out.Attempts {
			attemptIDs = append(attemptIDs, a.WorkerID)
		}
		unmatched, err := unmatchedReader.ListUnmatchedScaleEvents(r.Context(), jobID, attemptIDs, maxUncorrelatedJobEvents)
		if err != nil {
			problem(w, http.StatusInternalServerError, errors.New("cannot read listener events for job"))
			return
		}
		out.UncorrelatedEvents = uncorrelatedJobEvents(unmatched, out.Attempts)
	}
	if len(out.Attempts) == 0 {
		out.Note = "No RunnerHub worker is recorded for this job. It may still be queued in GitHub, " +
			"may target labels no RunnerHub pool serves, or ran before job correlation was recorded."
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, out)
}
