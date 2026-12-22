package githubqueue

import (
	"net/http"
	"strconv"
	"testing"
	"time"
)

func TestRetryAt(t *testing.T) {
	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	reset := func(delay time.Duration) string {
		return strconv.FormatInt(now.Add(delay).Unix(), 10)
	}
	const day = 24 * time.Hour
	for _, tc := range []struct {
		name, retryAfter, remaining, reset string
		want                               time.Duration
	}{
		{"signed delay is invalid", "+1", "", "", time.Minute},
		{"signed delay cannot override reset", " +900 ", "0", reset(2 * time.Minute), 2 * time.Minute},
		{"padded decimal delay", " 009 ", "", "", 9 * time.Second},
		{"reset wins after trimming", "10", " 0 ", " " + reset(20*time.Second) + " ", 20 * time.Second},
		{"missing remaining ignores reset", "10", "", reset(day), 10 * time.Second},
		{"both deadlines equal now", now.Format(http.TimeFormat), "0", reset(0), time.Minute},
		{"reset at limit", "10", "0", reset(day), day},
		{"reset past limit preserves delay", "10", "0", reset(day + time.Second), 10 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := RetryAt(now, tc.retryAfter, tc.remaining, tc.reset)
			if wait := got.Sub(now); wait != tc.want {
				t.Fatalf("retry delay = %v, want %v", wait, tc.want)
			}
		})
	}
}
