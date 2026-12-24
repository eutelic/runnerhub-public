//go:build !localtest

package store

import (
	"context"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/core"
)

func TestHostAvailabilityPersistsAndIsDerivedOnRead(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "runnerhub.db")
	st, err := OpenSQLite(path)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 1, 5, 12, 0, 0, 0, time.UTC)
	st.Now = func() time.Time { return now }
	stale := core.Host{ID: "h", Name: "nas", State: core.HostOnline}
	if err := st.UpsertHost(ctx, stale); err != nil {
		t.Fatal(err)
	}
	if h, err := st.GetHost(ctx, "h"); err != nil || h.Unavailable != nil {
		t.Fatalf("host without settings: %+v %v", h, err)
	}
	schedule := &core.AvailabilitySchedule{TimeZone: "UTC", Windows: []core.ScheduleWindow{{Days: []string{"tue"}, Start: "00:00", End: "24:00"}}}
	window := &core.MaintenanceWindow{Start: now, End: now.Add(time.Hour), Reason: "scrub"}
	h, err := st.UpdateHost(ctx, "h", func(h *core.Host) error {
		h.AvailabilitySchedule, h.MaintenanceWindow = schedule, window
		return nil
	})
	if err != nil || h.Unavailable == nil || h.Unavailable.Kind != core.UnavailableMaintenance {
		t.Fatalf("update: %+v %v", h, err)
	}
	// A heartbeat that read the host earlier must not undo the settings, and
	// writing back a derived status must not save it.
	stale.Unavailable = h.Unavailable
	for _, write := range []func(context.Context, core.Host) error{st.UpsertHost, st.UpsertHostWithPlacementDomain} {
		if err := write(ctx, stale); err != nil {
			t.Fatal(err)
		}
	}
	var raw string
	if err := st.db.QueryRowContext(ctx, "SELECT data FROM hosts WHERE id='h'").Scan(&raw); err != nil || strings.Contains(raw, "unavailable") {
		t.Fatalf("derived status saved: %s %v", raw, err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	st, err = OpenSQLite(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	for _, tc := range []struct {
		at   time.Time
		kind string
	}{{now, core.UnavailableMaintenance}, {now.Add(time.Hour), core.UnavailableSchedule}, {now.Add(12 * time.Hour), ""}} {
		st.Now = func() time.Time { return tc.at }
		one, err := st.GetHost(ctx, "h")
		if err != nil || !reflect.DeepEqual(one.AvailabilitySchedule, schedule) || !reflect.DeepEqual(one.MaintenanceWindow, window) {
			t.Fatalf("settings lost: %+v %v", one, err)
		}
		listed, err := st.ListHosts(ctx)
		if err != nil {
			t.Fatal(err)
		}
		placed, _, err := st.PlacementSnapshot(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for _, h := range []core.Host{one, listed[0], placed[0]} {
			if (h.Unavailable == nil) != (tc.kind == "") || h.Unavailable != nil && h.Unavailable.Kind != tc.kind {
				t.Fatalf("at %s: %+v, want %q", tc.at, h.Unavailable, tc.kind)
			}
		}
	}
}
