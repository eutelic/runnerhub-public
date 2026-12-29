package agent

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/eutelic/runnerhub/internal/provider"
)

type stoppedProvider struct {
	provider.Provider
	started chan struct{}
}

func (p *stoppedProvider) wait(ctx context.Context) error {
	close(p.started)
	<-ctx.Done()
	return ctx.Err()
}

func (p *stoppedProvider) Create(ctx context.Context, _ provider.WorkerSpec) (provider.WorkerHandle, error) {
	return provider.WorkerHandle{}, p.wait(ctx)
}

func (p *stoppedProvider) Delete(ctx context.Context, _ provider.WorkerHandle) error {
	return p.wait(ctx)
}

func TestStoppingAgentHandsBackUnfinishedCommands(t *testing.T) {
	for _, tc := range []struct {
		name, provider string
		kind           CommandType
		status         int
		want           bool
	}{
		{"create", "docker", CommandCreate, http.StatusOK, true},
		{"delete", "docker", CommandDelete, http.StatusOK, true},
		{"older control plane", "docker", CommandCreate, http.StatusNotFound, true},
		{"clone that goes on", "proxmox", CommandCreate, http.StatusOK, false},
		{"app that goes on", "truenas", CommandCreate, http.StatusOK, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, stop := context.WithCancel(t.Context())
			defer stop()
			var mu sync.Mutex
			var released []CommandLeaseRenewal
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case strings.HasSuffix(r.URL.Path, "/commands/renew"):
					_, _ = w.Write([]byte("true"))
				case strings.HasSuffix(r.URL.Path, "/commands/release"):
					var in CommandLeaseRenewal
					if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
						t.Error(err)
					}
					mu.Lock()
					released = append(released, in)
					mu.Unlock()
					w.WriteHeader(tc.status)
					_, _ = w.Write([]byte("true"))
				default:
					t.Errorf("unexpected request %s", r.URL.Path)
				}
			}))
			defer server.Close()
			client := &Client{cfg: ClientConfig{ControlPlaneURL: server.URL, Provider: tc.provider}, http: server.Client(), hostID: "host", token: "credential"}
			probe := &stoppedProvider{started: make(chan struct{})}
			go func() {
				<-probe.started
				stop()
			}()
			tracker, wg := newCommandTracker(), &sync.WaitGroup{}
			tracker.start(tc.kind)
			wg.Add(1)
			cmd := Command{ID: "c", WorkerID: "w", Type: tc.kind, LeaseAttempt: 3,
				Spec: &provider.WorkerSpec{WorkerID: "w"}, Handle: &provider.WorkerHandle{ProviderID: "p"}}
			prev, done := client.reserveWorkerTurn(cmd.WorkerID)
			client.executeLeasedCommand(ctx, probe, cmd, prev, done, tracker, wg, func(err error) { t.Error(err) })
			mu.Lock()
			defer mu.Unlock()
			if want := (CommandLeaseRenewal{HostID: "host", CommandID: "c", Attempt: 3}); tc.want && (len(released) != 1 || released[0] != want) || !tc.want && len(released) != 0 {
				t.Fatalf("released %+v", released)
			}
		})
	}
}

// Suspending the host or replacing the agent must not run again at once.
func TestOnlyWorkerCommandsAreHandedBack(t *testing.T) {
	c := &Client{cfg: ClientConfig{Provider: "docker"}}
	for kind, want := range map[CommandType]bool{
		CommandCreate: true, CommandDelete: true, CommandInspect: true,
		CommandSleepHost: false, CommandWakeHost: false, CommandUpdateAgent: false, CommandHostDiagnostics: false,
	} {
		if got := c.canHandBack(kind); got != want {
			t.Errorf("%s: %t", kind, got)
		}
	}
}
