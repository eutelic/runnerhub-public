package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestManagerRecoversSessionConflictAndAcquiresJob(t *testing.T) {
	testManagerRecovery(t, false)
}

func TestManagerResumesPickupAfterFailedSessionDelete(t *testing.T) {
	testManagerRecovery(t, true)
}

func testManagerRecovery(t *testing.T, failedDelete bool) {
	t.Helper()
	readyFile := filepath.Join(t.TempDir(), "ready")
	t.Setenv("RUNNERHUB_READY_FILE", readyFile)
	t.Setenv("RUNNERHUB_SCALESET_STATE_DIR", t.TempDir())
	ctx, cancel := context.WithTimeout(t.Context(), 55*time.Second)
	defer cancel()
	const (
		scaleSets = "/_apis/runtime/runnerscalesets"
		sessions  = scaleSets + "/1/sessions"
		sessionID = "c2af80b5-77bd-432f-aec9-868f65b3dcd4"
	)
	const oldID = "12af80b5-77bd-432f-aec9-868f65b3dcd4"
	var attempts, deletes atomic.Int32
	var released atomic.Bool
	closing := make(chan struct{})
	var reportedClose, reportedRetry bool
	var delivered, acquired, acked, closed atomic.Bool
	statuses := make(chan map[string]string, 32)
	deliveryAcked := make(chan struct{})
	mux := http.NewServeMux()
	server := httptest.NewServer(mux)
	defer server.Close()

	serveJSON := func(pattern, body string) {
		mux.HandleFunc(pattern, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, body)
		})
	}
	mux.HandleFunc("POST /api/v3/repos/example/project/actions/runners/registration-token", func(w http.ResponseWriter, _ *http.Request) {
		if attempts.Load() == 1 {
			// The replacement obtains the final registration token. It must
			// still be able to open, poll, acquire, acknowledge and close.
			w.Header().Set("X-RateLimit-Resource", "actions_runner_registration")
			w.Header().Set("X-RateLimit-Remaining", "0")
			w.Header().Set("X-RateLimit-Reset", fmt.Sprint(time.Now().Add(time.Hour).Unix()))
		}
		w.WriteHeader(http.StatusCreated)
		_, _ = fmt.Fprint(w, `{"token":"registration-test"}`)
	})
	claims := fmt.Sprintf(`{"exp":%d}`, time.Now().Add(time.Hour).Unix())
	adminToken := "eyJhbGciOiJIUzI1NiJ9." + base64.RawURLEncoding.EncodeToString([]byte(claims)) + ".fake-signature"
	serveJSON("POST /api/v3/actions/runner-registration", fmt.Sprintf(`{"url":%q,"token":%q}`, server.URL, adminToken))
	serveJSON("GET "+scaleSets, `{"count":1,"value":[{"id":1,"runnerGroupId":1,"labels":[{"name":"test"}]}]}`)
	serveJSON("GET /api/v1/scalesets/configs", fmt.Sprintf(`[{"registrationUrl":%q,"name":"test","poolId":"pool-a","maxRunners":1,"appInstallationId":1}]`, server.URL+"/example/project"))
	serveJSON("GET /api/v1/pools", `[{"id":"pool-a","maxConcurrency":1}]`)
	serveJSON("GET /api/v1/pools/pool-a/health", `{"healthy":true,"capacityLimit":1}`)
	serveJSON("GET /api/v1/workers", `[]`)

	mux.HandleFunc("POST "+sessions, func(w http.ResponseWriter, _ *http.Request) {
		if attempts.Add(1) == 1 {
			if failedDelete {
				_, _ = fmt.Fprintf(w, `{"sessionId":%q,"messageQueueUrl":%q,"messageQueueAccessToken":"old","statistics":{}}`, oldID, server.URL+"/old")
				return
			}
			// Simulate a broker still holding the previous process's lease.
			w.Header().Set("X-GitHub-Request-Id", "FAKE:409")
			http.Error(w, "message session conflict", http.StatusConflict)
			return
		}
		if failedDelete && !released.Load() {
			t.Error("replacement attempted before confirmed release")
		}
		_, _ = fmt.Fprintf(w, `{"sessionId":%q,"messageQueueUrl":%q,"messageQueueAccessToken":"queue-test","statistics":{}}`, sessionID, server.URL+"/messages")
	})
	mux.HandleFunc("GET /old", func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "expired queue", http.StatusNotFound)
	})
	mux.HandleFunc("DELETE "+sessions+"/"+oldID, func(w http.ResponseWriter, r *http.Request) {
		if deletes.Add(1) == 1 {
			select {
			case <-closing:
			case <-time.After(3 * time.Second):
				t.Error("manager still reports ready while session DELETE is blocked")
			case <-r.Context().Done():
				return
			}
			http.Error(w, "temporary broker failure", http.StatusServiceUnavailable)
			return
		}
		released.Store(true)
		http.Error(w, "already gone", http.StatusNotFound)
	})
	mux.HandleFunc("DELETE "+sessions+"/"+sessionID, func(w http.ResponseWriter, _ *http.Request) {
		closed.Store(true)
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("GET /messages", func(w http.ResponseWriter, r *http.Request) {
		if delivered.Swap(true) {
			<-r.Context().Done()
			return
		}
		const job = `[{"messageType":"JobAvailable","runnerRequestId":42}]`
		_, _ = fmt.Fprintf(w, `{"messageId":1,"messageType":"RunnerScaleSetJobMessages","body":%q}`, job)
	})
	mux.HandleFunc("POST "+scaleSets+"/1/acquirejobs", func(w http.ResponseWriter, r *http.Request) {
		var ids []int64
		if err := json.NewDecoder(r.Body).Decode(&ids); err != nil || !slices.Equal(ids, []int64{42}) {
			t.Errorf("acquisition request=%v, err=%v", ids, err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		acquired.Store(true)
		_, _ = fmt.Fprint(w, `{"count":1,"value":[42]}`)
	})
	mux.HandleFunc("DELETE /messages/1", func(w http.ResponseWriter, _ *http.Request) {
		if !acquired.Load() || acked.Swap(true) {
			t.Error("delivery was acknowledged before acquisition or acknowledged twice")
			w.WriteHeader(http.StatusConflict)
			return
		}
		w.WriteHeader(http.StatusNoContent)
		close(deliveryAcked)
	})
	mux.HandleFunc("POST /api/v1/scalesets/status", func(w http.ResponseWriter, r *http.Request) {
		var report scaleSetStatusReport
		if err := json.NewDecoder(r.Body).Decode(&report); err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		status := map[string]string{"poolId": report.PoolID, "state": report.State, "detail": report.Detail}
		// Inspect before replying so a late readiness update after the
		// status POST cannot make this assertion pass.
		if status["state"] == "backing_off" {
			if _, err := os.Stat(readyFile); !os.IsNotExist(err) {
				t.Errorf("readiness marker during cleanup or retry: %v", err)
			}
		}
		if status["state"] == "ready" {
			if _, err := os.Stat(readyFile); err != nil {
				t.Errorf("readiness marker missing at ready status: %v", err)
			}
		}
		statuses <- status
		w.WriteHeader(http.StatusNoContent)
	})

	done := make(chan error, 1)
	go func() { done <- runDynamicManager(ctx, config{ControlURL: server.URL, PAT: "test-pat"}) }()
	defer func() {
		cancel()
		if err := <-done; !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("manager shutdown: %v", err)
		}
	}()
	var conflictDetail string
	var reportedRecovery bool
	for !reportedRecovery {
		select {
		case status := <-statuses:
			if status["poolId"] != "pool-a" {
				t.Fatalf("unexpected pool status: %v", status)
			}
			detail := status["detail"]
			if failedDelete {
				if status["state"] == "backing_off" {
					if strings.Contains(detail, "closing previous GitHub message session") && !reportedClose {
						reportedClose = true
						close(closing)
					}
					if strings.Contains(detail, "session DELETE: upstream returned HTTP 503") {
						reportedRetry = true
					}
				}
				if status["state"] == "ready" && attempts.Load() == 2 {
					if !reportedClose || !reportedRetry || deletes.Load() != 2 || !released.Load() {
						t.Fatalf("missing session recovery evidence: closing=%t retry=%t deletes=%d", reportedClose, reportedRetry, deletes.Load())
					}
					reportedRecovery = true
				}
				continue
			}
			switch status["state"] {
			case "backing_off":
				if !strings.Contains(detail, "attempt=1") || !strings.Contains(detail, "GitHub message session conflict (409)") || !strings.Contains(detail, "requestId=FAKE:409") {
					t.Fatalf("backoff lost conflict evidence: %v", status)
				}
				if conflictDetail != "" && conflictDetail != detail {
					t.Fatalf("reconciliation changed the backoff detail: %q -> %q", conflictDetail, detail)
				}
				conflictDetail = detail
			case "ready":
				if conflictDetail == "" || !strings.Contains(detail, "recovered from transient GitHub message session conflict (409) after 1 retries in ") {
					t.Fatalf("manager reached readiness without reporting conflict and recovery: %v", status)
				}
				reportedRecovery = true
			}
		case <-ctx.Done():
			t.Fatalf("manager did not recover, session attempts=%d", attempts.Load())
		}
	}
	select {
	case <-deliveryAcked:
	case <-ctx.Done():
		t.Fatal("recovered listener did not acquire and acknowledge the job delivery")
	}
	if _, err := os.Stat(readyFile); err != nil {
		t.Errorf("readiness marker after job pickup: %v", err)
	}
	cancel()
	t.Cleanup(func() {
		if attempts.Load() != 2 || !closed.Load() {
			t.Errorf("expected one replacement session and a clean release, attempts=%d closed=%t", attempts.Load(), closed.Load())
		}
	})
}
