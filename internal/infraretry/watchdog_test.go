package infraretry

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/githubrunner"
	"github.com/eutelic/runnerhub/internal/store"
	"github.com/eutelic/runnerhub/internal/store/storetest"
)

type step struct {
	Name       string `json:"name"`
	Status     string `json:"status"`
	Conclusion string `json:"conclusion,omitempty"`
}

type apiJob struct {
	ID          int64     `json:"id"`
	Name        string    `json:"name"`
	Status      string    `json:"status"`
	Conclusion  string    `json:"conclusion,omitempty"`
	RunnerName  string    `json:"runner_name,omitempty"`
	StartedAt   time.Time `json:"started_at"`
	CompletedAt time.Time `json:"completed_at,omitzero"`
	Steps       []step    `json:"steps,omitempty"`
}

// fakeAPI is a GitHub API server for o/r. It records every request in order.
type fakeAPI struct {
	mu         sync.Mutex
	attempt    int
	status     string
	conclusion string
	runStarted time.Time
	jobs       []apiJob
	calls      []string
	failRun    int // non-zero: status for reads of the run
	failJobs   int
	header     map[string]string
	onRerun    func(http.ResponseWriter) // nil: accept
	onGetRun   func(read int)
	runReads   int
}

func (g *fakeAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	defer g.mu.Unlock()
	path := strings.TrimPrefix(r.URL.Path, "/repos/o/r/actions/")
	g.calls = append(g.calls, r.Method+" "+path)
	fail := func(code int) {
		for k, v := range g.header {
			w.Header().Set(k, v)
		}
		w.WriteHeader(code)
		fmt.Fprint(w, `{"message":"from 10.9.8.7 at /run/private"}`)
	}
	switch {
	case r.Method == http.MethodPost && strings.HasPrefix(path, "jobs/") && strings.HasSuffix(path, "/rerun"):
		if r.Header.Get("Authorization") != "Bearer write" {
			fail(http.StatusUnauthorized)
			return
		}
		if g.onRerun != nil {
			g.onRerun(w)
			return
		}
		w.WriteHeader(http.StatusCreated)
	case r.Method != http.MethodGet:
		fail(http.StatusTeapot)
	case path == "runs/7":
		g.runReads++
		if g.onGetRun != nil {
			g.onGetRun(g.runReads)
		}
		if g.failRun != 0 {
			fail(g.failRun)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"id": 7, "run_attempt": g.attempt, "status": g.status, "conclusion": g.conclusion, "run_started_at": g.runStarted})
	case path == fmt.Sprintf("runs/7/attempts/%d/jobs", g.attempt):
		if g.failJobs != 0 {
			fail(g.failJobs)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"total_count": len(g.jobs), "jobs": g.jobs})
	default:
		http.NotFound(w, r)
	}
}

type tokens struct{ writeErr error }

func (*tokens) Token(context.Context, core.GitHubScope) (string, error) { return "read", nil }
func (f *tokens) ActionsWriteToken(context.Context, core.GitHubScope) (string, error) {
	return "write", f.writeErr
}

// brokenAudit fails every audit write whose action is named. Its hooks run
// before a re-run is claimed, and after an audit write.
type brokenAudit struct {
	*store.SQLite
	action      string
	beforeClaim func()
	afterAudit  func(core.AuditEvent)
}

func (b *brokenAudit) ClaimInfraRetry(ctx context.Context, r store.InfraRetry) (bool, error) {
	if r.Kind == store.InfraRetryRerun && b.beforeClaim != nil {
		b.beforeClaim()
	}
	return b.SQLite.ClaimInfraRetry(ctx, r)
}

func (b *brokenAudit) AppendAudit(ctx context.Context, e core.AuditEvent) error {
	if e.Action == b.action {
		return errors.New("disk full")
	}
	err := b.SQLite.AppendAudit(ctx, e)
	if b.afterAudit != nil {
		b.afterAudit(e)
	}
	return err
}

type rig struct {
	*testing.T
	path    string
	db      *store.SQLite
	st      *brokenAudit
	w       *Watchdog
	gh      *fakeAPI
	tokens  *tokens
	backend *githubrunner.HTTPBackend
	t0, now time.Time
	dryRun  bool
	repos   map[string]bool
}

// newRig has worker w1 running job 11 of run 7 on host h, which was last heard
// at t0, five minutes after the job started. RunnerHub listened all along.
func newRig(t *testing.T) *rig {
	t.Helper()
	t0 := time.Now().UTC().Truncate(time.Second)
	started := t0.Add(-5 * time.Minute)
	r := &rig{T: t, path: filepath.Join(t.TempDir(), "db"), t0: t0, now: t0, tokens: &tokens{}, repos: map[string]bool{"o/r": true},
		gh: &fakeAPI{attempt: 1, status: "in_progress", runStarted: started.Add(-time.Minute), jobs: []apiJob{
			{ID: 11, Name: "build", Status: "in_progress", RunnerName: "runner-1", StartedAt: started,
				Steps: []step{{"Set up job", "completed", "success"}, {"make", "in_progress", ""}, {"upload", "queued", ""}}},
			{ID: 12, Name: "lint", Status: "completed", Conclusion: "success", RunnerName: "other", StartedAt: started, CompletedAt: t0},
		}}}
	srv := httptest.NewServer(r.gh)
	t.Cleanup(srv.Close)
	var err error
	if r.backend, err = githubrunner.NewHTTPBackendWithBaseURL(srv.Client(), r.tokens, srv.URL); err != nil {
		t.Fatal(err)
	}
	r.restart()
	t.Cleanup(func() { _ = r.db.Close() })
	r.listen(-10 * time.Minute)
	r.setHost(core.HostOnline, t0)
	r.must(r.db.UpsertWorker(t.Context(), core.Worker{
		ID: "w1", HostID: "h", PoolID: "p", RunnerName: "runner-1", GitHubRunnerID: 5, State: core.WorkerBusy, ProviderHandle: "c1", ProviderID: "docker",
		Scope: core.GitHubScope{Kind: core.ScopeRepository, Owner: "O", Repository: "R"}, WorkflowRunID: 7, JobName: "build",
		JobID: "01234567-89ab-4cde-8f01-23456789abcd", CreatedAt: started, StartedAt: started, UpdatedAt: t0,
	}))
	return r
}

func (r *rig) must(err error) {
	r.Helper()
	if err != nil {
		r.Fatal(err)
	}
}

// restart replaces the process: only the database survives.
func (r *rig) restart() {
	r.Helper()
	if r.db != nil {
		r.must(r.db.Close())
	}
	var err error
	r.db, err = store.OpenSQLite(r.path)
	r.must(err)
	r.st = &brokenAudit{SQLite: r.db}
	r.w = &Watchdog{Store: r.st, GitHub: r.backend, DryRun: r.dryRun, Repositories: r.repos, started: r.now, lastNow: r.now, Now: func() time.Time { return r.now }}
}

// listen records that the control plane listened from t0+from until now.
func (r *rig) listen(from time.Duration) {
	for at := r.t0.Add(from); !at.After(r.now); at = at.Add(10 * time.Second) {
		r.must(r.db.NoteListening(context.Background(), at))
	}
}

func (r *rig) setHost(state core.HostState, seen time.Time) {
	r.Helper()
	r.must(r.db.UpsertHost(context.Background(), core.Host{ID: "h", Name: "h", State: state, LastSeenAt: seen}))
}

func (r *rig) edit(change func(*core.Worker)) {
	r.Helper()
	w, err := r.db.GetWorker(context.Background(), "w1")
	r.must(err)
	change(&w)
	w.UpdatedAt = r.now
	r.must(r.db.UpsertWorker(context.Background(), w))
}

// tick advances the clock while the control plane keeps listening, and scans.
// The scans in between are left out; see suspend for a real gap.
func (r *rig) tick(d time.Duration) {
	r.Helper()
	for end := r.now.Add(d); r.now.Before(end); {
		r.now = r.now.Add(min(10*time.Second, end.Sub(r.now)))
		r.must(r.db.NoteListening(context.Background(), r.now))
	}
	r.w.lastNow = r.now
	r.must(r.w.Once(context.Background()))
}

// suspend stops the control plane for d and then lets it scan.
func (r *rig) suspend(d time.Duration) {
	r.Helper()
	r.now = r.now.Add(d)
	r.must(r.w.Once(context.Background()))
}

// hostSees applies an inspection result as the API does; see
// TestInspectionsRecordWhenTheWorkerWasSeen in internal/api.
func (r *rig) hostSees(gone bool) {
	r.Helper()
	r.edit(func(w *core.Worker) {
		if !gone {
			w.ProviderSeenAt = r.now
			return
		}
		w.State, w.FailedAt, w.ProviderGoneBeforeCleanup = core.WorkerCleanupPending, r.now, true
		if w.JobResult == "" {
			w.ProviderGoneAt = r.now
		}
	})
}

// jobReportedFailed is the completion event that the runner's own listener sends.
func (r *rig) jobReportedFailed() {
	r.Helper()
	r.githubFails()
	r.edit(func(w *core.Worker) {
		w.State, w.JobResult, w.CompletedAt = core.WorkerCleanupPending, "failed", r.now
	})
}

// goOffline loses the host at t0 and lets RunnerHub notice.
func (r *rig) goOffline() {
	r.Helper()
	r.setHost(core.HostOffline, r.t0)
	r.tick(90 * time.Second)
}

// githubFails lets GitHub give up on the runner now, as it does after a while.
func (r *rig) githubFails() {
	r.gh.mu.Lock()
	defer r.gh.mu.Unlock()
	j := &r.gh.jobs[0]
	j.Status, j.Conclusion, j.CompletedAt = "completed", "failure", r.now
	r.gh.status, r.gh.conclusion = "completed", "failure"
}

func (r *rig) posts() []string {
	r.gh.mu.Lock()
	defer r.gh.mu.Unlock()
	var out []string
	for _, c := range r.gh.calls {
		if strings.HasPrefix(c, http.MethodPost) {
			out = append(out, c)
		}
	}
	return out
}

func (r *rig) wantPosts(n int) {
	r.Helper()
	got := r.posts()
	for _, p := range got {
		if p != "POST jobs/11/rerun" {
			r.Fatalf("unexpected request %s", p)
		}
	}
	if len(got) != n {
		r.Fatalf("sent %d re-runs, want %d; audit %+v", len(got), n, r.events())
	}
}

func (r *rig) events() []core.AuditEvent {
	r.Helper()
	got, err := r.db.ListInfraRetryEvents(context.Background(), 100)
	r.must(err)
	return got
}

// answerPrivately refuses with text that viewers must not see.
func answerPrivately(w http.ResponseWriter, status int) {
	w.WriteHeader(status)
	fmt.Fprint(w, `{"message":"from 10.9.8.7 at /run/private"}`)
}

// wantLast checks the newest audit event, and that none shows a raw answer.
func (r *rig) wantLast(result, text string) {
	r.Helper()
	got := r.events()
	if len(got) == 0 || got[0].Result != result || !strings.Contains(got[0].SafeDetail, text) {
		r.Fatalf("want last event %s mentioning %q, got %+v", result, text, got)
	}
	all, err := r.db.ListInfraRetries(context.Background())
	r.must(err)
	for _, private := range []string{"10.9.8.7", "/run/private", "127.0.0.1"} {
		if shown := fmt.Sprintf("%+v %+v", got, all); strings.Contains(shown, private) {
			r.Errorf("%q leaked: %s", private, shown)
		}
	}
}

func (r *rig) records(kind string) []store.InfraRetry {
	r.Helper()
	all, err := r.db.ListInfraRetries(context.Background())
	r.must(err)
	var out []store.InfraRetry
	for _, v := range all {
		if v.Kind == kind {
			out = append(out, v)
		}
	}
	return out
}

func TestRerunsAJobLostWithItsHost(t *testing.T) {
	r := newRig(t)
	r.goOffline()
	r.wantLast("waiting", "still shows the job as in_progress")
	r.tick(10 * time.Minute)
	r.githubFails()
	r.gh.status, r.gh.conclusion = "in_progress", ""
	r.tick(3 * time.Minute)
	r.wantLast("waiting", "once the whole run has finished")
	r.wantPosts(0)
	r.gh.status, r.gh.conclusion = "completed", "failure"
	r.gh.calls = nil
	r.tick(3 * time.Minute)
	want := "[GET runs/7 GET runs/7/attempts/1/jobs GET runs/7 GET runs/7/attempts/1/jobs POST jobs/11/rerun]"
	if got := fmt.Sprint(r.gh.calls); got != want {
		t.Fatalf("GitHub calls = %s, want %s", got, want)
	}
	r.wantLast("rerun_requested", "accepted")
	if e := r.events()[0]; e.ResourceType != "workflow_job" || e.ResourceID != "o/r#11" || !strings.Contains(e.SafeDetail, "its host went offline") {
		t.Fatalf("event %+v", e)
	}
	r.tick(time.Hour)
	r.wantPosts(1)
}

func TestRerunsOnOtherEvidence(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(*core.Worker)
		text   string
	}{
		"worker gone":     {func(w *core.Worker) { w.ProviderGoneBeforeCleanup = true }, "reported the worker gone"},
		"already deleted": {func(w *core.Worker) { w.ProviderGoneBeforeCleanup, w.State = true, core.WorkerDeleted }, "reported the worker gone"},
		"forced update": {func(w *core.Worker) {
			w.FailureReason, w.FailedAt, w.ForcedUpdateAt = core.ForcedAgentUpdateReasonPrefix+"op", time.Time{}, w.FailedAt
		}, "forced agent update"},
		"cannot be inspected": {func(w *core.Worker) { w.FailureReason = core.InspectionLostReasonPrefix + "8 consecutive times: x" }, "could not inspect"},
	} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t)
			r.edit(func(w *core.Worker) {
				w.State, w.FailedAt = core.WorkerCleanupPending, r.now
				tc.change(w)
			})
			r.tick(30 * time.Second)
			// GitHub's own result arrives later and clears the failure.
			r.tick(10 * time.Minute)
			r.githubFails()
			r.edit(func(w *core.Worker) {
				w.FailureReason, w.FailedAt, w.JobResult, w.CompletedAt = "", time.Time{}, "failed", r.now
			})
			r.tick(3 * time.Minute)
			r.wantPosts(1)
			r.wantLast("rerun_requested", tc.text)
		})
	}
}

// Nothing in RunnerHub's records says that infrastructure failed, so GitHub is
// not even asked.
func TestNoEvidenceMeansNoAction(t *testing.T) {
	code := 137
	failed := func(change func(*rig, *core.Worker)) func(*rig) {
		return func(r *rig) {
			r.edit(func(w *core.Worker) {
				w.State, w.FailedAt = core.WorkerCleanupPending, r.now
				change(r, w)
			})
		}
	}
	for name, setup := range map[string]func(*rig){
		"host online":       func(*rig) {},
		"failed on its own": failed(func(r *rig, w *core.Worker) { w.JobResult, w.CompletedAt = "failed", r.now }),
		"gone after result": failed(func(_ *rig, w *core.Worker) { w.ProviderGoneBeforeCleanup, w.JobResult = true, "failed" }),
		"non-zero exit": failed(func(_ *rig, w *core.Worker) {
			w.FailureReason, w.ProviderExitCode = "container exited (exit code 137)", &code
		}),
		// A runner that outlived an agent restart died later, for example because
		// the job killed it: the new agent cannot see how.
		"native runner's exit not seen": failed(func(_ *rig, w *core.Worker) { w.FailureReason = core.NativeRunnerUnverifiedReason }),
		"microVM's exit not seen":       failed(func(_ *rig, w *core.Worker) { w.FailureReason = core.MicroVMUnverifiedReason }),
		"out of memory":                 failed(func(_ *rig, w *core.Worker) { w.ProviderGoneBeforeCleanup, w.ProviderOOMKilled = true, true }),
		"no job had started":            failed(func(_ *rig, w *core.Worker) { w.ProviderGoneBeforeCleanup, w.StartedAt = true, time.Time{} }),
		"lost before start": failed(func(_ *rig, w *core.Worker) {
			w.ProviderGoneBeforeCleanup, w.FailedAt = true, w.StartedAt.Add(-time.Second)
		}),
		"no time of loss": failed(func(_ *rig, w *core.Worker) { w.ProviderGoneBeforeCleanup, w.FailedAt = true, time.Time{} }),
		"job started after the last heartbeat": func(r *rig) {
			r.setHost(core.HostOffline, r.t0.Add(-6*time.Minute))
		},
	} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t)
			setup(r)
			r.githubFails()
			r.tick(3 * time.Minute)
			if len(r.gh.calls) != 0 || len(r.records(store.InfraRetryLoss)) != 0 {
				t.Fatalf("calls %v, records %+v", r.gh.calls, r.records(store.InfraRetryLoss))
			}
		})
	}
}

// After a restart every host looks silent until it reconnects.
func TestSilenceWhileRunnerHubWasDownIsNotEvidence(t *testing.T) {
	r := newRig(t)
	r.setHost(core.HostOffline, r.t0)
	r.now = r.t0.Add(20 * time.Minute)
	r.restart()
	r.tick(30 * time.Second)
	if got := r.records(store.InfraRetryLoss); len(got) != 0 {
		t.Fatalf("records %+v", got)
	}
	r.tick(time.Minute)
	if got := r.records(store.InfraRetryLoss); len(got) != 1 || !got[0].LostAt.Equal(r.t0) {
		t.Fatalf("a host that stays away was not recorded: %+v", got)
	}
}

// RunnerHub lost the worker, but GitHub's record does not agree.
func TestGitHubMustConfirmTheLoss(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(*rig, *apiJob)
		reason string
	}{
		"own step failed":      {func(_ *rig, j *apiJob) { j.Steps[1] = step{"make", "completed", "failure"} }, "own steps ended as failure"},
		"step timed out":       {func(_ *rig, j *apiJob) { j.Steps[1] = step{"make", "completed", "timed_out"} }, "own steps ended as timed_out"},
		"job cancelled":        {func(_ *rig, j *apiJob) { j.Conclusion = "cancelled" }, "the job was cancelled"},
		"job timed out":        {func(_ *rig, j *apiJob) { j.Conclusion = "timed_out" }, "concluded the job as timed_out"},
		"job succeeded":        {func(_ *rig, j *apiJob) { j.Conclusion = "success" }, "concluded the job as success"},
		"run cancelled":        {func(r *rig, _ *apiJob) { r.gh.conclusion = "cancelled" }, "the run finished as cancelled"},
		"no interrupted step":  {func(_ *rig, j *apiJob) { j.Steps = j.Steps[:1] }, "no step that was interrupted"},
		"no steps":             {func(_ *rig, j *apiJob) { j.Steps = nil }, "no step that was interrupted"},
		"failed before loss":   {func(r *rig, j *apiJob) { j.CompletedAt = r.t0 }, "already failed when the worker was lost"},
		"no completion time":   {func(_ *rig, j *apiJob) { j.CompletedAt = time.Time{} }, "does not say when"},
		"started after loss":   {func(r *rig, j *apiJob) { j.StartedAt = r.t0.Add(time.Second) }, "started after the worker was last known"},
		"too old":              {func(r *rig, j *apiJob) { j.CompletedAt = r.t0.Add(time.Second); r.now = r.now.Add(2 * time.Hour) }, "the job failed more than"},
		"other runner":         {func(_ *rig, j *apiJob) { j.RunnerName = "x" }, "no job that uniquely matches"},
		"other job name":       {func(_ *rig, j *apiJob) { j.Name = "x" }, "no job that uniquely matches"},
		"run deleted":          {func(r *rig, _ *apiJob) { r.gh.failRun = 404 }, "no longer exists"},
		"re-run already":       {func(r *rig, _ *apiJob) { r.gh.attempt = 2 }, "someone else already re-ran"},
		"copied to an attempt": {func(r *rig, _ *apiJob) { r.gh.attempt, r.gh.runStarted = 2, r.now }, "someone else already re-ran"},
	} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t)
			r.setHost(core.HostOffline, r.t0)
			r.now = r.now.Add(9 * time.Minute)
			r.listen(0)
			r.githubFails()
			tc.change(r, &r.gh.jobs[0])
			if name == "re-run already" {
				r.edit(func(w *core.Worker) { w.WorkflowRunAttempt = 1 })
			}
			r.listen(0)
			r.tick(3 * time.Minute)
			r.wantLast("skipped", tc.reason)
			r.wantPosts(0)
			// The decision is final, also when GitHub's answer changes.
			before := len(r.gh.calls)
			r.tick(5 * time.Minute)
			if len(r.gh.calls) != before {
				t.Fatal("asked GitHub again after a final decision")
			}
		})
	}
}

// What RunnerHub learns after the loss can still rule a re-run out.
func TestLaterReportsRuleARerunOut(t *testing.T) {
	zero := 0
	for name, tc := range map[string]struct {
		change func(*core.Worker)
		reason string
	}{
		"out of memory":    {func(w *core.Worker) { w.ProviderOOMKilled = true }, "memory limit"},
		"OOM diagnostics":  {func(w *core.Worker) { w.JobDiagnostics = &core.JobDiagnostics{Trigger: core.JobDiagnosticsOOMKilled} }, "memory limit"},
		"clean exit":       {func(w *core.Worker) { w.ProviderExitCode = &zero }, "exited normally"},
		"result cancelled": {func(w *core.Worker) { w.JobResult = "canceled" }, "canceled"},
		"other job":        {func(w *core.Worker) { w.WorkflowRunID = 8 }, "identity changed"},
	} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t)
			r.goOffline()
			r.tick(8 * time.Minute)
			r.githubFails()
			r.edit(func(w *core.Worker) {
				w.State = core.WorkerCleanupPending
				tc.change(w)
			})
			r.tick(3 * time.Minute)
			r.wantLast("skipped", tc.reason)
			r.wantPosts(0)
		})
	}
}

func TestWaitsForLateReports(t *testing.T) {
	r := newRig(t)
	r.goOffline()
	r.tick(8 * time.Minute)
	r.tick(90 * time.Second)
	r.githubFails()
	r.tick(time.Minute)
	r.wantPosts(0)
	r.wantLast("waiting", "late reports")
}

func TestWorkerThatSurvivedAnOutageIsNotLost(t *testing.T) {
	r := newRig(t)
	r.goOffline()
	r.setHost(core.HostOnline, r.now)
	r.tick(30 * time.Second)
	if len(r.records(store.InfraRetryLoss)) != 1 {
		t.Fatal("dropped the loss before the host could report")
	}
	r.tick(2 * time.Minute)
	r.wantLast("skipped", "nothing proves that the worker was already gone")
	r.githubFails()
	r.tick(5 * time.Minute)
	r.wantPosts(0)
	if got := r.records(store.InfraRetryLoss); len(got) != 0 {
		t.Fatalf("records %+v", got)
	}
}

func TestHostThatReturnsWithoutTheWorkerIsALoss(t *testing.T) {
	r := newRig(t)
	r.goOffline()
	r.setHost(core.HostOnline, r.now)
	r.tick(30 * time.Second)
	r.hostSees(true)
	r.tick(10 * time.Minute)
	r.jobReportedFailed()
	r.tick(3 * time.Minute)
	r.wantPosts(1)
}

// Once the host is heard from again, only proof that the worker was already gone
// keeps the loss. How a provider words an exit must not matter.
func TestReturnedHostWithoutProofIsNotALoss(t *testing.T) {
	one, rebooted := 1, 255
	ended := func(state core.WorkerState, code *int, reason string) func(*rig) {
		return func(r *rig) {
			r.hostSees(false)
			r.edit(func(w *core.Worker) {
				w.State, w.FailedAt, w.ProviderExitCode, w.FailureReason = state, r.now, code, reason
			})
			r.githubFails()
		}
	}
	for name, after := range map[string]func(*rig){
		"listener reports the failure first": (*rig).jobReportedFailed,
		"docker crash":                       ended(core.WorkerCleanupPending, &one, "container exited (exit code 1)"),
		"docker reboot":                      ended(core.WorkerCleanupPending, &rebooted, "container exited (exit code 255)"),
		"docker budget container gone":       ended(core.WorkerFailed, nil, "aggregate resource group unavailable"),
		"docker sidecar absent":              ended(core.WorkerFailed, nil, "Docker-in-Docker sidecar absent"),
		"proxmox VM stopped":                 ended(core.WorkerCompleted, nil, ""),
		"truenas app stopped":                ended(core.WorkerCleanupPending, nil, ""),
		"truenas app crashed":                ended(core.WorkerFailed, nil, "truenas app crashed"),
		"native runner not seen":             ended(core.WorkerFailed, nil, core.NativeRunnerUnverifiedReason),
		"microVM not seen":                   ended(core.WorkerFailed, nil, core.MicroVMUnverifiedReason),
		"no report at all":                   (*rig).githubFails,
		"seen before it disappeared": func(r *rig) {
			r.hostSees(false)
			r.tick(10 * time.Second)
			r.hostSees(true)
			r.githubFails()
		},
		"disappeared after its result": func(r *rig) {
			r.jobReportedFailed()
			r.hostSees(true)
		},
		"back only for a moment": func(r *rig) {
			r.jobReportedFailed()
			r.setHost(core.HostOffline, r.now)
		},
	} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t)
			r.goOffline()
			r.setHost(core.HostOnline, r.now)
			r.tick(10 * time.Second)
			after(r)
			for range 40 {
				r.tick(30 * time.Second)
				r.wantPosts(0)
			}
			r.wantLast("skipped", "")
		})
	}
}

// The agent's heartbeats fail, but it still reports on its workers.
func TestInspectionsWithoutHeartbeatsAreNotSilence(t *testing.T) {
	one := 1
	crash := func(r *rig) {
		r.edit(func(w *core.Worker) {
			w.State, w.FailedAt, w.ProviderSeenAt = core.WorkerCleanupPending, r.now, r.now
			w.ProviderExitCode, w.FailureReason = &one, "container exited (exit code 1)"
		})
		r.githubFails()
		for range 20 {
			r.tick(30 * time.Second)
			r.wantPosts(0)
		}
	}
	t.Run("all along", func(t *testing.T) {
		r := newRig(t)
		r.setHost(core.HostOffline, r.t0)
		for range 10 {
			r.now = r.now.Add(20 * time.Second)
			r.hostSees(false)
			r.tick(10 * time.Second)
			if got := r.records(store.InfraRetryLoss); len(got) != 0 {
				t.Fatalf("records %+v", got)
			}
		}
		crash(r)
	})
	t.Run("again after the loss was recorded", func(t *testing.T) {
		r := newRig(t)
		r.goOffline()
		if len(r.records(store.InfraRetryLoss)) != 1 {
			t.Fatal("the loss was not recorded")
		}
		crash(r)
		r.wantLast("skipped", "nothing proves that the worker was already gone")
	})
	// The agent cannot say anything about the worker, but it is alive.
	t.Run("failed inspections", func(t *testing.T) {
		r := newRig(t)
		r.setHost(core.HostOffline, r.t0)
		for range 10 {
			r.now = r.now.Add(20 * time.Second)
			r.edit(func(w *core.Worker) { w.AgentHeardAt = r.now })
			r.tick(10 * time.Second)
			if got := r.records(store.InfraRetryLoss); len(got) != 0 {
				t.Fatalf("records %+v", got)
			}
		}
	})
	t.Run("failed inspection after the loss was recorded", func(t *testing.T) {
		r := newRig(t)
		r.goOffline()
		r.edit(func(w *core.Worker) { w.AgentHeardAt = r.now })
		r.githubFails()
		for range 20 {
			r.tick(30 * time.Second)
			r.wantPosts(0)
		}
		r.wantLast("skipped", "")
	})
	t.Run("of another worker on the host", func(t *testing.T) {
		r := newRig(t)
		r.goOffline()
		r.must(r.db.UpsertWorker(t.Context(), core.Worker{ID: "w2", HostID: "h", State: core.WorkerBusy, AgentHeardAt: r.now}))
		r.must(r.db.UpsertWorker(t.Context(), core.Worker{ID: "w3", HostID: "other", State: core.WorkerBusy, AgentHeardAt: r.now.Add(time.Hour)}))
		r.githubFails()
		for range 20 {
			r.tick(30 * time.Second)
			r.wantPosts(0)
		}
		r.wantLast("skipped", "")
	})
	t.Run("until the host went silent", func(t *testing.T) {
		r := newRig(t)
		r.now = r.now.Add(30 * time.Second)
		seen := r.now
		r.hostSees(false)
		r.setHost(core.HostOffline, r.t0)
		r.tick(40 * time.Second)
		if got := r.records(store.InfraRetryLoss); len(got) != 0 {
			t.Fatalf("records %+v", got)
		}
		r.tick(30 * time.Second)
		if got := r.records(store.InfraRetryLoss); len(got) != 1 || !got[0].LostAt.Equal(seen) {
			t.Fatalf("records %+v, want one lost at %v", got, seen)
		}
		r.githubFails()
		r.tick(3 * time.Minute)
		r.wantPosts(1)
	})
}

// Scans that are always late leave the watchdog idle. It says so, but rarely.
func TestRepeatedDelaysAreReported(t *testing.T) {
	r := newRig(t)
	r.tick(0)
	for range repeatedResets - 1 {
		r.suspend(time.Minute)
	}
	r.tick(30 * time.Second) // one scan on time
	for range repeatedResets - 1 {
		r.suspend(time.Minute)
	}
	if got := r.events(); len(got) != 0 {
		t.Fatalf("events %+v", got)
	}
	for range 60 {
		r.suspend(time.Minute)
	}
	if got := r.events(); len(got) != 1 || got[0].Result != "delayed" {
		t.Fatalf("events %+v, want one", got)
	}
	r.suspend(resetNoteInterval)
	if got := r.events(); len(got) != 2 {
		t.Fatalf("events %+v, want two", got)
	}
}

func TestClockSetBackIsNotReportedAsADelay(t *testing.T) {
	for name, tc := range map[string]struct {
		gaps []time.Duration
		want string
	}{
		"delays": {[]time.Duration{time.Minute, time.Minute, time.Minute, time.Minute, time.Minute}, "the last 5 scans were each delayed by more than 45s"},
		"clock":  {[]time.Duration{-time.Second, -time.Hour, -time.Second, -time.Second, -time.Second}, "the system clock was set back before each of the last 5 scans"},
		"both":   {[]time.Duration{time.Minute, -time.Second, time.Minute, -time.Second, time.Minute}, "of the last 5 scans, 2 followed a system clock that was set back"},
		// An earlier streak that ended leaves nothing behind.
		"clock, then delays": {[]time.Duration{-time.Second, 0, time.Minute, time.Minute, time.Minute, time.Minute, time.Minute}, "the last 5 scans were each delayed"},
	} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t)
			r.tick(0)
			for _, gap := range tc.gaps {
				r.suspend(gap)
			}
			if got := r.events(); len(got) != 1 {
				t.Fatalf("events %+v, want one", got)
			}
			r.wantLast("delayed", tc.want)
		})
	}
}

// The host is given up on, so later reports about the worker are dropped. It
// then comes back with the job still running, and the job fails by itself.
func TestAbandonedWorkerWhoseHostReturnsIsNotALoss(t *testing.T) {
	r := newRig(t)
	r.goOffline()
	r.tick(30 * time.Minute)
	r.edit(func(w *core.Worker) { w.MarkHostLost(r.now) })
	r.tick(30 * time.Second)
	r.setHost(core.HostOnline, r.now)
	r.githubFails()
	r.tick(150 * time.Second) // GitHub's record is old enough by now
	r.wantPosts(0)
	r.tick(10 * time.Minute)
	r.wantPosts(0)
	r.wantLast("skipped", "nothing proves that the worker was already gone")
}

func TestHostThatWasArchivedIsNotALoss(t *testing.T) {
	r := newRig(t)
	r.goOffline()
	r.setHost(core.HostArchived, r.t0)
	r.githubFails()
	r.tick(3 * time.Minute)
	r.wantPosts(0)
	r.wantLast("skipped", "archived or removed")
}

// Once RunnerHub has seen the host as anything but offline, silence no longer
// counts, even if the host's last heartbeat still looks old.
func TestANoticedReturnIsNotUndone(t *testing.T) {
	r := newRig(t)
	r.goOffline()
	r.setHost(core.HostError, r.t0)
	r.tick(30 * time.Second)
	r.setHost(core.HostOffline, r.t0)
	r.jobReportedFailed()
	r.tick(150 * time.Second)
	r.wantPosts(0)
	r.wantLast("skipped", "nothing proves that the worker was already gone")
}

// The worker survives one outage and is lost in the next.
func TestLaterOutageIsANewLoss(t *testing.T) {
	r := newRig(t)
	r.goOffline()
	r.setHost(core.HostOnline, r.now)
	r.tick(10 * time.Second)
	r.tick(3 * time.Minute)
	r.setHost(core.HostOffline, r.now)
	r.tick(2 * time.Minute)
	r.githubFails()
	r.tick(3 * time.Minute)
	r.wantPosts(1)
}

// The host returns while GitHub is being asked for the last time.
func TestHostReturnsRightBeforeActing(t *testing.T) {
	r := newRig(t)
	r.goOffline()
	r.tick(8 * time.Minute)
	r.githubFails()
	r.gh.runReads = 0
	r.gh.onGetRun = func(read int) {
		if read == 2 {
			r.setHost(core.HostOnline, r.now)
		}
	}
	r.tick(3 * time.Minute)
	if r.gh.runReads != 2 {
		t.Fatalf("read the run %d times, want 2", r.gh.runReads)
	}
	r.wantPosts(0)
	r.tick(10 * time.Minute)
	r.wantPosts(0)
}

// The database still says offline when RunnerHub starts, whatever happened
// while it was down.
func TestOldLossAfterARestartWaitsForTheHost(t *testing.T) {
	for name, returns := range map[string]bool{"host reconnects": true, "host stays silent": false} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t)
			r.goOffline()
			r.now = r.now.Add(4 * time.Minute)
			r.githubFails()
			r.now = r.now.Add(3 * time.Minute)
			r.restart()
			r.listen(0) // even with an uninterrupted record
			r.w.started, r.w.lastNow = time.Time{}, time.Time{}
			r.must(r.w.Once(t.Context()))
			r.tick(30 * time.Second)
			r.wantPosts(0)
			if returns {
				r.setHost(core.HostOnline, r.now)
			}
			r.tick(30 * time.Second)
			if returns {
				r.tick(10 * time.Minute)
				r.wantPosts(0)
				return
			}
			r.wantPosts(1)
		})
	}
}

// Hosts could not be heard while RunnerHub was suspended.
func TestSuspendIsNotHostSilence(t *testing.T) {
	t.Run("new loss", func(t *testing.T) {
		r := newRig(t)
		r.tick(0)
		r.setHost(core.HostOffline, r.t0)
		r.suspend(4 * time.Minute)
		r.tick(30 * time.Second)
		if since, err := r.db.ListeningSince(t.Context(), r.now); err != nil || !since.Before(r.t0) {
			t.Fatalf("listening since %v, %v; the test needs an uninterrupted record", since, err)
		}
		if got := r.records(store.InfraRetryLoss); len(got) != 0 {
			t.Fatalf("records %+v", got)
		}
		r.tick(30 * time.Second)
		if got := r.records(store.InfraRetryLoss); len(got) != 1 {
			t.Fatalf("a host that stays away was not recorded: %+v", got)
		}
	})
	t.Run("recorded loss", func(t *testing.T) {
		r := newRig(t)
		r.goOffline()
		r.githubFails()
		r.suspend(4 * time.Minute)
		r.wantPosts(0)
		r.tick(time.Minute)
		r.wantPosts(1)
	})
}

// The job looks lost to GitHub, but the returned host has not reported yet.
func TestGivesAReturnedHostTimeToReport(t *testing.T) {
	r := newRig(t)
	r.goOffline()
	r.tick(8 * time.Minute)
	r.githubFails()
	r.setHost(core.HostOnline, r.now)
	r.tick(3 * time.Minute)
	for range 3 {
		r.tick(30 * time.Second)
		r.wantPosts(0)
		if len(r.records(store.InfraRetryLoss)) != 1 {
			t.Fatal("dropped the loss before the host could report")
		}
	}
	r.tick(time.Minute)
	r.wantLast("skipped", "nothing proves that the worker was already gone")
	r.wantPosts(0)
}

// A short restart leaves the listening record intact, but hosts could not
// reach RunnerHub during it.
func TestShortRestartIsNotHostSilence(t *testing.T) {
	r := newRig(t)
	r.setHost(core.HostOffline, r.t0)
	r.now = r.t0.Add(4 * time.Minute)
	r.restart()
	r.w.started = time.Time{} // as in a real process: set by the first scan
	r.tick(0)
	r.tick(50 * time.Second)
	if since, err := r.db.ListeningSince(t.Context(), r.now); err != nil || !since.Before(r.t0) {
		t.Fatalf("listening since %v, %v; the test needs an uninterrupted record", since, err)
	}
	if got := r.records(store.InfraRetryLoss); len(got) != 0 {
		t.Fatalf("records %+v", got)
	}
	r.tick(10 * time.Second)
	if got := r.records(store.InfraRetryLoss); len(got) != 1 {
		t.Fatalf("a host that stays away was not recorded: %+v", got)
	}
}

func TestFailedReadsDoNothing(t *testing.T) {
	for name, fail := range map[string]func(*fakeAPI, int){
		"run":  func(g *fakeAPI, code int) { g.failRun = code },
		"jobs": func(g *fakeAPI, code int) { g.failJobs = code },
	} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t)
			r.goOffline()
			r.tick(8 * time.Minute)
			r.githubFails()
			fail(r.gh, 502)
			r.tick(3 * time.Minute)
			r.wantPosts(0)
			r.wantLast("waiting", "GitHub could not be read")
			fail(r.gh, 0)
			r.tick(3 * time.Minute)
			r.wantPosts(1)
		})
	}
}

func TestReadsAgainRightBeforeActing(t *testing.T) {
	r := newRig(t)
	r.goOffline()
	r.tick(8 * time.Minute)
	r.githubFails()
	r.gh.runReads = 0
	r.gh.onGetRun = func(read int) {
		if read == 2 { // Someone clicks re-run between the two reads.
			r.gh.attempt, r.gh.status, r.gh.conclusion = 2, "queued", ""
		}
	}
	r.tick(3 * time.Minute)
	r.wantPosts(0)
	r.wantLast("skipped", "someone else already re-ran")
}

// The host's report arrives while GitHub is being asked.
func TestChecksItsOwnRecordsAgainRightBeforeActing(t *testing.T) {
	r := newRig(t)
	r.goOffline()
	r.tick(8 * time.Minute)
	r.githubFails()
	r.gh.runReads = 0
	r.gh.onGetRun = func(read int) {
		if read == 2 {
			r.edit(func(w *core.Worker) { w.State, w.ProviderOOMKilled = core.WorkerCleanupPending, true })
		}
	}
	r.tick(3 * time.Minute)
	if r.gh.runReads != 2 {
		t.Fatalf("read the run %d times, want 2", r.gh.runReads)
	}
	r.wantPosts(0)
	r.wantLast("skipped", "memory limit")
}

// Another process on the same database claims the run after this one decided.
func TestTwoProcessesSendOneRerun(t *testing.T) {
	r := newRig(t)
	r.goOffline()
	r.tick(8 * time.Minute)
	r.githubFails()
	other := &Watchdog{Store: r.db, GitHub: r.backend, Repositories: r.repos, Now: r.w.Now, started: r.t0, lastNow: r.now.Add(3 * time.Minute)}
	claims := 0
	r.st.beforeClaim = func() {
		claims++
		r.must(other.Once(context.Background()))
		r.wantPosts(1)
	}
	r.tick(3 * time.Minute)
	if claims != 1 {
		t.Fatalf("claimed %d times, want 1", claims)
	}
	r.wantPosts(1)
	r.wantLast("skipped", "already used this run's one automatic re-run")
}

func TestShutdownBeforeSendingReleasesTheClaim(t *testing.T) {
	r := newRig(t)
	r.goOffline()
	r.tick(8 * time.Minute)
	r.githubFails()
	r.now = r.now.Add(2 * time.Minute)
	r.listen(0)
	r.w.lastNow = r.now
	ctx, cancel := context.WithCancel(t.Context())
	r.st.afterAudit = func(e core.AuditEvent) {
		if e.Action == "infra_retry_rerun" {
			cancel()
		}
	}
	_ = r.w.Once(ctx)
	if ctx.Err() == nil {
		t.Fatal("the re-run was never claimed")
	}
	r.wantPosts(0)
	if got := r.records(store.InfraRetryRerun); len(got) != 0 {
		t.Fatalf("an unsent re-run used up the run's limit: %+v", got)
	}
	r.restart()
	r.tick(30 * time.Second)
	r.wantPosts(0) // the host may still reconnect to the new process
	r.tick(30 * time.Second)
	r.wantPosts(1)
}

func TestWaitingIsRecordedOncePerCause(t *testing.T) {
	r := newRig(t)
	r.goOffline()
	r.gh.failRun = 502
	waiting := func() (n int) {
		for _, e := range r.events() {
			if e.Result == "waiting" {
				n++
			}
		}
		return n
	}
	before := waiting()
	for i := range 4 {
		r.gh.failRun = 500 + i // the error text differs each time
		r.tick(3 * time.Minute)
	}
	r.restart()
	r.tick(3 * time.Minute)
	if got := waiting() - before; got != 1 {
		t.Fatalf("recorded %d waiting events for one cause, want 1", got)
	}
	r.gh.failRun = 0
	r.githubFails()
	r.tick(time.Minute) // a different cause
	r.tick(2 * time.Minute)
	r.wantPosts(1)
}

// A lasting refusal must not hide behind an earlier outage of GitHub.
func TestLastingReadErrorIsVisible(t *testing.T) {
	r := newRig(t)
	r.goOffline()
	r.gh.failRun = 502
	r.tick(3 * time.Minute)
	r.wantLast("waiting", "502")
	r.gh.failRun = 403
	r.tick(3 * time.Minute)
	r.wantLast("waiting", "403")
	r.gh.failRun = 503 // one more short outage: no new event, but the record is current
	n := len(r.events())
	r.tick(3 * time.Minute)
	if got := r.records(store.InfraRetryLoss); len(r.events()) != n || !strings.Contains(got[0].Detail, "503") {
		t.Fatalf("events %+v, records %+v", r.events(), got)
	}
	r.gh.failRun = 403
	r.tick(3 * time.Minute)
	r.tick(maxLossAge)
	r.wantLast("skipped", "still undecided 6h0m0s after the loss; last: GitHub could not be read")
	r.wantLast("skipped", "403")
}

func TestOnlyListedRepositories(t *testing.T) {
	r := newRig(t)
	r.repos = map[string]bool{"o/other": true}
	r.restart()
	r.goOffline()
	r.wantLast("skipped", "RUNNERHUB_INFRA_RETRY_REPOSITORIES")
	if len(r.gh.calls) != 0 {
		t.Fatalf("asked GitHub about a repository that is not listed: %v", r.gh.calls)
	}
}

func TestDryRunNeverActs(t *testing.T) {
	r := newRig(t)
	r.dryRun, r.repos = true, nil
	r.restart()
	r.goOffline()
	r.tick(8 * time.Minute)
	r.githubFails()
	r.tick(3 * time.Minute)
	r.wantLast("would_rerun", "dry-run: would re-run this job")
	r.tick(time.Hour)
	r.wantPosts(0)
}

func TestMissingPermission(t *testing.T) {
	r := newRig(t)
	r.gh.onRerun = func(w http.ResponseWriter) {
		w.WriteHeader(http.StatusForbidden)
		fmt.Fprint(w, `{"message":"Resource not accessible by integration"}`)
	}
	denied := r.backend.RerunWorkflowJob(t.Context(), repoScope("o/r"), 11)
	if !githubrunner.ActionsWriteDenied(denied) {
		t.Fatalf("err = %v", denied)
	}
	r.gh.calls = nil
	r.tokens.writeErr = denied
	r.goOffline()
	r.tick(8 * time.Minute)
	r.githubFails()
	r.tick(3 * time.Minute)
	r.wantLast("skipped", "Actions: write permission")
	r.wantPosts(0)
}

func TestRefusedRerunIsFinal(t *testing.T) {
	r := newRig(t)
	r.goOffline()
	r.tick(8 * time.Minute)
	r.githubFails()
	r.gh.onRerun = func(w http.ResponseWriter) { answerPrivately(w, http.StatusConflict) }
	r.tick(3 * time.Minute)
	r.wantLast("rejected", "GitHub refused the re-run: the run may be too old to re-run, or still active (HTTP 409)")
	r.restart()
	r.tick(time.Hour)
	r.wantPosts(1)
}

func TestUnknownOutcomeIsNeverRepeated(t *testing.T) {
	r := newRig(t)
	r.goOffline()
	r.tick(8 * time.Minute)
	r.githubFails()
	r.gh.onRerun = func(w http.ResponseWriter) { answerPrivately(w, http.StatusBadGateway) }
	r.tick(3 * time.Minute)
	r.wantLast("unknown", "may have happened")
	r.restart()
	r.tick(10 * time.Minute)
	r.wantPosts(1)
}

func TestRateLimitedRerunIsSentLater(t *testing.T) {
	r := newRig(t)
	r.goOffline()
	r.tick(8 * time.Minute)
	r.githubFails()
	r.gh.onRerun = func(w http.ResponseWriter) {
		w.Header().Set("Retry-After", "600")
		w.WriteHeader(http.StatusTooManyRequests)
	}
	r.tick(3 * time.Minute)
	r.wantPosts(1)
	r.wantLast("waiting", "rate limited")
	r.gh.onRerun = nil
	calls := len(r.gh.calls)
	r.w.pausedUntil = r.now.Add(5 * time.Minute)
	r.tick(3 * time.Minute)
	if len(r.gh.calls) != calls {
		t.Fatal("called GitHub during the rate limit")
	}
	r.tick(5 * time.Minute)
	r.wantPosts(2)
	r.wantLast("rerun_requested", "accepted")
}

func TestRestartCannotCauseASecondRerun(t *testing.T) {
	t.Run("after GitHub accepted", func(t *testing.T) {
		r := newRig(t)
		r.goOffline()
		r.restart()
		r.tick(8 * time.Minute)
		r.githubFails()
		r.tick(3 * time.Minute)
		r.wantPosts(1)
		// GitHub still shows the old attempt when the new process starts.
		r.restart()
		r.tick(10 * time.Minute)
		r.wantPosts(1)
	})
	t.Run("while the request was being sent", func(t *testing.T) {
		r := newRig(t)
		r.goOffline()
		r.tick(8 * time.Minute)
		r.githubFails()
		r.must(func() error {
			_, err := r.db.ClaimInfraRetry(t.Context(), store.InfraRetry{ID: "run/o/r/7", Kind: store.InfraRetryRerun, State: stateSending,
				Repo: "o/r", RunID: 7, Attempt: 1, JobID: 11, WorkerID: "w1", CreatedAt: r.now, UpdatedAt: r.now})
			return err
		}())
		r.restart()
		r.tick(3 * time.Minute)
		r.wantPosts(0)
		if got := r.records(store.InfraRetryRerun); len(got) != 1 || got[0].State != stateUnknown {
			t.Fatalf("records %+v", got)
		}
		r.wantLast("skipped", "already used this run's one automatic re-run")
	})
}

// The attempt RunnerHub started also loses its host.
func TestNeverRerunsAnAttemptItStarted(t *testing.T) {
	r := newRig(t)
	r.goOffline()
	r.tick(8 * time.Minute)
	r.githubFails()
	r.tick(3 * time.Minute)
	r.wantPosts(1)

	started := r.now
	r.setHost(core.HostOnline, r.now)
	r.must(r.db.UpsertWorker(t.Context(), core.Worker{ID: "w2", HostID: "h", PoolID: "p", RunnerName: "runner-2", State: core.WorkerBusy,
		Scope: core.GitHubScope{Kind: core.ScopeRepository, Owner: "o", Repository: "r"}, WorkflowRunID: 7, JobName: "build", CreatedAt: started, StartedAt: started}))
	r.now = r.now.Add(time.Minute)
	r.setHost(core.HostOffline, r.now)
	r.tick(2 * time.Minute)
	r.wantLast("skipped", "already used this run's one automatic re-run")
	r.tick(20 * time.Minute)
	r.wantPosts(1)
}

func TestLeavesRunsOfTheStuckJobWatchdogAlone(t *testing.T) {
	r := newRig(t)
	if _, err := r.db.ClaimStuckJobAction(t.Context(), store.StuckJobAction{ID: "run/o/r/7/1", Kind: store.StuckJobRerun, Repo: "o/r", RunID: 7, Attempt: 1, CreatedAt: r.now, UpdatedAt: r.now}); err != nil {
		t.Fatal(err)
	}
	r.goOffline()
	r.wantLast("skipped", "stuck-job watchdog already acted")
}

func TestHourlyLimits(t *testing.T) {
	for name, tc := range map[string]struct {
		repo   string
		count  int
		ahead  int // years that the clock was ahead when these were recorded
		reason string
	}{
		"repository":  {"o/r", hourlyPerRepository, 0, "limit for this repository"},
		"fleet":       {"o/other", hourlyFleet, 0, "limit for all repositories"},
		"wrong clock": {"o/r", hourlyPerRepository, 1, "limit for this repository"},
	} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t)
			r.goOffline()
			r.tick(8 * time.Minute)
			r.githubFails()
			at := r.now.AddDate(tc.ahead, 0, 0)
			for i := range tc.count {
				ok, err := r.db.ClaimInfraRetry(t.Context(), store.InfraRetry{ID: fmt.Sprintf("run/%s/%d", tc.repo, 100+i), Kind: store.InfraRetryRerun,
					State: stateRequested, Repo: tc.repo, RunID: int64(100 + i), CreatedAt: at, UpdatedAt: at})
				if err != nil || !ok {
					t.Fatal(ok, err)
				}
			}
			r.restart() // The limit is not kept in memory.
			r.tick(3 * time.Minute)
			r.wantPosts(0)
			r.wantLast("waiting", tc.reason)
			r.restart()
			for _, a := range r.records(store.InfraRetryRerun) {
				if a.UpdatedAt.After(r.now) {
					t.Fatalf("%s still has a date in the future, so it would count again: %s", a.ID, a.UpdatedAt)
				}
			}
			r.tick(time.Hour)
			r.wantPosts(1)
		})
	}
}

func TestNothingIsSentWithoutAnAuditTrail(t *testing.T) {
	r := newRig(t)
	r.goOffline()
	r.tick(8 * time.Minute)
	r.githubFails()
	r.now = r.now.Add(3 * time.Minute)
	r.listen(0)
	r.w.lastNow = r.now
	r.st.action = "infra_retry_rerun"
	if err := r.w.Once(t.Context()); err == nil {
		t.Fatal("the failed audit write was not reported")
	}
	r.wantPosts(0)
	if got := r.records(store.InfraRetryRerun); len(got) != 0 {
		t.Fatalf("an unsent re-run used up the run's limit: %+v", got)
	}
	r.st.action = ""
	r.tick(3 * time.Minute)
	r.wantPosts(1)
}

func TestRecordsExpire(t *testing.T) {
	r := newRig(t)
	r.repos = nil
	r.restart()
	r.goOffline()
	r.edit(func(w *core.Worker) { w.State, w.JobResult = core.WorkerDeleted, "failed" })
	r.now = r.now.Add(retention + time.Hour)
	for _, left := range []int{1, 0} {
		r.must(r.w.Once(t.Context()))
		if got := r.records(store.InfraRetryLoss); len(got) != left {
			t.Fatalf("want %d records, got %+v", left, got)
		}
		storetest.Listened(t, r.db, r.now, store.CleanupListening)
	}
}

// The clock was behind when the record's right date was corrected. Once it is
// right again, the record looks a year old but is not.
func TestClockBehindDoesNotExpireRecords(t *testing.T) {
	r := newRig(t)
	r.repos = nil
	r.restart()
	r.goOffline()
	r.edit(func(w *core.Worker) { w.State, w.JobResult = core.WorkerDeleted, "failed" })
	r.must(r.w.Once(t.Context()))
	written := r.now
	r.now = written.AddDate(-1, 0, 0)
	storetest.Listened(t, r.db, r.now, store.CleanupListening)
	r.must(r.w.Once(t.Context()))
	for _, step := range []struct {
		after time.Duration
		left  int
	}{{24 * time.Hour, 1}, {retention + time.Hour, 0}} {
		r.now = written.Add(step.after)
		storetest.Listened(t, r.db, r.now, store.CleanupListening)
		r.must(r.w.Once(t.Context()))
		if got := r.records(store.InfraRetryLoss); len(got) != step.left {
			t.Fatalf("after %s: want %d records, got %+v", step.after, step.left, got)
		}
	}
}

// A clock that jumps ahead and back must not make RunnerHub forget its re-run.
func TestClockJumpCannotCauseASecondRerun(t *testing.T) {
	r := newRig(t)
	r.goOffline()
	r.tick(8 * time.Minute)
	r.githubFails()
	r.tick(3 * time.Minute)
	r.wantPosts(1)

	right := r.now
	r.now = r.now.AddDate(1, 0, 0)
	r.must(r.w.Once(t.Context()))
	storetest.Listened(t, r.db, r.now, 0)
	r.now = r.now.Add(5 * time.Hour)
	storetest.Listened(t, r.db, r.now, 5*time.Hour)
	r.must(r.w.Once(t.Context()))
	r.now = right.Add(time.Minute)
	r.must(r.w.Once(t.Context()))
	if got := r.records(store.InfraRetryRerun); len(got) != 1 {
		t.Fatalf("records %+v", got)
	}

	// The attempt RunnerHub started also loses its host.
	r.setHost(core.HostOnline, r.now)
	r.must(r.db.UpsertWorker(t.Context(), core.Worker{ID: "w2", HostID: "h", PoolID: "p", RunnerName: "runner-2", State: core.WorkerBusy,
		Scope: core.GitHubScope{Kind: core.ScopeRepository, Owner: "o", Repository: "r"}, WorkflowRunID: 7, JobName: "build", CreatedAt: r.now, StartedAt: r.now}))
	r.tick(time.Minute)
	r.setHost(core.HostOffline, r.now)
	r.tick(2 * time.Minute)
	r.wantLast("skipped", "already used this run's one automatic re-run")
	r.wantPosts(1)
}

func TestParseConfig(t *testing.T) {
	parse := func(mode, repos string) (Config, error) {
		return ParseConfig(func(k string) string {
			return map[string]string{"RUNNERHUB_INFRA_RETRY": mode, "RUNNERHUB_INFRA_RETRY_REPOSITORIES": repos}[k]
		})
	}
	if c, err := parse("", "o/r"); err != nil || c.Mode != "off" || c.Repositories != nil {
		t.Fatalf("%+v %v", c, err)
	}
	if c, err := parse(" Retry ", "O/R, ,a/b"); err != nil || c.Mode != "retry" || len(c.Repositories) != 2 || !c.Repositories["o/r"] {
		t.Fatalf("%+v %v", c, err)
	}
	for _, bad := range [][2]string{{"on", ""}, {"retry", "o/*"}, {"dry-run", "just-a-name"}} {
		if _, err := parse(bad[0], bad[1]); err == nil || !strings.Contains(err.Error(), "RUNNERHUB_INFRA_RETRY") {
			t.Errorf("%v: %v", bad, err)
		}
	}
}

func TestRetryRecordsExpireBeforeWorkers(t *testing.T) {
	if retention >= store.MinHistoryRetention || lossWindow >= store.MinHistoryRetention {
		t.Fatal("workers may be deleted while retries still read them")
	}
}

// A host only sleeps without workers, so its silence loses no job: not while it
// sleeps, not while it wakes, and not once it is back.
func TestSleepingHostIsNotLost(t *testing.T) {
	r := newRig(t)
	r.edit(func(w *core.Worker) { w.State, w.CompletedAt, w.AgentHeardAt = core.WorkerDeleted, r.now, r.now })
	host := core.Host{ID: "h", Name: "h", State: core.HostOffline, LastSeenAt: r.t0, Sleep: &core.SleepRequest{RequestedAt: r.t0, AcceptedAt: r.t0}}
	scan := func(step string) {
		t.Helper()
		r.must(r.db.UpsertHost(t.Context(), host))
		r.tick(5 * time.Minute)
		if got := r.records(store.InfraRetryLoss); len(got) != 0 {
			t.Fatalf("%s: records %+v", step, got)
		}
	}
	scan("asleep")
	host.WakeAttempt = &core.WakeAttempt{RequestedAt: r.now, SentAt: r.now, Deadline: r.now.Add(10 * time.Minute)}
	scan("waking")
	host.WakeAttempt, host.Sleep, host.State, host.LastSeenAt = nil, nil, core.HostOnline, r.now
	scan("awake")

	// The job that woke it is lost if the host then really goes away.
	started := r.now
	r.must(r.db.UpsertWorker(t.Context(), core.Worker{ID: "w2", HostID: "h", RunnerName: "runner-2", State: core.WorkerBusy,
		Repository: "o/r", WorkflowRunID: 7, CreatedAt: started, StartedAt: started, UpdatedAt: started}))
	r.setHost(core.HostOffline, started)
	r.tick(5 * time.Minute)
	if got := r.records(store.InfraRetryLoss); len(got) != 1 || got[0].WorkerID != "w2" {
		t.Fatalf("records %+v, want the loss of w2", got)
	}
}
