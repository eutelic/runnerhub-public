package api

import (
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/store"
)

var gitHubOwnerPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]{0,38}$`)
var gitHubRepoPattern = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,100}$`)

func validQueueRepository(owner, repo string) bool {
	return gitHubOwnerPattern.MatchString(owner) && gitHubRepoPattern.MatchString(repo) && repo != "." && repo != ".."
}

type mcpWorkerEvent struct {
	Event string    `json:"event"`
	At    time.Time `json:"at"`
	// Estimated marks a job start that RunnerHub worked out.
	Estimated bool `json:"estimated,omitempty"`
}

type mcpWorkerResponse struct {
	core.Worker
	Events              []mcpWorkerEvent `json:"events"`
	RunURL              string           `json:"runUrl,omitempty"`
	JobURL              string           `json:"jobUrl,omitempty"`
	StartupEvidence     []string         `json:"startupEvidence,omitempty"`
	DiagnosticsRetained bool             `json:"diagnosticsRetained"`
	// JobDiagnostics is present only for operators and administrators.
	JobDiagnostics *core.JobDiagnostics `json:"jobDiagnostics,omitempty"`
}

func (s *Service) mcpWorker(w http.ResponseWriter, r *http.Request) {
	worker, err := s.Store.GetWorker(r.Context(), r.PathValue("id"))
	if errors.Is(err, store.ErrNotFound) {
		problem(w, http.StatusNotFound, errors.New("worker not found"))
		return
	}
	if err != nil {
		problem(w, http.StatusInternalServerError, errors.New("could not read worker"))
		return
	}
	result := mcpWorkerResponse{
		Worker: worker, DiagnosticsRetained: worker.ProviderDiagnostics != "",
		StartupEvidence: workerStartupEvidence(worker),
		JobDiagnostics:  visibleJobDiagnostics(r.Context(), worker),
	}
	clearMCPWorkerDetails(&result.Worker)
	result.FailureReason = startupFailureReason(worker)
	for _, event := range []mcpWorkerEvent{
		{Event: "created", At: worker.CreatedAt}, {Event: "queued", At: worker.QueuedAt}, {Event: "acquired", At: worker.AcquiredAt},
		{Event: "registration_started", At: worker.RegistrationStartedAt}, {Event: "registered", At: worker.RegisteredAt},
		{Event: "job_started", At: worker.StartedAt, Estimated: worker.StartedAtEstimated}, {Event: "job_completed", At: worker.CompletedAt},
		{Event: "failed", At: worker.FailedAt},
	} {
		if !event.At.IsZero() {
			result.Events = append(result.Events, event)
		}
	}
	slices.SortStableFunc(result.Events, func(a, b mcpWorkerEvent) int { return a.At.Compare(b.At) })
	owner, repo, _ := strings.Cut(worker.Repository, "/")
	if repo == "" && worker.Scope.Kind == core.ScopeRepository {
		owner, repo = worker.Scope.Owner, worker.Scope.Repository
	}
	if validQueueRepository(owner, repo) && worker.WorkflowRunID > 0 {
		result.RunURL = fmt.Sprintf("https://github.com/%s/%s/actions/runs/%d", owner, repo, worker.WorkflowRunID)
		if job, err := strconv.ParseInt(worker.JobID, 10, 64); err == nil && job > 0 {
			result.JobURL = fmt.Sprintf("%s/job/%d", result.RunURL, job)
		}
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, result)
}

// Older records can hold raw Docker output. Only expose the same fixed
// reasons as new worker records, and only before registration or a job.
func startupFailureReason(w core.Worker) string {
	if !w.RegisteredAt.IsZero() || w.RegistrationObserved || w.JobStarted() || w.JobResult != "" {
		return ""
	}
	return strings.TrimSuffix(formatAgentFailure(w.FailureReason, false), agentFailureLogged)
}

func clearMCPWorkerDetails(worker *core.Worker) {
	worker.ProviderDiagnostics = ""
	worker.ProviderHandle = ""
	worker.FailureReason = ""
}

// startupSignals match raw output, which diagnostics and older records hold,
// and the reasons in agentFailureReasons that replace it.
var startupSignals = []struct {
	pattern  *regexp.Regexp
	evidence string
}{
	{regexp.MustCompile(`image pull|pull access denied|failed to pull|manifest unknown|toomanyrequests|the runner image was not found|refused the runner image|could not pull the runner image|image registry is rate limiting|image registry is unavailable|image registry took too long|could not reach the image registry`), "Startup evidence mentions an image pull."},
	{regexp.MustCompile(`permission denied|operation not permitted|lacks a permission|refused the runner image|is executable`), "Startup evidence includes a permission denial."},
	{regexp.MustCompile(`registration`), "Startup evidence mentions runner registration."},
	{regexp.MustCompile(`deadline exceeded|i/o timeout|took too long`), "Startup evidence includes a timeout."},
	{regexp.MustCompile(`no space left on device|disk quota exceeded|not enough free disk space|disk is full|disk quota on the host is used up`), "Startup evidence indicates exhausted storage."},
	{regexp.MustCompile(`cgroup`), "Startup evidence mentions cgroups."},
	{regexp.MustCompile(`\bdind\b|docker-in-docker`), "Startup evidence mentions Docker-in-Docker."},
}

// Derive fixed categories from retained startup evidence without returning raw
// provider text, which may contain credentials or workflow output.
func workerStartupEvidence(worker core.Worker) []string {
	var signals []string
	if worker.ProviderOOMKilled {
		signals = append(signals, "Provider reported an out-of-memory kill.")
	}
	if worker.RefusedRunnerVersion != "" {
		signals = append(signals, "GitHub refused runner version "+worker.RefusedRunnerVersion+" because it is too old; update the pool's runner image.")
	}
	text := strings.ToLower(worker.ProviderDiagnostics + "\n" + worker.FailureReason)
	for _, signal := range startupSignals {
		if signal.pattern.MatchString(text) {
			signals = append(signals, signal.evidence)
		}
	}
	return signals
}
