package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/provider"
)

func TestControlPlaneURLRequiresProtectedTransport(t *testing.T) {
	base := ClientConfig{EnrollmentToken: "1234567890123456", Name: "host", Provider: "docker"}
	base.ControlPlaneURL = "http://10.0.0.5:8080"
	if _, err := NewClient(base, nil); err == nil || !strings.Contains(err.Error(), "RUNNERHUB_ALLOW_INSECURE_HTTP=true") {
		t.Fatalf("remote plaintext control plane: err=%v", err)
	}
	base.AllowInsecureHTTP = true
	if _, err := NewClient(base, nil); err != nil {
		t.Fatalf("explicit protected-network override rejected: %v", err)
	}
	base.AllowInsecureHTTP = false
	base.ControlPlaneURL = "http://127.0.0.1:8080"
	if _, err := NewClient(base, nil); err != nil {
		t.Fatalf("loopback http rejected: %v", err)
	}
	base.ControlPlaneURL = "https://runnerhub.example.com"
	if _, err := NewClient(base, nil); err != nil {
		t.Fatalf("https rejected: %v", err)
	}
}

type blockingTestProvider struct {
	createStarted chan string
	unblockCreate chan struct{}
	createDone    atomic.Bool
	mu            sync.Mutex
	events        []string
	activeByW     map[string]int
	concurrentW   bool
}

func newBlockingTestProvider() *blockingTestProvider {
	return &blockingTestProvider{
		createStarted: make(chan string, 8),
		unblockCreate: make(chan struct{}),
		activeByW:     make(map[string]int),
	}
}

func (p *blockingTestProvider) Capabilities(context.Context) (provider.Capabilities, error) {
	return provider.Capabilities{Provider: "process", OS: runtime.GOOS, Architecture: runtime.GOARCH}, nil
}

func (p *blockingTestProvider) Validate(context.Context, provider.WorkerSpec) error { return nil }

func (p *blockingTestProvider) enterWorker(workerID string) {
	p.mu.Lock()
	p.activeByW[workerID]++
	if p.activeByW[workerID] > 1 {
		p.concurrentW = true
	}
	p.mu.Unlock()
}

func (p *blockingTestProvider) exitWorker(workerID string) {
	p.mu.Lock()
	p.activeByW[workerID]--
	p.mu.Unlock()
}

func (p *blockingTestProvider) record(ev string) {
	p.mu.Lock()
	p.events = append(p.events, ev)
	p.mu.Unlock()
}

func (p *blockingTestProvider) Create(ctx context.Context, spec provider.WorkerSpec) (provider.WorkerHandle, error) {
	p.enterWorker(spec.WorkerID)
	defer p.exitWorker(spec.WorkerID)
	p.record("create-start:" + spec.WorkerID)
	select {
	case p.createStarted <- spec.WorkerID:
	default:
	}
	select {
	case <-p.unblockCreate:
	case <-ctx.Done():
		return provider.WorkerHandle{}, ctx.Err()
	}
	p.createDone.Store(true)
	p.record("create-done:" + spec.WorkerID)
	return provider.WorkerHandle{ProviderID: "handle-" + spec.WorkerID, HostID: "host-1"}, nil
}

func (p *blockingTestProvider) Inspect(_ context.Context, h provider.WorkerHandle) (provider.WorkerState, error) {
	p.enterWorker(h.ProviderID)
	defer p.exitWorker(h.ProviderID)
	p.record("inspect:" + h.ProviderID)
	return provider.WorkerState{State: core.WorkerReady, SafeDetail: "ok"}, nil
}

func (p *blockingTestProvider) Stop(context.Context, provider.WorkerHandle) error { return nil }

func (p *blockingTestProvider) Delete(_ context.Context, h provider.WorkerHandle) error {
	p.enterWorker(h.ProviderID)
	defer p.exitWorker(h.ProviderID)
	p.record("delete:" + h.ProviderID)
	return nil
}

func TestRunHeartbeatsAndRotatesTokensWhileCreateBlocks(t *testing.T) {
	prov := newBlockingTestProvider()
	var mu sync.Mutex
	tokenGen := 1
	currentToken := "token-1"
	prevToken := ""
	heartbeats := 0
	var results []CommandResult
	createSent := false
	hbSeenDuringCreate := make(chan struct{}, 1)
	resultConfirmed := make(chan struct{}, 1)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		mu.Lock()
		defer mu.Unlock()
		if auth != "Bearer "+currentToken && (prevToken == "" || auth != "Bearer "+prevToken) {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/api/v1/agent/heartbeat":
			heartbeats++
			// After the result, stop rotating and wait for the client to
			// acknowledge the last rotation before canceling its session.
			if len(results) > 0 && auth == "Bearer "+currentToken {
				select {
				case resultConfirmed <- struct{}{}:
				default:
				}
			} else if auth == "Bearer "+currentToken {
				prevToken = currentToken
				tokenGen++
				currentToken = fmt.Sprintf("token-%d", tokenGen)
				w.Header().Set("X-RunnerHub-Agent-Token", currentToken)
			}
			if createSent && !prov.createDone.Load() && heartbeats >= 5 {
				select {
				case hbSeenDuringCreate <- struct{}{}:
				default:
				}
			}
			w.Header().Set(CommandConcurrencyHeader, "1")
			w.WriteHeader(http.StatusNoContent)
		case "/api/v1/agent/commands":
			if !createSent {
				createSent = true
				_ = json.NewEncoder(w).Encode([]Command{{
					ID: "cmd-create-1", Type: CommandCreate, WorkerID: "w1", Provider: "process",
					Spec: &provider.WorkerSpec{WorkerID: "w1"},
				}})
				return
			}
			_ = json.NewEncoder(w).Encode([]Command{})
		case "/api/v1/agent/results":
			var res CommandResult
			if err := json.NewDecoder(r.Body).Decode(&res); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			results = append(results, res)
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	credPath := filepath.Join(t.TempDir(), "cred.json")
	if err := writeCredential(credPath, storedCredential{HostID: "host-1", Token: "token-1"}); err != nil {
		t.Fatal(err)
	}
	c, err := NewClient(ClientConfig{
		ControlPlaneURL: srv.URL,
		CredentialFile:  credPath,
		Name:            "test-host",
		Provider:        "process",
		HTTPClient:      srv.Client(),
		PollInterval:    20 * time.Millisecond,
	}, map[string]provider.Provider{"process": prov})
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- c.Run(ctx) }()

	select {
	case <-prov.createStarted:
	case <-ctx.Done():
		t.Fatal("create never started")
	}
	select {
	case <-hbSeenDuringCreate:
	case <-ctx.Done():
		t.Fatal("heartbeats stalled while create blocked")
	}
	close(prov.unblockCreate)

	select {
	case <-resultConfirmed:
	case <-ctx.Done():
		t.Fatal("waiting for result and heartbeat with the final token")
	}
	cancel()
	<-done

	mu.Lock()
	defer mu.Unlock()
	if len(results) != 1 || !results[0].OK || results[0].CommandID != "cmd-create-1" {
		t.Fatalf("unexpected results: %+v", results)
	}
	if heartbeats < 5 {
		t.Fatalf("expected >= 5 heartbeats during blocked create, got %d", heartbeats)
	}
	cred, err := loadCredential(credPath)
	if err != nil || cred.Token != currentToken {
		t.Fatalf("persisted token=%q err=%v, want %q", cred.Token, err, currentToken)
	}
}

func TestRunInspectsConcurrentlyWithSlowCreateAndOrdersPerWorker(t *testing.T) {
	prov := newBlockingTestProvider()
	var mu sync.Mutex
	pollNum := 0
	var inspectResults []string
	var createResults []string
	var deleteResults []string
	sawInspectOnly := false

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch r.URL.Path {
		case "/api/v1/agent/heartbeat":
			w.Header().Set(CommandConcurrencyHeader, "1")
			w.WriteHeader(http.StatusNoContent)
		case "/api/v1/agent/commands":
			pollNum++
			inspectOnly := r.URL.Query().Get("inspect_only") == "1"
			if inspectOnly {
				sawInspectOnly = true
			}
			switch pollNum {
			case 1:
				_ = json.NewEncoder(w).Encode([]Command{
					{ID: "c1", Type: CommandCreate, WorkerID: "w1", Provider: "process", Spec: &provider.WorkerSpec{WorkerID: "w1"}},
					{ID: "i2", Type: CommandInspect, WorkerID: "w2", Provider: "process", Handle: &provider.WorkerHandle{ProviderID: "w2"}},
					{ID: "i3", Type: CommandInspect, WorkerID: "w3", Provider: "process", Handle: &provider.WorkerHandle{ProviderID: "w3"}},
				})
			case 2:
				if inspectOnly {
					_ = json.NewEncoder(w).Encode([]Command{
						{ID: "i4", Type: CommandInspect, WorkerID: "w4", Provider: "process", Handle: &provider.WorkerHandle{ProviderID: "w4"}},
					})
					return
				}
				_ = json.NewEncoder(w).Encode([]Command{})
			default:
				_ = json.NewEncoder(w).Encode([]Command{})
			}
		case "/api/v1/agent/results":
			var res CommandResult
			if err := json.NewDecoder(r.Body).Decode(&res); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			switch res.CommandID {
			case "c1":
				createResults = append(createResults, res.CommandID)
			case "d1":
				deleteResults = append(deleteResults, res.CommandID)
			default:
				inspectResults = append(inspectResults, res.CommandID)
			}
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	c := &Client{
		cfg:       ClientConfig{ControlPlaneURL: srv.URL, Provider: "process", PollInterval: 20 * time.Millisecond},
		http:      srv.Client(),
		providers: map[string]provider.Provider{"process": prov},
		hostID:    "host-1",
		token:     "tok",
		poll:      20 * time.Millisecond,
	}

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- c.Run(ctx) }()

	<-prov.createStarted
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		gotInspects := len(inspectResults)
		gotInspectOnly := sawInspectOnly
		mu.Unlock()
		if gotInspects == 3 && gotInspectOnly {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	mu.Lock()
	if len(inspectResults) != 3 || !sawInspectOnly {
		mu.Unlock()
		t.Fatalf("inspects did not complete during slow create: inspects=%v sawInspectOnly=%t", inspectResults, sawInspectOnly)
	}
	if len(createResults) != 0 || prov.createDone.Load() {
		mu.Unlock()
		t.Fatal("create finished unexpectedly early")
	}
	mu.Unlock()

	close(prov.unblockCreate)
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		n := len(createResults)
		mu.Unlock()
		if n == 1 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	<-done

	// Verify strict per-worker ordering even when create and delete for the same
	// worker arrive in one batch without a CredentialFile lock.
	prov2 := newBlockingTestProvider()
	close(prov2.unblockCreate)
	c2 := &Client{
		cfg:       ClientConfig{ControlPlaneURL: srv.URL, Provider: "process"},
		http:      srv.Client(),
		providers: map[string]provider.Provider{"process": prov2},
		hostID:    "host-1",
		token:     "tok",
	}
	tracker := newCommandTracker()
	var wg sync.WaitGroup
	batch := []Command{
		{ID: "c1", Type: CommandCreate, WorkerID: "same-w", Provider: "process", Spec: &provider.WorkerSpec{WorkerID: "same-w"}},
		{ID: "d1", Type: CommandDelete, WorkerID: "same-w", Provider: "process", Handle: &provider.WorkerHandle{ProviderID: "same-w"}},
	}
	for _, cmd := range batch {
		prev, rel := c2.reserveWorkerTurn(cmd.WorkerID)
		tracker.start(cmd.Type)
		wg.Add(1)
		go c2.executeLeasedCommand(t.Context(), prov2, cmd, prev, rel, tracker, &wg, func(error) {})
	}
	wg.Wait()

	prov2.mu.Lock()
	defer prov2.mu.Unlock()
	if prov2.concurrentW {
		t.Fatal("delete ran concurrently with create for the same worker")
	}
	if len(prov2.events) != 3 || prov2.events[0] != "create-start:same-w" || prov2.events[1] != "create-done:same-w" || prov2.events[2] != "delete:same-w" {
		t.Fatalf("unexpected per-worker event order: %v", prov2.events)
	}
	_ = deleteResults
}

func TestRunBackwardCompatibleWithOldController(t *testing.T) {
	prov := newBlockingTestProvider()
	var mu sync.Mutex
	heartbeats := 0
	polls := 0
	var results []string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch r.URL.Path {
		case "/api/v1/agent/heartbeat":
			heartbeats++
			// Omit CommandConcurrencyHeader to simulate an older control plane.
			w.WriteHeader(http.StatusNoContent)
		case "/api/v1/agent/commands":
			if r.URL.Query().Get("limit") != "" || r.URL.Query().Get("inspect_only") != "" {
				t.Errorf("old control plane received concurrency query params: %s", r.URL.RawQuery)
			}
			polls++
			if polls == 1 {
				_ = json.NewEncoder(w).Encode([]Command{{
					ID: "c-old", Type: CommandCreate, WorkerID: "w1", Provider: "process",
					Spec: &provider.WorkerSpec{WorkerID: "w1"},
				}})
				return
			}
			_ = json.NewEncoder(w).Encode([]Command{})
		case "/api/v1/agent/results":
			var res CommandResult
			_ = json.NewDecoder(r.Body).Decode(&res)
			results = append(results, res.CommandID)
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	c := &Client{
		cfg:       ClientConfig{ControlPlaneURL: srv.URL, Provider: "process", PollInterval: 20 * time.Millisecond},
		http:      srv.Client(),
		providers: map[string]provider.Provider{"process": prov},
		hostID:    "host-1",
		token:     "tok",
		poll:      20 * time.Millisecond,
	}

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- c.Run(ctx) }()

	<-prov.createStarted
	time.Sleep(120 * time.Millisecond)

	mu.Lock()
	hbDuringCreate := heartbeats
	pollsDuringCreate := polls
	mu.Unlock()
	if hbDuringCreate < 3 {
		t.Fatalf("expected heartbeats against old control plane during create, got %d", hbDuringCreate)
	}
	if pollsDuringCreate != 1 {
		t.Fatalf("expected no overlapping command polls against old control plane while create runs, got %d", pollsDuringCreate)
	}

	close(prov.unblockCreate)
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		n := len(results)
		mu.Unlock()
		if n == 1 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	<-done

	mu.Lock()
	defer mu.Unlock()
	if len(results) != 1 || results[0] != "c-old" {
		t.Fatalf("unexpected results: %v", results)
	}
}

func TestRunStopsCleanlyOnHeartbeat401(t *testing.T) {
	prov := newBlockingTestProvider()
	var rejectedDuringCreate atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/agent/heartbeat":
			select {
			case <-prov.createStarted:
				rejectedDuringCreate.Store(true)
				http.Error(w, "unauthorized", http.StatusUnauthorized)
			default:
				w.WriteHeader(http.StatusNoContent)
			}
		case "/api/v1/agent/commands":
			_ = json.NewEncoder(w).Encode([]Command{{
				ID: "create", Type: CommandCreate, WorkerID: "w1",
				Spec: &provider.WorkerSpec{WorkerID: "w1"},
			}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	c := &Client{
		cfg:       ClientConfig{ControlPlaneURL: srv.URL, Provider: "process", PollInterval: 15 * time.Millisecond},
		http:      srv.Client(),
		providers: map[string]provider.Provider{"process": prov},
		hostID:    "host-1",
		token:     "tok",
		poll:      15 * time.Millisecond,
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	err := c.Run(ctx)
	if !rejectedDuringCreate.Load() || prov.createDone.Load() {
		t.Fatal("expected heartbeat rejection to interrupt the blocked create")
	}
	if err == nil || ctx.Err() != nil {
		t.Fatalf("expected 401 rejection error, got err=%v ctx=%v", err, ctx.Err())
	}
}
