package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/actions/scaleset"
)

const testSessionID = "c2af80b5-77bd-432f-aec9-868f65b3dcd4"

func TestManagedSessionCloseRetriesTheSameSessionUntilReleased(t *testing.T) {
	for _, tc := range []struct {
		name string
		last error
	}{
		{"deleted", nil},
		{"already deleted", fmt.Errorf("delete previous session: %w", scaleset.NotFoundError)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			statuses := 0
			closeSession := func(ctx context.Context) error {
				calls++
				if deadline, ok := ctx.Deadline(); !ok || time.Until(deadline) < 25*time.Second || time.Until(deadline) > managedSessionCloseTimeout {
					t.Fatalf("close deadline = %v; want managed close budget", deadline)
				}
				if calls == 1 {
					return context.DeadlineExceeded
				}
				if tc.last != nil {
					req, err := http.NewRequestWithContext(ctx, http.MethodDelete, "http://example.test/_apis/runtime/runnerscalesets/1/sessions/"+testSessionID, nil)
					if err != nil {
						t.Fatal(err)
					}
					recordSessionCloseResponse(ctx, &http.Response{StatusCode: http.StatusNotFound, Request: req})
				}
				return tc.last
			}
			err := closeGitHubMessageSession(context.Background(), testSessionID, closeSession,
				func(int) time.Duration { return 0 }, func(_ time.Time, err error) {
					if !errors.Is(err, context.DeadlineExceeded) {
						t.Fatalf("retry reported %v, want the close failure", err)
					}
					statuses++
				})
			if err != nil || calls != 2 || statuses != 1 {
				t.Fatalf("close attempts=%d retry statuses=%d err=%v", calls, statuses, err)
			}
		})
	}
}

func TestManagedSessionCloseStopsRetryingWhenManagerShutsDown(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	calls := 0
	err := closeGitHubMessageSession(ctx, testSessionID, func(context.Context) error {
		calls++
		return context.DeadlineExceeded
	}, func(int) time.Duration { return time.Hour }, func(time.Time, error) { cancel() })
	if !errors.Is(err, context.DeadlineExceeded) || calls != 1 {
		t.Fatalf("close attempts=%d err=%v, want one bounded attempt", calls, err)
	}
}

func TestSessionCloseStillAttemptsShutdownAfterManagerCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := closeGitHubMessageSession(ctx, testSessionID, func(attemptCtx context.Context) error {
		if deadline, ok := attemptCtx.Deadline(); !ok || time.Until(deadline) > shutdownSessionCloseTimeout {
			t.Fatalf("close deadline = %v; want shutdown close budget", deadline)
		}
		return attemptCtx.Err()
	}, nil, nil)
	if err != nil {
		t.Fatalf("manager cancellation also canceled its sole cleanup attempt: %v", err)
	}
}

func TestSessionCloseKeepsFinalHTTPResponse(t *testing.T) {
	for _, status := range []int{http.StatusTooManyRequests, http.StatusServiceUnavailable} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if status == http.StatusTooManyRequests {
					w.Header().Set("Retry-After", "60")
				}
				http.Error(w, "private upstream response", status)
			}))
			defer srv.Close()
			client := newGitHubRetryClient(&githubRateLimitTracker{}).StandardClient()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			err := closeGitHubMessageSession(ctx, testSessionID, func(ctx context.Context) error {
				req, err := http.NewRequestWithContext(ctx, http.MethodDelete, srv.URL+"/sessions/"+testSessionID, nil)
				if err != nil {
					return err
				}
				resp, err := client.Do(req)
				if err != nil {
					return err
				}
				defer resp.Body.Close()
				if resp.StatusCode != status {
					t.Fatalf("status_code=%d want %d", resp.StatusCode, status)
				}
				return fmt.Errorf("close failed: private upstream response")
			}, func(int) time.Duration { return 0 }, func(_ time.Time, err error) {
				summary := listenerFailureSummary(err)
				want := fmt.Sprintf("session close session DELETE: upstream returned HTTP %d", status)
				if summary != want || strings.Contains(err.Error(), "private") {
					t.Fatalf("summary=%q, want %q and no raw response", summary, want)
				}
				cancel()
			})
			var closeErr *sessionCloseError
			if !errors.As(err, &closeErr) || closeErr.status != status {
				t.Fatalf("status lost: %v", err)
			}
		})
	}
}

func TestSessionCloseDoesNotTreatCredentialRefresh404AsDeletion(t *testing.T) {
	err := closeGitHubMessageSession(t.Context(), testSessionID, func(ctx context.Context) error {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://example.test/api/v3/actions/runner-registration", nil)
		if err != nil {
			t.Fatal(err)
		}
		recordSessionCloseRequest(req)
		recordSessionCloseResponse(ctx, &http.Response{StatusCode: http.StatusNotFound, Request: req})
		return scaleset.NotFoundError
	}, nil, nil)
	if !errors.Is(err, scaleset.NotFoundError) {
		t.Fatalf("credential refresh failure released session: %v", err)
	}
	if got := listenerFailureSummary(err); got != "session close credential preparation: upstream returned HTTP 404" {
		t.Fatalf("incorrect credential failure summary: %q", got)
	}
}

func TestManagedSessionCloseMakesOneFinalAttemptWhenShutdownInterrupts(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	calls := 0
	err := closeGitHubMessageSession(ctx, testSessionID, func(attemptCtx context.Context) error {
		calls++
		if calls == 1 {
			cancel()
			return attemptCtx.Err()
		}
		if err := attemptCtx.Err(); err != nil {
			t.Fatalf("final cleanup was canceled: %v", err)
		}
		if deadline, ok := attemptCtx.Deadline(); !ok || time.Until(deadline) > shutdownSessionCloseTimeout {
			t.Fatalf("final cleanup deadline = %v; want shutdown close budget", deadline)
		}
		attempt := attemptCtx.Value(sessionCloseKey{}).(*sessionCloseAttempt)
		if attempt.sessionID != testSessionID {
			t.Fatalf("final cleanup changed the session ID to %q", attempt.sessionID)
		}
		return nil
	}, nil, func(time.Time, error) { t.Fatal("shutdown scheduled a managed retry") })
	if err != nil || calls != 2 {
		t.Fatalf("calls=%d err=%v; want one managed and one successful final attempt", calls, err)
	}
}

func TestSessionCloseReportsLastAttemptedPhaseWithoutLeakingDetails(t *testing.T) {
	for _, tc := range []struct {
		method, path, phase string
	}{
		{http.MethodPost, "/runner-registration", closePhaseAuthSetup},
		{http.MethodDelete, "/sessions/" + testSessionID, closePhaseDelete},
	} {
		t.Run(tc.phase, func(t *testing.T) {
			err := tryGitHubMessageSessionClose(t.Context(), time.Second, testSessionID, func(ctx context.Context) error {
				credentialReq := httptest.NewRequest(http.MethodPost, "https://example.test/registration", nil).WithContext(ctx)
				recordSessionCloseRequest(credentialReq)
				recordSessionCloseResponse(ctx, &http.Response{StatusCode: http.StatusOK, Request: credentialReq})
				req := httptest.NewRequest(tc.method, "https://example.test"+tc.path+"?token=private", nil).WithContext(ctx)
				recordSessionCloseRequest(req)
				return fmt.Errorf("private upstream URL: %w", context.DeadlineExceeded)
			})
			var closeErr *sessionCloseError
			if !errors.As(err, &closeErr) || !errors.Is(err, context.DeadlineExceeded) || closeErr.status != 0 {
				t.Fatalf("expected a deadline with no HTTP response, got %v", err)
			}
			want := "session close " + tc.phase + ": deadline exceeded"
			if got := listenerFailureSummary(err); got != want {
				t.Fatalf("summary=%q, want %q", got, want)
			}
			fields := fmt.Sprint(sessionCloseLogFields(err))
			for _, forbidden := range []string{"private", "example.test", testSessionID, "closeHTTPStatus"} {
				if strings.Contains(fields, forbidden) {
					t.Fatalf("unexpected value %q in fields %s", forbidden, fields)
				}
			}
		})
	}
}

func TestRegistrationExhaustionDoesNotBlockSessionCleanup(t *testing.T) {
	tracker := &githubRateLimitTracker{}
	reset := time.Now().Add(time.Hour).Truncate(time.Second)
	limited := &http.Response{StatusCode: http.StatusCreated, Header: make(http.Header)}
	limited.Header.Set("X-RateLimit-Resource", "actions_runner_registration")
	limited.Header.Set("X-RateLimit-Remaining", "0")
	limited.Header.Set("X-RateLimit-Reset", fmt.Sprint(reset.Unix()))
	tracker.observe(limited)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	client := newGitHubRetryClient(tracker).StandardClient()
	err := tryGitHubMessageSessionClose(t.Context(), time.Second, testSessionID, func(ctx context.Context) error {
		req, err := http.NewRequestWithContext(ctx, http.MethodDelete, server.URL+"/sessions/"+testSessionID, nil)
		if err != nil {
			return err
		}
		resp, err := client.Do(req)
		if err != nil {
			return err
		}
		return resp.Body.Close()
	})
	if err != nil {
		t.Fatal(err)
	}
	if until, ok := tracker.cooldown(time.Now()); !ok || !until.Equal(reset) {
		t.Fatalf("session response erased registration cooldown: %v", until)
	}
}
