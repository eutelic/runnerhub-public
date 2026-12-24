//go:build localtest

package soak

import (
	"context"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/store"
)

// The in-memory store must close hosts for placement like the SQLite one.
func TestPlacementSnapshotHonoursSchedule(t *testing.T) {
	ctx := context.Background()
	st, _ := store.OpenSQLite(":memory:")
	now := time.Date(2026, 1, 5, 12, 0, 0, 0, time.UTC) // A Monday.
	st.Now = func() time.Time { return now }
	if err := st.UpsertHost(ctx, core.Host{ID: "h", State: core.HostOnline, AvailabilitySchedule: &core.AvailabilitySchedule{
		TimeZone: "UTC", Windows: []core.ScheduleWindow{{Days: []string{"tue"}, Start: "00:00", End: "24:00"}},
	}}); err != nil {
		t.Fatal(err)
	}
	for _, open := range []bool{false, true} {
		hosts, _, err := st.PlacementSnapshot(ctx)
		if err != nil || len(hosts) != 1 || (hosts[0].Unavailable == nil) != open {
			t.Fatalf("at %s: %+v %v, want open=%t", now, hosts, err, open)
		}
		now = now.Add(12 * time.Hour)
	}
}
