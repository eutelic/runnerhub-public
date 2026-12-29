//go:build failuretest

// Package failure runs repeatable failure scenarios through the real scale-set
// listener binary, control-plane API, SQLite store, reconciler and agent client.
// Only GitHub and the container runtime are fakes. See docs/FAILURE_TESTS.md.
package failure

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/agent"
	"github.com/eutelic/runnerhub/internal/agenthub"
	apihttp "github.com/eutelic/runnerhub/internal/api"
	"github.com/eutelic/runnerhub/internal/auth"
	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/githubrunner"
	"github.com/eutelic/runnerhub/internal/images"
	"github.com/eutelic/runnerhub/internal/policy"
	"github.com/eutelic/runnerhub/internal/provider"
	"github.com/eutelic/runnerhub/internal/reconcile"
	"github.com/eutelic/runnerhub/internal/scheduler"
	"github.com/eutelic/runnerhub/internal/store"
)

const (
	poolID       = "pool-test"
	enrollSecret = "test-enrollment-secret"
	agentSecret  = "test-agent-secret-with-at-least-32-bytes"
	scalerKey    = "test-scaler-key"
	settle       = 90 * time.Second // longer than the one-minute command lease
	hostStale    = 2 * time.Second
	maxAdvance   = 5 * time.Minute // half the 10-minute provisioning timeout
)

var listenerBinary string

func TestMain(m *testing.M) {
	os.Exit(func() int {
		dir, err := os.MkdirTemp("", "runnerhub-failure-")
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		defer os.RemoveAll(dir)
		listenerBinary = filepath.Join(dir, "runnerhub-scaleset")
		// The listener is a separate module with a newer Go version.
		build := exec.Command("go", "build", "-o", listenerBinary, "./cmd/runnerhub-scaleset")
		build.Dir = filepath.Join("..", "..", "scaleset")
		build.Env = append(os.Environ(), "GOTOOLCHAIN=auto")
		if out, err := build.CombinedOutput(); err != nil {
			fmt.Fprintf(os.Stderr, "build scale-set listener: %v\n%s", err, out)
			return 1
		}
		return m.Run()
	}())
}

type staticToken struct{}

func (staticToken) Token(context.Context, core.GitHubScope) (string, error) { return "test", nil }

type privateCatalog struct{ githubrunner.Catalog }

func (privateCatalog) GetRepository(context.Context, string, string) (githubrunner.Repository, error) {
	return githubrunner.Repository{ID: 1, FullName: testOwner + "/" + testRepo, Private: true, DefaultBranch: "main"}, nil
}

// frontDoor keeps one port for the whole test and hands its connections to the
// running control plane, or drops them while there is none. If a stopped
// control plane gave up its port, another test's could take it, reject this
// test's agents and acknowledge its job events.
type frontDoor struct {
	net.Listener
	atomic.Pointer[instanceListener]
}

func openFrontDoor(t *testing.T) *frontDoor {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	d := &frontDoor{Listener: l}
	go func() {
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			if to := d.Load(); to == nil || !to.offer(conn) {
				_ = conn.Close()
			}
		}
	}()
	return d
}

// instanceListener is what one control-plane instance serves on.
type instanceListener struct {
	front  *frontDoor
	conns  chan net.Conn
	closed chan struct{}
	once   sync.Once
}

func (l *instanceListener) offer(conn net.Conn) bool {
	select {
	case l.conns <- conn:
		return true
	case <-l.closed:
		return false
	}
}

func (l *instanceListener) Accept() (net.Conn, error) {
	select {
	case conn := <-l.conns:
		return conn, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}

func (l *instanceListener) Close() error { l.once.Do(func() { close(l.closed) }); return nil }

func (l *instanceListener) Addr() net.Addr { return l.front.Addr() }

// controlPlane is wired like cmd/runnerhubd. stop drops every connection and
// all in-memory state, as a crash would; start reopens the same database.
type controlPlane struct {
	t      *testing.T
	gh     *fakeGitHub
	db     string
	addr   string
	front  *frontDoor
	offset atomic.Int64 // added to the reconciler's clock

	mu      sync.Mutex
	st      *store.SQLite
	cancel  context.CancelFunc
	done    chan struct{}
	tracked chan struct{}
	server  *http.Server
	// handling is held for reading by every request, so that stop can wait for
	// requests that still use the database after their connection was dropped.
	handling *sync.RWMutex

	// admission runs before each scale-worker create reaches the API.
	admission atomic.Pointer[func()]
}

func (c *controlPlane) start() {
	c.t.Helper()
	if c.front == nil {
		c.front = openFrontDoor(c.t)
		c.addr = c.front.Addr().String()
	}
	st, err := store.OpenSQLite(c.db)
	if err != nil {
		c.t.Fatal(err)
	}
	hub, err := agenthub.New(st, enrollSecret, agentSecret)
	if err != nil {
		c.t.Fatal(err)
	}
	backend, err := githubrunner.NewHTTPBackendWithBaseURL(nil, staticToken{}, c.gh.server.URL+"/rest")
	if err != nil {
		c.t.Fatal(err)
	}
	svc := &apihttp.Service{
		Store: st, GitHub: backend, Catalog: privateCatalog{}, Hub: hub, Scheduler: scheduler.Scheduler{Store: st},
		Policy: policy.Engine{AllowedImages: map[string]struct{}{images.DefaultRunnerImage: {}}, RequirePinnedImages: true},
		Auth:   auth.New(auth.Config{APIKeys: auth.ParseKeys(scalerKey + ":scaler:listener")}),
	}
	hub.SetResultHandler(svc.HandleAgentResult)
	rec := &reconcile.Reconciler{
		Store: st, GitHub: backend, Hub: hub, HostStaleAfter: hostStale,
		Now: func() time.Time { return time.Now().Add(time.Duration(c.offset.Load())) },
	}
	api := svc.Handler()
	ctx, cancel := context.WithCancel(context.Background())
	handling := &sync.RWMutex{}
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handling.RLock()
		defer handling.RUnlock()
		if ctx.Err() != nil {
			return // stopped
		}
		if r.URL.Path == "/api/v1/pools/"+poolID+"/scale-workers" {
			if hook := c.admission.Load(); hook != nil {
				(*hook)()
			}
		}
		api.ServeHTTP(w, r)
	})}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for ctx.Err() == nil {
			_ = rec.Once(ctx)
			select {
			case <-ctx.Done():
			case <-time.After(100 * time.Millisecond):
			}
		}
	}()
	listener := &instanceListener{front: c.front, conns: make(chan net.Conn), closed: make(chan struct{})}
	c.front.Store(listener)
	go func() { _ = server.Serve(listener) }()
	tracked := make(chan struct{})
	go func() { defer close(tracked); reconcile.TrackListening(ctx, st) }()
	c.mu.Lock()
	c.st, c.cancel, c.done, c.tracked, c.server, c.handling = st, cancel, done, tracked, server, handling
	c.mu.Unlock()
}

func (c *controlPlane) stop() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.st == nil {
		return
	}
	_ = c.server.Close()
	c.cancel()
	<-c.done
	<-c.tracked
	c.handling.Lock()
	_ = c.st.Close()
	c.handling.Unlock()
	c.st = nil
}

// advance moves only the reconciler's clock. The API, agents and database keep
// real time, so from then on every new worker looks d old to the reconciler.
// Use loseForGood instead of a jump long enough to time out a new worker.
func (c *controlPlane) advance(d time.Duration) {
	c.t.Helper()
	if total := time.Duration(c.offset.Add(int64(d))); total > maxAdvance {
		c.t.Fatalf("the reconciler's clock is %s ahead, so it would time out new workers", total)
	}
}

// loseForGood makes an offline host look unseen for longer than the host-lost
// threshold.
func (c *controlPlane) loseForGood(id string) {
	c.t.Helper()
	c.loseFor(id, reconcile.DefaultHostLostAfter+time.Minute)
}

// loseFor makes an offline host look unseen for that long, by a control plane
// that was listening all that time. The other hosts and their workers are not
// aged.
func (c *controlPlane) loseFor(id string, d time.Duration) {
	c.t.Helper()
	if h := c.host(id); h.State != core.HostOffline {
		c.t.Fatalf("host is %s, not offline", h.State)
	}
	since := time.Now().Add(-d)
	c.exec(`UPDATE control_plane_listening SET data=json_set(data,'$.since',?)`, since)
	c.exec(`UPDATE hosts SET data=json_set(data,'$.lastSeenAt',?) WHERE id=?`, since, id)
}

// wasDownFor makes a stopped control plane look as if it stopped that long ago,
// after having listened for a day.
func (c *controlPlane) wasDownFor(d time.Duration) {
	c.t.Helper()
	stopped := time.Now().Add(-d)
	c.exec(`UPDATE control_plane_listening SET data=json_set(data,'$.since',?,'$.last',?)`, stopped.Add(-24*time.Hour), stopped)
	c.exec(`UPDATE hosts SET data=json_set(data,'$.lastSeenAt',?)`, stopped)
	c.exec(`UPDATE workers SET data=CAST(json_set(data,'$.updatedAt',?) AS BLOB)`, stopped)
}

// exec changes one or more rows of the database, whether or not the control
// plane is running.
func (c *controlPlane) exec(query string, args ...any) {
	c.t.Helper()
	for i, arg := range args {
		if at, ok := arg.(time.Time); ok {
			args[i] = at.UTC().Format(time.RFC3339Nano)
		}
	}
	db, err := sql.Open("sqlite", c.db+"?_pragma=busy_timeout(5000)")
	if err != nil {
		c.t.Fatal(err)
	}
	defer db.Close()
	res, err := db.Exec(query, args...)
	if err != nil {
		c.t.Fatal(err)
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		c.t.Fatalf("changed %d rows (%v): %s", n, err, query)
	}
}

func (c *controlPlane) workers() []core.Worker {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.st == nil {
		return nil
	}
	out, err := c.st.ListWorkers(context.Background())
	if err != nil {
		c.t.Error(err)
	}
	return out
}

func (c *controlPlane) host(id string) core.Host {
	c.mu.Lock()
	defer c.mu.Unlock()
	h, err := c.st.GetHost(context.Background(), id)
	if err != nil {
		c.t.Error(err)
	}
	return h
}

func (c *controlPlane) live() int {
	n := 0
	for _, w := range c.workers() {
		if w.State != core.WorkerDeleted {
			n++
		}
	}
	return n
}

type container struct {
	killed chan struct{}
	exited bool
	code   int
}

// machine is one host: the real agent client over an in-memory container runtime.
type machine struct {
	t     *testing.T
	gh    *fakeGitHub
	cp    *controlPlane
	name  string
	slots int64
	cred  string

	mu         sync.Mutex
	containers map[string]*container
	created    int
	received   int // create commands, also those that made no container
	cancel     context.CancelFunc
	done       chan struct{}
	// failStarts makes that many containers exit before the runner registers.
	failStarts int
	// failCreates makes every create fail, as with a full disk.
	failCreates bool
	// stallStarts keeps new containers running without registering a runner.
	stallStarts bool
	// holdCreates delays the create result until it is closed, although the
	// container is already running.
	holdCreates chan struct{}
	// slowCreates delays every create before its container exists.
	slowCreates time.Duration
}

func (m *machine) Capabilities(context.Context) (provider.Capabilities, error) {
	return provider.Capabilities{
		Provider: "docker", OS: "linux", Architecture: "amd64",
		Capacity:       core.Resources{CPUMillis: 1000 * m.slots, MemoryBytes: m.slots << 30},
		IsolationModes: []core.IsolationMode{core.IsolationContainerTrusted},
		Labels:         map[string]string{"isolation.container-trusted": "true"},
	}, nil
}
func (m *machine) Validate(context.Context, provider.WorkerSpec) error { return nil }

func (m *machine) Create(ctx context.Context, s provider.WorkerSpec) (provider.WorkerHandle, error) {
	runner, err := runnerIDFromJIT(s.JITConfig)
	if err != nil {
		return provider.WorkerHandle{}, err
	}
	m.mu.Lock()
	hold, slow := m.holdCreates, m.slowCreates
	m.received++
	m.mu.Unlock()
	select {
	case <-time.After(slow):
	case <-ctx.Done():
		return provider.WorkerHandle{}, ctx.Err()
	}
	if hold != nil {
		defer func() {
			select {
			case <-hold:
			case <-ctx.Done():
			}
		}()
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	id := "container-" + s.WorkerID
	if m.containers[id] != nil { // redelivered create, as in the Docker provider
		return provider.WorkerHandle{ProviderID: id}, nil
	}
	m.created++
	if m.failCreates {
		return provider.WorkerHandle{}, errors.New("no space left on device")
	}
	c := &container{killed: make(chan struct{})}
	m.containers[id] = c
	if m.failStarts > 0 {
		m.failStarts--
		c.exited, c.code = true, 1
		return provider.WorkerHandle{ProviderID: id}, nil
	}
	stalled := m.stallStarts
	go func() {
		clean := false
		if stalled {
			<-c.killed
		} else {
			clean = m.gh.run(runner, c.killed)
		}
		m.mu.Lock()
		defer m.mu.Unlock()
		if c.exited = true; !clean {
			c.code = 137
		}
	}()
	return provider.WorkerHandle{ProviderID: id}, nil
}

func (m *machine) Inspect(_ context.Context, h provider.WorkerHandle) (provider.WorkerState, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	c := m.containers[h.ProviderID]
	switch {
	case c == nil:
		return provider.WorkerState{State: core.WorkerDeleted, SafeDetail: "container absent"}, nil
	case !c.exited:
		return provider.WorkerState{State: core.WorkerReady}, nil
	}
	code, state := c.code, core.WorkerCompleted
	if code != 0 {
		state = core.WorkerFailed
	}
	return provider.WorkerState{State: state, ExitCode: &code, SafeDetail: "container exited"}, nil
}
func (m *machine) Stop(ctx context.Context, h provider.WorkerHandle) error { return m.Delete(ctx, h) }

func (m *machine) Delete(_ context.Context, h provider.WorkerHandle) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if c := m.containers[h.ProviderID]; c != nil {
		m.killLocked(c)
		delete(m.containers, h.ProviderID)
	}
	return nil
}

func (m *machine) killLocked(c *container) {
	select {
	case <-c.killed:
	default:
		close(c.killed)
	}
}

func (m *machine) count() int { m.mu.Lock(); defer m.mu.Unlock(); return len(m.containers) }

// creates is how many containers this machine has ever created.
func (m *machine) creates() int { m.mu.Lock(); defer m.mu.Unlock(); return m.created }

func (m *machine) hostID() string {
	for _, h := range func() []core.Host {
		m.cp.mu.Lock()
		defer m.cp.mu.Unlock()
		if m.cp.st == nil {
			return nil
		}
		hosts, _ := m.cp.st.ListHosts(context.Background())
		return hosts
	}() {
		if h.Name == m.name {
			return h.ID
		}
	}
	return ""
}

func (m *machine) startAgent() {
	m.t.Helper()
	client, err := agent.NewClient(agent.ClientConfig{
		ControlPlaneURL: "http://" + m.cp.addr, EnrollmentToken: enrollSecret, CredentialFile: m.cred,
		Name: m.name, Provider: "docker", AgentVersion: "test", PollInterval: 50 * time.Millisecond,
	}, map[string]provider.Provider{"docker": m})
	if err != nil {
		m.t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		if err := client.Run(ctx); ctx.Err() == nil {
			m.t.Errorf("%s: the agent stopped by itself: %v", m.name, err)
		}
	}()
	m.cancel, m.done = cancel, done
}

// partition stops the agent but leaves containers running.
func (m *machine) partition() {
	if m.cancel != nil {
		m.cancel()
		<-m.done
		m.cancel = nil
	}
}

// powerOff also kills every container. The exited containers stay on disk.
func (m *machine) powerOff() {
	m.partition()
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, c := range m.containers {
		m.killLocked(c)
	}
}

type logBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *logBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}
func (l *logBuffer) tail(n int) string {
	l.mu.Lock()
	defer l.mu.Unlock()
	s := l.b.String()
	return s[max(0, len(s)-n):]
}

// listenerProcess supervises the real listener binary the way the container
// restart policy does: any exit it did not ask for is counted and restarted.
type listenerProcess struct {
	t     *testing.T
	args  []string
	state string // Its state directory.
	log   logBuffer

	mu       sync.Mutex
	cmd      *exec.Cmd
	stopping bool
	exits    int
	done     chan struct{}
}

func (l *listenerProcess) start() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.stopping = false
	l.done = make(chan struct{})
	l.spawnLocked()
	go l.supervise(l.done)
}

// ageRequestNotes makes the noted requests for runners look older.
func (l *listenerProcess) ageRequestNotes(by time.Duration) {
	l.t.Helper()
	notes, err := filepath.Glob(filepath.Join(l.state, "*", "*.requested"))
	if err != nil || len(notes) == 0 {
		l.t.Fatalf("no noted requests: %v", err)
	}
	for _, path := range notes {
		var note map[string]any
		raw, err := os.ReadFile(path)
		if err == nil {
			err = json.Unmarshal(raw, &note)
		}
		if err == nil {
			note["askedAt"] = time.Now().Add(-by)
			raw, _ = json.Marshal(note)
			err = os.WriteFile(path, raw, 0o600)
		}
		if err != nil {
			l.t.Fatal(err)
		}
	}
}

func (l *listenerProcess) spawnLocked() {
	l.cmd = exec.Command(listenerBinary)
	l.cmd.Env = l.args
	l.cmd.Stdout, l.cmd.Stderr = &l.log, &l.log
	if err := l.cmd.Start(); err != nil {
		l.t.Errorf("start listener: %v", err)
	}
}

func (l *listenerProcess) supervise(done chan struct{}) {
	defer close(done)
	for {
		l.mu.Lock()
		cmd := l.cmd
		l.mu.Unlock()
		_ = cmd.Wait()
		l.mu.Lock()
		if l.stopping {
			l.mu.Unlock()
			return
		}
		l.exits++
		l.mu.Unlock()
		time.Sleep(200 * time.Millisecond)
		l.mu.Lock()
		if l.stopping {
			l.mu.Unlock()
			return
		}
		l.spawnLocked()
		l.mu.Unlock()
	}
}

func (l *listenerProcess) stop(sig syscall.Signal) {
	l.mu.Lock()
	if l.stopping || l.cmd == nil {
		l.mu.Unlock()
		return
	}
	l.stopping = true
	_ = l.cmd.Process.Signal(sig)
	done := l.done
	l.mu.Unlock()
	<-done
}

func (l *listenerProcess) unexpectedExits() int { l.mu.Lock(); defer l.mu.Unlock(); return l.exits }

type fleet struct {
	t        *testing.T
	gh       *fakeGitHub
	cp       *controlPlane
	listener *listenerProcess
	machines []*machine
}

// newFleet starts one pool and one host per entry of slots.
func newFleet(t *testing.T, slots ...int64) *fleet {
	t.Helper()
	t.Parallel()
	dir := t.TempDir()
	gh := newFakeGitHub(t)
	f := &fleet{t: t, gh: gh, cp: &controlPlane{t: t, gh: gh, db: filepath.Join(dir, "runnerhub.db")}}
	f.cp.start()
	var total int64
	for i, n := range slots {
		total += n
		m := &machine{t: t, gh: gh, cp: f.cp, name: fmt.Sprintf("host-%c", 'a'+i), slots: n, cred: filepath.Join(dir, fmt.Sprintf("agent-%d.json", i)), containers: map[string]*container{}}
		f.machines = append(f.machines, m)
		m.startAgent()
	}
	pool := core.RunnerPool{
		ID: poolID, Name: "runnerhub", Scope: core.GitHubScope{Kind: core.ScopeRepository, Owner: testOwner, Repository: testRepo},
		Labels: []string{scaleSet}, ScaleSetName: scaleSet, Isolation: core.IsolationContainerTrusted, RunnerGroupID: 1,
		Resources: core.Resources{CPUMillis: 1000, MemoryBytes: 1 << 30}, MaxConcurrency: int(total), Image: images.DefaultRunnerImage,
	}
	if err := f.cp.st.UpsertPool(t.Context(), pool); err != nil {
		t.Fatal(err)
	}
	state := filepath.Join(dir, "listener")
	if err := os.Mkdir(state, 0o700); err != nil {
		t.Fatal(err)
	}
	f.listener = &listenerProcess{t: t, state: state, args: []string{
		"PATH=" + os.Getenv("PATH"), "HOME=" + dir, "TMPDIR=" + dir,
		"RUNNERHUB_GITHUB_URL=" + gh.server.URL + "/" + testOwner + "/" + testRepo, "RUNNERHUB_GITHUB_TOKEN=test",
		"RUNNERHUB_SCALESET_NAME=" + scaleSet, "RUNNERHUB_POOL_ID=" + poolID, "RUNNERHUB_CONTROL_URL=http://" + f.cp.addr,
		"RUNNERHUB_CONTROL_TOKEN=" + scalerKey, "RUNNERHUB_SCALESET_STATE_DIR=" + state, "RUNNERHUB_MAX_RUNNERS=" + fmt.Sprint(total),
	}}
	t.Cleanup(func() {
		f.listener.stop(syscall.SIGKILL)
		for _, m := range f.machines {
			m.powerOff()
		}
		f.cp.stop()
	})
	f.eventually("hosts online", func() bool {
		for _, m := range f.machines {
			if id := m.hostID(); id == "" || f.cp.host(id).State != core.HostOnline {
				return false
			}
		}
		return true
	})
	f.listener.start()
	return f
}

func (f *fleet) eventually(what string, ok func() bool) {
	f.t.Helper()
	deadline := time.Now().Add(settle)
	for !ok() {
		if time.Now().After(deadline) {
			f.t.Fatalf("timed out waiting for %s\n%s", what, f.describe())
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func (f *fleet) running(jobs []*fakeJob, n int) {
	f.t.Helper()
	f.eventually(fmt.Sprintf("%d running jobs", n), func() bool { return f.gh.countJobs(jobs, jobRunning) == n })
}

// reported waits until the hosts have reported every container they created and
// the control plane has acknowledged it. A host that dies between those two
// steps keeps the capacity reserved for minutes after it returns.
func (f *fleet) reported() {
	f.t.Helper()
	f.eventually("created containers to be reported", func() bool {
		for _, w := range f.cp.workers() {
			if w.State != core.WorkerDeleted && w.ProviderHandle == "" {
				return false
			}
			if pending, err := f.cp.st.CreatePending(f.t.Context(), w.HostID, w.ID); err != nil || pending {
				return false
			}
		}
		return true
	})
}

func (f *fleet) completed(jobs []*fakeJob) {
	f.t.Helper()
	f.eventually("all jobs completed", func() bool { return f.gh.countJobs(jobs, jobCompleted) == len(jobs) })
}

// idle checks what every scenario must leave behind: no containers, no GitHub
// registrations, no live worker records and no undeleted messages.
func (f *fleet) idle() {
	f.t.Helper()
	f.eventually("containers, registrations, workers and messages to drain", func() bool {
		for _, m := range f.machines {
			if m.count() != 0 {
				return false
			}
		}
		clean := false
		f.gh.view(func() { clean = len(f.gh.runners) == 0 && len(f.gh.queue) == 0 })
		return clean && f.cp.live() == 0
	})
	recorded := map[string]string{}
	for _, w := range f.cp.workers() {
		recorded[w.RunnerName] = w.JobResult
	}
	f.gh.view(func() {
		for _, j := range f.gh.jobs {
			if j.starts > 1 {
				f.t.Errorf("%s started %d times", j.name, j.starts)
			}
			if j.runner != "" && recorded[j.runner] != j.result {
				f.t.Errorf("%s result %q was recorded as %q", j.name, j.result, recorded[j.runner])
			}
		}
	})
}

func (f *fleet) wantResults(jobs []*fakeJob, result string) {
	f.t.Helper()
	f.gh.view(func() {
		for _, j := range jobs {
			if j.result != result {
				f.t.Errorf("%s result = %q, want %q", j.name, j.result, result)
			}
		}
	})
}

func (f *fleet) describe() string {
	var b bytes.Buffer
	b.WriteString(f.gh.describe())
	for _, w := range f.cp.workers() {
		fmt.Fprintf(&b, "worker %s runner=%s host=%s state=%s job=%q result=%q reason=%q\n", w.ID, w.RunnerName, w.HostID, w.State, w.JobName, w.JobResult, w.FailureReason)
	}
	for _, m := range f.machines {
		fmt.Fprintf(&b, "%s: %d containers, %d created\n", m.name, m.count(), m.creates())
	}
	fmt.Fprintf(&b, "listener exits=%d\n%s", f.listener.unexpectedExits(), f.listener.log.tail(4000))
	return b.String()
}
