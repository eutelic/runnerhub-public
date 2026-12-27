package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/githubrunner"
	"github.com/eutelic/runnerhub/internal/policy"
)

type changingCatalog struct {
	orgPoolCatalog
	repo  githubrunner.Repository
	err   error
	calls int
}

func (c *changingCatalog) GetRepository(context.Context, string, string) (githubrunner.Repository, error) {
	c.calls++
	return c.repo, c.err
}

// Keep the membership probe on the installation-bound catalog.
func (c *changingCatalog) ForOrganizationInstallation(ctx context.Context, scope core.GitHubScope, id int64) (githubrunner.Catalog, error) {
	if _, err := c.orgPoolCatalog.ForOrganizationInstallation(ctx, scope, id); err != nil {
		return nil, err
	}
	return c, nil
}
func (c *changingCatalog) RunnerGroupEmpty(context.Context, string, int64) (bool, error) {
	return true, nil
}

type recordingGitHub struct {
	apiFakeGH
	calls int
}

func (g *recordingGitHub) GenerateJITConfig(ctx context.Context, r githubrunner.JITConfigRequest) (githubrunner.JITConfig, error) {
	g.calls++
	return g.apiFakeGH.GenerateJITConfig(ctx, r)
}

func poolRequest(t *testing.T, svc *Service, path string, body any, want int) *httptest.ResponseRecorder {
	t.Helper()
	b, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	svc.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/v1/pools"+path, bytes.NewReader(b)))
	if w.Code != want {
		t.Fatalf("POST %s got %d want %d: %s", path, w.Code, want, w.Body)
	}
	return w
}

func trustedRepository() core.RunnerPool {
	return core.RunnerPool{ID: "p", Name: "app", Scope: core.GitHubScope{Kind: core.ScopeRepository, Owner: "acme", Repository: "app"},
		Isolation: core.IsolationContainerTrusted, Labels: []string{"runnerhub"}, MaxConcurrency: 2,
		RunnerGroupID: 7, GitHubInstallationID: 10, Resources: core.Resources{CPUMillis: 1000, MemoryBytes: 1 << 30, DiskBytes: 10 << 30}}
}

func assertNoAdmission(t *testing.T, svc *Service, repo string) {
	t.Helper()
	for _, fair := range []bool{false, true} {
		svc.AdmissionFairness = fair
		poolRequest(t, svc, "/p/scale-admission", map[string]any{"target": 1}, 403)
		poolRequest(t, svc, "/p/scale-admission", map[string]any{"target": 0, "warm": true}, 403)
	}
	poolRequest(t, svc, "/p/workers", createWorkerRequest{Repository: repo, Public: false}, 403)
	poolRequest(t, svc, "/p/scale-workers", createScaleWorkerRequest{RunnerName: "runner", Repository: repo, GitHubRunnerID: 1,
		JITConfig: encodeTestScaleJITConfig(t, 1, "runner", 7, "https://github.com/acme/app")}, 403)
	if workers, err := svc.Store.ListWorkers(t.Context()); err != nil || len(workers) > 0 || svc.GitHub.(*recordingGitHub).calls != 0 {
		t.Fatalf("unexpected worker or JIT registration, workers=%d err=%v", len(workers), err)
	}
}

func TestPublicOrUnknownRejectedBeforeOnboardingAndAdmission(t *testing.T) {
	for _, tc := range []struct {
		name    string
		catalog githubrunner.Catalog
		status  int
	}{
		{"public", &changingCatalog{repo: githubrunner.Repository{FullName: "acme/app", Private: false}}, 409},
		{"renamed", &changingCatalog{repo: githubrunner.Repository{FullName: "other/app", Private: true}}, 409},
		{"unknown", &changingCatalog{err: errors.New("lookup failed")}, 502},
		{"missing catalog", nil, 502},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := trustedRepository()
			svc, db := setupScaleJITTestService(t)
			svc.Catalog, svc.GitHub = tc.catalog, &recordingGitHub{}
			svc.Policy = policy.Engine{AllowPrivileged: true, AllowPublic: true}
			poolRequest(t, svc, "", p, tc.status)
			if pools, err := db.ListPools(t.Context()); err != nil || len(pools) > 0 {
				t.Fatal("unsafe pool persisted")
			}
			if err := db.UpsertPool(t.Context(), p); err != nil {
				t.Fatal(err)
			}
			assertNoAdmission(t, svc, "")
			if _, err := svc.scaleSetGroup(t.Context(), p, nil); err == nil {
				t.Fatal("unsafe listener published")
			}
		})
	}
}

func TestVisibilityCacheCannotAuthorizeWorkers(t *testing.T) {
	p := trustedRepository()
	svc, _ := setupScaleJITTestService(t)
	c := &changingCatalog{repo: githubrunner.Repository{ID: 9, FullName: "acme/app", Private: true}}
	svc.Catalog, svc.GitHub = c, &recordingGitHub{}
	poolRequest(t, svc, "", p, 201)
	key := "acme/app"
	first := svc.visibility[key].expires
	if !first.After(time.Now()) || time.Until(first) > time.Minute {
		t.Fatal("unbounded visibility TTL")
	}
	for range 2 {
		if _, err := svc.scaleSetGroup(t.Context(), p, nil); err != nil {
			t.Fatal(err)
		}
	}
	if c.calls != 1 || !svc.visibility[key].expires.Equal(first) {
		t.Fatal("discovery cache missed or extended TTL")
	}
	entry := svc.visibility[key]
	entry.expires = time.Now().Add(-time.Second)
	svc.visibility[key] = entry
	if _, err := svc.scaleSetGroup(t.Context(), p, nil); err != nil || c.calls != 2 {
		t.Fatal("expired cache not refreshed")
	}
	poolRequest(t, svc, "/p/workers", createWorkerRequest{Repository: "acme/public"}, 403)
	c.repo.Private = false
	assertNoAdmission(t, svc, "")
	if _, ok := svc.visibility[key]; ok {
		t.Fatal("stale private visibility retained")
	}
}

func TestStageDedicatedPublicGroupWithoutRegistration(t *testing.T) {
	p := trustedRepository()
	p.TrustClass, p.Isolation, p.EgressPolicy = core.TrustUntrusted, core.IsolationMicroVM, "untrusted-ci"
	p.Scope = core.GitHubScope{Kind: core.ScopeOrganization, Owner: "acme"}
	p.ScaleSetName = "runnerhub-untrusted-app"
	p.Labels = []string{p.ScaleSetName}
	p.AllowedRepositories = []string{"acme/app"}
	p.GitHubInstallationID = 7 // Organization pools verify their App installation.
	c := &changingCatalog{orgPoolCatalog: orgPoolCatalog{
		group: githubrunner.RunnerGroup{ID: 7, Name: p.ScaleSetName, Visibility: "selected", AllowsPublicRepositories: true},
		repos: []githubrunner.Repository{{ID: 1, FullName: "acme/app", Private: false}},
	}}
	svc, db := setupScaleJITTestService(t)
	svc.Catalog, svc.GitHub = c, &recordingGitHub{}
	poolRequest(t, svc, "", p, 201)
	stored, err := db.GetPool(t.Context(), "p")
	if err != nil || !stored.ScaleSetDisabled || stored.TrustClass != core.TrustUntrusted || stored.EgressPolicy != p.EgressPolicy || stored.HostSelector[core.UntrustedDedicatedTag] != "true" {
		t.Fatalf("staged pool=%+v err=%v", stored, err)
	}
	poolRequest(t, svc, "", trustedRepository(), 409)
	duplicate := p
	duplicate.ID, duplicate.ScaleSetName = "other", "runnerhub-untrusted-other"
	duplicate.Labels = []string{duplicate.ScaleSetName}
	if !strings.Contains(poolRequest(t, svc, "", duplicate, 409).Body.String(), "dedicated to one pool") {
		t.Fatal("shared group missed")
	}
	// A stale or manually enabled row must still fail closed.
	if err := db.UpsertPool(t.Context(), p); err != nil {
		t.Fatal(err)
	}
	assertNoAdmission(t, svc, "acme/app")
	w := httptest.NewRecorder()
	svc.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/v1/scalesets/configs", nil))
	if w.Code != 200 || strings.TrimSpace(w.Body.String()) != "[]" {
		t.Fatalf("published untrusted config %s", w.Body)
	}
}

func TestOrganizationOnboardingPublicRepository(t *testing.T) {
	svc, db := setupScaleJITTestService(t)
	svc.GitHubAuth = newPreflightGitHubManager(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/user/installations":
			_, _ = w.Write([]byte(`{"installations":[{"id":7,"account":{"login":"acme","type":"Organization"}}]}`))
		case "/user/installations/7/repositories":
			_, _ = w.Write([]byte(`{"repositories":[{"id":1,"full_name":"acme/app","private":false}]}`))
		default:
			http.NotFound(w, r)
		}
	})
	svc.Catalog = &changingCatalog{orgPoolCatalog: orgPoolCatalog{
		group: githubrunner.RunnerGroup{ID: 7, Name: "runnerhub-untrusted-app", Visibility: "selected", AllowsPublicRepositories: true},
		repos: []githubrunner.Repository{{ID: 1, FullName: "acme/app", Private: false}},
	}}
	in := configureOrganizationPoolRequest{Organization: "acme", InstallationID: 7, RunnerGroupID: 7, AllowedRepositories: []string{"acme/app"}}
	for _, status := range []int{403, 202} {
		body, _ := json.Marshal(in)
		req := httptest.NewRequest(http.MethodPost, "/api/v1/github/organization-pools", bytes.NewReader(body))
		orgOwnerSession(req)
		w := httptest.NewRecorder()
		svc.configureOrganizationPool(w, req)
		if w.Code != status {
			t.Fatalf("got %d want %d: %s", w.Code, status, w.Body)
		}
		in.TrustClass, in.Isolation, in.EgressPolicy, in.ScaleSetName = core.TrustUntrusted, core.IsolationVMProvider, "untrusted-ci", "runnerhub-untrusted-app"
	}
	// An update that leaves out the trust class must not make the pool trusted.
	orgRequest(t, svc, orgRoute, `{"organization":"acme","installationId":7,"scaleSetName":"runnerhub-untrusted-app","allowedRepositories":["acme/app"],"maxConcurrency":5}`, 202)
	if pools, err := db.ListPools(t.Context()); err != nil || len(pools) != 1 || pools[0].MaxConcurrency != 5 || pools[0].TrustClass != core.TrustUntrusted || !pools[0].ScaleSetDisabled {
		t.Fatalf("unexpected pools: %+v %v", pools, err)
	}
}

func TestPreJITVerificationBindsListenerToCurrentPool(t *testing.T) {
	p := trustedRepository()
	p.MinIdle = 1 // warm admission now requires an enabled warm reserve
	svc, _ := setupScaleJITTestService(t, p)
	for _, tc := range []struct {
		scope         string
		group, status int
		verified      bool
	}{
		{"", 0, 200, false},
		{"acme/app", 0, 200, true},
		{"acme/public", 7, 403, false},
		// Repository scale sets always resolve the default group; the
		// stored RunnerGroupID of a legacy repository pool is not checked.
		{"acme/app", 8, 200, true},
		{"ACME/APP", 7, 200, true},
	} {
		for _, warm := range []bool{false, true} {
			w := poolRequest(t, svc, "/p/scale-admission", map[string]any{"target": 1, "warm": warm, "listenerScope": tc.scope, "runnerGroupId": tc.group}, tc.status)
			var result scaleAdmissionResponse
			if tc.status == 200 {
				if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil || result.Verified != tc.verified {
					t.Fatalf("%+v warm=%v response=%+v err=%v", tc, warm, result, err)
				}
			}
		}
	}
}
