package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/eutelic/runnerhub/internal/auth"
	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/githubrunner"
	"github.com/eutelic/runnerhub/internal/store"
)

const orgRoute = "/api/v1/github/organization-pools"
const orgEnable = `{"organization":"acme","installationId":7,"runnerGroupId":42,"allowedRepositories":["acme/app"],"enabled":true}`
const orgDisable = `{"organization":"acme","enabled":false}`

func sharedPool() core.RunnerPool {
	return core.RunnerPool{
		ID: "pool-org", Name: "org-acme", Scope: core.GitHubScope{Kind: core.ScopeOrganization, Owner: "acme"},
		ScaleSetName: "runnerhub", Labels: []string{"runnerhub"}, RunnerGroupID: 42, GitHubInstallationID: 7,
		Isolation: core.IsolationContainerTrusted, AllowedRepositories: []string{"acme/app"}, MaxConcurrency: 2,
		Resources: core.Resources{CPUMillis: 500, MemoryBytes: 1 << 30},
	}
}

func sharedCatalog() orgPoolCatalog {
	return orgPoolCatalog{
		group: githubrunner.RunnerGroup{ID: 42, Name: "Shared", Visibility: "selected"},
		repos: []githubrunner.Repository{{ID: 5, FullName: "acme/app", Private: true}},
	}
}

func orgRequest(t *testing.T, svc *Service, path, body string, want int) string {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	orgOwnerSession(req)
	res := httptest.NewRecorder()
	svc.Handler().ServeHTTP(res, req)
	if res.Code != want {
		t.Fatalf("%s status=%d want=%d response=%s", path, res.Code, want, res.Body.String())
	}
	return res.Body.String()
}

func orgConfigs(t *testing.T, svc *Service, want int) []scaleSetConfigResponse {
	t.Helper()
	res := httptest.NewRecorder()
	svc.Handler().ServeHTTP(res, httptest.NewRequest(http.MethodGet, "/api/v1/scalesets/configs", nil))
	var cfg []scaleSetConfigResponse
	if err := json.Unmarshal(res.Body.Bytes(), &cfg); err != nil || res.Code != http.StatusOK || len(cfg) != want {
		t.Fatalf("configs=%s want=%d err=%v", res.Body.String(), want, err)
	}
	return cfg
}

func orgDiscovery(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/user/installations":
		fmt.Fprint(w, `{"installations":[{"id":7,"account":{"login":"acme","type":"Organization"}}]}`)
	case "/user/installations/7/repositories":
		fmt.Fprint(w, `{"repositories":[{"id":5,"full_name":"acme/app","private":true},{"id":6,"full_name":"acme/public","private":false}]}`)
	default:
		http.NotFound(w, r)
	}
}

func TestOrganizationPreflightRestartDrainAndRollback(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "controller.db")
	open := func() *store.SQLite {
		db, err := store.OpenSQLite(path)
		if err != nil {
			t.Fatal(err)
		}
		return db
	}
	db := open()
	mgr := newPreflightGitHubManager(t, orgDiscovery)
	denied := sharedCatalog()
	denied.installationErr = githubrunner.ErrOrganizationRunnerPermission
	svc := &Service{Store: db, GitHubAuth: mgr, Catalog: denied}
	if got := orgRequest(t, svc, orgRoute, orgEnable, 502); !strings.Contains(got, "organization_self_hosted_runners") {
		t.Fatalf("missing permission hint: %s", got)
	}
	for _, name := range []string{"acme/public", "acme/unknown", "other/app"} {
		orgRequest(t, svc, orgRoute, strings.Replace(orgEnable, "acme/app", name, 1), 403)
	}
	if pools, err := db.ListPools(ctx); err != nil || len(pools) != 0 {
		t.Fatalf("failed preflight saved a pool: %v %v", pools, err)
	}

	svc.Catalog = sharedCatalog()
	orgRequest(t, svc, orgRoute, orgEnable, 202)
	initial := orgConfigs(t, svc, 1)[0]
	if initial.RegistrationURL != "https://github.com/acme" || initial.RunnerGroupID != 42 || len(initial.AllowedRepositories) != 1 || initial.AllowedRepositories[0] != "acme/app" {
		t.Fatalf("config %+v", initial)
	}
	p, err := db.GetPool(ctx, initial.PoolID)
	if err != nil {
		t.Fatal(err)
	}
	p.HostSelector = map[string]string{"os": "linux"}
	p.Image = "custom"
	p.AdmissionWeight = 3
	if err := db.UpsertPool(ctx, p); err != nil {
		t.Fatal(err)
	}
	orgRequest(t, svc, orgRoute, strings.Replace(orgEnable, `"enabled":true`, `"maxConcurrency":4,"enabled":true`, 1), 202)
	p, err = db.GetPool(ctx, p.ID)
	if err != nil || p.MaxConcurrency != 4 || p.HostSelector["os"] != "linux" || p.Image != "custom" || p.AdmissionWeight != 3 {
		t.Fatalf("update %+v %v", p, err)
	}
	worker := core.Worker{ID: "busy", PoolID: p.ID, Scope: p.Scope, Repository: "acme/app", State: core.WorkerBusy}
	if err := db.UpsertWorker(ctx, worker); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db = open()
	defer db.Close()
	svc = &Service{Store: db, GitHubAuth: mgr, Catalog: denied}
	orgConfigs(t, svc, 0)
	if status := svc.scaleSetStatuses[p.ID]; status.State != "error" || !strings.Contains(status.Detail, "organization_self_hosted_runners") {
		t.Fatalf("status=%+v", status)
	}
	svc.Catalog = sharedCatalog()
	if cfg := orgConfigs(t, svc, 1)[0]; cfg.PoolID != p.ID || cfg.MaxRunners != 4 {
		t.Fatalf("recovery %+v", cfg)
	}
	const connect = `{"installationId":7,"repository":"acme/app","scaleSetName":"RunnerHub"}`
	orgRequest(t, svc, "/api/v1/github/connect", connect, 409)
	orgRequest(t, svc, orgRoute, orgDisable, 202)
	orgConfigs(t, svc, 0)
	orgRequest(t, svc, "/api/v1/github/connect", connect, 202)
	orgRequest(t, svc, orgRoute, orgEnable, 409)
	if cfg := orgConfigs(t, svc, 1)[0]; cfg.RegistrationURL != "https://github.com/acme/app" {
		t.Fatalf("rollback %+v", cfg)
	}
	if current, err := db.GetWorker(ctx, worker.ID); err != nil || current.State != core.WorkerBusy {
		t.Fatalf("draining worker %+v %v", current, err)
	}
}

func TestOrganizationPoolMutationRequiresOwner(t *testing.T) {
	p := sharedPool()
	svc, db := setupScaleJITTestService(t, p)
	svc.Auth = auth.New(auth.Config{APIKeys: map[string]auth.Principal{"operator": {Role: auth.RoleOperator}}})
	svc.GitHubAuth = newPreflightGitHubManager(t, http.NotFound)
	dedicated := p
	dedicated.Scope = core.GitHubScope{Kind: core.ScopeRepository, Owner: "acme", Repository: "app"}
	orgJSON, _ := json.Marshal(p)
	repoJSON, _ := json.Marshal(dedicated)
	for _, tc := range []struct{ method, path, body string }{
		{"POST", orgRoute, orgDisable},
		{"POST", "/api/v1/pools", string(orgJSON)},
		{"POST", "/api/v1/pools", string(repoJSON)},
		{"PATCH", "/api/v1/pools/pool-org/resources", `{"isolation":"container-dind"}`},
		{"PUT", "/api/v1/pools/pool-org/image", `{"image":"other"}`},
	} {
		req := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
		req.Header.Set("Authorization", "Bearer operator")
		req.AddCookie(&http.Cookie{Name: "runnerhub_session", Value: "sess-1"}) // Missing CSRF.
		res := httptest.NewRecorder()
		svc.Handler().ServeHTTP(res, req)
		if res.Code != 403 {
			t.Errorf("%s got %d %s", tc.path, res.Code, res.Body.String())
		}
	}
	if current, err := db.GetPool(t.Context(), p.ID); err != nil || current.ScaleSetDisabled || current.Scope != p.Scope {
		t.Fatalf("pool changed %+v %v", current, err)
	}
}

func orgJIT(t *testing.T, repo string) string {
	t.Helper()
	name := "runnerhub-pool-org.1"
	body, err := json.Marshal(createScaleWorkerRequest{RunnerName: name, GitHubRunnerID: 12, Repository: repo, JITConfig: encodeTestScaleJITConfig(t, 12, name, 42, "https://github.com/acme")})
	if err != nil {
		t.Fatal(err)
	}
	return string(body)
}

func TestOrganizationAdmissionRechecksGroupAndPolicy(t *testing.T) {
	const route = "/api/v1/pools/pool-org/scale-workers"
	p := sharedPool()
	svc, db := setupScaleJITTestService(t, p)
	svc.Catalog = sharedCatalog()
	svc.GitHub = &apiFakeGH{}
	for _, repo := range []string{"other/app", "acme/unknown", " "} {
		orgRequest(t, svc, route, orgJIT(t, repo), 403)
	}
	orgRequest(t, svc, "/api/v1/pools/pool-org/workers", "{}", 403)
	for _, mutate := range []func(*core.RunnerPool){
		func(p *core.RunnerPool) { p.AllowedRepositories = nil },
		func(p *core.RunnerPool) { p.AllowedRepositories = append(p.AllowedRepositories, "acme/missing") },
		func(p *core.RunnerPool) { p.GitHubInstallationID = 8 },
		func(p *core.RunnerPool) { p.Isolation = core.IsolationContainerDinD },
		func(p *core.RunnerPool) { p.ScaleSetDisabled = true },
	} {
		bad := p
		mutate(&bad)
		if err := db.UpsertPool(t.Context(), bad); err != nil {
			t.Fatal(err)
		}
		orgConfigs(t, svc, 0)
		want := 403
		if bad.ScaleSetDisabled {
			want = 409 // The listener may have asked for admission before the disable.
		}
		orgRequest(t, svc, route, orgJIT(t, ""), want)
		orgRequest(t, svc, "/api/v1/pools/pool-org/scale-admission", `{"target":1}`, 403)
	}
	if err := db.UpsertPool(t.Context(), p); err != nil {
		t.Fatal(err)
	}
	for _, mutate := range []func(*orgPoolCatalog){
		func(c *orgPoolCatalog) { c.installationErr = githubrunner.ErrOrganizationRunnerPermission },
		func(c *orgPoolCatalog) { c.group.Visibility = "all" },
		func(c *orgPoolCatalog) { c.group.AllowsPublicRepositories = true },
		func(c *orgPoolCatalog) { c.repos[0].Private = false },
		func(c *orgPoolCatalog) {
			c.repos = append(c.repos, githubrunner.Repository{ID: 10, FullName: "acme/unlisted", Private: true})
		},
	} {
		c := sharedCatalog()
		mutate(&c)
		svc.Catalog = c
		orgRequest(t, svc, route, orgJIT(t, ""), 403)
	}
	if workers, err := db.ListWorkers(t.Context()); err != nil || len(workers) != 0 {
		t.Fatalf("unexpected admission %v %v", workers, err)
	}
	svc.Catalog = sharedCatalog()
	// The listener provisions from a target count before GitHub assigns a job.
	orgRequest(t, svc, route, orgJIT(t, ""), 202)
}

type blockingOrgCatalog struct {
	orgPoolCatalog
	started, resume chan struct{}
}

func (c blockingOrgCatalog) ForOrganizationInstallation(ctx context.Context, scope core.GitHubScope, id int64) (githubrunner.Catalog, error) {
	close(c.started)
	<-c.resume
	return c.orgPoolCatalog.ForOrganizationInstallation(ctx, scope, id)
}

func TestOrganizationDisableFencesInFlightAdmission(t *testing.T) {
	svc, db := setupScaleJITTestService(t, sharedPool())
	c := blockingOrgCatalog{sharedCatalog(), make(chan struct{}), make(chan struct{})}
	svc.Catalog = c
	svc.GitHubAuth = newPreflightGitHubManager(t, http.NotFound)
	const route = "/api/v1/pools/pool-org/scale-workers"
	res := httptest.NewRecorder()
	req := httptest.NewRequest("POST", route, strings.NewReader(orgJIT(t, "")))
	done := make(chan struct{})
	go func() { defer close(done); svc.Handler().ServeHTTP(res, req) }()
	select {
	case <-c.started:
	case <-done:
		t.Fatalf("request ended before preflight: %d", res.Code)
	}
	orgRequest(t, svc, orgRoute, orgDisable, 202)
	close(c.resume)
	<-done
	if res.Code != 409 {
		t.Fatalf("in-flight result %d %s", res.Code, res.Body.String())
	}
	if workers, err := db.ListWorkers(t.Context()); err != nil || len(workers) != 0 {
		t.Fatalf("unexpected admission %v %v", workers, err)
	}
	// Cleanup fences stay available while creation is disabled.
	orgRequest(t, svc, route, `{"runnerName":"runnerhub-pool-org.1","githubRunnerId":12,"abandonIfMissing":true}`, 200)
}

func TestOrganizationDefaultGroupAndRestrictedPublisher(t *testing.T) {
	svc, _ := setupScaleJITTestService(t)
	svc.GitHubAuth = newPreflightGitHubManager(t, orgDiscovery)
	c := sharedCatalog()
	svc.Catalog = c
	implicit := strings.Replace(orgEnable, `"runnerGroupId":42,`, "", 1)
	orgRequest(t, svc, orgRoute, implicit, 409)
	c.group.Default = true
	c.group.Visibility = "all"
	svc.Catalog = c
	orgRequest(t, svc, orgRoute, implicit, 409)
	c.group.Visibility = "selected"
	svc.Catalog = c
	orgRequest(t, svc, orgRoute, implicit, 202)
	if cfg := orgConfigs(t, svc, 1)[0]; cfg.RunnerGroupID != 42 {
		t.Fatalf("default group %+v", cfg)
	}
	publisher := strings.Replace(orgEnable, `"enabled":true`, `"enabled":true,"isolation":"container-dind","scaleSetName":"runnerhub-publisher"`, 1)
	orgRequest(t, svc, orgRoute, publisher, 409)
	svc.Policy.AllowPrivileged = true
	orgRequest(t, svc, orgRoute, publisher, 409) // No reuse of standard group.
	orgRequest(t, svc, orgRoute, orgDisable, 202)
	orgRequest(t, svc, orgRoute, strings.Replace(publisher, `"runnerGroupId":42,`, "", 1), 409)
	orgRequest(t, svc, orgRoute, strings.Replace(publisher, "runnerhub-publisher", "runnerhub", 1), 400)
	c.group.Default = false
	svc.Catalog = c
	orgRequest(t, svc, orgRoute, publisher, 202)
	svc.Policy.AllowPrivileged = false
	orgConfigs(t, svc, 0)
}

func TestPersistedMixedScopeConflictWithholdsSharedListener(t *testing.T) {
	p, other := sharedPool(), sharedPool()
	other.ID, other.Name = "repo", "repo"
	other.Scope = core.GitHubScope{Kind: core.ScopeRepository, Owner: "Acme", Repository: "App"}
	other.Labels = []string{"different"}
	other.ScaleSetName = "RunnerHub"
	svc, db := setupScaleJITTestService(t, p, other)
	svc.Catalog = sharedCatalog()
	if cfg := orgConfigs(t, svc, 1)[0]; cfg.PoolID != other.ID {
		t.Fatalf("expected dedicated listener only: %+v", cfg)
	}
	orgRequest(t, svc, "/api/v1/pools/pool-org/scale-workers", orgJIT(t, ""), 403)
	other.ScaleSetDisabled = true
	if err := db.UpsertPool(t.Context(), other); err != nil {
		t.Fatal(err)
	}
	if cfg := orgConfigs(t, svc, 1)[0]; cfg.PoolID != p.ID {
		t.Fatalf("shared listener still blocked: %+v", cfg)
	}
}

func TestOrganizationEventBindsAllowlistedRepositoryDuringDrain(t *testing.T) {
	p := sharedPool()
	p.ScaleSetDisabled = true
	svc, db := setupScaleJITTestService(t, p)
	wk := core.Worker{ID: "worker", PoolID: p.ID, Scope: p.Scope, RunnerName: "runner", State: core.WorkerReady}
	if err := db.UpsertWorker(t.Context(), wk); err != nil {
		t.Fatal(err)
	}
	const endpoint = "/api/v1/scale-events"
	const event = `{"poolId":"pool-org","runnerName":"runner","state":"busy","repository":"%s"}`
	orgRequest(t, svc, endpoint, fmt.Sprintf(event, ""), 403)
	orgRequest(t, svc, endpoint, fmt.Sprintf(event, "Acme/App"), 200)
	current, err := db.GetWorker(t.Context(), wk.ID)
	if err != nil || current.Repository != "Acme/App" || current.State != core.WorkerBusy {
		t.Fatalf("recorded job %+v %v", current, err)
	}
	if err := svc.checkOrganizationEvent(t.Context(), current, scaleEventRequest{Repository: "acme/app"}, "completed"); err != nil {
		t.Fatalf("completion blocked during drain: %v", err)
	}
}

// An event naming a repository outside the allowlist describes a runner that
// already exists. It must fail that worker for cleanup instead of returning an
// error the listener would redeliver forever, and must not adopt the job.
func TestOrganizationEventOutsideAllowlistFailsWorkerForCleanup(t *testing.T) {
	p := sharedPool()
	svc, db := setupScaleJITTestService(t, p)
	const endpoint = "/api/v1/scale-events"
	cases := []struct {
		name, state, repo, bound string
		before                   core.WorkerState
	}{
		{"other-org", "started", "other/app", "", core.WorkerReady},
		{"unlisted", "busy", "acme/unlisted", "", core.WorkerReady},
		{"rebound", "completed", "acme/other", "acme/app", core.WorkerBusy},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			wk := core.Worker{ID: "worker-" + tc.name, PoolID: p.ID, Scope: p.Scope, RunnerName: "runner-" + tc.name,
				State: tc.before, Repository: tc.bound}
			if err := db.UpsertWorker(t.Context(), wk); err != nil {
				t.Fatal(err)
			}
			event := fmt.Sprintf(`{"poolId":"pool-org","runnerName":%q,"state":%q,"repository":%q,"jobId":"job-1","workflowRunId":9}`,
				wk.RunnerName, tc.state, tc.repo)
			orgRequest(t, svc, endpoint, event, 200)
			orgRequest(t, svc, endpoint, event, 200) // redelivery stays acknowledged
			got, err := db.GetWorker(t.Context(), wk.ID)
			if err != nil || got.State != core.WorkerFailed || got.Repository != tc.bound || got.JobID != "" {
				t.Fatalf("worker after violation %+v err=%v", got, err)
			}
		})
	}
}
