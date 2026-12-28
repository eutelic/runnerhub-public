package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/githubrunner"
	"github.com/eutelic/runnerhub/internal/policy"
	"github.com/eutelic/runnerhub/internal/store"
)

type recoveryCatalog struct {
	apiFakeCatalog
	public  bool
	calls   int
	resolve func(core.GitHubScope) (int64, error)
}

func (c *recoveryCatalog) ResolveInstallation(_ context.Context, scope core.GitHubScope) (int64, error) {
	c.calls++
	return c.resolve(scope)
}

func (c *recoveryCatalog) GetRepository(ctx context.Context, owner, name string) (githubrunner.Repository, error) {
	repo, err := c.apiFakeCatalog.GetRepository(ctx, owner, name)
	repo.Private = !c.public
	return repo, err
}

type recoveryEnv struct {
	*testing.T
	db      *store.SQLite
	svc     *Service
	catalog *recoveryCatalog
}

func newRecoveryEnv(t *testing.T, pools ...core.RunnerPool) recoveryEnv {
	t.Helper()
	db, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	for _, p := range pools {
		if err := db.UpsertPool(t.Context(), p); err != nil {
			t.Fatal(err)
		}
	}
	catalog := &recoveryCatalog{resolve: func(core.GitHubScope) (int64, error) { return 42, nil }}
	return recoveryEnv{t, db, &Service{Store: db, Catalog: catalog, Policy: policy.Engine{AllowPrivileged: true}}, catalog}
}

// configs polls like the listener manager and returns installation by pool.
func (e recoveryEnv) configs() map[string]int64 {
	e.Helper()
	w := httptest.NewRecorder()
	e.svc.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/v1/scalesets/configs", nil))
	var out []scaleSetConfigResponse
	if err := json.NewDecoder(w.Body).Decode(&out); err != nil || w.Code != http.StatusOK {
		e.Fatalf("status=%d err=%v", w.Code, err)
	}
	served := map[string]int64{}
	for _, c := range out {
		served[c.PoolID] = c.AppInstallationID
	}
	return served
}

func (e recoveryEnv) installation(id string) int64 {
	e.Helper()
	p, err := e.db.GetPool(e.Context(), id)
	if err != nil {
		e.Fatal(err)
	}
	return p.GitHubInstallationID
}

func recoveryPool(id string, installation int64) core.RunnerPool {
	return core.RunnerPool{
		ID: id, Name: id, Scope: core.GitHubScope{Kind: core.ScopeRepository, Owner: "acme", Repository: id},
		Labels: []string{publisherScaleSetName}, ScaleSetName: publisherScaleSetName, Isolation: core.IsolationContainerDinD,
		MaxConcurrency: 1, GitHubInstallationID: installation,
	}
}

// tick runs one background recovery step.
func (e recoveryEnv) tick(r *installationRecoverer, now time.Time) {
	e.Helper()
	if err := r.once(e.Context(), now); err != nil {
		e.Logf("recovery: %v", err)
	}
}

func (e recoveryEnv) recoverer() *installationRecoverer {
	return &installationRecoverer{s: e.svc, attempted: map[string]time.Time{}}
}

func TestMissingInstallationRecovers(t *testing.T) {
	e := newRecoveryEnv(t, recoveryPool("a", 0))
	if got := e.configs(); len(got) != 0 || e.catalog.calls != 0 {
		t.Fatalf("reading configs triggered recovery: %v calls=%d", got, e.catalog.calls)
	}
	r, now := e.recoverer(), time.Now()
	e.tick(r, now)
	events, err := e.db.ListAudit(t.Context(), 1)
	if err != nil || len(events) != 1 || events[0].Action != "recover_installation" {
		t.Fatalf("recovery was not audited: %+v %v", events, err)
	}
	if got := e.configs(); got["a"] != 42 {
		t.Fatalf("configs=%v", got)
	}
	e.svc.setScaleSetStatus("a", "ready", "")
	e.tick(r, now.Add(time.Hour))
	if e.catalog.calls != 1 {
		t.Fatalf("healthy pool resolved again: %d calls", e.catalog.calls)
	}
}

func TestReinstalledAppRecoversOnlyFailingListeners(t *testing.T) {
	e := newRecoveryEnv(t, recoveryPool("a", 7))
	e.svc.setScaleSetStatus("a", "ready", "")
	r, now := e.recoverer(), time.Now()
	e.tick(r, now)
	if got := e.configs(); got["a"] != 7 || e.catalog.calls != 0 {
		t.Fatalf("healthy listener was touched: %v calls=%d", got, e.catalog.calls)
	}
	e.svc.setScaleSetStatus("a", "backing_off", "upstream resource not found (404)")
	// The repository became public before the App was reinstalled.
	e.catalog.public = true
	e.tick(r, now)
	if e.installation("a") != 42 {
		t.Fatal("stale installation was kept")
	}
	if got := e.configs(); len(got) != 0 {
		t.Fatalf("visibility cached through the old installation was reused: %v", got)
	}
}

func TestInstallationRecoveryIsBoundedAndFair(t *testing.T) {
	const pools = 40 // More than fit in one cooldown.
	var all []core.RunnerPool
	for i := range pools {
		all = append(all, recoveryPool(fmt.Sprintf("p%d", i), 0))
	}
	e := newRecoveryEnv(t, all...)
	seen := map[string]int{}
	e.catalog.resolve = func(s core.GitHubScope) (int64, error) {
		seen[s.Repository]++
		return 0, errors.New("not installed")
	}
	r, now := e.recoverer(), time.Now()
	for i := range 2 * pools {
		e.tick(r, now.Add(time.Duration(i)*installationRecoveryTick))
		if e.catalog.calls != i+1 {
			t.Fatalf("tick %d made %d lookups in total", i, e.catalog.calls)
		}
	}
	for _, p := range all {
		if seen[p.ID] != 2 {
			t.Fatalf("lookups are unfair: %v", seen)
		}
	}

	e = newRecoveryEnv(t, recoveryPool("a", 0))
	e.catalog.resolve = func(core.GitHubScope) (int64, error) { return 0, errors.New("not installed") }
	r = e.recoverer()
	e.tick(r, now)
	e.tick(r, now.Add(installationRecoveryCooldown-time.Second))
	if e.catalog.calls != 1 {
		t.Fatal("failed lookup was not throttled")
	}
	e.catalog.resolve = func(core.GitHubScope) (int64, error) { return 42, nil }
	e.tick(r, now.Add(installationRecoveryCooldown))
	if e.installation("a") != 42 {
		t.Fatal("pool was not retried after its cooldown")
	}
}

func TestInstallationRecoveryKeepsSafetyDecisions(t *testing.T) {
	disabled := recoveryPool("off", 0)
	disabled.ScaleSetDisabled = true
	e := newRecoveryEnv(t, disabled)
	e.tick(e.recoverer(), time.Now())
	if got := e.configs(); len(got) != 0 || e.catalog.calls != 0 {
		t.Fatalf("disabled pool was recovered: %v", got)
	}

	e = newRecoveryEnv(t, recoveryPool("a", 0))
	e.svc.Policy.AllowPrivileged = false
	e.tick(e.recoverer(), time.Now())
	if got := e.configs(); len(got) != 0 {
		t.Fatalf("privileged pool was served against policy: %v", got)
	}

	// Disabled while GitHub was being asked: the owner's decision wins.
	e = newRecoveryEnv(t, recoveryPool("a", 0))
	e.catalog.resolve = func(core.GitHubScope) (int64, error) {
		p, _ := e.db.GetPool(t.Context(), "a")
		p.ScaleSetDisabled = true
		return 42, e.db.UpsertPool(t.Context(), p)
	}
	e.tick(e.recoverer(), time.Now())
	if got := e.configs(); len(got) != 0 || e.installation("a") != 0 {
		t.Fatalf("concurrent disable was overwritten: %v", got)
	}
}

func TestReturnFromInstallingSkipsTheCooldownOnce(t *testing.T) {
	e := newRecoveryEnv(t, recoveryPool("a", 42)) // resolves to the same ID: still failing
	e.svc.setScaleSetStatus("a", "error", "")
	r, now := e.recoverer(), time.Now()
	e.tick(r, now)
	e.tick(r, now.Add(installationRecoveryTick))
	if e.catalog.calls != 1 {
		t.Fatalf("cooldown ignored: %d calls", e.catalog.calls)
	}
	e.svc.installationReturned.Store(true)
	for i := range 3 {
		e.tick(r, now.Add(time.Duration(i+2)*installationRecoveryTick))
	}
	if e.catalog.calls != 2 {
		t.Fatalf("want one more lookup, got %d calls", e.catalog.calls)
	}
}

func TestRepeatedReturnsStillReachEveryPool(t *testing.T) {
	e := newRecoveryEnv(t, recoveryPool("a", 42), recoveryPool("b", 42), recoveryPool("c", 42))
	r, now := e.recoverer(), time.Now()
	for i, id := range []string{"a", "b", "c", "a", "b", "c"} {
		e.svc.setScaleSetStatus(id, "error", "")
		e.svc.installationReturned.Store(true)
		at := now.Add(time.Duration(i) * installationRecoveryTick)
		e.tick(r, at)
		if i >= 3 && !r.attempted[id].Equal(at) {
			t.Fatalf("tick %d did not look up %s: %v", i, id, r.attempted)
		}
	}
}
