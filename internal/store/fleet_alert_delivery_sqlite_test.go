//go:build !localtest

package store

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"
	"time"
)

func deliveryCount(t *testing.T, st *SQLite, where string) int {
	t.Helper()
	var n int
	if err := st.db.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM fleet_alert_deliveries WHERE `+where).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// addDelivered records a delivered open event.
func addDelivered(t *testing.T, st *SQLite, alert FleetAlert, incident, id string, now time.Time) {
	t.Helper()
	d := FleetAlertDelivery{ID: id, IncidentID: incident, Event: FleetAlertEventOpen, State: DeliveryDelivered, Alert: alert, CreatedAt: now, LastAttemptAt: now, Attempts: 1}
	if err := st.FinishFleetAlertDelivery(t.Context(), d); err != nil {
		t.Fatal(err)
	}
}

func TestFleetAlertDeliveryHistoryIsBoundedForOneLongIncident(t *testing.T) {
	st, err := OpenSQLite(filepath.Join(t.TempDir(), "db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	now := time.Now().UTC()
	pending := FleetAlert{ID: "waiting", State: FleetAlertActive, FirstSeenAt: now}
	if err := st.SaveFleetAlertIncident(t.Context(), pending, "waiting-1", []FleetAlertDelivery{{ID: "pending", IncidentID: "waiting-1", Event: FleetAlertEventOpen, State: DeliveryPending, Alert: pending, CreatedAt: now, NextAttemptAt: now.Add(time.Hour)}}); err != nil {
		t.Fatal(err)
	}
	long := FleetAlert{ID: "long", State: FleetAlertActive, FirstSeenAt: now}
	if err := st.UpsertFleetAlert(t.Context(), long); err != nil {
		t.Fatal(err)
	}
	for i := range 720 {
		addDelivered(t, st, long, "long-1", fmt.Sprintf("e%d", i), now)
	}
	pruneAll(t, st)
	if n := deliveryCount(t, st, `state!='pending'`); n > 500 {
		t.Fatalf("%d finished events kept for one incident", n)
	}
	if n := deliveryCount(t, st, `state='pending'`); n != 1 {
		t.Fatalf("%d pending events, want 1", n)
	}
	// Push every event of the long incident out of the history. Its resolve
	// must still be sent.
	other := FleetAlert{ID: "other", State: FleetAlertResolved, FirstSeenAt: now}
	for i := range 510 {
		addDelivered(t, st, other, "other-1", fmt.Sprintf("o%d", i), now)
	}
	pruneAll(t, st)
	if n := deliveryCount(t, st, `incident_id='long-1'`); n != 0 {
		t.Fatalf("%d events of the long incident left", n)
	}
	long.State = FleetAlertResolved
	resolve := FleetAlertDelivery{ID: "r", IncidentID: "long-1", Event: FleetAlertEventResolve, State: DeliveryPending, Alert: long, CreatedAt: now, NextAttemptAt: now}
	if err := st.ResolveFleetAlertIncident(t.Context(), long, "long-1", []FleetAlertDelivery{resolve}); err != nil {
		t.Fatal(err)
	}
	if n := deliveryCount(t, st, `id='r' AND state='pending'`); n != 1 {
		t.Fatal("resolve was dropped after its open events were pruned")
	}
}

func TestDestinationsHaveSeparateQueuesAndRecords(t *testing.T) {
	st, err := OpenSQLite(filepath.Join(t.TempDir(), "db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	now := time.Now().UTC()
	alert := FleetAlert{ID: "a", Severity: "warning", State: FleetAlertActive, FirstSeenAt: now}
	events := func(kind string, names ...string) (out []FleetAlertDelivery) {
		for _, name := range names {
			out = append(out, FleetAlertDelivery{Destination: name, Event: kind, State: DeliveryPending, Alert: alert, CreatedAt: now, NextAttemptAt: now})
		}
		return out
	}
	finish := func(name, state string) {
		t.Helper()
		d, ok, err := st.ClaimFleetAlertDelivery(t.Context(), name, now, now.Add(time.Minute))
		if err != nil || !ok || d.Destination != name {
			t.Fatalf("claim for %q: %+v ok=%v err=%v", name, d, ok, err)
		}
		d.State = state
		must(st.FinishFleetAlertDelivery(t.Context(), d))
	}
	must(st.SaveFleetAlertIncident(t.Context(), alert, "inc", events(FleetAlertEventOpen, "", "ops", "gone", "late")))
	finish("", DeliveryDelivered)
	finish("ops", DeliveryFailed) // definitely rejected every time
	finish("gone", DeliveryDelivered)
	// The next sample repeats nothing, and withdraws what is no longer wanted.
	must(st.SaveFleetAlertIncident(t.Context(), alert, "inc", events(FleetAlertEventOpen, "", "ops", "gone")))
	if n := deliveryCount(t, st, `state='pending'`); n != 0 {
		t.Fatalf("%d events queued again", n)
	}
	if n := deliveryCount(t, st, `state='cancelled'`); n != 1 {
		t.Fatalf("%d events withdrawn, want 1", n)
	}
	if last, err := st.LastFleetAlertDelivery(t.Context(), "ops"); err != nil || last.State != DeliveryFailed {
		t.Fatalf("last=%+v err=%v", last, err)
	}
	alert.State = FleetAlertResolved
	must(st.ResolveFleetAlertIncident(t.Context(), alert, "inc", events(FleetAlertEventResolve, "", "ops", "gone", "late")))
	if n := deliveryCount(t, st, `state='pending'`); n != 2 {
		t.Fatalf("%d resolves queued, want only those for destinations that got the open", n)
	}
	records := func() (n int) {
		must(st.db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM fleet_alert_announcements`).Scan(&n))
		return n
	}
	pruneAll(t, st)
	if n := records(); n != 3 {
		t.Fatalf("%d records while a resolve is waiting, want 3", n)
	}
	configured := []string{"", "ops"}
	must(st.ExpireFleetAlertDeliveries(t.Context(), configured, now.Add(-time.Hour)))
	if n := deliveryCount(t, st, `state='pending'`); n != 2 {
		t.Fatalf("%d resolves left, want both: the destination may come back", n)
	}
	must(st.ExpireFleetAlertDeliveries(t.Context(), configured, now.Add(time.Hour)))
	if n := deliveryCount(t, st, `state='pending'`); n != 1 {
		t.Fatalf("%d resolves left, want only the one of a configured destination", n)
	}
	if _, ok, err := st.ClaimFleetAlertDelivery(t.Context(), "gone", now, now.Add(time.Minute)); ok || err != nil {
		t.Fatalf("event of a removed destination: ok=%v err=%v", ok, err)
	}
	finish("", DeliveryDelivered)
	pruneAll(t, st)
	if n := records(); n != 0 {
		t.Fatalf("%d records left after the incident", n)
	}
}

func TestQuietDestinationKeepsItsLastResult(t *testing.T) {
	st, err := OpenSQLite(filepath.Join(t.TempDir(), "db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	now := time.Now().UTC()
	alert := FleetAlert{ID: "a", State: FleetAlertResolved, FirstSeenAt: now}
	add := func(destination, id, state string, at time.Time) {
		t.Helper()
		if err := st.FinishFleetAlertDelivery(t.Context(), FleetAlertDelivery{ID: id, IncidentID: "i", Destination: destination, Event: FleetAlertEventTest,
			State: state, Alert: alert, CreatedAt: at, LastAttemptAt: at, Attempts: 1}); err != nil {
			t.Fatal(err)
		}
	}
	add("quiet", "q1", DeliveryDelivered, now)
	add("quiet", "q2", DeliveryFailed, now.Add(time.Second))
	for i := range 620 {
		add("", fmt.Sprintf("e%d", i), DeliveryDelivered, now.Add(time.Minute))
	}
	pruneAll(t, st)
	if last, err := st.LastFleetAlertDelivery(t.Context(), "quiet"); err != nil || last.ID != "q2" || last.State != DeliveryFailed {
		t.Fatalf("last=%+v err=%v", last, err)
	}
	if n := deliveryCount(t, st, `state!='pending'`); n != FleetAlertDeliveryHistory+1 {
		t.Fatalf("%d finished events kept", n)
	}
}

func pruneAll(t *testing.T, st *SQLite) {
	t.Helper()
	for {
		n, err := st.PruneFleetAlertDeliveries(t.Context(), time.Now().UTC(), FleetAlertDeliveryHistory)
		if err != nil {
			t.Fatal(err)
		}
		if n > fleetAlertDeliveryPruneBatch {
			t.Fatalf("pruned %d events in one transaction", n)
		}
		if n == 0 {
			return
		}
	}
}
