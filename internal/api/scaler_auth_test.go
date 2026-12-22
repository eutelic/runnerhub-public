package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/eutelic/runnerhub/internal/auth"
	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/mcpaccess"
	"github.com/eutelic/runnerhub/internal/store"
)

func TestScalerPrincipalFailsEveryAdminGate(t *testing.T) {
	st, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	registry, err := mcpaccess.New(filepath.Join(t.TempDir(), "mcp_access.json"))
	if err != nil {
		t.Fatal(err)
	}

	pool := core.RunnerPool{
		ID:             "pool-1",
		Name:           "pool-1",
		Scope:          core.GitHubScope{Kind: core.ScopeRepository, Owner: "acme", Repository: "app"},
		Isolation:      core.IsolationContainerTrusted,
		Resources:      core.Resources{CPUMillis: 1000, MemoryBytes: 1 << 30},
		MaxConcurrency: 1,
	}
	if err := st.UpsertPool(context.Background(), pool); err != nil {
		t.Fatal(err)
	}

	mgr := auth.New(auth.Config{
		APIKeys: auth.ParseKeys("scaler-secret:scaler:listener,admin-secret:admin:admin"),
	})
	svc := &Service{Store: st, Auth: mgr, MCP: registry}
	h := svc.Handler()
	scaler := auth.Principal{Name: "listener", Role: auth.RoleScaler}

	req := httptest.NewRequest(http.MethodPatch, "/api/v1/pools/pool-1/resources", strings.NewReader(`{"minIdle":1}`))
	req.SetPathValue("id", "pool-1")
	req = req.WithContext(auth.WithPrincipal(req.Context(), scaler))
	if svc.canEditWarmSettings(req) {
		t.Fatal("canEditWarmSettings allowed scaler principal")
	}

	warmRec := httptest.NewRecorder()
	svc.updatePoolResources(warmRec, req)
	if warmRec.Code != http.StatusForbidden {
		t.Fatalf("updatePoolResources direct scaler returned %d, want 403", warmRec.Code)
	}

	warmMWReq := httptest.NewRequest(http.MethodPatch, "/api/v1/pools/pool-1/resources", strings.NewReader(`{"minIdle":1}`))
	warmMWReq.RemoteAddr = "10.0.0.5:1234"
	warmMWReq.Header.Set("Authorization", "Bearer scaler-secret")
	warmMWRec := httptest.NewRecorder()
	h.ServeHTTP(warmMWRec, warmMWReq)
	if warmMWRec.Code != http.StatusForbidden {
		t.Fatalf("updatePoolResources middleware scaler returned %d, want 403", warmMWRec.Code)
	}

	adminRoutes := []struct {
		name    string
		method  string
		path    string
		body    string
		handler func(http.ResponseWriter, *http.Request)
	}{
		{"mcpWorkerApprovalList", http.MethodGet, "/api/v1/mcp/worker-approvals", ``, svc.mcpWorkerApprovalList},
		{"pauseMaintenance", http.MethodPost, "/api/v1/maintenance/pause", `{}`, svc.pauseMaintenance},
		{"resumeMaintenance", http.MethodPost, "/api/v1/maintenance/resume", `{}`, svc.resumeMaintenance},
		{"configureAutoPublishing", http.MethodPost, "/api/v1/deployer/apps/demo/automatic", `{}`, svc.configureAutoPublishing},
		{"archiveHost", http.MethodPost, "/api/v1/hosts/h1/archive", `{}`, svc.archiveHost},
		{"updateFleetAlert", http.MethodPost, "/api/v1/fleet-alerts/a1/ack", `{}`, svc.updateFleetAlert},
		{"testFleetAlertDelivery", http.MethodPost, "/api/v1/fleet-alert-delivery/test", `{}`, svc.testFleetAlertDelivery},
		{"revokeHostCredentials", http.MethodPost, "/api/v1/hosts/h1/revoke-credentials", `{}`, svc.revokeHostCredentials},
		{"hostAgentUpdateOperation", http.MethodGet, "/api/v1/hosts/h1/update-agent", ``, svc.hostAgentUpdateOperation},
		{"startHostBootstrapOperation", http.MethodPost, "/api/v1/hosts/bootstrap-operations", `{}`, svc.startHostBootstrapOperation},
		{"getHostOperation", http.MethodGet, "/api/v1/operations/op1", ``, svc.getHostOperation},
		{"listHostOperations", http.MethodGet, "/api/v1/operations", ``, svc.listHostOperations},
		{"hostPortPreflight", http.MethodPost, "/api/v1/hosts/h1/port-preflight", `{}`, svc.hostPortPreflight},
		{"scanSSHHostKey", http.MethodPost, "/api/v1/hosts/ssh-fingerprints", `{}`, svc.scanSSHHostKey},
		{"bootstrapHost", http.MethodPost, "/api/v1/hosts/bootstrap", `{}`, svc.bootstrapHost},
		{"reconcileGitHubCompletedWorker", http.MethodPost, "/api/v1/workers/w1/reconcile-github", `{}`, svc.reconcileGitHubCompletedWorker},
		{"updateAgent", http.MethodPost, "/api/v1/hosts/h1/update-agent", `{}`, svc.updateAgent},
		{"deployerApps", http.MethodGet, "/api/v1/deployer/apps", ``, svc.deployerApps},
		{"setDeployerApp", http.MethodPost, "/api/v1/deployer/apps/demo/enabled", `{}`, svc.setDeployerApp},
		{"redeployApp", http.MethodPost, "/api/v1/deployer/apps/demo/redeploy", `{}`, svc.redeployApp},
		{"agentUpdatePreflight", http.MethodGet, "/api/v1/hosts/h1/agent-update-preflight", ``, svc.agentUpdatePreflight},
		{"assignSharedMachinePlacementDomain", http.MethodPost, "/api/v1/hosts/shared-machines/g1/placement-domain", `{}`, svc.assignSharedMachinePlacementDomain},
		{"deployerStatus", http.MethodGet, "/api/v1/deployer/status", ``, svc.deployerStatus},
		{"installDeployer", http.MethodPost, "/api/v1/deployer/install", `{}`, svc.installDeployer},
		{"repairDeployer", http.MethodPost, "/api/v1/deployer/repair", `{}`, svc.repairDeployer},
		{"mcpConnections", http.MethodGet, "/mcp/connections", ``, svc.mcpConnections},
		{"onboardingPreflight", http.MethodPost, "/api/v1/onboarding/preflight", `{"repository":"acme/app"}`, svc.onboardingPreflight},
	}

	for _, tc := range adminRoutes {
		t.Run(tc.name, func(t *testing.T) {
			// Direct handler invocation with scaler principal in context
			// (simulates a scaler route or helper bypass without middleware).
			directReq := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
			directReq.RemoteAddr = "10.0.0.5:1234"
			directReq.Header.Set("Authorization", "Bearer scaler-secret")
			directReq = directReq.WithContext(auth.WithPrincipal(directReq.Context(), scaler))
			directRec := httptest.NewRecorder()
			tc.handler(directRec, directReq)
			if directRec.Code != http.StatusForbidden {
				t.Fatalf("%s direct handler with scaler returned %d, want 403", tc.name, directRec.Code)
			}

			// Full router/middleware invocation with a scaler bearer key.
			mwReq := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
			mwReq.RemoteAddr = "10.0.0.5:1234"
			mwReq.Header.Set("Authorization", "Bearer scaler-secret")
			mwRec := httptest.NewRecorder()
			h.ServeHTTP(mwRec, mwReq)
			if mwRec.Code != http.StatusForbidden {
				t.Fatalf("%s middleware with scaler returned %d, want 403", tc.name, mwRec.Code)
			}
		})
	}
}
