package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/agent"
	"github.com/eutelic/runnerhub/internal/auth"
	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/deployer"
	"github.com/eutelic/runnerhub/internal/githubrunner"
	"github.com/eutelic/runnerhub/internal/policy"
	"github.com/eutelic/runnerhub/internal/provider"
	"github.com/eutelic/runnerhub/internal/store"
)

func egressRequest(t *testing.T, svc *Service, role, method, path string, body any, want int) {
	t.Helper()
	b, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest(method, path, bytes.NewReader(b))
	r.Header.Set("Authorization", "Bearer "+role)
	w := httptest.NewRecorder()
	svc.Handler().ServeHTTP(w, r)
	if w.Code != want {
		t.Fatalf("%s %s as %s got %d want %d: %s", method, path, role, w.Code, want, w.Body)
	}
}

func TestPoolEgressAPI(t *testing.T) {
	svc, db := setupScaleJITTestService(t)
	svc.Catalog = &changingCatalog{repo: githubrunner.Repository{FullName: "acme/app", Private: true}}
	svc.Auth = auth.New(auth.Config{APIKeys: map[string]auth.Principal{
		"admin": {Name: "admin", Role: auth.RoleAdmin}, "operator": {Name: "operator", Role: auth.RoleOperator},
		"granted": {Name: "granted", Role: auth.RoleAdmin, Granted: true},
	}})
	check := func(step, policy string, allow ...string) {
		t.Helper()
		p, err := db.GetPool(t.Context(), "p")
		if err != nil || p.EgressPolicy != policy || !slices.Equal(p.EgressAllow, allow) {
			t.Fatalf("%s: policy=%q allow=%v err=%v", step, p.EgressPolicy, p.EgressAllow, err)
		}
	}
	const pools, resources = "/api/v1/pools", "/api/v1/pools/p/resources"
	pool := trustedRepository()

	egressRequest(t, svc, "admin", http.MethodPost, pools, pool, 201)
	check("a pool without the setting", "")

	restrict := map[string]any{"egressPolicy": "internet-only", "egressAllow": []string{"192.168.1.10/32:5000"}}
	egressRequest(t, svc, "operator", http.MethodPatch, resources, restrict, 403)
	check("operator edit", "")
	// Any admin may change it, not only the owner.
	egressRequest(t, svc, "granted", http.MethodPatch, resources, restrict, 200)
	check("admin edit", "internet-only", "192.168.1.10:5000")

	// Neither an unrelated edit nor a bootstrap script's upsert lifts it.
	egressRequest(t, svc, "operator", http.MethodPatch, resources, map[string]any{"maxConcurrency": 3}, 200)
	check("unrelated edit", "internet-only", "192.168.1.10:5000")
	egressRequest(t, svc, "operator", http.MethodPost, pools, pool, 201)
	check("upsert without the setting", "internet-only", "192.168.1.10:5000")
	open := pool
	open.EgressPolicy = core.EgressOpen
	egressRequest(t, svc, "operator", http.MethodPost, pools, open, 403)
	egressRequest(t, svc, "operator", http.MethodPatch, resources, map[string]any{"egressAllow": []string{}}, 403)
	check("operator bypass", "internet-only", "192.168.1.10:5000")

	egressRequest(t, svc, "admin", http.MethodPatch, resources, map[string]any{"egressPolicy": "lan"}, 400)
	egressRequest(t, svc, "admin", http.MethodPatch, resources, map[string]any{"isolation": "host-persistent"}, 400)
	egressRequest(t, svc, "admin", http.MethodPatch, resources, map[string]any{"egressAllow": []string{}}, 200)
	check("cleared allowlist", "internet-only")
	egressRequest(t, svc, "admin", http.MethodPatch, resources, map[string]any{"egressPolicy": "open"}, 200)
	check("explicitly opened", "")

	events, err := db.ListAudit(t.Context(), 100)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(events, func(e core.AuditEvent) bool {
		return strings.Contains(e.SafeDetail, "egress=internet-only allow=[192.168.1.10:5000]")
	}) {
		t.Fatalf("egress change not audited: %+v", events)
	}
}

// The connect form edits an existing pool too, so it must keep, change and
// audit the profile like the pool endpoints do.
func TestConnectRepositoryEgress(t *testing.T) {
	db, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	svc := &Service{Store: db, GitHubAuth: newPreflightGitHubManager(t, orgDiscovery), Catalog: sharedCatalog()}
	const base = `{"installationId":7,"repository":"acme/app"`
	for _, step := range []struct{ extra, policy, audit string }{
		{`,"egressPolicy":"internet-only","egressAllow":["10.0.0.1:53"]}`, "internet-only", "acme/app egress=internet-only allow=[10.0.0.1:53]"},
		{`}`, "internet-only", "acme/app egress=internet-only allow=[10.0.0.1:53]"},
		{`,"egressPolicy":"open"}`, "", "acme/app egress=open"},
	} {
		orgRequest(t, svc, "/api/v1/github/connect", base+step.extra, 202)
		pools, err := db.ListPools(t.Context())
		if err != nil || len(pools) != 1 || pools[0].EgressPolicy != step.policy {
			t.Fatalf("%s: pools=%+v err=%v", step.extra, pools, err)
		}
		events, err := db.ListAudit(t.Context(), 1)
		if err != nil || len(events) != 1 || events[0].SafeDetail != step.audit {
			t.Fatalf("%s: audit=%+v err=%v", step.extra, events, err)
		}
	}
}

// A restricted profile covers a repository, so an operator must not get around
// it with another pool, whichever way that pool is made.
func TestOperatorCannotAddLooserPoolForRestrictedRepository(t *testing.T) {
	const (
		pools   = "/api/v1/pools"
		connect = "/api/v1/github/connect"
		profile = "/api/v1/github/profile"
		publish = "/api/v1/github/publisher"
		org     = "/api/v1/github/organization-pools"
	)
	second := func(edit func(*core.RunnerPool)) core.RunnerPool {
		p := trustedRepository()
		p.ID, p.Name, p.Labels = "second", "second", []string{"second"}
		if edit != nil {
			edit(&p)
		}
		return p
	}
	repository := func(extra map[string]any) map[string]any {
		body := map[string]any{"installationId": 7, "repository": "acme/app"}
		for k, v := range extra {
			body[k] = v
		}
		return body
	}
	restricted := func(edit func(*core.RunnerPool)) core.RunnerPool {
		p := trustedRepository()
		p.Labels, p.ScaleSetName = []string{"restricted"}, "restricted"
		p.EgressPolicy = core.EgressInternetOnly
		if edit != nil {
			edit(&p)
		}
		return p
	}
	organization := restricted(func(p *core.RunnerPool) {
		p.Scope = core.GitHubScope{Kind: core.ScopeOrganization, Owner: "acme"}
		p.AllowedRepositories = []string{"Acme/App"}
	})
	disabled := restricted(func(p *core.RunnerPool) { p.ScaleSetDisabled = true })
	openPool := second(nil)
	openPool.EgressPolicy = ""
	disabledOpen := openPool
	disabledOpen.ScaleSetDisabled = true
	twoLabels := func(labels ...string) core.RunnerPool {
		return second(func(p *core.RunnerPool) { p.Labels = labels })
	}
	ownName := func(labels ...string) core.RunnerPool {
		p := twoLabels(labels...)
		p.ScaleSetName = "runnerhub"
		return p
	}
	restrictedLabel := restricted(func(p *core.RunnerPool) { p.Labels = []string{"runnerhub"} })
	elsewhere := second(func(p *core.RunnerPool) { p.Scope.Repository = "other" })

	for _, tc := range []struct {
		name            string
		saved           []core.RunnerPool
		path            string
		body            any
		operator, admin int
	}{
		{"API", []core.RunnerPool{restricted(nil)}, pools, second(nil), 403, 201},
		{"API, disabled pool", []core.RunnerPool{restricted(nil)}, pools, disabledOpen, 403, 201},
		{"API, other letter case", []core.RunnerPool{restricted(nil)}, pools, second(func(p *core.RunnerPool) { p.Scope.Owner = "ACME" }), 403, 201},
		{"onboarding", []core.RunnerPool{restricted(nil)}, connect, repository(nil), 403, 202},
		{"custom profile", []core.RunnerPool{restricted(nil)}, profile, repository(map[string]any{"name": "fast", "enabled": true, "tags": []string{"fast"}}), 403, 202},
		{"publisher", []core.RunnerPool{restricted(nil)}, publish, repository(map[string]any{"enabled": true}), 403, 202},
		{"restricted organization pool", []core.RunnerPool{organization}, pools, second(nil), 403, 201},
		{"disabled restricted pool", []core.RunnerPool{disabled}, pools, second(nil), 403, 201},
		{"re-enabled open pool", []core.RunnerPool{restricted(nil), disabledOpen}, pools, openPool, 403, 201},
		{"open pool moved to the repository", []core.RunnerPool{restricted(nil), elsewhere}, pools, openPool, 403, 201},
		{"restricted pool moved away", []core.RunnerPool{restricted(nil)}, pools, restricted(func(p *core.RunnerPool) { p.Scope.Repository = "other" }), 403, 201},
		// Shared pools need the owner's session, which is an admin's.
		{"organization pool", []core.RunnerPool{restricted(nil)}, org, map[string]any{"organization": "acme", "installationId": 7, "runnerGroupId": 42, "scaleSetName": "shared", "allowedRepositories": []string{"acme/app"}}, 403, 202},
		// What stays possible.
		{"open pool that an admin kept", []core.RunnerPool{restricted(nil), openPool}, pools, second(func(p *core.RunnerPool) { p.MaxConcurrency = 5 }), 201, 201},
		{"open pool that takes the restricted pool's label", []core.RunnerPool{restricted(nil), openPool}, pools, second(func(p *core.RunnerPool) { p.Labels = []string{"restricted"} }), 403, 201},
		{"open pool that takes the restricted pool's label, its own scale-set name", []core.RunnerPool{restrictedLabel, ownName("second")}, pools, ownName("second", "runnerhub"), 403, 201},
		{"open pool with another scale-set name", []core.RunnerPool{restricted(nil), openPool}, pools, second(func(p *core.RunnerPool) { p.ScaleSetName = "second" }), 403, 201},
		{"open pool without a name, reconnected", []core.RunnerPool{restricted(nil), openPool}, connect, repository(nil), 202, 202},
		{"open pool with its labels reordered", []core.RunnerPool{restricted(nil), twoLabels("a", "b")}, pools, twoLabels("B", "a"), 201, 201},
		{"open pool that loses a label", []core.RunnerPool{restricted(nil), twoLabels("a", "b")}, pools, twoLabels("b"), 201, 201},
		{"restricted pool itself", []core.RunnerPool{restricted(nil)}, pools, restricted(func(p *core.RunnerPool) { p.MaxConcurrency = 5 }), 201, 201},
		{"another repository", []core.RunnerPool{restricted(nil)}, pools, elsewhere, 201, 201},
		{"no restricted pool", nil, connect, repository(nil), 202, 202},
	} {
		for role, want := range map[string]int{"operator": tc.operator, "admin": tc.admin} {
			t.Run(tc.name+" as "+role, func(t *testing.T) {
				svc, db := setupScaleJITTestService(t, tc.saved...)
				svc.Catalog = anyPrivateRepository{sharedCatalog()}
				svc.GitHubAuth = newPreflightGitHubManager(t, orgDiscovery)
				svc.Policy.AllowPrivileged = true
				svc.Auth = auth.New(auth.Config{APIKeys: map[string]auth.Principal{
					"admin": {Name: "admin", Role: auth.RoleAdmin}, "operator": {Name: "operator", Role: auth.RoleOperator}}})
				hosts, err := db.ListHosts(t.Context())
				if err != nil {
					t.Fatal(err)
				}
				egressRequest(t, svc, "admin", http.MethodPatch, "/api/v1/hosts/"+hosts[0].ID, map[string]any{"tags": map[string]string{"fast": "true"}}, 200)
				b, err := json.Marshal(tc.body)
				if err != nil {
					t.Fatal(err)
				}
				before, err := db.ListPools(t.Context())
				if err != nil {
					t.Fatal(err)
				}
				r := httptest.NewRequest(http.MethodPost, tc.path, bytes.NewReader(b))
				if tc.path != org || role == "admin" {
					orgOwnerSession(r) // GitHub lookups use the browser session; the key decides the role.
				}
				r.Header.Set("Authorization", "Bearer "+role)
				w := httptest.NewRecorder()
				svc.Handler().ServeHTTP(w, r)
				if w.Code != want {
					t.Fatalf("got %d want %d: %s", w.Code, want, w.Body)
				}
				if want != 403 {
					return
				}
				if !strings.Contains(w.Body.String(), "admin role required") && tc.path != org {
					t.Fatalf("refused for another reason: %s", w.Body)
				}
				if after, err := db.ListPools(t.Context()); err != nil || !reflect.DeepEqual(before, after) {
					t.Fatalf("a refused request changed the pools: %+v err=%v", after, err)
				}
			})
		}
	}
}

// A disabled pool may be the open one that an admin turned off when restricting
// its sibling, so nobody can start a runner from it by hand.
func TestDisabledPoolRefusesManualWorkers(t *testing.T) {
	open := trustedRepository()
	open.ScaleSetDisabled = true
	restricted := trustedRepository()
	restricted.ID, restricted.Name, restricted.Labels, restricted.EgressPolicy = "restricted", "restricted", []string{"restricted"}, core.EgressInternetOnly
	for _, role := range []string{"operator", "admin"} {
		svc, db := setupScaleJITTestService(t, open, restricted)
		gh := &recordingGitHub{}
		svc.GitHub = gh
		svc.Auth = auth.New(auth.Config{APIKeys: map[string]auth.Principal{
			"admin": {Name: "admin", Role: auth.RoleAdmin}, "operator": {Name: "operator", Role: auth.RoleOperator}}})
		start := func() *httptest.ResponseRecorder {
			r := httptest.NewRequest(http.MethodPost, "/api/v1/pools/p/workers", strings.NewReader("{}"))
			r.Header.Set("Authorization", "Bearer "+role)
			w := httptest.NewRecorder()
			svc.Handler().ServeHTTP(w, r)
			return w
		}
		if w := start(); w.Code != 403 || !strings.Contains(w.Body.String(), "is disabled") {
			t.Fatalf("%s: got %d: %s", role, w.Code, w.Body)
		}
		if workers, err := db.ListWorkers(t.Context()); err != nil || len(workers) != 0 || gh.calls != 0 {
			t.Fatalf("%s: workers=%d registrations=%d err=%v", role, len(workers), gh.calls, err)
		}
		enabled := open
		enabled.ScaleSetDisabled = false
		if err := db.UpsertPool(t.Context(), enabled); err != nil {
			t.Fatal(err)
		}
		if w := start(); strings.Contains(w.Body.String(), "is disabled") || gh.calls == 0 {
			t.Fatalf("%s: an enabled pool is refused too: %d %s", role, w.Code, w.Body)
		}
	}
}

// An admin may disable or restrict a pool while a request for a manual worker is
// still running. That worker must not start from the pool as it was before.
func TestManualWorkerRefusedWhenPoolChangesMeanwhile(t *testing.T) {
	disable := func(p *core.RunnerPool) { p.ScaleSetDisabled = true }
	restrict := func(p *core.RunnerPool) { p.EgressPolicy = core.EgressInternetOnly }
	for _, tc := range []struct {
		name       string
		edit       func(*core.RunnerPool)
		duringBody bool
		code       int
		deleted    []int64
	}{
		{"disabled while the body arrives", disable, true, 403, nil},
		{"disabled during registration", disable, false, 409, []int64{77}},
		{"restricted during registration", restrict, false, 409, []int64{77}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, db := setupScaleJITTestService(t, trustedRepository())
			change := func() {
				p := trustedRepository()
				tc.edit(&p)
				if err := db.UpsertPool(t.Context(), p); err != nil {
					t.Error(err)
				}
			}
			gh := &hookedGitHub{}
			svc.GitHub = gh
			var body io.Reader = strings.NewReader("{}")
			if tc.duringBody {
				body = io.MultiReader(readerFunc(func([]byte) (int, error) {
					if !svc.workerScheduleMu.TryLock() {
						t.Error("a slow body stalls admission")
					} else {
						svc.workerScheduleMu.Unlock()
					}
					change()
					return 0, io.EOF
				}), body)
			} else {
				gh.onRegister = change
			}
			w := httptest.NewRecorder()
			svc.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/v1/pools/p/workers", body))
			if w.Code != tc.code || !strings.Contains(w.Body.String(), "disabled") {
				t.Fatalf("got %d want %d: %s", w.Code, tc.code, w.Body)
			}
			if workers, err := db.ListWorkers(t.Context()); err != nil || len(workers) != 0 || !slices.Equal(gh.deleted, tc.deleted) {
				t.Fatalf("workers=%d deleted=%v err=%v", len(workers), gh.deleted, err)
			}
		})
	}
}

type hookedGitHub struct {
	apiFakeGH
	onRegister   func()
	deleteErr    error
	deleteCtxErr error
	deleteWithin time.Duration
}

func (g *hookedGitHub) DeleteRunner(ctx context.Context, scope core.GitHubScope, id int64) error {
	if deadline, ok := ctx.Deadline(); ok {
		g.deleteWithin = time.Until(deadline)
	}
	g.deleteCtxErr = ctx.Err()
	_ = g.apiFakeGH.DeleteRunner(ctx, scope, id)
	return g.deleteErr
}

func (g *hookedGitHub) GenerateJITConfig(ctx context.Context, r githubrunner.JITConfigRequest) (githubrunner.JITConfig, error) {
	if g.onRegister != nil {
		g.onRegister()
	}
	return g.apiFakeGH.GenerateJITConfig(ctx, r)
}

type readerFunc func([]byte) (int, error)

func (f readerFunc) Read(p []byte) (int, error) { return f(p) }

// The preflight must not promise an operator what the save refuses.
func TestOnboardingPreflightReportsRestrictedRepository(t *testing.T) {
	restricted := trustedRepository()
	restricted.Labels, restricted.ScaleSetName, restricted.EgressPolicy = []string{"runnerhub"}, "runnerhub", core.EgressInternetOnly
	svc, _ := setupScaleJITTestService(t, restricted)
	svc.Catalog = sharedCatalog()
	svc.GitHubAuth = newPreflightGitHubManager(t, orgDiscovery)
	svc.Auth = auth.New(auth.Config{APIKeys: map[string]auth.Principal{
		"admin": {Name: "admin", Role: auth.RoleAdmin}, "operator": {Name: "operator", Role: auth.RoleOperator}}})
	for _, tc := range []struct {
		role, body string
		refused    bool
	}{
		{"operator", `{"repository":"acme/app","profile":"custom","scaleSetName":"second"}`, true},
		{"admin", `{"repository":"acme/app","profile":"custom","scaleSetName":"second"}`, false},
		{"operator", `{"repository":"acme/app"}`, false}, // Edits the restricted pool, which stays restricted.
	} {
		r := httptest.NewRequest(http.MethodPost, "/api/v1/onboarding/preflight", strings.NewReader(tc.body))
		orgOwnerSession(r)
		r.Header.Set("Authorization", "Bearer "+tc.role)
		w := httptest.NewRecorder()
		svc.Handler().ServeHTTP(w, r)
		var got onboardingPreflightResponse
		if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || w.Code != 200 {
			t.Fatalf("%d %s: %v", w.Code, w.Body, err)
		}
		fix := slices.ContainsFunc(got.Fixes, func(f onboardingFix) bool { return f.Code == "restricted-network-profile" })
		if fix != tc.refused || got.Ready == tc.refused {
			t.Errorf("%s %s: ready=%t status=%s fixes=%+v", tc.role, tc.body, got.Ready, got.Status, got.Fixes)
		}
		for _, p := range got.Profiles {
			blocked := slices.ContainsFunc(p.Blockers, func(b string) bool { return strings.Contains(b, "admin role required") })
			if want := tc.role == "operator" && p.Profile != "standard"; blocked != want || blocked && p.Ready {
				t.Errorf("%s: profile %s ready=%t blockers=%v", tc.role, p.Profile, p.Ready, p.Blockers)
			}
		}
	}
}

// anyPrivateRepository lets a test use more repositories than the one the
// organization's runner group allows.
type anyPrivateRepository struct{ orgPoolCatalog }

func (anyPrivateRepository) GetRepository(_ context.Context, owner, name string) (githubrunner.Repository, error) {
	id := int64(1000)
	for _, c := range []byte(strings.ToLower(owner + "/" + name)) {
		id = id*31%1_000_003 + int64(c)
	}
	return githubrunner.Repository{ID: id, FullName: owner + "/" + name, Private: true}, nil
}

// ResolveRepository answers for a GitHub on which nothing was renamed.
func (c anyPrivateRepository) ResolveRepository(ctx context.Context, scope core.GitHubScope, _ int64, name string) (int64, error) {
	if !strings.EqualFold(name, scope.Owner+"/"+scope.Repository) {
		return 0, nil
	}
	repo, err := c.GetRepository(ctx, scope.Owner, scope.Repository)
	return repo.ID, err
}

func TestHeartbeatAsksForEgressCheckOnlyWhenNeeded(t *testing.T) {
	svc, db := setupScaleJITTestService(t)
	hosts, err := db.ListHosts(t.Context())
	if err != nil || len(hosts) != 1 {
		t.Fatalf("hosts=%v err=%v", hosts, err)
	}
	host := hosts[0]
	asks := func(step string, want bool) {
		t.Helper()
		b := agent.Heartbeat{HostID: host.ID, Capabilities: provider.Capabilities{Provider: "docker"}}
		if got := svc.wantsEgressCheck(t.Context(), b); got != want {
			t.Fatalf("%s: asked=%t, want %t", step, got, want)
		}
	}
	pool := trustedRepository()
	save := func(edit func(*core.RunnerPool)) {
		t.Helper()
		edit(&pool)
		if err := db.UpsertPool(t.Context(), pool); err != nil {
			t.Fatal(err)
		}
		svc.egressPoolsAt = svc.egressPoolsAt.Add(-egressPoolsLifetime)
	}
	asks("no pool", false)
	save(func(*core.RunnerPool) {})
	asks("open pool", false)
	save(func(p *core.RunnerPool) { p.EgressPolicy = core.EgressInternetOnly })
	svc.egressPoolsAt = time.Now()
	asks("pool list read moments ago", false)
	svc.egressPoolsAt = time.Time{}
	asks("restricted pool", true)
	if svc.wantsEgressCheck(t.Context(), agent.Heartbeat{HostID: host.ID, Capabilities: provider.Capabilities{Provider: "process"}}) {
		t.Fatal("asked a host that cannot run Docker pools")
	}
	save(func(p *core.RunnerPool) { p.HostSelector = map[string]string{"gpu": "true"} })
	asks("restricted pool for other hosts", false)
	save(func(p *core.RunnerPool) { p.HostSelector, p.ScaleSetDisabled = nil, true })
	asks("disabled pool", false)

	// A preflight for a profile that is not saved yet has to be answerable.
	draft := pool
	draft.ScaleSetDisabled = false
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost, "/api/v1/github/profile", nil)
	if _, ok := svc.checkRunnerProfileHosts(w, r, draft, true, ""); ok || !strings.Contains(w.Body.String(), "not verified") && !strings.Contains(w.Body.String(), "update the agent") {
		t.Fatalf("preflight: %s", w.Body)
	}
	asks("preflight", true)
	svc.egressChecks[host.ID] = time.Now().Add(-time.Second)
	asks("lapsed preflight", false)

	// The answer travels in a response header.
	save(func(p *core.RunnerPool) { p.ScaleSetDisabled = false })
	enrolled, err := svc.Hub.Enroll(t.Context(), "0123456789abcdef", agent.EnrollRequest{Name: "second", Provider: "docker",
		Capabilities: provider.Capabilities{Provider: "docker", Labels: map[string]string{"isolation.container-trusted": "true"}}})
	if err != nil {
		t.Fatal(err)
	}
	body, _ := json.Marshal(agent.Heartbeat{HostID: enrolled.HostID, Capabilities: provider.Capabilities{Provider: "docker",
		Labels: map[string]string{"isolation.container-trusted": "true"}}})
	r = httptest.NewRequest(http.MethodPost, "/api/v1/agent/heartbeat", bytes.NewReader(body))
	r.Header.Set("Authorization", "Bearer "+enrolled.AgentToken)
	w = httptest.NewRecorder()
	svc.Handler().ServeHTTP(w, r)
	if w.Code != http.StatusNoContent || w.Header().Get(agent.EgressCheckHeader) != "1" {
		t.Fatalf("heartbeat: %d %v %s", w.Code, w.Header(), w.Body)
	}
}

func TestTighterEgressProfileMarksIdleWorkersOutdated(t *testing.T) {
	svc, db := setupScaleJITTestService(t)
	pool := trustedRepository()
	pool.EgressPolicy, pool.EgressAllow = core.EgressInternetOnly, []string{"10.0.0.0/16", "192.168.1.10:5000"}
	if err := db.UpsertPool(t.Context(), pool); err != nil {
		t.Fatal(err)
	}
	hosts, err := db.ListHosts(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	worker := func(id, poolID string, state core.WorkerState, policy string, allow ...string) core.Worker {
		return core.Worker{ID: id, RunnerName: id, HostID: hosts[0].ID, PoolID: poolID, State: state, EgressPolicy: policy, EgressAllow: allow}
	}
	for _, w := range []core.Worker{
		worker("open", pool.ID, core.WorkerReady, ""),
		worker("wider", pool.ID, core.WorkerReady, core.EgressInternetOnly, "10.0.0.0/8"),
		// 10.0.0.1:443 could be the Docker host, which 10.0.0.0/16 leaves out.
		worker("exact", pool.ID, core.WorkerReady, core.EgressInternetOnly, "10.0.0.1:443"),
		worker("same", pool.ID, core.WorkerReady, core.EgressInternetOnly, "192.168.1.10:5000", "10.0.0.0/16"),
		worker("narrower", pool.ID, core.WorkerReady, core.EgressInternetOnly, "10.0.5.0/24:443"),
		worker("busy", pool.ID, core.WorkerBusy, ""),
		worker("starting", pool.ID, core.WorkerProvisioning, ""),
		worker("other-pool", "other", core.WorkerReady, ""),
	} {
		if err := db.UpsertWorker(t.Context(), w); err != nil {
			t.Fatal(err)
		}
	}
	outdated := func() []string {
		t.Helper()
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		r.SetPathValue("id", pool.ID)
		w := httptest.NewRecorder()
		svc.poolHealth(w, r)
		var health struct{ OutdatedEgressWorkers []string }
		if err := json.Unmarshal(w.Body.Bytes(), &health); err != nil || w.Code != 200 {
			t.Fatalf("code=%d err=%v", w.Code, err)
		}
		// The dashboard reads the same list from runtime health.
		w = httptest.NewRecorder()
		svc.runtimeHealth(w, httptest.NewRequest(http.MethodGet, "/", nil))
		var runtime []struct {
			PoolID                string
			OutdatedEgressWorkers []string
		}
		if err := json.Unmarshal(w.Body.Bytes(), &runtime); err != nil {
			t.Fatal(err)
		}
		i := slices.IndexFunc(runtime, func(h struct {
			PoolID                string
			OutdatedEgressWorkers []string
		}) bool {
			return h.PoolID == pool.ID
		})
		if i < 0 || len(runtime[i].OutdatedEgressWorkers) != len(health.OutdatedEgressWorkers) {
			t.Fatalf("runtime health=%+v, want %v", runtime, health.OutdatedEgressWorkers)
		}
		slices.Sort(health.OutdatedEgressWorkers)
		return health.OutdatedEgressWorkers
	}
	if got := outdated(); !slices.Equal(got, []string{"exact", "open", "wider"}) {
		t.Fatalf("outdated=%v", got)
	}
	// Loosening a profile is no reason to drop a runner.
	pool.EgressPolicy, pool.EgressAllow = "", nil
	if err := db.UpsertPool(t.Context(), pool); err != nil {
		t.Fatal(err)
	}
	if got := outdated(); len(got) != 0 {
		t.Fatalf("outdated=%v", got)
	}
}

// The client may leave, or GitHub may refuse, after the runner is registered.
// The runner must still go, or the audit log must name it.
func TestRefusedManualWorkerRemovesItsRunner(t *testing.T) {
	for _, tc := range []struct {
		name       string
		disconnect bool
		deleteErr  error
		audited    string
	}{
		{name: "client left", disconnect: true},
		{name: "already gone", deleteErr: githubrunner.ErrNotFound},
		{name: "refused", deleteErr: fmt.Errorf("%w: secret-response", githubrunner.ErrRemovalRefused), audited: "GitHub refused the removal"},
		{name: "client left, no answer", disconnect: true, deleteErr: fmt.Errorf("secret-response: %w", context.DeadlineExceeded), audited: "GitHub did not answer in time"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, db := setupScaleJITTestService(t, trustedRepository())
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			gh := &hookedGitHub{deleteErr: tc.deleteErr}
			gh.onRegister = func() {
				if tc.disconnect {
					cancel()
					return
				}
				p := trustedRepository()
				p.ScaleSetDisabled = true
				if err := db.UpsertPool(t.Context(), p); err != nil {
					t.Error(err)
				}
			}
			svc.GitHub = gh
			w := httptest.NewRecorder()
			svc.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/v1/pools/p/workers", strings.NewReader("{}")).WithContext(ctx))
			if w.Code < 400 || !slices.Equal(gh.deleted, []int64{77}) {
				t.Fatalf("code=%d deleted=%v: %s", w.Code, gh.deleted, w.Body)
			}
			if gh.deleteCtxErr != nil || gh.deleteWithin <= 0 || gh.deleteWithin > refusedRunnerRemovalTimeout {
				t.Fatalf("removal context: err=%v time left=%v", gh.deleteCtxErr, gh.deleteWithin)
			}
			events, err := db.ListAudit(t.Context(), 100)
			if err != nil {
				t.Fatal(err)
			}
			events = slices.DeleteFunc(events, func(e core.AuditEvent) bool { return e.Action != "remove_refused_runner" })
			if tc.audited == "" {
				if len(events) != 0 {
					t.Fatalf("unexpected audit entries: %+v", events)
				}
				return
			}
			if len(events) != 1 || events[0].ResourceID != "p" || !strings.Contains(events[0].SafeDetail, "GitHub runner 77 ") || !strings.Contains(events[0].SafeDetail, tc.audited) ||
				strings.Contains(events[0].SafeDetail, "secret") {
				t.Fatalf("audit: %+v", events)
			}
			if workers, err := db.ListWorkers(t.Context()); err != nil || len(workers) != 0 {
				t.Fatalf("workers=%d err=%v", len(workers), err)
			}
		})
	}
}

func scaleWorkerBody(t *testing.T) string {
	t.Helper()
	b, err := json.Marshal(createScaleWorkerRequest{RunnerName: "r", GitHubRunnerID: 101, JITConfig: encodeTestScaleJITConfig(t, 101, "r", 7, "https://github.com/acme/app")})
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// The listener acknowledges GitHub's message only after a 409, which it treats
// as a lack of capacity (TestPoolChangeRefusalIsAcknowledged in scaleset).
func TestScaleWorkerRefusedWhenPoolChangesMeanwhile(t *testing.T) {
	disable := func(p *core.RunnerPool) { p.ScaleSetDisabled = true }
	for name, tc := range map[string]struct {
		edit   func(*core.RunnerPool)
		before bool
	}{
		"disabled before the request": {disable, true},
		"disabled":                    {disable, false},
		"restricted":                  {func(p *core.RunnerPool) { p.EgressPolicy = core.EgressInternetOnly }, false},
	} {
		t.Run(name, func(t *testing.T) {
			svc, db := setupScaleJITTestService(t, trustedRepository())
			change := func() {
				p := trustedRepository()
				tc.edit(&p)
				if err := db.UpsertPool(t.Context(), p); err != nil {
					t.Error(err)
				}
			}
			var body io.Reader = strings.NewReader(scaleWorkerBody(t))
			if tc.before {
				change()
			} else {
				body = io.MultiReader(readerFunc(func([]byte) (int, error) { change(); return 0, io.EOF }), body)
			}
			w := httptest.NewRecorder()
			svc.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/v1/pools/p/scale-workers", body))
			if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "disabled") {
				t.Fatalf("got %d: %s", w.Code, w.Body)
			}
			if workers, err := db.ListWorkers(t.Context()); err != nil || len(workers) != 0 {
				t.Fatalf("workers=%d err=%v", len(workers), err)
			}
			events, err := db.ListAudit(t.Context(), 100)
			if err != nil || !slices.ContainsFunc(events, func(e core.AuditEvent) bool { return e.Action == "scale_request_worker" && e.Result == "denied" }) {
				t.Fatalf("refusal not audited: %+v err=%v", events, err)
			}
		})
	}
}

// poolReadStore runs a hook after the nth read of a pool.
type poolReadStore struct {
	*store.SQLite
	reads atomic.Int32
	after int32
	hook  func()
}

func (s *poolReadStore) GetPool(ctx context.Context, id string) (core.RunnerPool, error) {
	p, err := s.SQLite.GetPool(ctx, id)
	if s.reads.Add(1) == s.after {
		s.hook()
	}
	return p, err
}

// A save cannot come between a request's last look at the pool and the moment
// its worker is queued.
func TestPoolSaveWaitsForWorkerBeingQueued(t *testing.T) {
	for path, body := range map[string]string{"workers": "{}", "scale-workers": scaleWorkerBody(t)} {
		t.Run(path, func(t *testing.T) {
			svc, db := setupScaleJITTestService(t, trustedRepository())
			svc.GitHub = &apiFakeGH{}
			saved := make(chan struct{})
			// The first read is the request's own, the second its last check.
			svc.Store = &poolReadStore{SQLite: db, after: 2, hook: func() {
				go func() {
					defer close(saved)
					w := httptest.NewRecorder()
					svc.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodPatch, "/api/v1/pools/p/resources", strings.NewReader(`{"egressPolicy":"internet-only"}`)))
					if w.Code != 200 {
						t.Errorf("save: %d %s", w.Code, w.Body)
					}
				}()
				select {
				case <-saved:
					t.Error("the pool was saved between the last check and the queueing")
				case <-time.After(200 * time.Millisecond):
				}
			}}
			w := httptest.NewRecorder()
			svc.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/v1/pools/p/"+path, strings.NewReader(body)))
			if w.Code != http.StatusAccepted {
				t.Fatalf("got %d: %s", w.Code, w.Body)
			}
			select {
			case <-saved:
			case <-time.After(10 * time.Second):
				t.Fatal("deadlock: the save never finished")
			}
			if p, err := db.GetPool(t.Context(), "p"); err != nil || p.EgressPolicy != core.EgressInternetOnly {
				t.Fatalf("pool=%+v err=%v", p, err)
			}
		})
	}
}

// A dashboard that could not load the pool list must not be able to replace a
// connected repository's settings with the Connect defaults.
func TestConnectRepositoryCreateOnly(t *testing.T) {
	db, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	svc := &Service{Store: db, GitHubAuth: newPreflightGitHubManager(t, orgDiscovery), Catalog: sharedCatalog(), Policy: policy.Engine{AllowPrivileged: true}}
	const base = `{"installationId":7,"repository":"acme/app"`
	const defaults = `,"maxConcurrency":2,"resources":{"cpuMillis":2500,"memoryBytes":4294967296},"createOnly":true}`
	only := func() core.RunnerPool {
		t.Helper()
		pools, err := db.ListPools(t.Context())
		if err != nil || len(pools) != 1 {
			t.Fatalf("pools=%+v err=%v", pools, err)
		}
		return pools[0]
	}
	orgRequest(t, svc, "/api/v1/github/connect", base+`,"maxConcurrency":6,"resources":{"cpuMillis":8000},"createOnly":true}`, 202)
	orgRequest(t, svc, "/api/v1/github/connect", base+defaults, 409)
	if p := only(); p.Resources.CPUMillis != 8000 || p.MaxConcurrency != 6 {
		t.Fatalf("connected pool changed: %+v", p)
	}
	// A disabled pool is not connected, so Connect still turns it back on.
	p := only()
	learned := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	p.ScaleSetDisabled, p.Name, p.LearningResetAt, p.AdmissionWeight = true, "release-builders", learned, 3
	p.Isolation, p.Resources.DiskBytes = core.IsolationContainerDinD, 64<<30
	if err := db.UpsertPool(t.Context(), p); err != nil {
		t.Fatal(err)
	}
	orgRequest(t, svc, "/api/v1/github/connect", base+`,"isolation":"container-trusted"`+defaults, 202)
	if p := only(); p.ScaleSetDisabled || p.Resources.CPUMillis != 8000 || p.Resources.DiskBytes != 64<<30 || p.MaxConcurrency != 6 ||
		p.Isolation != core.IsolationContainerDinD || p.Name != "release-builders" || !p.LearningResetAt.Equal(learned) || p.AdmissionWeight != 3 {
		t.Fatalf("re-enabled pool: %+v", p)
	}
	// Without createOnly the requested size applies, as before.
	p = only()
	p.ScaleSetDisabled = true
	if err := db.UpsertPool(t.Context(), p); err != nil {
		t.Fatal(err)
	}
	orgRequest(t, svc, "/api/v1/github/connect", base+`,"maxConcurrency":2,"resources":{"cpuMillis":2500}}`, 202)
	if p := only(); p.Resources.CPUMillis != 2500 || p.MaxConcurrency != 2 {
		t.Fatalf("requested size ignored: %+v", p)
	}
}

// The dashboard treats this refusal, by its wording, as expected for these roles.
func TestDeployerStatusRefusalNamesAdminAccess(t *testing.T) {
	db, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	handler := (&Service{Store: db, DeployerBootstrap: &deployer.BootstrapManager{}, Auth: auth.New(auth.Config{APIKeys: auth.ParseKeys("v:viewer:v,o:operator:o")})}).Handler()
	for _, key := range []string{"v", "o"} {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/deployer/status", nil)
		req.Header.Set("Authorization", "Bearer "+key)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		if w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "requires admin access") {
			t.Fatalf("%s: %d %s", key, w.Code, w.Body.String())
		}
	}
}
