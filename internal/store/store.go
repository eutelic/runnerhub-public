package store

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/eutelic/runnerhub/internal/agent"
	"github.com/eutelic/runnerhub/internal/core"
)

var ErrNotFound = errors.New("store: not found")

type CommandRecord struct {
	HostID     string
	Command    agent.Command
	LeaseUntil time.Time
	Attempts   int
	AckedAt    time.Time
	Expired    bool // Set only when the store expires a create, never on an agent ACK.
}

// deleteAllowed runs under the same lock or transaction as the insert. A
// terminal callback may have been delayed across a new failure or host loss.
func deleteAllowed(h core.Host, w core.Worker, c agent.Command) bool {
	if h.State == core.HostArchived || w.HostID != h.ID || w.ID != c.WorkerID || !w.HostLostAt.IsZero() {
		return false
	}
	if w.State != core.WorkerCleanupPending && w.State != core.WorkerDeleting {
		return false
	}
	if c.Provider == "" || c.Provider != w.ProviderID || (h.Provider != "" && c.Provider != h.Provider) {
		return false
	}
	if c.Handle == nil || c.Handle.HostID != h.ID ||
		strings.TrimSpace(w.ProviderHandle) == "" || c.Handle.ProviderID != w.ProviderHandle {
		return false
	}
	if w.CleanupRetry != nil && time.Now().Before(w.CleanupRetry.NextAttemptAt) {
		return false
	}
	for _, q := range h.PendingLostCleanup {
		if q.WorkerID == w.ID || (q.ProviderID == c.Provider && q.ProviderHandle == c.Handle.ProviderID) {
			return false
		}
	}
	return true
}

// NonDeletedWorkerReader is an optional optimized live-worker snapshot.
// The full Store.ListWorkers ledger remains available for history and CI analytics.
type NonDeletedWorkerReader interface {
	ListNonDeletedWorkers(context.Context) ([]core.Worker, error)
}

// RecentWorkerReader is an optional indexed read for endpoints whose output
// depends only on non-deleted workers plus deleted workers updated at or after
// a bounded cutoff. Callers must still apply exact per-endpoint filtering.
type RecentWorkerReader interface {
	ListWorkersForWindow(context.Context, time.Time) ([]core.Worker, error)
}

// WorkerReportReader is an optional ListWorkersForWindow for long reports that
// only people read. It does not hold up jobs and heartbeats, but waits for other
// reports, so nothing that decides about jobs may use it.
type WorkerReportReader interface {
	ListWorkersForReport(context.Context, time.Time) ([]core.Worker, error)
}

// PoolHistoryReader is an optional indexed read of a pool's most recently
// updated workers, deleted ones included, newest first.
type PoolHistoryReader interface {
	ListRecentPoolWorkers(ctx context.Context, poolID string, limit int) ([]core.Worker, error)
	// ListLatestHostRunners returns, for each host that supplied its own runner
	// to the pool, the latest worker of each isolation mode that names the
	// runner's version. A pool can change its mode and back.
	ListLatestHostRunners(ctx context.Context, poolID string) ([]core.Worker, error)
	// ScanPoolWorkers passes each worker updated since cutoff to visit until it
	// returns false. visit must not use the store, which is busy meanwhile.
	ScanPoolWorkers(ctx context.Context, poolID string, cutoff time.Time, visit func(worker core.Worker, updatedAt time.Time) bool) error
}

// WorkerPageReader is an optional read of the whole ledger, deleted workers
// included, in pages. They are ordered by ID, which never changes, so that a
// worker updated between two pages is neither skipped nor repeated.
type WorkerPageReader interface {
	// ListWorkersPage returns up to limit workers with an ID after the given
	// one. An empty poolID means all pools.
	ListWorkersPage(ctx context.Context, poolID, after string, limit int) ([]core.Worker, error)
}

// HostHistoryReader is an optional indexed read of a host's most recently
// updated workers, deleted ones included, newest first.
type HostHistoryReader interface {
	ListRecentHostWorkers(ctx context.Context, hostID string, limit int) ([]core.Worker, error)
}

// ScaleWorkerReader is an optional indexed lookup for durable scale-set
// admissions. Deleted workers are intentionally included so redelivered JIT
// requests cannot re-create a historical runner identity.
type ScaleWorkerReader interface {
	GetScaleWorker(context.Context, string, string) (core.Worker, error)
}

// ScaleWorkerEventReader limits callback lookup to its exact pool and runner,
// including deleted matches needed to recognize late events.
type ScaleWorkerEventReader interface {
	ListScaleWorkers(context.Context, string, string) ([]core.Worker, error)
}

// CIWorkerCandidateReader returns only workers that can contribute to recent CI findings.
type CIWorkerCandidateReader interface {
	ListCIWorkerCandidates(context.Context, time.Time, time.Time) ([]core.Worker, error)
}

// MaintenanceState gates new worker admissions while existing jobs drain.
type MaintenanceState struct {
	Paused      bool      `json:"paused"`
	Generation  string    `json:"generation,omitempty"`
	Reason      string    `json:"reason,omitempty"`
	RequestedBy string    `json:"requestedBy,omitempty"`
	RequestedAt time.Time `json:"requestedAt,omitempty"`
	// ResumedAt is when the last pause ended.
	ResumedAt time.Time `json:"resumedAt,omitzero"`
}

// MaintenanceStore persists the global admission gate across restarts.
type MaintenanceStore interface {
	GetMaintenance(context.Context) (MaintenanceState, error)
	SetMaintenance(context.Context, MaintenanceState) error
}

// ProviderDeleteResultRecorder atomically records the first authenticated
// deletion command result and its audit event. Replayed callbacks return false.
// It is deliberately optional for store wrappers that do not persist agent results.
type ProviderDeleteResultRecorder interface {
	RecordProviderDeleteResult(context.Context, string, string, string, core.AuditEvent) (bool, error)
}

// ProviderDeleteSummary reports durable authenticated agent responses. These
// records describe provider Delete calls, not independent physical reclamation.
type ProviderDeleteSummary struct {
	Reports             int64      `json:"reports"`
	Failures            int64      `json:"failures"`
	Measured            int64      `json:"measured"`
	DurationTotalNanos  int64      `json:"durationTotalNanos"`
	FirstObservedAt     *time.Time `json:"firstObservedAt,omitempty"`
	LastObservedAt      *time.Time `json:"lastObservedAt,omitempty"`
	Scope               string     `json:"scope"`
	PhysicalReclamation bool       `json:"physicalReclamationVerified"`
}

// ProviderDeleteSummaryReader returns the durable coverage window for agent
// delete responses independently of the process-local telemetry counters.
type ProviderDeleteSummaryReader interface {
	ProviderDeleteSummary(context.Context) (ProviderDeleteSummary, error)
}

func providerDeleteDuration(detail string) int64 {
	for _, field := range strings.Fields(detail) {
		if value, ok := strings.CutPrefix(field, "agent_duration_ns="); ok {
			duration, err := strconv.ParseInt(value, 10, 64)
			if err == nil && duration > 0 && duration <= int64(24*time.Hour) {
				return duration
			}
			return 0
		}
	}
	return 0
}

const undeliveredCreateTTL = 10 * time.Minute

// UndeliveredCreateReason marks a worker whose create command no host received.
const UndeliveredCreateReason = "create command expired before delivery"

const deletedCreateGrace = 5 * time.Minute

type Store interface {
	UpsertHost(context.Context, core.Host) error
	GetHost(context.Context, string) (core.Host, error)
	ListHosts(context.Context) ([]core.Host, error)
	// PlacementSnapshot reads reservations and host quarantines at the same instant.
	PlacementSnapshot(context.Context) ([]core.Host, []core.Worker, error)
	UpsertPool(context.Context, core.RunnerPool) error
	GetPool(context.Context, string) (core.RunnerPool, error)
	ListPools(context.Context) ([]core.RunnerPool, error)
	UpsertWorker(context.Context, core.Worker) error
	// UpdateWorkerIfUnchanged replaces the existing worker only if it still matches the observed snapshot.
	UpdateWorkerIfUnchanged(context.Context, core.Worker, core.Worker) (bool, error)
	GetWorker(context.Context, string) (core.Worker, error)
	ListWorkers(context.Context) ([]core.Worker, error)
	AppendAudit(context.Context, core.AuditEvent) error
	ListAudit(context.Context, int) ([]core.AuditEvent, error)

	CreateWorkerWithCommand(context.Context, core.Worker, agent.Command) error
	EnqueueCommand(context.Context, string, agent.Command) error
	// EnqueueCommandReport returns false for duplicate or stale commands.
	EnqueueCommandReport(context.Context, string, agent.Command) (bool, error)
	LeaseCommands(context.Context, string, time.Time, time.Time, int) ([]agent.Command, error)
	RenewCommandLease(context.Context, string, string, int, time.Time, time.Time) (bool, error)
	ExpireUndeliveredCreates(context.Context, time.Time) error
	GetCommand(context.Context, string) (CommandRecord, error)
	AckCommand(context.Context, string, time.Time) error
	// ReleaseFailedCreate records an authenticated failure without a handle
	// only if expiry preserved a reservation for this attempted create.
	ReleaseFailedCreate(ctx context.Context, hostID, workerID, commandID string, at time.Time) error

	Close() error
}

// PoolBatchWriter saves several pools in one transaction, so a move between
// pools cannot be left half done by a crash.
type PoolBatchWriter interface {
	UpsertPools(context.Context, []core.RunnerPool) error
}

// CommandLeaseFilter tunes command leasing for concurrent agents.
type CommandLeaseFilter struct {
	Limit int
	// InspectOnly means no mutation. Wake commands use inspect slots, ahead of
	// inspects, so that a busy agent still gets them in time.
	InspectOnly  bool
	MaxMutations int
	// ReserveMutationSlot prevents an extra inspect when no mutation is ready.
	ReserveMutationSlot bool
}

func (f CommandLeaseFilter) inspectLimit(limit, mutations int) int {
	if f.ReserveMutationSlot && mutations == 0 {
		return limit - 1
	}
	return limit - mutations
}

// PendingCommandCounter is optionally implemented by stores that can count the
// commands that a host's agent has not answered yet.
type PendingCommandCounter interface {
	CountPendingCommands(ctx context.Context, hostID string) (int, error)
}

// FilteredCommandLeaser is optionally implemented by stores that support
// leasing inspect commands separately from or alongside a bounded number of
// mutating commands.
type FilteredCommandLeaser interface {
	LeaseCommandsFiltered(context.Context, string, time.Time, time.Time, CommandLeaseFilter) ([]agent.Command, error)
}

func validateWorkerCreateCommand(worker core.Worker, cmd agent.Command) error {
	if worker.ID == "" || worker.HostID == "" || worker.State != core.WorkerProvisioning {
		return errors.New("new worker requires an id, host and provisioning state")
	}
	if cmd.ID == "" || cmd.WorkerID != worker.ID || cmd.Type != agent.CommandCreate || cmd.Spec == nil || cmd.Spec.WorkerID != worker.ID {
		return errors.New("new worker requires a matching create command")
	}
	return nil
}
