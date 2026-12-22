package api

import (
	"context"
	"errors"
	"time"

	"github.com/eutelic/runnerhub/internal/agent"
	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/store"
)

const (
	hostDiagnosticsCacheTTL = 30 * time.Second
	hostDiagnosticsTimeout  = 15 * time.Second
)

type hostDiagnosticsFlight struct {
	done   chan struct{}
	result agent.HostDiagnosticsResult
	err    error
}

type hostDiagnosticsCacheEntry struct {
	result    agent.HostDiagnosticsResult
	checkedAt time.Time
}

func (s *Service) requestHostDiagnostics(ctx context.Context, host core.Host) (agent.HostDiagnosticsResult, error) {
	if s.Hub == nil {
		return agent.HostDiagnosticsResult{}, errors.New("host agent command channel unavailable")
	}
	if host.State != core.HostOnline && host.State != core.HostDraining {
		return agent.HostDiagnosticsResult{}, errors.New("host is not online")
	}
	if host.LastSeenAt.IsZero() || time.Since(host.LastSeenAt) >= time.Minute {
		return agent.HostDiagnosticsResult{}, errors.New("host heartbeat is stale")
	}

	s.hostDiagnosticsMu.Lock()
	if cached, ok := s.hostDiagnosticsCache[host.ID]; ok && time.Since(cached.checkedAt) < hostDiagnosticsCacheTTL {
		s.hostDiagnosticsMu.Unlock()
		return cached.result, nil
	}
	flight := s.hostDiagnosticsFlights[host.ID]
	if flight == nil {
		if s.hostDiagnosticsFlights == nil {
			s.hostDiagnosticsFlights = make(map[string]*hostDiagnosticsFlight)
		}
		if s.hostDiagnosticsCache == nil {
			s.hostDiagnosticsCache = make(map[string]hostDiagnosticsCacheEntry)
		}
		flight = &hostDiagnosticsFlight{done: make(chan struct{})}
		s.hostDiagnosticsFlights[host.ID] = flight
		go s.runHostDiagnostics(ctx, host.ID, host.Provider, flight)
	}
	s.hostDiagnosticsMu.Unlock()
	select {
	case <-flight.done:
		return flight.result, flight.err
	case <-ctx.Done():
		return agent.HostDiagnosticsResult{}, ctx.Err()
	}
}

func (s *Service) runHostDiagnostics(requestCtx context.Context, hostID, provider string, flight *hostDiagnosticsFlight) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(requestCtx), hostDiagnosticsTimeout)
	defer cancel()
	host, err := s.Store.GetHost(ctx, hostID)
	if err != nil || (host.State != core.HostOnline && host.State != core.HostDraining) || host.Provider != provider || host.LastSeenAt.IsZero() || time.Since(host.LastSeenAt) >= time.Minute {
		s.finishHostDiagnostics(hostID, flight, agent.HostDiagnosticsResult{}, errors.New("host is no longer available for diagnostics"))
		return
	}
	commandID := "host-diagnostics-" + randomID()
	waiter := make(chan agent.CommandResult, 1)
	s.hostDiagnosticsMu.Lock()
	if s.hostDiagnosticsWaiters == nil {
		s.hostDiagnosticsWaiters = make(map[string]chan agent.CommandResult)
	}
	s.hostDiagnosticsWaiters[commandID] = waiter
	s.hostDiagnosticsMu.Unlock()
	defer func() {
		s.hostDiagnosticsMu.Lock()
		delete(s.hostDiagnosticsWaiters, commandID)
		s.hostDiagnosticsMu.Unlock()
	}()

	command := agent.Command{
		ID: commandID, WorkerID: commandID, Provider: provider, Type: agent.CommandHostDiagnostics,
		HostDiagnostics: &agent.HostDiagnosticsSpec{HostID: hostID},
	}
	if err := s.Hub.Enqueue(hostID, command); err != nil {
		s.finishHostDiagnostics(hostID, flight, agent.HostDiagnosticsResult{}, errors.New("could not queue host diagnostics"))
		return
	}
	select {
	case result := <-waiter:
		if !result.OK || result.HostDiagnostics == nil {
			s.finishHostDiagnostics(hostID, flight, agent.HostDiagnosticsResult{}, errors.New("host diagnostics probe failed"))
			return
		}
		s.finishHostDiagnostics(hostID, flight, *result.HostDiagnostics, nil)
	case <-ctx.Done():
		ackCtx, ackCancel := context.WithTimeout(context.WithoutCancel(requestCtx), 2*time.Second)
		_ = s.Store.AckCommand(ackCtx, commandID, time.Now().UTC())
		ackCancel()
		s.finishHostDiagnostics(hostID, flight, agent.HostDiagnosticsResult{}, errors.New("host diagnostics probe timed out"))
	}
}

func (s *Service) finishHostDiagnostics(hostID string, flight *hostDiagnosticsFlight, result agent.HostDiagnosticsResult, err error) {
	s.hostDiagnosticsMu.Lock()
	defer s.hostDiagnosticsMu.Unlock()
	flight.result, flight.err = result, err
	if err == nil {
		s.hostDiagnosticsCache[hostID] = hostDiagnosticsCacheEntry{result: result, checkedAt: time.Now()}
	}
	if s.hostDiagnosticsFlights[hostID] == flight {
		delete(s.hostDiagnosticsFlights, hostID)
	}
	close(flight.done)
}

func (s *Service) handleHostDiagnosticsResult(ctx context.Context, rec store.CommandRecord, hostID string, result agent.CommandResult) error {
	spec := rec.Command.HostDiagnostics
	if rec.Command.Type != agent.CommandHostDiagnostics || spec == nil || rec.HostID != hostID || spec.HostID != hostID || rec.Command.WorkerID != result.WorkerID {
		return errors.New("host diagnostics result identity mismatch")
	}
	if result.OK {
		probe := result.HostDiagnostics
		if probe == nil || probe.HostID != hostID || probe.ObservedAt.IsZero() || probe.Capabilities.Provider != rec.Command.Provider {
			return errors.New("host diagnostics result data is incomplete")
		}
		for _, item := range probe.Network {
			if !knownHostDiagnosticTarget(item.Target) || (item.Status != "reachable" && item.Status != "unreachable") || item.DurationMillis < 0 || item.DurationMillis > 30000 {
				return errors.New("host diagnostics result contains an invalid network probe")
			}
		}
	} else if result.HostDiagnostics != nil {
		return errors.New("failed host diagnostics result included probe data")
	}
	s.hostDiagnosticsMu.Lock()
	waiter := s.hostDiagnosticsWaiters[rec.Command.ID]
	s.hostDiagnosticsMu.Unlock()
	if waiter != nil {
		select {
		case waiter <- result:
		default:
		}
	}
	return nil
}

func knownHostDiagnosticTarget(target string) bool {
	switch target {
	case "github-api", "github-web", "container-registry":
		return true
	default:
		return false
	}
}
