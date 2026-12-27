package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/agent"
	"github.com/eutelic/runnerhub/internal/agenthub"
	"github.com/eutelic/runnerhub/internal/alertwebhook"
	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/fleet"
	"github.com/eutelic/runnerhub/internal/githubrunner"
	"github.com/eutelic/runnerhub/internal/provider"
	"github.com/eutelic/runnerhub/internal/scheduler"
	"github.com/eutelic/runnerhub/internal/store"
)

const (
	oldRunnerImage = "ghcr.io/actions/actions-runner:2.337.0"
	newRunnerImage = "ghcr.io/actions/actions-runner:2.339.1"
)

func refusedResult(workerID string) agent.CommandResult {
	code := 0
	return agent.CommandResult{WorkerID: workerID, OK: true,
		State: &provider.WorkerState{State: core.WorkerFailed, ExitCode: &code, SafeDetail: core.DeprecatedRunnerDetail("2.337.0")}}
}

func refusedRunnerWorker(id string, pool core.RunnerPool, failedAt time.Time) core.Worker {
	return core.Worker{ID: id, PoolID: pool.ID, Image: pool.Image, Isolation: pool.Isolation, State: core.WorkerDeleted,
		RefusedRunnerVersion: "2.337.0", FailureReason: core.DeprecatedRunnerDetail("2.337.0"),
		CreatedAt: failedAt.Add(-10 * time.Second), FailedAt: failedAt, UpdatedAt: failedAt}
}

func TestRefusedRunnerReachesTheWorkerRecord(t *testing.T) {
	for _, state := range []core.WorkerState{core.WorkerRegistering, core.WorkerReady} {
		t.Run(string(state), func(t *testing.T) {
			st := openOutcomeStore(t)
			hub, err := agenthub.New(st, "enrollment-secret", "agent-secret-that-is-at-least-thirty-two-bytes")
			if err != nil {
				t.Fatal(err)
			}
			svc := &Service{Store: st, Hub: hub}
			now := time.Now().UTC()
			if err := st.UpsertWorker(t.Context(), core.Worker{ID: "w", HostID: "host-1", PoolID: "p", State: state, ProviderHandle: "c", CreatedAt: now, UpdatedAt: now}); err != nil {
				t.Fatal(err)
			}
			if err := svc.HandleAgentResult(t.Context(), "host-1", refusedResult("w")); err != nil {
				t.Fatal(err)
			}
			got, err := st.GetWorker(t.Context(), "w")
			if err != nil {
				t.Fatal(err)
			}
			if got.RefusedRunnerVersion != "2.337.0" || got.FailureReason != core.DeprecatedRunnerDetail("2.337.0") || got.FailedAt.IsZero() || got.ProviderDiagnostics != "" {
				t.Fatalf("worker=%+v", got)
			}
			if evidence := strings.Join(workerStartupEvidence(got), " "); !strings.Contains(evidence, "GitHub refused runner version 2.337.0") {
				t.Fatalf("MCP evidence=%q", evidence)
			}
		})
	}
}

// A job can print the message too.
func TestRefusalIsIgnoredForARunnerWithAJob(t *testing.T) {
	st := openOutcomeStore(t)
	hub, err := agenthub.New(st, "enrollment-secret", "agent-secret-that-is-at-least-thirty-two-bytes")
	if err != nil {
		t.Fatal(err)
	}
	svc := &Service{Store: st, Hub: hub}
	wk := outcomeWorker(core.WorkerBusy)
	if err := st.UpsertWorker(t.Context(), wk); err != nil {
		t.Fatal(err)
	}
	if err := svc.HandleAgentResult(t.Context(), "host-1", refusedResult(wk.ID)); err != nil {
		t.Fatal(err)
	}
	got, err := st.GetWorker(t.Context(), wk.ID)
	if err != nil || got.RefusedRunnerVersion != "" || got.FailureReason != "" {
		t.Fatalf("worker=%+v err=%v", got, err)
	}
}

func TestLateJobResultClearsRefusal(t *testing.T) {
	st := openOutcomeStore(t)
	wk := outcomeWorker(core.WorkerDeleted)
	wk.RefusedRunnerVersion, wk.FailureReason, wk.FailedAt = "2.337.0", core.DeprecatedRunnerDetail("2.337.0"), time.Now().UTC()
	if err := st.UpsertWorker(t.Context(), wk); err != nil {
		t.Fatal(err)
	}
	postScaleEvent(t, &Service{Store: st}, outcomeCompletedEvent)
	got, err := st.GetWorker(t.Context(), wk.ID)
	if err != nil || got.RefusedRunnerVersion != "" || got.FailureReason != "" || !got.FailedAt.IsZero() || got.JobResult != "succeeded" {
		t.Fatalf("worker=%+v err=%v", got, err)
	}
}

// Three short jobs print the message, and each exit is seen before GitHub's
// started event. That event shows that GitHub accepted the runners.
func TestLateStartedEventClearsRefusal(t *testing.T) {
	for _, state := range []core.WorkerState{"", core.WorkerDeleted} {
		st := openOutcomeStore(t)
		hub, err := agenthub.New(st, "enrollment-secret", "agent-secret-that-is-at-least-thirty-two-bytes")
		if err != nil {
			t.Fatal(err)
		}
		svc := &Service{Store: st, Hub: hub}
		victim := core.RunnerPool{ID: "victim", Image: newRunnerImage, Isolation: core.IsolationContainerTrusted}
		now := time.Now().UTC()
		for i := range 3 {
			id := fmt.Sprint("w", i)
			if err := st.UpsertWorker(t.Context(), core.Worker{ID: id, HostID: "host-1", PoolID: "evil", RunnerName: id, ProviderHandle: "c",
				Image: newRunnerImage, Isolation: core.IsolationContainerTrusted, State: core.WorkerRegistering, UpdatedAt: now,
				Scope:     core.GitHubScope{Kind: core.ScopeRepository, Owner: "eutelic", Repository: "runnerhub"},
				CreatedAt: now.Add(-20 * time.Second), RegistrationStartedAt: now.Add(-15 * time.Second)}); err != nil {
				t.Fatal(err)
			}
			if err := svc.HandleAgentResult(t.Context(), "host-1", refusedResult(id)); err != nil {
				t.Fatal(err)
			}
			if wk, err := st.GetWorker(t.Context(), id); err != nil {
				t.Fatal(err)
			} else if state != "" {
				wk.State = state
				if err := st.UpsertWorker(t.Context(), wk); err != nil {
					t.Fatal(err)
				}
			}
		}
		if svc.requireAcceptedRunner(t.Context(), victim, time.Now()) == nil {
			t.Fatal("three refusals do not hold the image")
		}
		for i := range 3 {
			postScaleEventStatus(svc, fmt.Sprintf(`{"poolId":"evil","runnerName":"w%d","state":"busy","repository":"eutelic/runnerhub","workflowRunId":%d,"jobId":"job-%d"}`, i, 40+i, i))
		}
		if err := svc.requireAcceptedRunner(t.Context(), victim, time.Now()); err != nil {
			t.Fatalf("still held after the jobs' started events (worker state %q): %v", state, err)
		}
	}
}

// After three refusals no path creates a worker for that image. Other images
// keep working, and a new image works at once.
func TestRefusedRunnerImageGetsNoWorkers(t *testing.T) {
	ctx := t.Context()
	st := openOutcomeStore(t)
	hub, err := agenthub.New(st, "0123456789abcdef", "0123456789abcdef0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	size := core.Resources{CPUMillis: 1000, MemoryBytes: 1 << 30}
	if _, err := hub.Enroll(ctx, "0123456789abcdef", agent.EnrollRequest{Name: "compute", Provider: "docker", Capabilities: provider.Capabilities{
		Provider: "docker", Capacity: core.Resources{CPUMillis: 8000, MemoryBytes: 8 << 30}, IsolationModes: []core.IsolationMode{core.IsolationContainerTrusted},
		Labels: map[string]string{"isolation.container-trusted": "true"}}}); err != nil {
		t.Fatal(err)
	}
	pools := map[string]core.RunnerPool{}
	save := func(id, image string) {
		pools[id] = core.RunnerPool{ID: id, Name: id, Scope: core.GitHubScope{Kind: core.ScopeRepository, Owner: "acme", Repository: id},
			Isolation: core.IsolationContainerTrusted, Resources: size, MaxConcurrency: 4, MinIdle: 1, Image: image}
		if err := st.UpsertPool(ctx, pools[id]); err != nil {
			t.Fatal(err)
		}
	}
	save("old", oldRunnerImage)
	save("other", newRunnerImage)
	svc := &Service{Store: st, Hub: hub, Catalog: apiFakeCatalog{}, Scheduler: scheduler.Scheduler{Store: st}, AdmissionFairness: true}
	handler := svc.Handler()
	call := func(method, path, body string, want int) string {
		t.Helper()
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, httptest.NewRequest(method, "/api/v1/"+path, strings.NewReader(body)))
		if w.Code != want {
			t.Fatalf("%s %s: status=%d want=%d body=%s", method, path, w.Code, want, w.Body)
		}
		return w.Body.String()
	}
	type health struct {
		PoolID        string   `json:"poolId"`
		Healthy       bool     `json:"healthy"`
		CapacityLimit int      `json:"capacityLimit"`
		WarmSlots     int      `json:"warmSlots"`
		Reasons       []string `json:"reasons"`
	}
	read := func(id string) health {
		t.Helper()
		var one health
		if err := json.Unmarshal([]byte(call(http.MethodGet, "pools/"+id+"/health", "", 200)), &one); err != nil {
			t.Fatal(err)
		}
		return one
	}
	request := func(id string) string {
		return `{"runnerName":"jit-` + id + `","githubRunnerId":11,"jitConfig":"` + encodeTestScaleJITConfig(t, 11, "jit-"+id, 1, "https://github.com/acme/"+id) + `","requireDemand":true}`
	}

	now := time.Now().UTC()
	for i, id := range []string{"r1", "r2"} {
		if err := st.UpsertWorker(ctx, refusedRunnerWorker(id, pools["old"], now.Add(time.Duration(i-3)*time.Second))); err != nil {
			t.Fatal(err)
		}
	}
	if h := read("old"); !h.Healthy || h.CapacityLimit != 4 {
		t.Fatalf("held after two refusals: %+v", h)
	}
	// Its demand is on record before the hold and must not outlive it.
	call(http.MethodPost, "pools/old/scale-admission", `{"target":1}`, 200)
	if err := st.UpsertWorker(ctx, refusedRunnerWorker("r3", pools["old"], now)); err != nil {
		t.Fatal(err)
	}
	if h := read("old"); h.Healthy || h.CapacityLimit != 0 || h.WarmSlots != 0 || !strings.Contains(strings.Join(h.Reasons, " "), "runner version 2.337.0") {
		t.Fatalf("not held after three refusals: %+v", h)
	}
	if body := call(http.MethodGet, "pools/health", "", 200); !strings.Contains(body, "GitHub refuses runner version 2.337.0") {
		t.Fatalf("batch health hides the reason: %s", body)
	}
	if body := call(http.MethodPost, "pools/old/scale-admission", `{"target":1}`, 200); !strings.Contains(body, "GitHub refuses runner version") {
		t.Fatalf("admission=%s", body)
	}
	if _, waiting := svc.admissionIntents["old"]; waiting {
		t.Fatal("the held pool keeps a turn that another pool could use")
	}
	if body := call(http.MethodPost, "pools/old/scale-workers", request("old"), 409); !strings.Contains(body, "GitHub refuses runner version") {
		t.Fatalf("scale worker=%s", body)
	}

	call(http.MethodPost, "pools/other/scale-admission", `{"target":1}`, 200)
	call(http.MethodPost, "pools/other/scale-workers", request("other"), 202)

	save("old", newRunnerImage+"-rebuilt")
	if h := read("old"); !h.Healthy || h.CapacityLimit == 0 {
		t.Fatalf("held after the image changed: %+v", h)
	}
	call(http.MethodPost, "pools/old/scale-admission", `{"target":1}`, 200)
	call(http.MethodPost, "pools/old/scale-workers", request("old"), 202)
}

func TestAutoWakeSkipsRefusedRunner(t *testing.T) {
	a := newAutoWakeTest(t)
	pool, err := a.st.GetPool(a.Context(), "big")
	if err != nil {
		t.Fatal(err)
	}
	pool.Image = oldRunnerImage
	if err := a.st.UpsertPool(a.Context(), pool); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"r1", "r2", "r3"} {
		if err := a.st.UpsertWorker(a.Context(), refusedRunnerWorker(id, pool, a.now)); err != nil {
			t.Fatal(err)
		}
	}
	a.settle()
	a.want("")
}

func TestRefusedRunnerIsOneCriticalIncident(t *testing.T) {
	f := newAlertFleet(t, 2, alertwebhook.Config{})
	f.svc.RunnerVersionWatch = &RunnerVersionWatch{known: fleet.RunnerReleases{KnownAt: f.now, Releases: []fleet.RunnerRelease{
		{Version: "2.339.1", PublishedAt: f.now.AddDate(0, 0, -6)}, {Version: "2.337.0", PublishedAt: f.now.AddDate(0, 0, -118)}}}}
	pool := core.RunnerPool{ID: "p00", Name: "pool-p00", GitHubInstallationID: 1, Image: oldRunnerImage, Isolation: core.IsolationContainerTrusted}
	if err := f.st.UpsertPool(t.Context(), pool); err != nil {
		t.Fatal(err)
	}
	for i, id := range []string{"r1", "r2", "r3"} {
		if err := f.st.UpsertWorker(t.Context(), refusedRunnerWorker(id, pool, f.now.Add(time.Duration(i)*time.Second))); err != nil {
			t.Fatal(err)
		}
	}
	f.run(15)
	open, err := f.st.ListOpenFleetAlerts(t.Context())
	if err != nil || len(open) != 1 {
		t.Fatalf("open=%+v err=%v, want only the runner version", open, err)
	}
	a := open[0]
	if a.State != "active" || a.Severity != "critical" || a.Cause != causeRunnerRefused || a.Title != "GitHub refuses runner version 2.337.0" {
		t.Fatalf("alert=%+v", a)
	}
	for _, want := range []string{"What to do: upgrade RunnerHub", "runner version 2.339.1", "Jobs stay queued", oldRunnerImage} {
		if !strings.Contains(a.Detail, want) {
			t.Errorf("detail lacks %q: %s", want, a.Detail)
		}
	}
	pool.Image = newRunnerImage
	if err := f.st.UpsertPool(t.Context(), pool); err != nil {
		t.Fatal(err)
	}
	f.run(15)
	f.wantOpen("{}")
}

func TestRunnerSupportAlertEscalates(t *testing.T) {
	f := newAlertFleet(t, 1, alertwebhook.Config{})
	pool := core.RunnerPool{ID: "p00", Name: "pool-p00", GitHubInstallationID: 1, Image: oldRunnerImage, Isolation: core.IsolationContainerTrusted}
	if err := f.st.UpsertPool(t.Context(), pool); err != nil {
		t.Fatal(err)
	}
	ends := f.now.Add(fleet.RunnerSupportWarning + 20*time.Minute)
	watch := &RunnerVersionWatch{known: fleet.RunnerReleases{KnownAt: f.now, Schedules: map[string]fleet.RunnerSchedule{"2.337.0": {KnownAt: f.now, EndsAt: ends}}}}
	f.svc.RunnerVersionWatch = watch
	f.run(15)
	f.wantOpen("{}")
	f.run(20)
	open, err := f.st.ListOpenFleetAlerts(t.Context())
	if err != nil || len(open) != 1 || open[0].Severity != "warning" || open[0].Cause != causeRunnerSupport || !strings.Contains(open[0].Detail, "Support ends on") {
		t.Fatalf("open=%+v err=%v", open, err)
	}
	id := open[0].ID

	// After a restart without a saved answer, support is unknown, not fine.
	f.svc.RunnerVersionWatch = &RunnerVersionWatch{}
	f.run(15)
	if a := f.alert(id); a.State != "active" {
		t.Fatalf("resolved without evidence: %+v", a)
	}
	f.svc.RunnerVersionWatch = watch
	f.now = ends
	f.run(15)
	if a := f.alert(id); a.State != "active" || a.Severity != "critical" || !strings.Contains(a.Title, "has ended") {
		t.Fatalf("not escalated: %+v", a)
	}
}

// An idle host still has the runner that its last jobs ran on, also if a busy
// host of the same pool ran many jobs since.
func TestHostRunnerSupportAlertOutlivesTheFailureWindow(t *testing.T) {
	f := newAlertFleet(t, 1, alertwebhook.Config{})
	pool := core.RunnerPool{ID: "p00", Name: "pool-p00", GitHubInstallationID: 1, Isolation: core.IsolationHostPersistent}
	if err := f.st.UpsertPool(t.Context(), pool); err != nil {
		t.Fatal(err)
	}
	last := f.now.Add(-10 * 24 * time.Hour)
	add := func(id, host, version string, at time.Time) {
		t.Helper()
		if err := f.st.UpsertWorker(t.Context(), core.Worker{ID: id, HostID: host, PoolID: "p00", Isolation: pool.Isolation,
			State: core.WorkerDeleted, GitHubRunnerVersion: version, CreatedAt: at, UpdatedAt: at}); err != nil {
			t.Fatal(err)
		}
	}
	for _, host := range []string{"quiet", "busy"} {
		if err := f.st.UpsertHost(t.Context(), core.Host{ID: host, Name: "lab-" + host, State: core.HostOnline, LastSeenAt: f.now}); err != nil {
			t.Fatal(err)
		}
	}
	add("w1", "quiet", "2.337.0", last)
	db, err := sql.Open("sqlite", f.path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("UPDATE workers SET updated_at=?", last.Format(time.RFC3339Nano)); err != nil {
		t.Fatal(err)
	}
	f.svc.RunnerVersionWatch = &RunnerVersionWatch{known: fleet.RunnerReleases{KnownAt: f.now,
		Schedules: map[string]fleet.RunnerSchedule{"2.337.0": {KnownAt: f.now, EndsAt: f.now.Add(48 * time.Hour)}}}}
	f.run(15)
	want := func(when string) {
		t.Helper()
		open, err := f.st.ListOpenFleetAlerts(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if !slices.ContainsFunc(open, func(a store.FleetAlert) bool {
			return a.Cause == causeRunnerSupport && a.State == "active" && strings.Contains(a.Title, "lab-quiet")
		}) {
			t.Fatalf("%s: open=%+v, want the runner of host lab-quiet", when, open)
		}
	}
	want("idle host")
	for i := range poolHistoryWorkers + 1 {
		add(fmt.Sprintf("b%02d", i), "busy", "2.339.1", f.now.Add(time.Duration(i)*time.Second))
	}
	f.run(30)
	want("after a busy host's jobs")
	view, err := f.svc.runnerVersions(t.Context(), []core.RunnerPool{pool}, []core.Host{{ID: "quiet", Name: "lab-quiet"}, {ID: "busy", Name: "lab-busy"}}, f.now)
	if err != nil || len(view.Pools) != 2 {
		t.Fatalf("dashboard=%+v, %v, want both hosts", view.Pools, err)
	}
}

// Workers that name no version, for example because the listener was offline,
// say nothing about support. Another image or version does.
func TestRunnerSupportAlertNeedsAVersionToClose(t *testing.T) {
	f := newAlertFleet(t, 1, alertwebhook.Config{})
	pool := core.RunnerPool{ID: "p00", Name: "pool-p00", GitHubInstallationID: 1, Image: "example.com/runner:latest", Isolation: core.IsolationContainerTrusted}
	add := func(id, version string) {
		t.Helper()
		if err := f.st.UpsertWorker(t.Context(), core.Worker{ID: id, PoolID: pool.ID, Image: pool.Image, Isolation: pool.Isolation,
			State: core.WorkerDeleted, GitHubRunnerVersion: version, CreatedAt: f.now, UpdatedAt: f.now}); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.st.UpsertPool(t.Context(), pool); err != nil {
		t.Fatal(err)
	}
	add("named", "2.337.0")
	dated := map[string]fleet.RunnerSchedule{"2.337.0": {KnownAt: f.now, EndsAt: f.now.Add(48 * time.Hour)}}
	watch := &RunnerVersionWatch{Schedules: &fakeSchedules{}, known: fleet.RunnerReleases{KnownAt: f.now, Schedules: dated,
		Releases: []fleet.RunnerRelease{{Version: "2.339.1", PublishedAt: f.now}}}}
	f.svc.RunnerVersionWatch = watch
	f.run(15)
	open, err := f.st.ListOpenFleetAlerts(t.Context())
	if err != nil || len(open) != 1 || open[0].Cause != causeRunnerSupport {
		t.Fatalf("open=%+v err=%v", open, err)
	}
	id := open[0].ID
	want := func(when, state string) {
		t.Helper()
		f.run(30)
		if a := f.alert(id); a.State != state {
			t.Fatalf("%s: %+v, want %s", when, a, state)
		}
	}

	db, err := sql.Open("sqlite", f.path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("UPDATE workers SET updated_at=?", time.Now().AddDate(0, 0, -10).UTC().Format(time.RFC3339Nano)); err != nil {
		t.Fatal(err)
	}
	for i := range poolHistoryWorkers + 1 {
		add(fmt.Sprintf("unnamed%02d", i), "")
	}
	want("no version", store.FleetAlertActive)

	watch.known.Schedules = nil // dropped while no pool used a known version
	f.now = f.now.Add(time.Second)
	add("named again", "2.337.0")
	want("GitHub not asked yet", store.FleetAlertActive)

	f.now = f.now.Add(time.Second)
	add("updated", "2.339.1")
	want("latest version", store.FleetAlertResolved)
}

// An estimate can be weeks too early, so it never raises a critical alert.
func TestEstimatedSupportEndIsOnlyAWarning(t *testing.T) {
	now := time.Now()
	known := fleet.RunnerReleases{KnownAt: now, Releases: []fleet.RunnerRelease{{Version: "2.338.0", PublishedAt: now.AddDate(0, 0, -100)}}}
	pools := []core.RunnerPool{{ID: "p", Image: oldRunnerImage}}
	alerts := runnerVersionAlerts(pools, nil, nil, known, now)
	if len(alerts) != 1 || alerts[0].Severity != "warning" || !strings.Contains(alerts[0].Title, "may end soon") || !strings.Contains(alerts[0].Detail, "gave RunnerHub no end date") {
		t.Fatalf("alerts=%+v", alerts)
	}
	watch := &RunnerVersionWatch{known: known, EnterpriseServer: true}
	if alerts := runnerVersionAlerts(pools, nil, nil, watch.snapshot(), now); len(alerts) != 0 {
		t.Fatalf("GitHub Enterprise Server: alerts=%+v", alerts)
	}
}

func TestRefusedHostRunnerAlertNamesTheHost(t *testing.T) {
	now := time.Now()
	pool := core.RunnerPool{ID: "n", Name: "native", Isolation: core.IsolationHostPersistent}
	wk := refusedRunnerWorker("r1", pool, now)
	wk.HostID = "h1"
	alerts := runnerVersionAlerts([]core.RunnerPool{pool}, []core.Host{{ID: "h1", Name: "lab"}, {ID: "h2", Name: "other"}}, []core.Worker{wk}, fleet.RunnerReleases{}, now)
	if len(alerts) != 1 || alerts[0].Title != "GitHub refuses runner version 2.337.0 on host lab" || !strings.Contains(alerts[0].Detail, "where host lab gets its runner") {
		t.Fatalf("alerts=%+v", alerts)
	}
}

type fakeSchedules struct {
	calls int
	ends  time.Time
	err   error
}

func (f *fakeSchedules) RunnerEndOfLife(context.Context, core.GitHubScope, string) (time.Time, error) {
	f.calls++
	return f.ends, f.err
}

var _ githubrunner.RunnerScheduleBackend = (*fakeSchedules)(nil)

func TestRunnerVersionCheckIsDailyAndSurvivesRestart(t *testing.T) {
	requests, status := 0, http.StatusOK
	github := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests++
		w.WriteHeader(status)
		_, _ = w.Write([]byte(`[{"tag_name":"v2.339.1","published_at":"2026-12-16T10:00:00Z"},{"tag_name":"v2.337.0","published_at":"2026-08-26T10:00:00Z"}]`))
	}))
	defer github.Close()
	st := openOutcomeStore(t)
	if err := st.UpsertPool(t.Context(), core.RunnerPool{ID: "p", Name: "p", Image: oldRunnerImage, Isolation: core.IsolationContainerTrusted,
		Scope: core.GitHubScope{Kind: core.ScopeRepository, Owner: "acme", Repository: "app"}}); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	schedules := &fakeSchedules{ends: now.Add(time.Hour)}
	path := filepath.Join(t.TempDir(), "runner-versions.json")
	newService := func() *Service {
		watch := &RunnerVersionWatch{Client: github.Client(), ReleasesURL: github.URL, Schedules: schedules, StatePath: path}
		watch.load()
		return &Service{Store: st, RunnerVersionWatch: watch}
	}
	check := func(svc *Service, at time.Time, want int) {
		t.Helper()
		if err := svc.checkRunnerVersions(t.Context(), at); err != nil {
			t.Fatal(err)
		}
		if requests != want || schedules.calls != want {
			t.Fatalf("%d release and %d schedule requests, want %d each", requests, schedules.calls, want)
		}
	}
	svc := newService()
	check(svc, now, 1)
	check(svc, now.Add(23*time.Hour), 1)
	svc = newService()
	check(svc, now.Add(23*time.Hour), 1)

	// After a failure it asks again hourly, but only three times until the next
	// day, and it keeps the last answer.
	status, schedules.err = http.StatusForbidden, errors.New("no access")
	check(svc, now.Add(24*time.Hour), 2)
	check(svc, now.Add(24*time.Hour+30*time.Minute), 2)
	for hour, want := range []int{3, 4, 5, 5, 5} {
		check(svc, now.Add(time.Duration(25+hour)*time.Hour), want)
	}
	svc = newService()
	check(svc, now.Add(50*time.Hour), 5)
	check(svc, now.Add(51*time.Hour), 6)
	w := httptest.NewRecorder()
	svc.versions(w, httptest.NewRequest(http.MethodGet, "/api/v1/fleet/versions", nil))
	var view struct {
		Runners struct {
			CheckEnabled bool      `json:"checkEnabled"`
			CheckedAt    time.Time `json:"checkedAt"`
			Pools        []struct {
				Version       string    `json:"version"`
				LatestVersion string    `json:"latestVersion"`
				Status        string    `json:"status"`
				SupportEndsAt time.Time `json:"supportEndsAt"`
			} `json:"pools"`
		} `json:"runners"`
	}
	if err := json.NewDecoder(w.Body).Decode(&view); err != nil || w.Code != 200 {
		t.Fatalf("status=%d err=%v", w.Code, err)
	}
	r := view.Runners
	if !r.CheckEnabled || !r.CheckedAt.Equal(now) || len(r.Pools) != 1 || r.Pools[0].Version != "2.337.0" || r.Pools[0].LatestVersion != "2.339.1" ||
		r.Pools[0].Status != fleet.RunnerSupportEnding || !r.Pools[0].SupportEndsAt.Equal(schedules.ends) {
		t.Fatalf("runners=%+v", r)
	}
}

func TestRunnerVersionCheckOffAsksNothing(t *testing.T) {
	st := openOutcomeStore(t)
	svc := &Service{Store: st}
	svc.RunRunnerVersionWatch(t.Context()) // Returns at once.
	got, err := svc.runnerVersions(t.Context(), []core.RunnerPool{{ID: "p", Image: oldRunnerImage}}, nil, time.Now())
	if err != nil || got.CheckEnabled || len(got.Pools) != 1 || got.Pools[0].Status != fleet.RunnerSupportUnknown {
		t.Fatalf("view=%+v err=%v", got, err)
	}
	if alerts := runnerVersionAlerts([]core.RunnerPool{{ID: "p", Image: oldRunnerImage}}, nil, nil, svc.RunnerVersionWatch.snapshot(), time.Now()); len(alerts) != 0 {
		t.Fatalf("alerts=%+v", alerts)
	}
}

var _ store.RecentWorkerReader = (*store.SQLite)(nil)
