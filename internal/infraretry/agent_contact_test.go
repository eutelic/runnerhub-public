package infraretry

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/eutelic/runnerhub/internal/agent"
	"github.com/eutelic/runnerhub/internal/agenthub"
	"github.com/eutelic/runnerhub/internal/api"
	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/githubrunner"
	"github.com/eutelic/runnerhub/internal/provider"
	"github.com/eutelic/runnerhub/internal/reconcile"
	"github.com/eutelic/runnerhub/internal/store"
)

// handlerTransport serves requests without a network, which synctest cannot
// wait for.
type handlerTransport struct{ http.Handler }

func (h handlerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, r)
	return rr.Result(), r.Context().Err()
}

// fakeRuntime is a provider whose runtime can fail or hang.
type fakeRuntime struct {
	provider.Provider
	mu   sync.Mutex
	mode string // "", "failing" or "hanging"
}

func (p *fakeRuntime) set(mode string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.mode = mode
}

func (p *fakeRuntime) call(ctx context.Context) error {
	p.mu.Lock()
	mode := p.mode
	p.mu.Unlock()
	switch mode {
	case "failing":
		return errors.New("Cannot connect to the Docker daemon")
	case "hanging":
		<-ctx.Done()
		return ctx.Err()
	}
	return nil
}

func (p *fakeRuntime) Capabilities(ctx context.Context) (provider.Capabilities, error) {
	return provider.Capabilities{Provider: "docker"}, p.call(ctx)
}

func (p *fakeRuntime) Inspect(ctx context.Context, _ provider.WorkerHandle) (provider.WorkerState, error) {
	return provider.WorkerState{State: core.WorkerReady, SafeDetail: "running"}, p.call(ctx)
}

func (p *fakeRuntime) Delete(ctx context.Context, _ provider.WorkerHandle) error { return p.call(ctx) }

// fleet is a control plane and the real agent of one host, which runs worker w1
// with job 11 of run 7. Only the runtime, GitHub, the network and time are fake.
type fleet struct {
	*rig
	runtime   *fakeRuntime
	rec       *reconcile.Reconciler
	stopAgent func()
}

func newFleet(t *testing.T) *fleet {
	t.Helper()
	db, err := store.OpenSQLite(filepath.Join(t.TempDir(), "db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	hub, err := agenthub.New(db, "enrollment-secret", "agent-secret-that-is-at-least-thirty-two-bytes")
	if err != nil {
		t.Fatal(err)
	}
	svc := &api.Service{Store: db, Hub: hub}
	hub.SetResultHandler(svc.HandleAgentResult)

	f := &fleet{runtime: &fakeRuntime{}, rec: &reconcile.Reconciler{Store: db, Hub: hub}}
	client, err := agent.NewClient(agent.ClientConfig{
		ControlPlaneURL: "http://localhost", EnrollmentToken: "enrollment-secret", Name: "h", Provider: "docker",
		HTTPClient: &http.Client{Transport: handlerTransport{svc.Handler()}, Timeout: 30 * time.Second},
	}, map[string]provider.Provider{"docker": f.runtime})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = client.Run(ctx)
	}()
	f.stopAgent = func() {
		cancel()
		<-done
	}
	t.Cleanup(f.stopAgent)
	synctest.Wait()
	hosts, err := db.ListHosts(t.Context())
	if err != nil || len(hosts) != 1 {
		t.Fatalf("enrolled hosts %+v, %v", hosts, err)
	}

	started := time.Now().UTC()
	gh := &fakeAPI{attempt: 1, status: "in_progress", runStarted: started.Add(-time.Minute), jobs: []apiJob{
		{ID: 11, Name: "build", Status: "in_progress", RunnerName: "runner-1", StartedAt: started,
			Steps: []step{{"Set up job", "completed", "success"}, {"make", "in_progress", ""}}},
	}}
	backend, err := githubrunner.NewHTTPBackendWithBaseURL(&http.Client{Transport: handlerTransport{gh}}, &tokens{}, "http://localhost")
	if err != nil {
		t.Fatal(err)
	}
	f.rig = &rig{T: t, db: db, gh: gh,
		w: &Watchdog{Store: db, GitHub: backend, Repositories: map[string]bool{"o/r": true}}}
	f.must(db.UpsertWorker(t.Context(), core.Worker{
		ID: "w1", HostID: hosts[0].ID, RunnerName: "runner-1", State: core.WorkerBusy, ProviderHandle: "c1", ProviderID: "docker",
		Repository: "o/r", WorkflowRunID: 7, JobName: "build", JobID: "01234567-89ab-4cde-8f01-23456789abcd",
		CreatedAt: started, StartedAt: started, UpdatedAt: started,
	}))
	return f
}

// run lets d pass with the loops of the control plane running.
func (f *fleet) run(d time.Duration) {
	f.Helper()
	for i := range int(d / (15 * time.Second)) {
		f.must(f.db.NoteListening(f.Context(), time.Now()))
		f.must(f.rec.Once(f.Context()))
		if i%2 == 0 {
			f.must(f.w.Once(f.Context()))
		}
		time.Sleep(15 * time.Second)
		synctest.Wait()
	}
	f.now = time.Now().UTC()
}

func (f *fleet) worker() core.Worker {
	f.Helper()
	w, err := f.db.GetWorker(f.Context(), "w1")
	f.must(err)
	return w
}

func (f *fleet) hostState() core.HostState {
	f.Helper()
	hosts, err := f.db.ListHosts(f.Context())
	f.must(err)
	return hosts[0].State
}

func TestAgentReportsReachTheStore(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFleet(t)
		f.run(time.Minute)
		seen := f.worker()
		if time.Since(seen.ProviderSeenAt) > 30*time.Second || !seen.AgentHeardAt.Equal(seen.ProviderSeenAt) {
			t.Fatalf("after inspections: now %v, seen %v, heard %v", time.Now(), seen.ProviderSeenAt, seen.AgentHeardAt)
		}
		f.runtime.set("failing")
		f.run(time.Minute)
		got := f.worker()
		if !got.ProviderSeenAt.Equal(seen.ProviderSeenAt) || time.Since(got.AgentHeardAt) > 30*time.Second || got.InspectFailures == 0 {
			t.Fatalf("after failed inspections: now %v, seen %v, heard %v, %d failures", time.Now(), got.ProviderSeenAt, got.AgentHeardAt, got.InspectFailures)
		}
	})
}

// The runtime hangs, so heartbeats stop and inspections never end. The agent
// still renews their leases, so its host is not silent.
func TestHungRuntimeIsNotHostSilence(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFleet(t)
		f.run(time.Minute)
		f.runtime.set("hanging")
		f.run(5 * time.Minute)
		if got := f.hostState(); got != core.HostOffline {
			t.Fatalf("host is %s; the test needs heartbeats to stop", got)
		}
		if got := f.worker(); got.InspectFailures != 0 || time.Since(got.ProviderSeenAt) < 4*time.Minute {
			t.Fatalf("an inspection ended: %+v", got)
		}
		f.githubFails()
		f.run(10 * time.Minute)
		f.wantPosts(0)
		if got := f.records(store.InfraRetryLoss); len(got) != 0 {
			t.Fatalf("records %+v", got)
		}
	})
}

// The same outage, except that the agent dies too.
func TestHostThatFallsSilentAfterItsRuntimeHungIsALoss(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFleet(t)
		f.run(time.Minute)
		f.runtime.set("hanging")
		f.run(5 * time.Minute)
		f.stopAgent()
		f.run(2 * time.Minute)
		f.githubFails()
		f.run(10 * time.Minute)
		f.wantPosts(1)
		f.wantLast("rerun_requested", evidenceText[evidenceHostOffline])
	})
}

// Failed inspections count as contact, but enough of them in a row are still
// evidence of their own.
func TestWorkerThatCannotBeInspectedIsStillLost(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFleet(t)
		f.run(time.Minute)
		f.runtime.set("failing")
		f.run(90 * time.Second)
		if got := f.records(store.InfraRetryLoss); f.hostState() != core.HostOffline || len(got) != 0 {
			t.Fatalf("host is %s, records %+v", f.hostState(), got)
		}
		f.run(90 * time.Second)
		if got := f.records(store.InfraRetryLoss); len(got) != 1 || got[0].Evidence != evidenceUnobservable {
			t.Fatalf("records %+v, want one %s", got, evidenceUnobservable)
		}
		f.githubFails()
		f.run(5 * time.Minute)
		f.wantPosts(1)
		f.wantLast("rerun_requested", evidenceText[evidenceUnobservable])
	})
}
