package stuckjobs

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/githubrunner"
	"github.com/eutelic/runnerhub/internal/store"
	"github.com/eutelic/runnerhub/internal/store/storetest"
)

const plainWorkflow = "on: push\njobs:\n  build:\n    runs-on: linux-small\n    steps:\n      - run: make\n"

type apiJob struct {
	ID         int64            `json:"id"`
	Name       string           `json:"name"`
	Status     string           `json:"status"`
	Conclusion string           `json:"conclusion,omitempty"`
	RunnerName string           `json:"runner_name,omitempty"`
	Labels     []string         `json:"labels"`
	CreatedAt  time.Time        `json:"created_at"`
	Steps      []map[string]any `json:"steps,omitempty"`
}

// fakeAPI is a GitHub API server with one run of o/r. Every POST is recorded.
type fakeAPI struct {
	mu         sync.Mutex
	t          *testing.T
	status     string
	conclusion string
	event      string
	path       string
	attempt    int
	jobs       map[int][]apiJob // by attempt
	workflow   string
	posts      []string
	requests   int // all requests, including the scan's own
	fileStatus int // non-zero: fail reads of the workflow file
	fileBody   string
	onCancel   func(http.ResponseWriter) // nil: accept and cancel the run
	onRerun    func(http.ResponseWriter) // nil: accept and start a new attempt
	getStatus  int                       // non-zero: fail reads of the run
	onGetRun   func()                    // runs before each read of the run
}

func reply(code int, headers ...string) func(http.ResponseWriter) {
	return func(w http.ResponseWriter) {
		for i := 0; i+1 < len(headers); i += 2 {
			w.Header().Set(headers[i], headers[i+1])
		}
		w.WriteHeader(code)
		fmt.Fprint(w, `{"message":"from 10.9.8.7 at /run/private"}`)
	}
}

func dropConnection(http.ResponseWriter) { panic(http.ErrAbortHandler) }

func (g *fakeAPI) cancelJobs() {
	g.status, g.conclusion = "completed", "cancelled"
	for i := range g.jobs[g.attempt] {
		if j := &g.jobs[g.attempt][i]; j.Status != "completed" {
			j.Status, j.Conclusion = "completed", "cancelled"
		}
	}
}

// RoundTrip waits for the handler, so that tests can use g's fields between
// requests even when the handler dropped the connection.
func (g *fakeAPI) RoundTrip(r *http.Request) (*http.Response, error) {
	resp, err := http.DefaultTransport.RoundTrip(r)
	g.mu.Lock()
	defer g.mu.Unlock()
	return resp, err
}

func (g *fakeAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	defer g.mu.Unlock()
	const run = "/repos/o/r/actions/runs/7"
	g.requests++
	if r.Method == http.MethodPost {
		g.posts = append(g.posts, strings.TrimPrefix(r.URL.Path, run+"/"))
		if r.Header.Get("Authorization") != "Bearer write" {
			g.t.Errorf("%s used the wrong token", r.URL.Path)
		}
	}
	runJSON := map[string]any{"id": 7, "run_attempt": g.attempt, "status": g.status, "conclusion": g.conclusion,
		"event": g.event, "path": g.path, "head_sha": "abc", "created_at": t0.Add(-time.Hour)}
	var attempt int
	switch _, _ = fmt.Sscanf(r.URL.Path, run+"/attempts/%d/jobs", &attempt); {
	case r.Method == http.MethodPost && r.URL.Path == run+"/cancel":
		if g.onCancel != nil {
			g.onCancel(w)
			return
		}
		g.cancelJobs()
		w.WriteHeader(http.StatusAccepted)
	case r.Method == http.MethodPost && r.URL.Path == run+"/rerun":
		if g.onRerun != nil {
			g.onRerun(w)
			return
		}
		g.newAttempt()
		w.WriteHeader(http.StatusCreated)
	case r.Method != http.MethodGet:
		g.t.Errorf("unexpected %s %s", r.Method, r.URL)
	case g.getStatus != 0 && strings.HasPrefix(r.URL.Path, run):
		w.WriteHeader(g.getStatus)
	case r.URL.Path == run:
		if g.onGetRun != nil {
			g.onGetRun()
			runJSON["status"] = g.status
		}
		_ = json.NewEncoder(w).Encode(runJSON)
	case attempt > 0:
		jobs, ok := g.jobs[attempt]
		if !ok {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"total_count": len(jobs), "jobs": jobs})
	case r.URL.Path == "/repos/o/r/actions/runs":
		runs := []any{}
		if r.URL.Query().Get("status") == g.status {
			runs = append(runs, runJSON)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"workflow_runs": runs})
	case g.fileStatus != 0 && strings.HasPrefix(r.URL.Path, "/repos/o/r/contents/"):
		w.WriteHeader(g.fileStatus)
		fmt.Fprint(w, g.fileBody)
	case r.URL.Path == "/repos/o/r/contents/.github/workflows/ci.yml" && r.URL.Query().Get("ref") == "abc" && g.workflow != "":
		_ = json.NewEncoder(w).Encode(map[string]any{"type": "file", "sha": "s", "encoding": "base64",
			"content": base64.StdEncoding.EncodeToString([]byte(g.workflow))})
	default:
		http.NotFound(w, r)
	}
}

func (g *fakeAPI) newAttempt() {
	g.attempt++
	g.status, g.conclusion = "queued", ""
	g.jobs[g.attempt] = []apiJob{stuckJob(int64(g.attempt * 100))}
}

func stuckJob(id int64) apiJob {
	return apiJob{ID: id, Name: "build", Status: "queued", Labels: []string{"linux-small"}, CreatedAt: t0.Add(-10 * time.Minute)}
}

type fakeTokens struct {
	writeErr error
	minted   int
}

func (*fakeTokens) Token(context.Context, core.GitHubScope) (string, error) { return "read", nil }
func (f *fakeTokens) ActionsWriteToken(context.Context, core.GitHubScope) (string, error) {
	f.minted++
	return "write", f.writeErr
}

type fakeListeners struct {
	status ListenerStatus
	wait   string
}

func (f *fakeListeners) StuckJobListener(string) ListenerStatus { return f.status }
func (f *fakeListeners) StuckJobWaitReason(core.RunnerPool, []core.RunnerPool, []core.Host, []core.Worker, time.Time) string {
	return f.wait
}

type retryRig struct {
	*testing.T
	w         *Watchdog
	st        *fakeStore
	db        *store.SQLite
	dbPath    string
	gh        *fakeAPI
	tokens    *fakeTokens
	listeners *fakeListeners
	backend   *githubrunner.HTTPBackend
	now       time.Time
	// frozen stops tick from keeping the listener and host reports current.
	frozen bool
}

type tokenRef struct{ *fakeTokens }

func newRig(t *testing.T) *retryRig {
	t.Helper()
	r := &retryRig{T: t, now: t0, dbPath: filepath.Join(t.TempDir(), "db"),
		st: &fakeStore{pools: []core.RunnerPool{testPool()}, hosts: []core.Host{testHost()}},
		gh: &fakeAPI{t: t, status: "queued", event: "push", path: ".github/workflows/ci.yml", attempt: 1,
			jobs: map[int][]apiJob{1: {stuckJob(1)}}, workflow: plainWorkflow},
		tokens:    &fakeTokens{},
		listeners: &fakeListeners{wait: "none", status: ListenerStatus{State: "ready", UpdatedAt: t0, ReadySince: t0.Add(-time.Hour)}},
	}
	srv := httptest.NewServer(r.gh)
	t.Cleanup(srv.Close)
	var err error
	if r.backend, err = githubrunner.NewHTTPBackendWithBaseURL(&http.Client{Transport: r.gh, Timeout: 30 * time.Second}, tokenRef{r.tokens}, srv.URL); err != nil {
		t.Fatal(err)
	}
	r.restart()
	t.Cleanup(func() { _ = r.db.Close() })
	return r
}

// restart replaces the process: only the database survives.
func (r *retryRig) restart() {
	r.Helper()
	if r.db != nil {
		_ = r.db.Close()
	}
	var err error
	if r.db, err = store.OpenSQLite(r.dbPath); err != nil {
		r.Fatal(err)
	}
	r.w = &Watchdog{Store: r.st, GitHub: r.backend, Now: func() time.Time { return r.now },
		Retry: &Retry{GitHub: r.backend, Actions: r.db, Listeners: r.listeners, Repositories: map[string]bool{"o/r": true}, RetriesPerRun: 1}}
}

// tick advances the clock and scans once.
func (r *retryRig) tick(d time.Duration) error {
	r.now = r.now.Add(d)
	if !r.frozen {
		r.listeners.status.UpdatedAt = r.now
		r.st.hosts[0].LastSeenAt = r.now
	}
	_, err := r.w.Once(context.Background())
	return err
}

func (r *retryRig) mustTick(d time.Duration) {
	r.Helper()
	if err := r.tick(d); err != nil {
		r.Fatal(err)
	}
}

func (r *retryRig) actions(kind string) []store.StuckJobAction {
	r.Helper()
	all, err := r.db.ListStuckJobActions(context.Background())
	if err != nil {
		r.Fatal(err)
	}
	var out []store.StuckJobAction
	for _, a := range all {
		if a.Kind == kind {
			out = append(out, a)
		}
	}
	return out
}

func (r *retryRig) wantState(kind, state string) store.StuckJobAction {
	r.Helper()
	got := r.actions(kind)
	if len(got) == 0 || got[len(got)-1].State != state {
		r.Fatalf("want last %s action %s, got %+v; audit %+v", kind, state, got, r.st.audit)
	}
	return got[len(got)-1]
}

// wantPrivate checks that GitHub's raw answers stay out of the audit log and
// the saved actions, which viewers can read.
func (r *retryRig) wantPrivate() {
	r.Helper()
	text := fmt.Sprintf("%+v %+v", r.st.audit, r.actions(store.StuckJobRerun))
	for _, private := range []string{"10.9.8.7", "/run/private", "127.0.0.1", "http://"} {
		if strings.Contains(text, private) {
			r.Errorf("%q leaked: %s", private, text)
		}
	}
}

func (r *retryRig) wantPosts(want ...string) {
	r.Helper()
	if fmt.Sprint(r.gh.posts) != fmt.Sprint(want) {
		r.Fatalf("GitHub writes = %v, want %v; audit %+v", r.gh.posts, want, r.st.audit)
	}
}

func (r *retryRig) wantReason(text string) {
	r.Helper()
	for _, e := range r.st.audit {
		if strings.Contains(e.SafeDetail, text) {
			return
		}
	}
	r.Fatalf("no audit event mentions %q: %+v", text, r.st.audit)
}

// refreshed takes the rig to the point where a new listener session is
// confirmed to have not helped, one tick before the run would be cancelled.
func (r *retryRig) refreshed() {
	r.Helper()
	r.mustTick(0)
	r.wantState(store.StuckJobRefresh, statePending)
	r.listeners.status.ReadySince = r.now.Add(20 * time.Second)
	r.now = r.now.Add(9 * time.Minute)
}

func TestRetryRefreshesSessionBeforeTouchingTheRun(t *testing.T) {
	r := newRig(t)
	r.mustTick(0)
	a := r.wantState(store.StuckJobRefresh, statePending)
	if a.PoolID != "p1" || a.RunID != 7 || a.JobID != 1 {
		t.Fatalf("wrong target: %+v", a)
	}
	// The new session delivers the job: nothing else happens.
	r.gh.jobs[1][0].Status, r.gh.jobs[1][0].RunnerName, r.gh.status = "in_progress", "runner", "in_progress"
	r.mustTick(2 * time.Minute)
	r.wantState(store.StuckJobRefresh, stateHelped)
	r.wantPosts()
}

func TestRetryCancelsAndRerunsAsLastResort(t *testing.T) {
	r := newRig(t)
	r.refreshed()
	r.wantPosts()
	r.mustTick(2 * time.Minute)
	r.wantState(store.StuckJobRefresh, stateUnhelpful)
	r.wantState(store.StuckJobRerun, stateCancelled)
	r.wantPosts("cancel")
	r.mustTick(2 * time.Minute)
	r.wantState(store.StuckJobRerun, statePending)
	r.wantPosts("cancel", "rerun")
	r.gh.jobs[2][0].Status, r.gh.jobs[2][0].RunnerName, r.gh.status = "in_progress", "runner", "in_progress"
	r.mustTick(2 * time.Minute)
	r.wantState(store.StuckJobRerun, stateHelped)
	r.wantPosts("cancel", "rerun")
}

func TestRetryLeavesRunsAloneWithoutAllowlist(t *testing.T) {
	r := newRig(t)
	r.w.Retry.Repositories = nil
	r.refreshed()
	for range 20 {
		r.mustTick(2 * time.Minute)
	}
	r.wantPosts()
	r.wantReason("not in RUNNERHUB_STUCK_JOB_RETRY_REPOSITORIES")
	if n := len(r.actions(store.StuckJobRefresh)); n != 1 {
		t.Fatalf("%d refreshes for one job, want 1", n)
	}
}

// Rules that apply to every action: neither a refresh nor a run retry happens.
func TestRetryNeverActs(t *testing.T) {
	cases := map[string]func(*retryRig){
		"pool at its limit": func(r *retryRig) {
			// The idle worker makes the job count as stuck; the pool is still full.
			r.st.pools[0].MaxConcurrency, r.st.workers = 1, []core.Worker{idleWorker()}
		},
		"host full":            func(r *retryRig) { r.st.hosts[0].Capacity.CPUMillis = 500 },
		"ordinary queueing":    func(r *retryRig) { r.listeners.wait = "higher_priority_reservation" },
		"maintenance":          func(r *retryRig) { r.st.paused = true },
		"host draining":        func(r *retryRig) { r.st.hosts[0].State = core.HostDraining },
		"host heartbeat stale": func(r *retryRig) { r.frozen, r.st.hosts[0].LastSeenAt = true, r.now.Add(-time.Hour) },
		"listener stale":       func(r *retryRig) { r.frozen, r.listeners.status.UpdatedAt = true, r.now.Add(-2*time.Minute) },
		"listener unknown":     func(r *retryRig) { r.frozen, r.listeners.status = true, ListenerStatus{} },
		"listener backing off": func(r *retryRig) {
			r.listeners.status.State = "backing_off"
			r.listeners.status.ReadySince = time.Time{}
		},
		"listener just started": func(r *retryRig) { r.listeners.status.ReadySince = r.now.Add(-time.Minute) },
		"GitHub unreadable":     func(r *retryRig) { r.gh.getStatus = http.StatusBadGateway },
		"two pools match": func(r *retryRig) {
			p := testPool()
			p.ID = "p2"
			r.st.pools = append(r.st.pools, p)
		},
		"label not registered": func(r *retryRig) { r.st.pools[0].Labels = []string{"other"} },
		"worker starting": func(r *retryRig) {
			r.st.workers = []core.Worker{{ID: "w", PoolID: "p1", State: core.WorkerStarting, CreatedAt: r.now}}
		},
		"job assigned a runner": func(r *retryRig) { r.gh.jobs[1][0].RunnerName = "runner" },
		"job started":           func(r *retryRig) { r.gh.jobs[1][0].Status, r.gh.status = "in_progress", "in_progress" },
	}
	for name, setup := range cases {
		t.Run(name, func(t *testing.T) {
			r := newRig(t)
			setup(r)
			_ = r.tick(0)
			_ = r.tick(time.Second)
			r.wantPosts()
			if got := append(r.actions(store.StuckJobRefresh), r.actions(store.StuckJobRerun)...); len(got) != 0 {
				t.Fatalf("acted: %+v", got)
			}
		})
	}
}

// Rules that forbid cancelling the run after a refresh did not help.
func TestRetryNeverCancels(t *testing.T) {
	addJob := func(j apiJob) func(*retryRig) {
		return func(r *retryRig) { r.gh.jobs[1] = append(r.gh.jobs[1], j) }
	}
	workflow := func(s string) func(*retryRig) { return func(r *retryRig) { r.gh.workflow = s } }
	cases := map[string]struct {
		setup  func(*retryRig)
		reason string
	}{
		"other job running":   {addJob(apiJob{ID: 2, Status: "in_progress"}), "already started or finished"},
		"other job succeeded": {addJob(apiJob{ID: 2, Status: "completed", Conclusion: "success"}), "already started or finished"},
		"other job cancelled midway": {addJob(apiJob{ID: 2, Status: "completed", Conclusion: "cancelled", RunnerName: "x"}),
			"already started or finished"},
		"other job on a runner":  {addJob(apiJob{ID: 2, Status: "queued", RunnerName: "x"}), "already started or finished"},
		"other job needs review": {addJob(apiJob{ID: 2, Status: "waiting"}), "waiting for an approval"},
		"other job pending":      {addJob(apiJob{ID: 2, Status: "pending"}), "waiting for an approval"},
		"other job elsewhere":    {addJob(apiJob{ID: 2, Status: "queued", Labels: []string{"ubuntu-latest"}, CreatedAt: t0.Add(-time.Hour)}), "waiting normally"},
		"run in progress":        {func(r *retryRig) { r.gh.status = "in_progress" }, "not simply queued"},
		"pull request":           {func(r *retryRig) { r.gh.event = "pull_request" }, "cannot verify the workflow"},
		"dynamic workflow":       {func(r *retryRig) { r.gh.path = "dynamic/pages" }, "workflow file is unknown"},
		"workflow unreadable":    {workflow(""), "has no workflow file"},
		"workflow invalid":       {workflow("jobs: ["), "could not parse"},
		"environment":            {workflow(strings.Replace(plainWorkflow, "    steps", "    environment: production\n    steps", 1)), "deploys to an environment"},
		"concurrency":            {workflow("concurrency: main\n" + plainWorkflow), "concurrency group"},
		"job concurrency":        {workflow(strings.Replace(plainWorkflow, "    steps", "    concurrency: main\n    steps", 1)), "concurrency group"},
		"reusable workflow":      {workflow(plainWorkflow + "  other:\n    uses: o/x/.github/workflows/a.yml@main\n"), "calls another workflow"},
		"runner group":           {workflow(strings.Replace(plainWorkflow, "runs-on: linux-small", "runs-on:\n      group: big", 1)), "by group or expression"},
		"runner expression":      {workflow(strings.Replace(plainWorkflow, "linux-small", "${{ fromJSON(vars.X) }}", 1)), "by group or expression"},
		"not allowlisted":        {func(r *retryRig) { r.w.Retry.Repositories = map[string]bool{"o/other": true} }, "not in RUNNERHUB_STUCK_JOB_RETRY_REPOSITORIES"},
		"wait reason appeared":   {func(r *retryRig) { r.listeners.wait = "pool_concurrency" }, "ordinary wait"},
		"token error":            {func(r *retryRig) { r.tokens.writeErr = errors.New("boom") }, "could not get a GitHub token"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			r := newRig(t)
			r.refreshed()
			tc.setup(r)
			_ = r.tick(2 * time.Minute)
			_ = r.tick(time.Second)
			r.wantState(store.StuckJobRefresh, stateUnhelpful)
			r.wantPosts()
			r.wantReason(tc.reason)
		})
	}
}

func TestRetryAllowsSkippedJobs(t *testing.T) {
	r := newRig(t)
	r.gh.jobs[1] = append(r.gh.jobs[1], apiJob{ID: 2, Status: "completed", Conclusion: "skipped"})
	r.refreshed()
	r.mustTick(2 * time.Minute)
	r.wantPosts("cancel")
}

func TestRetryNeedsAConfirmedNewSession(t *testing.T) {
	r := newRig(t)
	r.mustTick(0) // The listener keeps its old session, as an older version would.
	r.mustTick(31 * time.Minute)
	r.wantState(store.StuckJobRefresh, stateUnconfirmed)
	r.mustTick(2 * time.Hour)
	r.wantPosts()
	r.wantReason("without a confirmed new session")
}

func TestRetryDoesNotRerunWhenAJobStartedBeforeTheCancellation(t *testing.T) {
	r := newRig(t)
	r.gh.onCancel = func(w http.ResponseWriter) {
		// A runner took the job after RunnerHub's last check.
		r.gh.jobs[1][0].RunnerName = "runner"
		r.gh.cancelJobs()
		w.WriteHeader(http.StatusAccepted)
	}
	r.refreshed()
	r.mustTick(2 * time.Minute)
	r.mustTick(2 * time.Minute)
	r.wantState(store.StuckJobRerun, stateStopped)
	r.wantPosts("cancel")
	r.wantReason("may have started before the cancellation")
}

func TestRetryStopsWhenTheRunChangesAfterCancelling(t *testing.T) {
	cases := map[string]struct {
		change func(*retryRig)
		state  string
	}{
		"re-run by someone else": {func(r *retryRig) { r.gh.newAttempt() }, stateSuperseded},
		"finished anyway":        {func(r *retryRig) { r.gh.conclusion = "success" }, stateSuperseded},
		"no jobs listed":         {func(r *retryRig) { r.gh.jobs[1] = nil }, stateStopped},
		"removed from allowlist": {func(r *retryRig) { r.w.Retry.Repositories = nil }, stateStopped},
		"never stopped": {func(r *retryRig) {
			r.gh.status = "in_progress"
			r.now = r.now.Add(cancelTimeout)
		}, stateStopped},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			r := newRig(t)
			r.refreshed()
			r.mustTick(2 * time.Minute)
			tc.change(r)
			r.mustTick(2 * time.Minute)
			r.wantState(store.StuckJobRerun, tc.state)
			r.wantPosts("cancel")
		})
	}
}

func TestRetryCancelResponses(t *testing.T) {
	cases := map[string]struct {
		respond func(http.ResponseWriter)
		state   string
		paused  bool
	}{
		"403":            {reply(403), stateRejected, false},
		"404":            {reply(404), stateRejected, false},
		"409":            {reply(409), stateRejected, false},
		"429":            {reply(429, "Retry-After", "600"), stateRejected, true},
		"403 rate limit": {reply(403, "Retry-After", "600"), stateRejected, true},
		"500":            {reply(500), stateUnknown, false},
		"unexpected 200": {reply(200), stateUnknown, false},
		"lost response":  {dropConnection, stateUnknown, false},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			r := newRig(t)
			r.gh.onCancel = tc.respond
			r.refreshed()
			// The rate-limit retry time comes from the real clock, so only
			// check that one was set.
			err := r.tick(2 * time.Minute)
			if (err != nil) != tc.paused || r.w.pausedUntil.IsZero() == tc.paused {
				t.Fatalf("err=%v pausedUntil=%v, want paused=%v", err, r.w.pausedUntil, tc.paused)
			}
			r.wantState(store.StuckJobRerun, tc.state)
			r.w.pausedUntil = time.Time{}
			for range 5 {
				r.mustTick(30 * time.Minute)
			}
			r.wantPosts("cancel") // Never repeated.
			r.wantPrivate()
		})
	}
}

func TestRetryRerunResponses(t *testing.T) {
	cases := map[string]struct {
		respond func(*retryRig) func(http.ResponseWriter)
		state   string
		posts   []string
	}{
		"403": {func(*retryRig) func(http.ResponseWriter) { return reply(403) }, stateStopped, []string{"cancel", "rerun"}},
		"500": {func(*retryRig) func(http.ResponseWriter) { return reply(500) }, stateUnknown, []string{"cancel", "rerun"}},
		"lost response, not performed": {func(*retryRig) func(http.ResponseWriter) { return dropConnection }, stateUnknown,
			[]string{"cancel", "rerun"}},
		"lost response, performed": {func(r *retryRig) func(http.ResponseWriter) {
			return func(w http.ResponseWriter) { r.gh.newAttempt(); dropConnection(w) }
		}, statePending, []string{"cancel", "rerun"}},
		"429 is a refusal and may be sent again": {func(r *retryRig) func(http.ResponseWriter) {
			return func(w http.ResponseWriter) { r.gh.onRerun = nil; reply(429, "Retry-After", "60")(w) }
		}, statePending, []string{"cancel", "rerun", "rerun"}},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			r := newRig(t)
			r.gh.onRerun = tc.respond(r)
			r.refreshed()
			r.mustTick(2 * time.Minute)
			_ = r.tick(2 * time.Minute)
			r.w.pausedUntil = time.Time{}
			r.mustTick(2 * time.Minute)
			if tc.state == stateUnknown {
				r.mustTick(rerunGrace)
			}
			r.wantState(store.StuckJobRerun, tc.state)
			r.wantPosts(tc.posts...)
			r.wantPrivate()
		})
	}
}

const notAccessible = `{"message":"Resource not accessible by integration"}`

// permissionError returns GitHub's real error for a missing App permission,
// whose type is private to githubrunner.
func permissionError(t *testing.T) error {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		fmt.Fprint(w, notAccessible)
	}))
	defer srv.Close()
	denied, err := githubrunner.NewHTTPBackendWithBaseURL(srv.Client(), tokenRef{&fakeTokens{}}, srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	return denied.CancelWorkflowRun(context.Background(), repoScope("o/r"), 7)
}

func TestRetryReportsMissingPermission(t *testing.T) {
	r := newRig(t)
	r.refreshed()
	r.tokens.writeErr = permissionError(t)
	r.mustTick(2 * time.Minute)
	r.wantPosts()
	r.wantReason("optional Actions: write permission")
	if len(r.actions(store.StuckJobRerun)) != 0 {
		t.Fatal("a missing permission used up the run's retry")
	}
}

func TestRetryLimitsSurviveRestart(t *testing.T) {
	r := newRig(t)
	r.refreshed()
	r.mustTick(2 * time.Minute)
	r.restart()
	r.mustTick(2 * time.Minute) // Finishes what the previous process began.
	r.wantPosts("cancel", "rerun")
	r.restart()
	// The second attempt is stuck too, but the run has used its one retry.
	for range 20 {
		r.listeners.status.ReadySince = r.now.Add(-settleTime)
		r.mustTick(10 * time.Minute)
	}
	r.wantPosts("cancel", "rerun")
	r.wantReason("already had its automatic retries")
}

func TestRetryDoesNotRepeatInterruptedRequests(t *testing.T) {
	for state, posts := range map[string]string{stateCancelling: "[cancel]", stateRerunning: "[cancel rerun]"} {
		t.Run(state, func(t *testing.T) {
			r := newRig(t)
			r.refreshed()
			r.mustTick(2 * time.Minute)
			if state == stateRerunning {
				r.gh.onRerun = reply(500)
				r.mustTick(2 * time.Minute)
			}
			// The process died after sending, before recording the answer.
			a := r.actions(store.StuckJobRerun)[0]
			a.State = state
			if err := r.db.UpdateStuckJobAction(context.Background(), a); err != nil {
				t.Fatal(err)
			}
			r.restart()
			r.mustTick(rerunGrace + time.Minute)
			r.mustTick(time.Hour)
			r.wantState(store.StuckJobRerun, stateUnknown)
			if fmt.Sprint(r.gh.posts) != posts {
				t.Fatalf("GitHub writes = %v, want %s", r.gh.posts, posts)
			}
		})
	}
}

func (r *retryRig) seed(kind, state, repo string, runID int64, at time.Time) {
	r.Helper()
	a := store.StuckJobAction{ID: fmt.Sprintf("%s/%s/%d/%d", kind, repo, runID, at.UnixNano()), Kind: kind, State: state, Repo: repo,
		PoolID: "seed", RunID: runID, Attempt: 1, JobID: runID, CreatedAt: at, UpdatedAt: at}
	if ok, err := r.db.ClaimStuckJobAction(context.Background(), a); err != nil || !ok {
		r.Fatalf("seed: %v %v", ok, err)
	}
}

func TestRetryCaps(t *testing.T) {
	cases := map[string]struct {
		seed   func(*retryRig)
		reason string
	}{
		"fleet hourly": {func(r *retryRig) {
			for i := range int64(3) { // The rig's own refresh is the fourth.
				r.seed(store.StuckJobRerun, stateHelped, "o/other", 100+i, r.now)
			}
		}, "fleet-wide hourly limit"},
		"repository hourly": {func(r *retryRig) {
			r.seed(store.StuckJobRerun, stateHelped, "o/r", 101, r.now.Add(-40*time.Minute))
			r.seed(store.StuckJobRerun, stateHelped, "o/r", 102, r.now.Add(-30*time.Minute))
		}, "hourly limit for this repository"},
		"repository cooldown": {func(r *retryRig) {
			r.seed(store.StuckJobRerun, stateHelped, "o/r", 101, r.now)
		}, "retried recently"},
		"run already retried": {func(r *retryRig) {
			r.seed(store.StuckJobRerun, stateHelped, "o/r", 7, r.now.Add(-24*time.Hour))
		}, "already had its automatic retries"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			r := newRig(t)
			r.refreshed()
			tc.seed(r)
			r.restart()
			r.mustTick(2 * time.Minute)
			r.wantPosts()
			r.wantReason(tc.reason)
		})
	}
	t.Run("attempt started by someone else", func(t *testing.T) {
		r := newRig(t)
		r.gh.newAttempt()
		r.refreshed()
		r.mustTick(2 * time.Minute)
		r.wantPosts()
		r.wantReason("already re-run by someone else")
	})
	t.Run("pool refresh cooldown", func(t *testing.T) {
		r := newRig(t)
		a := store.StuckJobAction{ID: "refresh/p1/1", Kind: store.StuckJobRefresh, State: stateHelped, PoolID: "p1", JobID: 99,
			CreatedAt: t0.Add(-30 * time.Minute), UpdatedAt: t0.Add(-30 * time.Minute)}
		if _, err := r.db.ClaimStuckJobAction(context.Background(), a); err != nil {
			t.Fatal(err)
		}
		r.mustTick(0)
		r.wantReason("refreshed less than an hour ago")
		r.mustTick(31 * time.Minute)
		r.wantState(store.StuckJobRefresh, statePending)
	})
}

func TestRetryBreaker(t *testing.T) {
	t.Run("many stuck jobs", func(t *testing.T) {
		r := newRig(t)
		for i := range int64(4) {
			r.gh.jobs[1] = append(r.gh.jobs[1], stuckJob(10+i))
		}
		r.mustTick(0)
		r.wantState(store.StuckJobBreaker, stateOpen)
		// It stays open across a restart even though fewer jobs are stuck.
		r.gh.jobs[1] = r.gh.jobs[1][:1]
		r.restart()
		r.mustTick(time.Hour)
		if len(r.actions(store.StuckJobRefresh)) != 0 {
			t.Fatal("acted while the breaker was open")
		}
		r.wantReason("circuit breaker is open")
		r.mustTick(breakerHold)
		r.wantState(store.StuckJobRefresh, statePending)
	})
	t.Run("actions do not help", func(t *testing.T) {
		r := newRig(t)
		for i, state := range []string{stateUnhelpful, stateUnknown, stateUnconfirmed} {
			r.seed(store.StuckJobRerun, state, "o/other", int64(100+i), r.now.Add(time.Duration(i-5)*time.Hour))
		}
		r.mustTick(0)
		r.wantState(store.StuckJobBreaker, stateOpen)
		r.mustTick(breakerHold + time.Minute) // Old failures do not reopen it.
		if len(r.actions(store.StuckJobBreaker)) != 1 {
			t.Fatal("breaker reopened for old failures")
		}
		r.wantState(store.StuckJobRefresh, statePending)
	})
	t.Run("failures past the retention do not count", func(t *testing.T) {
		r := newRig(t) // It never listened for long, so nothing was dropped.
		for i, age := range []time.Duration{41 * 24 * time.Hour, 40 * 24 * time.Hour, time.Hour} {
			r.seed(store.StuckJobRerun, stateUnhelpful, "o/other", int64(100+i), r.now.Add(-age))
		}
		r.mustTick(0)
		if got := r.actions(store.StuckJobBreaker); len(got) != 0 {
			t.Fatalf("old failures opened the breaker: %+v", got)
		}
		r.wantState(store.StuckJobRefresh, statePending)
	})
	t.Run("a success resets the count", func(t *testing.T) {
		r := newRig(t)
		for i, state := range []string{stateUnhelpful, stateHelped, stateUnhelpful, stateSuperseded, stateUnhelpful} {
			r.seed(store.StuckJobRerun, state, "o/other", int64(100+i), r.now.Add(time.Duration(i-9)*time.Hour))
		}
		r.mustTick(0)
		r.wantState(store.StuckJobRefresh, statePending)
	})
}

// Records from a time when the clock was a year ahead count as written when it
// was corrected, so they don't block new actions for a year.
func TestRetryFutureRecordsBlockOnlyForAWhile(t *testing.T) {
	for name, tc := range map[string]struct {
		kind, state, pool string
		reason            string
		wait              time.Duration
	}{
		"rerun":   {store.StuckJobRerun, stateHelped, "seed", "retried recently", rerunCooldown},
		"breaker": {store.StuckJobBreaker, stateOpen, "", "circuit breaker is open", breakerHold},
		"refresh": {store.StuckJobRefresh, stateHelped, "p1", "refreshed less than an hour ago", refreshCooldown},
	} {
		for _, over := range []bool{false, true} {
			t.Run(fmt.Sprint(name, " over=", over), func(t *testing.T) {
				r := newRig(t)
				if tc.kind == store.StuckJobRerun {
					r.refreshed()
				}
				at := r.now.AddDate(1, 0, 0)
				a := store.StuckJobAction{ID: "future", Kind: tc.kind, State: tc.state, Repo: "o/r", PoolID: tc.pool, RunID: 101, Attempt: 1, JobID: 101, CreatedAt: at, UpdatedAt: at}
				if tc.kind == store.StuckJobBreaker {
					a.ExpiresAt = at.Add(breakerHold)
				}
				if ok, err := r.db.ClaimStuckJobAction(t.Context(), a); err != nil || !ok {
					t.Fatal(ok, err)
				}
				listened := tc.wait - time.Minute
				if over {
					listened = tc.wait + time.Minute
				}
				const step = 2 * time.Minute
				storetest.Listened(t, r.db, r.now.Add(step), listened)
				r.mustTick(step)
				if acted := len(r.gh.posts) > 0 || len(r.actions(store.StuckJobRefresh)) > 1 || (tc.kind == store.StuckJobBreaker && len(r.actions(store.StuckJobRefresh)) > 0); acted != over {
					t.Fatalf("acted=%v; audit %+v", acted, r.st.audit)
				}
				if !over {
					r.wantReason(tc.reason)
				}
			})
		}
	}
}

// The clock was 10 hours ahead when the breaker opened. It doesn't hold a second
// time when the real time gets there, also not after a restart.
func TestRetryFutureBreakerHoldsOnce(t *testing.T) {
	r := newRig(t)
	at := r.now.Add(10 * time.Hour)
	a := store.StuckJobAction{ID: "future", Kind: store.StuckJobBreaker, State: stateOpen, CreatedAt: at, UpdatedAt: at, ExpiresAt: at.Add(breakerHold)}
	if ok, err := r.db.ClaimStuckJobAction(t.Context(), a); err != nil || !ok {
		t.Fatal(ok, err)
	}
	const step = 4 * time.Minute
	r.mustTick(0)
	for r.now.Before(t0.Add(17 * time.Hour)) {
		r.restart()
		if err := r.db.NoteListening(t.Context(), r.now.Add(step)); err != nil {
			t.Fatal(err)
		}
		r.st.audit = nil
		r.mustTick(step)
		open := false
		for _, e := range r.st.audit {
			open = open || strings.Contains(e.SafeDetail, "circuit breaker is open")
		}
		if passed := r.now.Sub(t0); open != (passed < breakerHold) && (passed < breakerHold-step || passed > breakerHold+2*step) {
			t.Fatalf("open = %v after %s; audit %+v", open, passed, r.st.audit)
		}
	}
}

// The clock is set back a year and then right again. The refresh before that is
// still recent, although its date was corrected in between.
func TestRetrySecondClockJumpKeepsLimits(t *testing.T) {
	r := newRig(t)
	a := store.StuckJobAction{ID: "refresh/p1/1", Kind: store.StuckJobRefresh, State: stateHelped, PoolID: "p1", JobID: 99, CreatedAt: t0, UpdatedAt: t0}
	if ok, err := r.db.ClaimStuckJobAction(t.Context(), a); err != nil || !ok {
		t.Fatal(ok, err)
	}
	r.now = t0.AddDate(-1, 0, 0)
	r.mustTick(0)
	r.restart()
	r.now = t0
	r.mustTick(2 * time.Minute)
	r.wantReason("refreshed less than an hour ago")
	if got := r.actions(store.StuckJobRefresh); len(got) != 1 {
		t.Fatalf("refreshed again: %+v", got)
	}
}

func TestRetryDoesNotActWithoutAudit(t *testing.T) {
	r := newRig(t)
	r.refreshed()
	r.st.auditErr = errors.New("disk full")
	if err := r.tick(2 * time.Minute); err == nil {
		t.Fatal("audit failure not surfaced")
	}
	r.wantPosts()
}

func TestRetryGivesUpOnUnreadableRuns(t *testing.T) {
	r := newRig(t)
	r.refreshed()
	r.mustTick(2 * time.Minute)
	r.gh.getStatus = http.StatusForbidden
	if err := r.tick(2 * time.Minute); err == nil {
		t.Fatal("read failure not surfaced")
	}
	_ = r.tick(followUpTimeout)
	r.wantState(store.StuckJobRerun, stateUnknown)
	r.wantPosts("cancel")
}

// The state changes after the scan found the job stuck, but before the action.
func TestRetryRechecksImmediatelyBeforeActing(t *testing.T) {
	changes := map[string]func(*retryRig){
		"maintenance starts": func(r *retryRig) { r.st.paused = true },
		"worker is created": func(r *retryRig) {
			r.st.workers = []core.Worker{{ID: "w", PoolID: "p1", State: core.WorkerRequested, CreatedAt: r.now}}
		},
		"runner is refused": func(r *retryRig) { r.st.workers = []core.Worker{refusedWorker(r.st.pools[0])} },
		"job starts":        func(r *retryRig) { r.gh.jobs[1][0].Status, r.gh.jobs[1][0].RunnerName = "in_progress", "runner" },
		"runner takes job":  func(r *retryRig) { r.gh.jobs[1][0].RunnerName = "runner" },
		"run is cancelled":  func(r *retryRig) { r.gh.cancelJobs() },
		"host disappears":   func(r *retryRig) { r.st.hosts[0].State = core.HostOffline },
		"pool disabled":     func(r *retryRig) { r.st.pools[0].ScaleSetDisabled = true },
		"listener restarts": func(r *retryRig) { r.listeners.status.ReadySince = r.now },
	}
	for name, change := range changes {
		t.Run("refresh/"+name, func(t *testing.T) {
			r := newRig(t)
			r.gh.onGetRun = func() { change(r) }
			r.mustTick(0)
			if got := r.actions(store.StuckJobRefresh); len(got) != 0 {
				t.Fatalf("acted: %+v", got)
			}
		})
		t.Run("cancel/"+name, func(t *testing.T) {
			r := newRig(t)
			r.refreshed()
			reads := 0
			r.gh.onGetRun = func() {
				// The first read precedes the workflow check.
				if reads++; reads == 2 {
					change(r)
				}
			}
			r.mustTick(2 * time.Minute)
			if reads != 2 {
				t.Fatalf("the run was read %d times, want 2", reads)
			}
			r.wantPosts()
		})
	}
}

func TestRetryDoesNotStartAnythingAfterAnIncompleteScan(t *testing.T) {
	r := newRig(t)
	other := testPool()
	other.ID, other.Scope.Repository = "p2", "unreadable"
	r.st.pools = append(r.st.pools, other)
	if err := r.tick(0); err == nil {
		t.Fatal("scan failure not surfaced")
	}
	if len(r.st.audit) == 0 || r.st.audit[0].Result != "detected" {
		t.Fatalf("the readable repository was not reported: %+v", r.st.audit)
	}
	if got := r.actions(store.StuckJobRefresh); len(got) != 0 {
		t.Fatalf("acted on an incomplete scan: %+v", got)
	}
	r.st.pools = r.st.pools[:1]
	r.mustTick(2 * time.Minute)
	r.wantState(store.StuckJobRefresh, statePending)
}

// scanCost is what a scan of one queued run costs before any retry work.
const scanCost = 3

func (r *retryRig) idleCost(ticks int, step time.Duration) int {
	r.Helper()
	before := r.gh.requests + r.tokens.minted
	for range ticks {
		_ = r.tick(step)
	}
	return r.gh.requests + r.tokens.minted - before - ticks*scanCost
}

func TestRetryDoesNotRefetchBlockedRuns(t *testing.T) {
	permanent := map[string]func(*retryRig){
		"environment": func(r *retryRig) {
			r.gh.workflow = strings.Replace(plainWorkflow, "    steps", "    environment: x\n    steps", 1)
		},
		"pull request":     func(r *retryRig) { r.gh.event = "pull_request" },
		"unknown workflow": func(r *retryRig) { r.gh.path = "dynamic/pages" },
		"job finished": func(r *retryRig) {
			r.gh.jobs[1] = append(r.gh.jobs[1], apiJob{ID: 2, Status: "completed", Conclusion: "success"})
		},
	}
	for name, setup := range permanent {
		t.Run(name, func(t *testing.T) {
			r := newRig(t)
			setup(r)
			r.refreshed()
			r.mustTick(2 * time.Minute)
			if cost := r.idleCost(60, 10*time.Minute); cost != 0 {
				t.Fatalf("%d extra requests in 10 hours for a block that cannot change", cost)
			}
			r.wantPosts()
		})
	}
	changeable := map[string]struct {
		block, clear func(*retryRig)
	}{
		"missing Actions: write": {func(r *retryRig) { r.tokens.writeErr = permissionError(r.T) }, func(r *retryRig) { r.tokens.writeErr = nil }},
		"token failure":          {func(r *retryRig) { r.tokens.writeErr = errors.New("boom") }, func(r *retryRig) { r.tokens.writeErr = nil }},
		"missing Contents: read": {func(r *retryRig) { r.gh.fileStatus, r.gh.fileBody = 403, notAccessible }, func(r *retryRig) { r.gh.fileStatus = 0 }},
		"file read fails":        {func(r *retryRig) { r.gh.fileStatus = 502 }, func(r *retryRig) { r.gh.fileStatus = 0 }},
		"run not queued":         {func(r *retryRig) { r.gh.status = "in_progress" }, func(r *retryRig) { r.gh.status = "queued" }},
	}
	for name, tc := range changeable {
		t.Run(name, func(t *testing.T) {
			r := newRig(t)
			tc.block(r)
			r.refreshed()
			r.mustTick(2 * time.Minute)
			if cost := r.idleCost(4, 2*time.Minute); cost != 0 {
				t.Fatalf("%d extra requests in the first 8 minutes", cost)
			}
			if cost := r.idleCost(30, 2*time.Minute); cost == 0 || cost > 30 {
				t.Fatalf("%d extra requests in the next hour, want a few", cost)
			}
			tc.clear(r)
			for range 16 {
				r.mustTick(2 * time.Minute)
			}
			if len(r.gh.posts) == 0 || r.gh.posts[0] != "cancel" {
				t.Fatalf("the block did not expire: %v; %+v", r.gh.posts, r.st.audit)
			}
		})
	}
	t.Run("another run in a repository without the permission", func(t *testing.T) {
		r := newRig(t)
		r.tokens.writeErr = permissionError(t)
		r.refreshed()
		r.mustTick(2 * time.Minute)
		f := Finding{Repo: "o/r", PoolID: "p1", Job: Job{RunID: 8, Attempt: 1, JobID: 80, Labels: []string{"linux-small"}, QueuedAt: t0.Add(-time.Hour)}}
		before := r.gh.requests + r.tokens.minted
		_, reason, err := r.w.considerRerun(context.Background(), f, nil)
		if err != nil || !strings.Contains(reason, "Actions: write") || r.gh.requests+r.tokens.minted != before {
			t.Fatalf("reason=%q err=%v extra=%d", reason, err, r.gh.requests+r.tokens.minted-before)
		}
	})
	t.Run("local waits need no GitHub request", func(t *testing.T) {
		r := newRig(t)
		r.listeners.wait = "pool_concurrency"
		if cost := r.idleCost(10, 2*time.Minute); cost != 0 {
			t.Fatalf("%d extra requests", cost)
		}
	})
	t.Run("a new attempt is checked again", func(t *testing.T) {
		r := newRig(t)
		r.gh.event = "pull_request"
		r.refreshed()
		r.mustTick(2 * time.Minute)
		f := Finding{Repo: "o/r", Job: Job{RunID: 7, Attempt: 1}}
		if r.w.blockedReason(f) == "" {
			t.Fatal("the blocked attempt was forgotten")
		}
		f.Job.Attempt = 2
		if reason := r.w.blockedReason(f); reason != "" {
			t.Fatalf("attempt 2 inherited %q", reason)
		}
	})
}

func TestRetryExplainsUnreadableWorkflow(t *testing.T) {
	cases := map[string]struct {
		status int
		body   string
		want   string
	}{
		"missing permission": {403, notAccessible, "Contents: read permission"},
		"not found":          {404, "", "has no workflow file"},
		"server error":       {502, "", "did not return the workflow file"},
		"other refusal":      {403, `{"message":"IP not allowed"}`, "did not return the workflow file"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			r := newRig(t)
			r.gh.fileStatus, r.gh.fileBody = tc.status, tc.body
			r.refreshed()
			r.mustTick(2 * time.Minute)
			r.wantReason(tc.want)
			for _, e := range r.st.audit {
				if tc.want != "Contents: read permission" && strings.Contains(e.SafeDetail, "Contents: read") {
					t.Fatalf("blamed the permission: %s", e.SafeDetail)
				}
			}
			r.wantPosts()
		})
	}
}

// stopAfterJobs ends the process right after the jobs of a run were read.
type stopAfterJobs struct {
	RunControl
	stop context.CancelFunc
}

func (s stopAfterJobs) ListWorkflowJobsAttempt(ctx context.Context, scope core.GitHubScope, runID int64, attempt int) ([]githubrunner.WorkflowJob, error) {
	jobs, err := s.RunControl.ListWorkflowJobsAttempt(ctx, scope, runID, attempt)
	s.stop()
	return jobs, err
}

// stopAtRerun ends the process just before the re-run request is sent.
type stopAtRerun struct {
	RunControl
	stop context.CancelFunc
}

func (s stopAtRerun) RerunWorkflowRun(ctx context.Context, scope core.GitHubScope, runID int64) error {
	s.stop()
	return s.RunControl.RerunWorkflowRun(ctx, scope, runID)
}

func TestRetryShutdownBeforeRerunLeavesItToTheNextProcess(t *testing.T) {
	for name, wrap := range map[string]func(RunControl, context.CancelFunc) RunControl{
		"after the last read": func(g RunControl, stop context.CancelFunc) RunControl { return stopAfterJobs{g, stop} },
		"while sending":       func(g RunControl, stop context.CancelFunc) RunControl { return stopAtRerun{g, stop} },
	} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t)
			r.refreshed()
			r.mustTick(2 * time.Minute) // Cancels the run.
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			r.w.Retry.GitHub = wrap(r.backend, cancel)
			a := r.wantState(store.StuckJobRerun, stateCancelled)
			_ = r.w.resume(ctx, &a)
			r.wantState(store.StuckJobRerun, stateCancelled)
			r.wantPosts("cancel")
			r.restart()
			r.mustTick(2 * time.Minute)
			r.wantPosts("cancel", "rerun")
		})
	}
}

func TestRetryShutdownDoesNotGiveUpOnAnOldAction(t *testing.T) {
	r := newRig(t)
	r.refreshed()
	r.mustTick(2 * time.Minute)
	r.now = r.now.Add(3 * time.Hour) // RunnerHub was down for a while.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	a := r.wantState(store.StuckJobRerun, stateCancelled)
	_ = r.w.resume(ctx, &a)
	r.wantState(store.StuckJobRerun, stateCancelled)
}

func TestRetryTreatsADeletedRunAsSuperseded(t *testing.T) {
	for name, setup := range map[string]func(*retryRig){
		"re-run outcome unknown": func(r *retryRig) { r.gh.onRerun = dropConnection },
		"re-run accepted":        func(*retryRig) {},
	} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t)
			setup(r)
			r.refreshed()
			r.mustTick(2 * time.Minute)
			r.mustTick(2 * time.Minute)
			r.wantPosts("cancel", "rerun")
			r.gh.getStatus = http.StatusNotFound
			r.gh.status = "gone" // no longer listed
			r.mustTick(2 * time.Minute)
			r.wantState(store.StuckJobRerun, stateSuperseded)
		})
	}
}

func TestRetryPruneKeepsNewestRefreshOfAPool(t *testing.T) {
	r := newRig(t)
	r.gh.jobs[1][0].Status = "completed"
	r.seed(store.StuckJobRefresh, stateHelped, "o/r", 1, t0.Add(-90*24*time.Hour))
	r.seed(store.StuckJobRefresh, stateHelped, "o/r", 2, t0.Add(-80*24*time.Hour))
	r.seed(store.StuckJobRerun, stateHelped, "o/r", 3, t0.Add(-80*24*time.Hour))
	// Right after a break or a clock change, the clock is not trusted.
	storetest.Listened(t, r.db, r.now, store.CleanupListening-time.Minute)
	r.mustTick(0)
	if got := r.actions(store.StuckJobRerun); len(got) != 1 {
		t.Fatalf("rerun dropped too early: %+v", got)
	}
	storetest.Listened(t, r.db, r.now.Add(time.Minute), time.Minute)
	r.mustTick(time.Minute)
	if got := r.actions(store.StuckJobRefresh); len(got) != 1 || got[0].RunID != 2 {
		t.Fatalf("refreshes after prune: %+v", got)
	}
	if got := r.actions(store.StuckJobRerun); len(got) != 0 {
		t.Fatalf("old rerun kept: %+v", got)
	}
}

// As for the records of lost hosts: a right date that was corrected while the
// clock was behind still counts.
func TestClockBehindDoesNotPruneActions(t *testing.T) {
	r := newRig(t)
	r.gh.jobs[1][0].Status = "completed"
	written := r.now
	r.seed(store.StuckJobRerun, stateHelped, "o/r", 3, written)
	for _, step := range []struct {
		at   time.Time
		left int
	}{{written.AddDate(-1, 0, 0), 1}, {written.Add(24 * time.Hour), 1}, {written.Add(actionRetention + time.Hour), 0}} {
		r.now = step.at
		storetest.Listened(t, r.db, r.now, store.CleanupListening)
		r.mustTick(0)
		if got := r.actions(store.StuckJobRerun); len(got) != step.left {
			t.Fatalf("at %s: want %d actions, got %+v", step.at, step.left, got)
		}
	}
}

func TestDryRunHasNoSideEffects(t *testing.T) {
	r := newRig(t)
	r.w.Retry = nil
	for range 30 {
		r.mustTick(10 * time.Minute)
	}
	r.wantPosts()
	if all, _ := r.db.ListStuckJobActions(context.Background()); len(all) != 0 {
		t.Fatalf("dry-run stored actions: %+v", all)
	}
	if len(r.st.audit) != 1 || r.st.audit[0].Result != "dry_run_retrigger" {
		t.Fatalf("audit = %+v", r.st.audit)
	}
}

func TestParseConfig(t *testing.T) {
	parse := func(mode, repos, retries string) (Config, error) {
		return ParseConfig(func(k string) string {
			return map[string]string{"RUNNERHUB_STUCK_JOB_WATCHDOG": mode, "RUNNERHUB_STUCK_JOB_RETRY_REPOSITORIES": repos,
				"RUNNERHUB_STUCK_JOB_RETRIES_PER_RUN": retries}[k]
		})
	}
	for in, want := range map[string]string{"": ModeOff, "off": ModeOff, " Dry-Run ": ModeDryRun, "retry": ModeRetry} {
		if c, err := parse(in, "", ""); err != nil || c.Mode != want || len(c.Repositories) != 0 || c.RetriesPerRun != 1 {
			t.Errorf("mode %q: %+v %v", in, c, err)
		}
	}
	if c, err := parse("retry", " O/R, a/b.c ,", "3"); err != nil || !c.Repositories["o/r"] || !c.Repositories["a/b.c"] || len(c.Repositories) != 2 || c.RetriesPerRun != 3 {
		t.Errorf("got %+v %v", c, err)
	}
	for _, bad := range [][3]string{{"on"}, {"true"}, {"retry", "*"}, {"retry", "o/*"}, {"retry", "o"}, {"retry", "o/r", "0"}, {"retry", "o/r", "4"}, {"retry", "o/r", "x"}} {
		if _, err := parse(bad[0], bad[1], bad[2]); err == nil {
			t.Errorf("%v accepted", bad)
		}
	}
}

// stuckSave is a database that never answers a save.
type stuckSave struct{ store.StuckJobStore }

func (stuckSave) UpdateStuckJobAction(ctx context.Context, _ store.StuckJobAction) error {
	<-ctx.Done()
	return ctx.Err()
}

func TestRetrySaveAndRequestFitInStopTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := &Watchdog{Retry: &Retry{Actions: stuckSave{}}}
		begin := time.Now()
		if err := w.finish(t.Context(), &store.StuckJobAction{}, stateUnknown, ""); err == nil {
			t.Fatal("saved")
		}
		if took := time.Since(begin) + githubrunner.RunActionStopGrace; took >= StopTimeout {
			t.Fatalf("a request and its save may take %s, longer than %s", took, StopTimeout)
		}
	})
}

func TestRetryStartsNoFollowUpWhileStopping(t *testing.T) {
	r := newRig(t)
	r.seed(store.StuckJobRerun, stateCancelling, "o/r", 7, t0)
	ctx, cancel := context.WithCancel(context.Background())
	r.w.Retry.Actions = cancelAfterList{r.db, cancel}
	_ = r.w.retryStuck(ctx, nil, true)
	r.wantState(store.StuckJobRerun, stateCancelling)
}

type cancelAfterList struct {
	store.StuckJobStore
	stop context.CancelFunc
}

func (c cancelAfterList) ListStuckJobActions(ctx context.Context) ([]store.StuckJobAction, error) {
	defer c.stop()
	return c.StuckJobStore.ListStuckJobActions(ctx)
}

func TestRetryWaitsForWokenHost(t *testing.T) {
	r := newRig(t)
	r.st.hosts[0].WokeAt = r.now
	r.mustTick(0)
	r.mustTick(settleTime - time.Minute)
	if got := r.actions(store.StuckJobRefresh); len(got) != 0 {
		t.Fatalf("acted just after a wake: %+v", got)
	}
	r.mustTick(time.Minute)
	r.wantState(store.StuckJobRefresh, statePending)
}
