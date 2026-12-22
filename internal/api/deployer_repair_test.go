package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/auth"
	"github.com/eutelic/runnerhub/internal/deployer"
)

func TestDeployerRepairRequiresAdmin(t *testing.T) {
	svc := &Service{
		DeployerBootstrap: &deployer.BootstrapManager{Root: t.TempDir()},
		Auth: auth.New(auth.Config{
			APIKeys: auth.ParseKeys("admin:admin:root,operator:operator:operator,viewer:viewer:viewer"),
			PairedAuthenticator: func(token string) (auth.Principal, bool) {
				return auth.Principal{ID: "id-mcp:operator", Name: "mcp:operator", Role: auth.RoleOperator, MCP: true}, token == "paired"
			},
		}),
	}
	for _, tc := range []struct {
		token string
		want  int
	}{
		{"", http.StatusUnauthorized},
		{"viewer", http.StatusForbidden},
		{"operator", http.StatusForbidden},
		{"paired", http.StatusForbidden},
		{"admin", http.StatusConflict},
	} {
		t.Run(tc.token, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/api/v1/deployer/repair", nil)
			if tc.token != "" {
				req.Header.Set("Authorization", "Bearer "+tc.token)
			}
			out := httptest.NewRecorder()
			svc.Handler().ServeHTTP(out, req)
			if out.Code != tc.want {
				t.Fatalf("repair HTTP %d, want %d: %s", out.Code, tc.want, out.Body.String())
			}
			if tc.token == "admin" && !strings.Contains(out.Body.String(), "bootstrap state is missing") {
				t.Fatal("admin route did not run repair with no request body")
			}
		})
	}
}

func TestMCPDeployerStatusUsesHealthAndLocalEvidence(t *testing.T) {
	standalone := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/healthz" || r.Header.Get("Authorization") != "" {
			t.Errorf("unexpected standalone request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusForbidden)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer standalone.Close()
	root := t.TempDir()
	for path, content := range map[string]string{
		"state.json":              `{"deployerApp":"runnerhub-deployer","deployerUrl":"` + standalone.URL + `","targetId":"runnerhub"}`,
		"config/deployments.json": `{"targets":[{"id":"runnerhub","repository":"eutelic/runnerhub","app":"runnerhub","image":"runnerhub-control","token_sha256":"` + strings.Repeat("1", 64) + `"}]}`,
		"data/deployments.jsonl":  `{"app":"runnerhub","target":"runnerhub","result":"failed","completed_at":"2026-01-01T00:00:00Z","detail":"internal-secret"}` + "\n",
	} {
		name := filepath.Join(root, path)
		if err := os.MkdirAll(filepath.Dir(name), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(name, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	svc := &Service{
		DeployerBootstrap: &deployer.BootstrapManager{Root: root, HTTP: standalone.Client()},
		Auth: auth.New(auth.Config{
			APIKeys: auth.ParseKeys("admin:admin:root"),
			PairedAuthenticator: func(token string) (auth.Principal, bool) {
				return auth.Principal{ID: "id-mcp:viewer", Name: "mcp:viewer", Role: auth.RoleViewer, MCP: true}, token == "paired"
			},
		}),
	}
	req := httptest.NewRequest(http.MethodGet, "/api/v1/mcp/deployer/status", nil)
	out := httptest.NewRecorder()
	svc.Handler().ServeHTTP(out, req)
	if out.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated status HTTP %d, want 401", out.Code)
	}

	req.Header.Set("Authorization", "Bearer paired")
	out = httptest.NewRecorder()
	svc.Handler().ServeHTTP(out, req)
	if out.Code != http.StatusOK {
		t.Fatalf("paired viewer status HTTP %d: %s", out.Code, out.Body.String())
	}
	if strings.Contains(out.Body.String(), "internal-secret") || strings.Contains(out.Body.String(), strings.Repeat("1", 64)) {
		t.Fatal("MCP diagnostics included audit details or the workflow token hash")
	}
	var status deployer.BootstrapDiagnostics
	if err := json.Unmarshal(out.Body.Bytes(), &status); err != nil {
		t.Fatal(err)
	}
	if !status.Configured || !status.Healthy || !status.Outdated || len(status.OutdatedReasons) != 2 ||
		status.DeployerURL != standalone.URL || status.Capabilities.AsyncSelfRedeploy || status.Capabilities.MaintenanceGate ||
		status.Capabilities.Source != "local_bootstrap_files" ||
		len(status.RecentAudit) != 1 || status.RecentAudit[0].Result != "failed" {
		t.Fatalf("unexpected diagnostics: %+v", status)
	}
}

func TestDeployerStatusCachesCoalescesAndInvalidatesOnRepair(t *testing.T) {
	var healthCalls, capCalls atomic.Int32
	standalone := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(40 * time.Millisecond)
		switch r.URL.Path {
		case "/healthz":
			healthCalls.Add(1)
			w.WriteHeader(http.StatusOK)
		case "/api/v1/deployments/runnerhub/capabilities":
			capCalls.Add(1)
			w.WriteHeader(http.StatusUnauthorized)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer standalone.Close()

	root := t.TempDir()
	for path, content := range map[string]string{
		"state.json":                        `{"deployerApp":"runnerhub-deployer","deployerUrl":"` + standalone.URL + `","targetId":"runnerhub"}`,
		"secrets/runnerhub-maintenance-key": "admin-secret\n",
		"config/deployments.json":           `{"targets":[{"id":"runnerhub","repository":"eutelic/runnerhub","app":"runnerhub","image":"runnerhub-control","self_redeploy":true,"token_sha256":"` + strings.Repeat("1", 64) + `"}]}`,
	} {
		name := filepath.Join(root, path)
		if err := os.MkdirAll(filepath.Dir(name), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(name, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	svc := &Service{
		DeployerBootstrap: &deployer.BootstrapManager{
			Root:             root,
			MaintenanceToken: "admin-secret",
			HTTP:             standalone.Client(),
		},
		Auth: auth.New(auth.Config{
			APIKeys: auth.ParseKeys("admin:admin:root"),
		}),
	}
	handler := svc.Handler()

	const callers = 6
	var wg sync.WaitGroup
	wg.Add(callers)
	statuses := make([]deployer.BootstrapStatus, callers)
	errs := make([]error, callers)
	for i := range callers {
		go func(idx int) {
			defer wg.Done()
			req := httptest.NewRequest(http.MethodGet, "/api/v1/deployer/status", nil)
			req.Header.Set("Authorization", "Bearer admin")
			out := httptest.NewRecorder()
			handler.ServeHTTP(out, req)
			if out.Code != http.StatusOK {
				errs[idx] = http.ErrAbortHandler
				return
			}
			errs[idx] = json.Unmarshal(out.Body.Bytes(), &statuses[idx])
		}(i)
	}
	wg.Wait()
	for i := range callers {
		if errs[i] != nil || !statuses[i].Healthy || !statuses[i].Configured {
			t.Fatalf("caller %d err=%v status=%+v", i, errs[i], statuses[i])
		}
	}
	if healthCalls.Load() != 1 || capCalls.Load() != 1 {
		t.Fatalf("concurrent status calls were not coalesced: health=%d cap=%d", healthCalls.Load(), capCalls.Load())
	}

	// Sequential request within TTL should hit cache.
	req := httptest.NewRequest(http.MethodGet, "/api/v1/deployer/status", nil)
	req.Header.Set("Authorization", "Bearer admin")
	out := httptest.NewRecorder()
	handler.ServeHTTP(out, req)
	if out.Code != http.StatusOK {
		t.Fatalf("cached status HTTP %d", out.Code)
	}
	if healthCalls.Load() != 1 || capCalls.Load() != 1 {
		t.Fatalf("cached status triggered extra probe: health=%d cap=%d", healthCalls.Load(), capCalls.Load())
	}

	// Repair invalidates the cached status so the next status request re-probes.
	repairReq := httptest.NewRequest(http.MethodPost, "/api/v1/deployer/repair", nil)
	repairReq.Header.Set("Authorization", "Bearer admin")
	repairOut := httptest.NewRecorder()
	handler.ServeHTTP(repairOut, repairReq)

	req2 := httptest.NewRequest(http.MethodGet, "/api/v1/deployer/status", nil)
	req2.Header.Set("Authorization", "Bearer admin")
	out2 := httptest.NewRecorder()
	handler.ServeHTTP(out2, req2)
	if out2.Code != http.StatusOK {
		t.Fatalf("post-repair status HTTP %d", out2.Code)
	}
	if healthCalls.Load() != 2 || capCalls.Load() != 2 {
		t.Fatalf("repair did not invalidate deployer status cache: health=%d cap=%d", healthCalls.Load(), capCalls.Load())
	}
}
