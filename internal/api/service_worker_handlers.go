package api

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"github.com/eutelic/runnerhub/internal/agent"
	"github.com/eutelic/runnerhub/internal/auth"
	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/githubrunner"
	"github.com/eutelic/runnerhub/internal/policy"
	"github.com/eutelic/runnerhub/internal/provider"
	"github.com/eutelic/runnerhub/internal/scheduler"
	"github.com/eutelic/runnerhub/internal/store"
	"net/http"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

func (s *Service) listNonDeletedWorkers(ctx context.Context) ([]core.Worker, error) {
	if live, ok := s.Store.(store.NonDeletedWorkerReader); ok {
		return live.ListNonDeletedWorkers(ctx)
	}
	// Compatibility for non-SQLite implementations of Store.
	workers, err := s.Store.ListWorkers(ctx)
	if err != nil {
		return nil, err
	}
	filtered := make([]core.Worker, 0, len(workers))
	for _, worker := range workers {
		if worker.State != core.WorkerDeleted {
			filtered = append(filtered, worker)
		}
	}
	return filtered, nil
}

// workerWindowSkewMargin pads windowed worker reads. Row updated_at uses the
// control-plane clock, while report windows use event timestamps that may come
// from listeners or GitHub; the margin absorbs realistic clock skew so the
// windowed read stays a superset of what each report consumes.
const workerWindowSkewMargin = 24 * time.Hour

// workflowJobsFetchTimeout bounds a shared workflow-jobs lookup that is
// detached from the request which started it.
const workflowJobsFetchTimeout = 30 * time.Second

func (s *Service) listWorkersForWindow(ctx context.Context, cutoff time.Time) ([]core.Worker, error) {
	if windowed, ok := s.Store.(store.RecentWorkerReader); ok {
		return windowed.ListWorkersForWindow(ctx, cutoff)
	}
	// Compatibility for non-SQLite implementations of Store.
	return s.Store.ListWorkers(ctx)
}

func (s *Service) workers(w http.ResponseWriter, r *http.Request) {
	var v []core.Worker
	var err error
	if r.URL.Query().Get("excludeDeleted") == "true" {
		v, err = s.listNonDeletedWorkers(r.Context())
	} else {
		v, err = s.Store.ListWorkers(r.Context())
	}
	if err != nil {
		problem(w, 500, err)
		return
	}
	if pool := r.URL.Query().Get("pool"); pool != "" {
		v = slices.DeleteFunc(v, func(worker core.Worker) bool { return worker.PoolID != pool })
	}
	principal := auth.PrincipalFrom(r.Context())
	if principal.MCP || r.URL.Query().Get("excludeDiagnostics") == "true" {
		for i := range v {
			clearMCPWorkerDetails(&v[i])
		}
	} else if principal.Role == auth.RoleScaler {
		for i := range v {
			v[i].ProviderDiagnostics = ""
		}
	}
	type workerView struct {
		core.Worker
		ReservedResources core.Resources `json:"reservedResources"`
	}
	views := make([]workerView, 0, len(v))
	for _, worker := range v {
		reserved := core.Resources{}
		if scheduler.OccupiesHostResources(worker) {
			reserved = scheduler.EffectiveWorkerResources(worker)
		}
		views = append(views, workerView{Worker: worker, ReservedResources: reserved})
	}
	writeJSON(w, 200, views)
}

type workflowJobsCacheEntry struct {
	Jobs      []githubrunner.WorkflowJob
	ExpiresAt time.Time
}
type workflowJobsFlight struct {
	done chan struct{}
	Jobs []githubrunner.WorkflowJob
	Err  error
}
type workerProgressResponse struct {
	WorkerID       string `json:"workerId"`
	WorkflowRunID  int64  `json:"workflowRunId"`
	GitHubJobID    int64  `json:"githubJobId,omitempty"`
	Status         string `json:"status,omitempty"`
	Conclusion     string `json:"conclusion,omitempty"`
	CompletedSteps int    `json:"completedSteps"`
	TotalSteps     int    `json:"totalSteps"`
	Percent        int    `json:"percent"`
	CurrentStep    string `json:"currentStep,omitempty"`
	Available      bool   `json:"available"`
}

func workflowJobsCacheKey(scope core.GitHubScope, runID int64) string {
	return workflowJobsAttemptCacheKey(scope, runID, 0)
}
func workflowJobsAttemptCacheKey(scope core.GitHubScope, runID int64, attempt int) string {
	key := strings.ToLower(scope.Owner+"/"+scope.Repository) + ":" + strconv.FormatInt(runID, 10)
	if attempt > 0 {
		key += ":attempt:" + strconv.Itoa(attempt)
	}
	return key
}
func assignedJobsCacheKey(w core.Worker) string {
	key := workflowJobsAttemptCacheKey(w.Scope, w.WorkflowRunID, w.WorkflowRunAttempt)
	if w.WorkflowRunAttempt <= 0 && core.IsBrokerJobID(w.JobID) {
		return key + ":all"
	}
	return key
}
func workflowJobsCacheTTL(jobs []githubrunner.WorkflowJob) time.Duration {
	allTerminal := len(jobs) > 0
	for _, job := range jobs {
		if !strings.EqualFold(strings.TrimSpace(job.Status), "completed") {
			allTerminal = false
			break
		}
	}
	if allTerminal {
		return 10 * time.Minute
	}
	return 30 * time.Second
}
func (s *Service) cachedWorkflowJobs(ctx context.Context, scope core.GitHubScope, runID int64) ([]githubrunner.WorkflowJob, error) {
	backend, ok := s.GitHub.(githubrunner.WorkflowJobsBackend)
	if !ok {
		return nil, errors.New("github workflow job progress is not configured")
	}
	return s.cachedWorkflowJobsWithFetch(ctx, workflowJobsCacheKey(scope, runID), func(fetchCtx context.Context) ([]githubrunner.WorkflowJob, error) {
		return backend.ListWorkflowJobs(fetchCtx, scope, runID)
	})
}
func (s *Service) cachedWorkflowJobsAttempt(ctx context.Context, wk core.Worker) ([]githubrunner.WorkflowJob, error) {
	key := assignedJobsCacheKey(wk)
	return s.cachedWorkflowJobsWithFetch(ctx, key, func(fetchCtx context.Context) ([]githubrunner.WorkflowJob, error) {
		attemptCtx, cancel := context.WithTimeout(fetchCtx, 8*time.Second)
		defer cancel()
		return githubrunner.AssignedWorkflowJobs(attemptCtx, s.GitHub, wk)
	})
}
func (s *Service) cachedWorkflowJobsWithFetch(ctx context.Context, key string, fetch func(context.Context) ([]githubrunner.WorkflowJob, error)) ([]githubrunner.WorkflowJob, error) {
	now := time.Now().UTC()
	s.workflowJobsMu.Lock()
	if entry, ok := s.workflowJobsCache[key]; ok && entry.ExpiresAt.After(now) {
		jobs := append([]githubrunner.WorkflowJob(nil), entry.Jobs...)
		s.workflowJobsMu.Unlock()
		return jobs, nil
	}
	pending, ok := s.workflowJobsPending[key]
	if !ok {
		if s.workflowJobsPending == nil {
			s.workflowJobsPending = map[string]*workflowJobsFlight{}
		}
		pending = &workflowJobsFlight{done: make(chan struct{})}
		s.workflowJobsPending[key] = pending
		// The shared lookup must not die with the request that started it:
		// other callers may be waiting on the same flight.
		go s.runWorkflowJobsFlight(context.WithoutCancel(ctx), key, pending, fetch)
	}
	done := pending.done
	s.workflowJobsMu.Unlock()
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-done:
	}
	return append([]githubrunner.WorkflowJob(nil), pending.Jobs...), pending.Err
}
func (s *Service) runWorkflowJobsFlight(ctx context.Context, key string, pending *workflowJobsFlight, fetch func(context.Context) ([]githubrunner.WorkflowJob, error)) {
	fetchCtx, cancel := context.WithTimeout(ctx, workflowJobsFetchTimeout)
	defer cancel()
	jobs, err := fetch(fetchCtx)
	s.workflowJobsMu.Lock()
	pending.Jobs = append([]githubrunner.WorkflowJob(nil), jobs...)
	pending.Err = err
	if err == nil {
		if s.workflowJobsCache == nil {
			s.workflowJobsCache = map[string]workflowJobsCacheEntry{}
		}
		s.workflowJobsCache[key] = workflowJobsCacheEntry{Jobs: append([]githubrunner.WorkflowJob(nil), jobs...), ExpiresAt: time.Now().UTC().Add(workflowJobsCacheTTL(jobs))}
	}
	delete(s.workflowJobsPending, key)
	close(pending.done)
	s.workflowJobsMu.Unlock()
}
func matchWorkflowJob(wk core.Worker, jobs []githubrunner.WorkflowJob) (githubrunner.WorkflowJob, bool) {
	return githubrunner.MatchWorkerJob(wk, jobs)
}
func summarizeWorkflowJob(wk core.Worker, job githubrunner.WorkflowJob) workerProgressResponse {
	out := workerProgressResponse{WorkerID: wk.ID, WorkflowRunID: wk.WorkflowRunID, GitHubJobID: job.ID, Status: job.Status, Conclusion: job.Conclusion, TotalSteps: len(job.Steps), Available: true}
	for _, step := range job.Steps {
		status := strings.ToLower(strings.TrimSpace(step.Status))
		if status == "completed" || strings.TrimSpace(step.Conclusion) != "" {
			out.CompletedSteps++
		}
		if out.CurrentStep == "" && status == "in_progress" {
			out.CurrentStep = step.Name
		}
	}
	if out.TotalSteps > 0 {
		out.Percent = int(float64(out.CompletedSteps)*100/float64(out.TotalSteps) + 0.5)
	}
	if out.CurrentStep == "" && strings.EqualFold(job.Status, "completed") {
		out.CurrentStep = "complete"
	}
	return out
}
func (s *Service) workerProgress(w http.ResponseWriter, r *http.Request) {
	workers, err := s.listNonDeletedWorkers(r.Context())
	if err != nil {
		problem(w, 500, err)
		return
	}
	if _, ok := s.GitHub.(githubrunner.WorkflowJobsBackend); !ok {
		writeJSON(w, 200, []workerProgressResponse{})
		return
	}
	terminal := map[core.WorkerState]bool{core.WorkerCompleted: true, core.WorkerDeleted: true, core.WorkerFailed: true}
	groupIndex := map[string]int{}
	var groups [][]core.Worker
	pool := r.URL.Query().Get("pool")
	for _, wk := range workers {
		if (pool != "" && wk.PoolID != pool) || terminal[wk.State] || wk.WorkflowRunID <= 0 || wk.Scope.Kind != core.ScopeRepository {
			continue
		}
		key := assignedJobsCacheKey(wk)
		idx, ok := groupIndex[key]
		if !ok {
			idx = len(groups)
			groupIndex[key] = idx
			groups = append(groups, nil)
		}
		groups[idx] = append(groups[idx], wk)
	}
	if len(groups) == 0 {
		writeJSON(w, 200, []workerProgressResponse{})
		return
	}
	results := make([][]workerProgressResponse, len(groups))
	jobsCh := make(chan int, len(groups))
	for i := range groups {
		jobsCh <- i
	}
	close(jobsCh)
	const maxConcurrency = 4
	workerCount := min(maxConcurrency, len(groups))
	var wg sync.WaitGroup
	wg.Add(workerCount)
	for range workerCount {
		go func() {
			defer wg.Done()
			for idx := range jobsCh {
				group := groups[idx]
				if len(group) == 0 {
					continue
				}
				var jobs []githubrunner.WorkflowJob
				var err error
				if group[0].WorkflowRunAttempt > 0 || core.IsBrokerJobID(group[0].JobID) {
					jobs, err = s.cachedWorkflowJobsAttempt(r.Context(), group[0])
				} else {
					jobs, err = s.cachedWorkflowJobs(r.Context(), group[0].Scope, group[0].WorkflowRunID)
				}
				if err != nil {
					continue
				}
				var matched []workerProgressResponse
				for _, wk := range group {
					if job, ok := matchWorkflowJob(wk, jobs); ok {
						matched = append(matched, summarizeWorkflowJob(wk, job))
					}
				}
				results[idx] = matched
			}
		}()
	}
	wg.Wait()
	out := []workerProgressResponse{}
	for _, groupResults := range results {
		out = append(out, groupResults...)
	}
	slices.SortFunc(out, func(a, b workerProgressResponse) int {
		return cmp.Compare(a.WorkerID, b.WorkerID)
	})
	writeJSON(w, 200, out)
}

type createWorkerRequest struct {
	Repository string `json:"repository"`
	Workflow   string `json:"workflow"`
	Public     bool   `json:"public"`
}

func (s *Service) createWorker(w http.ResponseWriter, r *http.Request) {
	if s.GitHub == nil {
		problem(w, 503, errors.New("github backend is not configured"))
		return
	}
	s.workerScheduleMu.Lock()
	defer s.workerScheduleMu.Unlock()
	if err := s.requireAdmissionOpen(r.Context()); err != nil {
		problem(w, 409, err)
		return
	}
	pool, err := s.Store.GetPool(r.Context(), r.PathValue("id"))
	if err != nil {
		problem(w, 404, err)
		return
	}
	var in createWorkerRequest
	if !decode(w, r, &in) {
		return
	}
	if in.Repository == "" && pool.Scope.Kind == core.ScopeRepository {
		in.Repository = pool.Scope.Owner + "/" + pool.Scope.Repository
	}
	if pool.Scope.Kind == core.ScopeOrganization && (strings.TrimSpace(in.Repository) == "" || in.Public) {
		problem(w, http.StatusForbidden, errors.New("manual organization workers require an allowlisted private repository"))
		return
	}
	if err := s.requireSafeSecurity(r.Context(), pool, in.Repository); err != nil {
		problem(w, 403, err)
		return
	}
	if err := s.Policy.Evaluate(policy.Request{Pool: pool, Repository: in.Repository, Workflow: in.Workflow, Public: in.Public}); err != nil {
		problem(w, 403, err)
		return
	}
	decision, err := s.selectAdmissionHost(r.Context(), pool, false, time.Now())
	if err != nil {
		problem(w, 409, err)
		return
	}
	id := "worker-" + randomID()
	runnerName := pool.Name + "-" + strings.TrimPrefix(id, "worker-")
	jit, err := s.GitHub.GenerateJITConfig(r.Context(), githubrunner.JITConfigRequest{Scope: pool.Scope, RunnerName: runnerName, RunnerGroupID: pool.RunnerGroupID, Labels: pool.Labels})
	if err != nil {
		problem(w, 502, err)
		return
	}
	now := time.Now().UTC()
	aggregateResources := pool.Isolation == core.IsolationContainerDinD && scheduler.HostSupportsAggregateResourceGroups(decision.Host)
	worker := core.Worker{ID: id, HostID: decision.Host.ID, PoolID: pool.ID, RunnerName: jit.RunnerName, GitHubRunnerID: jit.RunnerID, State: core.WorkerProvisioning, ProviderID: decision.Host.Provider, Isolation: pool.Isolation, Scope: pool.Scope, Labels: pool.Labels, Resources: pool.Resources, AggregateResources: aggregateResources, Image: pool.Image, EgressPolicy: pool.EgressPolicy, EgressAllow: pool.EgressAllow, Repository: in.Repository, WorkflowRef: in.Workflow, CreatedAt: now, UpdatedAt: now}
	if err := s.Store.UpsertWorker(r.Context(), worker); err != nil {
		_ = s.GitHub.DeleteRunner(r.Context(), pool.Scope, jit.RunnerID)
		problem(w, 500, err)
		return
	}
	spec := provider.NewWorkerSpec(pool, worker, jit.EncodedConfig)
	spec.CPUWeight = scheduler.WorkerCPUWeight(decision, pool)
	if err := s.Hub.Enqueue(worker.HostID, agent.Command{Type: agent.CommandCreate, WorkerID: id, Provider: worker.ProviderID, Spec: &spec}); err != nil {
		worker.State = core.WorkerFailed
		worker.FailureReason = truncate(err.Error())
		worker.FailedAt = time.Now().UTC()
		worker.UpdatedAt = worker.FailedAt
		_ = s.Store.UpsertWorker(r.Context(), worker)
		delErr := s.GitHub.DeleteRunner(r.Context(), pool.Scope, jit.RunnerID)
		detail := worker.FailureReason
		if delErr != nil {
			detail += "; github cleanup: " + truncate(delErr.Error())
		}
		_ = s.Store.AppendAudit(r.Context(), core.AuditEvent{Actor: actor(r.Context()), Action: "request_worker", ResourceType: "worker", ResourceID: id, Result: "error", SafeDetail: truncate(detail)})
		problem(w, 500, err)
		return
	}
	s.advanceAdmissionTurn(pool.ID, time.Now())
	if s.Metrics != nil {
		s.Metrics.RunnerRequested()
	}
	_ = s.Store.AppendAudit(r.Context(), core.AuditEvent{Actor: actor(r.Context()), Action: "request_worker", ResourceType: "worker", ResourceID: id, Result: "ok", SafeDetail: decision.Reason})
	writeJSON(w, 202, worker)
}

type createScaleWorkerRequest struct {
	AbandonIfMissing bool   `json:"abandonIfMissing,omitempty"`
	RunnerName       string `json:"runnerName"`
	JITConfig        string `json:"jitConfig"`
	GitHubRunnerID   int64  `json:"githubRunnerId,omitempty"`
	RequireDemand    bool   `json:"requireDemand,omitempty"`
	Warm             bool   `json:"warm,omitempty"`
	Repository       string `json:"repository,omitempty"`
	Workflow         string `json:"workflow,omitempty"`
}

// refuseScaleWorker audits every refused registration. The listener reports
// only that it was refused, so this is where an operator finds the reason.
func (s *Service) refuseScaleWorker(w http.ResponseWriter, r *http.Request, pool core.RunnerPool, status int, err error) {
	_ = s.Store.AppendAudit(r.Context(), core.AuditEvent{
		Actor:        actor(r.Context()),
		Action:       "scale_request_worker",
		ResourceType: "pool",
		ResourceID:   pool.ID,
		Result:       "denied",
		SafeDetail:   truncate(err.Error()),
	})
	problem(w, status, err)
}

func (s *Service) createScaleWorker(w http.ResponseWriter, r *http.Request) {
	pool, err := s.Store.GetPool(r.Context(), r.PathValue("id"))
	if err != nil {
		problem(w, 404, err)
		return
	}
	var in createScaleWorkerRequest
	if !decode(w, r, &in) {
		return
	}
	if in.AbandonIfMissing {
		s.abandonScaleAdmission(w, r, pool, in)
		return
	}
	if pool.ScaleSetDisabled {
		s.refuseScaleWorker(w, r, pool, http.StatusForbidden, errors.New("scale set is disabled"))
		return
	}
	if strings.TrimSpace(in.RunnerName) == "" || strings.TrimSpace(in.JITConfig) == "" {
		problem(w, 400, errors.New("runnerName and jitConfig are required"))
		return
	}
	if in.GitHubRunnerID < 0 || (in.Warm && in.GitHubRunnerID == 0) {
		problem(w, 400, errors.New("githubRunnerId cannot be negative and must be positive for warm runners"))
		return
	}
	if in.Repository == "" && pool.Scope.Kind == core.ScopeRepository {
		in.Repository = pool.Scope.Owner + "/" + pool.Scope.Repository
	}
	if err := s.requireSafeSecurity(r.Context(), pool, in.Repository); err != nil {
		s.refuseScaleWorker(w, r, pool, http.StatusForbidden, err)
		return
	}
	if err := s.Policy.Evaluate(policy.Request{Pool: pool, Repository: in.Repository, Workflow: in.Workflow}); err != nil {
		s.refuseScaleWorker(w, r, pool, http.StatusForbidden, err)
		return
	}
	if jitErr := validateScaleWorkerJITConfig(pool, in); jitErr != nil {
		s.refuseScaleWorker(w, r, pool, jitErr.status, jitErr)
		return
	}
	if in.Warm {
		// Serialize opt-out and pool edits with the final warm reservation.
		s.poolMutationMu.Lock()
		defer s.poolMutationMu.Unlock()
	}
	worker, err := s.enqueueWorker(r.Context(), pool, in.RunnerName, in.GitHubRunnerID, in.JITConfig, in.Repository, in.Workflow, in.RequireDemand, in.Warm)
	if err != nil {
		problem(w, 409, err)
		return
	}
	_ = s.Store.AppendAudit(r.Context(), core.AuditEvent{Actor: actor(r.Context()), Action: "scale_request_worker", ResourceType: "worker", ResourceID: worker.ID, Result: "ok"})
	writeJSON(w, 202, worker)
}

func validateRegistrationTerminalEvent(wk core.Worker, in scaleEventRequest) error {
	jobID := strings.TrimSpace(in.JobID)
	jobNumber, err := strconv.ParseInt(jobID, 10, 64)
	if (err != nil || jobNumber <= 0) && !core.IsBrokerJobID(jobID) {
		return errors.New("registration completion requires a positive GitHub job ID or broker UUID")
	}
	if in.WorkflowRunID <= 0 {
		return errors.New("registration completion requires a GitHub workflow run ID")
	}
	repository := strings.TrimSpace(in.Repository)
	parts := strings.Split(repository, "/")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return errors.New("registration completion requires an owner/repository identity")
	}
	if strings.TrimSpace(in.WorkflowRef) == "" {
		return errors.New("registration completion requires a workflow identity")
	}
	switch wk.Scope.Kind {
	case core.ScopeRepository:
		expected := wk.Scope.Owner + "/" + wk.Scope.Repository
		if !strings.EqualFold(repository, expected) {
			return fmt.Errorf("completion repository %q does not match runner scope %q", repository, expected)
		}
	case core.ScopeOrganization:
		if !strings.EqualFold(parts[0], wk.Scope.Owner) {
			return fmt.Errorf("completion repository %q is outside organization runner scope %q", repository, wk.Scope.Owner)
		}
	default:
		return errors.New("registration completion has an unsupported runner scope")
	}
	if wk.Repository != "" && !strings.EqualFold(repository, wk.Repository) {
		return errors.New("completion repository does not match the worker's recorded job")
	}
	if wk.WorkflowRunID > 0 && in.WorkflowRunID != wk.WorkflowRunID {
		return errors.New("completion workflow run does not match the worker's recorded job")
	}
	if wk.WorkflowRef != "" && !strings.EqualFold(strings.TrimSpace(in.WorkflowRef), strings.TrimSpace(wk.WorkflowRef)) {
		return errors.New("completion workflow does not match the worker's recorded job")
	}
	if wk.JobID != "" && jobID != wk.JobID {
		return errors.New("completion job ID does not match the worker's recorded job")
	}
	return nil
}

type scaleEventRequest struct {
	PoolID         string    `json:"poolId"`
	RunnerName     string    `json:"runnerName"`
	GitHubRunnerID int64     `json:"githubRunnerId,omitempty"`
	State          string    `json:"state"`
	Detail         string    `json:"detail,omitempty"`
	Repository     string    `json:"repository,omitempty"`
	WorkflowRef    string    `json:"workflowRef,omitempty"`
	WorkflowRunID  int64     `json:"workflowRunId,omitempty"`
	JobID          string    `json:"jobId,omitempty"`
	JobName        string    `json:"jobName,omitempty"`
	QueuedAt       time.Time `json:"queuedAt,omitempty"`
	AcquiredAt     time.Time `json:"acquiredAt,omitzero"`
	StartedAt      time.Time `json:"startedAt,omitempty"`
	CompletedAt    time.Time `json:"completedAt,omitempty"`
	Result         string    `json:"result,omitempty"`
	// RunnerRequestID is GitHub's scale-set runner request ID for the job
	// message. It is diagnostic evidence only and never used for matching.
	RunnerRequestID int64 `json:"runnerRequestId,omitempty"`
}

// beforeRunnerReady reports whether the runner may already be running although
// the worker is not ready yet. The host reports a created container separately
// from GitHub's job events. If that report is slow or the host loses its
// connection, GitHub's event arrives first; refusing it would make the listener
// exit and receive the same event again.
func beforeRunnerReady(state core.WorkerState) bool {
	return state == core.WorkerProvisioning || state == core.WorkerStarting || state == core.WorkerRegistering
}

func applyScaleEventState(wk *core.Worker, in scaleEventRequest, state string) error {
	switch state {
	case "started", "busy":
		if wk.RegisteredAt.IsZero() {
			wk.RegisteredAt = time.Now().UTC()
		}
		if wk.StartedAt.IsZero() {
			wk.StartedAt = time.Now().UTC()
		}
		if beforeRunnerReady(wk.State) {
			wk.State = core.WorkerReady
		}
		if wk.State != core.WorkerBusy {
			if !core.CanTransitionWorker(wk.State, core.WorkerBusy) {
				return fmt.Errorf("invalid worker transition %s -> busy", wk.State)
			}
			wk.State = core.WorkerBusy
		}
	case "completed", "canceled", "idle-removed":
		if wk.CompletedAt.IsZero() {
			wk.CompletedAt = time.Now().UTC()
		}
		if wk.State != core.WorkerCompleted {
			if beforeRunnerReady(wk.State) {
				// A trusted scale-set completion may arrive before RunnerHub
				// observes the started callback. The handler verified the complete
				// pool, runner, repository, workflow, run, and job identity above;
				// keep this exception local to the authenticated event path.
				wk.State = core.WorkerCompleted
			} else {
				if !core.CanTransitionWorker(wk.State, core.WorkerCompleted) {
					return fmt.Errorf("invalid worker transition %s -> completed", wk.State)
				}
				wk.State = core.WorkerCompleted
			}
		}
		if wk.JobResult == "" {
			wk.JobResult = state
		}
	case "failed":
		wk.State = core.WorkerFailed
		wk.FailureReason = truncate(in.Detail)
		wk.FailedAt = time.Now().UTC()
		if wk.JobResult == "" {
			wk.JobResult = "failed"
		}
	}
	return nil
}

// isReplayedScaleEvent protects a recorded outcome and cleanup from late
// callbacks. A started/busy replay needs a complete matching job identity.
func isReplayedScaleEvent(wk core.Worker, in scaleEventRequest, state string) (bool, error) {
	if wk.State != core.WorkerCleanupPending && wk.State != core.WorkerDeleting && (wk.State != core.WorkerCompleted || wk.JobResult == "") {
		return false, nil
	}
	if state != "started" && state != "busy" && state != "completed" && state != "canceled" && state != "idle-removed" && state != "failed" {
		return false, nil
	}
	if state == "started" || state == "busy" {
		if wk.JobID == "" || wk.WorkflowRunID <= 0 || strings.TrimSpace(in.JobID) != wk.JobID || in.WorkflowRunID != wk.WorkflowRunID {
			return false, errors.New("late started event cannot be verified against the cleaned-up job")
		}
	}
	if wk.JobID != "" && in.JobID != "" && wk.JobID != strings.TrimSpace(in.JobID) {
		return false, errors.New("terminal event job ID does not match the worker")
	}
	if wk.WorkflowRunID > 0 && in.WorkflowRunID > 0 && wk.WorkflowRunID != in.WorkflowRunID {
		return false, errors.New("terminal event workflow run does not match the worker")
	}
	if wk.Repository != "" && in.Repository != "" && !strings.EqualFold(wk.Repository, strings.TrimSpace(in.Repository)) {
		return false, errors.New("terminal event repository does not match the worker")
	}
	if wk.WorkflowRef != "" && in.WorkflowRef != "" && !strings.EqualFold(wk.WorkflowRef, strings.TrimSpace(in.WorkflowRef)) {
		return false, errors.New("terminal event workflow does not match the worker")
	}
	return true, nil
}

func validScaleEventState(state string) bool {
	switch state {
	case "started", "busy", "completed", "canceled", "idle-removed", "failed":
		return true
	default:
		return false
	}
}

func scaleEventWorkerIdentity(workers []core.Worker, poolID, runnerName string) (*core.Worker, *core.Worker) {
	var active, cleaned *core.Worker
	for i := range workers {
		if workers[i].PoolID != poolID || workers[i].RunnerName != runnerName {
			continue
		}
		worker := workers[i]
		if worker.State == core.WorkerDeleted {
			if cleaned == nil || worker.UpdatedAt.After(cleaned.UpdatedAt) {
				cleaned = &worker
			}
			continue
		}
		active = &worker
		break
	}
	return active, cleaned
}

func (s *Service) respondForMissingScaleEventWorker(w http.ResponseWriter, r *http.Request, in scaleEventRequest, state string, cleaned *core.Worker) {
	if !isTerminalScaleEvent(state) {
		if strings.TrimSpace(in.JobID) != "" {
			// Keep the listener contract (404) but leave timeline evidence of
			// a job that started on a runner RunnerHub no longer tracks.
			s.auditMissingScaleEventWorker(r, in, state, cleaned)
		}
		problem(w, 404, errors.New("scale-set worker not found"))
		return
	}
	s.auditMissingScaleEventWorker(r, in, state, cleaned)
	if cleaned != nil {
		writeJSON(w, 200, cleaned)
		return
	}
	writeJSON(w, 200, map[string]any{"ignored": true, "runnerName": in.RunnerName, "state": state})
}

func (s *Service) auditMissingScaleEventWorker(r *http.Request, in scaleEventRequest, state string, cleaned *core.Worker) {
	resourceID := strings.TrimSpace(in.RunnerName)
	detail := "late " + state + " for unknown scale-set worker"
	class := scaleEventMissingCorrelation
	if cleaned != nil {
		resourceID = cleaned.ID
		detail = "late " + state + " after cleanup"
		if !scaleEventJobConflicts(*cleaned, in) {
			class = scaleEventLateDuplicate
		}
	}
	s.auditIgnoredScaleEvent(r, resourceID, detail, class, in)
}

func isTerminalScaleEvent(state string) bool {
	return state == "completed" || state == "canceled" || state == "idle-removed" || state == "failed"
}

func (s *Service) respondForIdleRemovalReplay(w http.ResponseWriter, r *http.Request, state string, wk *core.Worker) (bool, error) {
	if state != "idle-removed" || wk.JobResult != "idle-removed" {
		return false, nil
	}
	if wk.State == core.WorkerCompleted {
		if err := s.enqueueTerminalCleanup(r.Context(), wk); err != nil {
			return true, err
		}
	}
	// The initial request already claimed the idle worker. Treat a replay as
	// successful so the listener can acknowledge it without reopening the worker.
	writeJSON(w, 200, wk)
	return true, nil
}

func validateIdleRemovalTarget(wk core.Worker, in scaleEventRequest) error {
	workerHasJob := wk.HasJobEvidence()
	eventHasJob := !in.StartedAt.IsZero() || !in.QueuedAt.IsZero() || !in.AcquiredAt.IsZero() || strings.TrimSpace(in.JobID) != "" ||
		strings.TrimSpace(in.JobName) != "" || in.WorkflowRunID != 0
	if wk.State != core.WorkerReady || workerHasJob || eventHasJob {
		return errors.New("scale-down target is no longer idle")
	}
	if in.GitHubRunnerID <= 0 || in.GitHubRunnerID != wk.GitHubRunnerID {
		return errors.New("scale-down GitHub runner ID does not match the worker")
	}
	return nil
}

func isLateStartAfterIdleRemoval(state string, wk core.Worker) bool {
	isStart := state == "started" || state == "busy"
	isStopping := wk.State == core.WorkerCompleted || wk.State == core.WorkerCleanupPending || wk.State == core.WorkerDeleting
	return isStart && wk.JobResult == "idle-removed" && isStopping
}

// isFirstStartAfterExit matches a job so short that the host reported its
// container's exit before GitHub's started event arrived. There is no recorded
// job to compare with, and the job's completion event still records the outcome.
func isFirstStartAfterExit(state string, wk core.Worker, in scaleEventRequest) bool {
	if (state != "started" && state != "busy") || wk.JobID != "" || wk.WorkflowRunID != 0 ||
		strings.TrimSpace(in.JobID) == "" || in.WorkflowRunID <= 0 {
		return false
	}
	switch wk.State {
	case core.WorkerCompleted, core.WorkerFailed, core.WorkerCleanupPending, core.WorkerDeleting:
		return true
	}
	return false
}

func validateScaleEventIdentity(wk core.Worker, in scaleEventRequest, state string) error {
	if !isTerminalScaleEvent(state) {
		return nil
	}
	if wk.JobID != "" && in.JobID != "" && strings.TrimSpace(wk.JobID) != strings.TrimSpace(in.JobID) {
		return errors.New("terminal event job ID does not match the worker")
	}
	if wk.WorkflowRunID > 0 && in.WorkflowRunID > 0 && wk.WorkflowRunID != in.WorkflowRunID {
		return errors.New("terminal event workflow run does not match the worker")
	}
	if beforeRunnerReady(wk.State) && (state == "completed" || state == "canceled") {
		return validateRegistrationTerminalEvent(wk, in)
	}
	return nil
}

func copyScaleEventJob(wk *core.Worker, in scaleEventRequest) {
	wk.Repository = firstNonEmpty(in.Repository, wk.Repository)
	wk.WorkflowRef = firstNonEmpty(in.WorkflowRef, wk.WorkflowRef)
	if in.WorkflowRunID != 0 {
		wk.WorkflowRunID = in.WorkflowRunID
	}
	wk.JobID = firstNonEmpty(in.JobID, wk.JobID)
	wk.JobName = firstNonEmpty(in.JobName, wk.JobName)
	if !in.QueuedAt.IsZero() {
		wk.QueuedAt = in.QueuedAt
	}
	if !in.AcquiredAt.IsZero() && wk.AcquiredAt.IsZero() {
		wk.AcquiredAt = in.AcquiredAt.UTC()
	}
	// A busy observation can supply an approximate start before the listener
	// reports the actual start. Replays must not move that timestamp later.
	if !in.StartedAt.IsZero() && (wk.StartedAt.IsZero() || in.StartedAt.Before(wk.StartedAt)) {
		wk.StartedAt = in.StartedAt
	}
	if !in.CompletedAt.IsZero() {
		wk.CompletedAt = in.CompletedAt
	}
	wk.JobResult = firstNonEmpty(in.Result, wk.JobResult)
}

var errScaleEventWorkerChanged = errors.New("worker changed during scale event")

func (s *Service) persistScaleEventWorker(r *http.Request, before core.Worker, wk *core.Worker) error {
	now := time.Now().UTC()
	wk.CompletedAt = normalizeCompletionTime(wk.StartedAt, wk.CompletedAt, now)
	wk.UpdatedAt = now
	store.NoteJobStarted(r.Context(), s.Store, before, *wk)
	saved, err := s.Store.UpdateWorkerIfUnchanged(r.Context(), before, *wk)
	if err == nil && !saved {
		return errScaleEventWorkerChanged
	}
	return err
}

// Provider inspection can observe a clean exit, or a provider worker that is
// already gone, before the listener reports the job's completion. Record the
// verified job outcome without modifying the cleanup state or outcome.
func (s *Service) recordScaleCompletionAfterProviderExit(r *http.Request, wk *core.Worker, in scaleEventRequest, state string) (bool, error) {
	if (state != "completed" && state != "canceled") || wk.JobResult != "" {
		return false, nil
	}
	switch wk.State {
	case core.WorkerFailed, core.WorkerCleanupPending, core.WorkerDeleting, core.WorkerDeleted:
	default:
		return false, nil
	}
	if !providerAbsenceOutcomeRecoverable(*wk, in) {
		return false, nil
	}
	before := *wk
	copyScaleEventJob(wk, in)
	wk.JobResult = firstNonEmpty(wk.JobResult, state)
	if wk.CompletedAt.IsZero() {
		wk.CompletedAt = time.Now().UTC()
	}
	if wk.State == core.WorkerFailed {
		wk.State = core.WorkerCompleted
	}
	if providerAbsenceFailure(wk.FailureReason) {
		wk.FailureReason, wk.FailedAt = "", time.Time{}
	}
	if err := s.persistScaleEventWorker(r, before, wk); err != nil {
		return true, err
	}
	if wk.State == core.WorkerCompleted {
		if err := s.enqueueTerminalCleanup(r.Context(), wk); err != nil {
			return true, err
		}
	}
	s.auditScaleEvent(r, wk.ID, in, scaleEventOutcomeRecovered)
	return true, nil
}

func (s *Service) applyScaleEvent(r *http.Request, wk *core.Worker, in scaleEventRequest, state string) (int, error) {
	before := *wk
	copyScaleEventJob(wk, in)
	if err := applyScaleEventState(wk, in, state); err != nil {
		return 409, err
	}
	if err := s.persistScaleEventWorker(r, before, wk); err != nil {
		return 500, err
	}
	if s.Metrics != nil && (state == "started" || state == "busy") && before.State != core.WorkerBusy && before.StartedAt.IsZero() &&
		!wk.QueuedAt.IsZero() && !wk.StartedAt.IsZero() && !wk.StartedAt.Before(wk.QueuedAt) {
		s.Metrics.Queue(wk.PoolID, wk.StartedAt.Sub(wk.QueuedAt))
	}
	if wk.State == core.WorkerCompleted || wk.State == core.WorkerFailed {
		if state != "idle-removed" {
			_ = s.maybeAutoTunePool(r.Context(), wk.PoolID)
		}
		if err := s.enqueueTerminalCleanup(r.Context(), wk); err != nil {
			return 500, err
		}
	}
	s.auditScaleEvent(r, wk.ID, in, "")
	return 0, nil
}

func (s *Service) auditScaleEvent(r *http.Request, workerID string, in scaleEventRequest, class string) {
	detail := strings.ToLower(strings.TrimSpace(in.State))
	if class != "" {
		detail += "; class=" + class
	}
	_ = s.Store.AppendAudit(r.Context(), core.AuditEvent{Actor: actor(r.Context()), Action: "scale_event", ResourceType: "worker", ResourceID: workerID, Result: "ok", SafeDetail: truncate(detail + scaleEventIdentifiers(in))})
}

// Classifications recorded with ignored or recovered listener callbacks. The
// timeline trusts only these allowlisted tokens, never free-form text.
const (
	scaleEventLateDuplicate      = "late-duplicate"
	scaleEventMissingCorrelation = "missing-correlation"
	scaleEventOutcomeRecovered   = "outcome-recovered"
)

func (s *Service) auditIgnoredScaleEvent(r *http.Request, resourceID, detail, class string, in scaleEventRequest) {
	_ = s.Store.AppendAudit(r.Context(), core.AuditEvent{Actor: actor(r.Context()), Action: "scale_event", ResourceType: "worker",
		ResourceID: resourceID, Result: "ignored", SafeDetail: truncate(detail + "; class=" + class + scaleEventIdentifiers(in))})
}

// scaleEventIdentifierPattern bounds identifiers copied into audit details.
var scaleEventIdentifierPattern = githubJobIDPattern

// scaleEventIdentifiers renders the listener's non-secret source identifiers
// as validated key=value pairs. Each value is terminated by ';' so readers can
// match an exact job ID.
func scaleEventIdentifiers(in scaleEventRequest) string {
	var b strings.Builder
	if id := strings.TrimSpace(in.JobID); scaleEventIdentifierPattern.MatchString(id) {
		b.WriteString("; job_id=" + id)
	}
	if in.WorkflowRunID > 0 {
		b.WriteString("; run_id=" + strconv.FormatInt(in.WorkflowRunID, 10))
	}
	if in.RunnerRequestID > 0 {
		b.WriteString("; runner_request_id=" + strconv.FormatInt(in.RunnerRequestID, 10))
	}
	if in.GitHubRunnerID > 0 {
		b.WriteString("; github_runner_id=" + strconv.FormatInt(in.GitHubRunnerID, 10))
	}
	if name := strings.TrimSpace(in.RunnerName); scaleEventIdentifierPattern.MatchString(name) {
		b.WriteString("; runner=" + name)
	}
	if b.Len() == 0 {
		return ""
	}
	return b.String() + ";"
}

// scaleEventJobConflicts reports whether a callback names a job the cleaned-up
// worker never recorded. Such a callback is a missing correlation, not an
// idempotent duplicate of the worker's own terminal event.
func scaleEventJobConflicts(wk core.Worker, in scaleEventRequest) bool {
	jobID := strings.TrimSpace(in.JobID)
	if jobID != "" && jobID != strings.TrimSpace(wk.JobID) {
		return true
	}
	if in.WorkflowRunID > 0 && wk.WorkflowRunID != in.WorkflowRunID {
		return true
	}
	repository := strings.TrimSpace(in.Repository)
	return repository != "" && wk.Repository != "" && !strings.EqualFold(repository, wk.Repository)
}

// startedJobMatches verifies that a terminal callback is for the job the
// worker had already started. Only an exact, previously recorded identity
// qualifies; registration-time evidence is handled separately.
func startedJobMatches(wk core.Worker, in scaleEventRequest) bool {
	if wk.StartedAt.IsZero() || strings.TrimSpace(wk.JobID) == "" || wk.WorkflowRunID <= 0 {
		return false
	}
	if strings.TrimSpace(in.JobID) != strings.TrimSpace(wk.JobID) || in.WorkflowRunID != wk.WorkflowRunID {
		return false
	}
	repository, workflow := strings.TrimSpace(in.Repository), strings.TrimSpace(in.WorkflowRef)
	if repository != "" && wk.Repository != "" && !strings.EqualFold(repository, wk.Repository) {
		return false
	}
	return workflow == "" || wk.WorkflowRef == "" || strings.EqualFold(workflow, strings.TrimSpace(wk.WorkflowRef))
}

// providerAbsenceOutcomeRecoverable reports whether a terminal callback may
// supply the job outcome for a worker whose provider resource ended before the
// listener reported the job.
func providerAbsenceOutcomeRecoverable(wk core.Worker, in scaleEventRequest) bool {
	if startedJobMatches(wk, in) {
		return true
	}
	if createNeverDispatched(wk) || validateRegistrationTerminalEvent(wk, in) != nil {
		return false
	}
	// The host can report any failure before GitHub's started event, which is
	// then ignored (isFirstStartAfterExit). With no recorded job to compare,
	// the verified completion is the only record of the job.
	if wk.JobID == "" && wk.WorkflowRunID == 0 {
		return true
	}
	// A clean exit after registration leaves no failure reason.
	return (wk.FailureReason == "" || wk.FailureReason == providerExitedBeforeRunnable) && !wk.ProviderGoneBeforeCleanup
}

// createNeverDispatched reports whether no host was ever given the worker's
// create command, so its runner cannot have run a job.
func createNeverDispatched(wk core.Worker) bool {
	return wk.FailureReason == admissionAbandonedReason || wk.FailureReason == store.UndeliveredCreateReason
}

// providerAbsenceFailure reports whether a failure reason only records that
// the provider worker ended before the job outcome was known. A recovered job
// outcome supersedes it; any other reason (for example a cleanup error) stays.
func providerAbsenceFailure(reason string) bool {
	return reason == providerExitedBeforeRunnable || reason == providerDisappearedBeforeCleanup || reason == core.HostLostReason
}

func (s *Service) scaleEvent(w http.ResponseWriter, r *http.Request) {
	var in scaleEventRequest
	if !decode(w, r, &in) {
		return
	}
	state := strings.ToLower(strings.TrimSpace(in.State))
	if !validScaleEventState(state) {
		problem(w, 400, errors.New("unsupported scale event state"))
		return
	}
	// Serialize listener and agent callbacks. Recheck the worker if the
	// reconciler changed it between the indexed lookup and the write.
	s.scaleEventMu.Lock()
	defer s.scaleEventMu.Unlock()
	// Bound retries: this holds a process-wide lock, and a writer that keeps
	// changing the row must not pin the callback path indefinitely.
	for attempt := 1; ; attempt++ {
		status, err := s.handleScaleEvent(w, r, in, state)
		if errors.Is(err, errScaleEventWorkerChanged) {
			if attempt < maxScaleEventAttempts && r.Context().Err() == nil {
				continue
			}
			status = 409
		}
		if err != nil {
			problem(w, status, err)
		}
		return
	}
}

const maxScaleEventAttempts = 5

func (s *Service) handleScaleEvent(w http.ResponseWriter, r *http.Request, in scaleEventRequest, state string) (int, error) {
	workers, err := s.scaleEventWorkers(r.Context(), in.PoolID, in.RunnerName)
	if err != nil {
		return 500, err
	}
	wk, cleaned := scaleEventWorkerIdentity(workers, in.PoolID, in.RunnerName)
	if candidate := cmp.Or(wk, cleaned); candidate != nil {
		if err := s.checkOrganizationEvent(r.Context(), *candidate, in, state); err != nil {
			if strings.TrimSpace(in.Repository) == "" {
				return http.StatusForbidden, err
			}
			// GitHub reported a job from a repository this pool must not
			// serve. A 403 would only make the listener redeliver forever and
			// skip cleanup, so record the violation and fail the worker
			// without adopting the event's job identity.
			s.auditIgnoredScaleEvent(r, candidate.ID, "organization allowlist violation: "+err.Error(), scaleEventMissingCorrelation, in)
			if wk == nil {
				writeJSON(w, 200, candidate)
				return 0, nil
			}
			in, state = quarantinedScaleEvent(in), "failed"
		}
		if handled, err := s.recordScaleCompletionAfterProviderExit(r, candidate, in, state); handled {
			if err != nil {
				return 500, err
			}
			writeJSON(w, 200, candidate)
			return 0, nil
		}
	}
	if wk == nil {
		s.respondForMissingScaleEventWorker(w, r, in, state, cleaned)
		return 0, nil
	}
	if handled, err := s.respondForIdleRemovalReplay(w, r, state, wk); handled {
		return 500, err
	}
	if state == "idle-removed" {
		if err := validateIdleRemovalTarget(*wk, in); err != nil {
			return 409, err
		}
	}
	// A late JobStarted callback must not reopen a worker already being removed.
	if isLateStartAfterIdleRemoval(state, *wk) {
		class := scaleEventLateDuplicate
		if strings.TrimSpace(in.JobID) != "" && scaleEventJobConflicts(*wk, in) {
			// The idle worker never ran this job: GitHub assigned it to a runner
			// RunnerHub had already removed.
			class = scaleEventMissingCorrelation
		}
		s.auditIgnoredScaleEvent(r, wk.ID, "late started event after idle scale-down", class, in)
		writeJSON(w, 200, wk)
		return 0, nil
	}
	if isFirstStartAfterExit(state, *wk, in) {
		s.auditIgnoredScaleEvent(r, wk.ID, "started event after the worker exited", scaleEventMissingCorrelation, in)
		writeJSON(w, 200, wk)
		return 0, nil
	}
	if err := validateScaleEventIdentity(*wk, in, state); err != nil {
		return 409, err
	}
	if replay, err := isReplayedScaleEvent(*wk, in, state); err != nil {
		return 409, err
	} else if replay {
		if wk.State == core.WorkerCompleted {
			if err := s.enqueueTerminalCleanup(r.Context(), wk); err != nil {
				return 500, err
			}
		}
		s.auditIgnoredScaleEvent(r, wk.ID, "duplicate "+state+" replay", scaleEventLateDuplicate, in)
		// Preserve the terminal outcome and timestamp on callback replay.
		writeJSON(w, 200, wk)
		return 0, nil
	}
	if status, err := s.applyScaleEvent(r, wk, in, state); err != nil {
		return status, err
	}
	writeJSON(w, 200, wk)
	return 0, nil
}
func (s *Service) enqueueWorker(ctx context.Context, pool core.RunnerPool, runnerName string, githubRunnerID int64, jitConfig, repository, workflow string, requireDemand, warm bool) (core.Worker, error) {
	s.workerScheduleMu.Lock()
	if runnerName != "" {
		previous, lookupErr := s.findScaleWorker(ctx, pool.ID, runnerName)
		if lookupErr == nil {
			s.workerScheduleMu.Unlock()
			if sameScaleWorkerIdentity(previous, pool.ID, runnerName, githubRunnerID, repository, workflow) {
				if scheduler.CountsTowardPoolConcurrency(previous.State) {
					return previous, nil
				}
				return core.Worker{}, fmt.Errorf("scale-set runner admission is terminal (%s) for pool %q runner %q", previous.State, pool.ID, runnerName)
			}
			return core.Worker{}, fmt.Errorf("scale-set runner identity conflict for pool %q runner %q", pool.ID, runnerName)
		}
		if !errors.Is(lookupErr, store.ErrNotFound) {
			s.workerScheduleMu.Unlock()
			return core.Worker{}, fmt.Errorf("lookup prior scale-set admission: %w", lookupErr)
		}
	}
	if err := s.requireAdmissionOpen(ctx); err != nil {
		s.workerScheduleMu.Unlock()
		return core.Worker{}, err
	}
	if err := s.confirmOrganizationPool(ctx, pool); err != nil {
		s.workerScheduleMu.Unlock()
		return core.Worker{}, err
	}
	admissionAt := time.Now()
	var decision scheduler.Decision
	var err error
	if warm {
		decision, err = s.selectWarmHost(ctx, pool, admissionAt)
	} else {
		decision, err = s.selectAdmissionHost(ctx, pool, requireDemand, admissionAt)
	}
	if err != nil {
		s.workerScheduleMu.Unlock()
		return core.Worker{}, err
	}
	id := "worker-" + randomID()
	now := time.Now().UTC()
	aggregateResources := pool.Isolation == core.IsolationContainerDinD && scheduler.HostSupportsAggregateResourceGroups(decision.Host)
	worker := core.Worker{Warm: warm, ID: id, HostID: decision.Host.ID, PoolID: pool.ID, RunnerName: runnerName, GitHubRunnerID: githubRunnerID, State: core.WorkerProvisioning, ProviderID: decision.Host.Provider, Isolation: pool.Isolation, Scope: pool.Scope, Labels: pool.Labels, Resources: pool.Resources, AggregateResources: aggregateResources, Image: pool.Image, EgressPolicy: pool.EgressPolicy, EgressAllow: pool.EgressAllow, Repository: repository, WorkflowRef: workflow, CreatedAt: now, UpdatedAt: now}
	spec := provider.NewWorkerSpec(pool, worker, jitConfig)
	spec.CPUWeight = scheduler.WorkerCPUWeight(decision, pool)
	if err := s.Hub.EnqueueWorkerCreate(ctx, worker, spec); err != nil {
		s.workerScheduleMu.Unlock()
		return core.Worker{}, err
	}
	s.advanceAdmissionTurn(pool.ID, time.Now())
	s.workerScheduleMu.Unlock()
	if s.Metrics != nil {
		s.Metrics.RunnerRequested()
	}
	return worker, nil
}
func (s *Service) repositories(w http.ResponseWriter, r *http.Request) {
	if s.Catalog == nil {
		problem(w, 503, errors.New("github catalog is not configured"))
		return
	}
	owner := r.URL.Query().Get("owner")
	repo := r.URL.Query().Get("repo")
	kind := core.ScopeOrganization
	if repo != "" {
		kind = core.ScopeRepository
	}
	v, err := s.Catalog.ListRepositories(r.Context(), core.GitHubScope{Kind: kind, Owner: owner, Repository: repo})
	if err != nil {
		problem(w, 502, err)
		return
	}
	writeJSON(w, 200, v)
}

// Confirm the snapshot after GitHub preflight. For a worker reservation the
// caller holds workerScheduleMu through dispatch, shared with saveOrganizationPool.
func (s *Service) confirmOrganizationPool(ctx context.Context, pool core.RunnerPool) error {
	if pool.Scope.Kind != core.ScopeOrganization {
		return nil
	}
	current, err := s.Store.GetPool(ctx, pool.ID)
	if err != nil || current.ScaleSetDisabled || !reflect.DeepEqual(current, pool) {
		return errors.New("organization pool changed or was disabled during admission")
	}
	return nil
}

// GitHub can first identify a shared runner's repository at job start or
// completion. Once recorded, keep it immutable even as the pool drains.
func (s *Service) checkOrganizationEvent(ctx context.Context, wk core.Worker, in scaleEventRequest, state string) error {
	if wk.Scope.Kind != core.ScopeOrganization {
		return nil
	}
	if in.Repository == "" && (state == "idle-removed" || state == "failed") {
		return nil
	}
	repo := firstNonEmpty(in.Repository, wk.Repository)
	owner, name, _ := strings.Cut(repo, "/")
	if !strings.EqualFold(wk.Scope.Owner, owner) || name == "" || strings.Contains(name, "/") {
		return errors.New("scale event requires an organization repository")
	}
	if wk.Repository != "" {
		if !strings.EqualFold(wk.Repository, repo) {
			return errors.New("scale event repository does not match the worker")
		}
		return nil
	}
	pool, err := s.Store.GetPool(ctx, wk.PoolID)
	if err != nil || pool.Scope.Kind != core.ScopeOrganization || !strings.EqualFold(pool.Scope.Owner, owner) ||
		!slices.ContainsFunc(pool.AllowedRepositories, func(r string) bool { return strings.EqualFold(r, repo) }) {
		return errors.New("scale event repository is outside the organization pool allowlist")
	}
	return nil
}

// quarantinedScaleEvent keeps only the runner identity of an organization
// event that failed the repository allowlist, so it cannot assign the job.
func quarantinedScaleEvent(in scaleEventRequest) scaleEventRequest {
	return scaleEventRequest{
		PoolID: in.PoolID, RunnerName: in.RunnerName, State: "failed",
		Detail: "scale event repository is outside the organization pool allowlist",
	}
}
