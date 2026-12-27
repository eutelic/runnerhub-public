package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/agent"
	"github.com/eutelic/runnerhub/internal/agenthub"
	"github.com/eutelic/runnerhub/internal/auth"
	"github.com/eutelic/runnerhub/internal/deployer"
	"github.com/eutelic/runnerhub/internal/store"
)

func TestDeployerPortPreflightRejectsBeforeBootstrapMutation(t *testing.T) {
	for _, status := range []string{"occupied", "unknown"} {
		t.Run(status, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			st, err := store.OpenSQLite(":memory:")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { st.Close() })
			hub, err := agenthub.New(st, "0123456789abcdef", "0123456789abcdef0123456789abcdef")
			if err != nil {
				t.Fatal(err)
			}
			enrolled, err := hub.Enroll(ctx, "0123456789abcdef", agent.EnrollRequest{Name: "truenas", Provider: "docker"})
			if err != nil {
				t.Fatal(err)
			}
			root := t.TempDir()
			files := map[string]string{"state.json": "existing state", "config/policy.json": "existing policy", "secrets/api-key": "existing API key", "secrets/workflow-token": "existing token"}
			for name, value := range files {
				p := filepath.Join(root, name)
				if err := os.MkdirAll(filepath.Dir(p), 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(p, []byte(value), 0600); err != nil {
					t.Fatal(err)
				}
			}
			// Only read-only app.used_ports may be consulted after a rejection.
			installer := &usedPortsInstaller{used: []int{8787, 8788, 8789}}
			svc := &Service{Store: st, Hub: hub, Auth: auth.New(auth.Config{APIKeys: auth.ParseKeys("admin:admin:operator,viewer:viewer:test")}), DeployerBootstrap: &deployer.BootstrapManager{Root: root, NewClient: func(deployer.TrueNASConfig) (deployer.TrueNASBootstrapClient, error) {
				return installer, nil
			}}}
			hub.SetResultHandler(svc.HandleAgentResult)
			body, _ := json.Marshal(deployer.BootstrapRequest{Endpoint: "https://truenas.invalid", Port: 8790, PortCheckHostID: enrolled.HostID, Username: "service", APIKey: "synthetic-key", HostDataPath: "/mnt/data/runnerhub", RunnerHubApp: "runnerhub", HealthURL: "http://runnerhub.invalid/healthz"})
			request := httptest.NewRequest(http.MethodPost, "/api/v1/deployer/install", bytes.NewReader(body)).WithContext(ctx)
			request.Header.Set("Authorization", "Bearer admin")
			request.Header.Set("Content-Type", "application/json")
			response := httptest.NewRecorder()
			done := make(chan struct{})
			go func() { defer close(done); svc.Handler().ServeHTTP(response, request) }()
			var first agent.Command
			for first.ID == "" {
				select {
				case <-ctx.Done():
					t.Fatal("port probe command did not arrive")
				default:
				}
				if commands := hub.Next(enrolled.HostID); len(commands) > 0 {
					first = commands[0]
				}
				time.Sleep(time.Millisecond)
			}
			if first.Type != agent.CommandHostPortProbe || first.HostPortProbe.Port != 8790 {
				t.Fatalf("unexpected command: %+v", first)
			}
			result := agent.CommandResult{CommandID: first.ID, WorkerID: first.WorkerID, OK: true, HostPortProbe: &agent.HostPortProbeResult{Port: 8790, Status: status}}
			// A different bearer token must not be allowed to certify this host's port.
			raw, _ := json.Marshal(result)
			forged := httptest.NewRequest(http.MethodPost, "/api/v1/agent/results", bytes.NewReader(raw))
			forged.Header.Set("Authorization", "Bearer invalid-agent")
			denied := httptest.NewRecorder()
			svc.Handler().ServeHTTP(denied, forged)
			if denied.Code != http.StatusUnauthorized {
				t.Fatalf("forged result status=%d", denied.Code)
			}
			postProbeResult(t, svc, enrolled.AgentToken, result)
			// Suggestion probes: 8791 is also taken on the host, 8792 is free.
			answerPortProbes(t, ctx, svc, hub, enrolled.HostID, enrolled.AgentToken, done, map[int]string{8791: "occupied"})
			select {
			case <-done:
			case <-ctx.Done():
				t.Fatal("installation did not finish after probe result")
			}
			expected := http.StatusConflict
			if status == "unknown" {
				expected = http.StatusServiceUnavailable
			}
			if response.Code != expected {
				t.Fatalf("install status=%d: %s", response.Code, response.Body.String())
			}
			if installer.installs != 0 {
				t.Fatal("preflight rejection reached TrueNAS app installation")
			}
			if status == "occupied" {
				var conflict deployerPortConflictResponse
				if err := json.Unmarshal(response.Body.Bytes(), &conflict); err != nil {
					t.Fatal(err)
				}
				if conflict.Code != "port_conflict" || conflict.Port != 8790 || conflict.SuggestedPort != 8792 ||
					!strings.Contains(conflict.Detail, "e.g. 8792") || strings.Contains(conflict.Detail, "synthetic-key") {
					t.Fatalf("conflict response is not actionable: %+v", conflict)
				}
			}
			count := 0
			err = filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
				if err != nil {
					return err
				}
				if entry.IsDir() {
					return nil
				}
				relative, err := filepath.Rel(root, path)
				if err != nil {
					return err
				}
				data, err := os.ReadFile(path)
				if err != nil {
					return err
				}
				if want, ok := files[relative]; !ok || string(data) != want {
					t.Errorf("bootstrap file changed: %s", relative)
				}
				count++
				return nil
			})
			if err != nil || count != len(files) {
				t.Fatalf("bootstrap inventory changed: files=%d err=%v", count, err)
			}
		})
	}
}

type usedPortsInstaller struct {
	mu       sync.Mutex
	used     []int
	installs int
}

func (f *usedPortsInstaller) EnsureCustomApp(context.Context, string, string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.installs++
	return nil
}

func (f *usedPortsInstaller) FindAppMount(context.Context, string, string) (string, error) {
	return "", errors.New("unexpected mount lookup")
}

func (f *usedPortsInstaller) UsedPorts(context.Context) ([]int, error) { return f.used, nil }

func postProbeResult(t *testing.T, svc *Service, agentToken string, result agent.CommandResult) {
	t.Helper()
	raw, _ := json.Marshal(result)
	request := httptest.NewRequest(http.MethodPost, "/api/v1/agent/results", bytes.NewReader(raw))
	request.Header.Set("Authorization", "Bearer "+agentToken)
	response := httptest.NewRecorder()
	svc.Handler().ServeHTTP(response, request)
	if response.Code != http.StatusNoContent {
		t.Errorf("agent result status=%d: %s", response.Code, response.Body.String())
	}
}

// answerPortProbes plays the enrolled agent until done closes, reporting
// ports in occupied with that status and every other port as available.
func answerPortProbes(t *testing.T, ctx context.Context, svc *Service, hub *agenthub.Hub, hostID, agentToken string, done <-chan struct{}, occupied map[int]string) {
	t.Helper()
	stopped := make(chan struct{})
	t.Cleanup(func() { <-stopped }) // The last result may still be using the store.
	go func() {
		defer close(stopped)
		for {
			select {
			case <-done:
				return
			case <-ctx.Done():
				return
			default:
			}
			for _, command := range hub.Next(hostID) {
				if command.Type != agent.CommandHostPortProbe || command.HostPortProbe == nil {
					continue
				}
				status := occupied[command.HostPortProbe.Port]
				if status == "" {
					status = "available"
				}
				postProbeResult(t, svc, agentToken, agent.CommandResult{CommandID: command.ID, WorkerID: command.WorkerID, OK: true,
					HostPortProbe: &agent.HostPortProbeResult{Port: command.HostPortProbe.Port, Status: status}})
			}
			time.Sleep(time.Millisecond)
		}
	}()
}

// Viewers can read the audit log, so a failed installation's error, which can
// hold an address or a path, goes only to the owner who started it.
func TestFailedDeployerInstallKeepsErrorOutOfAudit(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	st, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	hub, err := agenthub.New(st, "0123456789abcdef", "0123456789abcdef0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	enrolled, err := hub.Enroll(ctx, "0123456789abcdef", agent.EnrollRequest{Name: "truenas", Provider: "docker"})
	if err != nil {
		t.Fatal(err)
	}
	const private = "dial tcp 10.9.8.7:443: open /run/private/ca.pem"
	svc := &Service{Store: st, Hub: hub, Auth: auth.New(auth.Config{APIKeys: auth.ParseKeys("admin:admin:operator")}),
		DeployerBootstrap: &deployer.BootstrapManager{Root: t.TempDir(), MaintenanceToken: "synthetic-admin-key",
			NewClient: func(deployer.TrueNASConfig) (deployer.TrueNASBootstrapClient, error) { return nil, errors.New(private) }}}
	hub.SetResultHandler(svc.HandleAgentResult)
	body, _ := json.Marshal(deployer.BootstrapRequest{Endpoint: "wss://truenas.invalid/api/current", Port: 8790, PortCheckHostID: enrolled.HostID,
		Username: "service", APIKey: "synthetic-key", HostDataPath: "/mnt/data/runnerhub", RunnerHubApp: "runnerhub", HealthURL: "http://runnerhub.invalid/healthz"})
	request := httptest.NewRequest(http.MethodPost, "/api/v1/deployer/install", bytes.NewReader(body)).WithContext(ctx)
	request.Header.Set("Authorization", "Bearer admin")
	response := httptest.NewRecorder()
	done := make(chan struct{})
	answerPortProbes(t, ctx, svc, hub, enrolled.HostID, enrolled.AgentToken, done, nil)
	svc.Handler().ServeHTTP(response, request)
	close(done)
	if response.Code != http.StatusBadGateway || !strings.Contains(response.Body.String(), private) {
		t.Fatalf("install status=%d: %s", response.Code, response.Body)
	}
	events, err := st.ListAudit(context.Background(), 10)
	if err != nil {
		t.Fatal(err)
	}
	for _, event := range events {
		if event.Action == "install_deployer" {
			if event.Result != "error" || !strings.Contains(event.SafeDetail, "installation failed") || strings.Contains(event.SafeDetail, "10.9.8.7") || strings.Contains(event.SafeDetail, "/run/private") {
				t.Fatalf("audit: %+v", event)
			}
			return
		}
	}
	t.Fatalf("installation not audited: %+v", events)
}
