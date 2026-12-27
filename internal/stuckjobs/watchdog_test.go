package stuckjobs

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/githubrunner"
	"github.com/eutelic/runnerhub/internal/store"
)

var t0 = time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)

const brokerID = "11111111-2222-3333-4444-555555555555"

func testPool() core.RunnerPool {
	return core.RunnerPool{
		ID: "p1", Scope: core.GitHubScope{Kind: core.ScopeRepository, Owner: "o", Repository: "r"},
		ScaleSetName: "linux-small", Labels: []string{"linux-small"}, MaxConcurrency: 2, Image: "runner:test",
		Isolation: core.IsolationContainerTrusted, Resources: core.Resources{CPUMillis: 1000, MemoryBytes: 1 << 30},
	}
}

func testHost() core.Host {
	return core.Host{
		ID: "h1", Name: "h1", Provider: "docker", State: core.HostOnline, OS: "linux", LastSeenAt: t0,
		Capacity: core.Resources{CPUMillis: 8000, MemoryBytes: 16 << 30, DiskBytes: 100 << 30},
	}
}

func idleWorker() core.Worker {
	return core.Worker{ID: "w", PoolID: "p1", State: core.WorkerReady, GitHubRunnerID: 5, RegistrationObserved: true,
		RegisteredAt: t0.Add(-time.Hour), CreatedAt: t0.Add(-time.Hour)}
}

func TestCheckAssignment(t *testing.T) {
	job := Job{RunID: 7, Attempt: 2, JobID: 42, Name: "build"}
	busy := func(mod func(*core.Worker)) []core.Worker {
		w := core.Worker{ID: "w", PoolID: "p1", State: core.WorkerBusy, JobID: brokerID, WorkflowRunID: 7, WorkflowRunAttempt: 2, Repository: "O/R", JobName: "Build"}
		mod(&w)
		return []core.Worker{w}
	}
	cases := []struct {
		name    string
		workers []core.Worker
		spare   bool
		want    bool
	}{
		{"no workers", nil, true, false},
		{"no spare capacity", nil, false, true},
		{"bound by name", busy(func(*core.Worker) {}), true, true},
		{"bound, attempt unknown", busy(func(w *core.Worker) { w.WorkflowRunAttempt = 0 }), true, true},
		{"bound to older attempt", busy(func(w *core.Worker) { w.WorkflowRunAttempt = 1 }), true, false},
		{"bound to other run", busy(func(w *core.Worker) { w.WorkflowRunID = 8 }), true, false},
		{"bound by job ID", busy(func(w *core.Worker) { w.GitHubJobID = "42"; w.JobName = "x" }), true, true},
		{"same name, other job ID", busy(func(w *core.Worker) { w.GitHubJobID = "43" }), true, false},
		{"terminal worker", busy(func(w *core.Worker) { w.State = core.WorkerFailed }), true, false},
		{"fresh starter", []core.Worker{{ID: "w", PoolID: "p1", State: core.WorkerStarting, CreatedAt: t0.Add(-time.Minute)}}, true, true},
		{"other pool starter", []core.Worker{{ID: "w", PoolID: "p2", State: core.WorkerStarting, CreatedAt: t0}}, true, false},
		{"slow starter fills pool", []core.Worker{{ID: "w", PoolID: "p1", State: core.WorkerProvisioning, CreatedAt: t0.Add(-6 * time.Minute)}}, false, true},
		{"stale idle runner fills pool", []core.Worker{idleWorker()}, false, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := CheckAssignment(job, "o/r", testPool(), tc.workers, tc.spare, t0, 5*time.Minute); got.Assigned != tc.want {
				t.Fatalf("assigned=%v (%s), want %v", got.Assigned, got.Reason, tc.want)
			}
		})
	}
}

type fakeStore struct {
	pools    []core.RunnerPool
	hosts    []core.Host
	workers  []core.Worker
	paused   bool
	audit    []core.AuditEvent
	auditErr error
}

func (f *fakeStore) ListPools(context.Context) ([]core.RunnerPool, error) { return f.pools, nil }
func (f *fakeStore) PlacementSnapshot(context.Context) ([]core.Host, []core.Worker, error) {
	return f.hosts, f.workers, nil
}
func (f *fakeStore) ListWorkersForWindow(context.Context, time.Time) ([]core.Worker, error) {
	return f.workers, nil
}
func (f *fakeStore) GetMaintenance(context.Context) (store.MaintenanceState, error) {
	return store.MaintenanceState{Paused: f.paused}, nil
}
func (f *fakeStore) AppendAudit(_ context.Context, e core.AuditEvent) error {
	if f.auditErr != nil {
		return f.auditErr
	}
	f.audit = append(f.audit, e)
	return nil
}

type fakeGitHub struct {
	jobs    []githubrunner.QueuedWorkflowJob
	err     error
	calls   int
	offsets []int
	during  func()
}

func (f *fakeGitHub) ListQueuedWorkflowJobs(_ context.Context, _ core.GitHubScope, _ time.Time, offset int) ([]githubrunner.QueuedWorkflowJob, int, error) {
	f.calls++
	f.offsets = append(f.offsets, offset)
	if f.during != nil {
		f.during()
	}
	return f.jobs, offset + 10, f.err
}

func queued(id int64, age time.Duration, labels ...string) githubrunner.QueuedWorkflowJob {
	return githubrunner.QueuedWorkflowJob{
		WorkflowJob: githubrunner.WorkflowJob{ID: id, Name: "build", Status: "queued", Labels: labels, CreatedAt: t0.Add(-age)},
		RunID:       7, RunAttempt: 1,
	}
}

func newWatchdog() (*Watchdog, *fakeStore, *fakeGitHub) {
	st := &fakeStore{pools: []core.RunnerPool{testPool()}, hosts: []core.Host{testHost()}}
	gh := &fakeGitHub{jobs: []githubrunner.QueuedWorkflowJob{queued(1, 10*time.Minute, "linux-small")}}
	return &Watchdog{Store: st, GitHub: gh, Now: func() time.Time { return t0 }}, st, gh
}

func TestWatchdogAuditsStuckJobOnce(t *testing.T) {
	w, st, gh := newWatchdog()
	gh.jobs = append(gh.jobs, queued(2, time.Minute, "linux-small"), queued(3, time.Hour, "gpu"))
	for range 2 {
		found, err := w.Once(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if len(found) != 1 || found[0].Job.JobID != 1 {
			t.Fatalf("want only job 1, got %+v", found)
		}
	}
	if len(st.audit) != 1 || st.audit[0].Result != "dry_run_retrigger" || st.audit[0].ResourceID != "o/r#1" {
		t.Fatalf("want one audit event, got %+v", st.audit)
	}
	if gh.offsets[0] != 0 || gh.offsets[1] != 10 {
		t.Fatalf("offset not carried between scans: %v", gh.offsets)
	}
}

func TestWatchdogDoesNotFlagJobsItShouldNot(t *testing.T) {
	cases := map[string]func(*fakeStore, *fakeGitHub){
		"no online host":      func(st *fakeStore, _ *fakeGitHub) { st.hosts = nil },
		"host full":           func(st *fakeStore, _ *fakeGitHub) { st.hosts[0].Capacity.CPUMillis = 500 },
		"maintenance":         func(st *fakeStore, _ *fakeGitHub) { st.paused = true },
		"pool disabled":       func(st *fakeStore, _ *fakeGitHub) { st.pools[0].ScaleSetDisabled = true },
		"workflow restricted": func(st *fakeStore, _ *fakeGitHub) { st.pools[0].AllowedWorkflows = []string{"x"} },
		"runner refused":      func(st *fakeStore, _ *fakeGitHub) { st.workers = []core.Worker{refusedWorker(st.pools[0])} },
		"worker created during GitHub read": func(st *fakeStore, gh *fakeGitHub) {
			gh.during = func() {
				st.workers = []core.Worker{{ID: "w", PoolID: "p1", State: core.WorkerRequested, CreatedAt: t0}}
			}
		},
	}
	for name, setup := range cases {
		t.Run(name, func(t *testing.T) {
			w, st, gh := newWatchdog()
			setup(st, gh)
			if found, err := w.Once(context.Background()); err != nil || len(found) != 0 {
				t.Fatalf("found=%+v err=%v, want none", found, err)
			}
		})
	}
}

// Where the host supplies the runner, only that host's room does not count.
func TestWatchdogSkipsOnlyHostsWithRefusedRunner(t *testing.T) {
	w, st, _ := newWatchdog()
	st.pools[0].Isolation, st.pools[0].Image = core.IsolationHostPersistent, ""
	st.hosts[0].Provider, st.hosts[0].Tags = "process", map[string]string{"isolation.host-persistent": "true"}
	if found, err := w.Once(t.Context()); err != nil || len(found) != 1 {
		t.Fatalf("before the refusal: found=%+v err=%v, want one", found, err)
	}
	refused := refusedWorker(st.pools[0])
	refused.HostID = "h1"
	st.workers = []core.Worker{refused}
	if found, err := w.Once(t.Context()); err != nil || len(found) != 0 {
		t.Fatalf("only host refused: found=%+v err=%v, want none", found, err)
	}
	good := st.hosts[0]
	good.ID, good.Name = "h2", "h2"
	st.hosts = append(st.hosts, good)
	if found, err := w.Once(t.Context()); err != nil || len(found) != 1 {
		t.Fatalf("another host has room: found=%+v err=%v, want one", found, err)
	}
	if st.hosts[0].HeldRunners != nil {
		t.Fatal("changed the store's hosts")
	}
}

// refusedWorker ran a runner that GitHub refuses, and was cleaned up.
func refusedWorker(pool core.RunnerPool) core.Worker {
	return core.Worker{ID: "refused", PoolID: pool.ID, Image: pool.Image, Isolation: pool.Isolation, State: core.WorkerDeleted,
		CreatedAt: t0.Add(-time.Minute), FailedAt: t0.Add(-50 * time.Second), RefusedRunnerVersion: "2.337.0"}
}

// The job is over the threshold when its host comes online, but nothing has had
// time to give it a runner.
func TestWatchdogWaitsForWokenHost(t *testing.T) {
	w, st, _ := newWatchdog()
	now := t0
	w.Now = func() time.Time { return now }
	want := func(n int) {
		t.Helper()
		st.hosts[0].LastSeenAt = now
		if found, err := w.Once(t.Context()); err != nil || len(found) != n || len(st.audit) != n {
			t.Fatalf("found=%+v audit=%+v err=%v, want %d", found, st.audit, err, n)
		}
	}
	st.hosts[0].WokeAt = t0.Add(-time.Second)
	st.workers = []core.Worker{idleWorker()} // It was asleep as well.
	want(0)
	now = t0.Add(settleTime - 2*time.Second)
	want(0)
	now = t0.Add(settleTime)
	want(1)
}

// A runner that slept with its host is not evidence that GitHub ignores it.
func TestWatchdogIgnoresRunnerOfWokenHost(t *testing.T) {
	w, st, _ := newWatchdog()
	runner := idleWorker()
	runner.HostID, runner.Resources = "h1", st.pools[0].Resources
	st.pools[0].MaxConcurrency, st.workers = 1, []core.Worker{runner}
	if found, err := w.Once(t.Context()); err != nil || len(found) != 1 {
		t.Fatalf("without a wake: found=%+v err=%v", found, err)
	}
	st.hosts[0].WokeAt = t0
	if found, err := w.Once(t.Context()); err != nil || len(found) != 0 {
		t.Fatalf("after a wake: found=%+v err=%v", found, err)
	}
}

// A runner created shortly before its host dropped off may still take the job.
func TestWatchdogCountsStartingRunnerOfWokenHost(t *testing.T) {
	w, st, _ := newWatchdog()
	now := t0
	w.Now = func() time.Time { return now }
	woken := testHost()
	woken.ID, woken.WokeAt = "h2", t0
	st.hosts = append(st.hosts, woken) // h1 has room as well.
	st.pools[0].MaxConcurrency = 10
	threshold := DefaultPolicy().Threshold
	st.workers = []core.Worker{{ID: "w", PoolID: "p1", HostID: "h2", State: core.WorkerStarting, Resources: st.pools[0].Resources, CreatedAt: t0.Add(time.Second - threshold)}}
	if found, err := w.Once(t.Context()); err != nil || len(found) != 0 {
		t.Fatalf("starting: found=%+v err=%v", found, err)
	}
	now = t0.Add(time.Second)
	if found, err := w.Once(t.Context()); err != nil || len(found) != 1 {
		t.Fatalf("over the threshold: found=%+v err=%v", found, err)
	}
}

func TestWatchdogWokenHostHidesNoOtherStuckJob(t *testing.T) {
	woken := testHost()
	woken.ID, woken.WokeAt = "h2", t0
	for name, setup := range map[string]func(*fakeStore){
		"pool is at its limit without it": func(st *fakeStore) { st.hosts = append(st.hosts, woken) },
		"awake host has one free slot": func(st *fakeStore) {
			st.hosts[0].Capacity.CPUMillis = 1000
			st.pools[0].MaxConcurrency = 10
			st.hosts = append(st.hosts, woken)
		},
		"another pool's host": func(st *fakeStore) {
			gpu := testPool()
			gpu.ID, gpu.ScaleSetName, gpu.Labels, gpu.HostSelector = "gpu", "gpu", []string{"gpu"}, map[string]string{"gpu": "yes"}
			woken := woken
			woken.Tags = map[string]string{"gpu": "yes"}
			st.pools = []core.RunnerPool{gpu, st.pools[0]}
			st.hosts = append(st.hosts, woken)
		},
	} {
		t.Run(name, func(t *testing.T) {
			w, st, _ := newWatchdog()
			setup(st)
			if found, err := w.Once(t.Context()); err != nil || len(found) != 1 || found[0].PoolID != "p1" {
				t.Fatalf("found=%+v err=%v", found, err)
			}
		})
	}
}

// The woken host's workers must still count on the machine it shares.
func TestWatchdogKeepsWokenHostsReservations(t *testing.T) {
	w, st, _ := newWatchdog()
	st.pools[0].MaxConcurrency = 10
	st.hosts[0].Capacity.CPUMillis, st.hosts[0].PlacementDomainID = 1000, "box"
	woken := st.hosts[0]
	woken.ID, woken.WokeAt = "h2", t0
	st.hosts = append(st.hosts, woken)
	st.workers = []core.Worker{{ID: "w", PoolID: "p2", HostID: "h2", State: core.WorkerBusy, JobID: "1", Resources: st.pools[0].Resources}}
	if found, err := w.Once(t.Context()); err != nil || len(found) != 0 {
		t.Fatalf("found=%+v err=%v, want none: the machine is full", found, err)
	}
	hosts, _ := settle(st.hosts, st.workers, t0, DefaultPolicy().Threshold)
	if len(hosts) != 2 || hosts[1].State != core.HostOffline || st.hosts[1].State != core.HostOnline {
		t.Fatalf("settled %+v, stored %+v", hosts, st.hosts)
	}
}

func TestWatchdogRetriesFailedAudit(t *testing.T) {
	w, st, _ := newWatchdog()
	st.auditErr = errors.New("disk full")
	if _, err := w.Once(context.Background()); !errors.Is(err, st.auditErr) {
		t.Fatalf("audit failure not surfaced: %v", err)
	}
	st.auditErr = nil
	if _, err := w.Once(context.Background()); err != nil || len(st.audit) != 1 {
		t.Fatalf("audit not retried: err=%v audit=%+v", err, st.audit)
	}
}

func TestWatchdogHonorsRateLimit(t *testing.T) {
	w, _, gh := newWatchdog()
	now := t0
	w.Now = func() time.Time { return now }
	gh.err = &githubrunner.QueueFailure{Code: "github-rate-limited", RetryAt: t0.Add(10 * time.Minute)}
	if _, err := w.Once(context.Background()); err == nil {
		t.Fatal("rate limit not reported")
	}
	gh.err = nil
	_, _ = w.Once(context.Background())
	if gh.calls != 1 {
		t.Fatalf("scanned while rate limited: %d calls", gh.calls)
	}
	now = t0.Add(11 * time.Minute)
	_, _ = w.Once(context.Background())
	if gh.calls != 2 {
		t.Fatalf("did not resume after retry time: %d calls", gh.calls)
	}
}

func TestOrgPoolScansOnlyAllowlistedRepos(t *testing.T) {
	org := core.GitHubScope{Kind: core.ScopeOrganization, Owner: "o"}
	got := poolsByRepo([]core.RunnerPool{{ID: "org", Scope: org, AllowedRepositories: []string{"o/A"}}, {ID: "all", Scope: org}})
	if len(got) != 1 || len(got["o/a"]) != 1 {
		t.Fatalf("got %+v", got)
	}
}
