package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/eutelic/runnerhub/internal/auth"
)

// A control plane with the TrueNAS redeployer turned off has no bootstrap
// manager. Every route must say so instead of failing.
func TestDeployerRoutesWhenTurnedOff(t *testing.T) {
	svc := &Service{}
	owner := auth.Principal{Name: "owner", Role: auth.RoleAdmin}
	viewer := auth.Principal{Name: "viewer", Role: auth.RoleViewer}
	for _, tc := range []struct {
		name    string
		handler http.HandlerFunc
		as      auth.Principal
		status  int
		body    string
	}{
		{"status", svc.deployerStatus, owner, http.StatusOK, `"disabled":true`},
		{"status for a viewer", svc.deployerStatus, viewer, http.StatusForbidden, "turned off"},
		{"mcp status", svc.mcpDeployerStatus, owner, http.StatusOK, `"disabled":true`},
		{"install", svc.installDeployer, owner, http.StatusServiceUnavailable, "turned off"},
		{"repair", svc.repairDeployer, owner, http.StatusServiceUnavailable, "turned off"},
		{"apps", svc.deployerApps, owner, http.StatusServiceUnavailable, "turned off"},
		{"enable app", svc.setDeployerApp, owner, http.StatusServiceUnavailable, "turned off"},
		{"redeploy app", svc.redeployApp, owner, http.StatusServiceUnavailable, "turned off"},
		{"automatic redeploy", svc.configureAutoPublishing, owner, http.StatusServiceUnavailable, "turned off"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{}`))
			req = req.WithContext(auth.WithPrincipal(req.Context(), tc.as))
			rec := httptest.NewRecorder()
			tc.handler(rec, req)
			if rec.Code != tc.status || !strings.Contains(rec.Body.String(), tc.body) {
				t.Fatalf("got %d %s, want %d with %s", rec.Code, rec.Body, tc.status, tc.body)
			}
		})
	}
}
