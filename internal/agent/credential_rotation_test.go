package agent

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/eutelic/runnerhub/internal/provider"
)

// rotatingServer answers heartbeats like the control plane: the presented
// bearer must be one of the accepted tokens, and every heartbeat is answered
// with nextToken in the rotation header.
type rotatingServer struct {
	mu        sync.Mutex
	accepted  map[string]bool
	nextToken string
	seen      []string
}

func (s *rotatingServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	tok := r.Header.Get("Authorization")[len("Bearer "):]
	s.seen = append(s.seen, tok)
	if !s.accepted[tok] {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if s.nextToken != "" {
		w.Header().Set("X-RunnerHub-Agent-Token", s.nextToken)
	}
	w.WriteHeader(http.StatusNoContent)
}

func newRotationClient(t *testing.T, url, credDir string) (*Client, string) {
	t.Helper()
	path := filepath.Join(credDir, "cred.json")
	if err := writeCredential(path, storedCredential{HostID: "host-1", Token: "token-1"}); err != nil {
		t.Fatal(err)
	}
	c, err := NewClient(ClientConfig{ControlPlaneURL: url, AllowInsecureHTTP: true, CredentialFile: path, Name: "lab", Provider: "docker"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	return c, path
}

func TestRefreshedCredentialIsPersisted(t *testing.T) {
	srv := &rotatingServer{accepted: map[string]bool{"token-1": true}, nextToken: "token-2"}
	ts := httptest.NewServer(srv)
	defer ts.Close()
	c, path := newRotationClient(t, ts.URL, t.TempDir())
	if err := c.do(context.Background(), http.MethodPost, "/api/v1/agent/heartbeat", nil, nil, c.token); err != nil {
		t.Fatal(err)
	}
	got, err := loadCredential(path)
	if err != nil || got.Token != "token-2" || c.token != "token-2" || c.credentialUnsaved {
		t.Fatalf("stored=%+v err=%v memory=%q unsaved=%v", got, err, c.token, c.credentialUnsaved)
	}
}

func TestPersistFailureKeepsNewTokenAndRetries(t *testing.T) {
	srv := &rotatingServer{accepted: map[string]bool{"token-1": true, "token-2": true}, nextToken: "token-2"}
	ts := httptest.NewServer(srv)
	defer ts.Close()
	dir := t.TempDir()
	c, path := newRotationClient(t, ts.URL, dir)

	// Replace the credential file with a non-empty directory so the atomic
	// rename in writeCredential fails regardless of platform or user.
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(path, "blocker"), 0o700); err != nil {
		t.Fatal(err)
	}

	if err := c.do(context.Background(), http.MethodPost, "/api/v1/agent/heartbeat", nil, nil, c.token); err != nil {
		t.Fatalf("a persist failure must not fail the request: %v", err)
	}
	if c.token != "token-2" || !c.credentialUnsaved {
		t.Fatalf("new token must be kept in memory and flagged unsaved: token=%q unsaved=%v", c.token, c.credentialUnsaved)
	}

	// The next request must use the new in-memory token, not revert.
	srv.nextToken = ""
	if err := c.do(context.Background(), http.MethodPost, "/api/v1/agent/heartbeat", nil, nil, c.token); err != nil {
		t.Fatal(err)
	}
	if last := srv.seen[len(srv.seen)-1]; last != "token-2" {
		t.Fatalf("agent reverted to %q after persist failure", last)
	}

	// Once the disk is writable again the retry persists the held token.
	if err := os.RemoveAll(path); err != nil {
		t.Fatal(err)
	}
	c.persistPendingCredential()
	if onDisk, err := loadCredential(path); err != nil || onDisk.Token != "token-2" || c.credentialUnsaved {
		t.Fatalf("retry did not persist: %+v err=%v unsaved=%v", onDisk, err, c.credentialUnsaved)
	}
}

func TestLostRotationResponseDoesNotRevertOrLoseToken(t *testing.T) {
	// The server re-delivers the same token on a retried heartbeat (previous
	// generation within overlap); the agent adopts it and keeps working.
	srv := &rotatingServer{accepted: map[string]bool{"token-1": true, "token-2": true}, nextToken: "token-2"}
	ts := httptest.NewServer(srv)
	defer ts.Close()
	c, path := newRotationClient(t, ts.URL, t.TempDir())
	if err := c.do(context.Background(), http.MethodPost, "/api/v1/agent/heartbeat", nil, nil, c.token); err != nil {
		t.Fatal(err)
	}
	if got, _ := loadCredential(path); got.Token != "token-2" {
		t.Fatalf("stored token=%q", got.Token)
	}
	// Re-delivery of the identical token is a no-op.
	if err := c.do(context.Background(), http.MethodPost, "/api/v1/agent/heartbeat", nil, nil, c.token); err != nil {
		t.Fatal(err)
	}
	if c.token != "token-2" || c.credentialUnsaved {
		t.Fatalf("token=%q unsaved=%v", c.token, c.credentialUnsaved)
	}
}

type capsOnlyProvider struct{ provider.Provider }

func (capsOnlyProvider) Capabilities(context.Context) (provider.Capabilities, error) {
	return provider.Capabilities{Provider: "docker"}, nil
}

// A 503 from the control plane (for example while it cannot durably record
// credential use) is retryable: the agent keeps its stored credential, never
// re-enrolls and presents the same token on the next attempt. A 401 stays the
// only status that discards it.
func TestUnavailableControlPlaneKeepsCredentialAndRetries(t *testing.T) {
	var mu sync.Mutex
	var seen []string
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch r.URL.Path {
		case "/api/v1/agent/heartbeat":
			seen = append(seen, r.Header.Get("Authorization"))
			if len(seen) == 1 {
				w.Header().Set("Retry-After", "5")
				http.Error(w, "agent authentication temporarily unavailable; retry", http.StatusServiceUnavailable)
				return
			}
			w.WriteHeader(http.StatusNoContent)
		case "/api/v1/agent/commands":
			w.Write([]byte("[]"))
			cancel()
		default:
			t.Errorf("unexpected request %s: a 503 must not trigger re-enrollment", r.URL.Path)
			http.Error(w, "unexpected", http.StatusInternalServerError)
		}
	}))
	defer ts.Close()

	c, path := newRotationClient(t, ts.URL, t.TempDir())
	c.cfg.EnrollmentToken = "enroll-secret" // would allow re-enrollment if the credential were cleared
	c.providers = map[string]provider.Provider{"docker": capsOnlyProvider{}}
	if err := c.Run(ctx); err == nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("Run should end by cancellation, got %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(seen) != 2 || seen[0] != "Bearer token-1" || seen[1] != "Bearer token-1" {
		t.Fatalf("agent must retry with the same credential, saw %v", seen)
	}
	if got, err := loadCredential(path); err != nil || got.Token != "token-1" || got.HostID != "host-1" {
		t.Fatalf("stored credential must be untouched: %+v err=%v", got, err)
	}
	if c.hostID != "host-1" || c.token != "token-1" {
		t.Fatalf("in-memory credential was cleared: %q/%q", c.hostID, c.token)
	}
}

// TestConcurrentRotationNeverRevertsOrRaces drives heartbeat-style requests
// from several goroutines while the server rotates and the credential file is
// unwritable. Run with -race: adoption, the unsaved flag and persistence must
// all stay under c.mu, and the newest token must win.
func TestConcurrentRotationNeverRevertsOrRaces(t *testing.T) {
	srv := &rotatingServer{accepted: map[string]bool{"token-1": true, "token-2": true}, nextToken: "token-2"}
	ts := httptest.NewServer(srv)
	defer ts.Close()
	c, path := newRotationClient(t, ts.URL, t.TempDir())
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(path, "blocker"), 0o700); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, tok := c.credentials()
			_ = c.do(context.Background(), http.MethodPost, "/api/v1/agent/heartbeat", nil, nil, tok)
			c.persistPendingCredential()
		}()
	}
	wg.Wait()
	if _, tok := c.credentials(); tok != "token-2" {
		t.Fatalf("token=%q, want token-2", tok)
	}
	c.mu.Lock()
	unsaved := c.credentialUnsaved
	c.mu.Unlock()
	if !unsaved {
		t.Fatal("persist failure must leave the credential flagged unsaved")
	}
	c.clearCredentials()
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.credentialUnsaved {
		t.Fatal("clearCredentials must clear the unsaved flag")
	}
}
