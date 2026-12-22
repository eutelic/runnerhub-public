package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

// A new sessionRefresh value makes the manager close the healthy listener's
// message session, and only then open another one. An unchanged value must not.
func TestManagerReopensSessionOnRefresh(t *testing.T) {
	t.Setenv("RUNNERHUB_READY_FILE", filepath.Join(t.TempDir(), "ready"))
	t.Setenv("RUNNERHUB_SCALESET_STATE_DIR", t.TempDir())
	ctx, cancel := context.WithTimeout(t.Context(), 55*time.Second)
	defer cancel()
	const sessions = "/_apis/runtime/runnerscalesets/1/sessions"
	var opened, deleted, reads atomic.Int64
	refreshed := make(chan struct{})
	mux := http.NewServeMux()
	server := httptest.NewServer(mux)
	defer server.Close()
	reply := func(pattern string, status int, body func() string) {
		mux.HandleFunc(pattern, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			_, _ = fmt.Fprint(w, body())
		})
	}
	text := func(s string) func() string { return func() string { return s } }
	reply("POST /api/v3/repos/example/project/actions/runners/registration-token", http.StatusCreated, text(`{"token":"registration"}`))
	claims := base64.RawURLEncoding.EncodeToString(fmt.Appendf(nil, `{"exp":%d}`, time.Now().Add(time.Hour).Unix()))
	reply("POST /api/v3/actions/runner-registration", http.StatusOK, text(fmt.Sprintf(`{"url":%q,"token":"eyJhbGciOiJIUzI1NiJ9.%s.sig"}`, server.URL, claims)))
	reply("GET /_apis/runtime/runnerscalesets", http.StatusOK, text(`{"count":1,"value":[{"id":1,"runnerGroupId":1,"labels":[{"name":"test"}]}]}`))
	reply("GET /api/v1/scalesets/configs", http.StatusOK, func() string {
		value := "refresh/pool-a/1"
		if reads.Add(1) > 2 {
			value = "refresh/pool-a/2"
			if opened.Load() == 1 && deleted.Load() == 0 && reads.Load() > 4 {
				t.Error("the session was not closed after the refresh value changed")
			}
		} else if deleted.Load() != 0 {
			t.Error("the session was closed without a new refresh value")
		}
		return fmt.Sprintf(`[{"registrationUrl":%q,"name":"test","poolId":"pool-a","maxRunners":1,"appInstallationId":1,"sessionRefresh":%q}]`, server.URL+"/example/project", value)
	})
	reply("GET /api/v1/pools", http.StatusOK, text(`[{"id":"pool-a","maxConcurrency":1}]`))
	reply("GET /api/v1/pools/pool-a/health", http.StatusOK, text(`{"healthy":true,"capacityLimit":1}`))
	reply("GET /api/v1/workers", http.StatusOK, text(`[]`))
	var left atomic.Bool // the listener reported a state other than ready
	mux.HandleFunc("POST /api/v1/scalesets/status", func(w http.ResponseWriter, r *http.Request) {
		var status map[string]string
		_ = json.NewDecoder(r.Body).Decode(&status)
		if opened.Load() == 1 && deleted.Load() == 1 && status["state"] != "ready" {
			left.Store(true)
		}
		if opened.Load() == 2 && status["state"] == "ready" {
			select {
			case <-refreshed:
			default:
				close(refreshed)
			}
		}
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("POST "+sessions, func(w http.ResponseWriter, _ *http.Request) {
		n := opened.Add(1)
		if deleted.Load() != n-1 {
			t.Error("a session was opened before the previous one was closed")
		}
		_, _ = fmt.Fprintf(w, `{"sessionId":"%d2af80b5-77bd-432f-aec9-868f65b3dcd4","messageQueueUrl":%q,"messageQueueAccessToken":"q","statistics":{}}`, n, server.URL+"/queue")
	})
	mux.HandleFunc("GET /queue", func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() })
	mux.HandleFunc("DELETE "+sessions+"/{id}", func(w http.ResponseWriter, _ *http.Request) {
		deleted.Add(1)
		w.WriteHeader(http.StatusNoContent)
	})

	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = runDynamicManager(ctx, config{ControlURL: server.URL, PAT: "test"})
	}()
	select {
	case <-refreshed:
	case <-ctx.Done():
		t.Errorf("no new session: opened=%d deleted=%d", opened.Load(), deleted.Load())
	}
	// The watchdog confirms a refresh by seeing the listener leave ready.
	if !left.Load() {
		t.Error("the listener never reported leaving ready")
	}
	cancel()
	<-done
}
