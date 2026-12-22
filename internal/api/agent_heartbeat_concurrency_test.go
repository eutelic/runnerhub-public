package api

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/agent"
	"github.com/eutelic/runnerhub/internal/agenthub"
	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/provider"
	"github.com/eutelic/runnerhub/internal/reconcile"
	"github.com/eutelic/runnerhub/internal/store"
)

type slowCreateE2EProvider struct {
	createStarted chan struct{}
	unblockCreate chan struct{}
	mu            sync.Mutex
	order         []string
}

func (p *slowCreateE2EProvider) Capabilities(context.Context) (provider.Capabilities, error) {
	return provider.Capabilities{
		Provider:       "docker",
		OS:             runtime.GOOS,
		Architecture:   runtime.GOARCH,
		Capacity:       core.Resources{CPUMillis: 4000, MemoryBytes: 8 << 30},
		IsolationModes: []core.IsolationMode{core.IsolationContainerTrusted},
	}, nil
}

func (p *slowCreateE2EProvider) Validate(context.Context, provider.WorkerSpec) error { return nil }

func (p *slowCreateE2EProvider) Create(ctx context.Context, spec provider.WorkerSpec) (provider.WorkerHandle, error) {
	p.mu.Lock()
	p.order = append(p.order, "create:"+spec.WorkerID)
	p.mu.Unlock()
	select {
	case p.createStarted <- struct{}{}:
	default:
	}
	select {
	case <-p.unblockCreate:
	case <-ctx.Done():
		return provider.WorkerHandle{}, ctx.Err()
	}
	return provider.WorkerHandle{ProviderID: "cid-" + spec.WorkerID, HostID: "host"}, nil
}

func (p *slowCreateE2EProvider) Inspect(_ context.Context, h provider.WorkerHandle) (provider.WorkerState, error) {
	p.mu.Lock()
	p.order = append(p.order, "inspect:"+h.ProviderID)
	p.mu.Unlock()
	return provider.WorkerState{State: core.WorkerReady, SafeDetail: "running"}, nil
}

func (p *slowCreateE2EProvider) Stop(context.Context, provider.WorkerHandle) error   { return nil }
func (p *slowCreateE2EProvider) Delete(context.Context, provider.WorkerHandle) error { return nil }

func TestHostStaysOnlineDuringSlowCreateAndCreateBeatsInspects(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	st, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	const enrollSecret = "0123456789abcdef"
	hub, err := agenthub.New(st, enrollSecret, "0123456789abcdef0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	svc := &Service{Store: st, Hub: hub}
	hub.SetResultHandler(svc.HandleAgentResult)
	srv := httptest.NewServer(svc.Handler())
	defer srv.Close()

	enrolled, err := hub.Enroll(ctx, enrollSecret, agent.EnrollRequest{
		Name: "slow-host", Provider: "docker",
		Capabilities: provider.Capabilities{Provider: "docker", OS: runtime.GOOS, Architecture: runtime.GOARCH},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Enqueue several inspects BEFORE the create command.
	for i := 1; i <= 5; i++ {
		wid := "live-w-" + string(rune('0'+i))
		wk := core.Worker{
			ID: wid, HostID: enrolled.HostID, ProviderID: "docker",
			ProviderHandle: "handle-" + wid, State: core.WorkerBusy,
		}
		if err := st.UpsertWorker(ctx, wk); err != nil {
			t.Fatal(err)
		}
		h := provider.WorkerHandle{ProviderID: wk.ProviderHandle, HostID: enrolled.HostID}
		if err := hub.Enqueue(enrolled.HostID, agent.Command{
			Type: agent.CommandInspect, WorkerID: wid, Provider: "docker", Handle: &h,
			CreatedAt: time.Now().UTC().Add(-time.Minute),
		}); err != nil {
			t.Fatal(err)
		}
	}

	now := time.Now().UTC()
	createWorker := core.Worker{
		ID: "new-worker", HostID: enrolled.HostID, ProviderID: "docker", State: core.WorkerProvisioning,
		CreatedAt: now, UpdatedAt: now,
	}
	if err := hub.EnqueueWorkerCreate(ctx, createWorker, provider.WorkerSpec{WorkerID: createWorker.ID}); err != nil {
		t.Fatal(err)
	}

	credFile := filepath.Join(t.TempDir(), "cred.json")
	credBytes, err := json.Marshal(map[string]string{"hostId": enrolled.HostID, "token": enrolled.AgentToken})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(credFile, credBytes, 0o600); err != nil {
		t.Fatal(err)
	}

	prov := &slowCreateE2EProvider{
		createStarted: make(chan struct{}, 1),
		unblockCreate: make(chan struct{}),
	}
	client, err := agent.NewClient(agent.ClientConfig{
		ControlPlaneURL: srv.URL,
		CredentialFile:  credFile,
		Name:            "slow-host",
		Provider:        "docker",
		HTTPClient:      srv.Client(),
		PollInterval:    25 * time.Millisecond,
	}, map[string]provider.Provider{"docker": prov})
	if err != nil {
		t.Fatal(err)
	}

	done := make(chan error, 1)
	go func() { done <- client.Run(ctx) }()
	defer func() {
		cancel()
		<-done
	}()

	select {
	case <-prov.createStarted:
	case <-ctx.Done():
		t.Fatal("create never started")
	}

	// Block Create for > 3x HostStaleAfter while Reconciler.Once checks staleness.
	// Generous bounds: CI runners are often CPU-starved, and a scheduling
	// pause longer than staleAfter would look like a flap.
	const staleAfter = 2 * time.Second
	rec := &reconcile.Reconciler{
		Store:          st,
		Hub:            hub,
		HostStaleAfter: staleAfter,
	}
	deadline := time.Now().Add(3*staleAfter + 200*time.Millisecond)
	for time.Now().Before(deadline) {
		if err := rec.Once(ctx); err != nil {
			t.Fatal(err)
		}
		host, err := st.GetHost(ctx, enrolled.HostID)
		if err != nil {
			t.Fatal(err)
		}
		if host.State != core.HostOnline {
			t.Fatalf("host flapped to %s while create was blocked (lastSeen=%s)", host.State, host.LastSeenAt)
		}
		time.Sleep(100 * time.Millisecond)
	}

	// Inspects for other live workers should also have progressed while create blocked.
	prov.mu.Lock()
	inspectsDuringCreate := 0
	for _, op := range prov.order {
		if len(op) >= 8 && op[:8] == "inspect:" {
			inspectsDuringCreate++
		}
	}
	prov.mu.Unlock()
	if inspectsDuringCreate == 0 {
		t.Fatalf("expected concurrent inspects while create blocked, order=%v", prov.order)
	}

	close(prov.unblockCreate)

	waitDone := time.Now().Add(3 * time.Second)
	for time.Now().Before(waitDone) {
		wk, err := st.GetWorker(ctx, createWorker.ID)
		if err != nil {
			t.Fatal(err)
		}
		if wk.State == core.WorkerRegistering && wk.ProviderHandle == "cid-new-worker" {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	wk, err := st.GetWorker(ctx, createWorker.ID)
	if err != nil {
		t.Fatal(err)
	}
	if wk.State != core.WorkerRegistering || wk.ProviderHandle != "cid-new-worker" {
		t.Fatalf("create did not complete cleanly: %+v", wk)
	}
}

func TestConcurrentPollReservesMutationSlotWhenOnlyInspectsAreReady(t *testing.T) {
	f := newInspectFailureFixture(t, core.WorkerReady)
	for _, id := range []string{"one", "two", "three"} {
		if err := f.hub.Enqueue(f.worker.HostID, agent.Command{Type: agent.CommandInspect, WorkerID: id}); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		query string
		want  int
	}{
		{"?limit=2", 1}, // One free inspect slot plus one mutation slot.
		{"?limit=1", 0}, // All inspect slots occupied.
		{"?limit=1&inspect_only=1", 1},
		{"", 1}, // Legacy polling has one slot for either command type.
	} {
		req := httptest.NewRequest("GET", "/api/v1/agent/commands"+tc.query, nil)
		got := f.hub.NextWithOptions(f.worker.HostID, commandPollOptions(req))
		if len(got) != tc.want {
			t.Fatalf("query %q leased %d inspects, want %d", tc.query, len(got), tc.want)
		}
	}
}
