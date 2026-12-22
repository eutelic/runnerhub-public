package api

import (
	"context"
	"encoding/json"
	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/scheduler"
	"github.com/eutelic/runnerhub/internal/store"
	"net/http/httptest"
	"testing"
)

func TestDashboardAPIsUseSchedulerReservations(t *testing.T) {
	st, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := context.Background()
	host := core.Host{ID: "h", State: core.HostOnline, Provider: "docker", Capacity: core.Resources{CPUMillis: 8000}}
	if err = st.UpsertHost(ctx, host); err != nil {
		t.Fatal(err)
	}
	worker := core.Worker{ID: "w", HostID: "h", ProviderID: "docker", State: core.WorkerCompleted, ProviderHandle: "pending-delete", Isolation: core.IsolationContainerDinD, Resources: core.Resources{CPUMillis: 2000, MemoryBytes: 1 << 30}}
	if err = st.UpsertWorker(ctx, worker); err != nil {
		t.Fatal(err)
	}
	svc := &Service{Store: st}
	response := httptest.NewRecorder()
	svc.Handler().ServeHTTP(response, httptest.NewRequest("GET", "/api/v1/hosts", nil))
	if response.Code != 200 {
		t.Fatalf("hosts=%d %s", response.Code, response.Body)
	}
	var hosts []struct {
		core.Host
		Accounting scheduler.HostAccounting `json:"accounting"`
	}
	if err = json.Unmarshal(response.Body.Bytes(), &hosts); err != nil {
		t.Fatal(err)
	}
	if len(hosts) != 1 || hosts[0].ID != "h" || hosts[0].Accounting.Reserved != scheduler.EffectiveWorkerResources(worker) {
		t.Fatalf("hosts=%+v", hosts)
	}
	response = httptest.NewRecorder()
	svc.Handler().ServeHTTP(response, httptest.NewRequest("GET", "/api/v1/workers?excludeDeleted=true", nil))
	if response.Code != 200 {
		t.Fatalf("workers=%d %s", response.Code, response.Body)
	}
	var workers []struct {
		core.Worker
		Reserved core.Resources `json:"reservedResources"`
	}
	if err = json.Unmarshal(response.Body.Bytes(), &workers); err != nil {
		t.Fatal(err)
	}
	if len(workers) != 1 || workers[0].ID != "w" || workers[0].Reserved != hosts[0].Accounting.Reserved {
		t.Fatalf("workers=%+v", workers)
	}
}
