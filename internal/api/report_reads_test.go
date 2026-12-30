package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/agent"
	"github.com/eutelic/runnerhub/internal/agenthub"
	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/provider"
	"github.com/eutelic/runnerhub/internal/scheduler"
	"github.com/eutelic/runnerhub/internal/store"
)

// busyReports acts as if another report had the connection for reports.
type busyReports struct {
	*store.SQLite
	reads int
}

func (b *busyReports) ListWorkersForReport(ctx context.Context, _ time.Time) ([]core.Worker, error) {
	b.reads++
	return nil, context.DeadlineExceeded
}

func (b *busyReports) QueryWorkerHistory(ctx context.Context, _ store.WorkerHistoryQuery) (store.WorkerHistoryPage, error) {
	b.reads++
	return store.WorkerHistoryPage{}, context.DeadlineExceeded
}

func TestNewJobsDoNotWaitForReports(t *testing.T) {
	db, err := store.OpenSQLite(filepath.Join(t.TempDir(), "runnerhub.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	const enrollment = "0123456789abcdef"
	hub, err := agenthub.New(db, enrollment, "0123456789abcdef0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	resources := core.Resources{CPUMillis: 1000, MemoryBytes: 1 << 30}
	if _, err := hub.Enroll(t.Context(), enrollment, agent.EnrollRequest{Name: "host", Provider: "docker", Capabilities: provider.Capabilities{
		Provider: "docker", Capacity: resources, IsolationModes: []core.IsolationMode{core.IsolationContainerTrusted},
		Labels: map[string]string{"isolation.container-trusted": "true"},
	}}); err != nil {
		t.Fatal(err)
	}
	if err := db.UpsertPool(t.Context(), core.RunnerPool{ID: "pool", Name: "pool", Scope: core.GitHubScope{Kind: core.ScopeRepository, Owner: "acme", Repository: "app"},
		MaxConcurrency: 1, Isolation: core.IsolationContainerTrusted, Resources: resources}); err != nil {
		t.Fatal(err)
	}
	st := &busyReports{SQLite: db}
	handler := (&Service{Store: st, Hub: hub, Catalog: apiFakeCatalog{}, Scheduler: scheduler.Scheduler{Store: st}, AdmissionFairness: true}).Handler()
	call := func(method, path, body string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, httptest.NewRequest(method, path, strings.NewReader(body)))
		return w
	}
	if w := call(http.MethodPost, "/api/v1/pools/pool/scale-admission", `{"target":1}`); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"healthy":true`) {
		t.Fatalf("admission: status=%d: %s", w.Code, w.Body)
	}
	runner := `{"runnerName":"jit-1","githubRunnerId":11,"jitConfig":"` + encodeTestScaleJITConfig(t, 11, "jit-1", 1, "https://github.com/acme/app") + `","requireDemand":true}`
	if w := call(http.MethodPost, "/api/v1/pools/pool/scale-workers", runner); w.Code >= 300 {
		t.Fatalf("new worker: status=%d: %s", w.Code, w.Body)
	}
	if st.reads != 0 {
		t.Fatalf("starting a job made %d report reads", st.reads)
	}
	if call(http.MethodGet, "/api/v1/latency?window=30d", ""); st.reads != 1 {
		t.Fatalf("the latency view made %d report reads, want 1", st.reads)
	}
}
