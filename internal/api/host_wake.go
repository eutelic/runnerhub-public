package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/eutelic/runnerhub/internal/agent"
	"github.com/eutelic/runnerhub/internal/auth"
	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/store"
)

func (s *Service) setHostWakeSettings(w http.ResponseWriter, r *http.Request) {
	if !auth.PrincipalFrom(r.Context()).IsAdmin() {
		problem(w, http.StatusForbidden, errors.New("changing wake settings requires admin access"))
		return
	}
	var in core.WakeSettings
	if !decode(w, r, &in) {
		return
	}
	var err error
	if in.MAC, err = core.NormalizeMAC(in.MAC); err != nil {
		problem(w, http.StatusBadRequest, err)
		return
	}
	if in.ViaHostID == r.PathValue("id") {
		problem(w, http.StatusBadRequest, errors.New("a host cannot wake itself; choose another host on the same network"))
		return
	}
	via, err := s.Store.GetHost(r.Context(), in.ViaHostID)
	switch {
	case errors.Is(err, store.ErrNotFound):
		problem(w, http.StatusBadRequest, errors.New("viaHostId must be the ID of an enrolled host"))
		return
	case err != nil:
		problem(w, http.StatusInternalServerError, err)
		return
	case via.State == core.HostArchived:
		problem(w, http.StatusBadRequest, errors.New("an archived host cannot send the wake packet"))
		return
	}
	detail := in.MAC + " via " + via.ID
	if in.AutoWake {
		detail += ", automatic wake on"
	}
	s.changeHostWakeSettings(w, r, "set_host_wake_settings", detail, &in)
}

func (s *Service) clearHostWakeSettings(w http.ResponseWriter, r *http.Request) {
	if !auth.PrincipalFrom(r.Context()).IsAdmin() {
		problem(w, http.StatusForbidden, errors.New("changing wake settings requires admin access"))
		return
	}
	s.changeHostWakeSettings(w, r, "clear_host_wake_settings", "", nil)
}

// changeHostWakeSettings also drops the last attempt, which used the old ones,
// and lets automatic wake start over.
func (s *Service) changeHostWakeSettings(w http.ResponseWriter, r *http.Request, action, detail string, settings *core.WakeSettings) {
	var dropped *core.WakeAttempt
	h, err := s.mutateHost(r.Context(), r.PathValue("id"), func(h *core.Host) error {
		dropped = h.WakeAttempt
		h.SetWakeSettings(settings)
		h.WakeAttempt = nil
		h.ResetAutoWake()
		return nil
	})
	if err != nil {
		writeHostMutationError(w, err, "archived hosts cannot be edited")
		return
	}
	if dropped != nil {
		_ = s.Store.AckCommand(r.Context(), dropped.CommandID, time.Now().UTC())
	}
	_ = s.Store.AppendAudit(r.Context(), core.AuditEvent{
		Actor: actor(r.Context()), Action: action, ResourceType: "host", ResourceID: h.ID, Result: "ok", SafeDetail: detail,
	})
	writeJSON(w, http.StatusOK, h)
}

// wakeHost asks the chosen host's agent to send the packet. The outcome is
// asynchronous: a heartbeat clears the attempt, and a failure raises an alert.
func (s *Service) wakeHost(w http.ResponseWriter, r *http.Request) {
	h, err := s.startWake(r.Context(), r.PathValue("id"), wakeRequest{actor: actor(r.Context())}, time.Now().UTC())
	if err != nil {
		writeHostMutationError(w, err, "archived hosts cannot be woken")
		return
	}
	writeJSON(w, http.StatusAccepted, h)
}

type wakeRequest struct {
	actor string
	// reason is set only for an automatic wake, which has more conditions.
	reason string
}

func (s *Service) wakeAllowed(req wakeRequest, h core.Host, now time.Time) error {
	if err := wakeable(h, now); err != nil || req.reason == "" {
		return err
	}
	return s.autoWakeable(h, now)
}

func (s *Service) wakeTimeout() time.Duration {
	if s.WakeTimeout <= 0 {
		return core.DefaultWakeTimeout
	}
	return s.WakeTimeout
}

// startWake is the only way to begin a wake attempt, by hand or automatically.
func (s *Service) startWake(ctx context.Context, hostID string, req wakeRequest, now time.Time) (core.Host, error) {
	if s.Hub == nil {
		return core.Host{}, hostStatusError{http.StatusServiceUnavailable, errors.New("host agent command channel unavailable")}
	}
	h, err := s.Store.GetHost(ctx, hostID)
	if err != nil {
		return core.Host{}, err
	}
	if err := s.wakeAllowed(req, h, now); err != nil {
		return core.Host{}, err
	}
	settings := *h.WakeSettings
	via, err := s.Store.GetHost(ctx, settings.ViaHostID)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return core.Host{}, err
	}
	if reason := wakeSenderOffline(settings, via, now); reason != "" {
		return core.Host{}, hostStatusError{http.StatusConflict, errors.New(reason)}
	}
	attempt := core.WakeAttempt{RequestedAt: now, RequestedBy: req.actor, Deadline: now.Add(s.wakeTimeout()), CommandID: "wake-host-" + randomID(), Reason: req.reason}
	var unverified, stopped bool
	var failure string
	h, err = s.mutateHost(ctx, h.ID, func(h *core.Host) error {
		if err := s.wakeAllowed(req, *h, now); err != nil {
			return err
		}
		if *h.WakeSettings != settings {
			return hostStatusError{http.StatusConflict, errors.New("the wake settings just changed; try again")}
		}
		next := attempt
		next.AutoAttempts = h.AutoWakeAttempts()
		if req.reason != "" {
			next.AutoAttempts++
		}
		enabled := h.IdleSleep != nil
		failure = h.WakeFailure(now)
		unverified = h.DropFailedWake(now)
		stopped = enabled && h.IdleSleep == nil
		h.WakeAttempt = &next
		return nil
	})
	if err != nil {
		return core.Host{}, err
	}
	// The attempt is stored: finish even if the caller goes away.
	ctx = context.WithoutCancel(ctx)
	if unverified {
		s.auditFailedWake(ctx, hostID, failure, stopped)
	}
	audit := core.AuditEvent{Actor: req.actor, Action: "wake_host", ResourceType: "host", ResourceID: hostID, Result: "ok", SafeDetail: "via " + via.ID}
	if req.reason != "" {
		audit.SafeDetail += ", automatically " + req.reason
	}
	if err := s.Hub.Enqueue(via.ID, agent.Command{
		ID: attempt.CommandID, WorkerID: attempt.CommandID, Provider: via.Provider, Type: agent.CommandWakeHost,
		WakeHost: &agent.WakeHostSpec{MAC: settings.MAC},
	}); err != nil {
		_ = s.failWakeAttempt(ctx, hostID, attempt.CommandID, "the wake command could not be queued")
		audit.Result = "error"
		_ = s.Store.AppendAudit(ctx, audit)
		return core.Host{}, hostStatusError{http.StatusInternalServerError, errors.New("could not queue the wake command")}
	}
	// Whatever ended the attempt before the command was queued could not
	// withdraw it. From here on, ending the attempt does.
	if h, err = s.Store.GetHost(ctx, hostID); err == nil && (h.WakeAttempt == nil || h.WakeAttempt.CommandID != attempt.CommandID) {
		err = hostStatusError{http.StatusConflict, errors.New("the host reported in or its settings changed before the wake packet was requested")}
	}
	if err != nil {
		_ = s.Store.AckCommand(ctx, attempt.CommandID, time.Now().UTC())
		// This changes nothing if the attempt has already ended.
		_ = s.failWakeAttempt(ctx, hostID, attempt.CommandID, "the wake command was withdrawn because the host could not be checked again")
		audit.Result, audit.SafeDetail = "error", audit.SafeDetail+": withdrawn"
		_ = s.Store.AppendAudit(ctx, audit)
		return core.Host{}, err
	}
	_ = s.Store.AppendAudit(ctx, audit)
	return h, nil
}

// wakeSenderOffline explains why via cannot send the packet, or returns "". A
// draining host's agent still runs, but nothing marks it offline.
func wakeSenderOffline(settings core.WakeSettings, via core.Host, now time.Time) string {
	if (via.State == core.HostOnline || via.State == core.HostDraining) && now.Sub(via.LastSeenAt) < time.Minute {
		return ""
	}
	return "host " + firstNonEmpty(via.Name, settings.ViaHostID) + ", which sends the wake packet, is not online"
}

func wakeable(h core.Host, now time.Time) error {
	switch {
	case h.State == core.HostArchived:
		return hostStatusError{http.StatusConflict, errors.New("archived hosts cannot be woken")}
	case h.WakeSettings == nil:
		return hostStatusError{http.StatusBadRequest, errors.New("this host has no wake settings; an admin must set its MAC address and the host that wakes it")}
	case h.State != core.HostOffline:
		return hostStatusError{http.StatusConflict, fmt.Errorf("only an offline host can be woken (current state: %s)", h.State)}
	case h.WakeState(now) == core.WakeWaking:
		return hostStatusError{http.StatusConflict, errors.New("this host is already being woken")}
	}
	return nil
}

// failWakeAttempt records why the packet was not sent, unless the attempt that
// the command belongs to is already over.
func (s *Service) failWakeAttempt(ctx context.Context, hostID, commandID, reason string) error {
	_, err := s.mutateHost(ctx, hostID, func(h *core.Host) error {
		if h.WakeAttempt == nil || h.WakeAttempt.CommandID != commandID || h.WakeAttempt.Error != "" {
			return errHostUnchanged
		}
		attempt := *h.WakeAttempt
		attempt.Error = truncate(reason)
		h.WakeAttempt = &attempt
		return nil
	})
	if errors.Is(err, errHostUnchanged) || errors.Is(err, store.ErrHostArchived) || errors.Is(err, store.ErrNotFound) {
		return nil
	}
	return err
}

// noteWakeSent records that the packet was sent, which a verified wake needs.
func (s *Service) noteWakeSent(ctx context.Context, hostID, commandID string) error {
	_, err := s.mutateHost(ctx, hostID, func(h *core.Host) error {
		if h.WakeAttempt == nil || h.WakeAttempt.CommandID != commandID {
			return errHostUnchanged
		}
		attempt := *h.WakeAttempt
		attempt.SentAt = time.Now().UTC()
		h.WakeAttempt = &attempt
		return nil
	})
	if errors.Is(err, errHostUnchanged) || errors.Is(err, store.ErrHostArchived) || errors.Is(err, store.ErrNotFound) {
		return nil
	}
	return err
}

func (s *Service) handleWakeHostResult(ctx context.Context, rec store.CommandRecord, viaHostID string, result agent.CommandResult) error {
	if rec.HostID != viaHostID || rec.Command.WorkerID != result.WorkerID {
		return errors.New("wake result identity mismatch")
	}
	hosts, err := s.Store.ListHosts(ctx)
	if err != nil {
		return err
	}
	for _, h := range hosts {
		if h.WakeAttempt == nil || h.WakeAttempt.CommandID != rec.Command.ID {
			continue
		}
		result = publicAgentResult(viaHostID, result)
		audit := core.AuditEvent{Actor: "agent:" + viaHostID, Action: "wake_host_result", ResourceType: "host", ResourceID: h.ID, Result: "ok", SafeDetail: "wake packet sent"}
		if !result.OK {
			reason := firstNonEmpty(result.SafeError, "the agent did not say why")
			if result.SafeError == agent.UnsupportedCommandError {
				reason = "the agent on host " + viaHostID + " is too old to send wake packets; update it"
			}
			if err := s.failWakeAttempt(ctx, h.ID, rec.Command.ID, reason); err != nil {
				return err
			}
			audit.Result, audit.SafeDetail = "error", truncate(reason)
		} else if err := s.noteWakeSent(ctx, h.ID, rec.Command.ID); err != nil {
			return err
		}
		_ = s.Store.AppendAudit(ctx, audit)
		return nil
	}
	return nil // The host woke, or its settings changed.
}

// expireWakeCommands withdraws commands that no agent answered in time, so
// they cannot wake a host much later or block archiving the sending host. It
// then reads hosts with a failed attempt again: a heartbeat may have ended the
// attempt since hosts was listed, and must not raise an alert.
func (s *Service) expireWakeCommands(ctx context.Context, hosts []core.Host, now time.Time) error {
	for i, h := range hosts {
		a := h.WakeAttempt
		if a == nil || a.Error == "" && now.Before(a.Deadline) {
			continue
		}
		if err := s.withdrawWakeCommand(ctx, h.ID, a.CommandID, now); err != nil {
			return err
		}
		fresh, err := s.Store.GetHost(ctx, h.ID)
		if err != nil {
			return err
		}
		hosts[i] = fresh
	}
	return nil
}

func (s *Service) withdrawWakeCommand(ctx context.Context, hostID, commandID string, now time.Time) error {
	rec, err := s.Store.GetCommand(ctx, commandID)
	if errors.Is(err, store.ErrNotFound) || err == nil && !rec.AckedAt.IsZero() {
		return nil
	}
	if err != nil {
		return err
	}
	if err := s.Store.AckCommand(ctx, commandID, now); err != nil {
		return err
	}
	return s.failWakeAttempt(ctx, hostID, commandID, "the sending agent did not confirm the wake packet in time")
}
