package core

import "time"

type HostState string

const (
	HostEnrolling HostState = "enrolling"
	HostOnline    HostState = "online"
	HostDraining  HostState = "draining"
	HostOffline   HostState = "offline"
	HostError     HostState = "error"
	HostArchived  HostState = "archived"
)

type WorkerState string

const (
	WorkerRequested      WorkerState = "requested"
	WorkerProvisioning   WorkerState = "provisioning"
	WorkerStarting       WorkerState = "starting"
	WorkerRegistering    WorkerState = "registering"
	WorkerReady          WorkerState = "ready"
	WorkerBusy           WorkerState = "busy"
	WorkerCompleted      WorkerState = "completed"
	WorkerDeleting       WorkerState = "deleting"
	WorkerDeleted        WorkerState = "deleted"
	WorkerFailed         WorkerState = "failed"
	WorkerCleanupPending WorkerState = "cleanup_pending"
)

type IsolationMode string

const (
	IsolationContainerTrusted IsolationMode = "container-trusted"
	IsolationContainerDinD    IsolationMode = "container-dind"
	IsolationHostPersistent   IsolationMode = "host-persistent"
	IsolationMicroVM          IsolationMode = "microvm"
	IsolationVMProvider       IsolationMode = "vm-provider"
)

type ScopeKind string

const (
	ScopeRepository   ScopeKind = "repository"
	ScopeOrganization ScopeKind = "organization"
)

type GitHubScope struct {
	Kind       ScopeKind `json:"kind"`
	Owner      string    `json:"owner"`
	Repository string    `json:"repository,omitempty"`
}
type Resources struct {
	CPUMillis   int64 `json:"cpuMillis,omitempty"`
	MemoryBytes int64 `json:"memoryBytes,omitempty"`
	DiskBytes   int64 `json:"diskBytes,omitempty"`
	GPUs        int   `json:"gpus,omitempty"`
}
type ResourceUsageSummary struct {
	CurrentCPUMillis        int64     `json:"currentCpuMillis,omitempty"`
	CurrentMemoryBytes      int64     `json:"currentMemoryBytes,omitempty"`
	PeakCPUMillis           int64     `json:"peakCpuMillis,omitempty"`
	PeakMemoryBytes         int64     `json:"peakMemoryBytes,omitempty"`
	AverageCPUMillis        int64     `json:"averageCpuMillis,omitempty"`
	AverageMemoryBytes      int64     `json:"averageMemoryBytes,omitempty"`
	PeakEnvelopeCPUMillis   int64     `json:"peakEnvelopeCpuMillis,omitempty"`
	PeakEnvelopeMemoryBytes int64     `json:"peakEnvelopeMemoryBytes,omitempty"`
	AggregateResources      bool      `json:"aggregateResources,omitempty"`
	Samples                 uint64    `json:"samples,omitempty"`
	UpdatedAt               time.Time `json:"updatedAt,omitempty"`
}
type Host struct {
	ID                 string              `json:"id"`
	Name               string              `json:"name"`
	Provider           string              `json:"provider"`
	PlacementDomainID  string              `json:"placementDomainId,omitempty"`
	State              HostState           `json:"state"`
	SchedulingDisabled bool                `json:"schedulingDisabled,omitempty"`
	OS                 string              `json:"os,omitempty"`
	Architecture       string              `json:"architecture,omitempty"`
	Tags               map[string]string   `json:"tags,omitempty"`
	SystemTags         map[string]string   `json:"systemTags,omitempty"`
	UserTags           map[string]string   `json:"userTags,omitempty"`
	Priority           int                 `json:"priority,omitempty"`
	Capacity           Resources           `json:"capacity"`
	ResourceAudit      *HostResourceAudit  `json:"resourceAudit,omitempty"`
	AgentVersion       string              `json:"agentVersion,omitempty"`
	LastSeenAt         time.Time           `json:"lastSeenAt,omitempty"`
	PendingLostCleanup []LostWorkerCleanup `json:"pendingLostCleanup,omitempty"`
	ArchivedAt         time.Time           `json:"archivedAt,omitempty"`
	MergedIntoHostID   string              `json:"mergedIntoHostId,omitempty"`
	// EnrolledBy is the audit name of whoever started the SSH enrollment. It is
	// empty for agents that joined with the shared enrollment token.
	EnrolledBy string `json:"enrolledBy,omitempty"`
	// RenewedBy is the audit name of whoever last ran a machine setup that gave
	// this host a new credential after its old one had expired.
	RenewedBy string `json:"renewedBy,omitempty"`
	// CPUOvercommitPercent is an admin setting: schedulable CPU as a
	// percentage of physical CPU. Zero means 100. Read it via CPUOvercommit.
	CPUOvercommitPercent int `json:"cpuOvercommitPercent,omitempty"`
	// CPUBusyPercent is the machine's CPU use over about the last minute. Each
	// heartbeat replaces or clears it, so it is as fresh as LastSeenAt.
	CPUBusyPercent *int `json:"cpuBusyPercent,omitempty"`
	// CPUSaturated is stored so a controller restart keeps the hysteresis.
	CPUSaturated bool `json:"cpuSaturated,omitempty"`
	// AvailabilitySchedule and MaintenanceWindow are operator settings that keep
	// new work off the host at certain times. Nil means no restriction.
	AvailabilitySchedule *AvailabilitySchedule `json:"availabilitySchedule,omitempty"`
	MaintenanceWindow    *MaintenanceWindow    `json:"maintenanceWindow,omitempty"`
	// WakeSettings is an admin setting and WakeAttempt the latest wake request.
	WakeSettings *WakeSettings `json:"wakeSettings,omitempty"`
	WakeAttempt  *WakeAttempt  `json:"wakeAttempt,omitempty"`
	// LastAutoWake explains why a host that is awake was woken by RunnerHub.
	LastAutoWake *AutoWakeRecord `json:"lastAutoWake,omitempty"`
	// WokeAt is the first heartbeat after the latest wake request.
	WokeAt time.Time `json:"wokeAt,omitzero"`
	// IdleSleep is an admin setting; nil means the host is never put to sleep.
	// WakeVerified is the condition for it, and Sleep the latest request.
	IdleSleep    *IdleSleepSettings `json:"idleSleep,omitempty"`
	WakeVerified *WakeVerification  `json:"wakeVerified,omitempty"`
	Sleep        *SleepRequest      `json:"sleep,omitempty"`
	SleepEnded   *SleepEnding       `json:"sleepEnded,omitempty"`
	// IdleSleepStoppedAt is when a failed wake turned IdleSleep off.
	IdleSleepStoppedAt time.Time `json:"idleSleepStoppedAt,omitzero"`
	// IdleSleepStoppedReason is how that wake failed.
	IdleSleepStoppedReason string `json:"idleSleepStoppedReason,omitempty"`
	// WakeVerifiedMachine is the machine that woke. Like MachineFingerprints,
	// it is never serialized in API responses.
	WakeVerifiedMachine []MachineFingerprint `json:"-"`
	WakeUnproven        *UnprovenWake        `json:"-"`
	MachineClock        *SeenMachineClock    `json:"-"`
	// Unavailable is the effect of the schedule, maintenance window and a sleep
	// request right now. The store derives it from its clock on every read and never saves
	// it; nil means they allow new work.
	Unavailable *HostUnavailability `json:"unavailable,omitempty"`
	// HeldRunners says why the runner that this host supplies gets no workers, by
	// isolation mode; see HoldRefusedRunners. The store derives it on the reads
	// that feed placement.
	HeldRunners map[IsolationMode]string `json:"-"`
	// RunnerStartRetries is derived from recent exits on this host during placement.
	RunnerStartRetries map[RunnerStartKey]time.Time `json:"-"`
	// MachineFingerprints is agent-reported evidence of the underlying
	// machine; see MachineFingerprint. It is never serialized in API
	// responses: the store persists it through its own host record, and
	// clients only see derived shared-machine findings.
	MachineFingerprints []MachineFingerprint `json:"-"`
	// Agent credential generation and overlap/revocation state are persisted
	// through hostRecord and never serialized in API responses.
	TokenGeneration         int64 `json:"-"`
	PreviousTokenGeneration int64 `json:"-"`
	// PreviousTokenExpiresAt is when the previous generation stops working. The
	// expiry baked into its token is PreviousTokenExpiry; it is zero if an older
	// release recorded the generation.
	PreviousTokenExpiresAt time.Time `json:"-"`
	PreviousTokenExpiry    time.Time `json:"-"`
	// TokenExpiresAt is the expiry baked into the current generation's token;
	// TokenUsedAt is when that generation was first presented to authenticate.
	// Together they let the control plane re-deliver the identical current
	// token to a previous-generation holder whose rotation response was lost.
	TokenExpiresAt       time.Time `json:"-"`
	TokenUsedAt          time.Time `json:"-"`
	CredentialsRevokedAt time.Time `json:"-"`
	// Rejoin lets a host that RunnerHub put to sleep come back although its
	// credential has expired.
	Rejoin *RejoinCredential `json:"-"`
}

// RejoinCredential extends the credential that a host held when it was allowed
// to sleep. Only one of the fields is set.
type RejoinCredential struct {
	// Since is when it was allowed to sleep. The next heartbeat clears it.
	Since time.Time `json:"since,omitzero"`
	// Generation is the token generation that the host has rejoined with. It is
	// only good for fetching the same new token again.
	Generation int64 `json:"generation,omitempty"`
}

// LostWorkerCleanup reserves physical resources after host loss or an
// unconfirmed create. An admin can resolve the entry or force archival.
// A definitive create failure can also release a handleless reservation.
// Archived entries are historical. Never delete by a stale VMID or PID.
type LostWorkerCleanup struct {
	LostAt             time.Time     `json:"lostAt,omitzero"`
	WorkerID           string        `json:"workerId"`
	ProviderID         string        `json:"providerId,omitempty"`
	ProviderHandle     string        `json:"providerHandle,omitempty"`
	Resources          Resources     `json:"resources,omitzero"`
	AggregateResources bool          `json:"aggregateResources,omitempty"`
	Isolation          IsolationMode `json:"isolation,omitempty"`
}

func MergeHostTags(system, user map[string]string) map[string]string {
	out := map[string]string{}
	for k, v := range user {
		out[k] = v
	}
	for k, v := range system {
		out[k] = v
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

type RunnerPool struct {
	TrustClass           TrustClass        `json:"trustClass,omitempty"`
	EgressPolicy         string            `json:"egressPolicy,omitempty"`
	EgressAllow          []string          `json:"egressAllow,omitempty"`
	ID                   string            `json:"id"`
	Name                 string            `json:"name"`
	Scope                GitHubScope       `json:"scope"`
	Labels               []string          `json:"labels"`
	HostSelector         map[string]string `json:"hostSelector,omitempty"`
	Isolation            IsolationMode     `json:"isolation"`
	Resources            Resources         `json:"resources"`
	MinIdle              int               `json:"minIdle"`
	MaxIdleAgeSeconds    int               `json:"maxIdleAgeSeconds,omitempty"`
	AdaptiveWarmMax      int               `json:"adaptiveWarmMax,omitempty"`
	MaxConcurrency       int               `json:"maxConcurrency"`
	RunnerGroupID        int64             `json:"runnerGroupId"`
	GitHubInstallationID int64             `json:"githubInstallationId,omitempty"`
	ScaleSetDisabled     bool              `json:"scaleSetDisabled,omitempty"`
	ScaleSetName         string            `json:"scaleSetName,omitempty"`
	Image                string            `json:"image,omitempty"`
	AllowedRepositories  []string          `json:"allowedRepositories,omitempty"`
	AllowedWorkflows     []string          `json:"allowedWorkflows,omitempty"`
	AutoTuneResources    bool              `json:"autoTuneResources,omitempty"`
	LearningResetAt      time.Time         `json:"learningResetAt,omitempty"`
	// GitHubRepositoryIDs maps the lower-case owner/name of the pool's
	// repositories to GitHub's ID, which survives a rename or transfer. Only the
	// control plane sets it. Pools saved by an older version have none.
	GitHubRepositoryIDs map[string]int64 `json:"githubRepositoryIds,omitempty"`
	// AdmissionWeight is an admin setting: workers per turn under admission
	// fairness. Zero means 1. Read it via AdmissionTurnSize.
	AdmissionWeight int `json:"admissionWeight,omitempty"`
}

const MaxAdmissionWeight = 10

// AdmissionTurnSize is how many workers the pool may start before it moves to
// the back of the fair-admission order.
func (p RunnerPool) AdmissionTurnSize() int {
	return max(1, min(p.AdmissionWeight, MaxAdmissionWeight))
}

// GitHubDeregistrationRetry tracks an outstanding GitHub registration separately
// from the provider lifecycle. A nil value on a historical deleted worker
// does not imply that the registration still exists.
type GitHubDeregistrationRetry struct {
	Attempts      int       `json:"attempts"`
	NextAttemptAt time.Time `json:"nextAttemptAt"`
	Failed        bool      `json:"failed,omitempty"`
	// JobPossible is saved before GitHub is asked about a runner that is still
	// waiting for a job. It stays set if GitHub refuses the deletion or its
	// answer could not be saved, and then rules out an early release.
	JobPossible bool `json:"jobPossible,omitempty"`
}

// ProviderCleanupRetry is the persisted backoff schedule for a failing provider
// delete. It is cleared once the host confirms removal.
type ProviderCleanupRetry struct {
	Attempts      int       `json:"attempts"`
	NextAttemptAt time.Time `json:"nextAttemptAt"`
	// LastCommandID is the delete command whose failure was last counted, so a
	// duplicate delivery of that result cannot bump Attempts twice.
	LastCommandID string `json:"lastCommandId,omitempty"`
}

type Worker struct {
	// Placement derives this from a leased create. If the command expires
	// before a result arrives, the reservation survives on the worker until
	// a late result arrives or host quarantine takes over.
	UnconfirmedCreate bool `json:"unconfirmedCreate,omitempty"`
	// Warm records admission into the idle reserve, even after the pool opts out.
	Warm                  bool      `json:"warm,omitempty"`
	ID                    string    `json:"id"`
	HostID                string    `json:"hostId"`
	PoolID                string    `json:"poolId"`
	RunnerName            string    `json:"runnerName"`
	GitHubRunnerID        int64     `json:"githubRunnerId,omitempty"`
	GitHubDeregistered    bool      `json:"githubDeregistered,omitempty"`
	GitHubRunnerVersion   string    `json:"githubRunnerVersion,omitempty"`
	GitHubRunnerOS        string    `json:"githubRunnerOs,omitempty"`
	GitHubRunnerOffline   bool      `json:"githubRunnerOffline,omitempty"`
	GitHubRunnerEphemeral bool      `json:"githubRunnerEphemeral,omitempty"`
	RegistrationStartedAt time.Time `json:"registrationStartedAt,omitempty"`
	RegisteredAt          time.Time `json:"registeredAt,omitempty"`

	GitHubDeregistrationRetry *GitHubDeregistrationRetry `json:"githubDeregistrationRetry,omitempty"`

	// RegistrationObserved is true only when RegisteredAt is RunnerHub's first
	// observation of the runner online before any job. RegisteredAt values
	// backfilled at job start (and all records written before this field
	// existed) are not registration evidence for latency attribution.
	RegistrationObserved bool        `json:"registrationObserved,omitempty"`
	FailedAt             time.Time   `json:"failedAt,omitempty"`
	State                WorkerState `json:"state"`
	FailureReason        string      `json:"failureReason,omitempty"`
	// CreateFailed is set when the host could not create the worker, for
	// example because its disk is full.
	CreateFailed bool `json:"createFailed,omitempty"`
	// ImagePullTimedOut says that the create failed because an image download
	// did not finish in time.
	ImagePullTimedOut bool `json:"imagePullTimedOut,omitempty"`
	// RefusedRunnerVersion is set when GitHub refused the worker's runner
	// because that version is no longer supported.
	RefusedRunnerVersion string `json:"refusedRunnerVersion,omitempty"`
	// ForcedUpdateAt is when a forced agent update cancelled the worker. It is
	// kept apart from FailedAt, which counts as a failure in metrics and health.
	ForcedUpdateAt time.Time `json:"forcedUpdateAt,omitzero"`
	// InspectFailures counts consecutive provider inspections that could not
	// observe the worker. It resets on any successful inspection.
	InspectFailures int `json:"inspectFailures,omitempty"`
	// LastInspectFailureCommandID is the inspect command most recently counted
	// in InspectFailures, so a redelivered result is not counted twice.
	LastInspectFailureCommandID string `json:"lastInspectFailureCommandId,omitempty"`
	ProviderExitCode            *int   `json:"providerExitCode,omitempty"`
	ProviderOOMKilled           bool   `json:"providerOomKilled,omitempty"`
	ProviderDiagnostics         string `json:"providerDiagnostics,omitempty"`
	// JobDiagnostics is left out of the worker's JSON so that no API returns it
	// by accident. The store persists it, and only responses that check for the
	// operator role add it back.
	JobDiagnostics     *JobDiagnostics `json:"-"`
	ProviderID         string          `json:"providerId,omitempty"`
	ProviderHandle     string          `json:"providerHandle,omitempty"`
	Isolation          IsolationMode   `json:"isolation,omitempty"`
	Scope              GitHubScope     `json:"scope"`
	Labels             []string        `json:"labels,omitempty"`
	Resources          Resources       `json:"resources"`
	AggregateResources bool            `json:"aggregateResources,omitempty"`
	Image              string          `json:"image,omitempty"`
	// EgressPolicy and EgressAllow are the profile the worker was created with.
	EgressPolicy       string    `json:"egressPolicy,omitempty"`
	EgressAllow        []string  `json:"egressAllow,omitempty"`
	Repository         string    `json:"repository,omitempty"`
	WorkflowRef        string    `json:"workflowRef,omitempty"`
	WorkflowRunID      int64     `json:"workflowRunId,omitempty"`
	WorkflowRunAttempt int       `json:"workflowRunAttempt,omitempty"`
	JobID              string    `json:"jobId,omitempty"`
	GitHubJobID        string    `json:"githubJobId,omitempty"` // Verified REST ID when JobID is a broker UUID.
	JobName            string    `json:"jobName,omitempty"`
	QueuedAt           time.Time `json:"queuedAt,omitempty"`
	// GitHubStartedAt is the verified REST job start for queue reporting.
	// StartedAt retains the original lifecycle observation.
	GitHubStartedAt time.Time `json:"githubStartedAt,omitzero"`
	// AcquiredAt is GitHub's scaleSetAssignTime for the job, reported by the
	// scale-set listener. It is zero for older records and non-scale-set workers.
	AcquiredAt time.Time `json:"acquiredAt,omitempty"`
	StartedAt  time.Time `json:"startedAt,omitempty"`
	// StartedAtEstimated marks a StartedAt that SettleJobStart worked out,
	// because the job's start was not reported before the job ended.
	StartedAtEstimated bool      `json:"startedAtEstimated,omitempty"`
	CompletedAt        time.Time `json:"completedAt,omitempty"`
	JobResult          string    `json:"jobResult,omitempty"`
	CleanupOutcome     string    `json:"cleanupOutcome,omitempty"` // see CleanupOutcome* constants
	// CleanupError is the latest provider delete error. It is kept apart from
	// FailureReason/FailedAt, which describe the job or worker failure and must
	// survive a failing cleanup. CleanupRetry schedules the next delete.
	CleanupError string                `json:"cleanupError,omitempty"`
	CleanupRetry *ProviderCleanupRetry `json:"cleanupRetry,omitempty"`
	// HostLostAt fences automatic cleanup after host loss or quarantine
	// of an expired create, even if the host is now online.
	HostLostAt                time.Time `json:"hostLostAt,omitzero"`
	ProviderGoneBeforeCleanup bool      `json:"providerGoneBeforeCleanup,omitempty"` // provider inspection found the worker gone before cleanup was queued
	// ProviderSeenAt is the last inspection that still found the provider worker,
	// running or not. ProviderGoneAt is the one that set ProviderGoneBeforeCleanup,
	// if the job had no result yet. Together they show whether the worker was
	// already gone when its host came back from an outage.
	ProviderSeenAt time.Time `json:"providerSeenAt,omitzero"`
	ProviderGoneAt time.Time `json:"providerGoneAt,omitzero"`
	// AgentHeardAt is when the host's agent last reported on this worker: the
	// result of a command, failed or not, or a sign that a command is still
	// running. It says nothing about the worker itself, only that the agent was
	// alive. It can be up to 15 seconds behind while heartbeats arrive.
	AgentHeardAt                       time.Time            `json:"agentHeardAt,omitzero"`
	ValidationAnalysisVersion          string               `json:"validationAnalysisVersion,omitempty"`
	ValidationDefinitionHash           string               `json:"validationDefinitionHash,omitempty"`
	ValidationInputHash                string               `json:"validationInputHash,omitempty"`
	ValidationContextHash              string               `json:"validationContextHash,omitempty"`
	ValidationFreshness                string               `json:"validationFreshness,omitempty"`
	ValidationKey                      string               `json:"validationKey,omitempty"`
	ValidationWorkflowBlobSHA          string               `json:"validationWorkflowBlobSha,omitempty"`
	ValidationExclusionAnalysisVersion string               `json:"validationExclusionAnalysisVersion,omitempty"`
	ValidationExclusionReason          string               `json:"validationExclusionReason,omitempty"`
	Usage                              ResourceUsageSummary `json:"usage,omitempty"`
	CreatedAt                          time.Time            `json:"createdAt"`
	UpdatedAt                          time.Time            `json:"updatedAt"`
}

// Provider cleanup outcomes stored in Worker.CleanupOutcome, independently of
// the GitHub job outcome in JobResult: a worker can have a successful job and
// an already-gone resource. Empty means cleanup was never queued, or the record
// predates the field.
const (
	CleanupOutcomePending     = "pending"
	CleanupOutcomeRemoved     = "removed"
	CleanupOutcomeAlreadyGone = "already-gone"
	CleanupOutcomeFailed      = "failed"
	// CleanupOutcomeUnverified marks a worker released without the host ever
	// confirming whether a physical resource remains.
	CleanupOutcomeUnverified = "unverified"
)

type AuditEvent struct {
	ID           int64     `json:"id"`
	Actor        string    `json:"actor"`
	Action       string    `json:"action"`
	ResourceType string    `json:"resourceType"`
	ResourceID   string    `json:"resourceId"`
	Result       string    `json:"result"`
	SafeDetail   string    `json:"safeDetail,omitempty"`
	CreatedAt    time.Time `json:"createdAt"`
}
