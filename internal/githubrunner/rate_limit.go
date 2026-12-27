package githubrunner

import (
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/eutelic/runnerhub/internal/core"
)

// RateLimit is a REST quota as GitHub last reported it.
type RateLimit struct {
	Limit     int
	Remaining int
	ResetAt   time.Time
}

// RateLimitBackend reports the last known quota for a scope's account, or
// false when none is known for the current window.
type RateLimitBackend interface {
	RateLimit(core.GitHubScope) (RateLimit, bool)
}

// quotaTracker keeps the last reported quota per account. GitHub counts
// requests per App installation, which is per account, so the reported number
// includes requests from other processes using the same installation.
type quotaTracker struct {
	mu     sync.Mutex
	limits map[string]RateLimit
}

func (q *quotaTracker) observe(scope core.GitHubScope, headers http.Header, now time.Time) {
	if resource := headers.Get("X-RateLimit-Resource"); resource != "" && resource != "core" {
		return
	}
	limit, limitErr := strconv.Atoi(headers.Get("X-RateLimit-Limit"))
	remaining, remainingErr := strconv.Atoi(headers.Get("X-RateLimit-Remaining"))
	reset, resetErr := strconv.ParseInt(headers.Get("X-RateLimit-Reset"), 10, 64)
	if limitErr != nil || remainingErr != nil || resetErr != nil || limit <= 0 || remaining < 0 {
		return
	}
	resetAt := time.Unix(reset, 0).UTC()
	if !resetAt.After(now) || resetAt.After(now.Add(24*time.Hour)) {
		return
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.limits == nil {
		q.limits = map[string]RateLimit{}
	}
	q.limits[strings.ToLower(scope.Owner)] = RateLimit{Limit: limit, Remaining: remaining, ResetAt: resetAt}
}

// RateLimit implements RateLimitBackend.
func (b *HTTPBackend) RateLimit(scope core.GitHubScope) (RateLimit, bool) {
	b.quotas.mu.Lock()
	defer b.quotas.mu.Unlock()
	limit, ok := b.quotas.limits[strings.ToLower(scope.Owner)]
	return limit, ok && limit.ResetAt.After(time.Now())
}
