//go:build !localtest

package api

import (
	"database/sql"
	"fmt"
	"math/rand/v2"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/alertwebhook"
	"github.com/eutelic/runnerhub/internal/store"
)

// TestFleetAlertModel drives random but reproducible sequences of listener
// states, operator actions, maintenance, restarts and delivery outcomes, and
// checks after each step what must always hold. The expectations come only from
// what the model fed in and what was sent, not from the code's own records.
//
//	RUNNERHUB_ALERT_MODEL_SEEDS=20000 go test ./internal/api -run TestFleetAlertModel
//	RUNNERHUB_ALERT_MODEL_FIRST=1234 RUNNERHUB_ALERT_MODEL_SEEDS=1 go test ...
func TestFleetAlertModel(t *testing.T) {
	first, seeds := 1, 40
	if v, err := strconv.Atoi(os.Getenv("RUNNERHUB_ALERT_MODEL_FIRST")); err == nil {
		first = v
	}
	if v, err := strconv.Atoi(os.Getenv("RUNNERHUB_ALERT_MODEL_SEEDS")); err == nil {
		seeds = v
	}
	for seed := first; seed < first+seeds; seed++ {
		t.Run(fmt.Sprint("seed", seed), func(t *testing.T) {
			t.Parallel()
			newAlertModel(t, uint64(seed)).run()
		})
	}
}

const modelHistory = 3

type modelPool struct {
	state   string // what the listener reports; "" is no status at all
	silent  bool   // the last status is kept but no longer refreshed
	updated time.Time

	unrecovered bool // part of a problem in a sample and not seen ready since
	lastReady   bool // ready in the last sample
	failures    int  // consecutive failing samples
	acked       int  // severity rank acknowledged during this problem
	mutedUntil  time.Time
}

// modelIncident is what the receiver may know about one incident.
type modelIncident struct {
	openID      map[string]string    // severity -> event ID not yet settled
	announced   map[string]time.Time // severity -> delivered or given up
	mayHave     bool                 // an open event arrived or may have
	resolveID   string
	resolveDone bool
}

type alertModel struct {
	*alertFleet
	db        *sql.DB
	rng       *rand.Rand
	pools     map[string]*modelPool
	ids       []string
	incidents map[string]*modelIncident
	paused    bool
	pausedAt  time.Time
	legacy    []string // pools an old release recorded as failing together; until the first sample
	fresh     bool     // a sample ran since the last restart or maintenance change
	inFlight  *store.FleetAlertDelivery
	outcome   string
	before    map[string]store.FleetAlert // open alerts after the previous step
	trace     []string
}

func newAlertModel(t *testing.T, seed uint64) *alertModel {
	rng := rand.New(rand.NewPCG(seed, 509))
	cfg := webhookConfig
	cfg.Delay = []time.Duration{2, 5, 10, 20}[rng.IntN(4)] * time.Minute
	cfg.MinSeverity = []string{"warning", "warning", "critical"}[rng.IntN(3)]
	count := 1 + rng.IntN(6)
	m := &alertModel{alertFleet: newAlertFleet(t, count, cfg), rng: rng, pools: map[string]*modelPool{}, incidents: map[string]*modelIncident{}}
	for i := range count {
		id := fmt.Sprintf("p%02d", i)
		m.ids = append(m.ids, id)
		m.pools[id] = &modelPool{state: "ready", updated: m.now}
	}
	m.logf("%d pools, delay %s, minimum %s", count, cfg.Delay, cfg.MinSeverity)
	if rng.IntN(4) == 0 {
		m.seedLegacy()
	}
	return m
}

// seedLegacy starts from alerts stored by a release without grouping.
func (m *alertModel) seedLegacy() {
	if m.rng.IntN(3) == 0 {
		m.legacyAlert(listenerIncidentID, "no_ready_listeners", "fleet", "listeners", "critical", "", m.now.Add(-15*time.Minute))
		m.logf("legacy fleet alert")
	}
	together := m.rng.IntN(2) == 0
	for _, id := range m.ids {
		if m.rng.IntN(3) == 0 {
			continue
		}
		start, extra := m.now.Add(-time.Duration(10+m.rng.IntN(8))*time.Minute), ""
		if together {
			start = m.now.Add(-20 * time.Minute)
			m.legacy = append(m.legacy, id)
		}
		pool := m.pools[id]
		pool.state, pool.unrecovered = m.randomState(), true
		if together && m.rng.IntN(2) == 0 {
			pool.state = "error"
		}
		if m.rng.IntN(4) == 0 {
			extra, pool.acked = fmt.Sprintf(`"acknowledgedAt":%q`, start.Add(time.Minute).Format(time.RFC3339)), 1
		}
		m.legacyAlert("listener:"+id, "listener_error", "pool", id, "warning", extra, start)
		m.logf("legacy alert %s %s", id, extra)
	}
}

func (m *alertModel) logf(format string, args ...any) {
	m.trace = append(m.trace, m.now.Format("15:04:05 ")+fmt.Sprintf(format, args...))
}

func (m *alertModel) failf(format string, args ...any) {
	m.t.Helper()
	m.t.Fatalf("%s\nlast steps:\n  %s", fmt.Sprintf(format, args...), strings.Join(m.trace[max(0, len(m.trace)-60):], "\n  "))
}

func (m *alertModel) must(err error) {
	m.t.Helper()
	if err != nil {
		m.failf("%v", err)
	}
}

func (m *alertModel) randomState() string {
	return []string{"ready", "ready", "ready", "error", "error", "backing_off", "starting", ""}[m.rng.IntN(8)]
}

func (m *alertModel) run() {
	for range 120 {
		m.step()
		m.check()
	}
	m.settleFailing()
	m.settleHealthy()
}

func (m *alertModel) step() {
	switch n := m.rng.IntN(100); {
	case n < 45:
		for range 1 + m.rng.IntN(4) {
			m.tick()
			m.check()
		}
	case n < 65:
		m.changeStates()
	case n < 73:
		m.operatorAction()
	case n < 78:
		m.toggleMaintenance()
	case n < 81 && !m.paused:
		m.toggleMaintenance() // a pause that no sample sees
		m.now = m.now.Add(time.Duration(5+m.rng.IntN(30)) * time.Second)
		m.toggleMaintenance()
	case n < 85:
		m.restart()
	case n < 87:
		m.now = m.now.Add(time.Duration(m.rng.IntN(150)) * time.Minute)
		m.logf("time passes")
	default:
		m.deliver([]string{"accepted", "accepted", "rejected", "uncertain", "crash"}[m.rng.IntN(5)], m.rng.IntN(3) == 0)
	}
	if m.rng.IntN(4) == 0 {
		m.prune()
	}
}

func (m *alertModel) changeStates() {
	state, silent := m.randomState(), m.rng.IntN(6) == 0
	chosen := []string{m.ids[m.rng.IntN(len(m.ids))]}
	switch m.rng.IntN(3) {
	case 0:
		chosen = m.ids
	case 1:
		chosen = slices.DeleteFunc(slices.Clone(m.ids), func(string) bool { return m.rng.IntN(2) == 0 })
	}
	for _, id := range chosen {
		m.pools[id].state, m.pools[id].silent = state, silent
	}
	m.logf("%v -> %q silent=%v", chosen, state, silent)
}

func (m *alertModel) held() bool {
	return m.paused && m.now.Before(m.pausedAt.Add(2*time.Hour))
}

// tick advances to the next minute, refreshes listener statuses and samples.
func (m *alertModel) tick() {
	m.now = m.now.Add(time.Minute)
	statuses := map[string]scaleSetStatusResponse{}
	states, noneReady := []string{}, true
	for _, id := range m.ids {
		pool := m.pools[id]
		if !pool.silent {
			pool.updated = m.now
		}
		isStale := m.now.Sub(pool.updated) > 2*time.Minute
		states = append(states, fmt.Sprintf("%s/%v", pool.state, isStale))
		if pool.state != "" {
			statuses[id] = scaleSetStatusResponse{PoolID: id, State: pool.state, UpdatedAt: pool.updated}
		}
		noneReady = noneReady && pool.state != "" && (pool.state != "ready" || isStale)
		if m.held() {
			pool.failures = 0
			continue
		}
		pool.lastReady = pool.state == "ready" && !isStale
		switch {
		case pool.lastReady:
			pool.unrecovered, pool.acked, pool.mutedUntil, pool.failures = false, 0, time.Time{}, 0
		case pool.state == "error" || pool.state == "backing_off" || pool.state == "ready":
			pool.unrecovered = true
			pool.failures++
		default:
			pool.failures = 0
		}
	}
	if noneReady && !m.held() {
		for _, pool := range m.pools {
			pool.unrecovered = true // the whole fleet is down, whatever each reports
		}
	}
	m.svc.scaleSetStatuses = statuses
	m.must(m.svc.reconcileFleetAlertsAt(m.t.Context(), m.now))
	if !m.held() {
		m.fresh = true
		m.checkLegacy()
	}
	m.logf("sample %v held=%v -> %s", states, m.held(), m.openIDs())
	if m.inFlight != nil {
		m.finish()
	}
}

// checkLegacy verifies after the first sample that a shared failure recorded by
// an old release became one incident, however many of its rows are silenced.
func (m *alertModel) checkLegacy() {
	recorded := len(m.legacy)
	failing := slices.DeleteFunc(m.legacy, func(id string) bool {
		pool := m.pools[id]
		return pool.failures == 0 || pool.acked > 0 || pool.mutedUntil.After(m.now)
	})
	m.legacy = nil
	if recorded < listenerGroupOpens || len(failing) < 2 {
		return
	}
	for _, alert := range m.openAlerts() {
		if alert.ID != listenerIncidentID && slices.Contains(failing, alert.AffectedID) {
			m.failf("%s of a shared legacy failure was not grouped", alert.ID)
		}
	}
}

func (m *alertModel) openAlerts() []store.FleetAlert {
	open, err := m.st.ListOpenFleetAlerts(m.t.Context())
	m.must(err)
	return open
}

// covers lists the pools whose current problem alert stands for.
func covers(alert store.FleetAlert) []string {
	if alert.ID != listenerIncidentID {
		return []string{alert.AffectedID}
	}
	var out []string
	for _, pool := range alert.AffectedPools {
		if !pool.Since.IsZero() {
			out = append(out, pool.ID)
		}
	}
	return out
}

func (m *alertModel) operatorAction() {
	open := m.openAlerts()
	if len(open) == 0 {
		return
	}
	alert := open[m.rng.IntN(len(open))]
	action := []string{"acknowledge", "acknowledge", "mute", "unmute"}[m.rng.IntN(4)]
	m.logf("%s %s", action, alert.ID)
	m.must(m.svc.applyFleetAlertAction(m.t.Context(), m.st, &alert, action, m.now))
	for _, id := range covers(alert) {
		pool := m.pools[id]
		if !pool.unrecovered {
			continue
		}
		switch action {
		case "acknowledge":
			pool.acked = alertwebhook.SeverityRank(alert.Severity)
		case "mute":
			pool.mutedUntil = m.now.Add(time.Hour)
		case "unmute":
			pool.mutedUntil = time.Time{}
		}
	}
	if action == "unmute" {
		delete(m.before, alert.ID)
	}
}

func (m *alertModel) toggleMaintenance() {
	m.paused = !m.paused
	m.fresh = false
	m.logf("maintenance paused=%v", m.paused)
	if m.paused {
		m.pausedAt = m.now
		m.pause()
	} else {
		m.resume()
	}
}

func (m *alertModel) restart() {
	m.logf("restart")
	if m.inFlight != nil {
		if m.rng.IntN(2) == 0 {
			m.outcome = "crash"
		}
		m.finish()
	}
	m.must(m.st.Close())
	m.open()
	m.fresh = false
	for _, pool := range m.pools {
		if m.rng.IntN(2) == 0 {
			pool.state = "" // has not reported to the new process yet
		}
	}
}

func (m *alertModel) incident(id string) *modelIncident {
	if m.incidents[id] == nil {
		m.incidents[id] = &modelIncident{openID: map[string]string{}, announced: map[string]time.Time{}}
	}
	return m.incidents[id]
}

// deliver sends the next due event, if the notifier would. Slow requests end
// after the next sample or restart instead of immediately.
func (m *alertModel) deliver(outcome string, slow bool) bool {
	if m.inFlight != nil || m.svc.fleetAlertsHeldAt(m.t.Context(), m.now) {
		return false
	}
	d, ok, err := m.st.ClaimFleetAlertDelivery(m.t.Context(), "", m.now, m.now.Add(40*time.Second))
	m.must(err)
	if !ok {
		return false
	}
	m.logf("send %s %s %s (%s, %s) %s slow=%v", d.Event, d.Alert.ID, d.Alert.Severity, d.IncidentID[:6], d.ID[:6], outcome, slow)
	if m.held() {
		m.failf("sent during maintenance")
	}
	known := m.incident(d.IncidentID)
	if d.Event == store.FleetAlertEventOpen {
		m.checkOpen(d, known)
	} else {
		m.checkResolve(d, known)
	}
	m.inFlight, m.outcome = &d, outcome
	if !slow {
		m.finish()
	}
	return true
}

func (m *alertModel) checkOpen(d store.FleetAlertDelivery, known *modelIncident) {
	severity := d.Alert.Severity
	if known.resolveID != "" {
		m.failf("open sent after the resolve")
	}
	if !m.fresh {
		m.failf("open sent on evidence from before a restart or maintenance")
	}
	alert := m.alert(d.Alert.ID)
	if !alert.Open() || fleetIncidentID(alert) != d.IncidentID {
		m.failf("open sent for a closed incident: %+v", alert)
	}
	ready := 0
	for _, pool := range m.pools {
		if pool.lastReady {
			ready++
		}
	}
	if d.Alert.ID == listenerIncidentID {
		if ready > 0 && len(m.pools)-ready < 2 {
			m.failf("incident announced with %d of %d listeners ready", ready, len(m.pools))
		}
	} else if m.pools[d.Alert.AffectedID].lastReady {
		m.failf("open sent for a recovered pool")
	}
	if alert.MutedUntil.After(m.now) {
		m.failf("open sent while muted")
	}
	if !alert.AcknowledgedAt.IsZero() && alertwebhook.SeverityRank(severity) <= alertwebhook.SeverityRank(alert.AcknowledgedSeverity) {
		m.failf("open sent though acknowledged")
	}
	if alertwebhook.SeverityRank(severity) < alertwebhook.SeverityRank(m.svc.AlertNotifier.Destinations()[0].MinSeverity()) {
		m.failf("open sent below the minimum severity")
	}
	at, again := known.announced[severity]
	if _, critical := known.announced["critical"]; severity == "warning" && (again || critical) {
		m.failf("warning announced again")
	}
	if severity == "critical" && again && m.now.Before(at.Add(4*time.Hour)) {
		m.failf("critical announced again after %s", m.now.Sub(at))
	}
	if id := known.openID[severity]; id != "" && id != d.ID {
		m.failf("the same announcement was sent under a second event ID")
	}
	known.openID[severity] = d.ID
}

func (m *alertModel) checkResolve(d store.FleetAlertDelivery, known *modelIncident) {
	if !known.mayHave {
		m.failf("resolve sent for an incident nobody heard of")
	}
	if known.resolveDone || (known.resolveID != "" && known.resolveID != d.ID) {
		m.failf("second resolve")
	}
	if alert := m.alert(d.Alert.ID); alert.Open() && fleetIncidentID(alert) == d.IncidentID {
		m.failf("resolve sent while the incident is open")
	}
	known.resolveID = d.ID
}

// finish applies the outcome the way the notifier records it.
func (m *alertModel) finish() {
	d, outcome := *m.inFlight, m.outcome
	m.inFlight = nil
	known := m.incident(d.IncidentID)
	isOpen := d.Event == store.FleetAlertEventOpen
	if outcome != "rejected" && isOpen {
		known.mayHave = true
	}
	m.logf("finish %s %s", d.ID[:6], outcome)
	if outcome == "crash" {
		return // the result is lost; the claim stands
	}
	d.Uncertain = d.Uncertain || outcome == "uncertain"
	switch {
	case outcome == "accepted":
		d.State = store.DeliveryDelivered
	case d.Attempts >= 10:
		d.State = store.DeliveryFailed
	default:
		d.NextAttemptAt = m.now.Add(min(30*time.Second<<(d.Attempts-1), 30*time.Minute))
	}
	m.must(m.st.FinishFleetAlertDelivery(m.t.Context(), d))
	if d.State == store.DeliveryPending {
		return
	}
	if isOpen {
		known.announced[d.Alert.Severity] = d.LastAttemptAt
		delete(known.openID, d.Alert.Severity)
	} else {
		known.resolveDone = true
	}
}

// query returns the single value of a query, over a separate connection.
func (m *alertModel) query(query string, args ...any) string {
	m.t.Helper()
	if m.db == nil {
		db, err := sql.Open("sqlite", m.path)
		m.must(err)
		m.db = db
		m.t.Cleanup(func() { _ = db.Close() })
	}
	var out string
	m.must(m.db.QueryRowContext(m.t.Context(), query, args...).Scan(&out))
	return out
}

func (m *alertModel) pendingEvents() string {
	return m.query(`SELECT coalesce(group_concat(id),'') FROM (SELECT id FROM fleet_alert_deliveries WHERE state='pending' ORDER BY seq)`)
}

func (m *alertModel) prune() {
	pending := m.pendingEvents()
	m.pruneAll(modelHistory)
	m.logf("prune")
	if after := m.pendingEvents(); after != pending {
		m.failf("prune changed pending events from %q to %q", pending, after)
	}
	recent := m.now.Add(-10 * time.Minute).UnixMilli()
	// One more than the history: the last attempt is kept, even of an older event.
	if n := m.query(`SELECT count(*) FROM fleet_alert_deliveries WHERE state!='pending' AND NOT(state='cancelled' AND last_attempt_at>?)`, recent); len(n) > 1 || n > strconv.Itoa(modelHistory+1) {
		m.failf("%s finished events kept", n)
	}
	if n := m.query(`SELECT count(*) FROM fleet_alert_announcements n WHERE NOT EXISTS(SELECT 1 FROM fleet_alert_deliveries d WHERE d.incident_id=n.incident_id AND d.state='pending')
 AND NOT EXISTS(SELECT 1 FROM fleet_alerts a WHERE a.id=n.alert_id AND json_extract(a.data,'$.state') IN ('observing','active','resolving'))`); n != "0" {
		m.failf("%s announcement records of closed incidents kept", n)
	}
}

// check verifies what must hold after every step.
func (m *alertModel) check() {
	open := m.openAlerts()
	covering := map[string][]store.FleetAlert{}
	now := map[string]store.FleetAlert{}
	for _, alert := range open {
		now[alert.ID] = alert
		for _, id := range covers(alert) {
			covering[id] = append(covering[id], alert)
		}
		old, existed := m.before[alert.ID]
		if !existed || !old.FirstSeenAt.Equal(alert.FirstSeenAt) {
			continue
		}
		if !old.AcknowledgedAt.IsZero() && alert.AcknowledgedAt.IsZero() {
			m.failf("%s lost its acknowledgement", alert.ID)
		}
		if old.MutedUntil.After(m.now) && alert.MutedUntil.Before(old.MutedUntil) {
			m.failf("%s lost its mute", alert.ID)
		}
	}
	m.before = now
	for _, id := range m.ids {
		pool := m.pools[id]
		if !pool.unrecovered {
			continue
		}
		if len(covering[id]) != 1 {
			m.failf("unrecovered pool %s is covered by %d alerts", id, len(covering[id]))
		}
		alert := covering[id][0]
		if pool.acked > 0 && (alert.AcknowledgedAt.IsZero() || (alert.AcknowledgedSeverity != "" && alertwebhook.SeverityRank(alert.AcknowledgedSeverity) < pool.acked)) {
			m.failf("pool %s lost its acknowledgement in %s", id, alert.ID)
		}
		if pool.mutedUntil.After(m.now) && alert.MutedUntil.Before(pool.mutedUntil) {
			m.failf("pool %s lost its mute in %s", id, alert.ID)
		}
		// Folding into a new incident may restart the five minutes once.
		if pool.failures > 12 && alert.State == store.FleetAlertObserving {
			m.failf("pool %s failed %d samples in a row but %s is only observing", id, pool.failures, alert.ID)
		}
	}
}

func (m *alertModel) settle(minutes int) {
	if m.paused {
		m.toggleMaintenance()
	}
	for range minutes {
		m.tick()
		m.check()
		for m.deliver("accepted", false) {
		}
	}
}

// settleFailing keeps some listeners failing while deliveries work: every
// active alert nobody silenced must have been announced at its severity.
func (m *alertModel) settleFailing() {
	failing := 1 + m.rng.IntN(len(m.ids))
	for i, id := range m.ids {
		m.pools[id].silent, m.pools[id].state = false, "ready"
		if i < failing {
			m.pools[id].state = "error"
		}
	}
	m.logf("settle with %d failing", failing)
	m.settle(75)
	rank := alertwebhook.SeverityRank
	for _, alert := range m.openAlerts() {
		if alert.MutedUntil.After(m.now) || rank(alert.Severity) < rank(m.svc.AlertNotifier.Destinations()[0].MinSeverity()) ||
			(!alert.AcknowledgedAt.IsZero() && rank(alert.AcknowledgedSeverity) >= rank(alert.Severity)) || (alert.AcknowledgedSeverity == "" && !alert.AcknowledgedAt.IsZero()) {
			continue
		}
		known := m.incident(fleetIncidentID(alert))
		_, critical := known.announced["critical"]
		_, warning := known.announced["warning"]
		if !critical && (!warning || alert.Severity == "critical") {
			m.failf("%s %s was never announced", alert.Severity, alert.ID)
		}
	}
}

// settleHealthy recovers everything: each incident the receiver may know of
// must have been resolved, and nothing may be left behind.
func (m *alertModel) settleHealthy() {
	for _, pool := range m.pools {
		pool.silent, pool.state = false, "ready"
	}
	m.logf("settle healthy")
	m.settle(75)
	if open := m.openAlerts(); len(open) > 0 {
		m.failf("still open: %s", m.openIDs())
	}
	if pending := m.pendingEvents(); pending != "" {
		m.failf("still pending: %s", pending)
	}
	for id, known := range m.incidents {
		if known.mayHave && !known.resolveDone {
			m.failf("incident %s was never resolved at the receiver", id[:6])
		}
	}
	m.prune()
}
