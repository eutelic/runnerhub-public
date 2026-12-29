//go:build failuretest

package failure

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	testOwner = "example"
	testRepo  = "tester"
	scaleSet  = "runnerhub"
)

type jobState string

const (
	jobQueued    jobState = "queued"
	jobOffered   jobState = "offered"
	jobAssigned  jobState = "assigned"
	jobRunning   jobState = "running"
	jobCompleted jobState = "completed"
)

type fakeJob struct {
	id     int64 // runner request ID; the REST job ID is id+1000000
	uuid   string
	name   string
	state  jobState
	result string
	runner string
	starts int // times a runner began this job; more than one is a duplicate run
	queued time.Time
	finish chan struct{}
}

func (j *fakeJob) restID() int64 { return j.id + 1_000_000 }

type fakeRunner struct {
	id     int64
	name   string
	online bool
	job    *fakeJob
}

type fakeMessage struct {
	id   int
	body []map[string]any
	seen bool
}

// fakeGitHub implements the parts of GitHub's REST and Actions service APIs
// that the listener and control plane use. It follows the published SDK
// (github.com/actions/scaleset): one session per scale set, one message at a
// time, redelivery until a message is deleted, and ephemeral registrations that
// disappear once their job ends. Session expiry and the runner-lost timeout are
// triggered by the test instead of by waiting for GitHub's real delays; only the
// soak also lets an unused session expire.
type fakeGitHub struct {
	t      *testing.T
	server *httptest.Server

	mu         sync.Mutex
	nextID     int64
	nextMsg    int
	jobs       []*fakeJob
	runners    map[int64]*fakeRunner
	registered int // registrations ever created
	queue      []*fakeMessage
	session    string
	used       time.Time     // the session's last request
	expiry     time.Duration // how long an unused session blocks a new one; 0 is until expireSession
	pollHold   time.Duration
	capacity   int
	redelivers int // messages delivered more than once
	duplicate  bool

	// Faults in the message stream, independent of the scale set's live counts.
	silentAssignment  bool
	omitAssignedStats bool
	statsReads        int
	// Fail the next matching requests before acting, by method and path.
	failures  map[string][]int
	refreshes int

	// drop decides, unlocked, whether the reply to a listener's request is lost
	// although GitHub acted on it.
	drop func(path string) bool
	// beforeAcquire runs, unlocked, before an acquisition is evaluated.
	beforeAcquire func()
	// beforeRemoval and afterRemoval run once, unlocked, around the evaluation
	// of the listener's next request to remove a runner.
	beforeRemoval, afterRemoval func(id int64)
}

func newFakeGitHub(t *testing.T) *fakeGitHub {
	g := &fakeGitHub{t: t, nextID: 100, runners: map[int64]*fakeRunner{}}
	mux := http.NewServeMux()
	const sets = "/svc/_apis/runtime/runnerscalesets"
	mux.HandleFunc("POST /api/v3/repos/{owner}/{repo}/actions/runners/registration-token", func(w http.ResponseWriter, _ *http.Request) {
		reply(w, http.StatusCreated, map[string]any{"token": "registration", "expires_at": time.Now().Add(time.Hour)})
	})
	mux.HandleFunc("POST /api/v3/actions/runner-registration", func(w http.ResponseWriter, _ *http.Request) {
		reply(w, http.StatusOK, map[string]any{"url": g.server.URL + "/svc", "token": unsignedJWT()})
	})
	mux.HandleFunc("GET "+sets, func(w http.ResponseWriter, _ *http.Request) {
		reply(w, http.StatusOK, map[string]any{"count": 1, "value": []any{map[string]any{
			"id": 1, "name": scaleSet, "runnerGroupId": 1, "labels": []any{map[string]string{"type": "System", "name": scaleSet}},
			"RunnerSetting": map[string]bool{"disableUpdate": true},
		}}})
	})
	mux.HandleFunc("GET "+sets+"/1", func(w http.ResponseWriter, _ *http.Request) {
		g.mu.Lock()
		defer g.mu.Unlock()
		g.statsReads++
		reply(w, http.StatusOK, map[string]any{"id": 1, "name": scaleSet, "runnerGroupId": 1, "statistics": g.statsLocked()})
	})
	mux.HandleFunc("POST "+sets+"/1/sessions", g.openSession)
	mux.HandleFunc("PATCH "+sets+"/1/sessions/{id}", g.refreshSession)
	mux.HandleFunc("DELETE "+sets+"/1/sessions/{id}", g.closeSession)
	mux.HandleFunc("POST "+sets+"/1/acquirejobs", g.acquire)
	mux.HandleFunc("POST "+sets+"/1/generatejitconfig", g.generateJIT)
	mux.HandleFunc("DELETE /svc/_apis/distributedtask/pools/0/agents/{id}", g.removeRunner)
	mux.HandleFunc("GET /svc/_apis/distributedtask/pools/0/agents/{id}", g.lookUpRunner)
	mux.HandleFunc("GET /svc/_apis/distributedtask/pools/0/agents", g.findRunner)
	mux.HandleFunc("GET /svc/queue", g.poll)
	mux.HandleFunc("DELETE /svc/queue/{id}", g.ack)
	mux.HandleFunc("GET /rest/repos/{owner}/{repo}/actions/runners/{id}", g.getRunner)
	mux.HandleFunc("DELETE /rest/repos/{owner}/{repo}/actions/runners/{id}", g.deleteRunner)
	mux.HandleFunc("GET /rest/repos/{owner}/{repo}/actions/runs/{run}/jobs", g.listJobs)
	g.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		g.mu.Lock()
		key := r.Method + " " + r.URL.Path
		if codes := g.failures[key]; len(codes) > 0 {
			g.failures[key] = codes[1:]
			g.mu.Unlock()
			w.WriteHeader(codes[0])
			return
		}
		drop := g.drop
		g.mu.Unlock()
		if drop == nil || !strings.HasPrefix(r.URL.Path, "/svc/") || !drop(r.URL.Path) {
			mux.ServeHTTP(w, r)
			return
		}
		mux.ServeHTTP(httptest.NewRecorder(), r)
		panic(http.ErrAbortHandler)
	}))
	t.Cleanup(g.server.Close)
	return g
}

func reply(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if body != nil {
		_ = json.NewEncoder(w).Encode(body)
	}
}

func unsignedJWT() string {
	enc := base64.RawURLEncoding
	return enc.EncodeToString([]byte(`{"alg":"HS256","typ":"JWT"}`)) + "." +
		enc.EncodeToString(fmt.Appendf(nil, `{"exp":%d}`, time.Now().Add(time.Hour).Unix())) + ".AA"
}

// enqueue adds n queued jobs, as if a workflow had been dispatched.
func (g *fakeGitHub) enqueue(n int) []*fakeJob {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.enqueueLocked(n)
}

func (g *fakeGitHub) enqueueLocked(n int) []*fakeJob {
	out := make([]*fakeJob, 0, n)
	for range n {
		g.nextID++
		out = append(out, &fakeJob{
			id: g.nextID, uuid: fmt.Sprintf("00000000-0000-4000-8000-%012d", g.nextID), name: fmt.Sprintf("job-%d", g.nextID),
			state: jobQueued, queued: time.Now().UTC(), finish: make(chan struct{}),
		})
	}
	g.jobs = append(g.jobs, out...)
	return out
}

func (g *fakeGitHub) finish(jobs ...*fakeJob) {
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, j := range jobs {
		select {
		case <-j.finish:
		default:
			close(j.finish)
		}
	}
}

func (g *fakeGitHub) message(kind string, j *fakeJob, extra map[string]any) map[string]any {
	m := map[string]any{
		"messageType": kind, "runnerRequestId": j.id, "ownerName": testOwner, "repositoryName": testRepo, "jobId": j.uuid,
		"jobDisplayName": j.name, "workflowRunId": 7, "queueTime": j.queued, "scaleSetAssignTime": time.Now().UTC(),
		"jobWorkflowRef": testOwner + "/" + testRepo + "/.github/workflows/ci.yml@refs/heads/main",
	}
	for k, v := range extra {
		m[k] = v
	}
	return m
}

func (g *fakeGitHub) sendLocked(body ...map[string]any) {
	copies := 1
	if g.duplicate {
		copies = 2
	}
	for range copies {
		g.nextMsg++
		g.queue = append(g.queue, &fakeMessage{id: g.nextMsg, body: body})
	}
}

// cancel cancels a job. A job without a runner completes immediately and
// GitHub's message names no runner.
func (g *fakeGitHub) cancel(j *fakeJob) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.completeLocked(j, "canceled")
}

func (g *fakeGitHub) completeLocked(j *fakeJob, result string) {
	if j.state == jobCompleted {
		return
	}
	// GitHub never told the listener about a job that was still queued.
	announce := j.state == jobAssigned || j.state == jobRunning
	j.state, j.result = jobCompleted, result
	var runnerID int64
	for id, r := range g.runners {
		if r.job == j {
			runnerID = id
			delete(g.runners, id) // ephemeral registrations end with their job
		}
	}
	if announce {
		g.sendLocked(g.message("JobCompleted", j, map[string]any{
			"result": result, "runnerId": runnerID, "runnerName": j.runner, "finishTime": time.Now().UTC(),
		}))
	}
}

// failLostJobs is GitHub giving up on runners that lost communication.
func (g *fakeGitHub) failLostJobs() {
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, r := range g.runners {
		if !r.online && r.job != nil {
			g.completeLocked(r.job, "failed")
		}
	}
}

func (g *fakeGitHub) expireSession() {
	g.mu.Lock()
	g.session = ""
	g.mu.Unlock()
}

func (g *fakeGitHub) statsLocked() map[string]int {
	s := map[string]int{}
	for _, j := range g.jobs {
		switch j.state {
		case jobQueued, jobOffered:
			s["totalAvailableJobs"]++
		case jobAssigned:
			s["totalAssignedJobs"]++
		case jobRunning:
			s["totalAssignedJobs"]++
			s["totalRunningJobs"]++
		}
	}
	s["totalRegisteredRunners"] = len(g.runners)
	return s
}

func (g *fakeGitHub) sessionLocked() map[string]any {
	return map[string]any{
		"sessionId": g.session, "messageQueueUrl": g.server.URL + "/svc/queue", "messageQueueAccessToken": g.session,
		"statistics": g.statsLocked(), "ownerName": "test",
	}
}

func (g *fakeGitHub) openSession(w http.ResponseWriter, _ *http.Request) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.session != "" && (g.expiry == 0 || time.Since(g.used) < g.expiry) {
		reply(w, http.StatusConflict, map[string]string{"typeName": "TaskAgentSessionConflictException", "message": "session already exists"})
		return
	}
	g.nextID++
	g.used = time.Now()
	g.session = fmt.Sprintf("10000000-0000-4000-8000-%012d", g.nextID)
	reply(w, http.StatusOK, g.sessionLocked())
}

func (g *fakeGitHub) refreshSession(w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if r.PathValue("id") != g.session {
		reply(w, http.StatusNotFound, nil)
		return
	}
	g.used = time.Now()
	g.refreshes++
	reply(w, http.StatusOK, g.sessionLocked())
}

func (g *fakeGitHub) closeSession(w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if r.PathValue("id") == g.session {
		g.session = ""
	}
	w.WriteHeader(http.StatusNoContent)
}

func (g *fakeGitHub) authorizedLocked(r *http.Request) bool {
	if g.session == "" || r.Header.Get("Authorization") != "Bearer "+g.session {
		return false
	}
	g.used = time.Now()
	return true
}

// poll offers work up to the capacity the listener advertises, then returns the
// oldest undeleted message. A short long-poll keeps the tests quick.
func (g *fakeGitHub) poll(w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	deadline := time.Now().Add(max(g.pollHold, 300*time.Millisecond))
	g.mu.Unlock()
	capacity, _ := strconv.Atoi(r.Header.Get("X-ScaleSetMaxCapacity"))
	for {
		g.mu.Lock()
		if !g.authorizedLocked(r) {
			g.mu.Unlock()
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		g.capacity = capacity
		g.offerLocked()
		if len(g.queue) > 0 {
			m := g.queue[0]
			if m.seen {
				g.redelivers++
			}
			m.seen = true
			raw, _ := json.Marshal(m.body)
			body := map[string]any{"messageId": m.id, "messageType": "RunnerScaleSetJobMessages", "body": string(raw), "statistics": g.statsLocked()}
			if g.omitAssignedStats && len(m.body) > 0 && m.body[0]["messageType"] == "JobAssigned" {
				delete(body, "statistics")
			}
			g.mu.Unlock()
			reply(w, http.StatusOK, body)
			return
		}
		g.mu.Unlock()
		if time.Now().After(deadline) {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		select {
		case <-r.Context().Done():
			return
		case <-time.After(10 * time.Millisecond):
		}
	}
}

func (g *fakeGitHub) offerLocked() {
	held := 0
	for _, j := range g.jobs {
		if j.state == jobOffered || j.state == jobAssigned || j.state == jobRunning {
			held++
		}
	}
	var batch []map[string]any
	for _, j := range g.jobs {
		if held >= g.capacity {
			break
		}
		if j.state == jobQueued {
			j.state = jobOffered
			held++
			batch = append(batch, g.message("JobAvailable", j, nil))
		}
	}
	if len(batch) > 0 {
		g.sendLocked(batch...)
	}
}

func (g *fakeGitHub) ack(w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.authorizedLocked(r) {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	id, _ := strconv.Atoi(r.PathValue("id"))
	for i, m := range g.queue {
		if m.id == id {
			g.queue = append(g.queue[:i:i], g.queue[i+1:]...)
			break
		}
	}
	w.WriteHeader(http.StatusNoContent)
}

// acquire returns only the jobs that can still be acquired. A job cancelled
// after it was offered, or already held by this scale set, is left out.
func (g *fakeGitHub) acquire(w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	hook := g.beforeAcquire
	g.beforeAcquire = nil
	g.mu.Unlock()
	if hook != nil {
		hook()
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.authorizedLocked(r) {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	var ids []int64
	if err := json.NewDecoder(r.Body).Decode(&ids); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	acquired := []int64{}
	for _, id := range ids {
		for _, j := range g.jobs {
			if j.id == id && j.state == jobOffered {
				j.state = jobAssigned
				acquired = append(acquired, id)
				if !g.silentAssignment {
					g.sendLocked(g.message("JobAssigned", j, nil))
				}
			}
		}
	}
	reply(w, http.StatusOK, map[string]any{"count": len(acquired), "value": acquired})
}

func (g *fakeGitHub) generateJIT(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Name string `json:"name"`
	}
	_ = json.NewDecoder(r.Body).Decode(&in)
	g.mu.Lock()
	g.nextID++
	id := g.nextID
	g.registered++
	g.runners[id] = &fakeRunner{id: id, name: in.Name}
	g.mu.Unlock()
	runner, _ := json.Marshal(map[string]any{"agentId": id, "agentName": in.Name, "ephemeral": true, "poolId": 1, "runnerScaleSetName": scaleSet})
	files, _ := json.Marshal(map[string]string{".runner": base64.StdEncoding.EncodeToString(runner)})
	reply(w, http.StatusOK, map[string]any{
		"runner": map[string]any{"id": id, "name": in.Name, "runnerScaleSetId": 1}, "encodedJITConfig": base64.StdEncoding.EncodeToString(files),
	})
}

func runnerIDFromJIT(encoded string) (int64, error) {
	raw, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return 0, err
	}
	var files map[string]string
	if err := json.Unmarshal(raw, &files); err != nil {
		return 0, err
	}
	if raw, err = base64.StdEncoding.DecodeString(files[".runner"]); err != nil {
		return 0, err
	}
	var runner struct {
		AgentID int64 `json:"agentId"`
	}
	err = json.Unmarshal(raw, &runner)
	return runner.AgentID, err
}

// removeRunner is the Actions service's endpoint, which the listener uses. It
// refuses with the exception type the SDK defines as JobStillRunningError.
func (g *fakeGitHub) removeRunner(w http.ResponseWriter, r *http.Request) {
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	g.mu.Lock()
	before, after := g.beforeRemoval, g.afterRemoval
	g.beforeRemoval, g.afterRemoval = nil, nil
	g.mu.Unlock()
	if before != nil {
		before(id)
	}
	g.mu.Lock()
	runner, ok := g.runners[id]
	busy := ok && runner.job != nil
	if ok && !busy {
		delete(g.runners, id)
	}
	g.mu.Unlock()
	if after != nil {
		after(id)
	}
	switch {
	case !ok:
		reply(w, http.StatusNotFound, map[string]string{"typeName": "AgentNotFoundException", "message": "Not Found"})
	case busy:
		reply(w, http.StatusBadRequest, map[string]string{"typeName": "JobStillRunningException", "message": "runner is still running a job"})
	default:
		w.WriteHeader(http.StatusNoContent)
	}
}

func (g *fakeGitHub) lookUpRunner(w http.ResponseWriter, r *http.Request) {
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	g.mu.Lock()
	defer g.mu.Unlock()
	runner, ok := g.runners[id]
	if !ok {
		reply(w, http.StatusNotFound, map[string]string{"typeName": "AgentNotFoundException", "message": "Not Found"})
		return
	}
	reply(w, http.StatusOK, map[string]any{"id": id, "name": runner.name, "runnerScaleSetId": 1})
}

func (g *fakeGitHub) findRunner(w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	defer g.mu.Unlock()
	found := []any{}
	for id, runner := range g.runners {
		if runner.name == r.URL.Query().Get("agentName") {
			found = append(found, map[string]any{"id": id, "name": runner.name, "runnerScaleSetId": 1})
		}
	}
	reply(w, http.StatusOK, map[string]any{"count": len(found), "value": found})
}

func (g *fakeGitHub) deleteRunner(w http.ResponseWriter, r *http.Request) {
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	g.mu.Lock()
	defer g.mu.Unlock()
	runner, ok := g.runners[id]
	switch {
	case !ok:
		reply(w, http.StatusNotFound, map[string]string{"message": "Not Found"})
	case runner.job != nil:
		reply(w, http.StatusUnprocessableEntity, map[string]string{"message": "runner is currently running a job"})
	default:
		delete(g.runners, id)
		w.WriteHeader(http.StatusNoContent)
	}
}

func (g *fakeGitHub) getRunner(w http.ResponseWriter, r *http.Request) {
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	g.mu.Lock()
	defer g.mu.Unlock()
	runner, ok := g.runners[id]
	if !ok {
		reply(w, http.StatusNotFound, map[string]string{"message": "Not Found"})
		return
	}
	status := "offline"
	if runner.online {
		status = "online"
	}
	reply(w, http.StatusOK, map[string]any{"id": id, "name": runner.name, "status": status, "busy": runner.job != nil, "ephemeral": true, "os": "Linux"})
}

func (g *fakeGitHub) listJobs(w http.ResponseWriter, _ *http.Request) {
	g.mu.Lock()
	defer g.mu.Unlock()
	out := []map[string]any{}
	for _, j := range g.jobs {
		status := "queued"
		switch j.state {
		case jobRunning:
			status = "in_progress"
		case jobCompleted:
			status = "completed"
		}
		out = append(out, map[string]any{"id": j.restID(), "name": j.name, "status": status, "conclusion": j.result, "runner_name": j.runner, "created_at": j.queued})
	}
	reply(w, http.StatusOK, map[string]any{"total_count": len(out), "jobs": out})
}

// run is the runner process inside a container: register, take one job, run it
// until the test finishes it, then exit. It returns false if killed first.
func (g *fakeGitHub) run(id int64, killed <-chan struct{}) bool {
	defer func() {
		g.mu.Lock()
		if r := g.runners[id]; r != nil {
			r.online = false
		}
		g.mu.Unlock()
	}()
	var job *fakeJob
	for job == nil {
		g.mu.Lock()
		r := g.runners[id]
		if r == nil {
			g.mu.Unlock()
			return true // deregistered while idle: a runner exits cleanly
		}
		r.online = true
		for _, j := range g.jobs {
			if j.state == jobAssigned {
				job, r.job = j, j
				j.state, j.runner = jobRunning, r.name
				j.starts++
				g.sendLocked(g.message("JobStarted", j, map[string]any{"runnerId": id, "runnerName": r.name}))
				break
			}
		}
		g.mu.Unlock()
		if job == nil {
			select {
			case <-killed:
				return false
			case <-time.After(5 * time.Millisecond):
			}
		}
	}
	select {
	case <-killed:
		return false
	case <-job.finish:
	}
	g.mu.Lock()
	g.completeLocked(job, "succeeded")
	g.mu.Unlock()
	return true
}

// view runs fn with the fake's state locked.
func (g *fakeGitHub) view(fn func()) {
	g.mu.Lock()
	defer g.mu.Unlock()
	fn()
}

func (g *fakeGitHub) countJobs(jobs []*fakeJob, state jobState) int {
	n := 0
	g.view(func() {
		for _, j := range jobs {
			if j.state == state {
				n++
			}
		}
	})
	return n
}

func (g *fakeGitHub) describe() string {
	var b strings.Builder
	g.view(func() {
		for _, j := range g.jobs {
			fmt.Fprintf(&b, "%s state=%s result=%q runner=%q starts=%d\n", j.name, j.state, j.result, j.runner, j.starts)
		}
		for _, r := range g.runners {
			fmt.Fprintf(&b, "registered runner %d %s online=%v busy=%v\n", r.id, r.name, r.online, r.job != nil)
		}
		fmt.Fprintf(&b, "session=%q capacity=%d undeleted messages=%d redelivered=%d\n", g.session, g.capacity, len(g.queue), g.redelivers)
	})
	return b.String()
}
