package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/eutelic/runnerhub/internal/alertwebhook"
	"github.com/eutelic/runnerhub/internal/auth"
	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/store"
)

// fleetAlertHoldLimit bounds how long maintenance may silence alerts, in case
// it never ends cleanly. It covers draining long jobs in most fleets.
const fleetAlertHoldLimit = 2 * time.Hour

// fleetAlertMaintenance reports whether maintenance currently holds alerts and,
// if not, since when observations count again towards announcing one.
func fleetAlertMaintenance(state store.MaintenanceState, now time.Time) (held bool, baseline time.Time) {
	if !state.Paused {
		return false, state.ResumedAt
	}
	limit := state.RequestedAt.Add(fleetAlertHoldLimit)
	return now.Before(limit), limit
}

// FleetAlertsHeld reports whether notifications must wait: during maintenance,
// and after a restart until a sample shows which queued ones are still true.
func (s *Service) FleetAlertsHeld(ctx context.Context) bool {
	return s.fleetAlertsHeldAt(ctx, time.Now())
}

func (s *Service) fleetAlertsHeldAt(ctx context.Context, now time.Time) bool {
	state, err := s.maintenanceState(ctx)
	if err != nil {
		return true // the store is failing; try again shortly
	}
	held, _ := fleetAlertMaintenance(state, now)
	return held || !s.fleetAlertsSampled.Load()
}

// holdFleetAlerts keeps incidents as they are during maintenance, when missing
// hosts and listeners prove nothing. Recovery has to be confirmed afterwards.
func (s *Service) holdFleetAlerts(ctx context.Context, alerts store.FleetAlertStore, now time.Time) error {
	open, err := alerts.ListOpenFleetAlerts(ctx)
	if err != nil {
		return err
	}
	for _, alert := range open {
		if alert.State != store.FleetAlertResolving {
			continue
		}
		if err := s.recoverFleetAlert(ctx, alerts, alert, true, "", now); err != nil {
			return err
		}
	}
	return nil
}

func stableAlertID(parts ...string) string {
	h := sha256.New()
	for _, part := range parts {
		h.Write([]byte(strconv.Quote(part)))
	}
	return hex.EncodeToString(h.Sum(nil)[:16])
}

// fleetIncidentID identifies one occurrence of an alert, from first
// observation to resolution. It survives restarts.
func fleetIncidentID(alert store.FleetAlert) string {
	return stableAlertID(alert.ID, strconv.FormatInt(alert.FirstSeenAt.UnixNano(), 10))
}

// announceableSeverity returns the highest severity of alert that has lasted
// long enough to announce now, or "" if nothing should be waiting to be sent.
// It depends only on the alert, never on what was sent before.
func (s *Service) announceableSeverity(alert store.FleetAlert, now time.Time) string {
	if s.AlertNotifier == nil || alert.MutedUntil.After(now) {
		return ""
	}
	lasted := func(since time.Time) bool {
		if s.fleetAlertBaseline.After(since) {
			since = s.fleetAlertBaseline
		}
		return !now.Before(since.Add(s.AlertNotifier.Delay()))
	}
	severity := alert.Severity
	if !lasted(alert.FirstSeenAt) {
		return ""
	}
	if severity == "critical" && alert.SeveritySince.After(alert.FirstSeenAt) && !lasted(alert.SeveritySince) {
		severity = "warning" // the problem lasted, but not yet at this severity
	}
	rank := alertwebhook.SeverityRank
	acknowledged := !alert.AcknowledgedAt.IsZero() && (alert.AcknowledgedSeverity == "" || rank(severity) <= rank(alert.AcknowledgedSeverity))
	if acknowledged || rank(severity) < rank(s.AlertNotifier.MinSeverity()) {
		return ""
	}
	return severity
}

// saveFleetAlert saves an open alert. Only an alert detected by the current
// sample may have an open notification waiting; otherwise any is withdrawn.
func (s *Service) saveFleetAlert(ctx context.Context, alerts store.FleetAlertStore, alert store.FleetAlert, detected bool, now time.Time) error {
	outbox, durable := s.Store.(store.FleetAlertDeliveryStore)
	if !durable {
		return alerts.UpsertFleetAlert(ctx, alert)
	}
	var event *store.FleetAlertDelivery
	if detected {
		if severity := s.announceableSeverity(alert, now); severity != "" {
			alert.Announced = true
			snapshot := alert
			snapshot.Severity = severity
			event = &store.FleetAlertDelivery{Event: store.FleetAlertEventOpen, State: store.DeliveryPending, Alert: snapshot, CreatedAt: now, NextAttemptAt: now}
		}
	}
	if err := outbox.SaveFleetAlertIncident(ctx, alert, fleetIncidentID(alert), event); err != nil {
		return err
	}
	if event != nil {
		s.AlertNotifier.Wake()
	}
	return nil
}

func (s *Service) saveResolvedFleetAlert(ctx context.Context, alerts store.FleetAlertStore, alert store.FleetAlert, detail string, now time.Time) error {
	outbox, durable := s.Store.(store.FleetAlertDeliveryStore)
	if !durable {
		return alerts.UpsertFleetAlert(ctx, alert)
	}
	incident := fleetIncidentID(alert)
	if s.AlertNotifier == nil {
		return outbox.ResolveFleetAlertIncident(ctx, alert, incident, nil)
	}
	snapshot := alert
	snapshot.Detail = detail
	event := store.FleetAlertDelivery{Event: store.FleetAlertEventResolve,
		State: store.DeliveryPending, Alert: snapshot, CreatedAt: now, NextAttemptAt: now}
	if alert.MutedUntil.After(now) {
		event.NextAttemptAt = alert.MutedUntil
	}
	if err := outbox.ResolveFleetAlertIncident(ctx, alert, incident, &event); err != nil {
		return err
	}
	s.AlertNotifier.Wake()
	return nil
}

type fleetAlertDeliveryStatus struct {
	Configured bool `json:"configured"`
	// Endpoint is only the scheme and host, and only admins see it.
	Endpoint     string                    `json:"endpoint,omitempty"`
	Format       string                    `json:"format,omitempty"`
	MinSeverity  string                    `json:"minSeverity,omitempty"`
	DelaySeconds int64                     `json:"delaySeconds,omitempty"`
	CanTest      bool                      `json:"canTest"`
	Last         *fleetAlertDeliveryResult `json:"last,omitempty"`
}

type fleetAlertDeliveryResult struct {
	Event         string    `json:"event"`
	Title         string    `json:"title"`
	State         string    `json:"state"`
	Attempts      int       `json:"attempts"`
	LastAttemptAt time.Time `json:"lastAttemptAt"`
	NextAttemptAt time.Time `json:"nextAttemptAt,omitzero"`
	StatusCode    int       `json:"statusCode,omitempty"`
	Error         string    `json:"error,omitempty"`
}

func deliveryResult(d store.FleetAlertDelivery) *fleetAlertDeliveryResult {
	out := &fleetAlertDeliveryResult{Event: d.Event, Title: d.Alert.Title, State: d.State, Attempts: d.Attempts,
		LastAttemptAt: d.LastAttemptAt, StatusCode: d.LastStatus, Error: d.LastError}
	if d.State == store.DeliveryPending {
		out.NextAttemptAt = d.NextAttemptAt
	}
	return out
}

func (s *Service) fleetAlertDelivery(w http.ResponseWriter, r *http.Request) {
	if s.AlertNotifier == nil {
		writeJSON(w, http.StatusOK, fleetAlertDeliveryStatus{})
		return
	}
	n := s.AlertNotifier
	out := fleetAlertDeliveryStatus{Configured: true, Format: n.Format(), MinSeverity: n.MinSeverity(), DelaySeconds: int64(n.Delay() / time.Second)}
	if auth.PrincipalFrom(r.Context()).IsAdmin() {
		out.CanTest = true
		out.Endpoint = n.Endpoint()
	}
	if outbox, ok := s.Store.(store.FleetAlertDeliveryStore); ok {
		last, err := outbox.LastFleetAlertDelivery(r.Context())
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			problem(w, http.StatusInternalServerError, err)
			return
		}
		if err == nil {
			out.Last = deliveryResult(last)
		}
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Service) testFleetAlertDelivery(w http.ResponseWriter, r *http.Request) {
	if !auth.PrincipalFrom(r.Context()).IsAdmin() {
		problem(w, http.StatusForbidden, errors.New("admin access required to send a test notification"))
		return
	}
	if s.AlertNotifier == nil {
		problem(w, http.StatusConflict, errors.New("alert delivery is not configured; set RUNNERHUB_ALERT_WEBHOOK_URL"))
		return
	}
	sent, err := s.AlertNotifier.SendTest(r.Context())
	if errors.Is(err, alertwebhook.ErrTestInProgress) {
		problem(w, http.StatusConflict, err)
		return
	}
	if err != nil {
		problem(w, http.StatusInternalServerError, errors.New("the test was attempted but its result could not be saved"))
		return
	}
	_ = s.Store.AppendAudit(r.Context(), core.AuditEvent{Actor: actor(r.Context()), Action: "fleet_alert_delivery_test", ResourceType: "fleet_alert_delivery", ResourceID: sent.ID, Result: sent.State, SafeDetail: sent.LastError})
	writeJSON(w, http.StatusOK, deliveryResult(sent))
}
