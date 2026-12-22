package main

import (
	"context"
	"fmt"

	"errors"
	"github.com/actions/scaleset"
	"strings"
	"testing"
	"time"
)

func TestListenerRecoveryStatusDistinguishesRecovered409(t *testing.T) {
	at := time.Date(2026, time.November, 6, 16, 0, 0, 0, time.UTC)
	retry := listenerRetryState{
		attempt:      2,
		firstFailure: at.Add(-28 * time.Second),
		lastFailure:  "GitHub message session conflict (409)",
	}
	detail := listenerRecoveryStatus(retry, at)
	for _, want := range []string{
		"recovered from transient GitHub message session conflict (409)",
		"after 2 retries in 28s",
		"2026-11-06T16:00:00Z",
	} {
		if !strings.Contains(detail, want) {
			t.Fatalf("recovery detail %q missing %q", detail, want)
		}
	}
	if got := listenerRecoveryStatus(retry, at); got != detail {
		t.Fatalf("recovered listener detail should be stable across reconciliation: %q != %q", got, detail)
	}
	retry.lastFailure = "upstream authorization denied (403)"
	if got := listenerRecoveryStatus(retry, at); got != "" {
		t.Fatalf("unrelated listener failure was classified as a 409 recovery: %q", got)
	}
	retry.lastFailure = "GitHub message session conflict (409)"
	retry.attempt = 0
	if got := listenerRecoveryStatus(retry, at); got != "" {
		t.Fatalf("zero-retry listener reported a recovered conflict: %q", got)
	}
	retry.attempt = 1
	retry.firstFailure = at.Add(time.Minute)
	if got := listenerRecoveryStatus(retry, at); !strings.Contains(got, "in 0s") {
		t.Fatalf("clock skew should not produce a negative recovery duration: %q", got)
	}
}

func TestBlockedSessionCloseStatusNeverPersistsUpstreamSecrets(t *testing.T) {
	raw := errors.New("409 Conflict Authorization: Bearer SECRET-SESSION-TOKEN; https://github.com/example/private?token=SECRET")
	detail := blockedSessionCloseDetail(raw)
	if !strings.Contains(detail, "replacement blocked") ||
		strings.Contains(detail, "SECRET") || strings.Contains(detail, "Bearer") ||
		strings.Contains(detail, "github.com") {
		t.Fatalf("unsafe blocked-session status: %q", detail)
	}
	if classified := listenerFailureSummary(raw); classified != "GitHub message session conflict (409)" {
		t.Fatalf("raw upstream error was not classified safely: %q", classified)
	}
}

func TestListenerFailureSummaryDoesNotInventSessionConflict(t *testing.T) {
	cases := []struct {
		err  string
		want string
	}{
		{"409 Conflict opening message session", "GitHub message session conflict (409)"},
		{"message-session conflict during reconnect", "GitHub message session conflict (409)"},
		{"capacity reservation conflict", "listener operation failed (details withheld)"},
		{"retry attempt 4096 failed", "listener operation failed (details withheld)"},
		{"worker 1409 unavailable", "listener operation failed (details withheld)"},
		{"worker 409 unavailable", "listener operation failed (details withheld)"},
		{"retry #409 failed", "listener operation failed (details withheld)"},
		{"status code 409: conflict", "GitHub message session conflict (409)"},
		{"HTTP/2 409 Conflict", "GitHub message session conflict (409)"},
		{"HTTP 409: message session unavailable", "GitHub message session conflict (409)"},
		{"configuration conflict with existing runner", "listener operation failed (details withheld)"},
		{"403 Conflict authorization denied", "upstream authorization denied (403)"},
	}
	for _, tc := range cases {
		if got := listenerFailureSummary(errors.New(tc.err)); got != tc.want {
			t.Errorf("failure %q classified as %q; want %q", tc.err, got, tc.want)
		}
	}
}

func TestListenerSessionConflictRetryBackoffIsBoundedAndJittered(t *testing.T) {
	// A simultaneous listener handoff must not synchronize every manager's
	// reconnect attempt. The cap also prevents runaway retry delays.
	for _, tc := range []struct {
		attempt int
		base    time.Duration
	}{
		{0, 10 * time.Second},
		{1, 10 * time.Second},
		{2, 20 * time.Second},
		{3, 40 * time.Second},
		{4, 80 * time.Second},
		{5, 160 * time.Second},
		{6, 300 * time.Second},
		{100, 300 * time.Second},
	} {
		min := listenerRetryDelayWithJitter(tc.attempt, func(int64) int64 { return 0 })
		if min != tc.base {
			t.Errorf("attempt %d minimum retry=%s, want %s", tc.attempt, min, tc.base)
		}
		max := listenerRetryDelayWithJitter(tc.attempt, func(n int64) int64 { return n - 1 })
		if max < min || max > 5*time.Minute {
			t.Errorf("attempt %d retry range [%s, %s] exceeds cap", tc.attempt, min, max)
		}
		if tc.base < 5*time.Minute && max == min {
			t.Errorf("attempt %d has no retry jitter", tc.attempt)
		}
	}
	// A faulty random source must not extend the retry ceiling or panic.
	for _, tc := range []struct {
		name string
		rng  func(int64) int64
	}{
		{"oversized", func(n int64) int64 { return n }},
		{"negative", func(int64) int64 { return -1 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, attempt := range []int{1, 2, 5, 6, 100} {
				got := listenerRetryDelayWithJitter(attempt, tc.rng)
				if got < 10*time.Second || got > 5*time.Minute {
					t.Errorf("attempt %d invalid jitter returned %s", attempt, got)
				}
			}
		})
	}
	// Defensive behavior for a broken random source must not bypass bounds.
	if got := listenerRetryDelayWithJitter(1, func(int64) int64 { return -1 }); got != 10*time.Second {
		t.Fatalf("negative jitter produced %s", got)
	}
}

func TestListenerSessionConflictRetryBackoffDefaultRandomAndInvalidAttempts(t *testing.T) {
	// The production random source must remain bounded even at the cap.
	for _, attempt := range []int{-100, -1, 0, 1, 6, 100} {
		for sample := 0; sample < 100; sample++ {
			got := listenerRetryDelayWithJitter(attempt, nil)
			if got < 10*time.Second || got > 5*time.Minute {
				t.Fatalf("attempt %d sample %d returned out-of-range delay %s", attempt, sample, got)
			}
			if attempt <= 1 && got > 12500*time.Millisecond {
				t.Fatalf("attempt %d sample %d exceeded initial jitter window: %s", attempt, sample, got)
			}
			if attempt >= 6 && got != 5*time.Minute {
				t.Fatalf("attempt %d sample %d should remain capped: %s", attempt, sample, got)
			}
		}
	}
}

func TestMessageSessionCloseFailureBlocksReplacementAndPreservesCause(t *testing.T) {
	runErr := errors.New("listener failed")
	closeErr := errors.New("private upstream close failure")
	combined := messageSessionCloseResult(runErr, closeErr)
	if !errors.Is(combined, runErr) || !errors.Is(combined, closeErr) || !errors.Is(combined, errMessageSessionClose) {
		t.Fatalf("combined error lost listener, close, or sentinel cause: %v", combined)
	}
	// A close failure must remain actionable even when the listener itself exited cleanly.
	closeOnly := messageSessionCloseResult(nil, closeErr)
	if !errors.Is(closeOnly, closeErr) || !errors.Is(closeOnly, errMessageSessionClose) {
		t.Fatalf("close-only failure lost its cause or replacement-blocking sentinel: %v", closeOnly)
	}
	if got := messageSessionCloseResult(nil, nil); got != nil {
		t.Fatalf("clean listener and session close returned error: %v", got)
	}
	active := map[string]managedListener{
		"pool-a": {ready: true},
		"pool-b": {ready: true},
	}
	if !blockListenerOnSessionCloseFailure(active, "pool-a", combined) {
		t.Fatal("failed close must block replacement of the existing listener")
	}
	if active["pool-a"].ready || !active["pool-a"].stopping {
		t.Fatalf("failed close left listener eligible for replacement: %+v", active["pool-a"])
	}
	if !active["pool-b"].ready || active["pool-b"].stopping {
		t.Fatalf("failed close on pool-a disrupted independent pool-b: %+v", active["pool-b"])
	}
	if blockListenerOnSessionCloseFailure(active, "missing", combined) {
		t.Fatal("missing listener must not be reported as blocked")
	}
	if blockListenerOnSessionCloseFailure(active, "pool-a", runErr) {
		t.Fatal("ordinary run failure must not be treated as failed session close")
	}
	if got := messageSessionCloseResult(runErr, nil); !errors.Is(got, runErr) || errors.Is(got, errMessageSessionClose) {
		t.Fatalf("successful close incorrectly blocked replacement: %v", got)
	}
}

func TestFailedSessionCloseBlocksCrossPoolScaleSetHandoff(t *testing.T) {
	// A changed pool ID must not bypass the old listener's failed session
	// close: GitHub message-session ownership belongs to the scale set.
	old := managedConfig{PoolID: "pool-old", RegistrationURL: "https://github.com/eutelic/runnerhub", Name: "runnerhub"}
	next := managedConfig{PoolID: "pool-new", RegistrationURL: "https://github.com/EUTELIC/RunnerHub/", Name: "RunnerHub"}
	active := map[string]managedListener{
		old.PoolID: {identity: old.scaleSetIdentity(), ready: true},
	}
	closeErr := messageSessionCloseResult(nil, errors.New("upstream session close failed"))
	if !blockListenerOnSessionCloseFailure(active, old.PoolID, closeErr) {
		t.Fatal("failed close did not block the original listener")
	}
	if got := active[old.PoolID]; got.ready || !got.stopping || got.identity != old.scaleSetIdentity() {
		t.Fatalf("failed close did not preserve blocked scale-set identity: %+v", got)
	}
	if old.scaleSetIdentity() != next.scaleSetIdentity() {
		t.Fatal("equivalent registration URL and name did not normalize to the same scale-set identity")
	}
	if owner := scaleSetSessionOwner(active, next.scaleSetIdentity()); owner != old.PoolID {
		t.Fatalf("cross-pool replacement lost blocked session owner: %q", owner)
	}
	if listenerMayStart(old.PoolID, active) {
		t.Fatal("same-pool replacement was admitted despite failed close")
	}
	// A different scale set must remain independently schedulable.
	unrelated := next
	unrelated.Name = "other-publisher"
	if owner := scaleSetSessionOwner(active, unrelated.scaleSetIdentity()); owner != "" {
		t.Fatalf("unrelated scale set incorrectly blocked by %q", owner)
	}
	// Ownership must remain scoped to the registration and runner group.
	otherRegistration := next
	otherRegistration.RegistrationURL = "https://github.com/another-org/runnerhub"
	if owner := scaleSetSessionOwner(active, otherRegistration.scaleSetIdentity()); owner != "" {
		t.Fatalf("distinct registration incorrectly blocked by %q", owner)
	}
	otherGroup := next
	otherGroup.RunnerGroup = "isolated-runners"
	if owner := scaleSetSessionOwner(active, otherGroup.scaleSetIdentity()); owner != "" {
		t.Fatalf("distinct runner group incorrectly blocked by %q", owner)
	}
	// Once the old session is confirmed closed and removed, handoff is safe.
	delete(active, old.PoolID)
	if owner := scaleSetSessionOwner(active, next.scaleSetIdentity()); owner != "" {
		t.Fatalf("closed session still owns scale set: %q", owner)
	}
	if !listenerMayStart(next.PoolID, active) {
		t.Fatal("clean cross-pool handoff remained blocked")
	}
}

func TestListenerFailureSummaryClassifiesAndRedactsCloseErrors(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want string
	}{
		{fmt.Errorf("close: %w", context.DeadlineExceeded), "request deadline exceeded"},
		{fmt.Errorf("%w: Authorization: Bearer secret", scaleset.UnauthorizedError), "upstream authentication failed (401)"},
		{fmt.Errorf("provision: %w", &runnerHubHTTPError{Path: "/api/v1/pools/p/scale-workers", StatusCode: 403, Body: "secret"}), "RunnerHub control plane refused the runner registration (403); see the audit log"},
		{fmt.Errorf("check: %w", &runnerHubHTTPError{Path: "/api/v1/pools/p/scale-admission", StatusCode: 403, Body: "secret"}), "RunnerHub control plane refused runner admission (403); see the control-plane log"},
		{&runnerHubHTTPError{Path: "/api/v1/workers", StatusCode: 403, Body: "secret"}, "RunnerHub control plane denied the request (403)"},
	} {
		if got := listenerFailureSummary(tc.err); got != tc.want || strings.Contains(got, "secret") {
			t.Errorf("failure classified as %q, want %q without credentials", got, tc.want)
		}
	}
}

func TestClosingListenerStatus(t *testing.T) {
	listener := managedListener{closeDetail: "GitHub message session close failed (request deadline exceeded); retrying"}
	state, detail := listener.status()
	if state != "backing_off" || detail != listener.closeDetail {
		t.Fatalf("got status %q %q", state, detail)
	}
	active := map[string]managedListener{"pool": listener}
	if !blockListenerOnSessionCloseFailure(active, "pool", errMessageSessionClose) || active["pool"].closeDetail != "" {
		t.Fatal("blocked listener retained stale retry status")
	}
}

func TestCleanupCountsTowardListenerBackoff(t *testing.T) {
	now := time.Now()
	running := managedListener{ready: true}
	delay := 12 * time.Second
	if got := running.retryAt(now, delay); !got.Equal(now.Add(delay)) {
		t.Fatalf("startup retry at %v", got)
	}
	running.recordClosing("closing", now)
	running.recordClosing("retry", now.Add(5*time.Second))
	if running.ready || running.closeDetail != "retry" {
		t.Fatalf("unexpected listener status %+v", running)
	}
	if got := running.retryAt(now.Add(8*time.Second), delay); !got.Equal(now.Add(delay)) {
		t.Fatalf("short cleanup reset backoff to %v", got)
	}
	released := now.Add(time.Minute)
	if got := running.retryAt(released, delay); !got.Equal(released) {
		t.Fatalf("long cleanup added extra backoff until %v", got)
	}
}
