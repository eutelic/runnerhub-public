package deployer

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"go.yaml.in/yaml/v4"
)

const legacyBootstrapPolicy = `{
  "targets": [
    {
      "id": "runnerhub",
      "repository": "eutelic/runnerhub",
      "app": "runnerhub",
      "image": "ghcr.io/eutelic/runnerhub-control:latest",
      "token_sha256": "WORKFLOW_HASH",
      "health_url": "http://truenas.example:8787/healthz",
      "timeout_seconds": 180
    }
  ]
}
`

type fakeDeployerRepair struct {
	fakeAppInstaller
	updates    int
	updateErrs []error
}

func (f *fakeDeployerRepair) DeployerCompose(_ context.Context, app string) (string, error) {
	if app != defaultDeployerApp || f.compose == "" {
		return "", errors.New("deployer app unavailable")
	}
	return f.compose, nil
}

func (f *fakeDeployerRepair) UpdateDeployerApp(ctx context.Context, app, previous, compose string) error {
	if previous != f.compose {
		return errors.New("unexpected previous Compose")
	}
	f.updates++
	if f.updates <= len(f.updateErrs) {
		err := f.updateErrs[f.updates-1]
		if errors.Is(err, errDeployerUpdateJobFailed) {
			f.compose = compose
		}
		return err
	}
	return f.EnsureCustomApp(ctx, app, compose)
}

func legacyCompose(compose string) string {
	var lines []string
	for _, line := range strings.Split(compose, "\n") {
		if strings.Contains(line, "RUNNERHUB_MAINTENANCE_TOKEN_FILE") ||
			strings.Contains(line, "runnerhub-maintenance-key") ||
			strings.Contains(line, "/secrets/runnerhub-maintenance-key") {
			continue
		}
		lines = append(lines, line)
	}
	return strings.Join(lines, "\n")
}

type bootstrapTestTransport func(*http.Request) (*http.Response, error)

func (f bootstrapTestTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func legacyBootstrap(t *testing.T) (*BootstrapManager, *fakeDeployerRepair, map[string]string, *[]TrueNASConfig) {
	t.Helper()
	root := t.TempDir()
	compose := legacyCompose(bootstrapCompose(
		"/mnt/tank/apps/runnerhub/data/deployer-bootstrap",
		"wss://truenas.example:8443/api/current", "custom-owner", true, 8791,
	))
	fake := &fakeDeployerRepair{fakeAppInstaller: fakeAppInstaller{compose: compose}}
	sum := sha256.Sum256([]byte("existing-workflow-token"))
	policy := strings.Replace(legacyBootstrapPolicy, "WORKFLOW_HASH", hex.EncodeToString(sum[:]), 1)
	files := map[string]string{
		"config/deployments.json": policy,
		"secrets/truenas-api-key": "saved-api-key\n",
		"state.json":              `{"deployerApp":"runnerhub-deployer","deployerUrl":"http://truenas.example:8791","targetId":"runnerhub","configuredAt":"2026-01-01T00:00:00Z"}`,
		"data/managed-apps.json":  `{"enabled":["jellyfin","immich"]}`,
		"data/deployments.jsonl": `{"target":"runnerhub","app":"runnerhub","result":"failed","completed_at":"2026-01-02T00:00:00Z","detail":"Bearer secret-audit-token"}` + "\n" +
			"bad line\n" + `{"app":"jellyfin","result":"success","completed_at":"2026-01-03T00:00:00Z"}` + "\n",
		"config/automatic-publishing.json": `{"rules":[{"app":"jellyfin"}]}`,
	}
	for name, value := range files {
		p := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(p), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
	}
	var configs []TrueNASConfig
	return &BootstrapManager{
		Root: root, MaintenanceToken: "configured-admin-key",
		HTTP: &http.Client{Transport: bootstrapTestTransport(func(r *http.Request) (*http.Response, error) {
			code := http.StatusUnauthorized
			if r.URL.Path == "/healthz" {
				code = http.StatusOK
			}
			return &http.Response{StatusCode: code}, nil
		})},
		NewClient: func(cfg TrueNASConfig) (TrueNASBootstrapClient, error) {
			configs = append(configs, cfg)
			return fake, nil
		},
	}, fake, files, &configs
}

func TestBootstrapRepairPreservesWorkflowAndManagedApps(t *testing.T) {
	manager, fake, files, configs := legacyBootstrap(t)
	ctx := context.Background()
	policyPath := filepath.Join(manager.Root, "config", "deployments.json")
	var raw map[string][]map[string]any
	if err := json.Unmarshal([]byte(files["config/deployments.json"]), &raw); err != nil {
		t.Fatal(err)
	}
	raw["targets"][0]["future_setting"] = "preserve"
	other := map[string]any{
		"id": "jellyfin", "repository": "acme/jellyfin", "app": "jellyfin", "image": "ghcr.io/acme/jellyfin:latest",
		"token_sha256": strings.Repeat("a", 64), "timeout_seconds": float64(75),
	}
	raw["targets"] = append(raw["targets"], other)
	raw["managed_apps"] = []map[string]any{{"name": "nextcloud"}}
	data, err := json.Marshal(raw)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(policyPath, data, 0600); err != nil {
		t.Fatal(err)
	}
	if status := manager.Status(ctx); !status.Healthy || !status.Outdated || len(status.OutdatedReasons) != 2 {
		t.Fatalf("legacy status = %+v", status)
	}
	before := manager.Diagnostics(ctx)
	if before.Capabilities.AsyncSelfRedeploy || len(before.RecentAudit) != 2 || before.RecentAudit[0].App != "jellyfin" {
		t.Fatalf("legacy diagnostics = %+v", before)
	}

	result, err := manager.Repair(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if result.WorkflowToken != "" || result.WorkflowSecretName != "" || fake.updates != 1 {
		t.Fatalf("repair returned a token or missed the update: %+v; updates=%d", result, fake.updates)
	}
	if len(*configs) != 2 || (*configs)[0].Endpoint != "wss://truenas.example/api/current" ||
		(*configs)[1].Endpoint != "wss://truenas.example:8443/api/current" ||
		(*configs)[1].Username != "custom-owner" || !(*configs)[1].InsecureSkipVerify || (*configs)[1].APIKey != "saved-api-key" {
		t.Fatal("repair did not recover the existing TrueNAS settings with the stored key")
	}
	wantCompose := bootstrapCompose("/mnt/tank/apps/runnerhub/data/deployer-bootstrap", "wss://truenas.example:8443/api/current", "custom-owner", true, 8791)
	if fake.compose != wantCompose {
		t.Fatal("repair did not write current Compose with the original app settings")
	}
	got, err := LoadPolicy(policyPath)
	if err != nil {
		t.Fatal(err)
	}
	target, ok := got.Authenticate("runnerhub", "existing-workflow-token")
	if !ok || !target.SelfRedeploy || target.MaintenanceURL != "http://truenas.example:8787" ||
		target.DrainTimeoutSeconds != 14400 || target.TimeoutSeconds != bootstrapTimeoutSeconds {
		t.Fatal("repair changed workflow authentication or left incomplete policy")
	}

	data, err = os.ReadFile(policyPath)
	if err != nil {
		t.Fatal(err)
	}
	var repaired map[string][]map[string]any
	if err := json.Unmarshal(data, &repaired); err != nil {
		t.Fatal(err)
	}
	if repaired["targets"][0]["future_setting"] != "preserve" ||
		!reflect.DeepEqual(repaired["targets"][1], other) ||
		!reflect.DeepEqual(repaired["managed_apps"], raw["managed_apps"]) {
		t.Fatal("repair changed unrelated policy data")
	}
	for _, name := range []string{"secrets/truenas-api-key", "data/managed-apps.json", "config/automatic-publishing.json", "data/deployments.jsonl"} {
		assertBootstrapFile(t, manager.Root, name, files[name])
	}
	assertBootstrapFile(t, manager.Root, "secrets/runnerhub-maintenance-key", "configured-admin-key\n")
	after := manager.Diagnostics(ctx)
	if after.Outdated || !after.Capabilities.AsyncSelfRedeploy || !after.Capabilities.MaintenanceGate {
		t.Fatalf("repaired diagnostics = %+v", after)
	}
}

func TestBootstrapRepairIsIdempotent(t *testing.T) {
	manager, fake, _, configs := legacyBootstrap(t)
	ctx := context.Background()
	if _, err := manager.Repair(ctx); err != nil {
		t.Fatal(err)
	}
	paths := []string{"state.json", "config/deployments.json", "secrets/runnerhub-maintenance-key"}
	for _, path := range paths {
		old := time.Unix(100, 0)
		name := filepath.Join(manager.Root, path)
		if err := os.Chtimes(name, old, old); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := manager.Repair(ctx); err != nil {
		t.Fatal(err)
	}
	if fake.updates != 1 || len(*configs) != 4 || (*configs)[2].Username != "custom-owner" {
		t.Fatalf("second repair did not reuse the recovered settings or unnecessarily updated Compose: %d updates", fake.updates)
	}
	for _, path := range paths {
		info, err := os.Stat(filepath.Join(manager.Root, path))
		if err != nil || info.ModTime().Unix() != 100 {
			t.Fatalf("second repair unnecessarily rewrote %s: %v", path, err)
		}
	}
}

func TestBootstrapRepairRollsBackFilesAndComposeWhenUpdateFails(t *testing.T) {
	for _, test := range []struct {
		name  string
		err   error
		calls int
	}{
		{"rejected", errors.New("simulated app rejection"), 1},
		{"job failed after modifying compose", errDeployerUpdateJobFailed, 2},
	} {
		t.Run(test.name, func(t *testing.T) {
			manager, fake, files, _ := legacyBootstrap(t)
			previous := fake.compose
			fake.updateErrs = []error{test.err}
			policyPath := filepath.Join(manager.Root, "config", "deployments.json")
			if err := os.Chmod(policyPath, 0640); err != nil {
				t.Fatal(err)
			}
			if _, err := manager.Repair(context.Background()); !errors.Is(err, test.err) {
				t.Fatalf("expected update error, got %v", err)
			}
			for path, content := range files {
				assertBootstrapFile(t, manager.Root, path, content)
			}
			info, err := os.Stat(policyPath)
			if err != nil || info.Mode().Perm() != 0640 {
				t.Fatalf("rollback changed policy file permissions: %v", err)
			}
			if _, err := os.Stat(filepath.Join(manager.Root, "secrets", "runnerhub-maintenance-key")); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("rollback left newly added key: %v", err)
			}
			if fake.compose != previous || fake.updates != test.calls {
				t.Fatalf("rollback left changed Compose or made unexpected app calls: %d", fake.updates)
			}
		})
	}
}

func TestBootstrapRepairRetainsFilesOnAmbiguousUpdateAndRetries(t *testing.T) {
	manager, fake, _, _ := legacyBootstrap(t)
	fake.updateErrs = []error{ErrAppInstallMayBeInProgress}
	if _, err := manager.Repair(context.Background()); !errors.Is(err, ErrAppInstallMayBeInProgress) {
		t.Fatalf("expected pending update error, got %v", err)
	}
	assertBootstrapFile(t, manager.Root, "secrets/runnerhub-maintenance-key", "configured-admin-key\n")
	if status := manager.Status(context.Background()); !status.Outdated {
		t.Fatal("pending update disappeared from status")
	}
	if _, err := manager.Repair(context.Background()); err != nil {
		t.Fatal(err)
	}
	if status := manager.Status(context.Background()); status.Outdated {
		t.Fatalf("completed update still marked outdated: %+v", status)
	}
}

func TestBootstrapRepairRejectsMissingStateOrInvalidPolicyBeforeTrueNAS(t *testing.T) {
	manager, _, _, configs := legacyBootstrap(t)
	policyPath := filepath.Join(manager.Root, "config", "deployments.json")
	if err := os.WriteFile(policyPath, []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := manager.Repair(context.Background()); err == nil || !strings.Contains(err.Error(), "cannot parse existing deployment policy") {
		t.Fatalf("invalid policy produced %v", err)
	}
	if err := os.Remove(filepath.Join(manager.Root, "state.json")); err != nil {
		t.Fatal(err)
	}
	if _, err := manager.Repair(context.Background()); !errors.Is(err, ErrBootstrapNotConfigured) {
		t.Fatalf("missing state produced %v", err)
	}
	if len(*configs) != 0 {
		t.Fatal("repair contacted TrueNAS with incomplete state")
	}
}

func assertBootstrapFile(t *testing.T, root, path, want string) {
	t.Helper()
	got, err := os.ReadFile(filepath.Join(root, path))
	if err != nil || string(got) != want {
		t.Fatalf("%s changed or is unreadable: %v", path, err)
	}
}

func TestTrueNASRepairReadsStructuredComposeWithStoredKey(t *testing.T) {
	manager, fake, _, _ := legacyBootstrap(t)
	var calls []string
	var remoteCompose map[string]any
	var remoteMu sync.Mutex
	var updated bool
	upgrader := websocket.Upgrader{}
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		for {
			var req struct {
				ID     uint64            `json:"id"`
				Method string            `json:"method"`
				Params []json.RawMessage `json:"params"`
			}
			if err := conn.ReadJSON(&req); err != nil {
				return
			}
			remoteMu.Lock()
			calls = append(calls, req.Method)
			var result any
			switch req.Method {
			case "auth.login_with_api_key":
				result = len(req.Params) == 1 && string(req.Params[0]) == `"saved-api-key"`
			case "auth.login_ex":
				if len(req.Params) != 1 || !strings.Contains(string(req.Params[0]), `"username":"custom-owner"`) {
					t.Error("update did not authenticate with the recovered user")
				}
				result = map[string]string{"response_type": "SUCCESS"}
			case "app.query":
				if len(req.Params) != 2 || (!strings.Contains(string(req.Params[1]), "retrieve_config") && len(calls) < 6) {
					t.Error("app inspection did not request TrueNAS configuration")
				}
				containerID := "deployer-v1"
				if updated {
					containerID = "deployer-v2"
				}
				result = []map[string]any{{
					"id": defaultDeployerApp, "state": "RUNNING", "custom_app": true, "config": remoteCompose,
					"active_workloads": map[string]any{"container_details": []map[string]any{{"id": containerID, "service_name": "deployer", "image": "ghcr.io/eutelic/runnerhub-deployer:latest", "state": "RUNNING"}}},
				}}
			case "app.update":
				updated = true
				var payload map[string]string
				if err := json.Unmarshal(req.Params[1], &payload); err != nil {
					t.Error(err)
				}
				if !strings.Contains(payload["custom_compose_config_string"], "RUNNERHUB_MAINTENANCE_TOKEN_FILE") {
					t.Error("updated Compose did not mount the maintenance key")
				}
				if err := yaml.Unmarshal([]byte(payload["custom_compose_config_string"]), &remoteCompose); err != nil {
					t.Error(err)
				}
			default:
				t.Errorf("unexpected TrueNAS API method %s", req.Method)
			}
			if err := conn.WriteJSON(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result}); err != nil {
				remoteMu.Unlock()
				return
			}
			remoteMu.Unlock()
		}
	}))
	defer server.Close()
	endpoint := "wss" + strings.TrimPrefix(server.URL, "https") + "/api/current"
	legacy := strings.ReplaceAll(fake.compose, "wss://truenas.example:8443/api/current", endpoint)
	remoteMu.Lock()
	err := yaml.Unmarshal([]byte(legacy), &remoteCompose)
	remoteMu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	manager.NewClient = nil
	manager.LegacyTrueNAS = TrueNASConfig{Endpoint: endpoint, InsecureSkipVerify: true}
	statePath := filepath.Join(manager.Root, "state.json")
	if err := writePrivateFile(statePath, []byte(`{"deployerApp":"runnerhub-deployer","deployerUrl":"http://127.0.0.1:8791","targetId":"runnerhub"}`)); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if _, err := manager.Repair(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	remoteMu.Lock()
	defer remoteMu.Unlock()
	wantCalls := []string{"auth.login_with_api_key", "app.query", "auth.login_ex", "app.query", "app.update", "app.query", "auth.login_ex", "app.query"}
	if !reflect.DeepEqual(calls, wantCalls) {
		t.Fatalf("TrueNAS calls = %v, want %v", calls, wantCalls)
	}
}

func TestBootstrapRepairPreservesGHCRCredential(t *testing.T) {
	desiredWithGHCR := bootstrapComposeWithGHCR(
		"/mnt/tank/apps/runnerhub/data/deployer-bootstrap",
		"wss://truenas.example:8443/api/current",
		"custom-owner",
		true,
		8791,
		bootstrapGHCRAuth{
			Username:  "runnerhub-bot",
			TokenFile: "/run/secrets/ghcr-token",
			Secret:    "ghcr-token",
			HostFile:  "/mnt/tank/apps/runnerhub/data/deployer-bootstrap/secrets/ghcr-token",
		},
	)
	manager, fake, _, _ := legacyBootstrap(t)
	fake.compose = legacyCompose(desiredWithGHCR)
	if _, err := manager.Repair(context.Background()); err != nil {
		t.Fatal(err)
	}
	if fake.updates != 1 || !equalBootstrapCompose(fake.compose, desiredWithGHCR) {
		t.Fatalf("repair did not preserve GHCR credential (updates=%d):\nwant:\n%s\ngot:\n%s", fake.updates, desiredWithGHCR, fake.compose)
	}
}

func TestBootstrapInstallReleasesLockOnContextCancel(t *testing.T) {
	upgrader := websocket.Upgrader{}
	requestSeen := make(chan struct{})
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		for {
			var req struct {
				ID     uint64 `json:"id"`
				Method string `json:"method"`
			}
			if err := conn.ReadJSON(&req); err != nil {
				return
			}
			if req.Method == "auth.login_ex" {
				_ = conn.WriteJSON(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{"response_type": "SUCCESS"}})
				continue
			}
			close(requestSeen)
			<-r.Context().Done()
			return
		}
	}))
	defer server.Close()

	manager := &BootstrapManager{
		Root:             t.TempDir(),
		MaintenanceToken: "configured-admin-key",
	}
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		<-requestSeen
		cancel()
	}()

	_, err := manager.Install(ctx, BootstrapRequest{
		Endpoint:           "wss" + strings.TrimPrefix(server.URL, "https") + "/api/current",
		Username:           "deployer",
		APIKey:             "secret",
		HostDataPath:       "/mnt/tank/runnerhub/data",
		HealthURL:          "http://truenas.example:8787/healthz",
		InsecureSkipVerify: true,
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled from Install, got %v", err)
	}
	if !manager.bootstrapMu.TryLock() {
		t.Fatal("bootstrapMu remained locked after cancelled Install")
	}
	manager.bootstrapMu.Unlock()
}

func TestBootstrapRepairKeepsRepairPendingWhenUpdateCannotBeConfirmed(t *testing.T) {
	manager, fake, _, _ := legacyBootstrap(t)
	upgrader := websocket.Upgrader{}
	var remoteCompose map[string]any
	if err := yaml.Unmarshal([]byte(fake.compose), &remoteCompose); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		for {
			var req struct {
				ID     uint64 `json:"id"`
				Method string `json:"method"`
			}
			if err := conn.ReadJSON(&req); err != nil {
				return
			}
			switch req.Method {
			case "auth.login_ex":
				_ = conn.WriteJSON(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{"response_type": "SUCCESS"}})
			case "app.query":
				_ = conn.WriteJSON(map[string]any{
					"jsonrpc": "2.0",
					"id":      req.ID,
					"result": []map[string]any{{
						"id":         defaultDeployerApp,
						"name":       defaultDeployerApp,
						"custom_app": true,
						"state":      "RUNNING",
						"config":     remoteCompose,
						"active_workloads": map[string]any{
							"container_details": []map[string]any{{
								"id":           "unchanged-container",
								"service_name": "deployer",
								"image":        "ghcr.io/eutelic/runnerhub-deployer:latest",
								"state":        "RUNNING",
							}},
						},
					}},
				})
			case "app.update":
				_ = conn.WriteJSON(map[string]any{
					"jsonrpc": "2.0",
					"method":  "collection_update",
					"params": map[string]any{
						"collection": "core.get_jobs",
						"fields":     map[string]any{"id": 616, "message_ids": []uint64{req.ID}},
					},
				})
				_ = conn.WriteJSON(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": nil})
			case "core.get_jobs":
				_ = conn.WriteJSON(map[string]any{
					"jsonrpc": "2.0",
					"id":      req.ID,
					"error":   map[string]any{"code": 13, "message": "Missing CORE_READ role"},
				})
			default:
				t.Errorf("unexpected method %s", req.Method)
				return
			}
		}
	}))
	defer server.Close()

	endpoint := "wss" + strings.TrimPrefix(server.URL, "https") + "/api/current"
	if err := yaml.Unmarshal([]byte(strings.ReplaceAll(fake.compose, "wss://truenas.example:8443/api/current", endpoint)), &remoteCompose); err != nil {
		t.Fatal(err)
	}
	manager.NewClient = func(cfg TrueNASConfig) (TrueNASBootstrapClient, error) {
		cfg.Endpoint = endpoint
		cfg.InsecureSkipVerify = true
		client, err := NewTrueNASClient(cfg)
		if err != nil {
			return nil, err
		}
		client.appPollInterval = time.Millisecond
		client.appWaitTimeout = 30 * time.Millisecond
		return client, nil
	}
	statePath := filepath.Join(manager.Root, "state.json")
	if err := writePrivateFile(statePath, []byte(`{"deployerApp":"runnerhub-deployer","deployerUrl":"http://127.0.0.1:8791","targetId":"runnerhub","trueNAS":{"endpoint":"`+endpoint+`","username":"custom-owner","insecureSkipVerify":true}}`)); err != nil {
		t.Fatal(err)
	}

	_, err := manager.Repair(context.Background())
	if !errors.Is(err, ErrAppInstallMayBeInProgress) {
		t.Fatalf("expected ErrAppInstallMayBeInProgress, got %v", err)
	}
	raw, readErr := os.ReadFile(statePath)
	if readErr != nil {
		t.Fatal(readErr)
	}
	var state bootstrapState
	if err := json.Unmarshal(raw, &state); err != nil {
		t.Fatal(err)
	}
	if !state.RepairPending {
		t.Fatalf("expected RepairPending=true when update confirmation was unavailable, got %+v", state)
	}
}
