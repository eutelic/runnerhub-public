package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/eutelic/runnerhub/internal/auth"
	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/githubrunner"
	"github.com/eutelic/runnerhub/internal/policy"
	"github.com/eutelic/runnerhub/internal/store"
)

func hostPatch(svc *Service, id, key, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPatch, "/api/v1/hosts/"+id, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()
	svc.Handler().ServeHTTP(rr, req)
	return rr
}

func dedicationService(t *testing.T) (*Service, *store.SQLite) {
	t.Helper()
	st, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err := st.UpsertHost(t.Context(), core.Host{ID: "h", Name: "vm", Provider: "firecracker", State: core.HostOnline}); err != nil {
		t.Fatal(err)
	}
	svc := &Service{Store: st, Auth: auth.New(auth.Config{APIKeys: map[string]auth.Principal{
		"admin-secret":    {Name: "admin", Role: auth.RoleAdmin},
		"operator-secret": {Name: "operator", Role: auth.RoleOperator},
	}})}
	return svc, st
}

func TestHostDedicationRequiresAdminAndKeepsTagsConsistent(t *testing.T) {
	svc, st := dedicationService(t)
	tag := core.UntrustedDedicatedTag
	if rr := hostPatch(svc, "h", "operator-secret", `{"tags":{"`+tag+`":"true"}}`); rr.Code != http.StatusForbidden {
		t.Fatalf("operator set dedication: %d %s", rr.Code, rr.Body)
	}
	if rr := hostPatch(svc, "h", "admin-secret", `{"tags":{"workload.android-emulator-only":"true"}}`); rr.Code != http.StatusBadRequest {
		t.Fatalf("other reserved workload tag accepted: %d %s", rr.Code, rr.Body)
	}
	if rr := hostPatch(svc, "h", "admin-secret", `{"tags":{"`+tag+`":"true","gpu":"true"}}`); rr.Code != 200 {
		t.Fatalf("admin dedication: %d %s", rr.Code, rr.Body)
	}
	h, _ := st.GetHost(t.Context(), "h")
	if !core.UntrustedDedicatedHost(h) || h.Tags[tag] != "true" || h.SystemTags[tag] != "" {
		t.Fatalf("inconsistent tags: %+v", h)
	}
	// An operator edit that omits the flag cannot silently remove it, nor can it set it to another value.
	if rr := hostPatch(svc, "h", "operator-secret", `{"tags":{"gpu":"true"}}`); rr.Code != http.StatusForbidden {
		t.Fatalf("operator removed dedication: %d %s", rr.Code, rr.Body)
	}
	if rr := hostPatch(svc, "h", "operator-secret", `{"tags":{"`+tag+`":"true","other":"x"}}`); rr.Code != 200 {
		t.Fatalf("operator edit of other tags with unchanged dedication: %d %s", rr.Code, rr.Body)
	}
	if h, _ = st.GetHost(t.Context(), "h"); !core.UntrustedDedicatedHost(h) || h.UserTags["other"] != "x" {
		t.Fatalf("unexpected host: %+v", h)
	}
	if rr := hostPatch(svc, "h", "admin-secret", `{"tags":{"gpu":"true"}}`); rr.Code != 200 {
		t.Fatal(rr.Body)
	}
	if h, _ = st.GetHost(t.Context(), "h"); core.UntrustedDedicatedHost(h) || h.Tags[tag] != "" {
		t.Fatalf("admin could not remove dedication: %+v", h)
	}
}

func TestMachineTagInputsReserveWorkloadNamespace(t *testing.T) {
	for _, tag := range []string{core.UntrustedDedicatedTag, "Workload.Untrusted-Only", "workload.android-emulator-only"} {
		if _, err := tagMap([]string{tag}); err == nil {
			t.Fatalf("tagMap accepted reserved tag %q", tag)
		}
	}
}

func TestListenerGroupMatchingPerScope(t *testing.T) {
	repo := core.RunnerPool{Scope: core.GitHubScope{Kind: core.ScopeRepository, Owner: "acme", Repository: "app"}, RunnerGroupID: 7}
	org := core.RunnerPool{Scope: core.GitHubScope{Kind: core.ScopeOrganization, Owner: "acme"}, RunnerGroupID: 7}
	for _, tc := range []struct {
		name  string
		pool  core.RunnerPool
		scope string
		group int64
		want  bool
	}{
		{"legacy repository pool resolves default group", repo, "acme/app", 1, true},
		{"repository scope still enforced", repo, "acme/other", 1, false},
		{"repository scope needs no group", repo, "acme/app", 0, true},
		{"organization exact group", org, "acme", 7, true},
		{"organization wrong group", org, "acme", 1, false},
	} {
		if got := listenerMatchesPool(tc.pool, tc.scope, tc.group); got != tc.want {
			t.Errorf("%s: got %v want %v", tc.name, got, tc.want)
		}
	}
}

func TestUpdatePoolImageRechecksPublicRepositorySecurity(t *testing.T) {
	p := trustedRepository()
	svc, db := setupScaleJITTestService(t, p)
	svc.Policy = policy.Engine{AllowPrivileged: true, AllowPublic: true}
	svc.Catalog = &changingCatalog{repo: githubrunner.Repository{FullName: "acme/app", Private: false}}
	req := httptest.NewRequest(http.MethodPut, "/api/v1/pools/p/image", strings.NewReader(`{"image":"example/runner:1"}`))
	rr := httptest.NewRecorder()
	svc.Handler().ServeHTTP(rr, req)
	if rr.Code != http.StatusConflict {
		t.Fatalf("public repository image update got %d: %s", rr.Code, rr.Body)
	}
	if got, _ := db.GetPool(t.Context(), "p"); got.Image != "" {
		t.Fatalf("unsafe image persisted: %q", got.Image)
	}
}

// blockingCatalog lets a test hold a discovery lookup in flight.
type blockingCatalog struct {
	changingCatalog
	mu      sync.Mutex
	started chan struct{}
	release chan struct{}
	first   bool
}

func (c *blockingCatalog) GetRepository(ctx context.Context, o, n string) (githubrunner.Repository, error) {
	c.mu.Lock()
	hold := !c.first
	c.first = true
	repo := c.repo
	c.mu.Unlock()
	if hold {
		close(c.started)
		<-c.release
	}
	return repo, nil
}

func TestStaleDiscoveryLookupCannotRepopulateVisibilityCache(t *testing.T) {
	svc := &Service{}
	c := &blockingCatalog{started: make(chan struct{}), release: make(chan struct{}),
		changingCatalog: changingCatalog{repo: githubrunner.Repository{FullName: "acme/app", Private: true}}}
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = visibilityCatalog{Catalog: c, s: svc, discovery: true}.GetRepository(t.Context(), "acme", "app")
	}()
	<-c.started
	// Meanwhile a real admission lookup sees the repository turn public.
	c.mu.Lock()
	c.repo = githubrunner.Repository{FullName: "acme/app", Private: false}
	c.mu.Unlock()
	if repo, _ := (visibilityCatalog{Catalog: c, s: svc}).GetRepository(t.Context(), "acme", "app"); repo.Private {
		t.Fatal("setup: expected public")
	}
	close(c.release)
	<-done
	if _, ok := svc.visibility["acme/app"]; ok {
		t.Fatal("stale private result repopulated the visibility cache")
	}
}
