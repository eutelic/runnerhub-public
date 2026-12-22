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
	if err := st.SaveFleetAlertIncident(t.Context(), pending, "waiting-1", &FleetAlertDelivery{ID: "pending", IncidentID: "waiting-1", Event: FleetAlertEventOpen, State: DeliveryPending, Alert: pending, CreatedAt: now, NextAttemptAt: now.Add(time.Hour)}); err != nil {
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
	if err := st.ResolveFleetAlertIncident(t.Context(), long, "long-1", &resolve); err != nil {
		t.Fatal(err)
	}
	if n := deliveryCount(t, st, `id='r' AND state='pending'`); n != 1 {
		t.Fatal("resolve was dropped after its open events were pruned")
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
