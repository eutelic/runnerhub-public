package main

import (
	"context"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	apihttp "github.com/eutelic/runnerhub/internal/api"
	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/githubrunner"
	"github.com/eutelic/runnerhub/internal/store"
)

// slowLister is still working for a moment after the process is told to stop.
type slowLister struct {
	githubrunner.Backend
	started  chan struct{}
	finished atomic.Bool
}

func (l *slowLister) ListQueuedWorkflowJobs(ctx context.Context, _ core.GitHubScope, _ time.Time, _ int) ([]githubrunner.QueuedWorkflowJob, int, error) {
	close(l.started)
	<-ctx.Done()
	time.Sleep(50 * time.Millisecond)
	l.finished.Store(true)
	return nil, 0, ctx.Err()
}

func TestStuckJobWatchdogStopsBeforeTheStoreCloses(t *testing.T) {
	t.Setenv("RUNNERHUB_STUCK_JOB_WATCHDOG", "dry-run")
	st, err := store.OpenSQLite(filepath.Join(t.TempDir(), "db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	pool := core.RunnerPool{ID: "p", Scope: core.GitHubScope{Kind: core.ScopeRepository, Owner: "o", Repository: "r"}}
	if err := st.UpsertPool(t.Context(), pool); err != nil {
		t.Fatal(err)
	}
	lister, svc := &slowLister{started: make(chan struct{})}, &apihttp.Service{}
	stop := startStuckJobWatchdog(t.Context(), st, lister, svc)
	<-lister.started
	stop()
	if !lister.finished.Load() {
		t.Fatal("stop returned while the watchdog was still running")
	}
	if svc.StuckJobMode != "dry-run" {
		t.Fatalf("mode = %q", svc.StuckJobMode)
	}
}

func TestStuckJobWatchdogStopWorksWhenOff(t *testing.T) {
	t.Setenv("RUNNERHUB_STUCK_JOB_WATCHDOG", "")
	startStuckJobWatchdog(t.Context(), nil, nil, &apihttp.Service{})()
}

func TestInfraRetryWatchdogStartsAndStops(t *testing.T) {
	st, err := store.OpenSQLite(filepath.Join(t.TempDir(), "db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	gh := &slowGitHub{}
	backend, err := githubrunner.NewHTTPBackendWithBaseURL(&http.Client{Transport: gh}, gh, "https://github.test")
	if err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"", "off", "dry-run", "retry"} {
		t.Setenv("RUNNERHUB_INFRA_RETRY", mode)
		svc := &apihttp.Service{}
		startInfraRetryWatchdog(t.Context(), st, backend, svc)()
		if want := strings.TrimPrefix(mode, "off"); svc.InfraRetryMode != want {
			t.Fatalf("mode = %q, want %q", svc.InfraRetryMode, want)
		}
	}
}

// Work that never stops must not use up Docker's 10 seconds.
func TestShutdownWaitsShareOneLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		first, second := waitAfterStop(ctx, nil, "first"), waitAfterStop(ctx, nil, "second")
		time.Sleep(time.Hour) // Running normally does not use the limit up.
		cancel()
		begin := time.Now()
		first()
		second()
		if took := time.Since(begin); took != shutdownWait || took > 9*time.Second {
			t.Fatalf("waited %s", took)
		}
	})
}

// slowGitHub reports run 7 as cancelled and answers its re-run after a delay.
type slowGitHub struct {
	status  int
	delay   time.Duration
	sending chan struct{}
	pending atomic.Bool
}

func (*slowGitHub) Token(context.Context, core.GitHubScope) (string, error) { return "read", nil }
func (*slowGitHub) ActionsWriteToken(context.Context, core.GitHubScope) (string, error) {
	return "write", nil
}

func (g *slowGitHub) RoundTrip(r *http.Request) (*http.Response, error) {
	answer := func(status int, body string) (*http.Response, error) {
		return &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
	}
	switch {
	case r.Method == http.MethodPost:
		g.pending.Store(true)
		defer g.pending.Store(false)
		close(g.sending)
		select {
		case <-time.After(g.delay):
			return answer(g.status, "{}")
		case <-r.Context().Done():
			return nil, r.Context().Err()
		}
	case strings.HasSuffix(r.URL.Path, "/jobs"):
		return answer(http.StatusOK, `{"total_count":1,"jobs":[{"id":1,"status":"completed","conclusion":"cancelled"}]}`)
	default:
		return answer(http.StatusOK, `{"id":7,"run_attempt":1,"status":"completed","conclusion":"cancelled"}`)
	}
}

// Docker kills a container 10 seconds after asking it to stop. The clock is
// synctest's, so the real limits are tested without waiting for them.
func TestStuckJobWatchdogRecordsASlowRequestBeforeTheStoreCloses(t *testing.T) {
	for name, tc := range map[string]struct {
		status    int
		delay     time.Duration
		wantState string
	}{
		"accepted in time":     {http.StatusCreated, 3 * time.Second, "requested"},
		"rate limited in time": {http.StatusTooManyRequests, 3 * time.Second, "cancel_requested"},
		"accepted too late":    {http.StatusCreated, 10300 * time.Millisecond, "rerunning"},
		"rate limited late":    {http.StatusTooManyRequests, 10300 * time.Millisecond, "rerunning"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("RUNNERHUB_STUCK_JOB_WATCHDOG", "retry")
			t.Setenv("RUNNERHUB_STUCK_JOB_RETRY_REPOSITORIES", "o/r")
			path := filepath.Join(t.TempDir(), "db")
			synctest.Test(t, func(t *testing.T) {
				st, err := store.OpenSQLite(path)
				if err != nil {
					t.Fatal(err)
				}
				now := time.Now()
				if _, err := st.ClaimStuckJobAction(t.Context(), store.StuckJobAction{ID: "run/o/r/7/1", Kind: store.StuckJobRerun,
					State: "cancel_requested", Repo: "o/r", RunID: 7, Attempt: 1, JobID: 1, CreatedAt: now, UpdatedAt: now}); err != nil {
					t.Fatal(err)
				}
				gh := &slowGitHub{status: tc.status, delay: tc.delay, sending: make(chan struct{})}
				backend, err := githubrunner.NewHTTPBackendWithBaseURL(&http.Client{Transport: gh, Timeout: 30 * time.Second}, gh, "https://github.test")
				if err != nil {
					t.Fatal(err)
				}
				stop := startStuckJobWatchdog(t.Context(), st, backend, &apihttp.Service{})
				<-gh.sending
				begin := time.Now()
				stop()
				took, pending := time.Since(begin), gh.pending.Load()
				actions, err := st.ListStuckJobActions(t.Context())
				if closeErr := st.Close(); err != nil || closeErr != nil {
					t.Fatal(err, closeErr)
				}
				if pending || took > 9*time.Second {
					t.Fatalf("stopped after %s, request still running: %v", took, pending)
				}
				if len(actions) != 1 || actions[0].State != tc.wantState {
					t.Fatalf("saved %+v, want state %s", actions, tc.wantState)
				}
			})
		})
	}
}
