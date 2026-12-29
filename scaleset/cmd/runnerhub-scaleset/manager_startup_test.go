package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// Pools start one after another. Waiting for the next tick in between left
// the last of many pools without jobs for minutes after every restart.
// Installation 2 never answers, so only its first pool may be started.
func TestReadyPoolPassesItsStartupTurnOn(t *testing.T) {
	t.Setenv("RUNNERHUB_READY_FILE", filepath.Join(t.TempDir(), "ready"))
	t.Setenv("RUNNERHUB_SCALESET_STATE_DIR", t.TempDir())
	ctx, cancel := context.WithTimeout(t.Context(), 40*time.Second)
	defer cancel()
	mux := http.NewServeMux()
	server := httptest.NewServer(mux)
	defer server.Close()
	reply := func(pattern, body string) {
		mux.HandleFunc(pattern, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, body)
		})
	}
	var configs []managedConfig
	for _, key := range []string{"a", "b", "c", "d", "e"} {
		configs = append(configs,
			managedConfig{RegistrationURL: server.URL + "/fast/" + key, Name: "test", PoolID: "fast-" + key, MaxRunners: 1, AppInstallationID: 1},
			managedConfig{RegistrationURL: server.URL + "/slow/" + key, Name: "test", PoolID: "slow-" + key, MaxRunners: 1, AppInstallationID: 2})
	}
	body, err := json.Marshal(configs)
	if err != nil {
		t.Fatal(err)
	}
	reply("GET /api/v1/scalesets/configs", string(body))
	pools := make([]string, len(configs))
	for i, c := range configs {
		pools[i] = fmt.Sprintf(`{"id":%q,"maxConcurrency":1}`, c.PoolID)
	}
	reply("GET /api/v1/pools", "["+strings.Join(pools, ",")+"]")
	reply("GET /api/v1/pools/{id}/health", `{"healthy":true,"capacityLimit":1}`)
	reply("GET /api/v1/workers", `[]`)
	mux.HandleFunc("POST /api/v3/repos/{owner}/{repo}/actions/runners/registration-token", func(w http.ResponseWriter, r *http.Request) {
		if r.PathValue("owner") == "slow" {
			<-r.Context().Done()
			return
		}
		w.WriteHeader(http.StatusCreated)
		_, _ = fmt.Fprint(w, `{"token":"registration"}`)
	})
	claims := base64.RawURLEncoding.EncodeToString(fmt.Appendf(nil, `{"exp":%d}`, time.Now().Add(time.Hour).Unix()))
	reply("POST /api/v3/actions/runner-registration", fmt.Sprintf(`{"url":%q,"token":"eyJhbGciOiJIUzI1NiJ9.%s.sig"}`, server.URL, claims))
	reply("GET /_apis/runtime/runnerscalesets", `{"count":1,"value":[{"id":1,"runnerGroupId":1,"labels":[{"name":"test"}]}]}`)
	reply("POST /_apis/runtime/runnerscalesets/1/sessions", fmt.Sprintf(`{"sessionId":"1d2af80b-77bd-432f-aec9-868f65b3dcd4","messageQueueUrl":%q,"messageQueueAccessToken":"q","statistics":{}}`, server.URL+"/queue"))
	mux.HandleFunc("GET /queue", func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() })
	mux.HandleFunc("DELETE /_apis/runtime/runnerscalesets/1/sessions/{id}", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
	statuses := make(chan scaleSetStatusReport, 1000)
	mux.HandleFunc("POST /api/v1/scalesets/status", func(w http.ResponseWriter, r *http.Request) {
		var status scaleSetStatusReport
		if err := json.NewDecoder(r.Body).Decode(&status); err != nil {
			t.Error(err)
		}
		statuses <- status
		w.WriteHeader(http.StatusNoContent)
	})

	begin := time.Now()
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = runDynamicManager(ctx, config{ControlURL: server.URL, PAT: "test"})
	}()
	ready, slow := map[string]bool{}, map[string]bool{}
	for len(ready) < 5 && ctx.Err() == nil {
		select {
		case status := <-statuses:
			if status.State == "ready" {
				ready[status.PoolID] = true
			}
			if status.State == "starting" && strings.HasPrefix(status.PoolID, "slow-") {
				slow[status.PoolID] = true
			}
		case <-ctx.Done():
		}
	}
	// A tick every 10 seconds alone would need 40.
	ticks := int(time.Since(begin) / (10 * time.Second))
	if len(ready) != 5 || ticks > 1 {
		t.Errorf("ready after %s: %v", time.Since(begin), ready)
	}
	if len(slow) > ticks+1 {
		t.Errorf("a ready pool also started pools of another installation: %v", slow)
	}
	cancel()
	<-done
}

// A listener is ready before its first poll. If every poll fails, each pool
// must get one try and then wait for the ticks, not restart in bursts.
func TestPoolsThatConnectAndFailDoNotRestartInBursts(t *testing.T) {
	desired := map[string]managedConfig{}
	for _, key := range []string{"a", "b", "c", "d"} {
		desired[key] = managedConfig{PoolID: key, AppInstallationID: 1}
	}
	desired["x"] = managedConfig{PoolID: "x", AppInstallationID: 2}
	last := map[int64]string{1: "b"}
	retries := map[string]listenerRetryState{}
	for _, step := range []struct {
		failed string
		turnOf int64
		want   []string
	}{
		{"", 1, []string{"c", "d", "a", "b"}},
		{"c", 1, []string{"d", "a", "b"}},
		{"d", 2, []string{"x"}},
		{"a", 1, []string{"b"}},
		{"b", 1, nil},
		{"", 0, []string{"c", "d", "x", "a", "b"}},
	} {
		if step.failed != "" {
			retries[step.failed] = listenerRetryState{attempt: 1}
		}
		if got := startCandidates(desired, last, retries, step.turnOf); !slices.Equal(got, step.want) {
			t.Errorf("after %q failed, turn of %d: %v, want %v", step.failed, step.turnOf, got, step.want)
		}
	}
}
