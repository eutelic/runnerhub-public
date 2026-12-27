package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/auth"
	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/githubrunner"
	"github.com/eutelic/runnerhub/internal/images"
	"github.com/eutelic/runnerhub/internal/store"
)

const migrateRoute = "/api/v1/github/organization-pools/migration"

type fakeOrg struct {
	installation int64
	groups       map[int64][]string // group ID to its selected repositories
}

// orgsCatalog is a fake GitHub with several organizations. Each installation
// can read only its own organization.
type orgsCatalog struct {
	orgs   map[string]*fakeOrg
	public map[string]bool
	down   bool
	bound  string
	// workflows is set for runner groups that GitHub limits to them.
	workflows []string
}

func (c orgsCatalog) ForOrganizationInstallation(_ context.Context, scope core.GitHubScope, id int64) (githubrunner.Catalog, error) {
	org := c.orgs[strings.ToLower(scope.Owner)]
	if c.down || org == nil || org.installation != id {
		return nil, errors.New("GitHub App installation does not match the configured organization")
	}
	c.bound = strings.ToLower(scope.Owner)
	return c, nil
}
func (c orgsCatalog) repo(name string) githubrunner.Repository {
	id := int64(0)
	for _, r := range name {
		id = id*31 + int64(r)
	}
	return githubrunner.Repository{ID: id&0xffffff + 1, FullName: name, Private: !c.public[name]}
}
func (c orgsCatalog) ListRepositories(context.Context, core.GitHubScope) ([]githubrunner.Repository, error) {
	seen, out := map[string]bool{}, []githubrunner.Repository{}
	for _, repos := range c.orgs[c.bound].groups {
		for _, name := range repos {
			if !seen[name] {
				seen[name] = true
				out = append(out, c.repo(name))
			}
		}
	}
	return out, nil
}
func (c orgsCatalog) GetRepository(_ context.Context, owner, name string) (githubrunner.Repository, error) {
	if c.down {
		return githubrunner.Repository{}, errors.New("GitHub is unavailable")
	}
	return c.repo(strings.ToLower(owner + "/" + name)), nil
}
func (c orgsCatalog) ListRunnerGroups(_ context.Context, org string) ([]githubrunner.RunnerGroup, error) {
	var out []githubrunner.RunnerGroup
	for id := range c.orgs[strings.ToLower(org)].groups {
		out = append(out, githubrunner.RunnerGroup{ID: id, Name: fmt.Sprint("group-", id), Visibility: "selected"})
	}
	return out, nil
}
func (c orgsCatalog) GetRunnerGroup(_ context.Context, org string, id int64) (githubrunner.RunnerGroup, error) {
	if _, ok := c.orgs[strings.ToLower(org)].groups[id]; !ok {
		return githubrunner.RunnerGroup{}, store.ErrNotFound
	}
	return githubrunner.RunnerGroup{ID: id, Name: fmt.Sprint("group-", id), Visibility: "selected",
		RestrictedToWorkflows: len(c.workflows) > 0, SelectedWorkflows: c.workflows}, nil
}
func (c orgsCatalog) ListRunnerGroupRepositories(_ context.Context, org string, id int64) ([]githubrunner.Repository, error) {
	var out []githubrunner.Repository
	for _, name := range c.orgs[strings.ToLower(org)].groups[id] {
		out = append(out, c.repo(name))
	}
	return out, nil
}

func migrationDiscovery(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/user/installations":
		fmt.Fprint(w, `{"installations":[{"id":7,"account":{"login":"acme","type":"Organization"}},{"id":8,"account":{"login":"globex","type":"Organization"}}]}`)
	case "/user/installations/7/repositories":
		fmt.Fprint(w, `{"repositories":[{"id":1,"full_name":"acme/app","private":true},{"id":2,"full_name":"acme/web","private":true},{"id":3,"full_name":"acme/api","private":true},{"id":4,"full_name":"acme/public","private":false}]}`)
	case "/user/installations/8/repositories":
		fmt.Fprint(w, `{"repositories":[{"id":9,"full_name":"globex/app","private":true}]}`)
	default:
		http.NotFound(w, r)
	}
}

func dedicatedPool(id, repo string) core.RunnerPool {
	owner, name, _ := strings.Cut(repo, "/")
	return core.RunnerPool{
		ID: id, Name: id, Scope: core.GitHubScope{Kind: core.ScopeRepository, Owner: owner, Repository: name},
		ScaleSetName: "runnerhub", Labels: []string{"runnerhub"}, RunnerGroupID: 1, GitHubInstallationID: 7,
		Isolation: core.IsolationContainerTrusted, MaxConcurrency: 1, TrustClass: core.TrustTrusted,
		Resources: core.Resources{CPUMillis: 500, MemoryBytes: 1 << 30},
	}
}

func migrationService(t *testing.T, groups map[int64][]string, pools ...core.RunnerPool) (*Service, *store.SQLite, *orgsCatalog) {
	t.Helper()
	svc, db := setupScaleJITTestService(t, pools...)
	catalog := &orgsCatalog{public: map[string]bool{}, orgs: map[string]*fakeOrg{
		"acme":   {installation: 7, groups: groups},
		"globex": {installation: 8, groups: map[int64][]string{42: {"globex/app"}}},
	}}
	svc.Catalog = catalog
	svc.GitHubAuth = newPreflightGitHubManager(t, migrationDiscovery)
	for _, p := range pools {
		idleListener(svc, p.ID)
	}
	return svc, db, catalog
}

// idleListener reports a listener that knows of no waiting job.
func idleListener(svc *Service, poolID string) {
	svc.recordListenerReport(poolID, "ready", "", &listenerJobs{})
}

func migrate(t *testing.T, svc *Service, in poolMigrationRequest, want int) (poolMigrationPlan, string) {
	t.Helper()
	body, err := json.Marshal(in)
	if err != nil {
		t.Fatal(err)
	}
	raw := orgRequest(t, svc, migrateRoute, string(body), want)
	var plan poolMigrationPlan
	if want < 300 {
		if err := json.Unmarshal([]byte(raw), &plan); err != nil {
			t.Fatal(err)
		}
	}
	return plan, raw
}

// migrateAll previews and applies, acknowledging exactly the wanted codes.
func migrateAll(t *testing.T, svc *Service, in poolMigrationRequest, acknowledge ...string) poolMigrationPlan {
	t.Helper()
	plan, raw := migrate(t, svc, in, 200)
	if !plan.Ready || !slices.Equal(noticeCodes(plan.Confirmations), acknowledge) {
		t.Fatalf("preview not applicable as expected: %s", raw)
	}
	in.Apply, in.PreviewID, in.Acknowledge = true, plan.PreviewID, noticeIDs(plan.Confirmations)
	plan, _ = migrate(t, svc, in, 202)
	return plan
}

func noticeCodes(notices []poolMigrationNotice) []string {
	var out []string
	for _, n := range notices {
		out = append(out, n.Code)
	}
	return out
}

func noticeIDs(notices []poolMigrationNotice) []string {
	var out []string
	for _, n := range notices {
		out = append(out, n.ID)
	}
	return out
}

func noticeDetail(notices []poolMigrationNotice, code string) string {
	for _, n := range notices {
		if n.Code == code {
			return n.Detail
		}
	}
	return ""
}

func poolState(t *testing.T, db *store.SQLite) map[string]core.RunnerPool {
	t.Helper()
	pools, err := db.ListPools(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]core.RunnerPool{}
	for _, p := range pools {
		out[p.ID] = p
	}
	return out
}

func newSharedRequest() *configureOrganizationPoolRequest {
	return &configureOrganizationPoolRequest{Organization: "acme", InstallationID: 7, RunnerGroupID: 42, MaxConcurrency: 4,
		Resources: core.Resources{CPUMillis: 500, MemoryBytes: 1 << 30}}
}

func TestPoolMigrationMovesAndRollsBackWithRunningJobs(t *testing.T) {
	groups := map[int64][]string{42: {"acme/app", "acme/web"}}
	app, web := dedicatedPool("ded-app", "acme/app"), dedicatedPool("ded-web", "acme/web")
	app.Image, web.Image = "", ""
	svc, db, catalog := migrationService(t, groups, app, web)
	busy := core.Worker{ID: "busy", PoolID: app.ID, Scope: app.Scope, RunnerName: "runner", State: core.WorkerBusy, HostID: "none"}
	if err := db.UpsertWorker(t.Context(), busy); err != nil {
		t.Fatal(err)
	}
	before := poolState(t, db)

	in := poolMigrationRequest{Direction: migrateToShared, Pool: newSharedRequest(), Repositories: []string{"acme/app", "acme/web"}}
	preview, raw := migrate(t, svc, in, 200)
	if !preview.Ready || preview.RunningJobs != 1 || len(preview.Changes) != 3 || preview.Applied {
		t.Fatalf("preview %s", raw)
	}
	if after := poolState(t, db); fmt.Sprint(after) != fmt.Sprint(before) {
		t.Fatal("a preview changed the pools")
	}
	// The preview ID and every confirmation are needed.
	in.Apply = true
	migrate(t, svc, in, 409)
	in.PreviewID = preview.PreviewID
	if _, raw := migrate(t, svc, in, 409); !strings.Contains(raw, "settings-differ") {
		t.Fatalf("apply without confirmation: %s", raw)
	}
	in.Acknowledge = noticeIDs(preview.Confirmations)
	applied, _ := migrate(t, svc, in, 202)
	if !applied.Applied {
		t.Fatalf("apply %+v", applied)
	}
	cfg := orgConfigs(t, svc, 1)[0]
	if cfg.RegistrationURL != "https://github.com/acme" || len(cfg.AllowedRepositories) != 2 || cfg.Name != "runnerhub" || cfg.MaxRunners != 4 {
		t.Fatalf("shared config %+v", cfg)
	}
	sharedID := cfg.PoolID
	if got, err := db.GetWorker(t.Context(), busy.ID); err != nil || got.State != core.WorkerBusy {
		t.Fatalf("running job touched: %+v %v", got, err)
	}

	// One repository goes back. Its GitHub group membership was removed first.
	idleListener(svc, sharedID)
	catalog.orgs["acme"].groups[42] = []string{"acme/web"}
	back := poolMigrationRequest{Direction: migrateToDedicated, PoolID: sharedID, Repositories: []string{"ACME/app"}}
	migrateAll(t, svc, back, "limits-raised", "settings-differ")
	pools := poolState(t, db)
	if pools["ded-app"].ScaleSetDisabled || !pools["ded-web"].ScaleSetDisabled || !slices.Equal(pools[sharedID].AllowedRepositories, []string{"acme/web"}) {
		t.Fatalf("partial rollback %+v", pools)
	}
	orgConfigs(t, svc, 2)

	// The last repository leaves, which closes the shared pool but keeps the
	// allowlist that identifies its running jobs.
	idleListener(svc, sharedID)
	back.Repositories = []string{"acme/web"}
	migrateAll(t, svc, back, "limits-raised", "settings-differ")
	pools = poolState(t, db)
	if !pools[sharedID].ScaleSetDisabled || len(pools[sharedID].AllowedRepositories) != 1 {
		t.Fatalf("shared pool after rollback %+v", pools[sharedID])
	}
	for id, want := range before {
		if fmt.Sprint(pools[id]) != fmt.Sprint(want) {
			t.Fatalf("rollback did not restore %s:\n got %+v\nwant %+v", id, pools[id], want)
		}
	}
	for _, cfg := range orgConfigs(t, svc, 2) {
		if !strings.HasPrefix(cfg.RegistrationURL, "https://github.com/acme/") {
			t.Fatalf("config after rollback %+v", cfg)
		}
	}
	events, err := db.ListAudit(t.Context(), 50)
	if err != nil || !slices.ContainsFunc(events, func(e core.AuditEvent) bool {
		return e.Action == "migrate_organization_pool" && e.Actor == "github:octo"
	}) {
		t.Fatalf("audit %+v %v", events, err)
	}
}

func TestPoolMigrationSurvivesRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "controller.db")
	open := func() *store.SQLite {
		db, err := store.OpenSQLite(path)
		if err != nil {
			t.Fatal(err)
		}
		return db
	}
	shared := sharedPool()
	shared.ScaleSetDisabled = true
	seed, _, catalog := migrationService(t, map[int64][]string{42: {"acme/app"}})
	db := open()
	for _, p := range []core.RunnerPool{dedicatedPool("ded-app", "acme/app"), shared} {
		if err := db.UpsertPool(t.Context(), p); err != nil {
			t.Fatal(err)
		}
	}
	restart := func() *Service {
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
		db = open()
		return &Service{Store: db, Catalog: *catalog, GitHubAuth: seed.GitHubAuth}
	}
	defer func() { _ = db.Close() }()
	in := poolMigrationRequest{Direction: migrateToShared, PoolID: shared.ID, Repositories: []string{"acme/app"}}
	// After a restart no listener has reported, so the queue is unknown.
	migrateAll(t, restart(), in, "no-host", "queue-unknown")
	if cfg := orgConfigs(t, restart(), 1)[0]; cfg.PoolID != shared.ID {
		t.Fatalf("after restart %+v", cfg)
	}
	in.Direction = migrateToDedicated
	migrateAll(t, restart(), in, "no-host", "queue-unknown")
	if cfg := orgConfigs(t, restart(), 1)[0]; cfg.PoolID != "ded-app" {
		t.Fatalf("after rollback and restart %+v", cfg)
	}
}

func TestPoolMigrationBlockers(t *testing.T) {
	to := func(repos ...string) poolMigrationRequest {
		return poolMigrationRequest{Direction: migrateToShared, PoolID: "pool-org", Repositories: repos}
	}
	from := func(repos ...string) poolMigrationRequest {
		return poolMigrationRequest{Direction: migrateToDedicated, PoolID: "pool-org", Repositories: repos}
	}
	both := []string{"acme/app", "acme/web"}
	extra := dedicatedPool("ded", "acme/web")
	extra.Labels = []string{"runnerhub", "gpu"}
	docker := dedicatedPool("ded", "acme/web")
	docker.Isolation = core.IsolationContainerDinD
	other := sharedPool()
	other.ID, other.Name, other.ScaleSetName, other.Labels = "other", "other", "second", []string{"second", "runnerhub"}
	other.AllowedRepositories = []string{"acme/web"}
	off := dedicatedPool("ded", "acme/app")
	off.ScaleSetDisabled = true
	off2 := off
	off2.ID = "ded2"
	for _, tc := range []struct {
		name  string
		in    poolMigrationRequest
		code  string
		group []string
		edit  func(*core.RunnerPool, *orgsCatalog)
		pools []core.RunnerPool
	}{
		{name: "group misses the repository", in: to("acme/web"), code: "runner-group", group: []string{"acme/app"}},
		{name: "group has another repository", in: to("acme/web"), code: "runner-group", group: append([]string{"acme/api"}, both...)},
		{name: "repository became public", in: to("acme/web"), code: "runner-group", group: both,
			edit: func(_ *core.RunnerPool, c *orgsCatalog) { c.public["acme/web"] = true }},
		{name: "GitHub down", in: to("acme/web"), code: "runner-group", group: both,
			edit: func(_ *core.RunnerPool, c *orgsCatalog) { c.down = true }},
		{name: "dedicated pool has another label", in: to("acme/web"), code: "label-conflict", group: both, pools: []core.RunnerPool{extra}},
		{name: "dedicated pool has Docker", in: to("acme/web"), code: "isolation-differs", group: both, pools: []core.RunnerPool{docker}},
		{name: "second shared pool on the label", in: to("acme/web"), code: "pool-conflict", group: both, pools: []core.RunnerPool{other}},
		{name: "disabled pool lists others", in: to("acme/web"), code: "disabled-pool", group: both,
			edit: func(p *core.RunnerPool, _ *orgsCatalog) { p.ScaleSetDisabled = true }},
		{name: "already there", in: to("acme/app"), code: "nothing-to-change", group: []string{"acme/app"}},
		{name: "two old pools", in: from("acme/app"), code: "ambiguous-pool", group: both, pools: []core.RunnerPool{off, off2}},
		{name: "rollback of a public repository", in: from("acme/app"), code: "repository-check", group: both,
			edit: func(_ *core.RunnerPool, c *orgsCatalog) { c.public["acme/app"] = true }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			shared := sharedPool()
			svc, db, catalog := migrationService(t, map[int64][]string{42: tc.group}, tc.pools...)
			if tc.edit != nil {
				tc.edit(&shared, catalog)
			}
			if err := db.UpsertPool(t.Context(), shared); err != nil {
				t.Fatal(err)
			}
			before := poolState(t, db)
			plan, raw := migrate(t, svc, tc.in, 200)
			if plan.Ready || !slices.Contains(noticeCodes(plan.Blockers), tc.code) {
				t.Fatalf("want blocker %s: %s", tc.code, raw)
			}
			tc.in.Apply, tc.in.PreviewID, tc.in.Acknowledge = true, plan.PreviewID, noticeIDs(plan.Confirmations)
			migrate(t, svc, tc.in, 409)
			if fmt.Sprint(poolState(t, db)) != fmt.Sprint(before) {
				t.Fatal("a blocked migration changed the pools")
			}
		})
	}
}

func TestPoolMigrationRefusesUnapprovedRepositories(t *testing.T) {
	svc, db, _ := migrationService(t, map[int64][]string{42: {"acme/app"}}, sharedPool())
	for _, tc := range []struct {
		repo string
		want int
	}{{"acme/public", 403}, {"acme/unknown", 403}, {"globex/app", 403}, {"", 403}} {
		in := poolMigrationRequest{Direction: migrateToShared, PoolID: "pool-org", Repositories: []string{tc.repo}}
		migrate(t, svc, in, tc.want)
		in.PoolID, in.Pool = "", newSharedRequest()
		in.Pool.ScaleSetName = "second"
		migrate(t, svc, in, tc.want)
	}
	valid := poolMigrationRequest{Direction: migrateToDedicated, PoolID: "pool-org", Repositories: []string{"acme/app"}}
	for name, tc := range map[string]struct {
		edit func(*poolMigrationRequest)
		want int
	}{
		"not listed":    {func(in *poolMigrationRequest) { in.Repositories = []string{"acme/web"} }, 400},
		"listed twice":  {func(in *poolMigrationRequest) { in.Repositories = []string{"acme/app", "Acme/App"} }, 400},
		"unknown pool":  {func(in *poolMigrationRequest) { in.PoolID = "nope" }, 404},
		"direction":     {func(in *poolMigrationRequest) { in.Direction = "sideways" }, 400},
		"no repository": {func(in *poolMigrationRequest) { in.Repositories = nil }, 400},
		"existing label": {func(in *poolMigrationRequest) {
			in.Direction, in.PoolID, in.Pool = migrateToShared, "", newSharedRequest()
		}, 409},
	} {
		in := valid
		tc.edit(&in)
		if _, raw := migrate(t, svc, in, tc.want); raw == "" {
			t.Fatal(name)
		}
	}
	// An operator's API key is not the owner's session.
	svc.Auth = auth.New(auth.Config{APIKeys: map[string]auth.Principal{"admin": {Role: auth.RoleAdmin}}})
	body, _ := json.Marshal(valid)
	req := httptest.NewRequest(http.MethodPost, migrateRoute, strings.NewReader(string(body)))
	req.Header.Set("Authorization", "Bearer admin")
	res := httptest.NewRecorder()
	svc.Handler().ServeHTTP(res, req)
	if res.Code != http.StatusForbidden {
		t.Fatalf("without owner session: %d %s", res.Code, res.Body.String())
	}
	if pools := poolState(t, db); len(pools) != 1 || pools["pool-org"].ScaleSetDisabled {
		t.Fatalf("pools changed %+v", pools)
	}
}

func TestPoolMigrationProtectsWaitingJobs(t *testing.T) {
	shared := sharedPool()
	shared.AllowedRepositories = []string{"acme/app", "acme/web"}
	groups := map[int64][]string{42: {"acme/app", "acme/web", "acme/api"}}
	svc, db, catalog := migrationService(t, groups, shared, dedicatedPool("ded-api", "acme/api"))
	forward := poolMigrationRequest{Direction: migrateToShared, PoolID: shared.ID, Repositories: []string{"acme/api"}}
	svc.recordListenerReport("ded-api", "ready", "", &listenerJobs{Available: 2})
	if plan, raw := migrate(t, svc, forward, 200); !plan.Ready || !slices.Contains(noticeCodes(plan.Confirmations), "jobs-waiting") {
		t.Fatalf("waiting jobs not reported: %s", raw)
	}

	catalog.orgs["acme"].groups[42] = []string{"acme/web"}
	back := poolMigrationRequest{Direction: migrateToDedicated, PoolID: shared.ID, Repositories: []string{"acme/app"}}
	preview, _ := migrate(t, svc, back, 200)
	if !preview.Ready {
		t.Fatalf("rollback blocked: %+v", preview.Blockers)
	}
	// A warm runner could still pick up a job from the repository that leaves.
	warm := core.Worker{ID: "warm", PoolID: shared.ID, Scope: shared.Scope, State: core.WorkerReady, Warm: true, HostID: "none"}
	if err := db.UpsertWorker(t.Context(), warm); err != nil {
		t.Fatal(err)
	}
	if plan, raw := migrate(t, svc, back, 200); !slices.Contains(noticeCodes(plan.Blockers), "unidentified-runners") {
		t.Fatalf("unidentified runner not reported: %s", raw)
	}
	// The commit checks again under the admission lock.
	plan := &poolMigrationPlan{shrinks: shared.ID, edits: []poolEdit{{&shared, shared}}}
	stored := poolState(t, db)[shared.ID]
	plan.edits[0].before = &stored
	if status, err := svc.commitPoolMigration(t.Context(), plan); status != http.StatusConflict || !errors.Is(err, errUnidentifiedRunners) {
		t.Fatalf("commit status=%d err=%v", status, err)
	}
	warm.State, warm.Repository = core.WorkerBusy, "acme/app"
	if err := db.UpsertWorker(t.Context(), warm); err != nil {
		t.Fatal(err)
	}
	migrateAll(t, svc, back, "settings-differ")
	if err := svc.checkOrganizationEvent(t.Context(), warm, scaleEventRequest{Repository: "acme/app"}, "completed"); err != nil {
		t.Fatalf("a job that was running during the rollback cannot finish: %v", err)
	}
	created := core.RunnerPool{}
	for _, p := range poolState(t, db) {
		if p.Scope.Repository == "app" {
			created = p
		}
	}
	if created.ID == "" || created.ScaleSetDisabled || created.Labels[0] != "runnerhub" || created.GitHubInstallationID != 7 {
		t.Fatalf("no dedicated pool took over: %+v", created)
	}
}

func TestPoolMigrationDetectsConcurrentEdit(t *testing.T) {
	svc, db, _ := migrationService(t, map[int64][]string{42: {"acme/app"}}, dedicatedPool("ded-app", "acme/app"))
	in := poolMigrationRequest{Direction: migrateToShared, Pool: newSharedRequest(), Repositories: []string{"acme/app"}}
	plan, _ := migrate(t, svc, in, 200)
	changed := poolState(t, db)["ded-app"]
	changed.MaxConcurrency = 3
	if err := db.UpsertPool(t.Context(), changed); err != nil {
		t.Fatal(err)
	}
	in.Apply, in.PreviewID, in.Acknowledge = true, plan.PreviewID, noticeIDs(plan.Confirmations)
	if _, raw := migrate(t, svc, in, 409); !strings.Contains(raw, "changed since the preview") {
		t.Fatalf("stale preview applied: %s", raw)
	}
}

func TestSharedPoolsOfTwoOrganizationsStaySeparate(t *testing.T) {
	acme, globex := sharedPool(), sharedPool()
	globex.ID, globex.Name, globex.Scope.Owner = "pool-globex", "org-globex", "globex"
	globex.GitHubInstallationID, globex.AllowedRepositories = 8, []string{"globex/app"}
	svc, db, catalog := migrationService(t, map[int64][]string{42: {"acme/app"}}, acme, globex)
	for _, cfg := range orgConfigs(t, svc, 2) {
		owner := map[string]string{"pool-org": "acme", "pool-globex": "globex"}[cfg.PoolID]
		if cfg.RegistrationURL != "https://github.com/"+owner || !slices.Equal(cfg.AllowedRepositories, []string{owner + "/app"}) {
			t.Fatalf("crossed config %+v", cfg)
		}
	}
	// The same group ID exists in both organizations; the scope still differs.
	orgRequest(t, svc, "/api/v1/pools/pool-globex/scale-admission", `{"target":1,"listenerScope":"acme","runnerGroupId":42}`, 403)
	orgRequest(t, svc, "/api/v1/pools/pool-globex/scale-admission", `{"target":1,"listenerScope":"globex","runnerGroupId":42}`, 200)
	wk := core.Worker{ID: "w", PoolID: globex.ID, Scope: globex.Scope, State: core.WorkerReady}
	if err := svc.checkOrganizationEvent(t.Context(), wk, scaleEventRequest{Repository: "acme/app"}, "started"); err == nil {
		t.Fatal("a globex runner accepted an acme job")
	}
	// One organization losing its installation or its pool leaves the other alone.
	catalog.orgs["globex"].installation = 99
	if cfg := orgConfigs(t, svc, 1)[0]; cfg.PoolID != acme.ID {
		t.Fatalf("wrong pool withheld: %+v", cfg)
	}
	catalog.orgs["globex"].installation = 8
	orgRequest(t, svc, orgRoute, orgDisable, 202)
	if cfg := orgConfigs(t, svc, 1)[0]; cfg.PoolID != globex.ID {
		t.Fatalf("wrong pool disabled: %+v", cfg)
	}
	if poolState(t, db)[globex.ID].ScaleSetDisabled {
		t.Fatal("disabling acme's pool disabled globex's")
	}
}

const releaseWorkflow = "acme/app/.github/workflows/release.yml@refs/heads/main"

func TestPoolMigrationReportsLoosenedLimits(t *testing.T) {
	strict := func(p *core.RunnerPool) {
		p.EgressPolicy, p.EgressAllow = core.EgressInternetOnly, []string{"10.0.5.1"}
		p.HostSelector = map[string]string{"zone": "ci"}
	}
	publisher := func(p *core.RunnerPool) {
		p.ScaleSetName, p.Labels, p.Isolation = publisherScaleSetName, []string{publisherScaleSetName}, core.IsolationContainerDinD
	}
	same := func(*core.RunnerPool) {}
	for _, tc := range []struct {
		name                      string
		shared                    func(*core.RunnerPool)
		dedicated                 func(*core.RunnerPool) // nil: the move back creates the pool
		groupWorkflows            []string
		back, forward             []string // confirmation codes
		backDetail, forwardDetail string
		blocked                   string // blocker of the move back
	}{
		{name: "network and tags lost", shared: strict, dedicated: same,
			back: []string{"network-loosened", "machine-tags-loosened"}, backDetail: "internet-only (also allows 10.0.5.1) becomes open",
			forward: []string{"settings-differ"}, forwardDetail: "network access open becomes internet-only"},
		{name: "network and tags gained", shared: same, dedicated: strict,
			back:    []string{"settings-differ"},
			forward: []string{"network-loosened", "machine-tags-loosened"}, forwardDetail: "internet-only (also allows 10.0.5.1) becomes open"},
		{name: "wider network exception", shared: strict, dedicated: func(p *core.RunnerPool) { strict(p); p.EgressAllow = []string{"10.0.5.0/24"} },
			back: []string{"network-loosened"}, backDetail: "10.0.5.0/24", forward: []string{"settings-differ"}},
		{name: "another tag value", shared: strict, dedicated: func(p *core.RunnerPool) { strict(p); p.HostSelector = map[string]string{"zone": "lab"} },
			back: []string{"machine-tags-loosened"}, forward: []string{"machine-tags-loosened"}},
		{name: "only disk and GPU", shared: same, dedicated: func(p *core.RunnerPool) { p.Resources.DiskBytes, p.Resources.GPUs = 5<<30, 1 },
			back: []string{"limits-raised", "settings-differ"}, backDetail: "GPUs 0 becomes 1",
			forward: []string{"limits-raised", "settings-differ"}, forwardDetail: "disk 5120 MiB becomes not set"},
		{name: "created pool copies the limits", shared: func(p *core.RunnerPool) { strict(p); p.AdmissionWeight = 4 }, back: nil,
			backDetail: "its admission weight of 4"},
		{name: "workflow list", shared: func(p *core.RunnerPool) { p.AllowedWorkflows = []string{releaseWorkflow} },
			groupWorkflows: []string{releaseWorkflow}, back: []string{"workflow-allowlist-lost"}, backDetail: "limited to " + releaseWorkflow},
		{name: "workflow list only on GitHub", shared: same, dedicated: same,
			groupWorkflows: []string{releaseWorkflow}, back: []string{"workflow-allowlist-lost"},
			forward: []string{"workflow-allowlist"}, forwardDetail: "limited to " + releaseWorkflow},
		{name: "reordered network exceptions", shared: func(p *core.RunnerPool) { strict(p); p.EgressAllow = []string{"10.0.5.1", "10.0.5.2"} },
			dedicated: func(p *core.RunnerPool) { strict(p); p.EgressAllow = []string{"10.0.5.2", "10.0.5.1"} }},
		{name: "fewer jobs at once", shared: same, dedicated: func(p *core.RunnerPool) { p.MaxConcurrency = 1 },
			backDetail: "; its job limit is 1, the shared pool had 2"},
		{name: "publisher with a workflow list", shared: func(p *core.RunnerPool) { publisher(p); p.AllowedWorkflows = []string{releaseWorkflow} },
			groupWorkflows: []string{releaseWorkflow}, blocked: "workflow-allowlist-lost"},
		{name: "publisher limited only on GitHub", shared: publisher, dedicated: publisher,
			groupWorkflows: []string{releaseWorkflow}, blocked: "workflow-allowlist-lost"},
		{name: "publisher without a workflow list", shared: publisher, dedicated: publisher},
	} {
		t.Run(tc.name, func(t *testing.T) {
			shared := sharedPool()
			shared.Image = images.DefaultRunnerImage
			tc.shared(&shared)
			pools := []core.RunnerPool{shared}
			if tc.dedicated != nil {
				old := dedicatedPool("ded", "acme/app")
				old.Image, old.MaxConcurrency, old.ScaleSetDisabled = shared.Image, shared.MaxConcurrency, true
				tc.dedicated(&old)
				pools = append(pools, old)
			}
			svc, db, catalog := migrationService(t, map[int64][]string{42: {"acme/app"}}, pools...)
			svc.Policy.AllowPrivileged = true
			catalog.workflows = tc.groupWorkflows
			check := func(in poolMigrationRequest, want []string, detail string) {
				t.Helper()
				plan, raw := migrate(t, svc, in, 200)
				codes := slices.DeleteFunc(noticeCodes(plan.Confirmations), func(code string) bool { return code == "no-host" })
				if !plan.Ready || !slices.Equal(codes, want) || !strings.Contains(raw, detail) {
					t.Fatalf("%s: want %v and %q: %s", in.Direction, want, detail, raw)
				}
				if plan.SharedPool.ID != shared.ID || plan.SharedPool.EgressPolicy != shared.EgressPolicy {
					t.Fatalf("shared pool settings missing: %s", raw)
				}
				if plan.AllowedWorkflows == nil || !slices.Equal(plan.AllowedWorkflows, tc.groupWorkflows) {
					t.Fatalf("workflow limit missing: %s", raw)
				}
				in.Apply, in.PreviewID, in.Acknowledge = true, plan.PreviewID, noticeIDs(plan.Confirmations)
				migrate(t, svc, in, 202)
			}
			in := poolMigrationRequest{Direction: migrateToDedicated, PoolID: shared.ID, Repositories: []string{"acme/app"}}
			if tc.blocked != "" {
				before := poolState(t, db)
				plan, raw := migrate(t, svc, in, 200)
				if plan.Ready || !strings.Contains(noticeDetail(plan.Blockers, tc.blocked), releaseWorkflow) {
					t.Fatalf("want blocker %s: %s", tc.blocked, raw)
				}
				in.Apply, in.PreviewID, in.Acknowledge = true, plan.PreviewID, noticeIDs(plan.Confirmations)
				migrate(t, svc, in, 409)
				if fmt.Sprint(poolState(t, db)) != fmt.Sprint(before) {
					t.Fatal("a blocked migration changed the pools")
				}
				return
			}
			check(in, tc.back, tc.backDetail)
			if tc.dedicated == nil {
				return
			}
			idleListener(svc, "ded")
			in.Direction = migrateToShared
			check(in, tc.forward, tc.forwardDetail)
		})
	}
}

func TestPoolMigrationFailsClosedWhenWorkflowLimitIsUnknown(t *testing.T) {
	shared := sharedPool()
	shared.RunnerGroupID, shared.Image = 77, images.DefaultRunnerImage // The group no longer exists.
	in := poolMigrationRequest{Direction: migrateToDedicated, PoolID: shared.ID, Repositories: []string{"acme/app"}}
	svc, _, _ := migrationService(t, map[int64][]string{42: {"acme/app"}}, shared)
	if plan, raw := migrate(t, svc, in, 200); !plan.Ready || noticeDetail(plan.Confirmations, "workflow-limit-unknown") == "" {
		t.Fatalf("unknown limit not reported: %s", raw)
	} else if plan.AllowedWorkflows != nil || !strings.Contains(raw, `"allowedWorkflows":null`) {
		t.Fatalf("unknown limit shown as known: %s", raw)
	}
	shared.Isolation = core.IsolationContainerDinD
	svc, _, _ = migrationService(t, map[int64][]string{42: {"acme/app"}}, shared)
	svc.Policy.AllowPrivileged = true
	if plan, raw := migrate(t, svc, in, 200); plan.Ready || noticeDetail(plan.Blockers, "workflow-limit-unknown") == "" {
		t.Fatalf("unknown limit on privileged runners not blocked: %s", raw)
	}
}

func TestPoolMigrationConfirmationCoversOnlyItsWarning(t *testing.T) {
	shared := sharedPool()
	repos := []string{"acme/app", "acme/web"}
	shared.AllowedRepositories, shared.ScaleSetDisabled = repos, true
	svc, db, _ := migrationService(t, map[int64][]string{42: repos}, shared, dedicatedPool("ded-app", "acme/app"), dedicatedPool("ded-web", "acme/web"))
	in := poolMigrationRequest{Direction: migrateToShared, PoolID: shared.ID, Repositories: repos}
	svc.recordListenerReport("ded-app", "ready", "", &listenerJobs{Available: 1})
	plan, raw := migrate(t, svc, in, 200)
	if detail := noticeDetail(plan.Confirmations, "jobs-waiting"); !strings.Contains(detail, "ded-app") || strings.Contains(detail, "ded-web") {
		t.Fatalf("waiting pools: %s", raw)
	}
	in.Apply, in.PreviewID, in.Acknowledge = true, plan.PreviewID, noticeIDs(plan.Confirmations)
	svc.recordListenerReport("ded-web", "ready", "", &listenerJobs{Available: 1})
	if _, raw := migrate(t, svc, in, 409); !strings.Contains(raw, "ded-web") {
		t.Fatalf("an old confirmation covered a new warning: %s", raw)
	}
	if !poolState(t, db)[shared.ID].ScaleSetDisabled {
		t.Fatal("pools changed without the new confirmation")
	}
	// A warning that went away needs no answer.
	idleListener(svc, "ded-web")
	migrate(t, svc, in, 202)
}

func TestPoolMigrationCommitRefusesChangedPool(t *testing.T) {
	stored := dedicatedPool("ded-app", "acme/app")
	svc, db, _ := migrationService(t, map[int64][]string{42: {"acme/app"}}, stored)
	planned := poolState(t, db)[stored.ID]
	after := planned
	after.ScaleSetDisabled = true
	plan := &poolMigrationPlan{edits: []poolEdit{{&planned, after}}}
	changed := planned
	changed.MaxConcurrency = 9
	if err := db.UpsertPool(t.Context(), changed); err != nil {
		t.Fatal(err)
	}
	if status, err := svc.commitPoolMigration(t.Context(), plan); status != http.StatusConflict || err == nil {
		t.Fatalf("status=%d err=%v", status, err)
	}
	if got := poolState(t, db)[stored.ID]; got.MaxConcurrency != 9 || got.ScaleSetDisabled {
		t.Fatalf("a concurrent edit was overwritten: %+v", got)
	}
}

func TestPoolMigrationNamesRepositoriesLeftWithoutPool(t *testing.T) {
	shared := sharedPool()
	shared.AllowedRepositories, shared.ScaleSetDisabled = []string{"acme/app", "acme/web", "acme/api"}, true
	svc, _, _ := migrationService(t, map[int64][]string{42: shared.AllowedRepositories}, shared, dedicatedPool("ded-api", "acme/api"))
	plan, raw := migrate(t, svc, poolMigrationRequest{Direction: migrateToDedicated, PoolID: shared.ID, Repositories: []string{"acme/app"}}, 200)
	if !plan.Ready || len(plan.Notes) != 1 || !strings.Contains(plan.Notes[0], "so acme/web will have no enabled pool") {
		t.Fatalf("notes: %s", raw)
	}
}

func TestNewSharedPoolGetsTheSizeOfItsClass(t *testing.T) {
	svc, _, _ := migrationService(t, map[int64][]string{42: {"acme/app"}})
	svc.Policy.AllowPrivileged = true
	in := poolMigrationRequest{Direction: migrateToShared, Pool: newSharedRequest(), Repositories: []string{"acme/app"}}
	in.Pool.Resources = core.Resources{}
	plan, _ := migrate(t, svc, in, 200)
	if got := plan.SharedPool.Resources; got.MemoryBytes != 4<<30 || got.DiskBytes != 20<<30 {
		t.Fatalf("standard size %+v", got)
	}
	in.Pool.ScaleSetName, in.Pool.Isolation = publisherScaleSetName, core.IsolationContainerDinD
	plan, _ = migrate(t, svc, in, 200)
	if got := plan.SharedPool.Resources; got.MemoryBytes != 8<<30 || got.DiskBytes != 40<<30 {
		t.Fatalf("publisher size %+v", got)
	}
}

func TestOrganizationPoolUpdateKeepsOmittedSettings(t *testing.T) {
	standard := fullSharedPool(t)
	standard.Resources = core.Resources{CPUMillis: 1500, MemoryBytes: 3 << 30, GPUs: 1} // No disk limit.
	publisher := standard
	publisher.ScaleSetName, publisher.Labels, publisher.Isolation = publisherScaleSetName, []string{publisherScaleSetName}, core.IsolationContainerDinD
	publisher.Resources = core.Resources{CPUMillis: 2500, MemoryBytes: 4 << 30, DiskBytes: 20 << 30}
	for name, stored := range map[string]core.RunnerPool{"standard": standard, "publisher": publisher} {
		t.Run(name, func(t *testing.T) {
			svc, db, catalog := migrationService(t, map[int64][]string{42: {"acme/app"}}, stored)
			svc.Policy.AllowPrivileged = true
			catalog.workflows = []string{releaseWorkflow}
			want := poolState(t, db)[stored.ID]
			update := func(extra string, change func(*core.RunnerPool)) {
				t.Helper()
				orgRequest(t, svc, orgRoute, fmt.Sprintf(`{"organization":"ACME","installationId":7,"scaleSetName":%q,"allowedRepositories":["acme/app"]%s}`, strings.ToUpper(stored.ScaleSetName), extra), 202)
				got := poolState(t, db)[stored.ID]
				change(&want)
				want.LearningResetAt = got.LearningResetAt // A new size starts a new learning window.
				if !reflect.DeepEqual(got, want) {
					t.Fatalf("update %q:\n got %+v\nwant %+v", extra, got, want)
				}
			}
			update("", func(*core.RunnerPool) {})
			update(`,"resources":{},"allowedWorkflows":null`, func(*core.RunnerPool) {})
			update(`,"resources":{"cpuMillis":3000}`, func(p *core.RunnerPool) { p.Resources.CPUMillis = 3000 })
			update(`,"resources":{"memoryBytes":6442450944}`, func(p *core.RunnerPool) { p.Resources.MemoryBytes = 6 << 30 })
			update(`,"maxConcurrency":3,"minIdle":0`, func(p *core.RunnerPool) { p.MaxConcurrency, p.MinIdle = 3, 0 })
			update(`,"egressPolicy":"open"`, func(p *core.RunnerPool) { p.EgressPolicy, p.EgressAllow = "", nil })
			// An empty list is a request, not an omission.
			update(`,"allowedWorkflows":[]`, func(p *core.RunnerPool) { p.AllowedWorkflows = nil })
			events, err := db.ListAudit(t.Context(), 50)
			if err != nil {
				t.Fatal(err)
			}
			for _, detail := range []string{" workflows=1->0 ", " [" + releaseWorkflow + "]->all", "->3000m/", " max=7->3"} {
				if !slices.ContainsFunc(events, func(e core.AuditEvent) bool { return strings.Contains(e.SafeDetail, detail) }) {
					t.Errorf("audit log does not mention %q: %+v", detail, events)
				}
			}
		})
	}
}

func TestPoolMigrationConfirmationCoversWholeWorkflowList(t *testing.T) {
	workflows := func(last string) []string {
		var out []string
		for _, name := range []string{"a", "b", "c", last} {
			out = append(out, "acme/app/.github/workflows/"+name+".yml@refs/heads/main")
		}
		return out
	}
	for _, direction := range []string{migrateToShared, migrateToDedicated} {
		t.Run(direction, func(t *testing.T) {
			shared, old := sharedPool(), dedicatedPool("ded", "acme/app")
			shared.ScaleSetDisabled, old.ScaleSetDisabled = direction == migrateToShared, direction == migrateToDedicated
			svc, _, catalog := migrationService(t, map[int64][]string{42: {"acme/app"}}, shared, old)
			catalog.workflows = workflows("d")
			in := poolMigrationRequest{Direction: direction, PoolID: shared.ID, Repositories: []string{"acme/app"}}
			plan, raw := migrate(t, svc, in, 200)
			if !plan.Ready || !strings.Contains(raw, "and 1 more") {
				t.Fatalf("preview: %s", raw)
			}
			in.Apply, in.PreviewID, in.Acknowledge = true, plan.PreviewID, noticeIDs(plan.Confirmations)
			catalog.workflows = workflows("e") // The shown text stays the same.
			if _, raw := migrate(t, svc, in, 409); !strings.Contains(raw, "workflow-allowlist") {
				t.Fatalf("changed workflow list accepted: %s", raw)
			}
			catalog.workflows = workflows("d")
			migrate(t, svc, in, 202)
		})
	}
}

// fullSharedPool has a value in every field, so that a field added to pools
// later fails the tests below until someone decides what a move does with it.
func fullSharedPool(t *testing.T) core.RunnerPool {
	t.Helper()
	p := sharedPool()
	p.Name, p.Labels, p.Image = "custom-name", []string{"runnerhub", "extra"}, "example.test/runner:1"
	p.Resources = core.Resources{CPUMillis: 1500, MemoryBytes: 3 << 30, DiskBytes: 9 << 30, GPUs: 1}
	p.MaxConcurrency, p.MinIdle, p.MaxIdleAgeSeconds, p.AdmissionWeight = 7, 1, 900, 3
	p.AdaptiveWarmMax = 2
	p.HostSelector, p.AutoTuneResources = map[string]string{"zone": "ci"}, true
	p.EgressPolicy, p.EgressAllow = core.EgressInternetOnly, []string{"10.0.5.1"}
	p.AllowedWorkflows, p.TrustClass = []string{releaseWorkflow}, core.TrustTrusted
	p.LearningResetAt = time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	p.GitHubRepositoryIDs = map[string]int64{"acme/app": 1}
	v := reflect.ValueOf(p)
	for i := range v.NumField() {
		if name := v.Type().Field(i).Name; v.Field(i).IsZero() && name != "ScaleSetDisabled" {
			t.Fatalf("core.RunnerPool has a new field %s: give it a value here, then handle it in compareSettings, newDedicatedPool and keepStoredSettings", name)
		}
	}
	return p
}

func TestCompareSettingsCoversEveryPoolField(t *testing.T) {
	// These are not differences in how a job runs, or are reported elsewhere.
	elsewhere := map[string]string{
		"ID": "identity", "Name": "identity", "Scope": "identity", "GitHubInstallationID": "identity", "RunnerGroupID": "identity",
		"AllowedRepositories": "the move itself", "ScaleSetDisabled": "the move itself",
		"Labels": "label-conflict", "ScaleSetName": "label-conflict", "Isolation": "isolation-differs",
		"MaxConcurrency": "change list and less-concurrency", "TrustClass": "only trusted pools move",
		"LearningResetAt": "measurements, not a setting", "GitHubRepositoryIDs": "identity",
	}
	full := fullSharedPool(t)
	fields := reflect.TypeOf(full)
	for i := range fields.NumField() {
		name := fields.Field(i).Name
		if elsewhere[name] != "" {
			continue
		}
		var plain core.RunnerPool
		changed := plain
		reflect.ValueOf(&changed).Elem().Field(i).Set(reflect.ValueOf(full).Field(i))
		if name == "EgressAllow" {
			plain.EgressPolicy, changed.EgressPolicy = core.EgressInternetOnly, core.EgressInternetOnly
		}
		var plan poolMigrationPlan
		plan.compareSettings("acme/app", plain, changed)
		plan.compareSettings("acme/app", changed, plain)
		if len(plan.Confirmations)+len(plan.Blockers) == 0 {
			t.Errorf("a move does not report a different %s", name)
		}
	}
}

func TestNewDedicatedPoolCopiesEveryPoolField(t *testing.T) {
	notCopied := []string{"ID", "Name", "Scope", "RunnerGroupID", "AllowedRepositories", // Its own identity.
		"AllowedWorkflows", "MinIdle", "AdaptiveWarmMax", "MaxConcurrency", "LearningResetAt"} // Documented in docs/SHARED_POOLS.md.
	shared := fullSharedPool(t)
	got := newDedicatedPool(shared, "acme/app")
	a, b := reflect.ValueOf(shared), reflect.ValueOf(got)
	for i := range a.NumField() {
		name := a.Type().Field(i).Name
		if !slices.Contains(notCopied, name) && !reflect.DeepEqual(a.Field(i).Interface(), b.Field(i).Interface()) {
			t.Errorf("%s: got %v, the shared pool has %v", name, b.Field(i), a.Field(i))
		}
	}
}

func TestPoolMigrationKeepsAdmissionWeight(t *testing.T) {
	repos := []string{"acme/app", "acme/web"}
	app, web := dedicatedPool("ded-app", repos[0]), dedicatedPool("ded-web", repos[1])
	app.AdmissionWeight, web.AdmissionWeight = 3, 3
	svc, db, catalog := migrationService(t, map[int64][]string{42: repos}, app, web)
	in := poolMigrationRequest{Direction: migrateToShared, Pool: newSharedRequest(), Repositories: repos}
	plan, raw := migrate(t, svc, in, 200)
	if plan.SharedPool.AdmissionWeight != 3 || strings.Contains(raw, "admission weight") {
		t.Fatalf("equal weights not taken over: %s", raw)
	}
	in.Apply, in.PreviewID, in.Acknowledge = true, plan.PreviewID, noticeIDs(plan.Confirmations)
	migrate(t, svc, in, 202)
	var shared core.RunnerPool
	for _, p := range poolState(t, db) {
		if p.Scope.Kind == core.ScopeOrganization {
			shared = p
		}
	}
	if shared.AdmissionWeight != 3 {
		t.Fatalf("saved shared pool %+v", shared)
	}

	// Moving back names a weight that differs.
	stored := poolState(t, db)[app.ID]
	stored.AdmissionWeight = 5
	if err := db.UpsertPool(t.Context(), stored); err != nil {
		t.Fatal(err)
	}
	idleListener(svc, shared.ID)
	catalog.orgs["acme"].groups[42] = []string{repos[1]}
	back := poolMigrationRequest{Direction: migrateToDedicated, PoolID: shared.ID, Repositories: repos[:1]}
	if plan, raw := migrate(t, svc, back, 200); !strings.Contains(noticeDetail(plan.Confirmations, "settings-differ"), "admission weight 3 becomes 5") {
		t.Fatalf("changed weight not reported: %s", raw)
	}

	// Different weights cannot all be kept, so each change is named.
	web.AdmissionWeight = 0
	svc, _, _ = migrationService(t, map[int64][]string{42: repos}, app, web)
	in = poolMigrationRequest{Direction: migrateToShared, Pool: newSharedRequest(), Repositories: repos}
	if plan, raw := migrate(t, svc, in, 200); plan.SharedPool.AdmissionWeight != 0 || !strings.Contains(raw, "admission weight 3 becomes 1") {
		t.Fatalf("dropped weight not reported: %s", raw)
	}
}

func TestPoolMigrationConfirmsAnotherAdaptiveMaximum(t *testing.T) {
	for _, direction := range []string{migrateToShared, migrateToDedicated} {
		t.Run(direction, func(t *testing.T) {
			shared, old := sharedPool(), dedicatedPool("ded", "acme/app")
			shared.ScaleSetDisabled, old.ScaleSetDisabled = direction == migrateToShared, direction == migrateToDedicated
			shared.AdaptiveWarmMax, old.AdaptiveWarmMax = 1, 2
			want := "adaptive warm maximum 1 becomes 2"
			if direction == migrateToShared {
				want = "adaptive warm maximum 2 becomes 1"
			}
			svc, db, _ := migrationService(t, map[int64][]string{42: {"acme/app"}}, shared, old)
			in := poolMigrationRequest{Direction: direction, PoolID: shared.ID, Repositories: []string{"acme/app"}}
			plan, raw := migrate(t, svc, in, 200)
			if !strings.Contains(noticeDetail(plan.Confirmations, "settings-differ"), want) {
				t.Fatalf("change not reported: %s", raw)
			}
			in.Apply, in.PreviewID = true, plan.PreviewID
			if _, raw := migrate(t, svc, in, 409); !strings.Contains(raw, want) {
				t.Fatalf("applied without a confirmation: %s", raw)
			}
			in.Acknowledge = noticeIDs(plan.Confirmations)
			migrate(t, svc, in, 202)
			if got := poolState(t, db); got[shared.ID].AdaptiveWarmMax != 1 || got[old.ID].AdaptiveWarmMax != 2 {
				t.Fatalf("a move changed a stored maximum: %+v", got)
			}
		})
	}
}

// One shared reserve must not become one for each repository.
func TestNewPoolsStartWithoutAdaptiveRunners(t *testing.T) {
	const notice = "the adaptive warm maximum of 2 is not carried over"
	repos := []string{"acme/app", "acme/web"}
	apply := func(t *testing.T, svc *Service, in poolMigrationRequest) {
		t.Helper()
		plan, raw := migrate(t, svc, in, 200)
		detail := noticeDetail(plan.Confirmations, "settings-differ")
		if !strings.Contains(detail, notice) || strings.Count(raw, notice) != len(repos) {
			t.Fatalf("preview: %s", raw)
		}
		in.Apply, in.PreviewID = true, plan.PreviewID
		migrate(t, svc, in, 409)
		in.Acknowledge = noticeIDs(plan.Confirmations)
		migrate(t, svc, in, 202)
	}
	enabled := func(t *testing.T, db *store.SQLite, kind core.ScopeKind, want int) {
		t.Helper()
		found := 0
		for _, p := range poolState(t, db) {
			if p.Scope.Kind == kind && !p.ScaleSetDisabled {
				found++
				if p.AdaptiveWarmMax != 0 {
					t.Errorf("%s keeps up to %d adaptive runners", p.Name, p.AdaptiveWarmMax)
				}
			}
		}
		if found != want {
			t.Fatalf("%d new pools, want %d", found, want)
		}
	}
	t.Run(migrateToDedicated, func(t *testing.T) {
		shared := sharedPool()
		shared.AllowedRepositories, shared.AdaptiveWarmMax = repos, 2
		svc, db, _ := migrationService(t, map[int64][]string{42: repos}, shared)
		apply(t, svc, poolMigrationRequest{Direction: migrateToDedicated, PoolID: shared.ID, Repositories: repos})
		enabled(t, db, core.ScopeRepository, 2)
	})
	t.Run(migrateToShared, func(t *testing.T) {
		app, web := dedicatedPool("ded-app", repos[0]), dedicatedPool("ded-web", repos[1])
		app.AdaptiveWarmMax, web.AdaptiveWarmMax = 2, 2
		svc, db, _ := migrationService(t, map[int64][]string{42: repos}, app, web)
		apply(t, svc, poolMigrationRequest{Direction: migrateToShared, Pool: newSharedRequest(), Repositories: repos})
		enabled(t, db, core.ScopeOrganization, 1)
	})
}

func TestWorkflowTextIsSorted(t *testing.T) {
	in := []string{"d", "b", "c", "a"}
	if got := workflowText(in); got != "a, b, c and 1 more" || in[0] != "d" {
		t.Fatalf("%q, input %v", got, in)
	}
}

// restrictedOldName serves the repository that GitHub now calls acme/app.
func restrictedOldName() core.RunnerPool {
	p := dedicatedPool("restricted", "acme/old")
	p.EgressPolicy, p.GitHubRepositoryIDs = core.EgressInternetOnly, map[string]int64{"acme/old": 1}
	return p
}

func openSharedPool(repositories ...string) core.RunnerPool {
	p := dedicatedPool("shared", "acme/")
	p.Scope = core.GitHubScope{Kind: core.ScopeOrganization, Owner: "acme"}
	p.ScaleSetName, p.Labels, p.RunnerGroupID, p.AllowedRepositories = "runnerhub-org", []string{"runnerhub-org"}, 42, repositories
	return p
}

func TestMoveToSharedPoolReportsRestrictionElsewhere(t *testing.T) {
	groups := map[int64][]string{42: {"acme/app", "acme/web"}}
	in := poolMigrationRequest{Direction: migrateToShared, PoolID: "shared", Repositories: []string{"acme/app"}}
	svc, db, _ := migrationService(t, groups, openSharedPool("acme/web"), restrictedOldName())
	plan, raw := migrate(t, svc, in, 200)
	if detail := noticeDetail(plan.Confirmations, "network-restriction"); !strings.Contains(detail, `pool "restricted" restricts the network access`) {
		t.Fatalf("not reported: %s", raw)
	}
	in.Apply, in.PreviewID = true, plan.PreviewID
	if _, raw := migrate(t, svc, in, 409); !strings.Contains(raw, "network-restriction") {
		t.Fatalf("applied without a confirmation: %s", raw)
	}
	in.Apply = false
	migrateAll(t, svc, in, noticeCodes(plan.Confirmations)...)
	if p := poolState(t, db)["shared"]; p.RepositoryID("acme/app") != 1 {
		t.Fatalf("no repository ID saved: %+v", p.GitHubRepositoryIDs)
	}

	created := newSharedRequest()
	svc, _, _ = migrationService(t, groups, restrictedOldName())
	plan, raw = migrate(t, svc, poolMigrationRequest{Direction: migrateToShared, Pool: created, Repositories: in.Repositories}, 200)
	if noticeDetail(plan.Confirmations, "network-restriction") == "" {
		t.Fatalf("not reported for a new pool: %s", raw)
	}
	// A restricted shared pool next to a looser pool with another label.
	restricted, open := openSharedPool("acme/web"), dedicatedPool("open", "acme/app")
	restricted.EgressPolicy = core.EgressInternetOnly
	open.ScaleSetName, open.Labels = "other", []string{"other"}
	svc, _, _ = migrationService(t, groups, restricted, open)
	plan, raw = migrate(t, svc, in, 200)
	if !strings.Contains(noticeDetail(plan.Confirmations, "network-restriction"), `pool "open" serves a repository`) {
		t.Fatalf("looser pool not reported: %s", raw)
	}
	svc, _, _ = migrationService(t, groups, openSharedPool("acme/web"), dedicatedPool("unrelated", "acme/api"))
	if plan, raw = migrate(t, svc, in, 200); noticeDetail(plan.Confirmations, "network-restriction") != "" {
		t.Fatalf("reported without a restriction: %s", raw)
	}
}

func TestMoveToDedicatedPoolFollowsRepositoryID(t *testing.T) {
	groups := map[int64][]string{42: {"acme/app", "acme/web"}}
	in := poolMigrationRequest{Direction: migrateToDedicated, PoolID: "shared", Repositories: []string{"acme/app"}}
	id := orgsCatalog{}.repo("acme/app").ID
	restricted := restrictedOldName()
	restricted.GitHubRepositoryIDs = map[string]int64{"acme/old": id}
	for _, saved := range []int64{0, 99} {
		shared := openSharedPool("acme/app", "acme/web")
		shared.GitHubRepositoryIDs = map[string]int64{"acme/app": saved, "acme/web": 2}
		svc, _, _ := migrationService(t, groups, shared, restricted)
		if plan, raw := migrate(t, svc, in, 200); plan.Ready || !strings.Contains(noticeDetail(plan.Blockers, "repository-check"), "now belongs to a repository whose network access") {
			t.Fatalf("saved ID %d: a pool that could not start is created: %s", saved, raw)
		}
	}
	shared := openSharedPool("acme/app", "acme/web")
	shared.GitHubRepositoryIDs = map[string]int64{"acme/app": id, "acme/web": 2}
	svc, db, _ := migrationService(t, groups, shared, restricted)
	plan, raw := migrate(t, svc, in, 200)
	if noticeDetail(plan.Confirmations, "network-restriction") == "" {
		t.Fatalf("not reported: %s", raw)
	}
	migrateAll(t, svc, in, noticeCodes(plan.Confirmations)...)
	for poolID, p := range poolState(t, db) {
		if poolID == "shared" && (p.RepositoryID("acme/app") != 0 || p.RepositoryID("acme/web") != 2) ||
			poolID != "shared" && poolID != "restricted" && p.RepositoryID("acme/app") != id {
			t.Errorf("%s: IDs %v", poolID, p.GitHubRepositoryIDs)
		}
	}
}

func TestSharedPoolSaveReportsRestrictionElsewhere(t *testing.T) {
	groups := map[int64][]string{42: {"acme/web"}}
	svc, _, _ := migrationService(t, groups, openSharedPool("acme/web"), restrictedOldName())
	save := func(repositories string) string {
		t.Helper()
		return orgRequest(t, svc, orgRoute, `{"organization":"acme","scaleSetName":"runnerhub-org","installationId":7,"allowedRepositories":[`+repositories+`],"enabled":true}`, 202)
	}
	if got := save(`"acme/web"`); strings.Contains(got, `"notice"`) {
		t.Fatalf("unrelated save: %s", got)
	}
	groups[42] = []string{"acme/app", "acme/web"}
	if got := save(`"acme/web","acme/app"`); !strings.Contains(got, `"notice":"Check the network access: pool \"restricted\" restricts`) {
		t.Fatalf("no notice: %s", got)
	}
	if got := save(`"acme/web","acme/app"`); strings.Contains(got, `"notice"`) {
		t.Fatalf("told again about an accepted repository: %s", got)
	}
}

func TestOrganizationPoolAuditKeepsChangesWhenCut(t *testing.T) {
	before := sharedPool()
	before.AllowedWorkflows = []string{releaseWorkflow}
	for i := range 60 {
		before.EgressAllow = append(before.EgressAllow, fmt.Sprintf("10.0.%d.0/24", i))
	}
	before.EgressPolicy = core.EgressInternetOnly
	after := before
	after.AllowedWorkflows, after.MaxConcurrency = nil, before.MaxConcurrency+1
	got := organizationPoolAudit(&before, after)
	for _, want := range []string{" workflows=1->0 ", " max=", " egress=internet-only"} {
		if len(got) != 512 || !strings.Contains(got, want) {
			t.Errorf("%q is missing in %q", want, got)
		}
	}
}

func TestSharedRestrictionNoticeNamesBothProblems(t *testing.T) {
	const id = 5
	pool := func(name string, allow ...string) core.RunnerPool {
		p := repositoryPoolAt(name, "acme/app", id, nil)
		if name != "open" {
			p.EgressPolicy, p.EgressAllow = core.EgressInternetOnly, allow
		}
		return p
	}
	before := core.RunnerPool{ID: "shared", Name: "shared", Scope: core.GitHubScope{Kind: core.ScopeOrganization, Owner: "acme"},
		AllowedRepositories: []string{"acme/web"}, EgressPolicy: core.EgressInternetOnly, EgressAllow: []string{"10.0.0.5"}}
	after := before
	after.AllowedRepositories = []string{"acme/web", "acme/app"}
	after.SetRepositoryID("acme/app", id)
	open, strict := `pool "open" serves a repository`, `pool "strict" restricts`
	for name, tc := range map[string]struct {
		pools []core.RunnerPool
		want  []string
	}{
		"looser":   {[]core.RunnerPool{before, pool("open")}, []string{open}}, // Both have the same saved ID.
		"stricter": {[]core.RunnerPool{before, pool("strict")}, []string{strict}},
		"both":     {[]core.RunnerPool{before, pool("open"), pool("strict")}, []string{open, strict}},
	} {
		got := sharedRestrictionNotice(&before, after, tc.pools)
		for _, text := range []string{open, strict} {
			if strings.Contains(got, text) != slices.Contains(tc.want, text) {
				t.Errorf("%s: %q", name, got)
			}
		}
		if again := sharedRestrictionNotice(&after, after, append([]core.RunnerPool{after}, tc.pools[1:]...)); strings.Contains(again, open) {
			t.Errorf("%s: told again without a new repository: %q", name, again)
		}
	}
}
