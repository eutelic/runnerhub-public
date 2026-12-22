package deployer

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// usedPortsAppInstaller is a TrueNAS bootstrap fake with app.used_ports.
type usedPortsAppInstaller struct {
	fakeAppInstaller
	used     []int
	usedErr  error
	installs int
}

func (f *usedPortsAppInstaller) EnsureCustomApp(ctx context.Context, app, compose string) error {
	f.installs++
	return f.fakeAppInstaller.EnsureCustomApp(ctx, app, compose)
}

func (f *usedPortsAppInstaller) UsedPorts(context.Context) ([]int, error) { return f.used, f.usedErr }

func portPreflightRequest(port int) BootstrapRequest {
	return BootstrapRequest{
		Endpoint: "wss://truenas.example/api/current", Port: port, Username: "deployer", APIKey: "new-secret",
		HostDataPath: "/mnt/tank/runnerhub/data", RunnerHubApp: "runnerhub", HealthURL: "http://truenas.example:8788/healthz",
	}
}

func TestBootstrapUsedPortPreflightRejectsBeforeAnyWrite(t *testing.T) {
	root := t.TempDir()
	// Mirrors the host this issue was found on: 8787-8791 are all taken.
	fake := &usedPortsAppInstaller{used: []int{8787, 8788, 8789, 8790, 8791, 30000}}
	manager := &BootstrapManager{Root: root, MaintenanceToken: "admin-key", NewClient: func(TrueNASConfig) (TrueNASBootstrapClient, error) { return fake, nil }}

	_, err := manager.Install(context.Background(), portPreflightRequest(8790))
	conflict, ok := AsPortConflict(err)
	if !ok || !errors.Is(err, ErrAppPortConflict) {
		t.Fatalf("expected a preflight port conflict, got %v", err)
	}
	if conflict.Port != 8790 || conflict.SuggestedPort != 8792 || !strings.Contains(err.Error(), "e.g. 8792") || strings.Contains(err.Error(), "new-secret") {
		t.Fatalf("conflict is not actionable: %+v (%v)", conflict, err)
	}
	if fake.installs != 0 {
		t.Fatal("preflight rejection must not call app.create/app.update")
	}
	entries, readErr := os.ReadDir(root)
	if readErr != nil || len(entries) != 0 {
		t.Fatalf("preflight rejection must not write bootstrap files: %v %v", entries, readErr)
	}
}

func TestBootstrapUsedPortPreflightAllowsFreeAndOwnPort(t *testing.T) {
	root := t.TempDir()
	fake := &usedPortsAppInstaller{used: []int{8787, 8788, 8789, 8790}}
	manager := &BootstrapManager{Root: root, MaintenanceToken: "admin-key", NewClient: func(TrueNASConfig) (TrueNASBootstrapClient, error) { return fake, nil }}
	if _, err := manager.Install(context.Background(), portPreflightRequest(8791)); err != nil {
		t.Fatalf("free port was rejected: %v", err)
	}
	// The deployer now owns 8791; TrueNAS reports it as used. An in-place
	// update on the same endpoint and port must not be blocked by itself.
	fake.used = append(fake.used, 8791)
	if _, err := manager.Install(context.Background(), portPreflightRequest(8791)); err != nil {
		t.Fatalf("own deployer port was rejected on update: %v", err)
	}
	// Moving the existing deployer to a port another app reserves is still blocked.
	if _, err := manager.Install(context.Background(), portPreflightRequest(8789)); !errors.Is(err, ErrAppPortConflict) {
		t.Fatalf("moving onto a reserved port must fail: %v", err)
	}
	if fake.installs != 2 {
		t.Fatalf("installs=%d, want 2", fake.installs)
	}
}

func TestBootstrapUsedPortQueryFailureDefersToInstallPath(t *testing.T) {
	fake := &usedPortsAppInstaller{usedErr: errors.New("permission denied")}
	manager := &BootstrapManager{Root: t.TempDir(), MaintenanceToken: "admin-key", NewClient: func(TrueNASConfig) (TrueNASBootstrapClient, error) { return fake, nil }}
	if _, err := manager.Install(context.Background(), portPreflightRequest(8790)); err != nil {
		t.Fatalf("an unavailable app.used_ports must not block the host-probed install: %v", err)
	}
}

func TestSuggestFreePort(t *testing.T) {
	for _, tc := range []struct {
		requested int
		used      []int
		want      int
	}{
		{8790, []int{8787, 8788, 8789, 8790, 8791}, 8792},
		{8790, nil, 8791},
		{65535, nil, 0},
		{65530, []int{65531, 65532, 65533, 65534, 65535}, 0},
	} {
		if got := SuggestFreePort(tc.requested, tc.used); got != tc.want {
			t.Errorf("SuggestFreePort(%d, %v)=%d, want %d", tc.requested, tc.used, got, tc.want)
		}
	}
}

func TestTrueNASUsedPortsQueriesAppUsedPorts(t *testing.T) {
	upgrader := websocket.Upgrader{}
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Errorf("upgrade: %v", err)
			return
		}
		defer conn.Close()
		for range 2 {
			var req struct {
				ID     uint64          `json:"id"`
				Method string          `json:"method"`
				Params json.RawMessage `json:"params"`
			}
			if err := conn.ReadJSON(&req); err != nil {
				t.Errorf("read request: %v", err)
				return
			}
			switch req.Method {
			case "auth.login_ex":
				_ = conn.WriteJSON(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{"response_type": "SUCCESS"}})
			case "app.used_ports":
				_ = conn.WriteJSON(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": []int{8787, 8788, 8789, 8790, 8791}})
			default:
				t.Errorf("unexpected method %q", req.Method)
				return
			}
		}
	}))
	defer server.Close()
	client, err := NewTrueNASClient(TrueNASConfig{Endpoint: "wss" + strings.TrimPrefix(server.URL, "https"), Username: "deployer", APIKey: "secret", InsecureSkipVerify: true})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ports, err := client.UsedPorts(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(ports) != 5 || ports[3] != 8790 {
		t.Fatalf("ports=%v", ports)
	}
	manager := &BootstrapManager{Root: filepath.Join(t.TempDir(), "unused")}
	if used := manager.UsedTrueNASPorts(ctx, BootstrapRequest{Endpoint: "wss://127.0.0.1:1/api/current", Username: "u", APIKey: "k"}); used != nil {
		t.Fatalf("unreachable TrueNAS must yield no reservations, got %v", used)
	}
}
