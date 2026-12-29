package api

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/eutelic/runnerhub/internal/agent"
	"github.com/eutelic/runnerhub/internal/auth"
	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/fleet"
	"github.com/eutelic/runnerhub/internal/scheduler"
	"github.com/eutelic/runnerhub/internal/store"
)

const (
	idleSleepInterval = time.Minute
	// sleepAnswerTimeout is how long a host stays closed to new work while its
	// agent has not answered a sleep request.
	sleepAnswerTimeout = time.Minute
	// idleSleepJobCountTTL is how old GitHub's count of available jobs may be.
	idleSleepJobCountTTL = autoWakeEvidenceTTL

	sleepNoteTime = "2006-01-02 15:04 MST"
	// unknownControlMachine is also what an operator needs to do about it.
	unknownControlMachine = "RunnerHub cannot tell whether it runs on this machine itself. If the control plane runs in a container, mount /etc/machine-id of its machine into the container read-only and set the control plane's RUNNERHUB_MACHINE_ID_FILE to that path"
)

// idleSleeper is the memory of idle sleep between passes. Losing it in a restart
// only makes hosts wait longer.
type idleSleeper struct {
	mu    sync.Mutex
	since map[string]time.Time // by host ID: nothing has kept it awake since
	holds map[string]string    // by host ID: what kept it awake in the last pass
}

// touch starts the host's idle time over. Every worker admission calls it, so a
// job that starts and ends between two passes counts too.
func (i *idleSleeper) touch(hostID string) {
	i.mu.Lock()
	defer i.mu.Unlock()
	delete(i.since, hostID)
}

// observe records what keeps the host awake, or "", and returns since when
// nothing has. That is never before the host's latest sleep request ended.
func (i *idleSleeper) observe(hostID, hold string, ended *core.SleepEnding, now time.Time) time.Time {
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.holds == nil {
		i.since, i.holds = map[string]time.Time{}, map[string]string{}
	}
	i.holds[hostID] = hold
	if hold != "" {
		delete(i.since, hostID)
		return now
	}
	if i.since[hostID].IsZero() {
		i.since[hostID] = now
	}
	if ended != nil && ended.At.After(i.since[hostID]) {
		i.since[hostID] = ended.At
	}
	return i.since[hostID]
}

func (i *idleSleeper) keepOnly(hosts map[string]bool) {
	i.mu.Lock()
	defer i.mu.Unlock()
	for id := range i.holds {
		if !hosts[id] {
			delete(i.holds, id)
			delete(i.since, id)
		}
	}
}

// note describes the last pass for the dashboard.
func (i *idleSleeper) note(h core.Host) string {
	switch {
	case h.State == core.HostArchived || h.Sleep != nil:
		return ""
	case h.IdleSleep == nil && !h.IdleSleepStoppedAt.IsZero():
		return "Turned off " + h.IdleSleepStoppedAt.UTC().Format(sleepNoteTime) + " because " + cmp.Or(h.IdleSleepStoppedReason, core.WakeTimedOut) + ". To use it again, an admin must turn it on after a wake has worked."
	case h.IdleSleep == nil:
		return ""
	}
	if err := h.IdleSleepSetup(); err != nil {
		return "Not possible now: " + err.Error() + "."
	}
	if h.State != core.HostOnline {
		return ""
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	hold, checked := i.holds[h.ID]
	switch since := i.since[h.ID]; {
	case hold != "":
		return "Kept awake: " + hold + "."
	case !checked || since.IsZero():
		return "Waiting for the next check, which runs every minute."
	default:
		note := fmt.Sprintf("Idle since %s; sleeps after %d minutes without work.", since.UTC().Format(sleepNoteTime), int(h.IdleSleepWait().Minutes()))
		if h.SleepEnded != nil && h.SleepEnded.Failures > 1 {
			note += fmt.Sprintf(" It waits longer because the last %d requests to sleep failed; see the audit log.", h.SleepEnded.Failures)
		}
		return note
	}
}

// RunIdleSleep suspends hosts that opted in and have had nothing to do.
func (s *Service) RunIdleSleep(ctx context.Context) {
	ticker := time.NewTicker(idleSleepInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		if err := s.idleSleepPass(ctx, func() time.Time { return time.Now().UTC() }); err != nil && ctx.Err() == nil {
			log.Printf("idle sleep: %v", err)
		}
	}
}

// idleSleepPass holds the admission lock, so no worker can be placed between
// the last look at a host and closing it to new work. The clock is read only
// after waiting for it: evidence from after that time does not count.
func (s *Service) idleSleepPass(ctx context.Context, clock func() time.Time) error {
	s.workerScheduleMu.Lock()
	defer s.workerScheduleMu.Unlock()
	now := clock()
	hosts, err := s.Store.ListHosts(ctx)
	if err != nil {
		return err
	}
	var errs []error
	enabled := map[string]bool{}
	for _, h := range hosts {
		if h.State == core.HostArchived {
			continue
		}
		if err := s.settleSleep(ctx, h, now); err != nil {
			errs = append(errs, fmt.Errorf("host %s: %w", h.ID, err))
			continue
		}
		if h.IdleSleep != nil {
			enabled[h.ID] = true
		}
	}
	s.idleSleep.keepOnly(enabled)
	for _, h := range hosts {
		if !enabled[h.ID] {
			continue
		}
		hold := s.idleSleepHold(ctx, h.ID, now, 0)
		since := s.idleSleep.observe(h.ID, hold, h.SleepEnded, now)
		if hold != "" || now.Sub(since) < h.IdleSleepWait() {
			continue
		}
		if err := s.requestSleep(ctx, h.ID, now); err != nil {
			errs = append(errs, fmt.Errorf("host %s: %w", h.ID, err))
		}
	}
	return errors.Join(errs...)
}

// settleSleep ends what no heartbeat or agent will: a failed wake and a sleep
// request without an answer.
func (s *Service) settleSleep(ctx context.Context, h core.Host, now time.Time) error {
	unanswered := func(h core.Host) bool {
		return h.Sleep != nil && h.Sleep.AcceptedAt.IsZero() &&
			(h.State == core.HostOffline || !core.Fresh(h.Sleep.RequestedAt, now, sleepAnswerTimeout))
	}
	probe := h
	if !probe.DropFailedWake(now) && !unanswered(h) {
		return nil
	}
	var wakeFailed, stopped, expired bool
	var failure string
	var request *core.SleepRequest
	_, err := s.mutateHost(ctx, h.ID, func(h *core.Host) error {
		enabled := h.IdleSleep != nil
		request, failure = h.Sleep, h.WakeFailure(now)
		wakeFailed, expired = h.DropFailedWake(now), unanswered(*h)
		stopped = enabled && h.IdleSleep == nil
		if expired {
			h.EndSleep(now, true)
		}
		if !wakeFailed && !expired {
			return errHostUnchanged
		}
		return nil
	})
	if errors.Is(err, errHostUnchanged) || errors.Is(err, store.ErrHostArchived) {
		return nil
	}
	if err != nil {
		return err
	}
	s.idleSleep.touch(h.ID)
	if request != nil {
		if err := s.Store.AckCommand(ctx, request.CommandID, now); err != nil && !errors.Is(err, store.ErrNotFound) {
			return err
		}
	}
	if wakeFailed {
		s.auditFailedWake(ctx, h.ID, failure, stopped)
	}
	if expired {
		s.auditSleep(ctx, "system", "end_host_sleep", h.ID, "error", "the agent did not answer the sleep request in time")
	}
	return nil
}

func (s *Service) auditSleep(ctx context.Context, actor, action, hostID, result, detail string) {
	_ = s.Store.AppendAudit(ctx, core.AuditEvent{Actor: actor, Action: action, ResourceType: "host", ResourceID: hostID, Result: result, SafeDetail: truncate(detail)})
}

// auditFailedWake records what DropFailedWake did. stopped means that it turned
// idle sleep off.
func (s *Service) auditFailedWake(ctx context.Context, hostID, failure string, stopped bool) {
	s.auditSleep(ctx, "system", "verify_host_wake", hostID, "error", failure+"; it does not sleep until a wake has worked")
	if stopped {
		s.auditSleep(ctx, "system", "clear_host_idle_sleep", hostID, "ok", "turned off because "+failure+"; an admin can turn it on again after a wake has worked")
	}
}

// requestSleep closes the host to new work, looks again, and only then asks its
// agent. The agent asks back before it suspends the machine, see
// handleSleepHostResult. The caller holds workerScheduleMu.
func (s *Service) requestSleep(ctx context.Context, hostID string, now time.Time) error {
	if s.Hub == nil {
		return errors.New("host agent command channel unavailable")
	}
	request := core.SleepRequest{RequestedAt: now, CommandID: "sleep-host-" + randomID()}
	h, err := s.mutateHost(ctx, hostID, func(h *core.Host) error {
		if h.IdleSleep == nil || h.Sleep != nil || h.IdleSleepHold(now) != "" {
			return errHostUnchanged
		}
		next := request
		h.Sleep = &next
		return nil
	})
	if errors.Is(err, errHostUnchanged) || errors.Is(err, store.ErrHostArchived) {
		return nil
	}
	if err != nil {
		return err
	}
	// The host is closed: finish even if the control plane is stopping.
	ctx = context.WithoutCancel(ctx)
	hold := s.idleSleepHold(ctx, hostID, now, 0)
	if hold == "" {
		err = s.Hub.Enqueue(hostID, agent.Command{ID: request.CommandID, WorkerID: request.CommandID, Provider: h.Provider, Type: agent.CommandSleepHost})
		if err != nil {
			hold = "the sleep command could not be queued"
		}
	}
	if hold != "" {
		s.idleSleep.observe(hostID, hold, nil, now)
		return errors.Join(err, s.cancelSleep(ctx, hostID, request.CommandID, err != nil))
	}
	s.auditSleep(ctx, "system", "request_host_sleep", hostID, "ok", fmt.Sprintf("idle for %d minutes", h.IdleSleep.AfterMinutes))
	return nil
}

// cancelSleep opens the host to new work again and withdraws the command. It
// never undoes a request that the agent has permission to carry out. failed is
// false if the host is simply needed.
func (s *Service) cancelSleep(ctx context.Context, hostID, commandID string, failed bool) error {
	_, err := s.mutateHost(ctx, hostID, func(h *core.Host) error {
		if h.Sleep == nil || h.Sleep.CommandID != commandID || !h.Sleep.AcceptedAt.IsZero() {
			return errHostUnchanged
		}
		if now := time.Now().UTC(); failed {
			h.EndSleep(now, true)
		} else {
			h.CancelSleep(now)
		}
		return nil
	})
	if errors.Is(err, errHostUnchanged) || errors.Is(err, store.ErrHostArchived) {
		err = nil
	}
	if ackErr := s.Store.AckCommand(ctx, commandID, time.Now().UTC()); !errors.Is(ackErr, store.ErrNotFound) {
		err = errors.Join(err, ackErr)
	}
	return err
}

// handleSleepHostResult decides whether the agent may suspend its machine now:
// it does so only if this returns nil for an OK result.
func (s *Service) handleSleepHostResult(ctx context.Context, rec store.CommandRecord, hostID string, res agent.CommandResult) error {
	if rec.HostID != hostID || rec.Command.WorkerID != res.WorkerID {
		return errors.New("sleep result identity mismatch")
	}
	s.workerScheduleMu.Lock()
	defer s.workerScheduleMu.Unlock()
	if err := ctx.Err(); err != nil {
		return err // The agent stopped waiting while admission was busy.
	}
	// From here on, finish even if the agent goes away.
	ctx = context.WithoutCancel(ctx)
	now := time.Now().UTC()
	h, err := s.Store.GetHost(ctx, hostID)
	if err != nil {
		return err
	}
	if h.Sleep == nil || h.Sleep.CommandID != rec.Command.ID || !h.Sleep.AcceptedAt.IsZero() {
		_ = s.Store.AckCommand(ctx, rec.Command.ID, now)
		return errors.New("the sleep request is over")
	}
	refuse := func(reason string, failed bool) error {
		s.idleSleep.observe(hostID, reason, nil, now)
		s.auditSleep(ctx, "agent:"+hostID, "sleep_host", hostID, "refused", reason)
		return s.cancelSleep(ctx, hostID, rec.Command.ID, failed)
	}
	res = publicAgentResult(hostID, res)
	if !res.OK {
		reason := cmp.Or(res.SafeError, "the agent did not say why")
		if res.SafeError == agent.UnsupportedCommandError {
			reason = "its agent is too old to suspend the machine; update it"
		}
		return refuse("its agent refused: "+reason, true)
	}
	hold := s.idleSleepHold(ctx, hostID, now, 1)
	late := !core.Fresh(h.Sleep.RequestedAt, now, sleepAnswerTimeout)
	if late {
		hold = "the agent answered too late"
	}
	if hold == "" {
		_, err = s.mutateHost(ctx, hostID, func(h *core.Host) error {
			if h.IdleSleep == nil || h.Sleep == nil || h.Sleep.CommandID != rec.Command.ID || !h.Sleep.AcceptedAt.IsZero() {
				return errHostUnchanged
			}
			if hold = h.IdleSleepHold(now); hold != "" {
				return errHostUnchanged
			}
			accepted := *h.Sleep
			accepted.AcceptedAt = now
			h.Sleep, h.Rejoin = &accepted, &core.RejoinCredential{Since: now}
			return nil
		})
		if err == nil {
			s.auditSleep(ctx, "agent:"+hostID, "sleep_host", hostID, "ok", "the agent may suspend the machine")
			return nil
		}
		hold = cmp.Or(hold, "the host just changed")
	}
	return errors.Join(errors.New("stay awake: "+hold), refuse(hold, late))
}

// idleSleepHold explains why the host must stay awake, or returns "". Anything
// that cannot be found out keeps it awake. pending is how many unanswered
// commands of the host are expected. The caller holds workerScheduleMu.
func (s *Service) idleSleepHold(ctx context.Context, hostID string, now time.Time, pending int) string {
	view, err := s.loadSleepView(ctx, now)
	if err != nil {
		return "its state could not be checked"
	}
	h, ok := view.byID[hostID]
	if !ok {
		return "it is not enrolled"
	}
	if h.IdleSleep == nil {
		return "idle sleep is off"
	}
	if hold := h.IdleSleepHold(now); hold != "" {
		return hold
	}
	if hold := s.machineHold(h, view); hold != "" {
		return hold
	}
	if hold := senderHold(h, view); hold != "" {
		return hold
	}
	if hold := s.maintenanceHold(ctx, h); hold != "" {
		return hold
	}
	counter, ok := s.Store.(store.PendingCommandCounter)
	if !ok {
		return "its pending commands cannot be counted"
	}
	if n, err := counter.CountPendingCommands(ctx, h.ID); err != nil {
		return "its pending commands could not be counted"
	} else if n != pending {
		return "its agent has pending commands"
	}
	return s.demandHold(h, view)
}

// sleepView is one consistent look at the fleet.
type sleepView struct {
	now     time.Time
	hosts   []core.Host
	byID    map[string]core.Host
	workers []core.Worker
	pools   []core.RunnerPool
	// refusals are the runner images that GitHub refuses.
	refusals map[string]core.RunnerRefusal
}

func (s *Service) loadSleepView(ctx context.Context, now time.Time) (sleepView, error) {
	view := sleepView{now: now, byID: map[string]core.Host{}}
	maintenance, err := s.maintenanceState(ctx)
	if err == nil && maintenance.Paused {
		err = errors.New("RunnerHub maintenance is in progress")
	}
	if err != nil {
		return view, err
	}
	if view.hosts, view.workers, err = s.Store.PlacementSnapshot(ctx); err != nil {
		return view, err
	}
	for _, h := range view.hosts {
		view.byID[h.ID] = h
	}
	if view.pools, err = s.Store.ListPools(ctx); err != nil {
		return view, err
	}
	view.refusals, err = s.runnerRefusals(ctx, now)
	return view, err
}

func hostName(h core.Host) string { return cmp.Or(h.Name, h.ID) }

// machineDoubt explains why b may be the same machine as a although that is not
// certain, or returns "". One ID in common is enough: suspending a machine with
// a job on it is worse than leaving one awake.
func machineDoubt(a, b []core.MachineFingerprint) string {
	switch core.SharedMachineID(a, b) {
	case core.MachineFingerprintDMIProductUUID:
		return "both report the same hardware ID but different machine IDs, like a machine and a container on it. If they are separate machines, their firmware does not have a unique product UUID, and idle sleep cannot be used"
	case core.MachineFingerprintMachineID:
		return "both report the same machine ID but different hardware IDs. If they are separate machines, one is probably a copy of the other: give one a new /etc/machine-id"
	}
	if core.ComparableMachines(a, b) {
		return ""
	}
	return "it reports no machine ID that can be compared with this host's; set RUNNERHUB_MACHINE_ID_FILE for its agent"
}

// machineHold covers everything else that runs on the host's machine. Only
// this host is closed to new work, so another agent there that is not offline
// keeps the machine awake even without a job.
func (s *Service) machineHold(h core.Host, view sleepView) string {
	switch {
	case core.SameMachine(h.MachineFingerprints, s.MachineFingerprints):
		return "the control plane runs on this machine"
	case !core.ComparableMachines(h.MachineFingerprints, s.MachineFingerprints):
		return unknownControlMachine
	}
	if doubt := machineDoubt(h.MachineFingerprints, s.MachineFingerprints); doubt != "" {
		return "the control plane may run on this machine: " + doubt
	}
	onMachine := map[string]bool{h.ID: true}
	for _, other := range view.hosts {
		if other.ID == h.ID || other.State == core.HostArchived {
			continue
		}
		if core.SameMachine(h.MachineFingerprints, other.MachineFingerprints) || scheduler.PlacementDomainKey(h) == scheduler.PlacementDomainKey(other) {
			if other.State != core.HostOffline {
				return "host " + hostName(other) + " runs on the same machine"
			}
			if len(other.PendingLostCleanup) > 0 {
				return "host " + hostName(other) + " on the same machine may still run a lost worker"
			}
			onMachine[other.ID] = true
			continue
		}
		switch doubt := machineDoubt(h.MachineFingerprints, other.MachineFingerprints); {
		case doubt == "":
		case other.State != core.HostOffline:
			return "host " + hostName(other) + " may run on the same machine: " + doubt
		case len(other.PendingLostCleanup) > 0, slices.ContainsFunc(view.workers, func(w core.Worker) bool { return w.HostID == other.ID }):
			return "offline host " + hostName(other) + " may run on the same machine and still have workers: " + doubt
		}
	}
	for _, w := range view.workers {
		if onMachine[w.HostID] {
			return "it has workers"
		}
	}
	return ""
}

// senderHold checks that the host which wakes h is awake and stays awake, and
// that h itself does not have to wake another host.
func senderHold(h core.Host, view sleepView) string {
	for _, other := range view.hosts {
		if other.State != core.HostArchived && other.WakeSettings != nil && other.WakeSettings.ViaHostID == h.ID {
			return "it sends the wake packet for host " + hostName(other)
		}
	}
	sender := view.byID[h.WakeSettings.ViaHostID]
	if reason := wakeSenderOffline(*h.WakeSettings, sender, view.now); reason != "" {
		return reason
	}
	name := "host " + hostName(sender) + ", which sends the wake packet,"
	switch u := sender.UnavailableAt(view.now); {
	case !core.Fresh(sender.LastSeenAt, view.now, time.Minute):
		return name + " has reported at an impossible time"
	case sender.State != core.HostOnline:
		return name + " is " + string(sender.State)
	case sender.IdleSleep != nil || sender.Sleep != nil:
		return name + " may go to sleep itself"
	case u != nil && u.Kind == core.UnavailableMaintenance:
		return name + " is " + u.Reason
	}
	return ""
}

// maintenanceHold covers agent updates and enrollments. An update that ended in
// an unknown state needs an operator, who needs the machine.
func (s *Service) maintenanceHold(ctx context.Context, h core.Host) string {
	if leases, ok := s.Store.(store.AgentUpdateLeaseStore); ok {
		lease, err := leases.GetAgentUpdateLease(ctx, h.ID)
		switch {
		case errors.Is(err, store.ErrNotFound):
		case err != nil:
			return "its agent updates could not be checked"
		case !store.AgentUpdateEnded(lease.State):
			return "an update of its agent is not over"
		}
	}
	operations, ok := s.operationStore()
	if !ok {
		return ""
	}
	recent, err := operations.ListOperations(ctx, 100)
	if err != nil {
		return "operations on it could not be checked"
	}
	for _, op := range recent {
		if (op.State == "queued" || op.State == "working" || op.State == "waiting") &&
			(op.HostID == h.ID || strings.EqualFold(op.Target, h.Name)) {
			return "an operation on it is in progress"
		}
	}
	return ""
}

// demandHold looks at every enabled pool that the host could serve, also while
// its schedule keeps new work off it.
func (s *Service) demandHold(h core.Host, view sleepView) string {
	h.Unavailable = nil
	// Queued work still needs this host when the short retry delay ends.
	h.RunnerStartRetries = nil
	// A host that is closed only because it was asked to sleep still counts for
	// the adaptive policy, or the checks after that would always pass.
	view.hosts = slices.Clone(view.hosts)
	for n := range view.hosts {
		if host := &view.hosts[n]; host.ID == h.ID {
			host.Sleep = nil
			host.Unavailable = host.UnavailableAt(view.now)
		}
	}
	statuses, demand := s.scaleSetStatusSnapshot(), s.liveAdmissionDemand(view.now)
	for _, pool := range view.pools {
		if pool.ScaleSetDisabled || scheduler.HostRejectionReason(h, pool, core.Resources{}) != "" {
			continue
		}
		name := cmp.Or(pool.Name, pool.ID)
		status := statuses[pool.ID]
		switch active := scheduler.CountPoolWorkers(pool.ID, view.workers).ActiveWorkers; {
		case queueListenerEvidence(pool, status, view.now).ListenerState != "ready",
			!core.Fresh(status.UpdatedAt, view.now, idleSleepJobCountTTL),
			status.Jobs == nil || !core.Fresh(status.Jobs.ObservedAt, view.now, idleSleepJobCountTTL):
			return "the number of queued jobs in pool " + name + " is unknown"
		case status.Jobs.Available > 0, demand[pool.ID].Target > active:
			return "jobs are queued in pool " + name
		case pool.AdaptiveWarmMax > 0 && !s.adaptiveWarm.historyFresh(pool.ID, view.now, idleSleepJobCountTTL):
			return "the job history of pool " + name + " has not been read in the last 3 minutes"
		case s.missesWarmRunner(pool, view, demand):
			return "pool " + name + " still needs a warm runner"
		}
	}
	return ""
}

// missesWarmRunner goes by the target that the listener gets. A runner that
// GitHub refuses is not replaced, so it is not missing either. Looking must not
// change what the policy remembers.
func (s *Service) missesWarmRunner(pool core.RunnerPool, view sleepView, demand map[string]scheduler.AdmissionDemand) bool {
	status, _ := s.previewWarmStatus(pool, view.pools, view.hosts, view.workers, demand, false, view.now)
	applyRunnerRefusal(pool, view.refusals, &fleet.Health{}, &status, view.now)
	return status.WarmSlots > 0
}

// refuseAsleep keeps an operator from changing the state of a host that is about
// to sleep or sleeps: only an offline host can be woken.
func refuseAsleep(h core.Host) error {
	if h.Sleep == nil || h.Sleep.AcceptedAt.IsZero() {
		return nil
	}
	return hostStatusError{http.StatusConflict, errors.New("this host is asleep or about to sleep; wake it first")}
}

func (s *Service) setHostIdleSleep(w http.ResponseWriter, r *http.Request) {
	var in core.IdleSleepSettings
	if !auth.PrincipalFrom(r.Context()).IsAdmin() {
		problem(w, http.StatusForbidden, errors.New("changing idle sleep requires admin access"))
		return
	}
	if !decode(w, r, &in) {
		return
	}
	if err := in.Validate(); err != nil {
		problem(w, http.StatusBadRequest, err)
		return
	}
	s.changeHostIdleSleep(w, r, "set_host_idle_sleep", fmt.Sprintf("after %d idle minutes", in.AfterMinutes), &in)
}

func (s *Service) clearHostIdleSleep(w http.ResponseWriter, r *http.Request) {
	if !auth.PrincipalFrom(r.Context()).IsAdmin() {
		problem(w, http.StatusForbidden, errors.New("changing idle sleep requires admin access"))
		return
	}
	s.changeHostIdleSleep(w, r, "clear_host_idle_sleep", "", nil)
}

func (s *Service) changeHostIdleSleep(w http.ResponseWriter, r *http.Request, action, detail string, settings *core.IdleSleepSettings) {
	s.workerScheduleMu.Lock()
	defer s.workerScheduleMu.Unlock()
	h, err := s.mutateHost(r.Context(), r.PathValue("id"), func(h *core.Host) error {
		if settings != nil {
			if err := h.IdleSleepSetup(); err != nil {
				return hostStatusError{http.StatusConflict, fmt.Errorf("idle sleep cannot be turned on for this host: %w", err)}
			}
		}
		h.IdleSleep, h.IdleSleepStoppedAt, h.IdleSleepStoppedReason, h.SleepEnded = settings, time.Time{}, "", nil
		return nil
	})
	if err != nil {
		writeHostMutationError(w, err, "archived hosts cannot be edited")
		return
	}
	s.idleSleep.touch(h.ID)
	s.auditSleep(r.Context(), actor(r.Context()), action, h.ID, "ok", detail)
	writeJSON(w, http.StatusOK, h)
}
