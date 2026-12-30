package api

import (
	"context"
	"errors"
	"fmt"
	"github.com/eutelic/runnerhub/internal/agent"
	"github.com/eutelic/runnerhub/internal/auth"
	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/provider"
	"github.com/eutelic/runnerhub/internal/scheduler"
	"github.com/eutelic/runnerhub/internal/store"
	"github.com/eutelic/runnerhub/internal/telemetry"
	"slices"
	"strings"
	"time"
)

// handleSpecialAgentResult routes host-scoped command acknowledgements before
// worker lifecycle updates; neither command represents a normal worker event.
func (s *Service) handleSpecialAgentResult(ctx context.Context, hostID string, res agent.CommandResult) (bool, error) {
	rec, err := s.Store.GetCommand(ctx, res.CommandID)
	if err != nil {
		return false, nil
	}
	switch rec.Command.Type {
	case agent.CommandUpdateAgent:
		return true, s.handleAgentUpdaterLaunchResult(ctx, rec, hostID, res)
	case agent.CommandHostPortProbe:
		return true, s.handleHostPortProbeResult(ctx, rec, hostID, res)
	case agent.CommandHostDiagnostics:
		return true, s.handleHostDiagnosticsResult(ctx, rec, hostID, res)
	case agent.CommandWakeHost:
		return true, s.handleWakeHostResult(ctx, rec, hostID, res)
	case agent.CommandSleepHost:
		return true, s.handleSleepHostResult(ctx, rec, hostID, res)
	}
	return false, nil
}

const (
	providerExitedBeforeRunnable     = "provider exited before worker reached a runnable state"
	providerDisappearedBeforeCleanup = "provider worker disappeared before cleanup"
	// memoryKillBeforeRunnerFinished only matters if the job failed, so a
	// success reported by GitHub clears it.
	memoryKillBeforeRunnerFinished = "a process in the worker ran out of memory, but the runner itself finished; if the job failed, raise the pool's memory limit"
)

// runnerFinishedAfterMemoryKill reports whether the runner ended normally
// although the kernel killed another process in the worker. A Docker-in-Docker
// sidecar that ended is something else: the runner needed it.
func runnerFinishedAfterMemoryKill(state provider.WorkerState) bool {
	return state.State == core.WorkerFailed && state.OOMKilled && state.ExitCode != nil && *state.ExitCode == 0 &&
		state.SafeDetail == "container exited; OOM killed"
}

// maxConsecutiveInspectFailures bounds how long a worker may stay unobservable.
// Providers report definitive outcomes (exited, absent, failed) as states, so an
// inspect error only means the provider could not be queried right now. At the
// default 15s reconcile interval this is roughly two minutes.
const maxConsecutiveInspectFailures = 8

// handleInspectUnavailable records a failed provider inspection. A live worker
// keeps its state; once the streak reaches maxConsecutiveInspectFailures the
// worker fails and cleanup is queued. Every write is conditional on the worker
// snapshot it was derived from, so a concurrent transition (for example a
// GitHub-confirmed completion) is never overwritten; on conflict the worker is
// reloaded and re-evaluated.
func (s *Service) handleInspectUnavailable(ctx context.Context, hostID string, wk core.Worker, res agent.CommandResult, now time.Time) error {
	const attempts = 3
	for attempt := range attempts {
		if attempt > 0 {
			latest, err := s.Store.GetWorker(ctx, wk.ID)
			if err != nil {
				return err
			}
			wk = latest
		}
		switch wk.State {
		case core.WorkerRegistering, core.WorkerReady, core.WorkerBusy:
		default:
			// A late inspection error for a worker that is already terminal or
			// being cleaned up carries no lifecycle information.
			return nil
		}
		// Only the last counted command needs remembering: the agent redelivers a
		// result until it is acknowledged, and no newer inspect for this worker can
		// be queued while an earlier one is unacknowledged. A delayed duplicate that
		// arrives after acknowledgement is dropped by applyAgentWorkerResult.
		if res.CommandID != "" && wk.LastInspectFailureCommandID == res.CommandID {
			// The agent redelivered a result that was already counted (for
			// example after a failed acknowledgement).
			return nil
		}
		next := wk
		next.InspectFailures++
		next.LastInspectFailureCommandID = res.CommandID
		next.UpdatedAt, next.AgentHeardAt = now, now
		failing := next.InspectFailures >= maxConsecutiveInspectFailures
		if failing {
			next.State = core.WorkerFailed
			next.FailureReason = truncate(fmt.Sprintf(core.InspectionLostReasonPrefix+"%d consecutive times: %s", next.InspectFailures, res.SafeError))
			next.FailedAt = now
		}
		saved, err := s.Store.UpdateWorkerIfUnchanged(ctx, wk, next)
		if err != nil {
			return err
		}
		if !saved {
			continue
		}
		if !failing {
			_ = s.Store.AppendAudit(ctx, core.AuditEvent{Actor: "agent:" + hostID, Action: "inspect_unavailable", ResourceType: "worker", ResourceID: next.ID, Result: "retry", SafeDetail: truncate(fmt.Sprintf("inspection %d/%d failed: %s", next.InspectFailures, maxConsecutiveInspectFailures, res.SafeError))})
			return nil
		}
		_ = s.Store.AppendAudit(ctx, core.AuditEvent{Actor: "agent:" + hostID, Action: "command_result", ResourceType: "worker", ResourceID: next.ID, Result: "error", SafeDetail: next.FailureReason})
		return s.enqueueTerminalCleanup(ctx, &next)
	}
	// Persistent contention: drop this sample. The next reconcile pass inspects
	// the worker again.
	return nil
}

// agentHeardInterval matches how often an agent renews the lease of a command
// it is still running.
const agentHeardInterval = 15 * time.Second

// noteAgentHeard records that an agent is still running a command for a worker.
// An inspection that hangs with its runtime never reports a result, so this can
// be the only sign that the host is alive. Heartbeats say the same, so nothing
// is written while they arrive.
func (s *Service) noteAgentHeard(ctx context.Context, hostID, commandID string) error {
	now := time.Now().UTC()
	host, err := s.Store.GetHost(ctx, hostID)
	if err != nil || now.Sub(host.LastSeenAt) < agentHeardInterval {
		return err
	}
	rec, err := s.Store.GetCommand(ctx, commandID)
	if err != nil {
		return err
	}
	for range 3 {
		wk, err := s.Store.GetWorker(ctx, rec.Command.WorkerID)
		if errors.Is(err, store.ErrNotFound) {
			return nil // The command is for the host, not for a worker.
		}
		if err != nil || wk.State == core.WorkerDeleted {
			return err
		}
		next := wk
		next.AgentHeardAt = now
		if saved, err := s.Store.UpdateWorkerIfUnchanged(ctx, wk, next); err != nil || saved {
			return err
		}
	}
	return errAgentWorkerChanged
}

func (s *Service) HandleAgentResult(ctx context.Context, hostID string, res agent.CommandResult) error {
	if handled, err := s.handleSpecialAgentResult(ctx, hostID, res); handled {
		return err
	}
	res = publicAgentResult(hostID, res)
	s.scaleEventMu.Lock()
	defer s.scaleEventMu.Unlock()
	for range 3 {
		wk, err := s.Store.GetWorker(ctx, res.WorkerID)
		if err != nil {
			return err
		}
		// The hub checked the command before taking scaleEventMu. Recheck
		// after waiting and on each retry against a fresh worker snapshot.
		var rec store.CommandRecord
		if res.CommandID != "" {
			rec, err = s.Store.GetCommand(ctx, res.CommandID)
			if errors.Is(err, store.ErrNotFound) {
				// An unrelated or already pruned command cannot change the worker.
				return nil
			}
			if err != nil {
				return err
			}
		}
		err = s.applyAgentWorkerResult(ctx, hostID, wk, rec, res)
		if !errors.Is(err, errAgentWorkerChanged) {
			return err
		}
	}
	return errAgentWorkerChanged
}

var errAgentWorkerChanged = errors.New("worker changed while applying agent result")

func (s *Service) saveAgentWorkerResult(ctx context.Context, before, after core.Worker) error {
	saved, err := s.Store.UpdateWorkerIfUnchanged(ctx, before, after)
	if err == nil && !saved {
		return errAgentWorkerChanged
	}
	return err
}

func (s *Service) applyAgentWorkerResult(ctx context.Context, hostID string, wk core.Worker, rec store.CommandRecord, res agent.CommandResult) error {
	if !wk.HostLostAt.IsZero() {
		// A result already in flight when the host was abandoned cannot
		// release or re-activate an unverified resource.
		return nil
	}
	before := wk
	if res.State != nil && providerRemovalConfirmed(wk) {
		// An inspection sampled before the delete acknowledgement can arrive late.
		return nil
	}
	now := time.Now().UTC()
	if !rec.AckedAt.IsZero() {
		// Only a genuinely expired create can reveal a resource that
		// cleanup never saw. Never pass a replay into normal transitions.
		if rec.Command.Type != agent.CommandCreate || !rec.Expired || res.Handle == nil ||
			wk.ProviderHandle != "" || wk.CleanupOutcome != "" || wk.ProviderGoneBeforeCleanup {
			return nil
		}
		wk.UpdatedAt = now
		_, err := s.cleanupLateWorkerCreate(ctx, hostID, before, &wk, rec, res)
		return err
	}
	if !res.OK && rec.Command.Type == agent.CommandInspect {
		return s.handleInspectUnavailable(ctx, hostID, wk, res, now)
	}
	wk.UpdatedAt, wk.AgentHeardAt = now, now
	recordJobDiagnostics(&wk, res.JobDiagnostics, now)
	if res.OK && res.State != nil {
		wk.InspectFailures = 0
		wk.LastInspectFailureCommandID = ""
	}
	if res.Handle != nil {
		if handled, err := s.cleanupLateWorkerCreate(ctx, hostID, before, &wk, rec, res); handled {
			return err
		}
		if wk.ProviderHandle == "" || res.OK {
			wk.ProviderHandle = res.Handle.ProviderID
		}
	}
	if !res.OK {
		if rec.Command.Type == agent.CommandCreate && !isCleanupPhase(wk.State) {
			wk.CreateFailed = true
			wk.ImagePullTimedOut = strings.HasPrefix(res.SafeError, imagePullTimeoutReason)
		}
		return s.handleFailedAgentResult(ctx, hostID, before, wk, res)
	}
	terminal, absentBeforeCleanup := applySuccessfulProviderObservation(&wk, res, now)
	// Match and record the outcome while the current provider handle is still
	// available. ConfirmProviderRemoval clears it after the identity check.
	s.applyProviderDeleteOutcome(ctx, hostID, &wk, res)
	if isProviderDeleteAck(wk.State, res) && s.providerDeleteCommandForWorker(ctx, hostID, wk, res) {
		wk.ConfirmProviderRemoval()
	}
	if err := s.saveAgentWorkerResult(ctx, before, wk); err != nil {
		return err
	}
	if err := s.recordProviderDeleteResult(ctx, hostID, res); err != nil {
		return err
	}
	if absentBeforeCleanup {
		s.auditProviderAbsent(ctx, hostID, wk)
	}
	if terminal {
		_ = s.maybeAutoTunePool(ctx, wk.PoolID)
		return s.enqueueTerminalCleanup(ctx, &wk)
	}
	return nil
}

// recordJobDiagnostics keeps the first usable capture for a worker that was
// given a job. A later delete result can replace a capture without logs.
func recordJobDiagnostics(wk *core.Worker, d *core.JobDiagnostics, now time.Time) {
	if d == nil || wk.JobDiagnostics != nil && (wk.JobDiagnostics.Dropped == "" || d.Dropped != "") {
		return
	}
	if !d.JobProcessSeen && wk.StartedAt.IsZero() && wk.State != core.WorkerBusy {
		return
	}
	kept := *d
	if !kept.Valid() {
		kept = core.JobDiagnostics{Trigger: core.JobDiagnosticsRunnerLost}
		if slices.Contains([]string{core.JobDiagnosticsNonZeroExit, core.JobDiagnosticsOOMKilled, core.JobDiagnosticsDinDExited, core.JobDiagnosticsWorkerCrashed}, d.Trigger) {
			kept.Trigger = d.Trigger
		}
		kept.Drop(core.JobDiagnosticsRejected)
	}
	// Whole seconds keep the stored text sortable for retention.
	kept.CapturedAt = now.UTC().Truncate(time.Second)
	wk.JobDiagnostics = &kept
}

// visibleJobDiagnostics returns a worker's capture only to operators and
// administrators. Redaction cannot recognize every secret.
func visibleJobDiagnostics(ctx context.Context, wk core.Worker) *core.JobDiagnostics {
	if !auth.PrincipalFrom(ctx).AtLeast(auth.RoleOperator) {
		return nil
	}
	return wk.JobDiagnostics
}

// checkRunnerStartup discards startup messages printed by a job and returns
// the version if GitHub refused the runner as too old.
func checkRunnerStartup(wk core.Worker, state *provider.WorkerState) (*provider.WorkerState, string) {
	version, refused := core.DeprecatedRunnerVersion(state.SafeDetail)
	if state.State != core.WorkerFailed || (!refused && !provider.IsRunnerStartupFailure(state.SafeDetail)) {
		return state, ""
	}
	if !wk.HasJobEvidence() && wk.State != core.WorkerBusy && (refused || !wk.RegistrationObserved && wk.RegisteredAt.IsZero()) {
		return state, version
	}
	exited := *state
	exited.SafeDetail = "runner exited"
	if exited.ExitCode != nil && *exited.ExitCode == 0 && !exited.OOMKilled {
		exited.State = core.WorkerCompleted
	}
	return &exited, ""
}

func applySuccessfulProviderObservation(wk *core.Worker, res agent.CommandResult, now time.Time) (terminal, absentBeforeCleanup bool) {
	if res.Handle != nil {
		if core.CanTransitionWorker(wk.State, core.WorkerStarting) {
			wk.State = core.WorkerStarting
		}
		if core.CanTransitionWorker(wk.State, core.WorkerRegistering) {
			wk.State = core.WorkerRegistering
		}
		if wk.State == core.WorkerRegistering && wk.RegistrationStartedAt.IsZero() {
			wk.RegistrationStartedAt = now
		}
	}
	if res.State != nil {
		var refusedVersion string
		res.State, refusedVersion = checkRunnerStartup(*wk, res.State)
		if res.State.State != core.WorkerDeleted {
			wk.ProviderSeenAt = now
		}
		terminalSample := res.State.State == core.WorkerCompleted || res.State.State == core.WorkerFailed
		recordWorkerUsage(wk, res.State.Usage, now, (wk.State == core.WorkerBusy && wk.CompletedAt.IsZero()) || (terminalSample && !wk.StartedAt.IsZero()))
		preJob := wk.StartedAt.IsZero() && wk.State != core.WorkerBusy && wk.State != core.WorkerCompleted
		wk.ProviderExitCode = res.State.ExitCode
		wk.ProviderOOMKilled = res.State.OOMKilled
		if preJob && strings.TrimSpace(res.State.Diagnostics) != "" {
			wk.ProviderDiagnostics = res.State.Diagnostics
		}
		memoryKill := runnerFinishedAfterMemoryKill(*res.State)
		switch {
		case res.State.State == core.WorkerCompleted, memoryKill && core.ExplicitSuccess(wk.JobResult):
			terminal = applyCleanProviderExit(wk, now)
		case memoryKill:
			wk.State = core.WorkerFailed
			wk.FailureReason = memoryKillBeforeRunnerFinished
			wk.FailedAt = now
			terminal = true
		case res.State.State == core.WorkerFailed:
			wk.State = core.WorkerFailed
			wk.FailureReason = truncate(res.State.SafeDetail)
			wk.FailedAt = now
			if refusedVersion != "" {
				wk.RefusedRunnerVersion = refusedVersion
			} else if res.State.ExitCode != nil && !provider.IsRunnerStartupFailure(wk.FailureReason) {
				wk.FailureReason = truncate(fmt.Sprintf("%s (exit code %d)", wk.FailureReason, *res.State.ExitCode))
			}
			terminal = true
		case res.State.State == core.WorkerDeleted:
			terminal = applyProviderAbsent(wk, now)
			absentBeforeCleanup = terminal
		}
	}
	return terminal, absentBeforeCleanup
}

func (s *Service) handleFailedAgentResult(ctx context.Context, hostID string, before, wk core.Worker, res agent.CommandResult) error {
	if providerRemovalConfirmed(before) {
		return s.recordProviderDeleteResult(ctx, hostID, res)
	}
	if s.providerDeleteCommand(ctx, hostID, res) {
		if !isCleanupPhase(wk.State) || !s.providerDeleteCommandForWorker(ctx, hostID, wk, res) {
			return s.recordProviderDeleteResult(ctx, hostID, res)
		}
		return s.handleFailedProviderDelete(ctx, hostID, before, wk, res)
	}
	if wk.JobResult != "" {
		// The job finished before its create was reported as failed. Without a
		// handle there is nothing to remove, and the job's result stands.
		return nil
	}
	wk.State = core.WorkerFailed
	wk.FailureReason = truncate(res.SafeError)
	wk.FailedAt = wk.UpdatedAt
	s.applyProviderDeleteOutcome(ctx, hostID, &wk, res)
	if err := s.saveAgentWorkerResult(ctx, before, wk); err != nil {
		return err
	}
	_ = s.Store.AppendAudit(ctx, core.AuditEvent{Actor: "agent:" + hostID, Action: "command_result", ResourceType: "worker", ResourceID: wk.ID, Result: "error", SafeDetail: wk.FailureReason})
	if err := s.recordProviderDeleteResult(ctx, hostID, res); err != nil {
		return err
	}
	return s.enqueueTerminalCleanup(ctx, &wk)
}

func isCleanupPhase(state core.WorkerState) bool {
	return state == core.WorkerCleanupPending || state == core.WorkerDeleting
}

const (
	cleanupRetryInitial = 30 * time.Second
	cleanupRetryMaximum = 30 * time.Minute
)

// CleanupRetryBackoff is the exponential delay (30s doubling, capped at 30m)
// before the nth failed provider delete is retried.
func CleanupRetryBackoff(attempt int) time.Duration {
	if attempt < 1 {
		attempt = 1
	}
	return min(cleanupRetryInitial<<min(attempt-1, 6), cleanupRetryMaximum)
}

// handleFailedProviderDelete records a failed provider delete without touching
// the worker's job outcome: the state stays in the cleanup phase, the error goes
// to CleanupError, and a persisted backoff schedules the reconciler's retry. An
// audit row is written only when the error changes, so a persistent failure
// does not grow the ledger on every attempt.
func (s *Service) handleFailedProviderDelete(ctx context.Context, hostID string, before, wk core.Worker, res agent.CommandResult) error {
	cleanupErr := truncate(res.SafeError)
	changed := wk.CleanupError != cleanupErr || wk.CleanupOutcome != core.CleanupOutcomeFailed
	attempts := 1
	if wk.CleanupRetry != nil {
		if res.CommandID != "" && wk.CleanupRetry.LastCommandID == res.CommandID {
			// Duplicate delivery of an already-counted failure that raced
			// ahead of the hub's ack: do not bump attempts or backoff again.
			return s.recordProviderDeleteResult(ctx, hostID, res)
		}
		attempts = wk.CleanupRetry.Attempts + 1
	}
	wk.State = core.WorkerCleanupPending
	wk.CleanupOutcome = core.CleanupOutcomeFailed
	wk.CleanupError = cleanupErr
	wk.CleanupRetry = &core.ProviderCleanupRetry{Attempts: attempts, NextAttemptAt: wk.UpdatedAt.Add(CleanupRetryBackoff(attempts)).UTC(), LastCommandID: res.CommandID}
	if err := s.saveAgentWorkerResult(ctx, before, wk); err != nil {
		return err
	}
	if changed {
		_ = s.Store.AppendAudit(ctx, core.AuditEvent{Actor: "agent:" + hostID, Action: "command_result", ResourceType: "worker", ResourceID: wk.ID, Result: "error", SafeDetail: "provider delete failed: " + cleanupErr})
	}
	return s.recordProviderDeleteResult(ctx, hostID, res)
}

func isProviderDeleteAck(state core.WorkerState, res agent.CommandResult) bool {
	return res.Handle == nil && res.State == nil &&
		(state == core.WorkerCleanupPending || state == core.WorkerDeleting)
}

func providerRemovalConfirmed(wk core.Worker) bool {
	return wk.State == core.WorkerDeleted || (wk.ProviderHandle == "" &&
		(wk.State == core.WorkerCleanupPending || wk.State == core.WorkerDeleting) &&
		(wk.CleanupOutcome == core.CleanupOutcomeRemoved || wk.CleanupOutcome == core.CleanupOutcomeAlreadyGone))
}

// applyProviderAbsent handles an inspection that found no provider worker. It
// reports whether the resource vanished before RunnerHub queued cleanup; that
// case is recorded as cleanup outcome "already-gone", separately from the job
// outcome, which a later matching listener completion can still supply.
func applyProviderAbsent(wk *core.Worker, now time.Time) bool {
	switch {
	case wk.State == core.WorkerCleanupPending || wk.State == core.WorkerDeleting:
		wk.ConfirmProviderRemoval()
		if wk.CleanupOutcome != core.CleanupOutcomeRemoved {
			// Inspection, not the delete command, saw the resource gone.
			wk.CleanupOutcome = core.CleanupOutcomeAlreadyGone
		}
		return false
	case wk.State == core.WorkerCompleted && wk.JobResult != "" && wk.JobSucceeded():
		// GitHub completion can race provider inspection before terminal cleanup is queued.
		// Preserve the successful job result and queue idempotent deletion so providers
		// can still remove dependent resources (for example a DinD sidecar).
		wk.State = core.WorkerCleanupPending
	default:
		wk.State = core.WorkerFailed
		wk.FailureReason = providerDisappearedBeforeCleanup
		wk.FailedAt = now
	}
	// Kept separately from FailureReason, which a later cleanup error may
	// overwrite, so a matching listener completion can still record the job.
	wk.ProviderGoneBeforeCleanup = true
	if wk.JobResult == "" {
		wk.ProviderGoneAt = now
	}
	wk.CleanupOutcome = core.CleanupOutcomeAlreadyGone
	wk.CleanupError = ""
	wk.CleanupRetry = nil
	return true
}

// auditProviderAbsent records the disappearance as a provider observation so a
// timeline can tell it apart from a provider cleanup failure.
func (s *Service) auditProviderAbsent(ctx context.Context, hostID string, wk core.Worker) {
	job := "pending"
	if r := strings.ToLower(strings.TrimSpace(wk.JobResult)); r != "" && githubJobIDPattern.MatchString(r) {
		job = r
	} else if wk.StartedAt.IsZero() {
		job = "not-started"
	}
	_ = s.Store.AppendAudit(ctx, core.AuditEvent{Actor: "agent:" + hostID, Action: "provider_worker_absent", ResourceType: "worker",
		ResourceID: wk.ID, Result: "observed", SafeDetail: providerDisappearedBeforeCleanup + "; job_outcome=" + job})
}

// providerDeleteCommand reports whether res answers a durable delete command
// that this host's agent was given for this worker.
func (s *Service) providerDeleteCommand(ctx context.Context, hostID string, res agent.CommandResult) bool {
	if s.Store == nil || res.CommandID == "" {
		return false
	}
	rec, err := s.Store.GetCommand(ctx, res.CommandID)
	return err == nil && rec.Command.Type == agent.CommandDelete && rec.HostID == hostID && rec.Command.WorkerID == res.WorkerID
}

// providerDeleteCommandForWorker also fences the physical resource identity.
// A delete for a stale container on the same host must not release the
// current worker's reservation.
func (s *Service) providerDeleteCommandForWorker(ctx context.Context, hostID string, wk core.Worker, res agent.CommandResult) bool {
	if !s.providerDeleteCommand(ctx, hostID, res) {
		return false
	}
	rec, err := s.Store.GetCommand(ctx, res.CommandID)
	if err != nil {
		return false
	}
	if rec.Command.Provider != "" && rec.Command.Provider != wk.ProviderID {
		return false
	}
	return rec.Command.Handle == nil || rec.Command.Handle.ProviderID == wk.ProviderHandle
}

// applyProviderDeleteOutcome records the durable cleanup outcome from an
// authenticated delete result. A resource already gone before cleanup keeps
// that outcome when the idempotent delete succeeds.
func (s *Service) applyProviderDeleteOutcome(ctx context.Context, hostID string, wk *core.Worker, res agent.CommandResult) {
	if !s.providerDeleteCommandForWorker(ctx, hostID, *wk, res) {
		return
	}
	switch {
	case !res.OK:
		wk.CleanupOutcome = core.CleanupOutcomeFailed
	case wk.CleanupOutcome != core.CleanupOutcomeAlreadyGone:
		wk.CleanupOutcome = core.CleanupOutcomeRemoved
	}
	if res.OK {
		wk.CleanupError = ""
		wk.CleanupRetry = nil
	}
}

func applyCleanProviderExit(wk *core.Worker, now time.Time) bool {
	switch wk.State {
	case core.WorkerDeleting:
		return false
	case core.WorkerCleanupPending, core.WorkerCompleted:
		return true
	}
	if core.CanTransitionWorker(wk.State, core.WorkerCompleted) {
		wk.State = core.WorkerCompleted
		if wk.CompletedAt.IsZero() {
			wk.CompletedAt = now
		}
	} else {
		wk.State = core.WorkerFailed
		wk.FailureReason = providerExitedBeforeRunnable
		wk.FailedAt = now
	}
	return true
}

func (s *Service) cleanupLateWorkerCreate(ctx context.Context, hostID string, before core.Worker, wk *core.Worker, command store.CommandRecord, res agent.CommandResult) (bool, error) {
	switch wk.State {
	case core.WorkerFailed, core.WorkerCompleted, core.WorkerCleanupPending, core.WorkerDeleting, core.WorkerDeleted:
	default:
		return false, nil
	}
	handle := res.Handle.ProviderID
	if command.Command.Type != agent.CommandCreate || command.HostID != hostID || wk.HostID != hostID ||
		command.Command.WorkerID != wk.ID || strings.TrimSpace(handle) == "" {
		return true, errors.New("late worker create result identity mismatch")
	}
	if wk.ProviderHandle != "" && wk.ProviderHandle != handle {
		if res.OK {
			return true, errors.New("late worker create refers to a different provider resource")
		}
		handle = wk.ProviderHandle
	}
	if !res.OK && wk.FailureReason == "" && wk.JobResult == "" {
		wk.FailureReason = truncate(res.SafeError)
		wk.FailedAt = wk.UpdatedAt
	}
	if wk.State == core.WorkerDeleting && wk.ProviderHandle == handle {
		return true, nil
	}
	// The authenticated command proved that a resource exists after the
	// worker became terminal. Reserve it again until provider deletion returns.
	wk.State = core.WorkerCleanupPending
	wk.ProviderHandle = handle
	wk.UnconfirmedCreate = false
	if err := s.saveAgentWorkerResult(ctx, before, *wk); err != nil {
		return true, err
	}
	return true, s.enqueueTerminalCleanup(ctx, wk)
}

// recordProviderDeleteResult captures an authenticated agent's response to a
// durable delete command. It does not claim independent Docker volume or
// filesystem reclamation; production acceptance still requires host inventories.
// recordProviderDeleteResult captures authenticated agent acknowledgements of
// provider Delete calls, not independent evidence of disk/volume reclamation.
// Durably claim the command before updating process-local counters: a callback
// replay after an ACK failure must not inflate metrics or duplicate audit rows.
func (s *Service) recordProviderDeleteResult(ctx context.Context, hostID string, res agent.CommandResult) error {
	if !s.providerDeleteCommand(ctx, hostID, res) {
		return nil
	}
	recorder, ok := s.Store.(store.ProviderDeleteResultRecorder)
	if !ok {
		return errors.New("provider deletion audit requires an idempotent recorder")
	}
	result := "agent_reported_failure"
	if res.OK {
		result = "agent_reported_success"
	}
	durationNanos := res.ProviderDeleteDurationNanos
	if durationNanos <= 0 || durationNanos > int64(24*time.Hour) {
		durationNanos = 0
	}
	detail := "provider delete result; command_id=" + res.CommandID + "; duration unavailable from agent"
	if durationNanos > 0 {
		detail = fmt.Sprintf("provider delete result; command_id=%s; agent_duration_ns=%d", res.CommandID, durationNanos)
	}
	inserted, err := recorder.RecordProviderDeleteResult(ctx, res.CommandID, hostID, res.WorkerID, core.AuditEvent{
		Actor: "agent:" + hostID, Action: "provider_delete_result", ResourceType: "worker", ResourceID: res.WorkerID, Result: result, SafeDetail: detail,
	})
	if err != nil {
		return err
	}
	if inserted && s.Metrics != nil {
		s.Metrics.ProviderDeletion(res.OK, time.Duration(durationNanos))
	}
	return nil
}
func normalizeCompletionTime(started, completed, observed time.Time) time.Time {
	if completed.IsZero() || started.IsZero() || !completed.Before(started) {
		return completed
	}
	// Job-start callbacks are observed locally while GitHub supplies FinishTime.
	// Small delivery/clock skew can otherwise create impossible negative runtimes.
	if observed.After(started) {
		return observed
	}
	return started
}
func workerUsageSampleValid(wk *core.Worker, cpu, memory, envelopeCPU, envelopeMemory int64) bool {
	if wk == nil {
		return false
	}
	factor := int64(1)
	if wk.Isolation == core.IsolationContainerDinD && !wk.AggregateResources {
		factor = 2
	}
	if limit := wk.Resources.CPUMillis; limit > 0 {
		tolerance := int64(250)
		if limit/10 > tolerance {
			tolerance = limit / 10
		}
		if cpu > limit*factor+tolerance*factor {
			return false
		}
		if envelopeCPU > 0 && envelopeCPU > limit+tolerance {
			return false
		}
	}
	if limit := wk.Resources.MemoryBytes; limit > 0 {
		tolerance := int64(512 << 20)
		if limit/10 > tolerance {
			tolerance = limit / 10
		}
		if memory > limit*factor+tolerance*factor {
			return false
		}
		if envelopeMemory > 0 && envelopeMemory > limit+tolerance {
			return false
		}
	}
	return true
}
func recordWorkerUsage(wk *core.Worker, usage *provider.WorkerUsage, at time.Time, countSample bool) {
	if wk == nil || usage == nil {
		return
	}
	cpu := usage.CPUMillis
	if cpu < 0 {
		cpu = 0
	}
	memory := usage.MemoryBytes
	if memory < 0 {
		memory = 0
	}
	envelopeCPU := usage.EnvelopeCPUMillis
	if envelopeCPU < 0 {
		envelopeCPU = 0
	}
	envelopeMemory := usage.EnvelopeMemoryBytes
	if envelopeMemory < 0 {
		envelopeMemory = 0
	}
	wk.Usage.UpdatedAt = at
	if usage.AggregateResources {
		wk.Usage.AggregateResources = true
	}
	if !workerUsageSampleValid(wk, cpu, memory, envelopeCPU, envelopeMemory) {
		return
	}
	wk.Usage.CurrentCPUMillis = cpu
	wk.Usage.CurrentMemoryBytes = memory
	if !countSample {
		return
	}
	n := wk.Usage.Samples
	wk.Usage.AverageCPUMillis = rollingAverage(wk.Usage.AverageCPUMillis, cpu, n)
	wk.Usage.AverageMemoryBytes = rollingAverage(wk.Usage.AverageMemoryBytes, memory, n)
	if cpu > wk.Usage.PeakCPUMillis {
		wk.Usage.PeakCPUMillis = cpu
	}
	peakMemory := memory
	if usage.AggregateResources && envelopeMemory > peakMemory {
		peakMemory = envelopeMemory
	}
	if peakMemory > wk.Usage.PeakMemoryBytes {
		wk.Usage.PeakMemoryBytes = peakMemory
	}
	if wk.Isolation != core.IsolationContainerDinD {
		if envelopeCPU <= 0 {
			envelopeCPU = cpu
		}
		if envelopeMemory <= 0 {
			envelopeMemory = memory
		}
	}
	if envelopeCPU > wk.Usage.PeakEnvelopeCPUMillis {
		wk.Usage.PeakEnvelopeCPUMillis = envelopeCPU
	}
	if envelopeMemory > wk.Usage.PeakEnvelopeMemoryBytes {
		wk.Usage.PeakEnvelopeMemoryBytes = envelopeMemory
	}
	if n < ^uint64(0) {
		wk.Usage.Samples = n + 1
	}
}

// cappedResourceRecommendation applies the concurrency-derived CPU ceiling,
// computed against the recommended RAM so memory-limited domains are honoured.
func cappedResourceRecommendation(p core.RunnerPool, workers []core.Worker, hosts []core.Host) telemetry.ResourceRecommendation {
	rec := telemetry.RecommendResources(p, workers)
	sized := p
	sized.Resources.MemoryBytes = rec.Recommended.MemoryBytes
	ceiling, known := scheduler.AutoSizeCPUCeiling(hosts, sized)
	telemetry.ApplyCPUCeiling(&rec, ceiling, known)
	if scheduler.CPUOvercommitConfigured(hosts, p) {
		telemetry.HoldCPUDecrease(&rec)
	}
	return rec
}

func (s *Service) maybeAutoTunePool(ctx context.Context, poolID string) error {
	s.poolMutationMu.Lock()
	defer s.poolMutationMu.Unlock()
	p, err := s.Store.GetPool(ctx, poolID)
	if err != nil {
		return err
	}
	if !p.AutoTuneResources {
		return nil
	}
	workers, err := s.listSizingHistory(ctx, p)
	if err != nil {
		return err
	}
	hosts, err := s.Store.ListHosts(ctx)
	if err != nil {
		return err
	}
	now := time.Now()
	hosts = scheduler.HostsWithFreshCapacity(hosts, now)
	rec := cappedResourceRecommendation(p, workers, hosts)
	if !rec.Ready {
		return nil
	}
	if rec.Recommended.CPUMillis == p.Resources.CPUMillis && rec.Recommended.MemoryBytes == p.Resources.MemoryBytes {
		return nil
	}
	candidate := p
	candidate.Resources.CPUMillis = rec.Recommended.CPUMillis
	candidate.Resources.MemoryBytes = rec.Recommended.MemoryBytes
	// Use admission's placement-domain capacity (not one agent's raw report)
	// so a learned size is never saved that the scheduler cannot place. A host
	// that is only closed by its schedule can run it later.
	fits := false
	for _, decision := range scheduler.EvaluateHosts(core.IgnoreAvailability(hosts), nil, candidate) {
		if decision.Reason == "" {
			fits = true
			break
		}
	}
	if !fits {
		detail := "recommended CPU/RAM does not fit any compatible empty host"
		if scheduler.PoolHostsNotReporting(hosts, p, now) {
			detail = hostsNotReporting
		}
		_ = s.Store.AppendAudit(ctx, core.AuditEvent{Actor: "auto-tuner", Action: "auto_tune_resources", ResourceType: "pool", ResourceID: p.ID, Result: "skipped", SafeDetail: detail})
		return nil
	}
	if err := core.ValidateRunnerPoolUpdate(p, candidate); err != nil {
		return err
	}
	if err := s.Policy.ValidatePool(candidate); err != nil {
		return err
	}
	oldCPU, oldMemory := p.Resources.CPUMillis, p.Resources.MemoryBytes
	save := s.savePool
	if candidate.Scope.Kind == core.ScopeOrganization {
		// Fence in-flight organization admissions like an owner edit does.
		save = s.saveOrganizationPoolContext
	}
	if err := save(ctx, candidate); err != nil {
		return err
	}
	_ = s.Store.AppendAudit(ctx, core.AuditEvent{Actor: "auto-tuner", Action: "auto_tune_resources", ResourceType: "pool", ResourceID: p.ID, Result: "ok", SafeDetail: fmt.Sprintf("cpu=%dm->%dm memory=%d->%d jobs=%d confidence=%s", oldCPU, candidate.Resources.CPUMillis, oldMemory, candidate.Resources.MemoryBytes, rec.Jobs, rec.Confidence)})
	return nil
}
func (s *Service) enqueueTerminalCleanup(ctx context.Context, wk *core.Worker) error {
	if wk == nil || strings.TrimSpace(wk.ProviderHandle) == "" || s.Hub == nil {
		return nil
	}
	if wk.State != core.WorkerCleanupPending {
		if !core.CanTransitionWorker(wk.State, core.WorkerCleanupPending) {
			return nil
		}
		pending := *wk
		pending.State = core.WorkerCleanupPending
		if pending.CleanupOutcome == "" {
			pending.CleanupOutcome = core.CleanupOutcomePending
		}
		pending.UpdatedAt = time.Now().UTC()
		saved, err := s.Store.UpdateWorkerIfUnchanged(ctx, *wk, pending)
		if err != nil || !saved {
			return err
		}
		*wk = pending
	}
	if wk.CleanupRetry != nil && time.Now().Before(wk.CleanupRetry.NextAttemptAt) {
		return nil // The reconciler retries once the persisted backoff elapses.
	}
	h := provider.WorkerHandle{ProviderID: wk.ProviderHandle, HostID: wk.HostID}
	inserted, err := s.Hub.EnqueueReport(wk.HostID, agent.Command{Type: agent.CommandDelete, WorkerID: wk.ID, Provider: wk.ProviderID, Handle: &h})
	if err != nil || !inserted {
		return err
	}
	_ = s.Store.AppendAudit(ctx, core.AuditEvent{Actor: "control", Action: "cleanup_worker", ResourceType: "worker", ResourceID: wk.ID, Result: "queued", SafeDetail: loggedAgentReason("clean-up of worker "+wk.ID, wk.FailureReason)})
	return nil
}
