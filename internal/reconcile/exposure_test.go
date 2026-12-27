package reconcile

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/agent"
	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/githubrunner"
	"github.com/eutelic/runnerhub/internal/store"
)

// exposureCatalog answers for private repositories unless told otherwise.
type exposureCatalog struct {
	githubrunner.Catalog
	public    map[string]bool
	err       error
	groupErr  error           // for the group's repositories
	listErr   error           // for the installation's repositories
	hidden    map[string]bool // not in the installation
	group     githubrunner.RunnerGroup
	groupRepo []string
	forks     map[string]bool
	asked     []string
	asking    func() // runs during a question about a repository
	forkAsked []string
	moved     *githubrunner.Repository // GitHub redirects acme/app here
	followErr error
	liveID    int64 // of acme/app, if another repository has the name
}

func (c *exposureCatalog) repo(name string) githubrunner.Repository {
	return githubrunner.Repository{ID: int64(len(name)), FullName: name, Private: !c.public[name]}
}

func (c *exposureCatalog) GetRepository(_ context.Context, owner, name string) (githubrunner.Repository, error) {
	c.asked = append(c.asked, owner+"/"+name)
	if c.asking != nil {
		c.asking()
	}
	if c.moved != nil {
		return githubrunner.Repository{}, errors.New("GitHub returned a different repository")
	}
	repo := c.repo(owner + "/" + name)
	if c.liveID != 0 {
		repo.ID = c.liveID
	}
	return repo, c.err
}

func (c *exposureCatalog) FollowRepository(context.Context, core.GitHubScope, int64, string) (githubrunner.Repository, error) {
	if c.followErr != nil || c.moved == nil {
		return githubrunner.Repository{}, errors.Join(c.followErr, c.err)
	}
	return *c.moved, nil
}

func (c *exposureCatalog) ForOrganizationInstallation(context.Context, core.GitHubScope, int64) (githubrunner.Catalog, error) {
	return c, nil
}

func (c *exposureCatalog) GetRunnerGroup(context.Context, string, int64) (githubrunner.RunnerGroup, error) {
	return c.group, c.err
}

func (c *exposureCatalog) ListRunnerGroupRepositories(context.Context, string, int64) ([]githubrunner.Repository, error) {
	if c.err != nil {
		return nil, c.err // GitHub said nothing.
	}
	var out []githubrunner.Repository
	for _, name := range c.groupRepo {
		out = append(out, c.repo(name))
	}
	return out, c.groupErr
}

func (c *exposureCatalog) ListRepositories(context.Context, core.GitHubScope) ([]githubrunner.Repository, error) {
	if c.err != nil {
		return nil, c.err // GitHub said nothing.
	}
	var out []githubrunner.Repository
	for _, name := range []string{"acme/app", "acme/api"} {
		if !c.hidden[name] {
			out = append(out, c.repo(name))
		}
	}
	return out, c.listErr
}

func (c *exposureCatalog) ForkPullRequestWorkflows(_ context.Context, owner, name string) (bool, error) {
	c.forkAsked = append(c.forkAsked, owner+"/"+name)
	return c.forks[owner+"/"+name], c.err
}

var (
	repoScope = core.GitHubScope{Kind: core.ScopeRepository, Owner: "acme", Repository: "app"}
	orgScope  = core.GitHubScope{Kind: core.ScopeOrganization, Owner: "acme"}
)

func repoPool() core.RunnerPool {
	return core.RunnerPool{ID: "p", Name: "app", Scope: repoScope, GitHubInstallationID: 7}
}

func orgPool() core.RunnerPool {
	return core.RunnerPool{ID: "p", Name: "shared", Scope: orgScope, GitHubInstallationID: 7, RunnerGroupID: 9, AllowedRepositories: []string{"acme/app"}}
}

func registeredWorker(id int64, state core.WorkerState, pool core.RunnerPool, now time.Time) core.Worker {
	w := core.Worker{ID: fmt.Sprintf("w-%d", id), HostID: "A", PoolID: pool.ID, Scope: pool.Scope, ProviderID: "docker", ProviderHandle: fmt.Sprintf("c-%d", id),
		RunnerName: fmt.Sprintf("runner-%d", id), GitHubRunnerID: id, State: state, CreatedAt: now.Add(-time.Hour), UpdatedAt: now.Add(-time.Hour)}
	if state == core.WorkerBusy {
		w.StartedAt = now.Add(-time.Minute)
	}
	return w
}

// exposureRig has one online host and runners that are online and idle at GitHub.
type exposureRig struct {
	t   *testing.T
	st  *store.SQLite
	r   *Reconciler
	gh  *deadHostGH
	cat *exposureCatalog
	now time.Time
}

func newExposureRig(t *testing.T, pool core.RunnerPool, workers ...core.Worker) *exposureRig {
	t.Helper()
	st, hub, _ := newTestHub(t)
	e := &exposureRig{t: t, st: st, gh: &deadHostGH{status: "online"}, cat: &exposureCatalog{public: map[string]bool{}}, now: time.Now().UTC()}
	if err := st.UpsertHost(t.Context(), core.Host{ID: "A", Provider: "docker", State: core.HostOnline, LastSeenAt: e.now}); err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertPool(t.Context(), pool); err != nil {
		t.Fatal(err)
	}
	for _, w := range workers {
		if err := st.UpsertWorker(t.Context(), w); err != nil {
			t.Fatal(err)
		}
	}
	e.r = &Reconciler{Hub: hub}
	e.restart()
	return e
}

// restart keeps only what is in the database and at GitHub.
func (e *exposureRig) restart() {
	e.r = &Reconciler{Store: e.st, Hub: e.r.Hub, GitHub: e.gh, Catalog: e.cat, Exposure: &githubrunner.ExposureStatus{}, Now: func() time.Time { return e.now }}
}

func (e *exposureRig) pass(after time.Duration) {
	e.t.Helper()
	e.now = e.now.Add(after)
	if err := e.r.Once(e.t.Context()); err != nil {
		e.t.Fatal(err)
	}
}

func (e *exposureRig) worker(id string) core.Worker {
	e.t.Helper()
	w, err := e.st.GetWorker(e.t.Context(), id)
	if err != nil {
		e.t.Fatal(err)
	}
	return w
}

func (e *exposureRig) wantUntouched(ids ...string) {
	e.t.Helper()
	for _, id := range ids {
		if w := e.worker(id); w.GitHubDeregistered || (w.State != core.WorkerReady && w.State != core.WorkerBusy) {
			e.t.Fatalf("%s must keep running: %+v", id, w)
		}
	}
}

// wantStopped checks that each worker lost its registration and its host was
// told to delete it, and that no other worker is deleted.
func (e *exposureRig) wantStopped(ids ...string) {
	e.t.Helper()
	deletes := map[string]bool{}
	for {
		commands := e.r.Hub.Next("A") // One at a time.
		if len(commands) == 0 {
			break
		}
		for _, c := range commands {
			if c.Type == agent.CommandDelete {
				deletes[c.WorkerID] = true
			}
		}
	}
	for _, id := range ids {
		w := e.worker(id)
		if w.State != core.WorkerCleanupPending || !w.GitHubDeregistered || w.GitHubDeregistrationRetry != nil || !deletes[id] {
			e.t.Fatalf("%s was not removed and stopped: %+v, deletes %v", id, w, deletes)
		}
	}
	if len(deletes) != len(ids) {
		e.t.Fatalf("deleted %v, want only %v", deletes, ids)
	}
}

func TestPublicRepositoryLosesIdleRunnersButKeepsBusyOnes(t *testing.T) {
	now := time.Now().UTC()
	pool := repoPool()
	warm := registeredWorker(2, core.WorkerReady, pool, now)
	warm.Warm = true
	starting := registeredWorker(5, core.WorkerProvisioning, pool, now)
	starting.ProviderHandle, starting.UpdatedAt = "", now
	e := newExposureRig(t, pool, registeredWorker(1, core.WorkerReady, pool, now), warm,
		registeredWorker(3, core.WorkerBusy, pool, now), registeredWorker(4, core.WorkerReady, pool, now), starting)
	e.pass(0)
	e.wantUntouched("w-1", "w-2", "w-3", "w-4")
	if len(e.gh.deletes) != 0 {
		t.Fatalf("removed runners of a private repository: %v", e.gh.deletes)
	}

	e.cat.public["acme/app"] = true
	// GitHub gave runner 4 a job that RunnerHub has not heard of.
	e.gh.deleting = func(ctx context.Context, id int64) error {
		w := e.worker(fmt.Sprintf("w-%d", id))
		if w.State != core.WorkerReady && w.State != core.WorkerProvisioning {
			t.Errorf("runner %d was stopped before GitHub removed it: %s", id, w.State)
		}
		if id == 4 {
			return githubrunner.ErrRemovalRefused
		}
		return nil
	}
	e.pass(time.Minute)
	e.wantStopped("w-1", "w-2")
	for _, id := range []string{"w-1", "w-2"} {
		if w := e.worker(id); w.JobResult != "idle-removed" || w.FailureReason != "" {
			t.Fatalf("an idle removal must not look like a failure: %+v", w)
		}
	}
	if w := e.worker("w-5"); w.State != core.WorkerDeleted || !w.GitHubDeregistered {
		t.Fatalf("a runner that is still starting must be removed too: %+v", w)
	}
	e.wantUntouched("w-3", "w-4")
	if got := e.r.Exposure.Pools()["p"]; len(got.Public) != 1 {
		t.Fatalf("exposure reasons %v", got)
	}

	e.gh.busy = true
	e.pass(time.Minute)
	if w := e.worker("w-4"); w.State != core.WorkerBusy {
		t.Fatalf("GitHub's busy runner must show as busy: %+v", w)
	}
	for _, id := range e.gh.deletes {
		if id == 3 {
			t.Fatal("asked GitHub to remove a runner with a job")
		}
	}
}

func TestRunnerIsKeptWhenGitHubReportsItBusy(t *testing.T) {
	pool := repoPool()
	e := newExposureRig(t, pool, registeredWorker(1, core.WorkerReady, pool, time.Now()))
	e.cat.public["acme/app"] = true
	e.gh.busy = true
	e.r.githubLastPoll = map[string]time.Time{"w-1": e.now} // The regular poll is not due yet.
	e.pass(0)
	e.pass(time.Minute)
	if w := e.worker("w-1"); w.State != core.WorkerBusy || w.GitHubDeregistrationRetry != nil || len(e.gh.deletes) != 0 {
		t.Fatalf("a busy runner was touched: %+v, deletes %v", w, e.gh.deletes)
	}
}

func TestExposureNeedsAPositiveAnswer(t *testing.T) {
	for name, err := range map[string]error{
		"API error":  errors.New("GitHub returned unknown or inconsistent repository visibility"),
		"rate limit": &githubrunner.CatalogStatusError{Status: 403, RateLimited: true},
	} {
		for _, pool := range []core.RunnerPool{repoPool(), orgPool()} {
			t.Run(name+"/"+string(pool.Scope.Kind), func(t *testing.T) {
				e := newExposureRig(t, pool, registeredWorker(1, core.WorkerReady, pool, time.Now()))
				e.cat.public["acme/app"] = true
				e.cat.group = githubrunner.RunnerGroup{ID: 9, Name: "g", Visibility: "selected", AllowsPublicRepositories: true}
				e.cat.groupRepo = []string{"acme/app"}
				e.cat.err = err
				e.pass(0)
				e.pass(time.Minute)
				if _, answered := e.r.Exposure.Pools()["p"]; answered {
					t.Fatal("an error is not an answer")
				}
				e.wantUntouched("w-1")
				if len(e.gh.deletes) != 0 {
					t.Fatalf("removed %v without an answer", e.gh.deletes)
				}
				e.cat.err = nil
				e.pass(time.Minute)
				e.wantStopped("w-1")

				// An earlier answer does not allow a later removal.
				late := registeredWorker(2, core.WorkerReady, pool, e.now)
				if err := e.st.UpsertWorker(t.Context(), late); err != nil {
					t.Fatal(err)
				}
				e.cat.err = err
				e.pass(time.Minute)
				e.wantUntouched("w-2")
				if len(e.r.Exposure.Pools()["p"].Public) == 0 {
					t.Fatal("an error must not clear the exposure")
				}
			})
		}
	}
}

func TestFailedRemovalIsRetriedAndWorkerKeepsRunning(t *testing.T) {
	pool := repoPool()
	e := newExposureRig(t, pool, registeredWorker(1, core.WorkerReady, pool, time.Now()))
	e.cat.public["acme/app"] = true
	e.gh.deleting = func(context.Context, int64) error { return errors.New("502") }
	e.pass(0)
	e.wantUntouched("w-1")
	e.pass(15 * time.Second)
	if len(e.gh.deletes) != 1 {
		t.Fatalf("no backoff between attempts: %v", e.gh.deletes)
	}
	e.gh.deleting = nil
	e.pass(time.Minute)
	e.wantStopped("w-1")
}

func TestRevocationContinuesAfterRestart(t *testing.T) {
	pool := repoPool()
	for name, removed := range map[string]bool{"before GitHub removed the runner": false, "after GitHub removed the runner": true} {
		t.Run(name, func(t *testing.T) {
			e := newExposureRig(t, pool, registeredWorker(1, core.WorkerReady, pool, time.Now()))
			e.cat.public["acme/app"] = true
			// The process ends during the request, so its answer is never saved.
			e.gh.deleting = func(_ context.Context, id int64) error {
				if removed {
					e.gh.gone = map[int64]bool{id: true}
				}
				panic("process ends")
			}
			func() {
				defer func() { _ = recover() }()
				e.pass(0)
			}()
			if w := e.worker("w-1"); w.State != core.WorkerReady || w.GitHubDeregistrationRetry == nil {
				t.Fatalf("the attempt was not saved before the request: %+v", w)
			}
			e.gh.deleting = nil
			e.restart()
			e.pass(time.Minute)
			e.wantStopped("w-1")
		})
	}
}

func TestRepositoryBackToPrivateStopsRevocation(t *testing.T) {
	pool := repoPool()
	e := newExposureRig(t, pool, registeredWorker(1, core.WorkerReady, pool, time.Now()))
	e.cat.public["acme/app"] = true
	e.gh.deleting = func(context.Context, int64) error { return errors.New("502") }
	e.pass(0)
	e.gh.deleting = nil
	delete(e.cat.public, "acme/app")
	for range 4 {
		e.pass(time.Minute)
	}
	e.wantUntouched("w-1")
	if len(e.gh.deletes) != 1 {
		t.Fatalf("removed a runner of a repository that is private again: %v", e.gh.deletes)
	}
	if got, answered := e.r.Exposure.Pools()["p"]; !answered || len(got.Public) != 0 {
		t.Fatalf("exposure not cleared: %v", got)
	}
	if n := countAudit(t, e.st, "pool_exposure"); n != 2 {
		t.Fatalf("%d audit events, want one for each change", n)
	}
}

func TestOrganizationPoolExposure(t *testing.T) {
	safe := githubrunner.RunnerGroup{ID: 9, Name: "private", Visibility: "selected"}
	for name, tc := range map[string]struct {
		change func(*exposureCatalog)
		revoke bool
	}{
		"policy met":                  {func(*exposureCatalog) {}, false},
		"group allows public":         {func(c *exposureCatalog) { c.group.AllowsPublicRepositories = true }, true},
		"group unclear":               {func(c *exposureCatalog) { c.group.Visibility = "" }, false},
		"another group":               {func(c *exposureCatalog) { c.group.ID, c.group.AllowsPublicRepositories = 8, true }, false},
		"repository public":           {func(c *exposureCatalog) { c.public["acme/app"] = true }, true},
		"public, dropped from group":  {func(c *exposureCatalog) { c.public["acme/app"], c.groupRepo = true, nil }, true},
		"public repository was added": {func(c *exposureCatalog) { c.groupRepo, c.public["acme/api"] = append(c.groupRepo, "acme/api"), true }, true},
		"public, group open to all":   {func(c *exposureCatalog) { c.public["acme/app"], c.group.Visibility = true, "all" }, true},
		"public, group unclear":       {func(c *exposureCatalog) { c.public["acme/app"], c.group.Visibility = true, "" }, true},
		"public, another group":       {func(c *exposureCatalog) { c.public["acme/app"], c.group.ID = true, 8 }, true},
		"group allows public, then error": {func(c *exposureCatalog) {
			c.group.AllowsPublicRepositories, c.groupErr, c.listErr = true, errors.New("502"), errors.New("502")
		}, true},
		"public, group list fails":       {func(c *exposureCatalog) { c.public["acme/app"], c.groupErr = true, errors.New("502") }, true},
		"public, rest of the list fails": {func(c *exposureCatalog) { c.public["acme/app"], c.listErr = true, errors.New("internal") }, true},
		"public, dropped, list fails": {func(c *exposureCatalog) {
			c.public["acme/app"], c.groupRepo, c.listErr = true, nil, errors.New("internal")
		}, true},
		"public, open to all, list fails": {func(c *exposureCatalog) {
			c.public["acme/app"], c.group.Visibility, c.listErr = true, "all", errors.New("internal")
		}, true},
		"only errors":                   {func(c *exposureCatalog) { c.groupErr, c.listErr = errors.New("502"), errors.New("internal") }, false},
		"private, dropped from group":   {func(c *exposureCatalog) { c.groupRepo = nil }, false},
		"unrelated public in the owner": {func(c *exposureCatalog) { c.public["acme/api"] = true }, false},
	} {
		t.Run(name, func(t *testing.T) {
			pool := orgPool()
			e := newExposureRig(t, pool, registeredWorker(1, core.WorkerReady, pool, time.Now()), registeredWorker(2, core.WorkerBusy, pool, time.Now()))
			e.gh.online = map[int64]bool{}
			e.cat.group, e.cat.groupRepo = safe, []string{"acme/app"}
			tc.change(e.cat)
			// Runner 2 has a job, so it is not asked about in this pass.
			e.r.githubLastPoll = map[string]time.Time{"w-2": e.now, "job:w-2": e.now}
			e.pass(0)
			e.wantUntouched("w-2")
			if tc.revoke {
				e.wantStopped("w-1")
			} else {
				e.wantUntouched("w-1")
			}
		})
	}
}

// widerRig has an organization pool with one idle runner, whose policy is met.
func widerRig(t *testing.T) *exposureRig {
	pool := orgPool()
	pool.AllowedWorkflows = []string{"acme/app/.github/workflows/ci.yml@refs/heads/main"}
	e := newExposureRig(t, pool, registeredWorker(1, core.WorkerReady, pool, time.Now()))
	e.cat.group = githubrunner.RunnerGroup{ID: 9, Name: "private", Visibility: "selected", RestrictedToWorkflows: true, SelectedWorkflows: pool.AllowedWorkflows}
	e.cat.groupRepo = []string{"acme/app"}
	e.pass(0)
	e.wantUntouched("w-1")
	if got := e.r.Exposure.Pools()["p"]; len(got.Wider) != 0 {
		t.Fatalf("policy is met: %+v", got)
	}
	return e
}

func (e *exposureRig) minutes(n int) {
	e.t.Helper()
	for range n {
		e.pass(time.Minute)
	}
}

func TestGroupWiderAmongPrivateRepositoriesWaits(t *testing.T) {
	for name, change := range map[string]func(*exposureCatalog){
		"another repository":            func(c *exposureCatalog) { c.groupRepo = append(c.groupRepo, "acme/api") },
		"repository the App cannot see": func(c *exposureCatalog) { c.groupRepo = append(c.groupRepo, "acme/hidden") },
		"another workflow": func(c *exposureCatalog) {
			c.group.SelectedWorkflows = append([]string{"acme/app/.github/workflows/x.yml@refs/heads/main"}, c.group.SelectedWorkflows...)
		},
		"every workflow":           func(c *exposureCatalog) { c.group.RestrictedToWorkflows = false },
		"every private repository": func(c *exposureCatalog) { c.group.Visibility = "all" },
	} {
		t.Run(name, func(t *testing.T) {
			e := widerRig(t)
			change(e.cat)
			e.minutes(15) // Fourteen since GitHub first said so.
			e.wantUntouched("w-1")
			if got := e.r.Exposure.Pools()["p"]; len(got.Wider) != 1 || len(got.Lasted) != 0 || len(e.gh.deletes) != 0 {
				t.Fatalf("%+v, deletes %v", got, e.gh.deletes)
			}
			e.minutes(1)
			e.wantStopped("w-1")
			if got := e.r.Exposure.Pools()["p"]; len(got.Public) != 0 || len(got.Lasted) != 1 {
				t.Fatalf("%+v", got)
			}
			if n := countAudit(t, e.st, "pool_exposure"); n != 2 {
				t.Fatalf("%d audit events, want one for each change", n)
			}
		})
	}
}

func TestWiderGroupWaitStartsAndEndsWithClearAnswers(t *testing.T) {
	wider := func(c *exposureCatalog) { c.groupRepo = []string{"acme/app", "acme/api"} }
	unclear := func(c *exposureCatalog) { c.group.Visibility = "" }
	clear := func(c *exposureCatalog) { c.group.Visibility = "selected" }
	for name, tc := range map[string]struct {
		during  func(*exposureRig) // starts one minute after the first answer
		minutes int                // that the runner stays after it
	}{
		"pool updated": {func(e *exposureRig) {
			pool := orgPool()
			pool.AllowedRepositories = []string{"acme/app", "acme/api"}
			if err := e.st.UpsertPool(t.Context(), pool); err != nil {
				t.Fatal(err)
			}
		}, 30},
		"group corrected": {func(e *exposureRig) { e.cat.groupRepo = []string{"acme/app"} }, 30},
		"narrower for a while": {func(e *exposureRig) {
			e.cat.groupRepo = nil
			e.minutes(1)
			wider(e.cat)
		}, 15},
		"another mismatch instead": {func(e *exposureRig) {
			e.minutes(10)
			e.cat.groupRepo = []string{"acme/app", "acme/web"}
		}, 15},
		"restart": {func(e *exposureRig) { e.minutes(10); e.restart() }, 15},
		"unclear for longer than the wait": {func(e *exposureRig) {
			unclear(e.cat)
			e.minutes(20)
			e.wantUntouched("w-1")
			clear(e.cat)
		}, 0},
		"error for longer than the wait": {func(e *exposureRig) {
			e.cat.err = errors.New("502")
			e.minutes(20)
			e.wantUntouched("w-1")
			e.cat.err = nil
		}, 0},
		"unclear before": {func(e *exposureRig) {
			e.restart()
			unclear(e.cat)
			e.minutes(20)
			clear(e.cat)
		}, 15},
	} {
		t.Run(name, func(t *testing.T) {
			e := widerRig(t)
			wider(e.cat)
			e.minutes(1)
			tc.during(e)
			e.minutes(tc.minutes)
			e.wantUntouched("w-1")
			if len(e.gh.deletes) != 0 {
				t.Fatalf("removed too early: %v", e.gh.deletes)
			}
			if tc.minutes < 30 {
				e.minutes(1)
				e.wantStopped("w-1")
			}
		})
	}
	for name, change := range map[string]func(*exposureCatalog){
		"added repository public":            func(c *exposureCatalog) { c.public["acme/api"] = true },
		"allowed repository public":          func(c *exposureCatalog) { c.public["acme/app"] = true },
		"public in a group open to all":      func(c *exposureCatalog) { c.public["acme/app"], c.group.Visibility = true, "all" },
		"public while the group list failed": func(c *exposureCatalog) { c.public["acme/app"], c.groupErr = true, errors.New("502") },
	} {
		t.Run(name, func(t *testing.T) {
			e := widerRig(t)
			wider(e.cat)
			e.minutes(2)
			change(e.cat)
			e.minutes(1)
			e.wantStopped("w-1")
		})
	}
}

func TestRepositoryThatTheAppCannotSee(t *testing.T) {
	e := widerRig(t)
	e.cat.groupRepo = []string{"acme/app", "acme/api"}
	e.cat.hidden = map[string]bool{"acme/app": true}
	e.minutes(30)
	e.wantUntouched("w-1")
	got := e.r.Exposure.Pools()["p"]
	if len(got.Missing) != 1 || got.Missing[0] != "acme/app" || len(got.Wider) != 0 || len(e.gh.deletes) != 0 {
		t.Fatalf("%+v, deletes %v", got, e.gh.deletes)
	}
	e.restart()
	e.minutes(1)
	if got := e.r.Exposure.Pools()["p"]; got.Answered || len(got.Missing) != 1 {
		t.Fatalf("an unclear answer after a restart is not a clear one: %+v", got)
	}
	// Public access is still seen meanwhile.
	e.cat.group.AllowsPublicRepositories = true
	e.minutes(1)
	e.wantStopped("w-1")
	e.cat.group.AllowsPublicRepositories, e.cat.hidden, e.cat.groupRepo = false, nil, []string{"acme/app"}
	e.minutes(10)
	if got := e.r.Exposure.Pools()["p"]; len(got.Missing) != 0 || !got.Answered || got.Removing() {
		t.Fatalf("not cleared: %+v", got)
	}
}

func TestUnclearAnswerDoesNotEndTheExposure(t *testing.T) {
	pool := orgPool()
	e := newExposureRig(t, pool)
	e.cat.groupRepo = []string{"acme/app"}
	e.cat.group = githubrunner.RunnerGroup{ID: 9, Name: "g", Visibility: "selected", AllowsPublicRepositories: true}
	for _, step := range []struct {
		visibility string
		public     bool
		exposed    bool
	}{{"selected", true, true}, {"", false, true}, {"selected", false, false}} {
		e.cat.group.Visibility, e.cat.group.AllowsPublicRepositories = step.visibility, step.public
		e.pass(time.Minute)
		if got := e.r.Exposure.Pools()["p"].Removing(); got != step.exposed {
			t.Fatalf("%+v: exposed %t", step, got)
		}
	}
}

func TestExposureChecksAreBounded(t *testing.T) {
	now := time.Now().UTC()
	pool := repoPool()
	var workers []core.Worker
	for id := range int64(20) {
		workers = append(workers, registeredWorker(id+1, core.WorkerReady, pool, now))
	}
	e := newExposureRig(t, pool, workers...)
	for i := range 11 {
		quiet := core.RunnerPool{ID: fmt.Sprintf("quiet-%02d", i), Scope: core.GitHubScope{Kind: core.ScopeRepository, Owner: "acme", Repository: fmt.Sprintf("r%d", i)}, GitHubInstallationID: 7}
		if err := e.st.UpsertPool(t.Context(), quiet); err != nil {
			t.Fatal(err)
		}
	}
	off := core.RunnerPool{ID: "off", Scope: core.GitHubScope{Kind: core.ScopeRepository, Owner: "acme", Repository: "off"}, GitHubInstallationID: 7, ScaleSetDisabled: true}
	if err := e.st.UpsertPool(t.Context(), off); err != nil {
		t.Fatal(err)
	}
	asked := map[string]int{}
	for i := range 40 { // Ten minutes.
		before := len(e.cat.asked)
		e.pass(15 * time.Second)
		if i == 0 && e.cat.asked[0] != "acme/app" {
			t.Fatalf("a pool with runners must come first: %v", e.cat.asked)
		}
		if n := len(e.cat.asked) - before; n > exposureChecksPerPass {
			t.Fatalf("%d checks in one pass", n)
		}
	}
	for _, repo := range e.cat.asked {
		asked[repo]++
	}
	if asked["acme/app"] != 10 || asked["acme/r0"] != 1 || asked["acme/off"] != 0 {
		t.Fatalf("checks in ten minutes: %v", asked)
	}
	// Nothing runs in this pool, but its incident and recovery are still noticed.
	e.cat.public["acme/r0"] = true
	e.pass(10 * time.Minute)
	for range 3 {
		e.pass(15 * time.Second)
	}
	if len(e.r.Exposure.Pools()["quiet-00"].Public) != 1 {
		t.Fatal("public repository without runners was not noticed")
	}

	e.cat.public["acme/app"] = true
	e.pass(time.Minute)
	if len(e.gh.deletes) != exposureRemovalsPerPass {
		t.Fatalf("%d removals in one pass", len(e.gh.deletes))
	}
	e.pass(15 * time.Second)
	e.pass(15 * time.Second)
	if len(e.gh.deletes) != len(workers) {
		t.Fatalf("%d removals after three passes, want %d", len(e.gh.deletes), len(workers))
	}
}

func TestFailingRemovalsDoNotHoldUpAnotherPool(t *testing.T) {
	now := time.Now().UTC()
	first, second := repoPool(), repoPool()
	first.ID, second.ID, second.Scope.Repository = "a", "b", "api"
	var workers []core.Worker
	for id := range int64(20) {
		workers = append(workers, registeredWorker(id+1, core.WorkerReady, first, now))
	}
	workers = append(workers, registeredWorker(21, core.WorkerReady, second, now), registeredWorker(22, core.WorkerReady, second, now))
	e := newExposureRig(t, first, workers...)
	if err := e.st.UpsertPool(t.Context(), second); err != nil {
		t.Fatal(err)
	}
	e.cat.public["acme/app"], e.cat.public["acme/api"] = true, true
	e.gh.deleting = func(_ context.Context, id int64) error {
		if id <= 20 {
			return errors.New("502")
		}
		return nil
	}
	e.pass(0)
	if len(e.gh.deletes) != exposureRemovalsPerPass {
		t.Fatalf("%d removals in one pass", len(e.gh.deletes))
	}
	e.wantStopped("w-21", "w-22")
}

// addPool saves a pool with the given number of idle runners, from id on.
func (e *exposureRig) addPool(pool core.RunnerPool, id, runners int64) {
	e.t.Helper()
	if err := e.st.UpsertPool(e.t.Context(), pool); err != nil {
		e.t.Fatal(err)
	}
	for i := range runners {
		if err := e.st.UpsertWorker(e.t.Context(), registeredWorker(id+i, core.WorkerReady, pool, e.now)); err != nil {
			e.t.Fatal(err)
		}
	}
}

// mismatchedPools adds three organization pools with 40 runners each, whose
// group has long been wider. Their IDs sort first, and their runners are 1 to 120.
func mismatchedPools(t *testing.T) *exposureRig {
	e := newExposureRig(t, repoPool())
	e.cat.group = githubrunner.RunnerGroup{ID: 9, Name: "private", Visibility: "selected"}
	e.cat.groupRepo = []string{"acme/app", "acme/api"}
	for i := range int64(3) {
		pool := orgPool()
		pool.ID = fmt.Sprintf("a-%d", i)
		e.addPool(pool, 1+40*i, 40)
	}
	e.pass(0)
	e.minutes(14)
	if len(e.gh.deletes) != 0 {
		t.Fatalf("removed too early: %v", e.gh.deletes)
	}
	return e
}

func TestPublicPoolGoesBeforeMismatchedPools(t *testing.T) {
	for name, delay := range map[string]time.Duration{"quick": 0, "deletes hang": exposureAttemptTimeout} {
		t.Run(name, func(t *testing.T) {
			e := mismatchedPools(t)
			for i, repository := range []string{"open", "wide"} {
				pool := repoPool()
				pool.ID, pool.Scope.Repository = "z-"+repository, repository
				e.addPool(pool, 201+100*int64(i), 40)
				e.cat.public["acme/"+repository] = true
			}
			e.gh.deleting = func(context.Context, int64) error {
				if delay == 0 {
					return nil
				}
				e.now = e.now.Add(delay)
				return context.DeadlineExceeded
			}
			seen := map[int64]int{}
			for i := range 8 {
				before := len(e.gh.deletes)
				if err := e.st.UpsertHost(t.Context(), core.Host{ID: "A", Provider: "docker", State: core.HostOnline, LastSeenAt: e.now}); err != nil {
					t.Fatal(err)
				}
				e.pass(15 * time.Second)
				tried := e.gh.deletes[before:]
				if i == 0 {
					continue // Not every pool has been asked about yet.
				}
				if len(tried) == 0 || tried[0] < 200 {
					t.Fatalf("pass %d removed %v first", i, tried)
				}
				for _, id := range tried {
					seen[id/100]++
				}
			}
			if seen[2] < 8 || seen[3] < 8 {
				t.Fatalf("the public pools do not take turns: %v", seen)
			}
		})
	}
}

func TestPublicPoolsTakeTurnsWhenGitHubIsSlow(t *testing.T) {
	e := newExposureRig(t, repoPool())
	for i := range int64(4) {
		pool := repoPool()
		pool.ID, pool.Scope.Repository = fmt.Sprintf("a-%d", i), fmt.Sprintf("r%d", i)
		e.addPool(pool, 1+40*i, 40)
		e.cat.public["acme/"+pool.Scope.Repository] = true
	}
	// Only two removals fit into a pass after four checks.
	e.cat.asking = func() { e.now = e.now.Add(3 * time.Second) }
	e.gh.deleting = func(context.Context, int64) error {
		e.now = e.now.Add(exposureAttemptTimeout)
		return context.DeadlineExceeded
	}
	for range 10 {
		if err := e.st.UpsertHost(t.Context(), core.Host{ID: "A", Provider: "docker", State: core.HostOnline, LastSeenAt: e.now}); err != nil {
			t.Fatal(err)
		}
		e.pass(15 * time.Second)
	}
	seen := map[int64]int{}
	for _, id := range e.gh.deletes {
		seen[(id-1)/40]++
	}
	for pool := range int64(4) {
		if seen[pool] < 3 {
			t.Fatalf("removals by pool: %v", seen)
		}
	}
}

func TestMismatchedPoolsAreServedWithoutPublicWork(t *testing.T) {
	e := mismatchedPools(t)
	e.minutes(2)
	for range 4 {
		e.pass(15 * time.Second)
	}
	seen := map[int64]int{}
	for _, id := range e.gh.deletes {
		seen[(id-1)/40]++
	}
	if seen[0] < 8 || seen[1] < 8 || seen[2] < 8 {
		t.Fatalf("removals by pool: %v", seen)
	}
}

// attempts counts the removals tried in the given time.
func (e *exposureRig) attempts(during time.Duration) int {
	before := len(e.gh.deletes)
	for range during / (15 * time.Second) {
		e.pass(15 * time.Second)
	}
	return len(e.gh.deletes) - before
}

func TestPollDoesNotResetAFailingRemoval(t *testing.T) {
	e := widerRig(t)
	e.cat.groupRepo = []string{"acme/app", "acme/api"}
	e.gh.deleting = func(context.Context, int64) error { return errors.New("502") }
	e.minutes(15)
	// After 0.5, 1, 2, 4, 8, 16 and 30 minutes, while the regular poll goes on.
	if n := e.attempts(time.Hour); n < 6 || n > 8 {
		t.Fatalf("%d attempts in an hour", n)
	}
	// It becomes public: from now on there is no long delay.
	e.cat.public["acme/app"] = true
	if n := e.attempts(75 * time.Second); n < 1 {
		t.Fatal("the delay from before the pool became public still counts")
	}
	if n := e.attempts(time.Hour); n < 25 || n > 32 {
		t.Fatalf("%d attempts in an hour of public access", n)
	}
	// It is in use again, so its removal is not delayed any more.
	delete(e.cat.public, "acme/app")
	e.cat.groupRepo = []string{"acme/app"}
	e.minutes(3)
	if w := e.worker("w-1"); w.GitHubDeregistrationRetry != nil {
		t.Fatalf("attempt kept after the exposure: %+v", w.GitHubDeregistrationRetry)
	}
}

func TestPublicRunnerIsRemovedSoonAfterAnOutage(t *testing.T) {
	pool := repoPool()
	e := newExposureRig(t, pool, registeredWorker(1, core.WorkerReady, pool, time.Now()))
	e.cat.public["acme/app"] = true
	e.gh.deleting = func(context.Context, int64) error { return errors.New("502") }
	e.attempts(33 * time.Minute)
	e.wantUntouched("w-1")
	e.gh.deleting = nil
	e.attempts(publicRemovalRetry + 15*time.Second)
	e.wantStopped("w-1")
}

func TestRemovalsWaitAsLongAsGitHubAsks(t *testing.T) {
	pool := repoPool()
	e := newExposureRig(t, pool, registeredWorker(1, core.WorkerReady, pool, time.Now()), registeredWorker(2, core.WorkerReady, pool, time.Now()))
	e.cat.public["acme/app"] = true
	e.gh.deleting = func(context.Context, int64) error {
		return &githubrunner.QueueFailure{Code: "github-rate-limited", RetryAt: e.now.Add(10 * time.Minute)}
	}
	e.pass(0)
	asked := len(e.cat.asked)
	if n := e.attempts(9 * time.Minute); n != 0 || len(e.gh.deletes) != 1 {
		t.Fatalf("GitHub was asked again: %v", e.gh.deletes)
	}
	if n := len(e.cat.asked) - asked; n > 9 {
		t.Fatalf("%d checks in nine minutes of waiting", n)
	}
	e.gh.deleting = nil
	e.attempts(2 * time.Minute)
	e.wantStopped("w-1", "w-2")
}

func TestForkWorkflowSettingIsReadOncePerHour(t *testing.T) {
	pool := orgPool()
	pool.AllowedRepositories = []string{"acme/app", "acme/api"}
	e := newExposureRig(t, pool)
	e.cat.forks = map[string]bool{"acme/api": true}
	for range 8 {
		before := len(e.cat.forkAsked)
		e.pass(5 * time.Minute)
		if len(e.cat.forkAsked)-before > 1 {
			t.Fatal("asked about several repositories in one pass")
		}
	}
	if len(e.cat.forkAsked) != 2 {
		t.Fatalf("asked %v", e.cat.forkAsked)
	}
	if e.r.Exposure.ForkWorkflows("Acme/API") != githubrunner.ForkWorkflowsAllowed || e.r.Exposure.ForkWorkflows("acme/app") != githubrunner.ForkWorkflowsBlocked {
		t.Fatal("wrong settings")
	}
	e.cat.err = errors.New("403")
	e.pass(time.Hour)
	e.pass(time.Minute)
	if e.r.Exposure.ForkWorkflows("acme/api") != githubrunner.ForkWorkflowsNotChecked {
		t.Fatal("a refused request must show as not checked")
	}
}

// GitHub redirects the old name of a renamed repository, whose runners stay.
func TestRenamedRepositoryBecomesPublic(t *testing.T) {
	saved := repoPool()
	saved.SetRepositoryID("acme/app", 8)
	for name, tc := range map[string]struct {
		pool   core.RunnerPool
		moved  githubrunner.Repository
		err    error
		public bool
		clear  bool
	}{
		"public":        {saved, githubrunner.Repository{ID: 8, FullName: "acme/new"}, nil, true, true},
		"private":       {saved, githubrunner.Repository{ID: 8, FullName: "acme/new", Private: true}, nil, false, true},
		"another one":   {saved, githubrunner.Repository{ID: 9, FullName: "acme/new"}, nil, false, false},
		"no saved ID":   {repoPool(), githubrunner.Repository{ID: 8, FullName: "acme/new"}, nil, false, false},
		"lookup failed": {saved, githubrunner.Repository{ID: 8, FullName: "acme/new"}, errors.New("unknown visibility"), false, false},
	} {
		t.Run(name, func(t *testing.T) {
			e := newExposureRig(t, tc.pool, registeredWorker(1, core.WorkerReady, tc.pool, time.Now()))
			e.cat.moved, e.cat.followErr = &tc.moved, tc.err
			e.now = e.now.Add(time.Minute)
			_ = e.r.Once(t.Context()) // An unclear lookup is reported as an error.
			got := e.r.Exposure.Pools()["p"]
			if got.Answered != tc.clear || (len(got.Public) > 0) != tc.public {
				t.Fatalf("%+v", got)
			}
			if !tc.public {
				e.wantUntouched("w-1")
				return
			}
			e.wantStopped("w-1")
			if len(e.gh.scopes) == 0 || e.gh.scopes[len(e.gh.scopes)-1].Repository != "new" {
				t.Fatalf("GitHub gives no token for the old name, asked with %+v", e.gh.scopes)
			}
		})
	}
}

func TestAnotherRepositoryWithTheNameDoesNotEndTheExposure(t *testing.T) {
	pool := repoPool()
	pool.SetRepositoryID("acme/app", 8)
	e := newExposureRig(t, pool)
	e.cat.public["acme/app"] = true
	e.pass(time.Minute)
	e.cat.public["acme/app"], e.cat.liveID = false, 9
	e.pass(time.Minute)
	if got := e.r.Exposure.Pools()["p"]; len(got.Public) != 1 {
		t.Fatalf("a private repository that took the name ended the incident: %+v", got)
	}
	e.cat.liveID = 0
	e.pass(time.Minute)
	if got := e.r.Exposure.Pools()["p"]; len(got.Public) != 0 {
		t.Fatalf("not cleared: %+v", got)
	}
}

// A pool that GitHub gives no clear answer about must not be asked about on
// every pass, only because its runners were being removed before.
func TestUnclearAnswerSlowsTheChecks(t *testing.T) {
	pool := repoPool()
	pool.SetRepositoryID("acme/app", 8)
	e := newExposureRig(t, pool, registeredWorker(1, core.WorkerReady, pool, time.Now()))
	e.r.Exposure.SetPool("p", githubrunner.PoolExposure{Answered: true, Public: []string{"public"}})
	e.cat.liveID = 9
	e.pass(0)
	e.cat.asked = nil
	for range 40 { // Ten minutes.
		e.pass(15 * time.Second)
	}
	if n := len(e.cat.asked); n != 10 {
		t.Fatalf("%d checks in ten minutes", n)
	}
}
