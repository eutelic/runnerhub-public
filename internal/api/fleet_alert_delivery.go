package api

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"strconv"
	"strings"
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
// long enough to announce to this destination now, or "" if nothing should be
// waiting to be sent there. It never depends on what was sent before.
func (s *Service) announceableSeverity(alert store.FleetAlert, to *alertwebhook.Notifier, now time.Time) string {
	if alert.MutedUntil.After(now) {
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
	if acknowledged || !to.Wants(alert.Cause, severity) {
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
	var events []store.FleetAlertDelivery
	if detected && s.AlertNotifier != nil {
		for _, to := range s.AlertNotifier.Destinations() {
			severity := s.announceableSeverity(alert, to, now)
			if severity == "" {
				continue
			}
			alert.Announced = true
			snapshot := alert
			snapshot.Severity = severity
			events = append(events, store.FleetAlertDelivery{Destination: to.Name(), Event: store.FleetAlertEventOpen, State: store.DeliveryPending, Alert: snapshot, CreatedAt: now, NextAttemptAt: now})
		}
	}
	if err := outbox.SaveFleetAlertIncident(ctx, alert, fleetIncidentID(alert), events); err != nil {
		return err
	}
	if len(events) > 0 {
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
	next := now
	if alert.MutedUntil.After(now) {
		next = alert.MutedUntil
	}
	// Whoever heard of the problem hears that it is over. The filters do not
	// apply, because the cause and severity can change during an incident.
	var events []store.FleetAlertDelivery
	for _, to := range s.AlertNotifier.Destinations() {
		events = append(events, store.FleetAlertDelivery{Destination: to.Name(), Event: store.FleetAlertEventResolve,
			State: store.DeliveryPending, Alert: snapshot, CreatedAt: now, NextAttemptAt: next})
	}
	if err := outbox.ResolveFleetAlertIncident(ctx, alert, incident, events); err != nil {
		return err
	}
	s.AlertNotifier.Wake()
	return nil
}

type fleetAlertDeliveryStatus struct {
	Configured   bool                    `json:"configured"`
	DelaySeconds int64                   `json:"delaySeconds,omitempty"`
	CanTest      bool                    `json:"canTest"`
	Destinations []fleetAlertDestination `json:"destinations,omitempty"`
}

type fleetAlertDestination struct {
	Name string `json:"name"`
	// Endpoint is only the scheme and host, and only admins see it.
	Endpoint    string                    `json:"endpoint,omitempty"`
	Format      string                    `json:"format"`
	MinSeverity string                    `json:"minSeverity"`
	Kinds       []string                  `json:"kinds,omitempty"`
	Last        *fleetAlertDeliveryResult `json:"last,omitempty"`
}

// fleetAlertTestResult is delivered only if every destination accepted the test.
type fleetAlertTestResult struct {
	State   string                      `json:"state"`
	Results []*fleetAlertDeliveryResult `json:"results"`
}

type fleetAlertDeliveryResult struct {
	Destination   string    `json:"destination"`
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
	out := &fleetAlertDeliveryResult{Destination: cmp.Or(d.Destination, alertwebhook.DefaultName), Event: d.Event, Title: d.Alert.Title, State: d.State, Attempts: d.Attempts,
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
	admin := auth.PrincipalFrom(r.Context()).IsAdmin()
	outbox, durable := s.Store.(store.FleetAlertDeliveryStore)
	out := fleetAlertDeliveryStatus{Configured: true, CanTest: admin, DelaySeconds: int64(s.AlertNotifier.Delay() / time.Second)}
	for _, n := range s.AlertNotifier.Destinations() {
		to := fleetAlertDestination{Name: n.DisplayName(), Format: n.Format(), MinSeverity: n.MinSeverity(), Kinds: n.Kinds()}
		if admin {
			to.Endpoint = n.Endpoint()
		}
		if durable {
			last, err := outbox.LastFleetAlertDelivery(r.Context(), n.Name())
			if err != nil && !errors.Is(err, store.ErrNotFound) {
				problem(w, http.StatusInternalServerError, err)
				return
			}
			if err == nil {
				to.Last = deliveryResult(last)
			}
		}
		out.Destinations = append(out.Destinations, to)
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Service) testFleetAlertDelivery(w http.ResponseWriter, r *http.Request) {
	if !auth.PrincipalFrom(r.Context()).IsAdmin() {
		problem(w, http.StatusForbidden, errors.New("admin access required to send a test notification"))
		return
	}
	if s.AlertNotifier == nil {
		problem(w, http.StatusConflict, errors.New("alert delivery is not configured; set RUNNERHUB_ALERT_WEBHOOK_URL or RUNNERHUB_ALERT_WEBHOOK_DESTINATIONS"))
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
	out := fleetAlertTestResult{State: store.DeliveryDelivered}
	for _, d := range sent {
		result := deliveryResult(d)
		if d.State != store.DeliveryDelivered {
			out.State = store.DeliveryFailed
		}
		out.Results = append(out.Results, result)
		_ = s.Store.AppendAudit(r.Context(), core.AuditEvent{Actor: actor(r.Context()), Action: "fleet_alert_delivery_test", ResourceType: "fleet_alert_delivery", ResourceID: d.ID,
			Result: d.State, SafeDetail: strings.TrimSuffix(result.Destination+": "+d.LastError, ": ")})
	}
	writeJSON(w, http.StatusOK, out)
}
