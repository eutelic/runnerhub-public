package api

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/scheduler"
	"github.com/eutelic/runnerhub/internal/store"
)

// The wait after failed starts ends within a minute, so it must not reject
// settings while someone is fixing the pool.
func TestSavingAProfileIgnoresTheWaitAfterFailedStarts(t *testing.T) {
	db, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	now := time.Now().UTC()
	pool := core.RunnerPool{ID: "p", Image: "runner:1", Isolation: core.IsolationContainerTrusted, MaxConcurrency: 1,
		Resources: core.Resources{CPUMillis: 1000, MemoryBytes: 1 << 30}}
	if err := db.UpsertHost(t.Context(), core.Host{ID: "h", Name: "h", Provider: "docker", State: core.HostOnline, LastSeenAt: now,
		Tags: map[string]string{"isolation.container-trusted": "true"}, Capacity: core.Resources{CPUMillis: 4000, MemoryBytes: 8 << 30}}); err != nil {
		t.Fatal(err)
	}
	zero := 0
	for i, id := range []string{"one", "two", "three"} {
		at := now.Add(time.Duration(i-3) * 10 * time.Second)
		if err := db.UpsertWorker(t.Context(), core.Worker{ID: id, PoolID: pool.ID, Image: pool.Image, HostID: "h", Isolation: pool.Isolation,
			State: core.WorkerDeleted, GitHubRunnerID: int64(i + 1), CreatedAt: at.Add(-5 * time.Second),
			RegistrationStartedAt: at.Add(-3 * time.Second), FailedAt: at, UpdatedAt: at, ProviderExitCode: &zero}); err != nil {
			t.Fatal(err)
		}
	}
	hosts, _, err := db.PlacementSnapshot(t.Context())
	if err != nil || scheduler.RunnerStartRetryReason(hosts[0], pool) == "" {
		t.Fatalf("the host is not waiting, err=%v", err)
	}
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost, "/api/v1/github/profile", nil)
	if _, ok := (&Service{Store: db}).checkRunnerProfileHosts(w, r, pool, false, ""); !ok {
		t.Fatalf("save refused: %s", w.Body)
	}
}
