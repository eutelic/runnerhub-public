package api

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/store"
	"github.com/eutelic/runnerhub/internal/store/storetest"
)

// After the control plane was down, every host looks silent until its agent
// reconnects. That must neither raise alerts nor clear one that was open.
func TestDowntimeNeitherRaisesNorClearsHostAlerts(t *testing.T) {
	ctx := t.Context()
	st, err := store.OpenSQLite(filepath.Join(t.TempDir(), "alerts.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	svc := &Service{Store: st}
	now := time.Now().UTC()
	stopped := now.Add(-3 * time.Hour)
	for id, seen := range map[string]time.Time{"dead": stopped.Add(-time.Hour), "silent": stopped} {
		if err := st.UpsertHost(ctx, core.Host{ID: id, State: core.HostOffline, LastSeenAt: seen}); err != nil {
			t.Fatal(err)
		}
	}
	sample := func(at time.Time) {
		t.Helper()
		if err := svc.reconcileFleetAlertsAt(ctx, at); err != nil {
			t.Fatal(err)
		}
	}
	storetest.Listened(t, st, stopped.Add(-6*time.Minute), 24*time.Hour)
	sample(stopped.Add(-6 * time.Minute))
	storetest.Listened(t, st, stopped, 24*time.Hour)
	sample(stopped)
	check := func(when string, silent bool) {
		t.Helper()
		if a, err := st.GetFleetAlert(ctx, "host:dead"); err != nil || a.State != store.FleetAlertActive {
			t.Errorf("%s: alert of the dead host is %q err=%v, want it to stay active", when, a.State, err)
		}
		if _, err := st.GetFleetAlert(ctx, "host:silent"); (err == nil) != silent {
			t.Errorf("%s: alert of the silent host: err=%v, want raised=%t", when, err, silent)
		}
	}
	check("before", false)

	sample(now) // before the API has recorded that it is listening
	check("at the restart", false)
	storetest.Listened(t, st, now, 0)
	storetest.Listened(t, st, now.Add(4*time.Minute), 4*time.Minute)
	sample(now.Add(4 * time.Minute))
	check("four minutes later", false)
	storetest.Listened(t, st, now.Add(6*time.Minute), 6*time.Minute)
	sample(now.Add(6 * time.Minute))
	check("six minutes later", true)
}
