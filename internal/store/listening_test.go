package store

import (
	"testing"
	"time"
)

func TestCorrectDates(t *testing.T) {
	start := time.Date(2026, 12, 26, 0, 0, 0, 0, time.UTC)
	type look struct {
		now, listened, age time.Duration // now counts from start
	}
	const year = 365 * 24 * time.Hour
	for name, tc := range map[string]struct {
		date  time.Duration
		looks []look
		saved bool // still checked after the last look
	}{
		"right date":             {-time.Hour, []look{{0, 0, time.Hour}, {9 * time.Hour, 0, 10 * time.Hour}}, false},
		"counts once":            {3 * time.Hour, []look{{0, 0, 0}, {2 * time.Hour, 2 * time.Hour, 2 * time.Hour}, {3 * time.Hour, 3 * time.Hour, 3 * time.Hour}}, true},
		"listened before":        {year, []look{{0, time.Hour, time.Hour}, {2 * time.Minute, time.Hour, time.Hour + 2*time.Minute}}, true},
		"trusted clock":          {year, []look{{0, 7 * time.Hour, 7 * time.Hour}, {10 * time.Hour, 0, 17 * time.Hour}}, false},
		"trusted later":          {year, []look{{0, 0, 0}, {6 * time.Hour, 6 * time.Hour, 6 * time.Hour}, {year, 0, year}}, false},
		"short restart":          {year, []look{{0, 0, 0}, {4 * time.Minute, 0, 4 * time.Minute}}, true},
		"break adds no age":      {year, []look{{0, time.Hour, time.Hour}, {10 * time.Hour, 0, time.Hour}, {10*time.Hour + time.Minute, 0, time.Hour + time.Minute}}, true},
		"clock back, then right": {0, []look{{-year, 0, 0}, {time.Minute, 0, 0}}, true},
		"clock ahead, then back": {year, []look{{0, time.Hour, time.Hour}, {year, 0, time.Hour}, {time.Minute, 0, time.Hour}}, true},
		"small step back":        {year, []look{{0, time.Hour, time.Hour}, {-time.Second, 2 * time.Hour, time.Hour}}, true},
	} {
		t.Run(name, func(t *testing.T) {
			date, checked, uncorrected := start.Add(tc.date), time.Time{}, time.Time{}
			for _, l := range tc.looks {
				now, before := start.Add(l.now), date
				if changed := CorrectDates(now, l.listened, &checked, &uncorrected, &date); !changed && (!date.Equal(before) || !checked.IsZero()) {
					t.Fatalf("at %s: changed without reporting it", l.now)
				}
				if age := now.Sub(date); age != l.age {
					t.Fatalf("at %s: the record is %s old, want %s", l.now, age, l.age)
				}
			}
			// Whatever was corrected, the latest date that was replaced stays known.
			if first := start.Add(tc.date); !date.Equal(first) && uncorrected.Before(first) {
				t.Fatalf("uncorrected = %s, want at least %s", uncorrected, first)
			}
			if checked.IsZero() == tc.saved {
				t.Fatalf("checked = %s, want saved: %v", checked, tc.saved)
			}
		})
	}
}
