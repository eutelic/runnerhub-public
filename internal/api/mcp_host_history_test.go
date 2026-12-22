package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/store"
)

// Deleted workers are absent from the placement snapshot but their retained
// diagnostics must still appear in host history.
func TestMCPHostDiagnosticsKeepsDeletedWorkerEvidence(t *testing.T) {
	ctx := context.Background()
	db, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	now := time.Now().UTC()
	if err := db.UpsertHost(ctx, core.Host{ID: "host-1", Provider: "docker", State: core.HostOnline, LastSeenAt: now,
		Capacity: core.Resources{CPUMillis: 4000, MemoryBytes: 4 << 30}}); err != nil {
		t.Fatal(err)
	}
	if err := db.UpsertWorker(ctx, core.Worker{ID: "w-deleted", HostID: "host-1", ProviderID: "docker", State: core.WorkerDeleted,
		CreatedAt: now.Add(-time.Hour), UpdatedAt: now, ProviderOOMKilled: true, ProviderDiagnostics: "killed: out of memory"}); err != nil {
		t.Fatal(err)
	}
	res := httptest.NewRecorder()
	(&Service{Store: db}).Handler().ServeHTTP(res, httptest.NewRequest(http.MethodGet, "/api/v1/mcp/hosts/host-1/diagnostics", nil))
	if res.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", res.Code, res.Body.String())
	}
	var body mcpHostDiagnosticsResponse
	if err := json.Unmarshal(res.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if len(body.RecentWorkers) != 1 || body.RecentWorkers[0].WorkerID != "w-deleted" ||
		!body.RecentWorkers[0].OOMKilled || !body.RecentWorkers[0].DiagnosticsRetained {
		t.Fatalf("deleted worker evidence missing: %+v", body.RecentWorkers)
	}
}
