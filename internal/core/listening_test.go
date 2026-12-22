package core

import (
	"testing"
	"time"
)

func TestListeningSince(t *testing.T) {
	start := time.Date(2026, 12, 22, 8, 0, 0, 0, time.UTC)
	at := func(d time.Duration) time.Time { return start.Add(d) }
	for _, tc := range []struct {
		name  string
		notes []time.Duration
		now   time.Duration
		want  time.Duration
	}{
		{"no record, as after an upgrade", nil, time.Hour, time.Hour},
		{"continuous", []time.Duration{0, 4 * time.Minute, 8 * time.Minute}, 9 * time.Minute, 0},
		{"two quick restarts", []time.Duration{0, 5 * time.Minute, 10 * time.Minute}, 15 * time.Minute, 0},
		{"stopped for hours, before the first note", []time.Duration{0}, 3 * time.Hour, 3 * time.Hour},
		{"stopped for hours, later", []time.Duration{0, 3 * time.Hour, 3*time.Hour + time.Minute}, 3*time.Hour + 2*time.Minute, 3 * time.Hour},
		{"a quick restart after a long stop", []time.Duration{0, 3 * time.Hour, 3*time.Hour + 4*time.Minute}, 3*time.Hour + 8*time.Minute, 3 * time.Hour},
		{"clock set back a little", []time.Duration{0, 5 * time.Minute, 4 * time.Minute}, 6 * time.Minute, 0},
		{"clock set back before the start", []time.Duration{0}, -time.Minute, -time.Minute},
		{"clock set back by hours", []time.Duration{0, 5 * time.Minute, -3 * time.Hour}, -3*time.Hour + time.Minute, -3 * time.Hour},
		{"clock set back by hours, before the next note", []time.Duration{0, 5 * time.Minute}, -3 * time.Hour, -3 * time.Hour},
	} {
		var l Listening
		for _, n := range tc.notes {
			l = l.Note(at(n))
		}
		if got := l.SinceAt(at(tc.now)); !got.Equal(at(tc.want)) {
			t.Errorf("%s: since %s, want %s", tc.name, got.Sub(start), tc.want)
		}
	}
}
