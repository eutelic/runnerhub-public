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
	for _, event := range []mcpWorkerEvent{
		{"created", worker.CreatedAt}, {"queued", worker.QueuedAt}, {"acquired", worker.AcquiredAt}, {"registration_started", worker.RegistrationStartedAt},
		{"registered", worker.RegisteredAt}, {"job_started", worker.StartedAt}, {"job_completed", worker.CompletedAt},
		{"failed", worker.FailedAt},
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

func clearMCPWorkerDetails(worker *core.Worker) {
	worker.ProviderDiagnostics = ""
	worker.ProviderHandle = ""
	worker.FailureReason = ""
}

// Derive fixed categories from retained startup evidence without returning raw
// provider text, which may contain credentials or workflow output.
func workerStartupEvidence(worker core.Worker) []string {
	var signals []string
	if worker.ProviderOOMKilled {
		signals = append(signals, "Provider reported an out-of-memory kill.")
	}
	text := strings.ToLower(worker.ProviderDiagnostics + "\n" + worker.FailureReason)
	for _, signal := range []struct{ marker, evidence string }{
		{"image pull", "Startup evidence mentions an image pull."},
		{"permission denied", "Startup evidence includes a permission denial."},
		{"registration", "Startup evidence mentions runner registration."},
		{"context deadline exceeded", "Startup evidence includes a timeout."},
		{"no space left on device", "Startup evidence indicates exhausted storage."},
		{"cgroup", "Startup evidence mentions cgroups."},
		{"dind", "Startup evidence mentions Docker-in-Docker."},
	} {
		if strings.Contains(text, signal.marker) {
			signals = append(signals, signal.evidence)
		}
	}
	return signals
}
