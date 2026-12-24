package api

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/agent"
	"github.com/eutelic/runnerhub/internal/auth"
	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/githubrunner"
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
	if _, ok := svc.checkRunnerProfileHosts(w, r, draft, true); ok || !strings.Contains(w.Body.String(), "not verified") && !strings.Contains(w.Body.String(), "update the agent") {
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
