package api

import (
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/store"
)

// listenerIncidentID is the one fleet-wide listener incident. It covers both
// "no listener is ready" and "many listeners failed together", so moving
// between them never opens a second incident. The ID predates grouping.
const listenerIncidentID = "listeners:none-ready"

const (
	// listenerGroupOpens listeners must be failing to open an incident, and it
	// stays open while listenerGroupHolds of them have not recovered.
	listenerGroupOpens = 3
	listenerGroupHolds = 2
	listenerNamesShown = 10
)

type listenerAlertPlan struct {
	candidates []fleetAlertCandidate
	// absorbed are unsustained per-pool observations now covered by the incident.
	absorbed []store.FleetAlert
	// The rest applies when the incident is open but was not detected.
	members  []store.FleetAlertPool
	hold     bool   // not enough evidence to start recovery
	leftover string // the one covered listener that has not recovered, as text
	// heldTitle and heldDetail describe the current state while held.
	heldTitle, heldDetail string
}

// groupListenerAlerts replaces the per-pool alerts of listeners that fail
// together with one fleet incident. A pool whose own alert was already
// sustained, announced, acknowledged or muted keeps that alert: it was an
// isolated failure, and the operator's choice about it must survive.
func groupListenerAlerts(candidates []fleetAlertCandidate, open []store.FleetAlert, pools []core.RunnerPool, statuses []scaleSetStatusResponse, now time.Time) listenerAlertPlan {
	var plan listenerAlertPlan
	failing := map[string]fleetAlertCandidate{}
	var noneReady *fleetAlertCandidate
	for _, candidate := range candidates {
		switch {
		case candidate.ID == listenerIncidentID:
			noneReady = &candidate
		case strings.HasPrefix(candidate.ID, "listener:"):
			failing[candidate.EntityID] = candidate
		default:
			plan.candidates = append(plan.candidates, candidate)
		}
	}
	rows := make(map[string]store.FleetAlert, len(open))
	for _, alert := range open {
		rows[alert.ID] = alert
	}
	incident, incidentOpen := rows[listenerIncidentID]
	addUnreadyListeners(failing, rows, incident, noneReady != nil, pools, statuses, now)
	fleet := surveyListeners(failing, rows, incident.AffectedPools, pools, statuses, now)

	// With a single connected pool, its own alert already is the whole outage.
	if only := fleet.only; only != "" && noneReady != nil && !incidentOpen {
		if candidate, ok := failing[only]; ok {
			candidate.Severity = noneReady.Severity
			failing[only] = candidate
			noneReady = nil
		} else if fleet.tracked[only] {
			noneReady = nil
		}
	}

	if noneReady != nil || fleet.failing >= listenerGroupOpens || fleet.legacy || (incidentOpen && fleet.failing > 0 && len(fleet.covered) >= listenerGroupHolds) {
		plan.candidates = append(plan.candidates, listenerIncident(fleet, noneReady))
		for _, pool := range fleet.covered {
			delete(failing, pool.ID)
			if row, ok := rows["listener:"+pool.ID]; ok {
				plan.absorbed = append(plan.absorbed, row)
			}
		}
	} else if incidentOpen {
		plan.settleIncident(incident, fleet, failing, statuses, listenerAlertSignalUnknown(incident, pools, statuses, false, now), now)
	}
	for _, candidate := range failing {
		candidate.Individual = true
		plan.candidates = append(plan.candidates, candidate)
	}
	sort.Slice(plan.candidates, func(i, j int) bool { return plan.candidates[i].ID < plan.candidates[j].ID })
	return plan
}

// settleIncident handles an open incident that was not detected. It closes only
// when at most one covered listener has yet to become ready. That one stays
// covered until then and continues as its own alert, whatever it reports,
// keeping its age, acknowledgement and mute.
func (plan *listenerAlertPlan) settleIncident(incident store.FleetAlert, fleet listenerSurvey, failing map[string]fleetAlertCandidate, statuses []scaleSetStatusResponse, unknown bool, now time.Time) {
	// Every member not covered any more was seen ready, was removed or has its
	// own alert. Other missing telemetry matters only if that says nothing: no
	// member is left, or the row is from a release that did not record them.
	plan.hold = len(fleet.covered) >= listenerGroupHolds ||
		(unknown && (len(fleet.covered) == 0 || len(incident.AffectedPools) == 0))
	if plan.hold && len(fleet.covered) > 0 {
		current := listenerIncident(fleet, nil)
		plan.heldTitle, plan.heldDetail = current.Title, current.Detail
	}
	covered := make(map[string]store.FleetAlertPool, len(fleet.covered))
	for _, pool := range fleet.covered {
		covered[pool.ID] = pool
	}
	closing := !plan.hold && fleetAlertCloses(incident, now)
	states := listenerStates(statuses, now)
	for _, member := range incident.AffectedPools {
		pool, unrecovered := covered[member.ID]
		member.Since = pool.Since // zero once healthy
		plan.members = append(plan.members, member)
		if !unrecovered {
			continue
		}
		candidate, detected := failing[member.ID]
		if !detected {
			candidate = unreadyListener(member, states[member.ID])
		}
		if !plan.hold {
			plan.leftover = member.Name + " is still " + listenerStateText(candidate, states[member.ID])
		}
		if closing {
			candidate.Since, candidate.Inherit = pool.Since, &incident
			failing[member.ID] = candidate
		} else {
			delete(failing, member.ID)
		}
	}
}

// operatorOrReceiverKnows reports whether someone already saw or acted on alert.
func operatorOrReceiverKnows(alert store.FleetAlert, now time.Time) bool {
	return alert.Individual || alert.Announced || !alert.AcknowledgedAt.IsZero() || alert.MutedUntil.After(now)
}

// correlatedLegacyRows finds pools whose alert was stored by a release without
// listener grouping, as part of a shared failure: at least listenerGroupOpens
// of them, or the fleet-wide alert, began within a few minutes of each other.
// Rows an operator acknowledged or muted count as evidence but are not
// returned, so they stay as they are.
func correlatedLegacyRows(rows map[string]store.FleetAlert, now time.Time) map[string]bool {
	var legacy []store.FleetAlert
	for id, row := range rows {
		if strings.HasPrefix(id, "listener:") && row.State != store.FleetAlertObserving && !row.Individual && !row.Announced {
			legacy = append(legacy, row)
		}
	}
	together := func(a, b store.FleetAlert) bool {
		return a.FirstSeenAt.Sub(b.FirstSeenAt).Abs() <= fleetAlertSustainment
	}
	incident, incidentOpen := rows[listenerIncidentID]
	out := map[string]bool{}
	for _, row := range legacy {
		if operatorOrReceiverKnows(row, now) {
			continue
		}
		near := 0
		for _, other := range legacy {
			if together(row, other) {
				near++
			}
		}
		if near >= listenerGroupOpens || (incidentOpen && together(row, incident)) {
			out[row.AffectedID] = true
		}
	}
	return out
}

// listenerStates maps each pool to its fresh listener state.
func listenerStates(statuses []scaleSetStatusResponse, now time.Time) map[string]string {
	out := make(map[string]string, len(statuses))
	for _, status := range statuses {
		if now.Sub(status.UpdatedAt) <= listenerStatusFreshness {
			out[status.PoolID] = status.State
		}
	}
	return out
}

func listenerStateSummary(failing, starting, silent int) string {
	var parts []string
	for _, part := range []struct {
		count int
		text  string
	}{{failing, "failing"}, {starting, "starting"}, {silent, "not reporting"}} {
		if part.count > 0 {
			parts = append(parts, fmt.Sprintf("%d %s", part.count, part.text))
		}
	}
	return strings.Join(parts, ", ")
}

func listenerStateText(candidate fleetAlertCandidate, state string) string {
	switch {
	case state == "starting" || state == "pending":
		return state
	case candidate.Cause == "listener_heartbeat_stale":
		return "not reporting"
	default:
		return "failing"
	}
}

// unreadyListener describes a listener that failed and has not become ready
// since, but does not report an error now.
func unreadyListener(pool store.FleetAlertPool, state string) fleetAlertCandidate {
	out := fleetAlertCandidate{ID: "listener:" + pool.ID, Href: "/diagnostics.html", Severity: "warning", Cause: "listener_error", Type: "pool", EntityID: pool.ID,
		Title:  "Listener " + pool.Name + " is " + state,
		Detail: "The listener is " + state + " but has not become ready. If this continues, check listener authentication, GitHub API access, and diagnostics."}
	if state != "starting" && state != "pending" {
		out.Cause = "listener_heartbeat_stale"
		out.Title = "Listener " + pool.Name + " is not reporting"
		out.Detail = "The listener has not reported its status since it had a problem. Check the scale-set process and control-plane connectivity."
	}
	return out
}

// addUnreadyListeners adds listeners that report no error but are part of a
// problem. Retrying is not recovery, so one that failed keeps failing while it
// starts. In an outage with no listener ready, all of them count. A listener
// that merely starts is not a problem.
func addUnreadyListeners(failing map[string]fleetAlertCandidate, rows map[string]store.FleetAlert, incident store.FleetAlert, noneReady bool, pools []core.RunnerPool, statuses []scaleSetStatusResponse, now time.Time) {
	known := map[string]bool{}
	for _, member := range incident.AffectedPools {
		known[member.ID] = true
	}
	states := listenerStates(statuses, now)
	for _, pool := range pools {
		if _, detected := failing[pool.ID]; detected || pool.ScaleSetDisabled || pool.GitHubInstallationID <= 0 {
			continue
		}
		_, hasRow := rows["listener:"+pool.ID]
		state := states[pool.ID]
		if !noneReady && ((!hasRow && !known[pool.ID]) || (state != "starting" && state != "pending")) {
			continue
		}
		candidate := unreadyListener(store.FleetAlertPool{ID: pool.ID, Name: firstNonBlank(pool.Name, pool.ID)}, state)
		candidate.Repo = fleetPoolRepository(pool)
		failing[pool.ID] = candidate
	}
}

type listenerSurvey struct {
	connected int
	only      string // the pool ID when exactly one pool is connected
	failing   int    // covered listeners with failure evidence right now
	states    string // what the covered listeners report, for the alert text
	legacy    bool   // several of them were recorded as failing together by an old release
	covered   []store.FleetAlertPool
	tracked   map[string]bool // pools that keep their own alert
}

func surveyListeners(failing map[string]fleetAlertCandidate, rows map[string]store.FleetAlert, members []store.FleetAlertPool, pools []core.RunnerPool, statuses []scaleSetStatusResponse, now time.Time) listenerSurvey {
	since := make(map[string]time.Time, len(members))
	for _, member := range members {
		since[member.ID] = member.Since
	}
	current := listenerStates(statuses, now)
	legacy := correlatedLegacyRows(rows, now)
	legacyRows, legacyWaiting := 0, 0
	errored, starting := 0, 0
	out := listenerSurvey{tracked: map[string]bool{}}
	for _, pool := range pools {
		if pool.ScaleSetDisabled || pool.GitHubInstallationID <= 0 {
			continue
		}
		out.connected++
		out.only = pool.ID
		row, observed := rows["listener:"+pool.ID]
		if observed && !legacy[pool.ID] && (row.State != store.FleetAlertObserving || operatorOrReceiverKnows(row, now)) {
			out.tracked[pool.ID] = true
			continue
		}
		_, isFailing := failing[pool.ID]
		first, isMember := since[pool.ID]
		if isFailing {
			out.failing++
			if first.IsZero() {
				first = now
				if observed {
					first = row.FirstSeenAt
				}
			}
		} else if current[pool.ID] == "ready" || (!isMember && !legacy[pool.ID]) {
			continue
		} else if legacy[pool.ID] {
			legacyWaiting++
			first = row.FirstSeenAt
		}
		if legacy[pool.ID] {
			legacyRows++
		}
		switch current[pool.ID] {
		case "error", "backing_off":
			errored++
		case "starting", "pending":
			starting++
		}
		out.covered = append(out.covered, store.FleetAlertPool{ID: pool.ID, Name: firstNonBlank(pool.Name, pool.ID), Since: first})
	}
	if out.failing > 0 {
		// Statuses return one by one after an upgrade. The old release already
		// recorded these listeners as failing together, so do not wait for each.
		out.failing += legacyWaiting
		out.legacy = legacyRows >= listenerGroupHolds
	}
	out.states = listenerStateSummary(errored, starting, len(out.covered)-errored-starting)
	if out.connected != 1 {
		out.only = ""
	}
	sort.Slice(out.covered, func(i, j int) bool { return out.covered[i].Name < out.covered[j].Name })
	return out
}

func listenerIncident(fleet listenerSurvey, noneReady *fleetAlertCandidate) fleetAlertCandidate {
	out := fleetAlertCandidate{
		ID: listenerIncidentID, Href: "/diagnostics.html", Severity: "warning", Cause: "listener_outage", Type: "fleet", EntityID: "listeners",
		Title:  fmt.Sprintf("%d of %d scale-set listeners are not ready", len(fleet.covered), fleet.connected),
		Detail: "These listeners failed together, which points to a shared cause. Check the scale-set process, GitHub API access and diagnostics.",
		Pools:  fleet.covered,
	}
	if 2*fleet.failing >= fleet.connected {
		out.Severity = "critical"
	}
	if noneReady != nil {
		out.Title, out.Detail, out.Severity, out.Cause = noneReady.Title, noneReady.Detail, noneReady.Severity, noneReady.Cause
	}
	if len(fleet.covered) > 0 {
		names := make([]string, 0, listenerNamesShown)
		for _, pool := range fleet.covered[:min(len(fleet.covered), listenerNamesShown)] {
			names = append(names, pool.Name)
		}
		out.Detail += fmt.Sprintf(" Now: %s. Affected pools (%d): %s", fleet.states, len(fleet.covered), strings.Join(names, ", "))
		if more := len(fleet.covered) - len(names); more > 0 {
			out.Detail += fmt.Sprintf(" and %d more", more)
		}
		out.Detail += "."
	}
	return out
}
