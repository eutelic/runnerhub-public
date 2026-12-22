package agent

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/eutelic/runnerhub/internal/provider"
)

type commandProviderProbe struct {
	provider.Provider
	creates int
	deletes int
}

func (p *commandProviderProbe) Create(context.Context, provider.WorkerSpec) (provider.WorkerHandle, error) {
	p.creates++
	return provider.WorkerHandle{ProviderID: "resource"}, nil
}

func (p *commandProviderProbe) Delete(context.Context, provider.WorkerHandle) error {
	p.deletes++
	return nil
}

func TestCommandLeaseChecksBeforeProviderCreate(t *testing.T) {
	checked := make(chan CommandLeaseRenewal, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/v1/agent/commands/renew" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		var renewal CommandLeaseRenewal
		if err := json.NewDecoder(r.Body).Decode(&renewal); err != nil {
			t.Errorf("decode renewal: %v", err)
		}
		checked <- renewal
		_, _ = w.Write([]byte("false"))
	}))
	defer server.Close()
	client := &Client{cfg: ClientConfig{ControlPlaneURL: server.URL}, http: server.Client(), hostID: "host", token: "credential"}
	probe := &commandProviderProbe{}
	cmd := Command{ID: "old", WorkerID: "worker", Type: CommandCreate, LeaseAttempt: 2, Spec: &provider.WorkerSpec{WorkerID: "worker"}}
	if err := client.runCommand(t.Context(), probe, cmd, provider.Capabilities{}); err != nil {
		t.Fatal(err)
	}
	select {
	case renewal := <-checked:
		if renewal != (CommandLeaseRenewal{HostID: "host", CommandID: "old", Attempt: 2}) {
			t.Fatalf("unexpected renewal: %+v", renewal)
		}
	default:
		t.Fatal("provider command had no lease check")
	}
	if probe.creates != 0 {
		t.Fatal("provider executed a superseded create")
	}
}

func TestCreateRejectsPreviouslyDeletedWorkerAfterAgentReplacement(t *testing.T) {
	cfg := ClientConfig{CredentialFile: filepath.Join(t.TempDir(), "agent.json")}
	probe := &commandProviderProbe{}
	old := &Client{cfg: cfg}
	del := Command{ID: "delete", WorkerID: "worker", Type: CommandDelete, Handle: &provider.WorkerHandle{ProviderID: "resource"}}
	result, err := old.runProviderCommand(t.Context(), probe, del, provider.Capabilities{})
	if err != nil || !result.OK || probe.deletes != 1 {
		t.Fatalf("delete: %+v, %v", result, err)
	}
	replacement := &Client{cfg: cfg}
	create := Command{ID: "create", WorkerID: "worker", Type: CommandCreate, Spec: &provider.WorkerSpec{WorkerID: "worker"}}
	result, err = replacement.runProviderCommand(t.Context(), probe, create, provider.Capabilities{})
	if err != nil || result.OK || probe.creates != 0 {
		t.Fatalf("obsolete create: %+v, %v, calls=%d", result, err, probe.creates)
	}
}

func TestCommandRenewalLossCancelsProviderContext(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("false"))
	}))
	defer server.Close()
	client := &Client{cfg: ClientConfig{ControlPlaneURL: server.URL}, http: server.Client(), hostID: "host"}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	execCtx, cancelExecution := context.WithCancel(ctx)
	defer cancelExecution()
	ticks := make(chan time.Time, 1)
	ticks <- time.Now()
	done := make(chan struct{})
	go client.keepCommandLease(execCtx, cancelExecution, Command{ID: "leased", LeaseAttempt: 1}, ticks, done)
	select {
	case <-done:
		if !errors.Is(execCtx.Err(), context.Canceled) {
			t.Fatalf("execution context after lease loss: %v", execCtx.Err())
		}
	case <-ctx.Done():
		t.Fatal("renewal did not finish")
	}
}

func TestOverlappingAgentsShareMutationLock(t *testing.T) {
	cfg := ClientConfig{CredentialFile: filepath.Join(t.TempDir(), "agent.json")}
	old, replacement := &Client{cfg: cfg}, &Client{cfg: cfg}
	release, err := old.lockWorkerMutation(t.Context(), Command{Type: CommandCreate})
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	waitCtx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	unlock, err := replacement.lockWorkerMutation(waitCtx, Command{Type: CommandDelete})
	if err == nil {
		unlock()
		t.Fatal("replacement acquired the overlapping mutation lock")
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
	release()
	unlock, err = replacement.lockWorkerMutation(t.Context(), Command{Type: CommandDelete})
	if err != nil {
		t.Fatal(err)
	}
	unlock()
}

type leaseTransport func(*http.Request) (*http.Response, error)

func (f leaseTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type slowLeaseProvider struct {
	provider.Provider
	started chan struct{}
}

func (p *slowLeaseProvider) Create(ctx context.Context, _ provider.WorkerSpec) (provider.WorkerHandle, error) {
	close(p.started) // A second create would be a duplicate mutation.
	<-ctx.Done()
	// A slow provider completed the resource even though renewal failed.
	return provider.WorkerHandle{ProviderID: "late-resource"}, nil
}

func TestOverlappingAgentAfterLeaseLossDeliversLateHandle(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		defer cancel()
		cfg := ClientConfig{ControlPlaneURL: "http://localhost", CredentialFile: filepath.Join(t.TempDir(), "agent.json")}
		var mu sync.Mutex
		var renewals []int
		var handles []string
		client := &http.Client{Transport: leaseTransport(func(r *http.Request) (*http.Response, error) {
			defer r.Body.Close()
			mu.Lock()
			defer mu.Unlock()
			body := "false"
			switch r.URL.Path {
			case "/api/v1/agent/commands/renew":
				var in CommandLeaseRenewal
				if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
					return nil, err
				}
				renewals = append(renewals, in.Attempt)
				// Only the initial lease is valid. Once the replacement
				// acquires the lock, the first result has already been acked.
				if len(renewals) == 1 {
					body = "true"
				}
				if in.Attempt == 2 && len(handles) != 1 {
					t.Error("replay preceded late result delivery")
				}
			case "/api/v1/agent/results":
				var res CommandResult
				if err := json.NewDecoder(r.Body).Decode(&res); err != nil {
					return nil, err
				}
				if r.Context().Err() != nil || !res.OK || res.Handle == nil || res.CommandID != "create" || res.WorkerID != "w" {
					return nil, errors.New("late handle was lost")
				}
				handles = append(handles, res.Handle.ProviderID)
			default:
				return nil, errors.New("unexpected request")
			}
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
		})}
		old := &Client{cfg: cfg, http: client, hostID: "h"}
		replacement := &Client{cfg: cfg, http: client, hostID: "h"}
		probe := &slowLeaseProvider{started: make(chan struct{})}
		cmd := Command{Type: CommandCreate, ID: "create", WorkerID: "w", LeaseAttempt: 1, Spec: &provider.WorkerSpec{WorkerID: "w"}}
		done := make(chan error, 1)
		go func() { done <- old.runCommand(ctx, probe, cmd, provider.Capabilities{}) }()
		<-probe.started
		replay := cmd
		replay.LeaseAttempt = 2
		if err := replacement.runCommand(ctx, probe, replay, provider.Capabilities{}); err != nil {
			t.Fatal(err)
		}
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(renewals, []int{1, 1, 2}) || !slices.Equal(handles, []string{"late-resource"}) {
			t.Fatalf("renewals %v, handles %v", renewals, handles)
		}
	})
}
