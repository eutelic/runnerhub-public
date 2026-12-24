package scheduler

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/store"
)

func TestScheduleAndMaintenanceExcludeHostFromPlacement(t *testing.T) {
	ctx := context.Background()
	st, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	monday := time.Date(2026, 1, 5, 12, 0, 0, 0, time.UTC)
	now := monday
	st.Now = func() time.Time { return now }
	putHost(t, st, "nas")
	putHost(t, st, "plain")
	if _, err := st.UpdateHost(ctx, "nas", func(h *core.Host) error {
		h.Priority = 100
		h.AvailabilitySchedule = &core.AvailabilitySchedule{TimeZone: "UTC", Windows: []core.ScheduleWindow{{Days: []string{"mon"}, Start: "20:00", End: "02:00"}}}
		h.MaintenanceWindow = &core.MaintenanceWindow{Start: monday.Add(10 * time.Hour), End: monday.Add(11 * time.Hour), Reason: "scrub"}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	pool := testPool()
	for _, tc := range []struct {
		at           time.Time
		host, reason string
	}{
		{monday, "plain", "outside its availability schedule"},
		{monday.Add(8 * time.Hour), "nas", ""},
		{monday.Add(10 * time.Hour), "plain", "in a maintenance window until 2026-01-05 23:00 UTC (scrub)"},
		{monday.Add(11 * time.Hour), "nas", ""},
		{monday.Add(14 * time.Hour), "plain", "outside its availability schedule"},
	} {
		now = tc.at
		decision, err := (Scheduler{Store: st}).SelectHost(ctx, pool)
		if err != nil || decision.Host.ID != tc.host {
			t.Fatalf("at %s: placed on %q, want %q: %v", tc.at, decision.Host.ID, tc.host, err)
		}
		hosts, workers, err := st.PlacementSnapshot(ctx)
		if err != nil {
			t.Fatal(err)
		}
		compatible := 2
		if tc.reason != "" {
			compatible = 1
		}
		if got := SummarizeCapacity(pool, hosts, workers).CompatibleHosts; got != compatible {
			t.Fatalf("at %s: %d compatible hosts, want %d", tc.at, got, compatible)
		}
		for _, d := range EvaluateHosts(hosts, workers, pool) {
			if d.Host.State != core.HostOnline {
				t.Fatalf("host state changed to %s", d.Host.State)
			}
			if d.Host.ID == "nas" && ((d.Reason == "") != (tc.reason == "") || !strings.Contains(d.Reason, tc.reason)) {
				t.Fatalf("at %s: reason %q, want %q", tc.at, d.Reason, tc.reason)
			}
		}
	}

	// With no other host, the error names the schedule.
	if _, err := st.SetHostSchedulingDisabled(ctx, "plain", true); err != nil {
		t.Fatal(err)
	}
	now = monday
	if _, err := (Scheduler{Store: st}).SelectHost(ctx, pool); !errors.Is(err, ErrNoCapacity) || !strings.Contains(err.Error(), "nas: outside its availability schedule until Mon 2026-01-05 20:00 UTC") {
		t.Fatalf("error does not name the schedule: %v", err)
	}
	// Learned sizes must not depend on the time of day.
	hosts, _ := st.ListHosts(ctx)
	if _, known := AutoSizeCPUCeiling(hosts, pool); !known {
		t.Fatal("a closed schedule removed the CPU ceiling")
	}
}

// Unlike a draining host, a closed one must not pause warm runners elsewhere.
func TestClosedHostDoesNotBlockWarmReserve(t *testing.T) {
	now := time.Date(2026, 1, 5, 12, 0, 0, 0, time.UTC)
	pool := testPool()
	open := core.Host{ID: "open", Name: "open", Provider: "docker", State: core.HostOnline, LastSeenAt: now, Capacity: core.Resources{CPUMillis: 8000, MemoryBytes: 16 << 30}}
	closed := open
	closed.ID, closed.Unavailable = "closed", &core.HostUnavailability{Kind: core.UnavailableSchedule, Reason: "outside its availability schedule"}
	if got := WarmBlockedReason(pool, []core.RunnerPool{pool}, []core.Host{open, closed}, nil, nil, now); got != "" {
		t.Fatalf("blocked: %q", got)
	}
}
