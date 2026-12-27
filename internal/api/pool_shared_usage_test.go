package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/core"
)

func TestSharedPoolUsageComparesBeforeAndAfter(t *testing.T) {
	shared := sharedPool()
	shared.AllowedRepositories = []string{"acme/app", "acme/web"}
	old := dedicatedPool("ded-app", "acme/app")
	old.ScaleSetDisabled = true
	publisher := dedicatedPool("pub-app", "acme/app")
	publisher.ScaleSetName, publisher.Labels, publisher.Isolation = publisherScaleSetName, []string{publisherScaleSetName}, core.IsolationContainerDinD
	svc, db, _ := migrationService(t, map[int64][]string{42: shared.AllowedRepositories}, shared, old, publisher)
	svc.recordListenerReport(shared.ID, "ready", "", &listenerJobs{Available: 3, ObservedAt: time.Now()})

	now := time.Now().UTC()
	add := func(id string, pool core.RunnerPool, repo string, ago, wait time.Duration, state core.WorkerState) {
		t.Helper()
		start := now.Add(-ago)
		wk := core.Worker{ID: id, PoolID: pool.ID, Scope: pool.Scope, Repository: repo, State: state,
			QueuedAt: start.Add(-wait), StartedAt: start, CreatedAt: start.Add(-wait), HostID: "none"}
		if state == core.WorkerDeleted {
			wk.CompletedAt = start.Add(30 * time.Minute)
		}
		if err := db.UpsertWorker(t.Context(), wk); err != nil {
			t.Fatal(err)
		}
	}
	day := 24 * time.Hour
	add("before-1", old, "", 5*day, 100*time.Second, core.WorkerDeleted)
	add("before-2", old, "", 4*day, 300*time.Second, core.WorkerDeleted)
	add("other-class", publisher, "", 4*day, 999*time.Second, core.WorkerDeleted)
	add("too-old", old, "", 12*day, 999*time.Second, core.WorkerDeleted)
	add("after-1", shared, "acme/app", 3*day, 10*time.Second, core.WorkerDeleted)
	add("after-2", shared, "acme/app", time.Hour, 20*time.Second, core.WorkerBusy)
	add("rolled-back", old, "", 2*day, 999*time.Second, core.WorkerDeleted)

	get := func(query string, want int) sharedPoolUsageResponse {
		t.Helper()
		res := httptest.NewRecorder()
		svc.Handler().ServeHTTP(res, httptest.NewRequest(http.MethodGet, "/api/v1/github/organization-pools/usage"+query, nil))
		var out sharedPoolUsageResponse
		if res.Code != want || json.Unmarshal(res.Body.Bytes(), &out) != nil {
			t.Fatalf("status=%d body=%s", res.Code, res.Body.String())
		}
		return out
	}
	get("?window=1y", 400)
	out := get("", 200)
	if len(out.Pools) != 1 {
		t.Fatalf("pools %+v", out.Pools)
	}
	p := out.Pools[0]
	if p.EligibleRepositories != 2 || p.MaxConcurrency != 2 || p.Demand.RunningJobs != 1 || p.Demand.AvailableJobs == nil || *p.Demand.AvailableJobs != 3 {
		t.Fatalf("demand %+v", p)
	}
	if p.Before.StartedJobs != 2 || *p.Before.QueueWait.P50Seconds != 100 || *p.Before.QueueWait.P95Seconds != 300 || *p.Before.QueueWait.MeanSeconds != 200 || p.Before.JobHours != 1 {
		t.Fatalf("before %+v", p.Before)
	}
	if p.After.StartedJobs != 2 || *p.After.QueueWait.P50Seconds != 10 || *p.After.QueueWait.P95Seconds != 20 {
		t.Fatalf("after %+v", p.After)
	}
	web := p.Repositories[1]
	if web.Repository != "acme/web" || web.SharedSince != nil || web.Before.QueueWait.P95Seconds != nil || web.After.StartedJobs != 0 {
		t.Fatalf("repository without jobs %+v", web)
	}
	// Unknown demand is not zero demand.
	svc.setScaleSetStatus(shared.ID, "error", "down")
	if got := get("?window=30d", 200).Pools[0]; got.Demand.AvailableJobs != nil {
		t.Fatalf("stale demand reported: %+v", got.Demand)
	}
}
