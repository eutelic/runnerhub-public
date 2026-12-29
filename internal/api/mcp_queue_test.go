package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/fleet"
	"github.com/eutelic/runnerhub/internal/githubqueue"
	"github.com/eutelic/runnerhub/internal/githubrunner"
	"github.com/eutelic/runnerhub/internal/store"
)

type queueTestBackend struct {
	apiFakeGH
	mu    sync.Mutex
	calls map[string]int
}

type installationCheckFunc func(context.Context, core.GitHubScope, int64) error

func (f installationCheckFunc) CheckInstallationActionsRead(ctx context.Context, scope core.GitHubScope, installationID int64) error {
	return f(ctx, scope, installationID)
}

func TestMCPGitHubAccessRequiresVerifiedPoolInstallations(t *testing.T) {
	checks := map[int64]int{}
	checker := installationCheckFunc(func(_ context.Context, scope core.GitHubScope, installationID int64) error {
		if scope != (core.GitHubScope{Kind: core.ScopeRepository, Owner: "acme", Repository: "app"}) {
			t.Errorf("incorrect repository scope: %+v", scope)
		}
		checks[installationID]++
		if installationID == 42 {
			return &githubrunner.QueueFailure{Code: "github-actions-permission", Message: "Grant Actions: read in the GitHub App settings."}
		}
		return nil
	})
	pools := []core.RunnerPool{
		{ID: "denied", GitHubInstallationID: 42},
		{ID: "denied-other-pool", GitHubInstallationID: 42},
		{ID: "missing"},
		{ID: "verified", GitHubInstallationID: 88},
	}
	report := checkMCPGitHubRepository(t.Context(), checker, "acme/app", pools)
	if report.ActionsRead != "partial" || report.Pools[0].AccessStatus != "denied" ||
		report.Pools[0].Error == nil || report.Pools[0].Error.Code != "github-actions-permission" ||
		report.Pools[2].AccessStatus != "not-configured" || report.Pools[3].AccessStatus != "verified" {
		t.Fatalf("expected partial Actions access: %+v", report)
	}
	if checks[42] != 1 || checks[88] != 1 || checks[0] != 0 {
		t.Fatalf("incorrect installation checks: %v", checks)
	}
	report = checkMCPGitHubRepository(t.Context(), checker, "acme/app", pools[:3])
	if report.ActionsRead != "unavailable" || report.Error == nil {
		t.Fatalf("expected unavailable Actions access: %+v", report)
	}
}

func (b *queueTestBackend) LiveQueue(_ context.Context, scope core.GitHubScope) (githubqueue.QueuedJobsReport, error) {
	b.mu.Lock()
	b.calls[scope.Repository]++
	b.mu.Unlock()
	if scope.Repository == "denied" {
		return githubqueue.QueuedJobsReport{}, &githubrunner.QueueFailure{Code: "github-actions-permission", Message: "Actions permission missing."}
	}
	if scope.Repository == "limited" {
		return githubqueue.QueuedJobsReport{}, &githubrunner.QueueFailure{Code: "github-rate-limited", Message: "Try later.", RetryAt: time.Now().Add(time.Minute)}
	}
	return githubqueue.QueuedJobsReport{Jobs: []githubqueue.QueuedJob{
		{ID: 7, Status: "queued", Labels: []string{"runnerhub"}},
		{ID: 8, Status: "waiting", Labels: []string{"ubuntu-latest"}},
	}}, nil
}

func TestMCPLiveQueueUsesConfiguredRepoScopeAndPerRepoEvidence(t *testing.T) {
	st, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := t.Context()
	put := func(id, repository string, allowed ...string) {
		t.Helper()
		scope := core.GitHubScope{Kind: core.ScopeRepository, Owner: "Acme", Repository: repository}
		if repository == "" {
			scope.Kind = core.ScopeOrganization
		}
		if err := st.UpsertPool(ctx, core.RunnerPool{
			ID: id, Scope: scope, ScaleSetName: "runnerhub", MaxConcurrency: 2, AllowedRepositories: allowed,
		}); err != nil {
			t.Fatal(err)
		}
	}
	put("direct", "app")
	put("org", "", "acme/APP", "acme/denied", "acme/limited", "another/outside")
	for i := range queuePageSize {
		put(fmt.Sprintf("pool-%d", i), fmt.Sprintf("page-%d", i))
	}
	backend := &queueTestBackend{calls: make(map[string]int)}
	service := &Service{Store: st, GitHub: backend}
	service.setScaleSetStatus("direct", "ready", "")
	h := service.Handler()
	get := func(query string, want int) mcpQueueResponse {
		t.Helper()
		resp := httptest.NewRecorder()
		h.ServeHTTP(resp, httptest.NewRequest(http.MethodGet, "/api/v1/mcp/live-queue"+query, nil))
		if resp.Code != want {
			t.Fatalf("GET %s returned %d: %s", query, resp.Code, resp.Body)
		}
		var report mcpQueueResponse
		if want == http.StatusOK && json.Unmarshal(resp.Body.Bytes(), &report) != nil {
			t.Fatalf("invalid queue report: %s", resp.Body)
		}
		return report
	}
	all := get("", http.StatusOK)
	if all.Complete || all.TotalRepos != queuePageSize+3 || len(all.Repositories) != queuePageSize || all.NextCursor == "" {
		t.Fatalf("unexpected first page: %+v", all)
	}
	app, denied, limited := all.Repositories[0], all.Repositories[1], all.Repositories[2]
	if app.Repository != "acme/app" || len(app.Evidence) != 2 || len(app.Evidence[0].CandidatePools) != 2 || len(app.Evidence[1].CandidatePools) != 0 {
		t.Fatalf("unexpected pool evidence: %+v", app)
	}
	if denied.Error == nil || denied.Error.Code != "github-actions-permission" || limited.Error == nil || limited.Error.RetryAt.IsZero() {
		t.Fatalf("missing per-repo errors: denied=%+v limited=%+v", denied, limited)
	}
	page2 := get("?cursor="+all.NextCursor, http.StatusOK)
	if len(page2.Repositories) != 3 || page2.NextCursor != "" {
		t.Fatalf("unexpected final page: %+v", page2)
	}
	single := get("?repository=Acme/APP", http.StatusOK)
	if len(single.Repositories) != 1 || !single.Complete || backend.calls["app"] != 1 {
		t.Fatalf("expected one cached repository: %+v calls=%v", single, backend.calls)
	}
	get("?repository=another/outside", http.StatusNotFound)
	if backend.calls["outside"] != 0 {
		t.Fatal("out-of-scope repo was inspected")
	}
}

func TestMCPWorkerDetailUsesExactIDAndOmitsRawDiagnostics(t *testing.T) {
	st, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	const secret = "fixture-secret"
	worker := core.Worker{
		ID: "worker-one", Repository: "acme/app", WorkflowRunID: 123, JobID: strconv.Itoa(23),
		ProviderDiagnostics: "permission denied " + secret, FailureReason: secret, ProviderHandle: secret,
		CreatedAt: time.Now().UTC(), State: core.WorkerFailed,
	}
	if err := st.UpsertWorker(t.Context(), worker); err != nil {
		t.Fatal(err)
	}
	h := (&Service{Store: st}).Handler()
	resp := httptest.NewRecorder()
	h.ServeHTTP(resp, httptest.NewRequest(http.MethodGet, "/api/v1/mcp/workers/worker-one", nil))
	body := resp.Body.String()
	if resp.Code != http.StatusOK || strings.Contains(body, secret) || !strings.Contains(body, "/actions/runs/123/job/23") || !strings.Contains(body, "permission denial") {
		t.Fatalf("unexpected worker response: %d %s", resp.Code, body)
	}
	resp = httptest.NewRecorder()
	h.ServeHTTP(resp, httptest.NewRequest(http.MethodGet, "/api/v1/mcp/workers/worker", nil))
	if resp.Code != http.StatusNotFound {
		t.Fatalf("partial worker ID matched: %d", resp.Code)
	}
}

func TestQueuePickupCapacity(t *testing.T) {
	now := time.Now().UTC()
	for _, tc := range []struct {
		name              string
		state             core.HostState
		cpu               int64
		busy, maintenance bool
		want              string
	}{
		{"no heartbeat", core.HostOffline, 1000, false, false, "offline"},
		{"drain", core.HostDraining, 1000, false, false, "draining"},
		{"too small", core.HostOnline, 500, false, false, "too-large"},
		{"full", core.HostOnline, 1000, true, false, "full"},
		{"maintenance", core.HostOnline, 1000, false, true, ""},
		{"room", core.HostOnline, 1000, false, false, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, err := store.OpenSQLite(":memory:")
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			ctx := t.Context()
			pool := core.RunnerPool{ID: "p", Scope: core.GitHubScope{Kind: core.ScopeRepository, Owner: "acme", Repository: "app"}, ScaleSetName: "runnerhub", GitHubInstallationID: 7, Resources: core.Resources{CPUMillis: 1000}, Isolation: core.IsolationContainerTrusted}
			if err := db.UpsertPool(ctx, pool); err != nil {
				t.Fatal(err)
			}
			host := core.Host{ID: "host", Provider: "docker", State: tc.state, LastSeenAt: now, Capacity: core.Resources{CPUMillis: tc.cpu}}
			if tc.state == core.HostOffline {
				host.LastSeenAt = now.Add(-time.Hour)
			}
			if err := db.UpsertHost(ctx, host); err != nil {
				t.Fatal(err)
			}
			if tc.busy {
				if err := db.UpsertWorker(ctx, core.Worker{ID: "w", PoolID: "other", HostID: host.ID, State: core.WorkerBusy, Resources: pool.Resources}); err != nil {
					t.Fatal(err)
				}
			}
			if err := db.SetMaintenance(ctx, store.MaintenanceState{Paused: tc.maintenance}); err != nil {
				t.Fatal(err)
			}
			svc := &Service{Store: db, GitHub: &queueTestBackend{calls: map[string]int{}}}
			svc.setScaleSetStatus(pool.ID, "ready", "")
			server := httptest.NewServer(svc.Handler())
			defer server.Close()
			for _, path := range []string{"/api/v1/mcp/live-queue", "/api/v1/pools/health"} {
				resp, err := server.Client().Get(server.URL + path)
				if err != nil {
					t.Fatal(err)
				}
				defer resp.Body.Close()
				var rows []fleet.Health
				if strings.Contains(path, "mcp") {
					var report mcpQueueResponse
					if err := json.NewDecoder(resp.Body).Decode(&report); err != nil {
						t.Fatal(err)
					}
					rows = append(rows, *report.Repositories[0].Evidence[0].CandidatePools[0].Capacity)
				} else if err := json.NewDecoder(resp.Body).Decode(&rows); err != nil {
					t.Fatal(err)
				}
				if len(rows) != 1 || rows[0].HostBlocker != tc.want || rows[0].MaintenancePaused != tc.maintenance {
					t.Errorf("%s: %+v", path, rows)
				}
			}
		})
	}
}
