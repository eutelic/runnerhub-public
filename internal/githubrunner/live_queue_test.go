package githubrunner

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/synctest"
	"time"

	"github.com/eutelic/runnerhub/internal/core"
)

func TestClassifyQueueFailureBoundsRateLimitReset(t *testing.T) {
	for _, tc := range []struct {
		name       string
		resetAfter time.Duration
		retryAfter string
		wantDelay  time.Duration
	}{
		{name: "reset at 24-hour limit", resetAfter: 24 * time.Hour, wantDelay: 24 * time.Hour},
		{name: "reset just above 24-hour limit", resetAfter: 24*time.Hour + time.Second, wantDelay: time.Minute},
		{name: "far-future reset", resetAfter: 365 * 24 * time.Hour, wantDelay: time.Minute},
		{name: "far-future reset with valid Retry-After", resetAfter: 365 * 24 * time.Hour, retryAfter: "120", wantDelay: 2 * time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				now := time.Now().UTC()
				headers := make(http.Header)
				headers.Set("X-RateLimit-Remaining", "0")
				headers.Set("X-RateLimit-Reset", fmt.Sprint(now.Add(tc.resetAfter).Unix()))
				if tc.retryAfter != "" {
					headers.Set("Retry-After", tc.retryAfter)
				}

				failure := classifyQueueFailure(http.StatusForbidden, headers, "")
				wantRetryAt := now.Add(tc.wantDelay)
				if failure.Code != "github-rate-limited" || !failure.RetryAt.Equal(wantRetryAt) {
					t.Errorf("queue failure = %+v, want github-rate-limited with RetryAt %v", *failure, wantRetryAt)
				}
			})
		})
	}
}

func TestLiveQueueUsesRepositoryScopedActionsReadToken(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/acme/app/installation":
			_, _ = fmt.Fprint(w, `{"id":77}`)
		case "/app/installations/77/access_tokens":
			var request struct {
				Repositories []string          `json:"repositories"`
				Permissions  map[string]string `json:"permissions"`
			}
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil ||
				len(request.Repositories) != 1 || request.Repositories[0] != "app" ||
				len(request.Permissions) != 1 || request.Permissions["actions"] != "read" {
				t.Errorf("unexpected token request: %+v (%v)", request, err)
			}
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{"token": "read-only-token", "expires_at": time.Now().Add(time.Hour)})
		case "/repos/acme/app/actions/runs":
			if r.Method != http.MethodGet || r.Header.Get("Authorization") != "Bearer read-only-token" {
				t.Errorf("unexpected Actions request %s %s", r.Method, r.URL)
			}
			_, _ = fmt.Fprint(w, `{"total_count":1,"workflow_runs":[{"id":5}]}`)
		case "/repos/acme/app/actions/runs/5/jobs":
			if r.Header.Get("Authorization") != "Bearer read-only-token" {
				t.Error("jobs request did not use restricted token")
			}
			_, _ = fmt.Fprint(w, `{"total_count":2,"jobs":[{"id":9,"status":"queued"},{"id":10,"status":"completed"}]}`)
		default:
			t.Errorf("unexpected GitHub request %s", r.URL)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()
	tokens, err := NewGitHubAppTokenSource(GitHubAppConfig{Issuer: "4242", PrivateKeyPEM: testPrivateKeyPEM(t), BaseURL: server.URL})
	if err != nil {
		t.Fatal(err)
	}
	backend, err := NewHTTPBackendWithBaseURL(server.Client(), tokens, server.URL)
	if err != nil {
		t.Fatal(err)
	}
	report, err := backend.LiveQueue(t.Context(), core.GitHubScope{Kind: core.ScopeRepository, Owner: "acme", Repository: "app"})
	if err != nil || report.Truncated || report.CheckedRuns != 1 || len(report.Jobs) != 1 || report.Jobs[0].ID != 9 {
		t.Fatalf("queue report = %+v, error = %v", report, err)
	}
}

func TestQueueRetryAfterHTTPDate(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		now := time.Now().UTC()
		h := make(http.Header)
		h.Set("Retry-After", now.Add(5*time.Minute).Format(http.TimeFormat))
		h.Set("X-RateLimit-Remaining", "0")
		for _, tc := range []struct{ reset, want time.Duration }{
			{time.Minute, 5 * time.Minute},
			{10 * time.Minute, 10 * time.Minute},
		} {
			h.Set("X-RateLimit-Reset", fmt.Sprint(now.Add(tc.reset).Unix()))
			got := classifyQueueFailure(http.StatusForbidden, h, "")
			if got.Code != "github-rate-limited" || !got.RetryAt.Equal(now.Add(tc.want)) {
				t.Errorf("reset %v: got %+v", tc.reset, *got)
			}
		}
	})
}

func TestActionsReadDenied(t *testing.T) {
	const message = "Resource not accessible by integration"
	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		{"wrapped installation denial", fmt.Errorf("list jobs: %w", &appHTTPError{status: 403, message: message}), true},
		{"permission classification", &QueueFailure{Code: "github-actions-permission"}, true},
		{"classified rate limit", &QueueFailure{Code: "github-rate-limited", RetryAt: time.Now().Add(time.Minute)}, false},
		{"classified rate limit missing retry time", &QueueFailure{Code: "github-rate-limited"}, false},
		{"wrapped permission with upstream throttle", fmt.Errorf("permission: %w: %w", &QueueFailure{Code: "github-actions-permission"}, &appHTTPError{status: 403, headers: http.Header{"Retry-After": {"120"}}, message: message}), false},
		{"throttled", &appHTTPError{status: 403, headers: http.Header{"Retry-After": {"120"}}, message: message}, false},
		{"run missing", &appHTTPError{status: 404, message: message}, false},
		{"other forbidden", &appHTTPError{status: 403, message: "forbidden"}, false},
		{"untyped", fmt.Errorf("upstream: %s", message), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := ActionsReadDenied(tc.err); got != tc.want {
				t.Fatalf("ActionsReadDenied() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestRateLimitRetryAtPreservesWrappedUpstreamRetryAfter(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		now := time.Now().UTC()
		upstream := &appHTTPError{
			status:  http.StatusForbidden,
			headers: http.Header{"Retry-After": {"120"}},
			message: "secondary rate limit",
		}
		err := fmt.Errorf("classified throttle: %w: %w",
			&QueueFailure{Code: "github-rate-limited"}, upstream)
		if got, want := RateLimitRetryAt(err), now.Add(2*time.Minute); !got.Equal(want) {
			t.Fatalf("retry at = %v, want upstream Retry-After %v", got, want)
		}
		if ActionsReadDenied(err) {
			t.Fatal("upstream rate limit must not be treated as Actions permission denial")
		}
	})
}

func TestRateLimitRetryAtClassifiedWithoutTimestamp(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		now := time.Now().UTC()
		err := fmt.Errorf("list jobs: %w", &QueueFailure{Code: "github-rate-limited"})
		if got, want := RateLimitRetryAt(err), now.Add(time.Minute); !got.Equal(want) {
			t.Fatalf("retry at = %v, want bounded fallback %v", got, want)
		}
		if ActionsReadDenied(err) {
			t.Fatal("classified throttle must not trigger repository permission cooldown")
		}
	})
}

func TestClassifyQueueFailureHTTPDateRetryAfter(t *testing.T) {
	for _, tc := range []struct {
		name  string
		delay time.Duration
		want  time.Duration
	}{
		{"valid HTTP date", 5 * time.Minute, 5 * time.Minute},
		{"expired HTTP date", -time.Minute, time.Minute},
		{"HTTP date beyond maximum", 48 * time.Hour, time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				now := time.Now().UTC().Truncate(time.Second)
				headers := http.Header{}
				headers.Set("Retry-After", "  "+now.Add(tc.delay).Format(http.TimeFormat)+"  ")
				failure := classifyQueueFailure(http.StatusForbidden, headers, "")
				want := time.Now().UTC().Add(tc.want)
				if tc.delay > 0 && tc.delay <= 24*time.Hour {
					want = now.Add(tc.delay)
				}
				if failure.Code != "github-rate-limited" || !failure.RetryAt.Equal(want) {
					t.Fatalf("failure = %+v, want rate limit retry after %s", failure, tc.want)
				}
			})
		})
	}
}
