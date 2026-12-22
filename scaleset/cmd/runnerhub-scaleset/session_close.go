package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"github.com/actions/scaleset"
)

const (
	managedSessionCloseTimeout  = 30 * time.Second
	shutdownSessionCloseTimeout = 5 * time.Second
)

type sessionCloseKey struct{}

type sessionCloseAttempt struct {
	sessionID string
	phase     string
	deleted   bool
	status    int
}

const (
	closePhasePreparation = "preparation"
	closePhaseAuthSetup   = "credential preparation"
	closePhaseDelete      = "session DELETE"
)

func (a *sessionCloseAttempt) isSessionDelete(req *http.Request) bool {
	return req != nil && req.URL != nil && req.Method == http.MethodDelete &&
		strings.HasSuffix(req.URL.Path, "/sessions/"+a.sessionID)
}

func recordSessionCloseRequest(req *http.Request) {
	attempt, ok := req.Context().Value(sessionCloseKey{}).(*sessionCloseAttempt)
	if !ok {
		return
	}
	attempt.phase = closePhaseAuthSetup
	if attempt.isSessionDelete(req) {
		attempt.phase = closePhaseDelete
	}
	// A failed new request must not inherit an earlier response.
	attempt.status = 0
	attempt.deleted = false
}

func recordSessionCloseResponse(ctx context.Context, resp *http.Response) bool {
	attempt, ok := ctx.Value(sessionCloseKey{}).(*sessionCloseAttempt)
	if !ok || resp == nil {
		return ok
	}
	attempt.status = resp.StatusCode
	attempt.deleted = resp.StatusCode == http.StatusNotFound && attempt.isSessionDelete(resp.Request)
	return true
}

type sessionCloseError struct {
	phase   string
	status  int
	elapsed time.Duration
	err     error
}

func (e *sessionCloseError) Error() string {
	var limited *scaleset.RateLimitError
	switch {
	case errors.Is(e.err, context.DeadlineExceeded):
		return "session close " + e.phase + ": deadline exceeded"
	case errors.Is(e.err, context.Canceled):
		return "session close " + e.phase + ": canceled"
	case errors.As(e.err, &limited):
		return fmt.Sprintf("session close %s: upstream rate limited (%d)", e.phase, limited.StatusCode)
	case e.status >= 400:
		return fmt.Sprintf("session close %s: upstream returned HTTP %d", e.phase, e.status)
	default:
		return "session close " + e.phase + ": failed without an upstream error status"
	}
}

func (e *sessionCloseError) Unwrap() error { return e.err }

func tryGitHubMessageSessionClose(ctx context.Context, timeout time.Duration, sessionID string, closeSession func(context.Context) error) error {
	evidence := &sessionCloseAttempt{sessionID: sessionID, phase: closePhasePreparation}
	ctx, cancel := context.WithTimeout(context.WithValue(ctx, sessionCloseKey{}, evidence), timeout)
	defer cancel()
	started := time.Now()
	err := closeSession(ctx)
	if err == nil || (evidence.deleted && errors.Is(err, scaleset.NotFoundError)) {
		return nil
	}
	return &sessionCloseError{phase: evidence.phase, status: evidence.status, elapsed: time.Since(started), err: err}
}

// Log only fixed classifications and numeric evidence. The wrapped SDK error
// may contain private URLs or response content.
func sessionCloseLogFields(err error) []any {
	fields := []any{"closeFailure", listenerFailureSummary(err)}
	var closeErr *sessionCloseError
	if errors.As(err, &closeErr) {
		fields = append(fields, "closePhase", closeErr.phase, "closeElapsedMs", closeErr.elapsed.Milliseconds())
		if closeErr.status != 0 {
			fields = append(fields, "closeHTTPStatus", closeErr.status)
		}
	}
	return fields
}

// Close the exact session retained by the listener. A managed listener keeps
// it fenced until GitHub confirms deletion. If shutdown interrupts an active
// attempt, give that same session one final short cleanup attempt.
func closeGitHubMessageSession(managerCtx context.Context, sessionID string, closeSession func(context.Context) error,
	retryDelay func(int) time.Duration, onRetry func(time.Time, error)) error {
	shutdownClose := func() error {
		return tryGitHubMessageSessionClose(context.WithoutCancel(managerCtx), shutdownSessionCloseTimeout, sessionID, closeSession)
	}
	if onRetry == nil || managerCtx.Err() != nil {
		return shutdownClose()
	}
	for attempt := 1; ; attempt++ {
		err := tryGitHubMessageSessionClose(managerCtx, managedSessionCloseTimeout, sessionID, closeSession)
		if err == nil {
			return nil
		}
		if managerCtx.Err() != nil {
			return shutdownClose()
		}
		delay := retryDelay(attempt)
		var rateLimit *scaleset.RateLimitError
		if errors.As(err, &rateLimit) {
			wait := rateLimit.RetryAfter
			if wait <= 0 && rateLimit.Kind == scaleset.RateLimitSecondary {
				wait = time.Minute
			}
			delay = max(delay, wait)
		}
		onRetry(time.Now().Add(delay), err)
		timer := time.NewTimer(delay)
		select {
		case <-managerCtx.Done():
			timer.Stop()
			return err
		case <-timer.C:
			if managerCtx.Err() != nil {
				return err
			}
		}
	}
}

func sessionCloseReporter(ctx context.Context, poolID string, setID int, runErr error, onClosing func(string)) func(time.Time, error) {
	if onClosing == nil {
		return nil
	}
	// Notify the manager before the first DELETE, which can spend its
	// entire deadline in credential setup. A requested stop already did so.
	if ctx.Err() == nil {
		onClosing("Listener stopped (" + listenerFailureSummary(runErr) + "); closing previous GitHub message session")
	}
	return func(retryAt time.Time, closeErr error) {
		slog.Warn("retry GitHub scale-set message session close", append(sessionCloseLogFields(closeErr),
			"pool", poolID, "scaleSetID", setID, "listenerFailure", listenerFailureSummary(runErr),
			"retryAt", retryAt, "retryInMs", time.Until(retryAt).Milliseconds())...)
		onClosing("GitHub message session close failed (" + listenerFailureSummary(closeErr) + "); retrying at " + retryAt.UTC().Format(time.RFC3339))
	}
}

// useInstallation lets a listener's cleanup follow its pool to id.
func (l managedListener) useInstallation(id int64) {
	if l.installation != nil && id > 0 {
		l.installation.Store(id)
	}
}

// cleanupTransport lets a listener delete its message session after the App
// was reinstalled. The old installation can no longer issue credentials, and
// the replacement stays fenced until GitHub confirms the deletion, so cleanup
// would otherwise retry forever. Only credential requests made for a session
// close are redirected; the session being deleted never changes.
type cleanupTransport struct {
	base    http.RoundTripper
	own     int64
	current *atomic.Int64
}

func (t cleanupTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	id := t.current.Load()
	_, closing := req.Context().Value(sessionCloseKey{}).(*sessionCloseAttempt)
	if closing && id > 0 && id != t.own {
		if prefix, ok := strings.CutSuffix(req.URL.Path, fmt.Sprintf("/app/installations/%d/access_tokens", t.own)); ok {
			req = req.Clone(req.Context())
			req.URL.Path = fmt.Sprintf("%s/app/installations/%d/access_tokens", prefix, id)
			req.URL.RawPath = ""
		}
	}
	return t.base.RoundTrip(req)
}
