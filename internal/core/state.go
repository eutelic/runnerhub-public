package core

import "time"

var hostTransitions = map[HostState]map[HostState]struct{}{
	HostEnrolling: {HostOnline: {}, HostOffline: {}, HostError: {}}, HostOnline: {HostDraining: {}, HostOffline: {}, HostError: {}},
	HostDraining: {HostOnline: {}, HostOffline: {}, HostError: {}}, HostOffline: {HostEnrolling: {}, HostOnline: {}, HostError: {}}, HostError: {HostEnrolling: {}, HostOffline: {}},
}
var workerTransitions = map[WorkerState]map[WorkerState]struct{}{
	WorkerRequested: {WorkerProvisioning: {}, WorkerDeleting: {}, WorkerFailed: {}}, WorkerProvisioning: {WorkerStarting: {}, WorkerFailed: {}, WorkerDeleting: {}},
	WorkerStarting: {WorkerRegistering: {}, WorkerFailed: {}, WorkerDeleting: {}}, WorkerRegistering: {WorkerReady: {}, WorkerFailed: {}, WorkerDeleting: {}},
	WorkerReady: {WorkerBusy: {}, WorkerCompleted: {}, WorkerDeleting: {}, WorkerFailed: {}}, WorkerBusy: {WorkerCompleted: {}, WorkerFailed: {}, WorkerDeleting: {}},
	WorkerCompleted: {WorkerDeleting: {}, WorkerCleanupPending: {}}, WorkerFailed: {WorkerCleanupPending: {}, WorkerDeleting: {}},
	// GitHub completion can win the race with a provider inspection. If cleanup
	// has already started, allow a late clean provider completion to be treated
	// idempotently; the API immediately returns the worker to cleanup_pending.
	WorkerCleanupPending: {WorkerCompleted: {}, WorkerDeleting: {}, WorkerDeleted: {}},
	WorkerDeleting:       {WorkerDeleted: {}, WorkerCleanupPending: {}}, WorkerDeleted: {},
}

func CanTransitionHost(from, to HostState) bool     { _, ok := hostTransitions[from][to]; return ok }
func CanTransitionWorker(from, to WorkerState) bool { _, ok := workerTransitions[from][to]; return ok }

// NeedsGitHubDeregistration reports whether a known registration still needs removal.
func (w Worker) NeedsGitHubDeregistration() bool {
	return w.GitHubRunnerID > 0 && !w.GitHubDeregistered
}

// ConfirmProviderRemoval releases the worker's host reservation and explicitly
// retains any GitHub cleanup obligation across the deleted transition.
func (w *Worker) ConfirmProviderRemoval() {
	w.ProviderHandle = ""
	w.UnconfirmedCreate = false
	w.State = WorkerDeleted
	w.CleanupError = ""
	w.CleanupRetry = nil
	if w.NeedsGitHubDeregistration() && w.GitHubDeregistrationRetry == nil {
		w.GitHubDeregistrationRetry = &GitHubDeregistrationRetry{}
	}
}

// HostLostReason is recorded as the failure reason of a live worker abandoned
// because its host stayed unreachable.
const HostLostReason = "host unreachable; worker lost"

// MarkHostLost abandons a worker whose host will not return. A live worker
// gets a failure reason (a recorded job outcome or earlier failure reason is
// kept). The store retains unverified physical reservations in quarantine.
// Any GitHub deregistration obligation stays with the worker.
func (w *Worker) MarkHostLost(now time.Time) {
	switch w.State {
	case WorkerDeleted:
		return
	case WorkerCompleted, WorkerFailed, WorkerCleanupPending, WorkerDeleting:
	default:
		if w.FailureReason == "" && w.JobResult == "" {
			w.FailureReason = HostLostReason
		}
		if w.FailedAt.IsZero() && w.JobResult == "" {
			w.FailedAt = now.UTC()
		}
	}
	w.ConfirmProviderRemoval()
	w.CleanupOutcome = CleanupOutcomeUnverified
	w.HostLostAt = now.UTC()
	w.UpdatedAt = now.UTC()
}

// MaxPendingLostCleanup bounds the host record even across repeated losses.
const MaxPendingLostCleanup = 256

func (h Host) LostCleanupFull() bool {
	return len(h.PendingLostCleanup) >= MaxPendingLostCleanup
}

// AddPendingLostCleanup quarantines a lost worker's resources on the host. It
// reports false for duplicates and when the host record is full.
func (h *Host) AddPendingLostCleanup(entry LostWorkerCleanup) bool {
	if h.LostCleanupFull() {
		return false
	}
	for _, existing := range h.PendingLostCleanup {
		if existing.WorkerID == entry.WorkerID {
			return false
		}
	}
	h.PendingLostCleanup = append(h.PendingLostCleanup, entry)
	return true
}

// ResolvePendingLostCleanup removes the entry matching the exact worker,
// provider and handle, and returns it. Anything else leaves the host unchanged.
func (h *Host) ResolvePendingLostCleanup(workerID, providerID, handle string) (LostWorkerCleanup, bool) {
	for i, e := range h.PendingLostCleanup {
		if e.WorkerID == workerID && e.ProviderID == providerID && e.ProviderHandle == handle {
			h.PendingLostCleanup = append(h.PendingLostCleanup[:i:i], h.PendingLostCleanup[i+1:]...)
			if len(h.PendingLostCleanup) == 0 {
				h.PendingLostCleanup = nil
			}
			return e, true
		}
	}
	return LostWorkerCleanup{}, false
}
