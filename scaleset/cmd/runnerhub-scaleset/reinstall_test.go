package main

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

// The App is uninstalled while a listener owns a message session, then
// installed again under a new ID. The old session must be deleted with the new
// installation's credentials before the replacement session is opened.
func TestManagerReplacesListenerAfterAppReinstall(t *testing.T) {
	t.Setenv("RUNNERHUB_READY_FILE", filepath.Join(t.TempDir(), "ready"))
	t.Setenv("RUNNERHUB_SCALESET_STATE_DIR", t.TempDir())
	ctx, cancel := context.WithTimeout(t.Context(), 55*time.Second)
	defer cancel()
	const (
		scaleSets = "/_apis/runtime/runnerscalesets"
		sessions  = scaleSets + "/1/sessions"
		oldID     = "12af80b5-77bd-432f-aec9-868f65b3dcd4"
		newID     = "c2af80b5-77bd-432f-aec9-868f65b3dcd4"
	)
	var configured, opened, oldDenied atomic.Int64
	var uninstalled, oldDeleted atomic.Bool
	configured.Store(1)
	replaced := make(chan struct{})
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

	mux.HandleFunc("POST /api/v3/app/installations/{id}/access_tokens", func(w http.ResponseWriter, r *http.Request) {
		if uninstalled.Load() && r.PathValue("id") == "1" {
			if oldDenied.Add(1) == 1 {
				configured.Store(2) // The control plane recovered the new ID.
			}
			http.Error(w, "{}", http.StatusNotFound)
			return
		}
		w.WriteHeader(http.StatusCreated)
		_, _ = fmt.Fprintf(w, `{"token":"app-%s","expires_at":"2099-01-01T00:00:00Z"}`, r.PathValue("id"))
	})
	reply("POST /api/v3/repos/example/project/actions/runners/registration-token", http.StatusCreated, text(`{"token":"registration"}`))
	// The SDK treats a token this close to expiry as expired, so every
	// operation needs fresh installation credentials.
	reply("POST /api/v3/actions/runner-registration", http.StatusOK, func() string {
		claims := fmt.Sprintf(`{"exp":%d}`, time.Now().Add(30*time.Second).Unix())
		return fmt.Sprintf(`{"url":%q,"token":%q}`, server.URL, "eyJhbGciOiJIUzI1NiJ9."+base64.RawURLEncoding.EncodeToString([]byte(claims))+".sig")
	})
	reply("GET "+scaleSets, http.StatusOK, text(`{"count":1,"value":[{"id":1,"runnerGroupId":1,"labels":[{"name":"test"}]}]}`))
	reply("GET /api/v1/scalesets/configs", http.StatusOK, func() string {
		return fmt.Sprintf(`[{"registrationUrl":%q,"name":"test","poolId":"pool-a","maxRunners":1,"appInstallationId":%d}]`, server.URL+"/example/project", configured.Load())
	})
	reply("GET /api/v1/pools", http.StatusOK, text(`[{"id":"pool-a","maxConcurrency":1}]`))
	reply("GET /api/v1/pools/pool-a/health", http.StatusOK, text(`{"healthy":true,"capacityLimit":1}`))
	reply("GET /api/v1/workers", http.StatusOK, text(`[]`))
	mux.HandleFunc("POST /api/v1/scalesets/status", func(w http.ResponseWriter, r *http.Request) {
		var status map[string]string
		_ = json.NewDecoder(r.Body).Decode(&status)
		if status["state"] == "ready" && opened.Load() == 2 {
			select {
			case <-replaced:
			default:
				close(replaced)
			}
		}
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("POST "+sessions, func(w http.ResponseWriter, _ *http.Request) {
		id, queue := oldID, "/old"
		if opened.Add(1) > 1 {
			id, queue = newID, "/new"
			if !oldDeleted.Load() {
				t.Error("replacement session opened before the old one was deleted")
			}
		}
		_, _ = fmt.Fprintf(w, `{"sessionId":%q,"messageQueueUrl":%q,"messageQueueAccessToken":"q","statistics":{}}`, id, server.URL+queue)
	})
	mux.HandleFunc("GET /old", func(w http.ResponseWriter, _ *http.Request) {
		uninstalled.Store(true)
		http.Error(w, "gone", http.StatusNotFound)
	})
	mux.HandleFunc("GET /new", func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() })
	mux.HandleFunc("DELETE "+sessions+"/{id}", func(w http.ResponseWriter, r *http.Request) {
		if r.PathValue("id") == oldID {
			oldDeleted.Store(true)
		}
		w.WriteHeader(http.StatusNoContent)
	})

	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = runDynamicManager(ctx, config{ControlURL: server.URL, AppClientID: "client", AppPrivateKey: string(keyPEM)})
	}()
	select {
	case <-replaced:
	case <-ctx.Done():
		t.Errorf("listener stayed on the old installation: opened=%d denied=%d deleted=%t", opened.Load(), oldDenied.Load(), oldDeleted.Load())
	}
	if oldDenied.Load() == 0 {
		t.Error("the old installation was never refused, so the test proved nothing")
	}
	cancel()
	<-done
}

func TestCleanupTransportRedirectsOnlySessionCloseCredentials(t *testing.T) {
	var got string
	base := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		got = r.URL.Path
		return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
	})
	current := &atomic.Int64{}
	transport := cleanupTransport{base, 1, current}
	closing := context.WithValue(t.Context(), sessionCloseKey{}, &sessionCloseAttempt{})
	const own, moved = "/app/installations/1/access_tokens", "/app/installations/2/access_tokens"
	for _, tc := range []struct {
		ctx        context.Context
		id         int64
		path, want string
	}{
		{closing, 0, own, own},
		{closing, 2, own, moved},
		{t.Context(), 2, own, own},
		{closing, 2, "/_apis/runtime/runnerscalesets/1/sessions/x", "/_apis/runtime/runnerscalesets/1/sessions/x"},
	} {
		current.Store(tc.id)
		req := httptest.NewRequestWithContext(tc.ctx, http.MethodPost, "https://api.github.com"+tc.path, nil)
		if _, err := transport.RoundTrip(req); err != nil || got != tc.want || req.URL.Path != tc.path {
			t.Errorf("%+v sent %q err=%v", tc, got, err)
		}
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
