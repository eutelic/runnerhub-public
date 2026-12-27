package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/store"
)

// The responses of a pool that never opted in to a reserve are pinned. They
// were recorded before the adaptive policy existed.
func TestPoolWithoutReserveKeepsItsResponses(t *testing.T) {
	db, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.UpsertPool(t.Context(), core.RunnerPool{
		ID: "p", Name: "pool", Scope: core.GitHubScope{Kind: core.ScopeRepository, Owner: "acme", Repository: "app"},
		Labels: []string{"runnerhub"}, Isolation: core.IsolationContainerTrusted, MaxConcurrency: 2, RunnerGroupID: 1,
		GitHubInstallationID: 3,
	}); err != nil {
		t.Fatal(err)
	}
	handler := (&Service{Store: db, Catalog: apiFakeCatalog{}}).Handler()
	for path, want := range map[string]string{
		"/api/v1/pools/p/health": `{"poolId":"p","onlineHosts":0,"activeWorkers":0,"busyWorkers":0,"provisioningWorkers":0,"readyIdleWorkers":0,"unconfirmedWorkers":0,"readyIdleReserved":{},"capacityLimit":0,"healthy":false,"reasons":["no recently online hosts"],"warmSlots":0,"warmAllowed":false}`,
		"/api/v1/pools/health":   `[{"poolId":"p","onlineHosts":0,"activeWorkers":0,"busyWorkers":0,"provisioningWorkers":0,"readyIdleWorkers":0,"unconfirmedWorkers":0,"readyIdleReserved":{},"capacityLimit":0,"healthy":false,"reasons":["no recently online hosts"],"warmSlots":0,"warmAllowed":false}]`,
		"/api/v1/pools":          `[{"trustClass":"trusted","id":"p","name":"pool","scope":{"kind":"repository","owner":"acme","repository":"app"},"labels":["runnerhub"],"isolation":"container-trusted","resources":{},"minIdle":0,"maxConcurrency":2,"runnerGroupId":1,"githubInstallationId":3,"learningResetAt":"0001-01-01T00:00:00Z"}]`,
	} {
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
		if got := strings.TrimSpace(w.Body.String()); w.Code != http.StatusOK || got != want {
			t.Errorf("%s: %d\n%s\nwant\n%s", path, w.Code, got, want)
		}
	}
}
