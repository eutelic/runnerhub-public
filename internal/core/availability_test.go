package core

import (
	"strings"
	"testing"
	"time"
)

func weekly(zone string, windows ...ScheduleWindow) *AvailabilitySchedule {
	return &AvailabilitySchedule{TimeZone: zone, Windows: windows}
}

func TestAvailabilityScheduleEvaluation(t *testing.T) {
	everyDay := func(start, end string) ScheduleWindow {
		return ScheduleWindow{Days: append([]string(nil), scheduleDays...), Start: start, End: end}
	}
	nights := weekly("Europe/Berlin", ScheduleWindow{Days: []string{"mon", "tue", "wed", "thu", "fri"}, Start: "22:00", End: "06:00"})
	// Berlin: +1 in winter, +2 in summer. Clocks change at 01:00 UTC on
	// 2026-03-29 (02:00 to 03:00) and 2026-10-25 (03:00 to 02:00).
	for _, tc := range []struct {
		name     string
		schedule *AvailabilitySchedule
		at       string
		open     bool
		until    string
	}{
		{"before opening", nights, "2026-01-05T20:59:59Z", false, "2026-01-05T21:00:00Z"},
		{"start is inclusive", nights, "2026-01-05T21:00:00Z", true, ""},
		{"after midnight", nights, "2026-01-06T04:59:59Z", true, ""},
		{"end is exclusive", nights, "2026-01-06T05:00:00Z", false, "2026-01-06T21:00:00Z"},
		{"Friday window covers Saturday morning", nights, "2026-01-10T04:00:00Z", true, ""},
		{"weekend waits for Monday", nights, "2026-01-10T05:00:00Z", false, "2026-01-12T21:00:00Z"},
		{"same wall time in summer", nights, "2026-07-06T20:00:00Z", true, ""},
		{"not yet open in summer", nights, "2026-07-06T19:59:59Z", false, "2026-07-06T20:00:00Z"},

		{"Sunday night into Monday", weekly("UTC", ScheduleWindow{Days: []string{"sun"}, Start: "23:00", End: "01:00"}), "2026-01-05T00:59:00Z", true, ""},
		{"24:00 ends the day", weekly("UTC", ScheduleWindow{Days: []string{"mon"}, Start: "00:00", End: "24:00"}), "2026-01-06T00:00:00Z", false, "2026-01-12T00:00:00Z"},

		{"night of spring change closes an hour early in UTC", weekly("Europe/Berlin", everyDay("22:00", "06:00")), "2026-03-29T04:00:00Z", false, "2026-03-29T20:00:00Z"},
		{"night of autumn change closes an hour late in UTC", weekly("Europe/Berlin", everyDay("22:00", "06:00")), "2026-10-25T04:59:59Z", true, ""},
		{"start in skipped hour opens at the change", weekly("Europe/Berlin", everyDay("02:30", "05:00")), "2026-03-29T00:59:59Z", false, "2026-03-29T01:00:00Z"},
		{"start in skipped hour is open after the change", weekly("Europe/Berlin", everyDay("02:30", "05:00")), "2026-03-29T01:00:00Z", true, ""},
		{"wholly skipped window waits for the next one", weekly("Europe/Berlin", ScheduleWindow{Days: []string{"sun"}, Start: "02:00", End: "03:00"}), "2026-03-29T01:00:00Z", false, "2026-04-05T00:00:00Z"},
		{"wholly skipped window is not announced", weekly("Europe/Berlin", ScheduleWindow{Days: []string{"sun"}, Start: "02:00", End: "03:00"}), "2026-03-28T12:00:00Z", false, "2026-04-05T00:00:00Z"},
		{"repeated hour stays open", weekly("Europe/Berlin", everyDay("02:30", "03:30")), "2026-10-25T01:10:00Z", true, ""},
		{"end in repeated hour is its first occurrence", weekly("Europe/Berlin", everyDay("01:00", "02:30")), "2026-10-25T01:10:00Z", false, "2026-10-26T00:00:00Z"},
		{"west of UTC in spring", weekly("America/New_York", everyDay("02:30", "04:00")), "2026-03-08T07:00:00Z", true, ""},
		{"west of UTC in autumn", weekly("America/New_York", everyDay("01:30", "02:30")), "2026-11-01T06:15:00Z", true, ""},
		{"midnight rollback keeps the window open through the repeated hour", weekly("America/Santiago", everyDay("23:30", "24:00")), "2026-04-05T03:10:00Z", true, ""},
		{"midnight ends the extended window", weekly("America/Santiago", everyDay("23:30", "24:00")), "2026-04-05T04:00:00Z", false, "2026-04-06T03:30:00Z"},
		{"midnight skipped by a change", weekly("America/Santiago", ScheduleWindow{Days: []string{"sun"}, Start: "00:00", End: "02:00"}), "2026-09-06T04:00:00Z", true, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.schedule.Validate(); err != nil {
				t.Fatal(err)
			}
			now, err := time.Parse(time.RFC3339, tc.at)
			if err != nil {
				t.Fatal(err)
			}
			got := Host{State: HostOnline, AvailabilitySchedule: tc.schedule}.UnavailableAt(now)
			if tc.open {
				if got != nil {
					t.Fatalf("want open, got %+v", got)
				}
				return
			}
			if got == nil || got.Kind != UnavailableSchedule || got.Until.Format(time.RFC3339) != tc.until {
				t.Fatalf("want closed until %s, got %+v", tc.until, got)
			}
			if !strings.Contains(got.Reason, "outside its availability schedule until ") {
				t.Fatalf("reason: %q", got.Reason)
			}
		})
	}
}

// Every minute of the DST changes belongs to exactly one of two touching windows.
func TestAdjacentWindowsStayAdjacentAcrossDST(t *testing.T) {
	day := func(start, end string) *AvailabilitySchedule {
		return weekly("Europe/Berlin", ScheduleWindow{Days: scheduleDays, Start: start, End: end})
	}
	for _, boundary := range []string{"01:59", "02:00", "02:30", "03:00"} {
		first, second := day("00:00", boundary), day(boundary, "24:00")
		for _, start := range []time.Time{time.Date(2026, 3, 28, 22, 0, 0, 0, time.UTC), time.Date(2026, 10, 24, 21, 0, 0, 0, time.UTC)} {
			for m := range 30 * 60 {
				now := start.Add(time.Duration(m) * time.Minute)
				a, _, errA := first.at(now)
				b, _, errB := second.at(now)
				if errA != nil || errB != nil || a == b {
					t.Fatalf("boundary %s at %s: first=%t second=%t %v %v", boundary, now, a, b, errA, errB)
				}
			}
		}
	}
}

func TestMaintenanceWindowEvaluation(t *testing.T) {
	start := time.Date(2026, 1, 5, 12, 0, 0, 0, time.UTC)
	window := &MaintenanceWindow{Start: start, End: start.Add(time.Hour), Reason: "disk swap"}
	closed := weekly("UTC", ScheduleWindow{Days: []string{"tue"}, Start: "00:00", End: "24:00"})
	for _, tc := range []struct {
		at       time.Time
		schedule *AvailabilitySchedule
		kind     string
	}{
		{start.Add(-time.Second), nil, ""},
		{start, nil, UnavailableMaintenance},
		{start.Add(time.Hour - time.Second), nil, UnavailableMaintenance},
		{start.Add(time.Hour), nil, ""},
		{start, closed, UnavailableMaintenance},
		{start.Add(time.Hour), closed, UnavailableSchedule},
	} {
		got := Host{MaintenanceWindow: window, AvailabilitySchedule: tc.schedule}.UnavailableAt(tc.at)
		if (got == nil) != (tc.kind == "") || got != nil && got.Kind != tc.kind {
			t.Fatalf("at %s: %+v, want %q", tc.at, got, tc.kind)
		}
		if tc.kind == UnavailableMaintenance && got.Reason != "in a maintenance window until 2026-01-05 13:00 UTC (disk swap)" {
			t.Fatalf("reason: %q", got.Reason)
		}
	}
	if (Host{}).UnavailableAt(start) != nil {
		t.Fatal("a host without settings must always be available")
	}
	broken := Host{AvailabilitySchedule: weekly("Nowhere/Gone", ScheduleWindow{Days: []string{"mon"}, Start: "00:00", End: "24:00"})}
	if got := broken.UnavailableAt(start); got == nil || !strings.Contains(got.Reason, "unknown time zone") {
		t.Fatalf("an unusable schedule must keep work off the host: %+v", got)
	}
}

func TestAvailabilityValidation(t *testing.T) {
	win := func(start, end string, days ...string) ScheduleWindow {
		return ScheduleWindow{Days: days, Start: start, End: end}
	}
	for _, tc := range []struct {
		name, zone, want string
		windows          []ScheduleWindow
	}{
		{"no zone", "", "time zone", []ScheduleWindow{win("01:00", "02:00", "mon")}},
		{"local zone", "Local", "time zone", []ScheduleWindow{win("01:00", "02:00", "mon")}},
		{"unknown zone", "Mars/Olympus", "unknown time zone", []ScheduleWindow{win("01:00", "02:00", "mon")}},
		{"no windows", "UTC", "at least one window", nil},
		{"no days", "UTC", "at least one day", []ScheduleWindow{win("01:00", "02:00")}},
		{"bad day", "UTC", "unknown day", []ScheduleWindow{win("01:00", "02:00", "someday")}},
		{"repeated day", "UTC", "listed twice", []ScheduleWindow{win("01:00", "02:00", "mon", "MON")}},
		{"empty window", "UTC", "are the same", []ScheduleWindow{win("01:00", "01:00", "mon")}},
		{"bad hour", "UTC", "invalid time", []ScheduleWindow{win("25:00", "02:00", "mon")}},
		{"past midnight end", "UTC", "invalid time", []ScheduleWindow{win("01:00", "24:30", "mon")}},
		{"short time", "UTC", "invalid time", []ScheduleWindow{win("1:00", "02:00", "mon")}},
		{"signed time", "UTC", "invalid time", []ScheduleWindow{win("+1:00", "02:00", "mon")}},
		{"late start", "UTC", "cannot start at 24:00", []ScheduleWindow{win("24:00", "02:00", "mon")}},
		{"overlap", "UTC", "overlap", []ScheduleWindow{win("01:00", "03:00", "mon"), win("02:00", "04:00", "mon")}},
		{"overlap after midnight", "UTC", "overlap", []ScheduleWindow{win("22:00", "06:00", "mon"), win("05:00", "08:00", "tue")}},
		{"overlap across the week", "UTC", "overlap", []ScheduleWindow{win("22:00", "06:00", "sun"), win("05:00", "08:00", "mon")}},
		{"touching", "UTC", "", []ScheduleWindow{win("22:00", "06:00", "sun", "mon"), win("06:00", "22:00", " Mon ")}},
	} {
		err := weekly(tc.zone, tc.windows...).Validate()
		if (err == nil) != (tc.want == "") || err != nil && !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v, want %q", tc.name, err, tc.want)
		}
	}
	now := time.Date(2026, 1, 5, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		window MaintenanceWindow
		ok     bool
	}{
		{MaintenanceWindow{Start: now.Add(-time.Hour), End: now.Add(time.Hour), Reason: " scrub "}, true},
		{MaintenanceWindow{Start: now, End: now, Reason: "scrub"}, false},
		{MaintenanceWindow{Start: now.Add(time.Hour), End: now, Reason: "scrub"}, false},
		{MaintenanceWindow{Start: now.Add(-time.Hour), End: now, Reason: "scrub"}, false},
		{MaintenanceWindow{End: now.Add(time.Hour), Reason: "scrub"}, false},
		{MaintenanceWindow{Start: now, End: now.Add(time.Hour), Reason: " "}, false},
		{MaintenanceWindow{Start: now, End: now.Add(time.Hour), Reason: "a\nb"}, false},
		{MaintenanceWindow{Start: now, End: now.Add(time.Hour), Reason: strings.Repeat("x", MaxMaintenanceReason+1)}, false},
	} {
		if err := tc.window.Validate(now); (err == nil) != tc.ok {
			t.Errorf("%+v: %v", tc.window, err)
		}
	}
}
