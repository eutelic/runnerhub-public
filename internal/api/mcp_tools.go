package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/eutelic/runnerhub/internal/agent"
	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/fleet"
	"github.com/eutelic/runnerhub/internal/githubrunner"
	"github.com/eutelic/runnerhub/internal/publicerr"
	"github.com/eutelic/runnerhub/internal/scheduler"
	"github.com/eutelic/runnerhub/internal/store"
)

var (
	mcpAuthorizationPattern = regexp.MustCompile(`(?i)(authorization\s*:\s*(?:bearer|token|basic)\s+)\S+`)
	mcpBearerPattern        = regexp.MustCompile(`(?i)(bearer\s+)[^\s"']+`)
	mcpCredentialPattern    = regexp.MustCompile(`(?i)((?:token|secret|password|jitconfig|api[_-]?key)\s*[:=]\s*)\S+`)
	mcpGitHubTokenPattern   = regexp.MustCompile(`(?i)(github_pat_|gh[pousr]_)[A-Za-z0-9_]{12,}`)
	mcpVercelTokenPattern   = regexp.MustCompile(`(?i)(vcp_)[A-Za-z0-9_-]{12,}`)
	mcpJWTPattern           = regexp.MustCompile(`\beyJ[A-Za-z0-9_-]{20,}\.[A-Za-z0-9_-]{20,}\.[A-Za-z0-9_-]{10,}\b`)
	mcpLongTokenPattern     = regexp.MustCompile(`[A-Za-z0-9_-]{96,}`)
)

type mcpGitHubPoolMapping struct {
	PoolID         string                     `json:"poolId"`
	PoolName       string                     `json:"poolName,omitempty"`
	Scope          core.GitHubScope           `json:"scope"`
	InstallationID int64                      `json:"installationId,omitempty"`
	MappingStatus  string                     `json:"mappingStatus"`
	AccessStatus   string                     `json:"accessStatus"`
	Error          *githubrunner.QueueFailure `json:"error,omitempty"`
}

type mcpGitHubRepositoryAccess struct {
	Repository  string                     `json:"repository"`
	ObservedAt  time.Time                  `json:"observedAt"`
	ActionsRead string                     `json:"actionsRead"`
	Pools       []mcpGitHubPoolMapping     `json:"pools"`
	Error       *githubrunner.QueueFailure `json:"error,omitempty"`
}

type mcpGitHubAccessResponse struct {
	ObservedAt   time.Time                   `json:"observedAt"`
	Repositories []mcpGitHubRepositoryAccess `json:"repositories"`
	TotalRepos   int                         `json:"totalRepos"`
	Complete     bool                        `json:"complete"`
	NextCursor   string                      `json:"nextCursor,omitempty"`
	Limitations  []string                    `json:"limitations"`
}

func (s *Service) mcpGitHubAccess(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	r = r.WithContext(ctx)
	pools, err := s.Store.ListPools(r.Context())
	if err != nil {
		problem(w, http.StatusInternalServerError, errors.New("could not list configured GitHub repositories"))
		return
	}
	repoPools := queueRepositoryPools(pools)
	selected, total, next, status := selectQueueRepositories(repoPools, r.URL.Query().Get("repository"), r.URL.Query().Get("cursor"))
	if status != 0 {
		problem(w, status, errors.New("select a configured RunnerHub repository or continue using the returned cursor"))
		return
	}
	checker, canCheckInstallation := s.GitHub.(githubrunner.InstallationActionsReadBackend)
	if len(selected) > 0 && !canCheckInstallation {
		problem(w, http.StatusServiceUnavailable, errors.New("RunnerHub GitHub Actions access checks are unavailable"))
		return
	}

	response := mcpGitHubAccessResponse{
		Repositories: make([]mcpGitHubRepositoryAccess, len(selected)), TotalRepos: total, NextCursor: next,
		Limitations: []string{
			"Actions:read is checked against each pool's configured installation.",
			"A successful check confirms repository Actions API access; it does not validate workflow allowlists or GitHub runner-group assignment rules.",
		},
	}
	var wg sync.WaitGroup
	for i, repo := range selected {
		wg.Add(1)
		go func(index int, repository string) {
			defer wg.Done()
			response.Repositories[index] = checkMCPGitHubRepository(r.Context(), checker, repository, repoPools[repository])
		}(i, repo)
	}
	wg.Wait()
	response.ObservedAt = time.Now().UTC()
	response.Complete = next == ""
	for _, repository := range response.Repositories {
		if repository.ActionsRead != "available" {
			response.Complete = false
		}
		for _, pool := range repository.Pools {
			if pool.AccessStatus != "verified" {
				response.Complete = false
			}
		}
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, response)
}

func checkMCPGitHubRepository(ctx context.Context, checker githubrunner.InstallationActionsReadBackend, name string, pools []core.RunnerPool) mcpGitHubRepositoryAccess {
	owner, repo, _ := strings.Cut(name, "/")
	scope := core.GitHubScope{Kind: core.ScopeRepository, Owner: owner, Repository: repo}
	result := mcpGitHubRepositoryAccess{Repository: name, ObservedAt: time.Now().UTC(), ActionsRead: "unavailable", Pools: make([]mcpGitHubPoolMapping, 0, len(pools))}
	verifiedPools := 0
	checks := map[int64]*githubrunner.QueueFailure{}
	for _, pool := range pools {
		item := mcpGitHubPoolMapping{PoolID: pool.ID, PoolName: safeMCPText(pool.Name, 100), Scope: pool.Scope, InstallationID: pool.GitHubInstallationID, MappingStatus: "configured", AccessStatus: "not-verified"}
		if pool.GitHubInstallationID <= 0 {
			item.MappingStatus = "missing"
			item.AccessStatus = "not-configured"
			item.Error = &githubrunner.QueueFailure{Code: "github-installation-missing", Message: "Configure the GitHub App installation for this RunnerHub pool."}
		} else {
			failure, checked := checks[pool.GitHubInstallationID]
			if !checked {
				if err := checker.CheckInstallationActionsRead(ctx, scope, pool.GitHubInstallationID); err != nil {
					failure = safeQueueFailure(err)
				}
				checks[pool.GitHubInstallationID] = failure
			}
			if failure != nil {
				item.AccessStatus = "denied"
				item.Error = failure
			} else {
				item.AccessStatus = "verified"
				verifiedPools++
			}
		}
		result.Pools = append(result.Pools, item)
	}
	sort.Slice(result.Pools, func(i, j int) bool { return result.Pools[i].PoolID < result.Pools[j].PoolID })
	switch {
	case verifiedPools > 0 && verifiedPools == len(pools):
		result.ActionsRead = "available"
	case verifiedPools > 0:
		result.ActionsRead = "partial"
	default:
		result.Error = &githubrunner.QueueFailure{Code: "github-access-unavailable", Message: "No configured pool installation verified Actions:read for this repository."}
	}
	return result
}

func safeQueueFailure(err error) *githubrunner.QueueFailure {
	var failure *githubrunner.QueueFailure
	if errors.As(err, &failure) {
		return &githubrunner.QueueFailure{
			Code: safeMCPText(failure.Code, 80), Message: safeMCPText(failure.Message, 300), RetryAt: failure.RetryAt,
		}
	}
	return &githubrunner.QueueFailure{Code: "github-access-unavailable", Message: "Could not verify this GitHub App installation's Actions access."}
}

type mcpJobStep struct {
	Number     int    `json:"number,omitempty"`
	Name       string `json:"name,omitempty"`
	Status     string `json:"status,omitempty"`
	Conclusion string `json:"conclusion,omitempty"`
}

type mcpJobDiagnosticsResponse struct {
	WorkerID            string           `json:"workerId"`
	WorkerState         core.WorkerState `json:"workerState"`
	PoolID              string           `json:"poolId"`
	HostID              string           `json:"hostId"`
	Repository          string           `json:"repository,omitempty"`
	WorkflowRunID       int64            `json:"workflowRunId,omitempty"`
	WorkflowRunAttempt  int              `json:"workflowRunAttempt,omitempty"`
	JobID               string           `json:"jobId,omitempty"`
	RunURL              string           `json:"runUrl,omitempty"`
	JobURL              string           `json:"jobUrl,omitempty"`
	CreatedAt           time.Time        `json:"createdAt,omitzero"`
	QueuedAt            time.Time        `json:"queuedAt,omitzero"`
	StartedAt           time.Time        `json:"startedAt,omitzero"`
	StartedAtEstimated  bool             `json:"startedAtEstimated,omitempty"`
	CompletedAt         time.Time        `json:"completedAt,omitzero"`
	FailedAt            time.Time        `json:"failedAt,omitzero"`
	ProviderExitCode    *int             `json:"providerExitCode,omitempty"`
	ProviderOOMKilled   bool             `json:"providerOomKilled,omitempty"`
	StartupEvidence     []string         `json:"startupEvidence,omitempty"`
	DiagnosticExcerpt   string           `json:"diagnosticExcerpt,omitempty"`
	DiagnosticsRetained bool             `json:"diagnosticsRetained"`
	GitHubStatus        string           `json:"githubStatus"`
	GitHubConclusion    string           `json:"githubConclusion,omitempty"`
	FailedSteps         []mcpJobStep     `json:"failedSteps,omitempty"`
	Steps               []mcpJobStep     `json:"steps,omitempty"`
	Limitations         []string         `json:"limitations"`
}

func (s *Service) mcpJobDiagnostics(w http.ResponseWriter, r *http.Request) {
	worker, err := s.Store.GetWorker(r.Context(), r.PathValue("id"))
	if errors.Is(err, store.ErrNotFound) {
		problem(w, http.StatusNotFound, errors.New("worker not found"))
		return
	}
	if err != nil {
		problem(w, http.StatusInternalServerError, errors.New("could not read worker"))
		return
	}
	repository := worker.Repository
	if repository == "" && worker.Scope.Kind == core.ScopeRepository {
		repository = worker.Scope.Owner + "/" + worker.Scope.Repository
	}
	jobWorker := worker
	if jobWorker.Scope.Kind != core.ScopeRepository {
		owner, repo, ok := strings.Cut(repository, "/")
		if ok && validQueueRepository(owner, repo) {
			jobWorker.Scope = core.GitHubScope{Kind: core.ScopeRepository, Owner: owner, Repository: repo}
		}
	}
	result := mcpJobDiagnosticsResponse{
		WorkerID: worker.ID, WorkerState: worker.State, PoolID: worker.PoolID, HostID: worker.HostID,
		Repository: safeMCPText(repository, 200), WorkflowRunID: worker.WorkflowRunID,
		WorkflowRunAttempt: worker.WorkflowRunAttempt, JobID: safeMCPText(worker.JobID, 64),
		CreatedAt: worker.CreatedAt, QueuedAt: worker.QueuedAt, StartedAt: worker.StartedAt, StartedAtEstimated: worker.StartedAtEstimated,
		CompletedAt: worker.CompletedAt, FailedAt: worker.FailedAt,
		ProviderExitCode: worker.ProviderExitCode, ProviderOOMKilled: worker.ProviderOOMKilled,
		StartupEvidence: workerStartupEvidence(worker), DiagnosticExcerpt: workerDiagnosticExcerpt(worker),
		DiagnosticsRetained: worker.ProviderDiagnostics != "",
		GitHubStatus:        "not-available",
		Limitations: []string{
			"GitHub returns job and step metadata only; workflow log bodies are not fetched because they can contain secrets.",
			"RunnerHub retains provider diagnostics only for pre-job startup failures and returns fixed signal categories instead of raw output.",
		},
	}
	if validQueueRepository(jobWorker.Scope.Owner, jobWorker.Scope.Repository) && worker.WorkflowRunID > 0 {
		result.RunURL = fmt.Sprintf("https://github.com/%s/%s/actions/runs/%d", jobWorker.Scope.Owner, jobWorker.Scope.Repository, worker.WorkflowRunID)
		if id, parseErr := strconv.ParseInt(worker.RESTJobID(), 10, 64); parseErr == nil && id > 0 {
			result.JobURL = fmt.Sprintf("%s/job/%d", result.RunURL, id)
		}
	}
	jobs, readErr := githubrunner.AssignedWorkflowJobs(r.Context(), s.GitHub, jobWorker)
	if readErr != nil {
		if worker.WorkflowRunID > 0 && jobWorker.Scope.Kind == core.ScopeRepository {
			result.GitHubStatus = "unavailable"
		}
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, http.StatusOK, result)
		return
	}
	job, ok := githubrunner.MatchWorkerJob(worker, jobs)
	if !ok {
		result.GitHubStatus = "job-not-found"
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, http.StatusOK, result)
		return
	}
	if result.RunURL != "" && job.ID > 0 {
		result.JobURL = fmt.Sprintf("%s/job/%d", result.RunURL, job.ID)
	}
	result.GitHubStatus = safeMCPText(job.Status, 40)
	result.GitHubConclusion = safeMCPText(job.Conclusion, 40)
	for _, step := range job.Steps {
		item := mcpJobStep{Number: step.Number, Name: safeMCPText(step.Name, 200), Status: safeMCPText(step.Status, 40), Conclusion: safeMCPText(step.Conclusion, 40)}
		if len(result.Steps) < 30 {
			result.Steps = append(result.Steps, item)
		}
		if strings.EqualFold(step.Conclusion, "failure") && len(result.FailedSteps) < 20 {
			result.FailedSteps = append(result.FailedSteps, item)
		}
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, result)
}

type mcpHostWorkerEvidence struct {
	WorkerID            string           `json:"workerId"`
	State               core.WorkerState `json:"state"`
	PoolID              string           `json:"poolId"`
	Repository          string           `json:"repository,omitempty"`
	CreatedAt           time.Time        `json:"createdAt,omitzero"`
	FailedAt            time.Time        `json:"failedAt,omitzero"`
	StartedAt           time.Time        `json:"startedAt,omitzero"`
	StartedAtEstimated  bool             `json:"startedAtEstimated,omitempty"`
	OOMKilled           bool             `json:"oomKilled,omitempty"`
	ExitCode            *int             `json:"exitCode,omitempty"`
	DiagnosticsRetained bool             `json:"diagnosticsRetained"`
	StartupEvidence     []string         `json:"startupEvidence,omitempty"`
}

type mcpHostPoolFit struct {
	PoolID    string             `json:"poolId"`
	PoolName  string             `json:"poolName"`
	Labels    []string           `json:"labels"`
	Isolation core.IsolationMode `json:"isolation"`
	Eligible  bool               `json:"eligible"`
	Reason    string             `json:"reason,omitempty"`
}

type mcpHostDiagnosticsResponse struct {
	ObservedAt    time.Time                    `json:"observedAt"`
	Host          core.Host                    `json:"host"`
	Accounting    scheduler.HostAccounting     `json:"accounting"`
	PoolFit       []mcpHostPoolFit             `json:"poolFit"`
	RecentWorkers []mcpHostWorkerEvidence      `json:"recentWorkers"`
	LiveStatus    string                       `json:"liveStatus"`
	LiveProbe     *agent.HostDiagnosticsResult `json:"liveProbe,omitempty"`
	LiveError     string                       `json:"liveError,omitempty"`
	Limitations   []string                     `json:"limitations"`
}

func (s *Service) mcpHostDiagnostics(w http.ResponseWriter, r *http.Request) {
	hostID := r.PathValue("id")
	hosts, workers, err := s.Store.PlacementSnapshot(r.Context())
	if err != nil {
		problem(w, http.StatusInternalServerError, errors.New("could not read host capacity"))
		return
	}
	now := time.Now().UTC()
	hosts = scheduler.HostsWithFreshCapacity(hosts, now)
	index := slices.IndexFunc(hosts, func(h core.Host) bool { return h.ID == hostID })
	if index < 0 {
		problem(w, http.StatusNotFound, errors.New("host not found"))
		return
	}
	host := hosts[index]
	pools, err := s.Store.ListPools(r.Context())
	if err != nil {
		problem(w, http.StatusInternalServerError, errors.New("could not read pool configuration"))
		return
	}
	accounting := scheduler.SummarizeHosts(hosts, workers)[hostID]
	fit := make([]mcpHostPoolFit, 0, len(pools))
	for _, pool := range pools {
		reason := ""
		if host.LastSeenAt.IsZero() || now.Sub(host.LastSeenAt) >= time.Minute {
			reason = "stale host heartbeat"
		} else {
			reason = accounting.RejectionReason(host, pool)
		}
		fit = append(fit, mcpHostPoolFit{PoolID: pool.ID, PoolName: safeMCPText(pool.Name, 100), Labels: append([]string(nil), pool.Labels...), Isolation: pool.Isolation, Eligible: reason == "", Reason: reason})
	}
	sort.Slice(fit, func(i, j int) bool { return fit[i].PoolID < fit[j].PoolID })
	// The placement snapshot omits deleted workers; history keeps them so
	// retained failure, OOM and startup evidence stays visible.
	history, err := s.listHostHistory(r.Context(), hostID)
	if err != nil {
		problem(w, http.StatusInternalServerError, errors.New("could not read host worker history"))
		return
	}
	hostWorkers := make([]core.Worker, 0)
	for _, worker := range history {
		if worker.HostID == hostID {
			hostWorkers = append(hostWorkers, worker)
		}
	}
	sort.Slice(hostWorkers, func(i, j int) bool {
		return mcpWorkerHistoryTime(hostWorkers[i]).After(mcpWorkerHistoryTime(hostWorkers[j]))
	})
	if len(hostWorkers) > 10 {
		hostWorkers = hostWorkers[:10]
	}
	recent := make([]mcpHostWorkerEvidence, 0, len(hostWorkers))
	for _, worker := range hostWorkers {
		repository := worker.Repository
		if repository == "" && worker.Scope.Kind == core.ScopeRepository {
			repository = worker.Scope.Owner + "/" + worker.Scope.Repository
		}
		recent = append(recent, mcpHostWorkerEvidence{
			WorkerID: worker.ID, State: worker.State, PoolID: worker.PoolID, Repository: safeMCPText(repository, 200),
			CreatedAt: worker.CreatedAt, FailedAt: worker.FailedAt, StartedAt: worker.StartedAt, StartedAtEstimated: worker.StartedAtEstimated,
			OOMKilled: worker.ProviderOOMKilled, ExitCode: worker.ProviderExitCode,
			DiagnosticsRetained: worker.ProviderDiagnostics != "", StartupEvidence: workerStartupEvidence(worker),
		})
	}
	response := mcpHostDiagnosticsResponse{
		ObservedAt: now, Host: host, Accounting: accounting, PoolFit: fit, RecentWorkers: recent,
		Limitations: []string{
			"The live probe reports provider capabilities and tests TCP reachability to fixed GitHub API, GitHub web, and GHCR endpoints.",
			"The agent accepts no shell command, image, path, hostname, or port from the MCP caller.",
		},
	}
	probeCtx, cancel := context.WithTimeout(r.Context(), 17*time.Second)
	defer cancel()
	if probe, err := s.requestHostDiagnostics(probeCtx, host); err == nil {
		response.LiveStatus = "available"
		response.LiveProbe = &probe
	} else {
		response.LiveStatus = "unavailable"
		response.LiveError = safeMCPText(publicerr.Reason("host diagnostics for "+host.ID, err), 200)
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, response)
}

type mcpPoolHostValidation struct {
	HostID             string                       `json:"hostId"`
	HostName           string                       `json:"hostName"`
	State              core.HostState               `json:"state"`
	LastSeenAt         time.Time                    `json:"lastSeenAt,omitzero"`
	Capacity           core.Resources               `json:"capacity"`
	Reserved           core.Resources               `json:"reserved"`
	EffectiveCPUMillis int64                        `json:"effectiveCpuMillis"`
	CPUOvercommitState scheduler.CPUOvercommitState `json:"cpuOvercommitState"`
	Eligible           bool                         `json:"eligible"`
	Reason             string                       `json:"reason,omitempty"`
}

type mcpPoolValidationResponse struct {
	ObservedAt            time.Time               `json:"observedAt"`
	Pool                  core.RunnerPool         `json:"pool"`
	ConfigurationValid    bool                    `json:"configurationValid"`
	ConfigurationError    string                  `json:"configurationError,omitempty"`
	Health                fleet.Health            `json:"health"`
	RequestedCapabilities []string                `json:"requestedCapabilities,omitempty"`
	HostCompatibility     []mcpPoolHostValidation `json:"hostCompatibility"`
	Limitations           []string                `json:"limitations"`
}

var knownMCPPoolCapabilities = map[string]struct{}{
	"docker": {}, "dind": {}, "gpu": {}, "kvm": {}, "microvm": {},
}

func (s *Service) mcpValidatePool(w http.ResponseWriter, r *http.Request) {
	poolID := r.PathValue("id")
	pools, err := s.Store.ListPools(r.Context())
	if err != nil {
		problem(w, http.StatusInternalServerError, errors.New("could not read pool configuration"))
		return
	}
	var pool core.RunnerPool
	for _, candidate := range pools {
		if candidate.ID == poolID {
			pool = candidate
			break
		}
	}
	if pool.ID == "" {
		problem(w, http.StatusNotFound, errors.New("pool not found"))
		return
	}
	requested := make([]string, 0)
	seen := map[string]bool{}
	for _, raw := range r.URL.Query()["capability"] {
		capability := strings.ToLower(strings.TrimSpace(raw))
		if _, ok := knownMCPPoolCapabilities[capability]; !ok {
			problem(w, http.StatusBadRequest, errors.New("capability must be one of docker, dind, gpu, kvm, or microvm"))
			return
		}
		if !seen[capability] {
			requested = append(requested, capability)
			seen[capability] = true
		}
	}
	if len(requested) > 10 {
		problem(w, http.StatusBadRequest, errors.New("at most 10 required capabilities may be requested"))
		return
	}
	sort.Strings(requested)
	hosts, workers, err := s.Store.PlacementSnapshot(r.Context())
	if err != nil {
		problem(w, http.StatusInternalServerError, errors.New("could not read host capacity"))
		return
	}
	configErr := core.ValidateRunnerPoolUpdate(pool, pool)
	now := time.Now().UTC()
	health := fleet.PoolHealth(pool, hosts, workers, now)
	refusals, err := s.runnerRefusals(r.Context(), now)
	if err != nil {
		problem(w, http.StatusInternalServerError, errors.New("could not read recent workers"))
		return
	}
	applyRunnerRefusal(pool, refusals, &health, nil, now)
	hosts = scheduler.HostsWithFreshCapacity(hosts, now)
	accounting := scheduler.SummarizeHosts(hosts, workers)
	compatibility := make([]mcpPoolHostValidation, 0, len(hosts))
	for _, host := range hosts {
		hostAccounting := accounting[host.ID]
		item := mcpPoolHostValidation{
			HostID: host.ID, HostName: safeMCPText(host.Name, 100), State: host.State, LastSeenAt: host.LastSeenAt,
			Capacity: hostAccounting.Capacity, Reserved: hostAccounting.Reserved,
			EffectiveCPUMillis: hostAccounting.EffectiveCPUMillis, CPUOvercommitState: hostAccounting.CPUOvercommitState,
		}
		reason := ""
		if configErr != nil {
			reason = "invalid pool configuration"
		} else if host.LastSeenAt.IsZero() || now.Sub(host.LastSeenAt) >= time.Minute {
			reason = "stale host heartbeat"
		} else {
			reason = hostAccounting.RejectionReason(host, pool)
		}
		for _, capability := range requested {
			if capabilityReason := poolHostCapabilityReason(pool, host, capability); capabilityReason != "" {
				if reason != "" {
					reason += "; "
				}
				reason += capabilityReason
			}
		}
		item.Eligible = reason == ""
		item.Reason = reason
		compatibility = append(compatibility, item)
	}
	sort.Slice(compatibility, func(i, j int) bool { return compatibility[i].HostID < compatibility[j].HostID })
	response := mcpPoolValidationResponse{
		ObservedAt: now, Pool: pool, ConfigurationValid: configErr == nil, Health: health,
		RequestedCapabilities: requested, HostCompatibility: compatibility,
		Limitations: []string{
			"Host eligibility is a point-in-time scheduler calculation using current tags, heartbeat, capacity reservations, selectors, isolation, and requested capabilities.",
			"GitHub label matching and workflow permissions are reported from pool configuration; GitHub remains authoritative for job assignment.",
		},
	}
	if configErr != nil {
		response.ConfigurationError = safeMCPText(configErr.Error(), 300)
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, response)
}

func poolHostCapabilityReason(pool core.RunnerPool, host core.Host, capability string) string {
	switch capability {
	case "docker":
		if host.Provider != "docker" || pool.Isolation != core.IsolationContainerDinD {
			return "Docker capability requires a Docker host and container-dind pool isolation"
		}
	case "dind":
		if host.Provider != "docker" || pool.Isolation != core.IsolationContainerDinD {
			return "DinD requires a Docker host and container-dind pool isolation"
		}
	case "gpu":
		if pool.Resources.GPUs <= 0 || host.Capacity.GPUs < pool.Resources.GPUs {
			return "GPU request exceeds pool or host GPU capacity"
		}
	case "kvm":
		if host.SystemTags[core.AndroidEmulatorCapabilityTag] != "true" {
			return "host has no verified KVM capability"
		}
	case "microvm":
		if pool.Isolation != core.IsolationMicroVM || host.Tags["isolation.microvm"] != "true" {
			return "microvm requires microvm pool isolation and host support"
		}
	}
	return ""
}

// mcpHostHistoryWorkers is how many workers, the last ones saved, the ten shown
// are chosen from. Those are ordered by event time, which can be later than the
// save. So a worker with a recent event is missed if 100 others were saved after
// it. Finding it would need another index or reading all of the host's workers.
const mcpHostHistoryWorkers = 100

func (s *Service) listHostHistory(ctx context.Context, hostID string) ([]core.Worker, error) {
	if indexed, ok := s.Store.(store.HostHistoryReader); ok {
		return indexed.ListRecentHostWorkers(ctx, hostID, mcpHostHistoryWorkers)
	}
	// Compatibility for non-SQLite implementations of Store.
	return s.Store.ListWorkers(ctx)
}

func mcpWorkerHistoryTime(worker core.Worker) time.Time {
	latest := time.Time{}
	for _, candidate := range []time.Time{worker.FailedAt, worker.CompletedAt, worker.StartedAt, worker.QueuedAt, worker.UpdatedAt, worker.CreatedAt} {
		if candidate.After(latest) {
			latest = candidate
		}
	}
	return latest
}

func safeMCPText(value string, maxRunes int) string {
	value = publicerr.Redact(strings.TrimSpace(value))
	value = mcpAuthorizationPattern.ReplaceAllString(value, "${1}[redacted]")
	value = mcpBearerPattern.ReplaceAllString(value, "${1}[redacted]")
	value = mcpCredentialPattern.ReplaceAllString(value, "${1}[redacted]")
	value = mcpGitHubTokenPattern.ReplaceAllString(value, "${1}[redacted]")
	value = mcpVercelTokenPattern.ReplaceAllString(value, "${1}[redacted]")
	value = mcpJWTPattern.ReplaceAllString(value, "[redacted-jwt]")
	value = mcpLongTokenPattern.ReplaceAllString(value, "[redacted-long-token]")
	runes := []rune(value)
	if len(runes) > maxRunes {
		return string(runes[:maxRunes]) + "…"
	}
	return value
}

func workerDiagnosticExcerpt(worker core.Worker) string {
	if !worker.StartedAt.IsZero() || strings.TrimSpace(worker.ProviderDiagnostics) == "" {
		return ""
	}
	lines := strings.Split(publicerr.StripColor(strings.ReplaceAll(worker.ProviderDiagnostics, "\x00", "")), "\n")
	started := slices.IndexFunc(lines, func(line string) bool {
		lower := strings.ToLower(line)
		return strings.Contains(lower, "running job:") || strings.Contains(lower, "runner.worker") || strings.Contains(lower, "job execution started")
	})
	if started >= 0 {
		lines = lines[:started]
	}
	// A key has several lines, so redact before splitting, but never past the
	// start of the job: that could hide the line that marks it.
	lines = strings.Split(publicerr.Redact(strings.Join(lines, "\n")), "\n")
	safeLines := make([]string, 0, len(lines)+1)
	for _, line := range lines {
		safeLines = append(safeLines, safeMCPText(publicerr.Mask(line), 250))
	}
	if started >= 0 {
		safeLines = append(safeLines, "[job output omitted]")
	}
	if len(safeLines) > 8 {
		safeLines = safeLines[len(safeLines)-8:]
	}
	return safeMCPText(strings.Join(safeLines, "\n"), 800)
}
