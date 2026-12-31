package api

import (
	"github.com/eutelic/runnerhub/internal/agent"
	"github.com/eutelic/runnerhub/internal/agenthub"
	"github.com/eutelic/runnerhub/internal/alertwebhook"
	"github.com/eutelic/runnerhub/internal/auth"
	cachepkg "github.com/eutelic/runnerhub/internal/cache"
	"github.com/eutelic/runnerhub/internal/cireconcile"
	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/deployer"
	"github.com/eutelic/runnerhub/internal/githubauth"
	"github.com/eutelic/runnerhub/internal/githubrunner"
	"github.com/eutelic/runnerhub/internal/machinebootstrap"
	"github.com/eutelic/runnerhub/internal/mcpaccess"
	"github.com/eutelic/runnerhub/internal/policy"
	"github.com/eutelic/runnerhub/internal/scheduler"
	"github.com/eutelic/runnerhub/internal/store"
	"github.com/eutelic/runnerhub/internal/telemetry"
	"net/http"
	"net/netip"
	"sync"
	"sync/atomic"
	"time"
)

type Service struct {
	Store          store.Store
	GitHub         githubrunner.Backend
	Catalog        githubrunner.Catalog
	GitHubAuth     *githubauth.Manager
	GitHubAppSetup http.Handler
	FirstConnect   FirstConnector // nil unless the dashboard created the GitHub App
	// installationReturned lets the installation recovery skip its cooldown.
	installationReturned atomic.Bool
	Hub                  *agenthub.Hub
	Scheduler            scheduler.Scheduler
	AdmissionFairness    bool
	HistoryRetention     time.Duration // Shown with the worker history. Zero or less means forever.
	admissionIntents     map[string]admissionIntent
	WakeTimeout          time.Duration // zero means core.DefaultWakeTimeout
	AutoWakeCooldown     time.Duration // zero means core.DefaultAutoWakeCooldown
	autoWake             autoWaker
	adaptiveWarm         adaptiveWarm
	idleSleep            idleSleeper
	// MachineFingerprints identify the machine that the control plane runs on,
	// which must stay awake. They are empty if it cannot tell.
	MachineFingerprints []core.MachineFingerprint
	StuckJobMode        string // "off" (or empty), "dry-run" or "retry"; shown in Diagnostics
	InfraRetryMode      string // same values, for jobs lost with their host or worker
	Policy              policy.Engine
	Metrics             *telemetry.Metrics
	EnrollmentToken     string
	// OwnerOnlyEnrollment refuses host enrollment to admins whose role comes
	// from an access grant (RUNNERHUB_HOST_ENROLLMENT=owner).
	OwnerOnlyEnrollment bool
	Auth                *auth.Manager
	MCP                 *mcpaccess.Registry
	// TrustedProxies lists reverse proxies whose X-Forwarded-For header is
	// honored when identifying unauthenticated MCP pairing clients.
	TrustedProxies            []netip.Prefix
	mcpQueue                  mcpQueueCache
	prometheus                prometheusCache
	Cache                     *cachepkg.Store
	Static                    http.Handler
	MachineBootstrap          machinebootstrap.Bootstrapper
	MachineBootstrapURL       string
	MachineAgentImage         string
	AgentUpdateTargetImage    string
	AgentUpdateTargetRevision string
	AgentUpdateHelperImage    string
	AgentUpdateEnabled        bool
	// ControlPlaneRevision is this build's source revision (main.version).
	// The fleet versions view flags agents built from a different revision.
	ControlPlaneRevision string
	DeployerBootstrap    *deployer.BootstrapManager
	// DeployerRoot is the redeployer's folder. An installed redeployer can
	// still restart RunnerHub while DeployerBootstrap is nil.
	DeployerRoot string
	// Readiness serves GET /readyz without authentication, so it must not
	// return details.
	Readiness              http.Handler
	RunnerVersionWatch     *RunnerVersionWatch // nil turns the check for old runners off
	CIReconcilerStatus     *cireconcile.Status
	Exposure               *githubrunner.ExposureStatus
	fleetAlertMu           sync.Mutex
	fleetAlertsSampled     atomic.Bool              // a sample succeeded since the process started
	fleetAlertBaseline     time.Time                // evidence before this does not announce an alert
	AlertNotifier          *alertwebhook.Dispatcher // nil when delivery is not configured
	scaleEventMu           sync.Mutex
	runnerIDMismatches     map[string]time.Time // last audit entry by pool; scaleEventMu guards it
	workerScheduleMu       sync.Mutex
	hostPortProbeMu        sync.Mutex
	hostPortProbeWaiters   map[string]chan agent.CommandResult
	hostDiagnosticsMu      sync.Mutex
	hostDiagnosticsWaiters map[string]chan agent.CommandResult
	hostDiagnosticsFlights map[string]*hostDiagnosticsFlight
	hostDiagnosticsCache   map[string]hostDiagnosticsCacheEntry
	poolMutationMu         sync.Mutex
	poolSaveMu             sync.Mutex // taken last, after poolMutationMu and workerScheduleMu; never held during a GitHub request
	repositoryNotesMu      sync.Mutex
	repositoryNotes        map[string]map[string]string // pool ID to repository name to why its ID is missing
	egressChecksMu         sync.Mutex
	egressChecks           map[string]time.Time // host ID to when an admin's request lapses
	egressPools            []core.RunnerPool    // enabled restricted pools, as of egressPoolsAt
	egressPoolsAt          time.Time
	securityFailuresMu     sync.Mutex
	securityFailures       map[string]securityFailure // by pool, as last logged
	visibilityMu           sync.Mutex
	visibility             map[string]discoveryVisibility
	visibilityGen          map[string]uint64
	visibilityEpoch        uint64
	workflowJobsMu         sync.Mutex
	workflowJobsCache      map[string]workflowJobsCacheEntry
	workflowJobsPending    map[string]*workflowJobsFlight
	deployerStatusMu       sync.Mutex
	deployerStatusGen      uint64
	deployerStatusCache    deployerStatusCacheEntry
	deployerStatusFlight   *deployerStatusFlight
	scaleSetStatusMu       sync.RWMutex
	scaleSetStatuses       map[string]scaleSetStatusResponse
}

func (s *Service) Handler() http.Handler {
	m := http.NewServeMux()
	s.registerRoutes(m)
	h := securityHeaders(m)
	if s.Auth != nil {
		h = s.Auth.Middleware(h)
	}
	return h
}

func (s *Service) registerRoutes(m interface {
	Handle(string, http.Handler)
	HandleFunc(string, func(http.ResponseWriter, *http.Request))
}) {
	m.HandleFunc("GET /api/v1/mcp/pair/status", s.mcpPairStatus)
	m.HandleFunc("POST /api/v1/mcp/pair/request", s.mcpPairRequest)
	m.HandleFunc("POST /api/v1/mcp/worker-approvals", s.mcpWorkerApprovalCreate)
	m.HandleFunc("GET /api/v1/mcp/worker-approvals", s.mcpWorkerApprovalList)
	m.HandleFunc("GET /api/v1/mcp/worker-approvals/{id}", s.mcpWorkerApprovalStatus)
	m.HandleFunc("POST /api/v1/mcp/worker-approvals/{id}/decide", s.mcpWorkerApprovalDecide)
	m.HandleFunc("GET /api/v1/mcp/live-queue", s.mcpLiveQueue)
	m.HandleFunc("GET /api/v1/mcp/deployer/status", s.mcpDeployerStatus)
	m.HandleFunc("GET /api/v1/mcp/github-access", s.mcpGitHubAccess)
	m.HandleFunc("GET /api/v1/mcp/workers/{id}", s.mcpWorker)
	m.HandleFunc("GET /api/v1/mcp/jobs/{id}/diagnostics", s.mcpJobDiagnostics)
	m.HandleFunc("GET /api/v1/mcp/hosts/{id}/diagnostics", s.mcpHostDiagnostics)
	m.HandleFunc("GET /api/v1/mcp/hosts/resource-audit", s.mcpHostResourceAudit)
	m.HandleFunc("GET /api/v1/mcp/pools/{id}/validation", s.mcpValidatePool)
	m.HandleFunc("GET /mcp/connections", s.mcpConnections)
	m.HandleFunc("POST /mcp/connections", s.mcpConnections)
	m.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, 200, map[string]string{"status": "ok"}) })
	if s.Readiness != nil {
		m.Handle("GET /readyz", s.Readiness)
	}
	m.HandleFunc("GET /auth/github/status", s.githubAuthStatus)
	m.HandleFunc("GET /auth/github/login", s.githubLogin)
	m.HandleFunc("GET /auth/github/callback", s.githubCallback)
	m.HandleFunc("POST /auth/github/confirm", s.githubConfirmOwner)
	m.HandleFunc("GET /auth/github/claim", s.githubIssueClaim)
	m.HandleFunc("POST /auth/github/claim", s.githubIssueClaim)
	m.HandleFunc("GET /auth/github/install", s.githubInstall)
	m.HandleFunc("GET /auth/github/setup", s.githubSetup)
	m.HandleFunc("/setup/github-app", s.githubAppSetup)
	m.HandleFunc("/setup/github-app/callback", s.githubAppSetup)
	m.HandleFunc("POST /setup/github-app/confirm", s.githubAppSetup)
	m.HandleFunc("POST /auth/logout", s.githubLogout)
	m.HandleFunc("GET /api/v1/access-grants", s.listAccessGrants)
	m.HandleFunc("GET /api/v1/access-grants/hosts", s.listHostsToReview)
	m.HandleFunc("POST /api/v1/access-grants", s.addAccessGrant)
	m.HandleFunc("DELETE /api/v1/access-grants/{id}", s.removeAccessGrant)
	m.HandleFunc("POST /api/v1/agent/enroll", s.enroll)
	m.HandleFunc("POST /api/v1/agent/heartbeat", s.heartbeat)
	m.HandleFunc("GET /api/v1/agent/commands", s.commands)
	m.HandleFunc("POST /api/v1/agent/commands/renew", s.renewCommandLease)
	m.HandleFunc("POST /api/v1/agent/commands/release", s.releaseCommandLease)
	m.HandleFunc("GET /api/v1/agent/update-status", s.agentUpdateStatus)
	m.HandleFunc("POST /api/v1/agent/update-result", s.agentUpdateResult)
	m.HandleFunc("POST /api/v1/agent/update-recovery-start", s.agentUpdateBeginRecovery)
	m.HandleFunc("POST /api/v1/agent/results", s.results)
	m.HandleFunc("GET /api/v1/maintenance", s.getMaintenance)
	m.HandleFunc("POST /api/v1/maintenance/pause", s.pauseMaintenance)
	m.HandleFunc("POST /api/v1/maintenance/resume", s.resumeMaintenance)
	m.HandleFunc("GET /api/v1/hosts", s.hosts)
	m.HandleFunc("POST /api/v1/hosts/ssh-fingerprints", s.scanSSHHostKey)
	m.HandleFunc("POST /api/v1/hosts/bootstrap", s.bootstrapHost)
	m.HandleFunc("POST /api/v1/hosts/bootstrap-operations", s.startHostBootstrapOperation)
	m.HandleFunc("GET /api/v1/operations", s.listHostOperations)
	m.HandleFunc("GET /api/v1/operations/{id}", s.getHostOperation)
	m.HandleFunc("GET /api/v1/hosts/{id}/agent-update-preflight", s.agentUpdatePreflight)
	m.HandleFunc("GET /api/v1/hosts/{id}/update-agent", s.hostAgentUpdateOperation)
	m.HandleFunc("POST /api/v1/hosts/{id}/update-agent", s.updateAgent)
	m.HandleFunc("POST /api/v1/hosts/{id}/drain", s.drain)
	m.HandleFunc("POST /api/v1/hosts/{id}/archive", s.archiveHost)
	m.HandleFunc("POST /api/v1/hosts/{id}/lost-cleanup/{workerId}/resolve", s.resolveLostCleanup)
	m.HandleFunc("POST /api/v1/hosts/{id}/revoke-credentials", s.revokeHostCredentials)
	m.HandleFunc("PATCH /api/v1/hosts/{id}", s.updateHost)
	m.HandleFunc("PUT /api/v1/hosts/{id}/scheduling", s.setHostScheduling)
	m.HandleFunc("PUT /api/v1/hosts/{id}/availability-schedule", s.setHostAvailabilitySchedule)
	m.HandleFunc("DELETE /api/v1/hosts/{id}/availability-schedule", s.clearHostAvailabilitySchedule)
	m.HandleFunc("PUT /api/v1/hosts/{id}/maintenance-window", s.setHostMaintenanceWindow)
	m.HandleFunc("DELETE /api/v1/hosts/{id}/maintenance-window", s.clearHostMaintenanceWindow)
	m.HandleFunc("PUT /api/v1/hosts/{id}/wake-settings", s.setHostWakeSettings)
	m.HandleFunc("DELETE /api/v1/hosts/{id}/wake-settings", s.clearHostWakeSettings)
	m.HandleFunc("POST /api/v1/hosts/{id}/wake", s.wakeHost)
	m.HandleFunc("PUT /api/v1/hosts/{id}/idle-sleep", s.setHostIdleSleep)
	m.HandleFunc("DELETE /api/v1/hosts/{id}/idle-sleep", s.clearHostIdleSleep)
	m.HandleFunc("PUT /api/v1/hosts/{id}/cpu-overcommit", s.setHostCPUOvercommit)
	m.HandleFunc("POST /api/v1/hosts/{id}/port-preflight", s.hostPortPreflight)
	m.HandleFunc("POST /api/v1/hosts/drain", s.bulkDrain)
	m.HandleFunc("GET /api/v1/hosts/shared-machines", s.sharedMachines)
	m.HandleFunc("POST /api/v1/hosts/shared-machines/{group}/placement-domain", s.assignSharedMachinePlacementDomain)
	m.HandleFunc("GET /api/v1/pools", s.pools)
	m.HandleFunc("POST /api/v1/pools", s.createPool)
	m.HandleFunc("PATCH /api/v1/pools/{id}/resources", s.updatePoolResources)
	m.HandleFunc("PUT /api/v1/pools/{id}/image", s.updatePoolImage)
	m.HandleFunc("GET /api/v1/pools/{id}/health", s.poolHealth)
	m.HandleFunc("GET /api/v1/pools/health", s.poolHealthAll)
	m.HandleFunc("GET /api/v1/runtime-health", s.runtimeHealth)
	m.HandleFunc("GET /api/v1/fleet-alerts", s.fleetAlerts)
	m.HandleFunc("POST /api/v1/fleet-alerts/{id}/{action}", s.updateFleetAlert)
	m.HandleFunc("GET /api/v1/fleet-alert-delivery", s.fleetAlertDelivery)
	m.HandleFunc("POST /api/v1/fleet-alert-delivery/test", s.testFleetAlertDelivery)
	m.HandleFunc("GET /api/v1/pools/recommendations", s.poolRecommendationsAll)
	m.HandleFunc("GET /api/v1/pools/{id}/recommendation", s.poolRecommendation)
	m.HandleFunc("POST /api/v1/pools/{id}/learning/reset", s.resetPoolLearning)
	m.HandleFunc("GET /api/v1/pools/{id}/security", s.poolSecurity)
	m.HandleFunc("GET /api/v1/workers", s.workers)
	m.HandleFunc("GET /api/v1/workers/history", s.workerHistory)
	m.HandleFunc("GET /api/v1/workers/{id}/lifecycle", s.workerLifecycleEvidence)
	m.HandleFunc("GET /api/v1/workers/{id}/timeline", s.workerJobTimeline)
	m.HandleFunc("GET /api/v1/jobs/{jobId}/timeline", s.githubJobTimeline)
	m.HandleFunc("GET /api/v1/repositories/{owner}/{repo}/ci-efficiency", s.ciEfficiency)
	m.HandleFunc("GET /api/v1/repositories/{owner}/{repo}/ci-executions", s.ciExecutions)
	m.HandleFunc("GET /api/v1/latency", s.latency)
	m.HandleFunc("GET /api/v1/workers/progress", s.workerProgress)
	m.HandleFunc("POST /api/v1/workers/{id}/reconcile-github", s.reconcileGitHubCompletedWorker)
	m.HandleFunc("POST /api/v1/pools/{id}/workers", s.createWorker)
	m.HandleFunc("POST /api/v1/pools/{id}/scale-workers", s.createScaleWorker)
	m.HandleFunc("POST /api/v1/pools/{id}/scale-admission", s.scaleAdmission)
	m.HandleFunc("POST /api/v1/scale-events", s.scaleEvent)
	m.HandleFunc("GET /api/v1/audit", s.audit)
	m.HandleFunc("GET /api/v1/stuck-jobs", s.stuckJobs)
	m.HandleFunc("GET /api/v1/infra-retries", s.infraRetries)
	m.HandleFunc("GET /api/v1/metrics", s.metrics)
	m.HandleFunc("GET /api/v1/metrics/prometheus", s.prometheusMetrics)
	m.HandleFunc("GET /api/v1/fleet/versions", s.versions)
	m.HandleFunc("POST /api/v1/cost/estimate", s.costEstimate)
	m.HandleFunc("PUT /api/v1/cache", s.cachePut)
	m.HandleFunc("GET /api/v1/cache/{key}", s.cacheGet)
	m.HandleFunc("DELETE /api/v1/cache/{key}", s.cacheDelete)
	m.HandleFunc("GET /api/v1/github/repositories", s.repositories)
	m.HandleFunc("GET /api/v1/github/installations", s.githubInstallations)
	m.HandleFunc("GET /api/v1/github/connected-repositories", s.connectedRepositories)
	m.HandleFunc("GET /api/v1/github/repositories/{owner}/{repo}/queued-jobs", s.queuedGitHubJobs)
	m.HandleFunc("POST /api/v1/github/connect", s.connectRepository)
	m.HandleFunc("POST /api/v1/github/first-connect", s.firstConnect)
	m.HandleFunc("POST /api/v1/github/organization-pools", s.configureOrganizationPool)
	m.HandleFunc("POST /api/v1/github/organization-pools/migration", s.migrateOrganizationPool)
	m.HandleFunc("GET /api/v1/github/organization-pools/usage", s.organizationPoolUsage)
	m.HandleFunc("POST /api/v1/github/profile", s.configureRunnerProfile)
	m.HandleFunc("POST /api/v1/github/publisher", s.configurePublisherRepository)
	m.HandleFunc("POST /api/v1/onboarding/preflight", s.onboardingPreflight)
	m.HandleFunc("GET /api/v1/github/runner-groups", s.runnerGroups)
	m.HandleFunc("GET /api/v1/scalesets/configs", s.scaleSetConfigs)
	m.HandleFunc("GET /api/v1/scalesets/status", s.scaleSetStatus)
	m.HandleFunc("POST /api/v1/scalesets/status", s.scaleSetStatus)
	m.HandleFunc("GET /api/v1/deployer/status", s.deployerStatus)
	m.HandleFunc("POST /api/v1/deployer/install", s.installDeployer)
	m.HandleFunc("POST /api/v1/deployer/repair", s.repairDeployer)
	m.HandleFunc("GET /api/v1/deployer/apps", s.deployerApps)
	m.HandleFunc("POST /api/v1/deployer/apps/{app}/enabled", s.setDeployerApp)
	m.HandleFunc("POST /api/v1/deployer/apps/{app}/redeploy", s.redeployApp)
	m.HandleFunc("POST /api/v1/deployer/apps/{app}/automatic", s.configureAutoPublishing)
	if s.Static != nil {
		m.Handle("/", s.Static)
	}
}
