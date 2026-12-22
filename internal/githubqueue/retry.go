package githubqueue

import (
	"net/http"
	"strconv"
	"strings"
	"time"
)

// RetryAt selects the later valid GitHub rate-limit deadline for a queue
// inspection. Ignore stale or implausible values and default to one minute.
func RetryAt(now time.Time, retryAfter, remaining, resetHeader string) time.Time {
	var retryAt time.Time
	if value := strings.TrimSpace(retryAfter); value != "" {
		if seconds, err := strconv.ParseUint(value, 10, 64); err == nil && seconds > 0 && seconds <= 86400 {
			retryAt = now.Add(time.Duration(seconds) * time.Second)
		} else if retryDate, err := http.ParseTime(value); err == nil && retryDate.After(now) && !retryDate.After(now.Add(24*time.Hour)) {
			retryAt = retryDate
		}
	}
	if strings.TrimSpace(remaining) == "0" {
		if reset, err := strconv.ParseInt(strings.TrimSpace(resetHeader), 10, 64); err == nil {
			if resetAt := time.Unix(reset, 0).UTC(); resetAt.After(now) && !resetAt.After(now.Add(24*time.Hour)) && resetAt.After(retryAt) {
				retryAt = resetAt
			}
		}
	}
	if retryAt.IsZero() {
		return now.Add(time.Minute)
	}
	return retryAt
}
