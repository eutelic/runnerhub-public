package api

import (
	"context"
	"errors"
	"log"
	"net/http"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/eutelic/runnerhub/internal/auth"
	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/fleet"
	"github.com/eutelic/runnerhub/internal/store"
)

const fleetAlertSustainment = 5 * time.Minute
const listenerStatusFreshness = 2 * time.Minute

func firstNonBlank(values ...string) string {
	for _, value := range values {
		if value = strings.TrimSpace(value); value != "" {
			return value
		}
	}
	return "unknown"
}

func fleetPoolRepository(pool core.RunnerPool) string {
	owner, repository := strings.TrimSpace(pool.Scope.Owner), strings.TrimSpace(pool.Scope.Repository)
	if owner == "" || repository == "" {
		return ""
	}
	return owner + "/" + repository
}

type fleetAlertCandidate struct {
	ID         string
	Title      string
	Detail     string
	Href       string
	Severity   string
	Cause      string
	Type       string
	EntityID   string
	EntityName string
	Repo       string
	// Pools, Since and Inherit are set when listener alerts are grouped.
	Pools      []store.FleetAlertPool
	Since      time.Time
	Inherit    *store.FleetAlert
	Individual bool
	// Sustained means the condition already had its own time to clear.
	Sustained bool
	// Sources are the public repositories an exposure alert is about.
	Sources []string
}

// RunFleetAlertMonitor continuously samples durable control-plane state. It
// does not depend on a dashboard tab being open.
func (s *Service) RunFleetAlertMonitor(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		interval = time.Minute
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		if err := s.reconcileFleetAlerts(ctx); err != nil && ctx.Err() == nil {
			log.Printf("fleet alert sampler: %v", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (s *Service) reconcileFleetAlerts(ctx context.Context) error {
	return s.reconcileFleetAlertsAt(ctx, time.Now().UTC())
}

func (s *Service) reconcileFleetAlertsAt(ctx context.Context, now time.Time) error {
	// Serialize sampling with operator actions so stale snapshots cannot erase
	// acknowledgments or mutes, or overwrite a newer incident state.
	s.fleetAlertMu.Lock()
	defer s.fleetAlertMu.Unlock()
	alerts, ok := s.Store.(store.FleetAlertStore)
	if !ok {
		return nil
	}
	hosts, err := s.Store.ListHosts(ctx)
	if err != nil {
		return err
	}
	if err := s.expireWakeCommands(ctx, hosts, now); err != nil {
		return err
	}
	pools, err := s.Store.ListPools(ctx)
	if err != nil {
		return err
	}
	// Alerts use live workers, failures of the last 24 hours, and the workers
	// that tell each runner's version.
	workers, err := s.listRunnerWorkers(ctx, pools)
	if err != nil {
		return err
	}
	maintenance, err := s.maintenanceState(ctx)
	if err != nil {
		return err
	}
	held, baseline := fleetAlertMaintenance(maintenance, now)
	if held {
		return s.holdFleetAlerts(ctx, alerts, now)
	}
	s.fleetAlertBaseline = baseline
	s.scaleSetStatusMu.RLock()
	statuses := make([]scaleSetStatusResponse, 0, len(s.scaleSetStatuses))
	for _, status := range s.scaleSetStatuses {
		statuses = append(statuses, status)
	}
	s.scaleSetStatusMu.RUnlock()
	candidates := detectServerFleetAlerts(hosts, pools, workers, statuses, false, now)
	known := s.RunnerVersionWatch.snapshot()
	candidates = append(candidates, runnerVersionAlerts(pools, hosts, workers, known, now)...)
	exposures := s.Exposure.Pools()
	candidates = append(candidates, detectExposedPools(pools, workers, exposures)...)
	settling := s.recentlyListening(ctx, now)
	if settling {
		candidates = slices.DeleteFunc(candidates, func(c fleetAlertCandidate) bool { return c.Cause == causeHostOffline || c.Cause == causeHostWakeFailed })
	}
	open, err := alerts.ListOpenFleetAlerts(ctx)
	if err != nil {
		return err
	}
	listeners := groupListenerAlerts(candidates, open, pools, statuses, now)
	candidates = listeners.candidates
	for _, alert := range listeners.absorbed {
		alert.State = store.FleetAlertGrouped
		if err := alerts.UpsertFleetAlert(ctx, alert); err != nil {
			return err
		}
	}
	current := make(map[string]struct{}, len(candidates))
	for _, candidate := range candidates {
		current[candidate.ID] = struct{}{}
		candidate.EntityName = affectedName(candidate, hosts, pools)
		if err := s.observeFleetAlert(ctx, alerts, candidate, now); err != nil {
			return err
		}
	}
	existing, err := alerts.ListOpenFleetAlerts(ctx)
	if err != nil {
		return err
	}
	for _, previous := range existing {
		if _, present := current[previous.ID]; present || !previous.Open() {
			continue
		}
		detail := "The condition is no longer detected."
		if previous.ID == "wider:"+previous.AffectedID && len(exposures[previous.AffectedID].Public) > 0 {
			detail = "The pool is now open to public repositories, which is tracked as its own alert."
		}
		unknown := listenerAlertSignalUnknown(previous, pools, statuses, false, now) ||
			hostAlertSignalUnknown(previous, hosts, settling, now) ||
			s.runnerSupportSignalUnknown(previous, known, func() []fleet.RunnerVersion {
				return fleet.RunnerVersions(pools, hosts, workers, known, now)
			}) ||
			exposureSignalUnknown(previous, pools, exposures)
		if previous.ID == listenerIncidentID {
			unknown = listeners.hold
			if listeners.heldTitle != "" {
				previous.Title, previous.Detail = listeners.heldTitle, listeners.heldDetail
			}
			previous.AffectedPools = listeners.members
			if listeners.leftover != "" {
				previous.Detail = "The other listeners recovered. Listener " + listeners.leftover + " and is tracked as its own alert once this incident closes."
				detail = "The other listeners recovered. Listener " + listeners.leftover + " and is now tracked as its own alert."
			}
		}
		if err := s.recoverFleetAlert(ctx, alerts, previous, unknown, detail, now); err != nil {
			return err
		}
	}
	s.fleetAlertsSampled.Store(true)
	return nil
}

// runnerSupportSignalUnknown reports whether support cannot be judged, because
// GitHub's releases or the version in use are not known, or GitHub was not asked
// about that version yet. An image that no pool uses any more is not listed.
func (s *Service) runnerSupportSignalUnknown(previous store.FleetAlert, known fleet.RunnerReleases, versions func() []fleet.RunnerVersion) bool {
	if previous.Cause != causeRunnerSupport || s.RunnerVersionWatch == nil {
		return false
	}
	if known.KnownAt.IsZero() {
		return true
	}
	return slices.ContainsFunc(versions(), func(v fleet.RunnerVersion) bool {
		if runnerAlertEntity(v) != previous.AffectedID {
			return false
		}
		_, asked := known.Schedules[v.Version]
		return v.Version == "" || !asked && s.RunnerVersionWatch.Schedules != nil && v.Status == fleet.RunnerSupportOutdated
	})
}

// hostAlertSignalUnknown reports whether an undetected host alert may still be
// true: its host has not had time to reconnect, or is being woken once more.
func hostAlertSignalUnknown(previous store.FleetAlert, hosts []core.Host, settling bool, now time.Time) bool {
	i := slices.IndexFunc(hosts, func(h core.Host) bool { return h.ID == previous.AffectedID })
	if i < 0 {
		return false
	}
	switch previous.Cause {
	case causeHostOffline:
		return settling && hostOffline(hosts[i], now)
	case causeHostWakeFailed:
		state := hosts[i].WakeState(now)
		return state == core.WakeWaking || settling && state == core.WakeFailed
	}
	return false
}

// affectedName is the display name of the host or pool a candidate is about.
func affectedName(candidate fleetAlertCandidate, hosts []core.Host, pools []core.RunnerPool) string {
	switch candidate.Type {
	case "host":
		for _, host := range hosts {
			if host.ID == candidate.EntityID {
				return host.Name
			}
		}
	case "pool":
		for _, pool := range pools {
			if pool.ID == candidate.EntityID {
				return pool.Name
			}
		}
	}
	return ""
}

// observeFleetAlert records one more observation of a detected condition.
func (s *Service) observeFleetAlert(ctx context.Context, alerts store.FleetAlertStore, candidate fleetAlertCandidate, now time.Time) error {
	alert, err := alerts.GetFleetAlert(ctx, candidate.ID)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return err
	}
	if errors.Is(err, store.ErrNotFound) || !alert.Open() {
		fresh := store.FleetAlert{ID: candidate.ID, FirstSeenAt: now, Severity: candidate.Severity}
		if !candidate.Since.IsZero() {
			fresh.FirstSeenAt = candidate.Since
		}
		// A mute lasts until it expires, even if the condition briefly clears.
		if alert.MutedUntil.After(now) {
			fresh.MutedUntil = alert.MutedUntil
		}
		if from := candidate.Inherit; from != nil {
			fresh.AcknowledgedAt, fresh.AcknowledgedSeverity = from.AcknowledgedAt, from.AcknowledgedSeverity
			if from.MutedUntil.After(fresh.MutedUntil) {
				fresh.MutedUntil = from.MutedUntil
			}
		}
		alert = fresh
	}
	if alert.Severity != candidate.Severity {
		alert.SeveritySince = now
	}
	addAlertSources(&alert, candidate.Sources)
	alert.State = store.FleetAlertObserving
	if candidate.Sustained || !now.Before(alert.FirstSeenAt.Add(fleetAlertSustainment)) {
		alert.State = store.FleetAlertActive
	}
	alert.Title = candidate.Title
	alert.Detail = candidate.Detail
	alert.Href = candidate.Href
	alert.Severity = candidate.Severity
	alert.Cause = candidate.Cause
	alert.AffectedType = candidate.Type
	alert.AffectedID = candidate.EntityID
	alert.AffectedName = candidate.EntityName
	alert.Repository = candidate.Repo
	alert.AffectedPools = candidate.Pools
	alert.Individual = candidate.Individual && alert.State == store.FleetAlertActive
	alert.LastSeenAt = now
	alert.RecoveryStartedAt = time.Time{}
	alert.ResolvedAt = time.Time{}
	return s.saveFleetAlert(ctx, alerts, alert, true, now)
}

// recoverFleetAlert advances an open alert whose condition was not detected.
func (s *Service) recoverFleetAlert(ctx context.Context, alerts store.FleetAlertStore, alert store.FleetAlert, unknown bool, detail string, now time.Time) error {
	if unknown {
		// A control-plane restart clears the process-local listener snapshot.
		// Missing/stale telemetry cannot prove recovery; cancel any tentative
		// recovery window and keep the durable incident open until a fresh
		// listener observation can confirm health or removal.
		if alert.State == store.FleetAlertResolving {
			alert.State = store.FleetAlertActive
			alert.RecoveryStartedAt = time.Time{}
		}
		return s.saveFleetAlert(ctx, alerts, alert, false, now)
	}
	if fleetAlertCloses(alert, now) {
		alert.State = store.FleetAlertResolved
		alert.ResolvedAt = now
		return s.saveResolvedFleetAlert(ctx, alerts, alert, detail, now)
	}
	if alert.State != store.FleetAlertResolving {
		alert.State = store.FleetAlertResolving
		alert.RecoveryStartedAt = now
	}
	return s.saveFleetAlert(ctx, alerts, alert, false, now)
}

// fleetAlertCloses reports whether an undetected alert resolves now. One that
// was never sustained nor announced needs no recovery window.
func fleetAlertCloses(alert store.FleetAlert, now time.Time) bool {
	switch alert.State {
	case store.FleetAlertObserving:
		return !alert.Announced
	case store.FleetAlertResolving:
		return !now.Before(alert.RecoveryStartedAt.Add(fleetAlertSustainment))
	default:
		return false
	}
}

func listenerAlertSignalUnknown(alert store.FleetAlert, pools []core.RunnerPool, statuses []scaleSetStatusResponse, maintenancePaused bool, now time.Time) bool {
	if maintenancePaused || (alert.Cause != "listener_error" && alert.Cause != "listener_heartbeat_stale" && alert.Cause != "no_ready_listeners") {
		return false
	}
	statusByPool := make(map[string]scaleSetStatusResponse, len(statuses))
	for _, status := range statuses {
		statusByPool[status.PoolID] = status
	}
	if alert.Cause == "listener_error" || alert.Cause == "listener_heartbeat_stale" {
		for _, pool := range pools {
			if pool.ID != alert.AffectedID || pool.ScaleSetDisabled || pool.GitHubInstallationID <= 0 {
				continue
			}
			status, exists := statusByPool[pool.ID]
			return !exists || status.UpdatedAt.IsZero() || now.Sub(status.UpdatedAt) > listenerStatusFreshness
		}
		// A removed or disconnected pool no longer needs a listener recovery signal.
		return false
	}

	connected := 0
	unknown := false
	for _, pool := range pools {
		if pool.ScaleSetDisabled || pool.GitHubInstallationID <= 0 {
			continue
		}
		connected++
		status, exists := statusByPool[pool.ID]
		fresh := exists && !status.UpdatedAt.IsZero() && now.Sub(status.UpdatedAt) <= listenerStatusFreshness
		if fresh && status.State == "ready" {
			// Any healthy listener disproves the fleet-wide no-ready condition,
			// even if an earlier pool has missing or stale telemetry.
			return false
		}
		if !fresh || status.State == "disabled" || status.State == "pending" {
			unknown = true
		}
	}
	// Missing/stale telemetry for any connected pool cannot prove recovery,
	// and neither can a pool that waits for its first turn.
	return connected > 0 && unknown
}

// detectServerFleetAlerts combines independent fleet signals and maintains
// deterministic ordering for incident reconciliation. Maintenance suppresses
// sampling entirely; no alert is inferred from intentionally idle hosts.
func detectServerFleetAlerts(hosts []core.Host, pools []core.RunnerPool, workers []core.Worker, statuses []scaleSetStatusResponse, maintenancePaused bool, now time.Time) []fleetAlertCandidate {
	if maintenancePaused {
		return nil
	}
	out := detectHostAlerts(hosts, now)
	out = append(out, detectSharedMachineAlerts(hosts)...)
	out = append(out, detectListenerFleetAlerts(pools, statuses, now)...)
	out = append(out, detectRunnerStartAlerts(hosts, pools, workers, now)...)
	workers = withoutRefusals(workers)
	out = append(out, detectRuntimeFleetAlerts(pools, workers, now)...)
	out = append(out, detectWorkerFleetAlerts(workers, now)...)
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

const (
	causeHostOffline    = "host_offline"
	causeHostWakeFailed = "host_wake_failed"
)

func hostOffline(host core.Host, now time.Time) bool {
	return host.State == core.HostOffline && !host.LastSeenAt.IsZero() && now.Sub(host.LastSeenAt) >= fleetAlertSustainment
}

// offlineForMaintenance reports whether the host is in its maintenance window
// and went silent during it. A last heartbeat can precede the start by up to
// the time after which a silent host counts as stale. A weekly schedule does
// not count: a host outside its hours is still expected to stay connected.
func offlineForMaintenance(host core.Host, now time.Time) bool {
	m := host.MaintenanceWindow
	if m == nil || now.Before(m.Start) || !now.Before(m.End) {
		return false
	}
	return host.LastSeenAt.After(maintenanceCutoff(m).Add(-time.Minute))
}

// Backdating maintenance cannot excuse an outage already in progress.
func maintenanceCutoff(m *core.MaintenanceWindow) time.Time {
	if m.SavedAt.After(m.Start) {
		return m.SavedAt
	}
	return m.Start
}

// recentlyListening reports whether the control plane has listened for less
// time than a silent host needs to be reported. Until then, silence can mean
// that the host has not reconnected yet, so it neither raises nor clears alerts.
func (s *Service) recentlyListening(ctx context.Context, now time.Time) bool {
	st, ok := s.Store.(store.ListeningStore)
	if !ok {
		return false
	}
	since, err := st.ListeningSince(ctx, now)
	return err != nil || now.Sub(since) < fleetAlertSustainment
}

func detectHostAlerts(hosts []core.Host, now time.Time) []fleetAlertCandidate {
	var out []fleetAlertCandidate
	for _, host := range hosts {
		if host.State != core.HostArchived && host.LostCleanupFull() {
			out = append(out, fleetAlertCandidate{
				ID: "lost-cleanup:" + host.ID, Title: "Lost-worker quarantine full on " + firstNonBlank(host.Name, host.ID),
				Detail: "Scheduling is blocked. Verify physical cleanup and resolve lost workers, or force archive a retired host.",
				Href:   "/diagnostics.html", Severity: "critical", Cause: "lost_cleanup_full", Type: "host", EntityID: host.ID,
			})
		}
		if alert, ok := egressIsolationAlert(host); ok {
			out = append(out, alert)
		}
		if host.WakeState(now) == core.WakeFailed {
			out = append(out, hostWakeAlert(host))
		}
		if !hostOffline(host, now) || offlineForMaintenance(host, now) || host.SleepState(now) == core.SleepSleeping {
			continue
		}
		out = append(out, fleetAlertCandidate{
			ID: "host:" + host.ID, Title: "Host " + firstNonBlank(host.Name, host.ID) + " offline",
			Detail: "No agent heartbeat has been received for at least five minutes. Check host connectivity and agent diagnostics.",
			Href:   "/diagnostics.html", Severity: "warning", Cause: causeHostOffline, Type: "host", EntityID: host.ID,
		})
	}
	return out
}

// hostWakeAlert needs no further observation: the wake timeout has passed, or
// the packet was not sent.
func hostWakeAlert(host core.Host) fleetAlertCandidate {
	alert := fleetAlertCandidate{
		ID: "wake:" + host.ID, Title: "Host " + firstNonBlank(host.Name, host.ID) + " did not wake", Sustained: true,
		Detail: "No agent heartbeat arrived after a wake request. Check its MAC address, its Wake-on-LAN setting, and that the sending agent is on the same network.",
		Href:   "/diagnostics.html", Severity: "warning", Cause: causeHostWakeFailed, Type: "host", EntityID: host.ID,
	}
	if reason := host.WakeAttempt.Error; reason != "" {
		alert.Detail = "The wake request failed: " + reason + "."
	}
	return alert
}

// egressIsolationAlert reports a host that could not restore the firewall rules
// of its internet-only workers. An offline host has its own alert, and its last
// report says nothing about now.
func egressIsolationAlert(host core.Host) (fleetAlertCandidate, bool) {
	name := firstNonBlank(host.Name, host.ID)
	alert := fleetAlertCandidate{ID: "egress-isolation:" + host.ID, Href: "/diagnostics.html", Cause: "egress_isolation_lost", Type: "host", EntityID: host.ID}
	switch state := host.SystemTags[core.EgressIsolationTag]; {
	case host.State == core.HostArchived || host.State == core.HostOffline || state == "":
		return fleetAlertCandidate{}, false
	case state == core.EgressIsolationStopped:
		// Jobs ran without isolation before the stop.
		alert.Severity, alert.Title = "critical", "Internet-only workers stopped on "+name
		alert.Detail = "The host could not restore their firewall rules, so their jobs failed. No restricted pool is placed there until it can."
	default:
		alert.Severity, alert.Title = "critical", "Internet-only workers may be unrestricted on "+name
		alert.Detail = "The host cannot restore their firewall rules. The agent stops workers it can identify after a few failed attempts."
	}
	if reason := host.SystemTags[core.EgressUnavailableReasonTag]; reason != "" {
		alert.Detail += " Reason: " + reason + "."
	}
	return alert, true
}

// detectListenerFleetAlerts distinguishes partial degradation from total loss
// of confirmed, connected listener readiness.
func detectListenerFleetAlerts(pools []core.RunnerPool, statuses []scaleSetStatusResponse, now time.Time) []fleetAlertCandidate {
	var out []fleetAlertCandidate
	statusByPool := make(map[string]scaleSetStatusResponse, len(statuses))
	ready := 0
	connected := 0
	allStatusesKnown := true
	for _, status := range statuses {
		statusByPool[status.PoolID] = status
	}
	for _, pool := range pools {
		if pool.ScaleSetDisabled || pool.GitHubInstallationID <= 0 {
			continue
		}
		connected++
		status, exists := statusByPool[pool.ID]
		statusFresh := exists && !status.UpdatedAt.IsZero() && now.Sub(status.UpdatedAt) <= listenerStatusFreshness
		// Listeners start one at a time after a restart. A pool still waiting
		// for its first turn says nothing about the fleet yet. A pending state
		// that nobody renews means the listener process itself is missing.
		if !exists || status.State == "disabled" || (status.State == "pending" && statusFresh) {
			allStatusesKnown = false
		}
		if statusFresh && status.State == "ready" {
			ready++
		}
		staleReady := exists && status.State == "ready" && !statusFresh
		if exists && (status.State == "error" || status.State == "backing_off" || staleReady) {
			cause := "listener_error"
			title := "Listener " + pool.Name + " " + status.State
			detail := "The scale-set listener reports a sustained error or retry backoff. Check listener authentication, GitHub API access, and diagnostics."
			if staleReady {
				cause = "listener_heartbeat_stale"
				title = "Listener " + pool.Name + " is not responding"
				detail = "The listener has not reported status for more than two minutes. Check the scale-set process and control-plane connectivity."
			}
			out = append(out, fleetAlertCandidate{
				ID: "listener:" + pool.ID, Title: title,
				Detail: detail,
				Href:   "/diagnostics.html", Severity: "warning", Cause: cause, Type: "pool", EntityID: pool.ID,
				Repo: fleetPoolRepository(pool),
			})
		}
	}
	if connected > 0 && ready == 0 && allStatusesKnown {
		out = append(out, fleetAlertCandidate{
			ID: listenerIncidentID, Title: "No connected scale-set listeners are ready",
			Detail: "All enabled connected pools have reported listener state, but none is ready. Check listener diagnostics and GitHub access.",
			Href:   "/diagnostics.html", Severity: "critical", Cause: "no_ready_listeners", Type: "fleet", EntityID: "listeners",
		})
	}
	return out
}

// detectRuntimeFleetAlerts uses observed worker runtime evidence only for
// currently connected pools.
func detectRuntimeFleetAlerts(pools []core.RunnerPool, workers []core.Worker, now time.Time) []fleetAlertCandidate {
	var out []fleetAlertCandidate
	connectedPools := map[string]struct{}{}
	for _, pool := range pools {
		if !pool.ScaleSetDisabled && pool.GitHubInstallationID > 0 {
			connectedPools[pool.ID] = struct{}{}
		}
	}
	for _, health := range fleet.RuntimeHealthByPool(pools, workers, now) {
		if _, connected := connectedPools[health.PoolID]; !connected {
			continue
		}
		if health.State != "degraded" || health.LastFailureAt.IsZero() || health.LastFailureAt.Before(now.Add(-24*time.Hour)) {
			continue
		}
		poolName := health.PoolID
		for _, pool := range pools {
			if pool.ID == health.PoolID {
				poolName = firstNonBlank(pool.Name, pool.ID)
				break
			}
		}
		var repository string
		for _, pool := range pools {
			if pool.ID == health.PoolID {
				repository = fleetPoolRepository(pool)
				break
			}
		}
		out = append(out, fleetAlertCandidate{
			ID: "runtime:" + health.PoolID, Title: "Runtime " + poolName + " degraded",
			Detail: "Recent worker failure evidence is newer than the last successful job. Review sanitized runner diagnostics.",
			Href:   "/diagnostics.html", Severity: "warning", Cause: "runtime_degraded", Type: "pool", EntityID: health.PoolID, Repo: repository,
		})
	}
	return out
}

// detectWorkerFleetAlerts measures startup failures and cleanup backlog
// independently; neither count is inferred from zero/no telemetry.
func detectWorkerFleetAlerts(workers []core.Worker, now time.Time) []fleetAlertCandidate {
	var out []fleetAlertCandidate
	failures := map[string]int{}
	for _, worker := range workers {
		if worker.JobName != "" || worker.JobResult != "" || worker.WorkflowRunID != 0 || worker.State != core.WorkerFailed || worker.FailureReason == "" {
			continue
		}
		at := worker.FailedAt
		if at.IsZero() {
			at = worker.UpdatedAt
		}
		if at.IsZero() || at.Before(now.Add(-30*time.Minute)) || at.After(now) {
			continue
		}
		failures[worker.PoolID]++
	}
	cleanupPending := map[string]int{}
	for _, worker := range workers {
		if worker.State != core.WorkerCleanupPending || strings.TrimSpace(worker.PoolID) == "" {
			continue
		}
		at := worker.UpdatedAt
		if at.IsZero() {
			at = worker.FailedAt
		}
		if at.IsZero() {
			at = worker.CompletedAt
		}
		if at.IsZero() || at.After(now) || now.Sub(at) < fleetAlertSustainment {
			continue
		}
		cleanupPending[worker.PoolID]++
	}
	for poolID, count := range cleanupPending {
		if count < 3 {
			continue
		}
		out = append(out, fleetAlertCandidate{
			ID: "cleanup:" + poolID, Title: "Repeated worker cleanup backlog",
			Detail: "At least three workers have been cleaning up for more than five minutes without a fresh update. Check provider delete retries and host connectivity.",
			Href:   "/diagnostics.html", Severity: "warning", Cause: "worker_cleanup_backlog", Type: "pool", EntityID: poolID,
		})
	}
	for poolID, count := range failures {
		if count < 3 {
			continue
		}
		out = append(out, fleetAlertCandidate{
			ID: "startup:" + poolID, Title: "Repeated runner startup failures",
			Detail: "At least three runner startups failed before a GitHub job began in the last 30 minutes. Review provisioning and registration diagnostics.",
			Href:   "/diagnostics.html", Severity: "warning", Cause: "runner_startup_failures", Type: "pool", EntityID: poolID,
		})
	}
	return out
}

func (s *Service) fleetAlerts(w http.ResponseWriter, r *http.Request) {
	alerts, ok := s.Store.(store.FleetAlertStore)
	if !ok {
		writeJSON(w, http.StatusOK, []store.FleetAlert{})
		return
	}
	items, err := alerts.ListFleetAlerts(r.Context())
	if err != nil {
		problem(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, items)
}

func (s *Service) updateFleetAlert(w http.ResponseWriter, r *http.Request) {
	if !auth.PrincipalFrom(r.Context()).IsAdmin() {
		problem(w, http.StatusForbidden, errors.New("admin access required to change fleet alerts"))
		return
	}
	alerts, ok := s.Store.(store.FleetAlertStore)
	if !ok {
		problem(w, http.StatusServiceUnavailable, errors.New("durable fleet alerts are unavailable"))
		return
	}
	s.fleetAlertMu.Lock()
	defer s.fleetAlertMu.Unlock()
	id := strings.TrimSpace(r.PathValue("id"))
	alert, err := alerts.GetFleetAlert(r.Context(), id)
	if err != nil {
		problem(w, http.StatusNotFound, errors.New("fleet alert not found"))
		return
	}
	if err := s.applyFleetAlertAction(r.Context(), alerts, &alert, r.PathValue("action"), time.Now().UTC()); errors.Is(err, errUnknownAlertAction) {
		http.NotFound(w, r)
		return
	} else if err != nil {
		problem(w, http.StatusInternalServerError, err)
		return
	}
	_ = s.Store.AppendAudit(r.Context(), core.AuditEvent{Actor: actor(r.Context()), Action: "fleet_alert_" + r.PathValue("action"), ResourceType: "fleet_alert", ResourceID: alert.ID, Result: "ok"})
	writeJSON(w, http.StatusOK, alert)
}

var errUnknownAlertAction = errors.New("unknown fleet alert action")

// applyFleetAlertAction requires fleetAlertMu. It also withdraws a waiting
// notification; the next sample queues it again if it is still wanted.
func (s *Service) applyFleetAlertAction(ctx context.Context, alerts store.FleetAlertStore, alert *store.FleetAlert, action string, now time.Time) error {
	switch action {
	case "acknowledge":
		alert.AcknowledgedAt = now
		alert.AcknowledgedSeverity = alert.Severity
	case "mute":
		alert.MutedUntil = now.Add(time.Hour)
	case "unmute":
		alert.MutedUntil = time.Time{}
	default:
		return errUnknownAlertAction
	}
	if !alert.Open() {
		return alerts.UpsertFleetAlert(ctx, *alert)
	}
	return s.saveFleetAlert(ctx, alerts, *alert, false, now)
}
