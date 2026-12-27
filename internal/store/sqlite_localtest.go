//go:build localtest

package store

import (
	"context"
	"errors"
	"github.com/eutelic/runnerhub/internal/agent"
	"github.com/eutelic/runnerhub/internal/core"
	"reflect"
	"sort"
	"sync"
	"time"
)

type SQLite struct {
	mu                 sync.Mutex
	hosts              map[string]core.Host
	pools              map[string]core.RunnerPool
	workers            map[string]core.Worker
	audit              []core.AuditEvent
	commands           map[string]CommandRecord
	operations         map[string]Operation
	providerDeleteSeen map[string]bool
	fleetAlerts        map[string]FleetAlert
	listening          core.Listening
	// Now is the clock for host availability schedules; nil means time.Now.
	Now func() time.Time
}

func OpenSQLite(string) (*SQLite, error) {
	return &SQLite{hosts: map[string]core.Host{}, pools: map[string]core.RunnerPool{}, workers: map[string]core.Worker{}, commands: map[string]CommandRecord{}, operations: map[string]Operation{}}, nil
}
func (s *SQLite) Close() error { return nil }
func (s *SQLite) UpsertHost(ctx context.Context, v core.Host) error {
	return s.upsertHost(ctx, v, false)
}

// UpsertHostWithPlacementDomain mirrors the production atomic operator write.
func (s *SQLite) UpsertHostWithPlacementDomain(ctx context.Context, v core.Host) error {
	return s.upsertHost(ctx, v, true)
}

func (s *SQLite) upsertHost(_ context.Context, v core.Host, setDomain bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if old, ok := s.hosts[v.ID]; ok {
		if old.State == core.HostArchived {
			return ErrHostArchived
		}
		// Heartbeats must not overwrite an operator's scheduling preference.
		v.SchedulingDisabled = old.SchedulingDisabled
		v.CPUOvercommitPercent = old.CPUOvercommitPercent
		v.AvailabilitySchedule = old.AvailabilitySchedule
		v.MaintenanceWindow = old.MaintenanceWindow
		v.WakeSettings = old.WakeSettings
		v.WakeAttempt = old.WakeAttempt
		v.LastAutoWake = old.LastAutoWake
		v.WokeAt = old.WokeAt
		v.IdleSleep = old.IdleSleep
		v.WakeVerified = old.WakeVerified
		v.WakeVerifiedMachine = old.WakeVerifiedMachine
		v.Sleep = old.Sleep
		v.SleepEnded = old.SleepEnded
		v.IdleSleepStoppedAt = old.IdleSleepStoppedAt
		v.IdleSleepStoppedReason = old.IdleSleepStoppedReason
		v.WakeUnproven = old.WakeUnproven
		v.MachineClock = old.MachineClock
		v.Rejoin = old.Rejoin
		// Quarantined lost-worker entries change only through the release and
		// resolve paths, never through a stale heartbeat or enrollment snapshot.
		v.PendingLostCleanup = old.PendingLostCleanup
		// Placement domains change only through SetHostPlacementDomain.
		if !setDomain {
			v.PlacementDomainID = old.PlacementDomainID
		}
		if old.ResourceAudit != nil && (v.ResourceAudit == nil || !v.ResourceAudit.CollectedAt.After(old.ResourceAudit.CollectedAt)) {
			v.ResourceAudit = old.ResourceAudit
		}
	}
	s.hosts[v.ID] = v
	return nil
}
func (s *SQLite) GetHost(_ context.Context, id string) (core.Host, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.hosts[id]
	if !ok {
		return core.Host{}, ErrNotFound
	}
	return s.withAvailability(v), nil
}
func (s *SQLite) UpdateHost(_ context.Context, id string, mutate func(*core.Host) error) (core.Host, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	host, ok := s.hosts[id]
	if !ok {
		return core.Host{}, ErrNotFound
	}
	if host.State == core.HostArchived {
		return core.Host{}, ErrHostArchived
	}
	if err := mutate(&host); err != nil {
		return core.Host{}, err
	}
	if host.ID != id {
		return core.Host{}, errors.New("host identity changed during update")
	}
	s.hosts[id] = host
	return s.withAvailability(host), nil
}
func (s *SQLite) ListHosts(context.Context) ([]core.Host, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]core.Host, 0, len(s.hosts))
	for _, v := range s.hosts {
		out = append(out, s.withAvailability(v))
	}
	return out, nil
}
func (s *SQLite) UpsertPool(_ context.Context, v core.RunnerPool) error {
	v.TrustClass = v.EffectiveTrust()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pools[v.ID] = v
	return nil
}

// UpsertPools implements PoolBatchWriter.
func (s *SQLite) UpsertPools(_ context.Context, pools []core.RunnerPool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, v := range pools {
		v.TrustClass = v.EffectiveTrust()
		s.pools[v.ID] = v
	}
	return nil
}
func (s *SQLite) GetPool(_ context.Context, id string) (core.RunnerPool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.pools[id]
	if !ok {
		return core.RunnerPool{}, ErrNotFound
	}
	return v, nil
}
func (s *SQLite) ListPools(context.Context) ([]core.RunnerPool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]core.RunnerPool, 0, len(s.pools))
	for _, v := range s.pools {
		out = append(out, v)
	}
	return out, nil
}
func (s *SQLite) UpsertWorker(_ context.Context, v core.Worker) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.workers[v.ID] = v
	return nil
}
func (s *SQLite) UpdateWorkerIfUnchanged(_ context.Context, before, after core.Worker) (bool, error) {
	if before.ID != after.ID {
		return false, errors.New("worker identity changed during update")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	current, ok := s.workers[before.ID]
	if !ok || !reflect.DeepEqual(current, before) {
		return false, nil
	}
	s.workers[after.ID] = after
	return true, nil
}
func (s *SQLite) GetWorker(_ context.Context, id string) (core.Worker, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.workers[id]
	if !ok {
		return core.Worker{}, ErrNotFound
	}
	return v, nil
}
func (s *SQLite) ListWorkers(context.Context) ([]core.Worker, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]core.Worker, 0, len(s.workers))
	for _, v := range s.workers {
		out = append(out, v)
	}
	return out, nil
}
func (s *SQLite) AppendAudit(_ context.Context, v core.AuditEvent) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.audit = append(s.audit, v)
	return nil
}
func (s *SQLite) ListAudit(_ context.Context, limit int) ([]core.AuditEvent, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if limit <= 0 || limit > len(s.audit) {
		limit = len(s.audit)
	}
	out := append([]core.AuditEvent(nil), s.audit[len(s.audit)-limit:]...)
	return out, nil
}
func (s *SQLite) EnqueueCommand(ctx context.Context, hostID string, c agent.Command) error {
	_, err := s.EnqueueCommandReport(ctx, hostID, c)
	return err
}

func (s *SQLite) EnqueueCommandReport(_ context.Context, hostID string, c agent.Command) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if hostID == "" || c.ID == "" || c.WorkerID == "" || c.Type == "" {
		return false, errors.New("command host, id, worker and type are required")
	}
	if _, exists := s.commands[c.ID]; exists {
		return false, nil
	}
	if c.Type == agent.CommandDelete && !deleteAllowed(s.hosts[hostID], s.workers[c.WorkerID], c) {
		return false, nil
	}
	for _, rec := range s.commands {
		if rec.AckedAt.IsZero() && rec.HostID == hostID && rec.Command.WorkerID == c.WorkerID && rec.Command.Type == c.Type {
			return false, nil
		}
	}
	s.commands[c.ID] = CommandRecord{HostID: hostID, Command: c}
	return true, nil
}
func (s *SQLite) LeaseCommands(ctx context.Context, hostID string, now, leaseUntil time.Time, limit int) ([]agent.Command, error) {
	return s.LeaseCommandsFiltered(ctx, hostID, now, leaseUntil, CommandLeaseFilter{Limit: limit})
}

// leaseRank orders wake commands before mutations and inspects last.
func leaseRank(t agent.CommandType) int {
	switch t {
	case agent.CommandWakeHost:
		return 0
	case agent.CommandInspect:
		return 2
	}
	return 1
}

func (s *SQLite) LeaseCommandsFiltered(_ context.Context, hostID string, now, leaseUntil time.Time, filter CommandLeaseFilter) ([]agent.Command, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.expireUndeliveredCreates(now)
	limit := filter.Limit
	if limit <= 0 || limit > 100 {
		limit = 20
	}
	var all []agent.Command
	pendingMutation := make(map[string]bool)
	for _, rec := range s.commands {
		if rec.HostID != hostID || !rec.AckedAt.IsZero() {
			continue
		}
		if rec.Command.Type.UsesMutationSlot() {
			pendingMutation[rec.Command.WorkerID] = true
			if filter.InspectOnly {
				continue
			}
		}
		if !rec.LeaseUntil.After(now) && !s.cleanedUpCreate(rec) {
			all = append(all, rec.Command)
		}
	}
	sort.Slice(all, func(i, j int) bool {
		if a, b := leaseRank(all[i].Type), leaseRank(all[j].Type); a != b {
			return a < b
		}
		if all[i].CreatedAt.Equal(all[j].CreatedAt) {
			return all[i].ID < all[j].ID
		}
		return all[i].CreatedAt.Before(all[j].CreatedAt)
	})
	var out []agent.Command
	mutations := 0
	for _, cmd := range all {
		if len(out) >= limit {
			break
		}
		if !cmd.Type.UsesMutationSlot() {
			if len(out)-mutations >= filter.inspectLimit(limit, mutations) {
				continue
			}
			if pendingMutation[cmd.WorkerID] {
				continue
			}
		} else {
			if filter.MaxMutations > 0 && mutations >= filter.MaxMutations {
				continue
			}
			mutations++
		}
		out = append(out, cmd)
	}
	for i := range out {
		rec := s.commands[out[i].ID]
		rec.LeaseUntil = leaseUntil
		rec.Attempts++
		out[i].LeaseAttempt = rec.Attempts
		s.commands[out[i].ID] = rec
	}
	return out, nil
}

func (s *SQLite) cleanedUpCreate(rec CommandRecord) bool {
	return rec.Command.Type == agent.CommandCreate && s.workers[rec.Command.WorkerID].State == core.WorkerDeleted
}

func (s *SQLite) RenewCommandLease(_ context.Context, hostID, commandID string, attempt int, now, until time.Time) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, ok := s.commands[commandID]
	if !ok || rec.HostID != hostID || rec.Attempts != attempt || !rec.AckedAt.IsZero() || !rec.LeaseUntil.After(now) || s.cleanedUpCreate(rec) {
		return false, nil
	}
	rec.LeaseUntil = until
	s.commands[commandID] = rec
	return true, nil
}

func (s *SQLite) ExpireUndeliveredCreates(_ context.Context, now time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.expireUndeliveredCreates(now)
	return nil
}

func (s *SQLite) expireUndeliveredCreates(now time.Time) {
	for id, rec := range s.commands {
		if rec.Command.Type != agent.CommandCreate || !rec.AckedAt.IsZero() {
			continue
		}
		if w, ok := s.workers[rec.Command.WorkerID]; ok && w.State == core.WorkerDeleted &&
			(rec.LeaseUntil.IsZero() || !rec.LeaseUntil.After(now.Add(-deletedCreateGrace))) {
			if rec.Attempts > 0 && w.HostID == rec.HostID && w.HostLostAt.IsZero() && w.CleanupOutcome != core.CleanupOutcomeRemoved && w.CleanupOutcome != core.CleanupOutcomeAlreadyGone {
				w.UnconfirmedCreate = true
				s.workers[w.ID] = w
			}
			rec.AckedAt, rec.LeaseUntil, rec.Expired = now, time.Time{}, true
			rec.Command = agent.Command{ID: id, WorkerID: rec.Command.WorkerID, Type: rec.Command.Type}
			s.commands[id] = rec
			continue
		}
		if rec.Attempts != 0 || rec.Command.CreatedAt.After(now.Add(-undeliveredCreateTTL)) {
			continue
		}
		w := s.workers[rec.Command.WorkerID]
		if w.HostID == rec.HostID && w.State == core.WorkerProvisioning && w.ProviderHandle == "" {
			w.State, w.FailureReason = core.WorkerFailed, UndeliveredCreateReason
			w.FailedAt, w.UpdatedAt = now.UTC(), now.UTC()
			s.workers[w.ID] = w
		}
		rec.AckedAt, rec.LeaseUntil, rec.Expired = now, time.Time{}, true
		rec.Command = agent.Command{ID: id, WorkerID: rec.Command.WorkerID, Type: rec.Command.Type}
		s.commands[id] = rec
	}
}

func (s *SQLite) CountPendingCommands(_ context.Context, hostID string) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, rec := range s.commands {
		if rec.HostID == hostID && rec.AckedAt.IsZero() {
			n++
		}
	}
	return n, nil
}

func (s *SQLite) GetCommand(_ context.Context, id string) (CommandRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.commands[id]
	if !ok {
		return CommandRecord{}, ErrNotFound
	}
	return v, nil
}
func (s *SQLite) AckCommand(_ context.Context, id string, at time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.commands[id]
	if !ok {
		return ErrNotFound
	}
	if v.AckedAt.IsZero() {
		v.AckedAt = at
		v.LeaseUntil = time.Time{}
		v.Command.Spec = nil
		v.Command.Handle = nil
		s.commands[id] = v
	}
	return nil
}

// RecordProviderDeleteResult mirrors SQLite's atomic replay guard for local tests.
func (s *SQLite) RecordProviderDeleteResult(_ context.Context, commandID, hostID, workerID string, event core.AuditEvent) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, ok := s.commands[commandID]
	if !ok || !rec.AckedAt.IsZero() || rec.HostID != hostID || rec.Command.WorkerID != workerID || rec.Command.Type != agent.CommandDelete {
		return false, nil
	}
	if s.providerDeleteSeen == nil {
		s.providerDeleteSeen = make(map[string]bool)
	}
	if s.providerDeleteSeen[commandID] {
		return false, nil
	}
	if event.CreatedAt.IsZero() {
		event.CreatedAt = time.Now().UTC()
	}
	s.providerDeleteSeen[commandID] = true
	s.audit = append(s.audit, event)
	return true, nil
}

func (s *SQLite) ProviderDeleteSummary(context.Context) (ProviderDeleteSummary, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var summary ProviderDeleteSummary
	for _, event := range s.audit {
		if event.Action != "provider_delete_result" {
			continue
		}
		summary.Reports++
		if event.Result == "agent_reported_failure" {
			summary.Failures++
		}
		if duration := providerDeleteDuration(event.SafeDetail); duration > 0 {
			summary.Measured++
			if duration > int64(^uint64(0)>>1)-summary.DurationTotalNanos {
				summary.DurationTotalNanos = int64(^uint64(0) >> 1)
			} else {
				summary.DurationTotalNanos += duration
			}
		}
		observed := event.CreatedAt
		if summary.FirstObservedAt == nil || observed.Before(*summary.FirstObservedAt) {
			summary.FirstObservedAt = &observed
		}
		if summary.LastObservedAt == nil || observed.After(*summary.LastObservedAt) {
			summary.LastObservedAt = &observed
		}
	}
	summary.Scope = "durable-audit-ledger"
	summary.PhysicalReclamation = false
	return summary, nil
}

func (s *SQLite) ReleaseFailedCreate(_ context.Context, hostID, workerID, commandID string, at time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.commands[commandID].expiredAttempt(hostID, workerID) {
		return nil
	}
	h, w := s.hosts[hostID], s.workers[workerID]
	if event, changed := releaseFailedCreate(&h, &w, at); changed {
		s.hosts[hostID], s.workers[workerID] = h, w
		s.audit = append(s.audit, event)
	}
	return nil
}
