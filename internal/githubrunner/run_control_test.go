package githubrunner

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// writeBackend serves the App endpoints and hands run actions to h.
func writeBackend(t *testing.T, tokenStatus int, h http.HandlerFunc) *HTTPBackend {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/o/r/installation":
			fmt.Fprint(w, `{"id":77}`)
		case "/app/installations/77/access_tokens":
			body, _ := io.ReadAll(r.Body)
			if !strings.Contains(string(body), `"permissions":{"actions":"write"}`) || !strings.Contains(string(body), `"repositories":["r"]`) {
				t.Errorf("token request is not limited to Actions: write on one repository: %s", body)
			}
			w.WriteHeader(tokenStatus)
			fmt.Fprintf(w, `{"token":"secret-token","expires_at":%q,"message":"The permissions requested are not granted to this installation."}`, time.Now().Add(time.Hour).Format(time.RFC3339))
		default:
			h(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	tokens, err := NewGitHubAppTokenSource(GitHubAppConfig{Issuer: "42", PrivateKeyPEM: testPrivateKeyPEM(t), BaseURL: srv.URL, HTTPClient: srv.Client()})
	if err != nil {
		t.Fatal(err)
	}
	b, err := NewHTTPBackendWithBaseURL(srv.Client(), tokens, srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestRunActionsSendOneRequest(t *testing.T) {
	var got []string
	b := writeBackend(t, http.StatusCreated, func(w http.ResponseWriter, r *http.Request) {
		got = append(got, r.Method+" "+r.URL.Path+" "+r.Header.Get("Authorization"))
		if strings.HasSuffix(r.URL.Path, "/cancel") {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		w.WriteHeader(http.StatusCreated)
	})
	ctx := context.Background()
	if err := errors.Join(b.CheckActionsWrite(ctx, queueScope), b.CancelWorkflowRun(ctx, queueScope, 7), b.RerunWorkflowRun(ctx, queueScope, 7), b.RerunWorkflowJob(ctx, queueScope, 9)); err != nil {
		t.Fatal(err)
	}
	want := "[POST /repos/o/r/actions/runs/7/cancel Bearer secret-token POST /repos/o/r/actions/runs/7/rerun Bearer secret-token POST /repos/o/r/actions/jobs/9/rerun Bearer secret-token]"
	if fmt.Sprint(got) != want {
		t.Fatalf("got %v", got)
	}
}

func TestRunActionOutcomes(t *testing.T) {
	cases := []struct {
		status             int
		body               string
		header             string
		rejected, denied   bool
		rateLimitedOutcome bool
	}{
		{status: 403, body: `{"message":"Resource not accessible by integration"}`, rejected: true, denied: true},
		{status: 403, body: `{"message":"slow down"}`, header: "30", rejected: true, rateLimitedOutcome: true},
		{status: 404, rejected: true},
		{status: 409, rejected: true},
		{status: 429, header: "30", rejected: true, rateLimitedOutcome: true},
		{status: 408},
		{status: 302},
		{status: 200},
		{status: 502},
	}
	for _, tc := range cases {
		t.Run(fmt.Sprint(tc.status, tc.header), func(t *testing.T) {
			calls := 0
			b := writeBackend(t, http.StatusCreated, func(w http.ResponseWriter, _ *http.Request) {
				calls++
				w.Header().Set("Location", "/elsewhere")
				if tc.header != "" {
					w.Header().Set("Retry-After", tc.header)
				}
				w.WriteHeader(tc.status)
				fmt.Fprint(w, tc.body, "secret-token")
			})
			err := b.CancelWorkflowRun(context.Background(), queueScope, 7)
			var refusal *RunActionRejected
			if err == nil || errors.As(err, &refusal) != tc.rejected || ActionsWriteDenied(err) != tc.denied || RateLimitRetryAt(err).IsZero() == tc.rateLimitedOutcome {
				t.Fatalf("err=%v rejected=%v denied=%v retryAt=%v", err, refusal != nil, ActionsWriteDenied(err), RateLimitRetryAt(err))
			}
			if calls != 1 || strings.Contains(err.Error(), "secret-token") {
				t.Fatalf("calls=%d err=%v", calls, err)
			}
		})
	}
}

func TestMissingActionsWriteIsFoundWithoutActing(t *testing.T) {
	b := writeBackend(t, http.StatusUnprocessableEntity, func(_ http.ResponseWriter, r *http.Request) {
		t.Errorf("sent %s without the permission", r.URL.Path)
	})
	ctx := context.Background()
	if err := b.CheckActionsWrite(ctx, queueScope); !ActionsWriteDenied(err) {
		t.Fatalf("err = %v, want a missing permission", err)
	}
	var refusal *RunActionRejected
	if err := b.CancelWorkflowRun(ctx, queueScope, 7); !errors.As(err, &refusal) || !ActionsWriteDenied(err) {
		t.Fatalf("err = %v, want a definite refusal", err)
	}
}

func TestRunActionIsRejectedWhenAlreadyStopped(t *testing.T) {
	b := writeBackend(t, http.StatusCreated, func(_ http.ResponseWriter, r *http.Request) { t.Errorf("sent %s", r.URL.Path) })
	ctx, cancel := context.WithCancel(context.Background())
	if err := b.CheckActionsWrite(ctx, queueScope); err != nil { // Caches the token.
		t.Fatal(err)
	}
	cancel()
	var refusal *RunActionRejected
	if err := b.CancelWorkflowRun(ctx, queueScope, 7); !errors.As(err, &refusal) {
		t.Fatalf("err = %v, want a definite refusal", err)
	}
}

func TestRunActionInFlightSurvivesShutdown(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	b := writeBackend(t, http.StatusCreated, func(w http.ResponseWriter, _ *http.Request) {
		cancel()
		time.Sleep(50 * time.Millisecond)
		w.WriteHeader(http.StatusAccepted)
	})
	if err := b.CancelWorkflowRun(ctx, queueScope, 7); err != nil {
		t.Fatalf("lost the outcome of a sent request: %v", err)
	}
}
