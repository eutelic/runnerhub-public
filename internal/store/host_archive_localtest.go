//go:build localtest

package store

import (
	"context"
	"fmt"
	"reflect"
	"time"

	"github.com/eutelic/runnerhub/internal/agent"
	"github.com/eutelic/runnerhub/internal/core"
)

func (s *SQLite) ArchiveHost(ctx context.Context, id, targetID string, now time.Time) (core.Host, error) {
	host, _, err := s.archiveHost(ctx, id, targetID, now, false, "")
	return host, err
}

func (s *SQLite) ForceArchiveHost(ctx context.Context, id, targetID, actor string, now time.Time) (core.Host, ForceArchiveReport, error) {
	return s.archiveHost(ctx, id, targetID, now, true, actor)
}

func (s *SQLite) attemptedCreatesLocked() map[string]bool {
	out := make(map[string]bool)
	for _, rec := range s.commands {
		if rec.Command.Type == agent.CommandCreate && rec.Attempts > 0 && rec.AckedAt.IsZero() && s.workers[rec.Command.WorkerID].HostID == rec.HostID {
			out[rec.Command.WorkerID] = true
		}
	}
	return out
}

func (s *SQLite) ListDeletedWorkersWithUnconfirmedCreate(context.Context) ([]core.Worker, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []core.Worker
	attempted := s.attemptedCreatesLocked()
	for id, w := range s.workers {
		if w.State == core.WorkerDeleted && (attempted[id] || w.UnconfirmedCreate) {
			out = append(out, w)
		}
	}
	return out, nil
}

func (s *SQLite) ReleaseLostHostWorker(_ context.Context, r LostWorkerRelease) (LostWorkerReleaseResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	host, ok := s.hosts[r.Before.HostID]
	if !ok || !reflect.DeepEqual(s.workers[r.Before.ID], r.Before) {
		return LostWorkerReleaseResult{}, nil
	}
	plan, ok := r.plan(&host, s.listening, s.attemptedCreatesLocked()[r.Before.ID])
	if !ok {
		return LostWorkerReleaseResult{}, nil
	}
	s.workers[r.Before.ID] = plan.Worker
	s.hosts[host.ID] = host
	plan.Saved = true
	if !r.QuarantineOnly && !r.Unassigned && r.Before.HostLostAt.IsZero() {
		plan.CommandsExpired = s.expireHostCommands(host.ID, r.Before.ID, r.Now)
	}
	return plan, nil
}

func (s *SQLite) expireHostCommands(hostID, workerID string, now time.Time) int {
	n := 0
	for id, cmd := range s.commands {
		if workerID != "" && cmd.Command.WorkerID != workerID && cmd.Command.Type == agent.CommandCreate && cmd.Attempts > 0 {
			continue
		}
		if cmd.HostID == hostID && cmd.AckedAt.IsZero() {
			cmd.AckedAt, cmd.LeaseUntil = now.UTC(), time.Time{}
			cmd.Expired = cmd.Command.Type == agent.CommandCreate
			cmd.Command = agent.Command{ID: id, WorkerID: cmd.Command.WorkerID, Type: cmd.Command.Type}
			s.commands[id] = cmd
			n++
		}
	}
	return n
}

func (s *SQLite) archiveHost(_ context.Context, id, targetID string, now time.Time, force bool, actor string) (core.Host, ForceArchiveReport, error) {
	var report ForceArchiveReport
	s.mu.Lock()
	defer s.mu.Unlock()
	host, ok := s.hosts[id]
	if !ok {
		return core.Host{}, report, ErrNotFound
	}
	if host.State == core.HostArchived {
		if targetID != host.MergedIntoHostID {
			return core.Host{}, report, fmt.Errorf("%w: archived identity cannot be re-merged", ErrHostNotArchivable)
		}
		report.AlreadyArchived = true
		return host, report, nil
	}
	if err := validateHostArchive(host, now); err != nil {
		return core.Host{}, report, err
	}
	if targetID != "" {
		target, ok := s.hosts[targetID]
		if !ok {
			return core.Host{}, report, fmt.Errorf("%w: merge target not found", ErrHostNotArchivable)
		}
		if err := validateMergeTarget(host, target, now); err != nil {
			return core.Host{}, report, err
		}
	}
	_, workers := s.placementSnapshotLocked()
	abandoned, err := archiveBlockers(host, workers, force)
	if err != nil {
		return core.Host{}, report, err
	}
	if force {
		for _, worker := range abandoned {
			worker = archiveWorker(&host, worker, now)
			s.workers[worker.ID] = worker
			report.WorkersReleased = append(report.WorkersReleased, worker.ID)
		}
		report.CommandsExpired = s.expireHostCommands(id, "", now)
	}
	for _, cmd := range s.commands {
		if cmd.HostID == id && cmd.AckedAt.IsZero() {
			return core.Host{}, report, fmt.Errorf("%w: unacknowledged agent commands remain", ErrHostNotArchivable)
		}
	}
	if a := host.WakeAttempt; a != nil {
		if cmd, ok := s.commands[a.CommandID]; ok && cmd.AckedAt.IsZero() {
			cmd.AckedAt, cmd.LeaseUntil = now.UTC(), time.Time{}
			s.commands[a.CommandID] = cmd
		}
		host.WakeAttempt = nil
	}
	host.State = core.HostArchived
	host.ArchivedAt = now.UTC()
	host.MergedIntoHostID = targetID
	if force {
		s.audit = append(s.audit, forceArchiveAudit(host, report, actor))
	}
	s.hosts[id] = host
	return host, report, nil
}

func (s *SQLite) ResolveLostCleanup(_ context.Context, r LostCleanupResolution) (core.LostWorkerCleanup, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	host, ok := s.hosts[r.HostID]
	if !ok {
		return core.LostWorkerCleanup{}, ErrNotFound
	}
	entry, event, err := r.apply(&host)
	if err != nil {
		return core.LostWorkerCleanup{}, err
	}
	s.hosts[r.HostID] = host
	s.audit = append(s.audit, event)
	return entry, nil
}
