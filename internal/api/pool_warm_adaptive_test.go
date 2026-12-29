package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/eutelic/runnerhub/internal/auth"
	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/scheduler"
	"github.com/eutelic/runnerhub/internal/store"
	"github.com/eutelic/runnerhub/internal/warm"
)

func adaptivePool() core.RunnerPool {
	return core.RunnerPool{ID: "p", Name: "pool", Scope: core.GitHubScope{Kind: core.ScopeRepository, Owner: "acme", Repository: "app"},
		Isolation: core.IsolationContainerTrusted, MaxConcurrency: 4, AdaptiveWarmMax: 2, RunnerGroupID: 1,
		Resources: core.Resources{CPUMillis: 500, MemoryBytes: 1 << 30}}
}

// addColdJobs stores finished jobs that each waited a minute for a new runner.
func addColdJobs(t *testing.T, db *store.SQLite, count int, last time.Time, gap time.Duration) {
	t.Helper()
	for i := range count {
		at := last.Add(-time.Duration(i) * gap)
		if err := db.UpsertWorker(t.Context(), core.Worker{
			ID: fmt.Sprintf("old-%d-%d", at.Unix(), i), PoolID: "p", RunnerName: fmt.Sprintf("old-%d-%d", at.Unix(), i), State: core.WorkerDeleted,
			QueuedAt: at.Add(-time.Second), AcquiredAt: at, CreatedAt: at, StartedAt: at.Add(time.Minute), CompletedAt: at.Add(2 * time.Minute), JobID: "1",
		}); err != nil {
			t.Fatal(err)
		}
	}
}

func adaptiveHealth(t *testing.T, svc *Service) poolWarmStatus {
	t.Helper()
	w := httptest.NewRecorder()
	svc.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/v1/pools/p/health", nil))
	var got poolWarmStatus
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || w.Code != 200 || got.WarmTarget == nil || got.Adaptive == nil {
		t.Fatalf("health: %d %v %s", w.Code, err, w.Body.String())
	}
	return got
}

func postWarmWorker(t *testing.T, svc *Service, name string, id int64) (*httptest.ResponseRecorder, core.Worker) {
	t.Helper()
	body, err := json.Marshal(createScaleWorkerRequest{Warm: true, RunnerName: name, GitHubRunnerID: id,
		JITConfig: encodeTestScaleJITConfig(t, id, name, 1, "https://github.com/acme/app")})
	if err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	svc.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/v1/pools/p/scale-workers", strings.NewReader(string(body))))
	var worker core.Worker
	_ = json.Unmarshal(w.Body.Bytes(), &worker)
	return w, worker
}

func restarted(svc *Service) *Service {
	return &Service{Store: svc.Store, Hub: svc.Hub, Catalog: svc.Catalog, Scheduler: svc.Scheduler}
}

func TestAdaptivePoolWarmsOnceAcrossControllerRestarts(t *testing.T) {
	svc, db := setupScaleJITTestService(t, adaptivePool())
	addColdJobs(t, db, 12, time.Now().Add(-90*time.Second), 5*time.Minute)

	got := adaptiveHealth(t, svc)
	if !got.WarmAllowed || *got.WarmTarget != 1 || got.WarmSlots != 1 || got.Adaptive.Mode != warm.ModeAdaptive ||
		got.MaxIdleAgeSeconds != core.DefaultWarmIdleSeconds || got.Adaptive.ColdStartSeconds == nil || *got.Adaptive.ColdStartSeconds != 60 {
		t.Fatalf("busy pool: %+v %+v", got, got.Adaptive)
	}
	w, first := postWarmWorker(t, svc, "warm", 41)
	if w.Code != http.StatusAccepted || !first.Warm {
		t.Fatalf("warm create: %d %s", w.Code, w.Body.String())
	}

	for i := range 3 {
		svc = restarted(svc)
		if got := adaptiveHealth(t, svc); !got.WarmAllowed || *got.WarmTarget != 1 || got.WarmSlots != 0 {
			t.Fatalf("restart %d: %+v", i, got)
		}
		// The listener repeats a create whose response it lost.
		if w, again := postWarmWorker(t, svc, "warm", 41); w.Code != http.StatusAccepted || again.ID != first.ID {
			t.Fatalf("restart %d: replay gave %d %s", i, w.Code, w.Body.String())
		}
		if w, _ := postWarmWorker(t, svc, "second", int64(50+i)); w.Code != http.StatusConflict {
			t.Fatalf("restart %d: duplicate warm worker: %d %s", i, w.Code, w.Body.String())
		}
	}
	workers, err := svc.listNonDeletedWorkers(t.Context())
	if err != nil || len(workers) != 1 {
		t.Fatalf("workers=%d err=%v", len(workers), err)
	}
}

// Between the raise and hold limits the target depends on what came before. A
// restart forgets that, so it is read back from the warm workers that exist.
func TestAdaptiveTargetSurvivesAControllerRestart(t *testing.T) {
	for _, held := range []bool{false, true} {
		svc, db := setupScaleJITTestService(t, adaptivePool())
		addColdJobs(t, db, 2, time.Now().Add(-90*time.Second), 25*time.Minute)
		addColdJobs(t, db, 10, time.Now().Add(-3*time.Hour), time.Hour)
		want := 0
		if held {
			want = 1
			if err := db.UpsertWorker(t.Context(), core.Worker{ID: "w", PoolID: "p", RunnerName: "warm", GitHubRunnerID: 9, Warm: true,
				State: core.WorkerReady, RegistrationObserved: true, RegisteredAt: time.Now(), CreatedAt: time.Now()}); err != nil {
				t.Fatal(err)
			}
		}
		for range 2 {
			if got := adaptiveHealth(t, svc); *got.WarmTarget != want || got.WarmSlots != 0 {
				t.Fatalf("held=%t: %+v %+v", held, got, got.Adaptive)
			}
			svc = restarted(svc)
		}
	}
}

func TestAdaptiveReserveDropsAtOnceWhenSuppressed(t *testing.T) {
	res := core.Resources{CPUMillis: 500, MemoryBytes: 1 << 30}
	rival := core.RunnerPool{ID: "rival", Name: "rival", Scope: core.GitHubScope{Kind: core.ScopeRepository, Owner: "acme", Repository: "rival"},
		Isolation: core.IsolationContainerTrusted, MaxConcurrency: 4, RunnerGroupID: 1, Resources: res}
	host := func(t *testing.T, db *store.SQLite, change func(*core.Host)) {
		t.Helper()
		hosts, err := db.ListHosts(t.Context())
		if err != nil || len(hosts) != 1 {
			t.Fatalf("hosts=%d err=%v", len(hosts), err)
		}
		change(&hosts[0])
		if err := db.UpsertHost(t.Context(), hosts[0]); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name, reason string
		suppress     func(*testing.T, *Service, *store.SQLite)
	}{
		{"maintenance", "maintenance", func(t *testing.T, _ *Service, db *store.SQLite) {
			if err := db.SetMaintenance(t.Context(), store.MaintenanceState{Paused: true}); err != nil {
				t.Fatal(err)
			}
		}},
		{"contention", "waiting for room", func(_ *testing.T, svc *Service, _ *store.SQLite) {
			svc.workerScheduleMu.Lock()
			svc.recordAdmissionIntent("rival", 1, time.Now())
			svc.workerScheduleMu.Unlock()
		}},
		{"drain", "draining", func(t *testing.T, _ *Service, db *store.SQLite) {
			host(t, db, func(h *core.Host) { h.State = core.HostDraining })
		}},
		{"sleeping host", "No compatible host is awake", func(t *testing.T, _ *Service, db *store.SQLite) {
			host(t, db, func(h *core.Host) { h.LastSeenAt = time.Now().Add(-2 * time.Minute) })
		}},
		{"host turned off by hand", "No compatible host is awake", func(t *testing.T, _ *Service, db *store.SQLite) {
			host(t, db, func(h *core.Host) { h.State = core.HostOffline })
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, db := setupScaleJITTestService(t, adaptivePool(), rival)
			addColdJobs(t, db, 12, time.Now().Add(-90*time.Second), 5*time.Minute)
			if got := adaptiveHealth(t, svc); *got.WarmTarget != 1 {
				t.Fatalf("before: %+v %+v", got, got.Adaptive)
			}
			tc.suppress(t, svc, db)
			got := adaptiveHealth(t, svc)
			if got.WarmAllowed || *got.WarmTarget != 0 || got.WarmSlots != 0 || !strings.Contains(got.WarmBlockedReason, tc.reason) {
				t.Fatalf("suppressed: %+v %+v", got, got.Adaptive)
			}
			if w, _ := postWarmWorker(t, svc, "warm", 41); w.Code == http.StatusAccepted {
				t.Fatal("a suppressed reserve accepted a warm worker")
			}
		})
	}
}

func TestAdaptivePoolWithoutDataKeepsTheFixedReserve(t *testing.T) {
	for _, minIdle := range []int{0, 1} {
		pool := adaptivePool()
		pool.MinIdle = minIdle
		svc, _ := setupScaleJITTestService(t, pool)
		if got := adaptiveHealth(t, svc); *got.WarmTarget != minIdle || got.WarmAllowed != (minIdle > 0) || got.Adaptive.Mode != warm.ModeStatic {
			t.Fatalf("minIdle=%d: %+v %+v", minIdle, got, got.Adaptive)
		}
	}
}

// The fixed settings must not even read the history.
func TestFixedPoolsDoNotUseTheAdaptivePolicy(t *testing.T) {
	for _, minIdle := range []int{0, 1} {
		pool := adaptivePool()
		pool.AdaptiveWarmMax, pool.MinIdle = 0, minIdle
		svc, db := setupScaleJITTestService(t, pool)
		addColdJobs(t, db, 60, time.Now().Add(-90*time.Second), time.Minute)
		hosts, workers, err := db.PlacementSnapshot(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		now := time.Now()
		got := svc.poolWarmStatus(t.Context(), pool, nil, hosts, workers, nil, false, now)
		if got != warmStatus(pool, nil, hosts, workers, map[string]scheduler.AdmissionDemand{}, false, now) || got.WarmTarget != nil || got.WarmSlots != minIdle || svc.adaptiveWarm.history != nil {
			t.Fatalf("minIdle=%d: %+v", minIdle, got)
		}
	}
}

func TestAdaptiveWarmMaxIsAdminOnlyAndBounded(t *testing.T) {
	db, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	pool := adaptivePool()
	pool.AdaptiveWarmMax, pool.Labels, pool.GitHubInstallationID = 0, []string{"runnerhub"}, 3
	if err := db.UpsertPool(t.Context(), pool); err != nil {
		t.Fatal(err)
	}
	svc := &Service{Store: db, Catalog: apiFakeCatalog{}, Auth: auth.New(auth.Config{APIKeys: auth.ParseKeys("admin:admin,operator:operator")})}
	for _, tc := range []struct {
		body, token      string
		status, adaptive int
	}{
		{`{"adaptiveWarmMax":1}`, "operator", 403, 0},
		{`{"adaptiveWarmMax":3}`, "admin", 400, 0},
		{`{"adaptiveWarmMax":-1}`, "admin", 400, 0},
		{`{"adaptiveWarmMax":1,"minIdle":2}`, "admin", 400, 0},
		{`{"adaptiveWarmMax":2,"minIdle":1}`, "admin", 200, 2},
		{`{"autoTuneResources":true}`, "operator", 200, 2},
		{`{"adaptiveWarmMax":0}`, "operator", 403, 2},
		{`{"adaptiveWarmMax":0,"minIdle":0}`, "admin", 200, 0},
	} {
		req := httptest.NewRequest(http.MethodPatch, "/api/v1/pools/p/resources", strings.NewReader(tc.body))
		req.Header.Set("Authorization", "Bearer "+tc.token)
		w := httptest.NewRecorder()
		svc.Handler().ServeHTTP(w, req)
		got, err := db.GetPool(t.Context(), "p")
		if err != nil || w.Code != tc.status || got.AdaptiveWarmMax != tc.adaptive {
			t.Fatalf("PATCH %s as %s: %d %s, stored %d, err %v", tc.body, tc.token, w.Code, w.Body.String(), got.AdaptiveWarmMax, err)
		}
	}
	// An upsert that leaves the field out must not switch the policy off.
	pool.AdaptiveWarmMax = 2
	if err := db.UpsertPool(t.Context(), pool); err != nil {
		t.Fatal(err)
	}
	pool.AdaptiveWarmMax = 0
	body, err := json.Marshal(pool)
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/v1/pools", strings.NewReader(string(body)))
	req.Header.Set("Authorization", "Bearer operator")
	w := httptest.NewRecorder()
	svc.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusForbidden {
		t.Fatalf("operator upsert: %d %s", w.Code, w.Body.String())
	}
}

func TestWarmUsageSeparatesWarmAndColdStarts(t *testing.T) {
	now := time.Date(2026, 1, 5, 12, 0, 0, 0, time.UTC)
	ago := func(d time.Duration) time.Time { return now.Add(-d) }
	workers := []core.Worker{
		// Idle for 20 minutes, then used.
		{Warm: true, CreatedAt: ago(61 * time.Minute), RegistrationObserved: true, RegisteredAt: ago(time.Hour), AcquiredAt: ago(40 * time.Minute), StartedAt: ago(39 * time.Minute)},
		// The job came while the warm runner was still starting.
		{Warm: true, CreatedAt: ago(10 * time.Minute), RegistrationObserved: true, RegisteredAt: ago(9 * time.Minute), AcquiredAt: ago(570 * time.Second), StartedAt: ago(9 * time.Minute)},
		// Created for a waiting job.
		{CreatedAt: ago(5 * time.Minute), AcquiredAt: ago(6 * time.Minute), StartedAt: ago(4 * time.Minute)},
		// Created before the job, but its registration was never observed.
		{CreatedAt: ago(30 * time.Minute), QueuedAt: ago(20 * time.Minute), StartedAt: ago(19 * time.Minute)},
		// No arrival time.
		{CreatedAt: ago(30 * time.Minute), StartedAt: ago(19 * time.Minute)},
		// Retired unused after 30 minutes, and one still waiting for 5.
		{Warm: true, State: core.WorkerDeleted, CreatedAt: ago(121 * time.Minute), RegistrationObserved: true, RegisteredAt: ago(2 * time.Hour), CompletedAt: ago(90 * time.Minute), JobResult: "idle-removed"},
		{Warm: true, State: core.WorkerReady, GitHubRunnerID: 1, CreatedAt: ago(6 * time.Minute), RegistrationObserved: true, RegisteredAt: ago(5 * time.Minute)},
		// Idle since before the window: only the hour inside it counts.
		{Warm: true, CreatedAt: ago(30 * time.Hour), RegistrationObserved: true, RegisteredAt: ago(30 * time.Hour), AcquiredAt: ago(23 * time.Hour), StartedAt: ago(23 * time.Hour)},
		// Created for a job that was cancelled, idle for 10 minutes, then used.
		{CreatedAt: ago(50 * time.Minute), RegistrationObserved: true, RegisteredAt: ago(49 * time.Minute), AcquiredAt: ago(39 * time.Minute), StartedAt: ago(38 * time.Minute)},
		// Created for a waiting job: it was never idle.
		{CreatedAt: ago(5 * time.Minute), RegistrationObserved: true, RegisteredAt: ago(4 * time.Minute), AcquiredAt: ago(6 * time.Minute), StartedAt: ago(4 * time.Minute)},
		// The start was never reported. Only the 2 minutes before the job count,
		// and nothing does if the time of the job is unknown.
		{Warm: true, State: core.WorkerDeleted, CreatedAt: ago(31 * time.Minute), RegistrationObserved: true, RegisteredAt: ago(30 * time.Minute), AcquiredAt: ago(28 * time.Minute), JobID: "7", CompletedAt: ago(3 * time.Minute)},
		{Warm: true, State: core.WorkerDeleted, CreatedAt: ago(31 * time.Minute), RegistrationObserved: true, RegisteredAt: ago(30 * time.Minute), JobID: "8", CompletedAt: ago(3 * time.Minute)},
		{PoolID: "other", CreatedAt: ago(5 * time.Minute), AcquiredAt: ago(6 * time.Minute), StartedAt: ago(4 * time.Minute)},
	}
	for i := range workers {
		if workers[i].PoolID == "" {
			workers[i].PoolID = "p"
		}
	}
	got := summarizeWarmUsage("p", workers, now)
	if got.StartedJobs != 8 || got.ServedWarm != 3 || got.ServedCold != 3 || got.ServedUnknown != 2 || got.IdleRunnerMinutes != 20+30+5+60+10+2 {
		t.Fatalf("usage: %+v", got)
	}
	if got.EstimatedSecondsSaved == nil || *got.EstimatedSecondsSaved != 180 {
		t.Fatalf("saved: %+v", got.EstimatedSecondsSaved)
	}
}

// A job's start is estimated if it was not reported before the job ended. The
// estimate is the earliest possible start.
func TestAdaptiveHistoryWithEstimatedStarts(t *testing.T) {
	now := time.Date(2026, 1, 5, 12, 0, 0, 0, time.UTC)
	ago := func(minutes int) time.Time { return now.Add(-time.Duration(minutes) * time.Minute) }
	for _, tc := range []struct {
		name            string
		worker          core.Worker
		arrival         time.Time
		coldStart, idle time.Duration
	}{
		// Idle for 20 minutes: the job counts once, when it arrived.
		{"warm runner", core.Worker{RegistrationObserved: true, CreatedAt: ago(31), RegisteredAt: ago(30), AcquiredAt: ago(10)}, ago(10), time.Minute, 20 * time.Minute},
		// The registration time here comes from the job's own report.
		{"created for the job", core.Worker{CreatedAt: ago(10), RegisteredAt: ago(9), AcquiredAt: ago(11)}, ago(11), 0, 0},
		{"created for the job, registration seen", core.Worker{RegistrationObserved: true, CreatedAt: ago(10), RegisteredAt: ago(8), AcquiredAt: ago(11)}, ago(11), 2 * time.Minute, 0},
		// The estimate is the registration, which says nothing about the job.
		{"no arrival time", core.Worker{RegistrationObserved: true, CreatedAt: ago(31), RegisteredAt: ago(30)}, time.Time{}, time.Minute, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := tc.worker
			w.PoolID, w.JobID, w.JobResult, w.CompletedAt = "p", "7", "succeeded", ago(5)
			w.SettleJobStart(time.Time{})
			if !w.StartedAtEstimated {
				t.Fatalf("start not estimated: %+v", w)
			}
			var history warmHistory
			history.add(w, now)
			var arrivals []time.Time
			if !tc.arrival.IsZero() {
				arrivals = []time.Time{tc.arrival}
			}
			var coldStarts []time.Duration
			if tc.coldStart != 0 {
				coldStarts = []time.Duration{tc.coldStart}
			}
			if !slices.Equal(history.arrivals, arrivals) || !slices.Equal(history.coldStarts, coldStarts) {
				t.Errorf("history: %+v", history)
			}
			if got := summarizeWarmUsage("p", []core.Worker{w}, now); got.StartedJobs != 1 || got.IdleRunnerMinutes != tc.idle.Minutes() {
				t.Errorf("usage: %+v", got)
			}
		})
	}
}

// historyStore watches the read of the job history.
type historyStore struct {
	*store.SQLite
	read func(context.Context) error
}

func (h historyStore) ScanPoolWorkers(ctx context.Context, poolID string, cutoff time.Time, visit func(core.Worker, time.Time) bool) error {
	if err := h.read(ctx); err != nil {
		return err
	}
	return h.SQLite.ScanPoolWorkers(ctx, poolID, cutoff, visit)
}

// heldReserve has one warm runner and a history that keeps it but would not add it.
func heldReserve(t *testing.T) (*Service, *store.SQLite, func(context.Context, time.Time) poolWarmStatus) {
	t.Helper()
	pool := adaptivePool()
	svc, db := setupScaleJITTestService(t, pool)
	now := time.Now()
	addColdJobs(t, db, 2, now.Add(-90*time.Second), 25*time.Minute)
	addColdJobs(t, db, 10, now.Add(-3*time.Hour), time.Hour)
	if err := db.UpsertWorker(t.Context(), core.Worker{ID: "w", PoolID: "p", RunnerName: "warm", GitHubRunnerID: 9, Warm: true,
		State: core.WorkerReady, RegistrationObserved: true, RegisteredAt: now, CreatedAt: now}); err != nil {
		t.Fatal(err)
	}
	hosts, workers, err := db.PlacementSnapshot(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return svc, db, func(ctx context.Context, at time.Time) poolWarmStatus {
		for i := range hosts {
			hosts[i].LastSeenAt = at
		}
		return svc.poolWarmStatus(ctx, pool, []core.RunnerPool{pool}, hosts, workers, nil, false, at)
	}
}

func TestAdaptiveHistoryReadOutlivesItsCaller(t *testing.T) {
	_, _, status := heldReserve(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if got := status(ctx, time.Now()); *got.WarmTarget != 1 || got.Adaptive.Mode != warm.ModeAdaptive {
		t.Fatalf("a caller that went away ended the read: %+v %+v", got, got.Adaptive)
	}
}

func TestAdaptiveReserveSurvivesAFailedFirstRead(t *testing.T) {
	svc, db, status := heldReserve(t)
	fail := errors.New("database is locked")
	svc.Store = historyStore{db, func(context.Context) error { return fail }}
	now := time.Now()
	got := status(t.Context(), now)
	if !got.WarmAllowed || *got.WarmTarget != 1 || got.WarmSlots != 0 || !strings.Contains(got.Adaptive.Reason, "not been read") || len(svc.adaptiveWarm.states) != 0 {
		t.Fatalf("failed read: %+v %+v", got, got.Adaptive)
	}
	fail = nil
	if got = status(t.Context(), now.Add(warmHistoryTTL)); *got.WarmTarget != 1 || got.Adaptive.Mode != warm.ModeAdaptive {
		t.Fatalf("after recovery: %+v %+v", got, got.Adaptive)
	}
	// A later failure keeps the history that is there.
	fail = errors.New("database is locked")
	if got = status(t.Context(), now.Add(2*warmHistoryTTL)); *got.WarmTarget != 1 || got.Adaptive.Mode != warm.ModeAdaptive {
		t.Fatalf("later failure: %+v %+v", got, got.Adaptive)
	}
}

// A create may be the first request after a restart.
func TestWarmCreateReadsHistoryOutsideTheSchedulingLock(t *testing.T) {
	svc, db := setupScaleJITTestService(t, adaptivePool())
	addColdJobs(t, db, 12, time.Now().Add(-90*time.Second), 5*time.Minute)
	reads := 0
	svc.Store = historyStore{db, func(context.Context) error {
		reads++
		if !svc.workerScheduleMu.TryLock() {
			t.Error("the history was read under the scheduling lock")
			return nil
		}
		svc.workerScheduleMu.Unlock()
		return nil
	}}
	if w, _ := postWarmWorker(t, svc, "warm", 41); w.Code != http.StatusAccepted || reads != 1 {
		t.Fatalf("create: %d %s after %d reads", w.Code, w.Body.String(), reads)
	}
}

func TestTurningTheAdaptivePolicyOffForgetsItsState(t *testing.T) {
	pool := adaptivePool()
	svc, db := setupScaleJITTestService(t, pool)
	now := time.Now()
	addColdJobs(t, db, 2, now.Add(-90*time.Second), 25*time.Minute)
	addColdJobs(t, db, 10, now.Add(-3*time.Hour), time.Hour)
	svc.adaptiveWarm.states = map[string]warm.State{"p": {Target: 1}}
	if got := adaptiveHealth(t, svc); *got.WarmTarget != 1 {
		t.Fatalf("held: %+v", got.Adaptive)
	}
	for _, limit := range []int{0, 2} {
		pool.AdaptiveWarmMax = limit
		if err := db.UpsertPool(t.Context(), pool); err != nil {
			t.Fatal(err)
		}
		w := httptest.NewRecorder()
		svc.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/v1/pools/p/health", nil))
	}
	if got := adaptiveHealth(t, svc); *got.WarmTarget != 0 {
		t.Fatalf("the old target came back: %+v", got.Adaptive)
	}
}

func TestOrganizationPoolEditKeepsAdaptivePolicyAndListenerGetsItsCeiling(t *testing.T) {
	db, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	pool := sharedPool()
	pool.AdaptiveWarmMax = 2
	if err := db.UpsertPool(t.Context(), pool); err != nil {
		t.Fatal(err)
	}
	svc := &Service{Store: db, GitHubAuth: newPreflightGitHubManager(t, orgDiscovery), Catalog: sharedCatalog()}
	orgRequest(t, svc, orgRoute, strings.Replace(orgEnable, `"enabled":true`, `"maxConcurrency":4,"enabled":true`, 1), http.StatusAccepted)
	got, err := db.GetPool(t.Context(), pool.ID)
	if err != nil || got.MaxConcurrency != 4 || got.AdaptiveWarmMax != 2 || got.MinIdle != 0 {
		t.Fatalf("edit changed the policy: %+v err=%v", got, err)
	}
	// The listener keeps at most this many. Zero would leave the policy without effect.
	if cfg := orgConfigs(t, svc, 1)[0]; cfg.MinRunners != 2 {
		t.Fatalf("listener minimum: %+v", cfg)
	}
}

// The policy reads the history of adaptive pools only, one pool at a time.
func TestAdaptiveHistoryIsReadPerPool(t *testing.T) {
	second, fixed := adaptivePool(), adaptivePool()
	second.ID, second.Name, second.Scope.Repository = "second", "second", "second"
	fixed.ID, fixed.Name, fixed.Scope.Repository, fixed.AdaptiveWarmMax, fixed.MinIdle = "fixed", "fixed", "fixed", 0, 1
	svc, db := setupScaleJITTestService(t, adaptivePool(), second, fixed)
	addColdJobs(t, db, 12, time.Now().Add(-90*time.Second), 5*time.Minute)
	reads, limits := 0, map[time.Time]bool{}
	svc.Store = historyStore{db, func(ctx context.Context) error {
		reads++
		limit, _ := ctx.Deadline()
		limits[limit] = true
		return nil
	}}
	for range 2 {
		w := httptest.NewRecorder()
		svc.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/v1/pools/health", nil))
		var got []struct {
			PoolID string `json:"poolId"`
			poolWarmStatus
		}
		if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || w.Code != 200 || len(got) != 3 {
			t.Fatalf("health: %d %v %s", w.Code, err, w.Body)
		}
		for _, pool := range got {
			switch {
			case pool.PoolID == "fixed":
				if pool.Adaptive != nil {
					t.Fatalf("fixed pool: %+v", pool)
				}
			case pool.Adaptive == nil || pool.Adaptive.Jobs != map[string]int{"p": 12, "second": 0}[pool.PoolID]:
				t.Fatalf("%s: %+v", pool.PoolID, pool.Adaptive)
			}
		}
	}
	if reads != 2 || len(limits) != 1 || limits[time.Time{}] {
		t.Fatalf("%d reads until %v, want one for each adaptive pool in one time limit", reads, limits)
	}
}

// GitHub refuses the runner image, so replacing its warm runners would never end.
func TestAdaptiveReserveDoesNotReplaceRefusedRunners(t *testing.T) {
	pool := adaptivePool()
	pool.Image = oldRunnerImage
	svc, db := setupScaleJITTestService(t, pool)
	addColdJobs(t, db, 12, time.Now().Add(-90*time.Second), 5*time.Minute)
	refuse := func(at time.Time) {
		t.Helper()
		for i := range 3 {
			if err := db.UpsertWorker(t.Context(), refusedRunnerWorker(fmt.Sprint("r", i), pool, at)); err != nil {
				t.Fatal(err)
			}
		}
	}
	recommended := func() poolWarmStatus {
		t.Helper()
		w := httptest.NewRecorder()
		svc.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/v1/pools/p/recommendation", nil))
		var got struct {
			WarmStatus poolWarmStatus `json:"warmStatus"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || w.Code != 200 || got.WarmStatus.Adaptive == nil {
			t.Fatalf("recommendation: %d %v %s", w.Code, err, w.Body)
		}
		return got.WarmStatus
	}
	held := func(when string) {
		t.Helper()
		for name, got := range map[string]poolWarmStatus{"health": adaptiveHealth(t, svc), "recommendation": recommended()} {
			// The target stays, or the listener would retire the runner under test.
			if got.WarmSlots != 0 || !got.WarmAllowed || *got.WarmTarget != 1 || !strings.Contains(got.Adaptive.Reason, "GitHub refuses runner version 2.337.0") {
				t.Fatalf("%s, %s: %+v %+v", when, name, got, got.Adaptive)
			}
		}
		if w, _ := postWarmWorker(t, svc, "another", 42); w.Code != http.StatusConflict {
			t.Fatalf("%s: warm create gave %d %s", when, w.Code, w.Body)
		}
	}
	refuse(time.Now())
	held("after three refusals")

	// Once the image has rested, one warm runner tests it.
	refuse(time.Now().Add(-core.RunnerRefusalRetry))
	if got := adaptiveHealth(t, svc); got.WarmSlots != 1 {
		t.Fatalf("retry due: %+v %+v", got, got.Adaptive)
	}
	if w, _ := postWarmWorker(t, svc, "test", 41); w.Code != http.StatusAccepted {
		t.Fatalf("test worker: %d %s", w.Code, w.Body)
	}
	held("while one runner tests")
}

// A host can supply the refused runner itself. It is awake all the same.
func TestAdaptiveTargetIgnoresARefusedHostRunner(t *testing.T) {
	now, pool := time.Now(), adaptivePool()
	host := core.Host{ID: "h", State: core.HostOnline, LastSeenAt: now, Provider: "docker",
		Tags: map[string]string{"isolation.container-trusted": "true"}, Capacity: core.Resources{CPUMillis: 4000, MemoryBytes: 8 << 30}}
	if !hasAwakeHost(pool, []core.Host{host}, now) {
		t.Fatal("the fixture's host cannot serve the pool")
	}
	host.HeldRunners = map[core.IsolationMode]string{pool.Isolation: "GitHub refuses it"}
	if !hasAwakeHost(pool, []core.Host{host}, now) || host.HeldRunners == nil {
		t.Fatalf("a held runner counts as a sleeping host: %+v", host)
	}
}

// An adaptive warm runner uses up the pool's admission turn like any other.
func TestAdaptiveWarmRunnersCountTowardTheAdmissionWeight(t *testing.T) {
	pool := adaptivePool()
	pool.AdmissionWeight = 2
	svc, db := setupScaleJITTestService(t, pool)
	svc.AdmissionFairness = true
	addColdJobs(t, db, 12, time.Now().Add(-90*time.Second), 5*time.Minute)
	since := time.Now().Add(-time.Minute)
	svc.recordAdmissionIntent("p", 3, since)
	if w, _ := postWarmWorker(t, svc, "warm", 41); w.Code != http.StatusAccepted {
		t.Fatalf("warm create: %d %s", w.Code, w.Body)
	}
	if got := svc.admissionIntents["p"]; got.admitted != 1 || !got.WaitingSince.Equal(since) {
		t.Fatalf("turn after one of two workers: %+v", got)
	}
}

// Room that is kept for a large job is not for adaptive warm runners, even if
// enough is free for one now.
func TestAdaptiveReserveLeavesRoomForALargeJob(t *testing.T) {
	big := core.RunnerPool{ID: "big", Name: "big", Scope: core.GitHubScope{Kind: core.ScopeRepository, Owner: "acme", Repository: "big"},
		Isolation: core.IsolationContainerTrusted, MaxConcurrency: 1, RunnerGroupID: 1}
	svc, db := setupScaleJITTestService(t, adaptivePool(), big)
	hosts, err := db.ListHosts(t.Context())
	if err != nil || len(hosts) != 1 {
		t.Fatalf("hosts=%d err=%v", len(hosts), err)
	}
	big.Resources = core.Resources{CPUMillis: hosts[0].Capacity.CPUMillis, MemoryBytes: 1 << 30}
	if err := db.UpsertPool(t.Context(), big); err != nil {
		t.Fatal(err)
	}
	addColdJobs(t, db, 12, time.Now().Add(-90*time.Second), 5*time.Minute)
	// A running job leaves too little for the large one.
	if err := db.UpsertWorker(t.Context(), core.Worker{ID: "busy", PoolID: "p", HostID: hosts[0].ID, State: core.WorkerBusy,
		Resources: core.Resources{CPUMillis: 500, MemoryBytes: 1 << 30}, CreatedAt: time.Now(), UpdatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if got := adaptiveHealth(t, svc); got.WarmSlots != 1 {
		t.Fatalf("before the large job: %+v %+v", got, got.Adaptive)
	}
	svc.admissionIntents = map[string]admissionIntent{"big": {expires: time.Now().Add(time.Minute),
		AdmissionDemand: scheduler.AdmissionDemand{Target: 1, WaitingSince: time.Now().Add(-11 * time.Minute)}}}
	if got := adaptiveHealth(t, svc); got.WarmAllowed || got.WarmSlots != 0 {
		t.Fatalf("a large job waits: %+v %+v", got, got.Adaptive)
	}
	if w, _ := postWarmWorker(t, svc, "warm", 41); w.Code != http.StatusConflict {
		t.Fatalf("warm create: %d %s", w.Code, w.Body)
	}
}

// When the time limit is over, the pools that had no turn may be read at once.
func TestAdaptiveHistoryStopsAtItsTimeLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		reads := 0
		svc := &Service{Store: historyStore{nil, func(ctx context.Context) error {
			reads++
			<-ctx.Done()
			return ctx.Err()
		}}}
		first, second := adaptivePool(), adaptivePool()
		second.ID = "second"
		start := time.Now()
		for want := 1; want <= 2; want++ {
			svc.refreshWarmHistory(t.Context(), start, first, second)
			if took := time.Since(start); reads != want || took != time.Duration(want)*warmHistoryTimeout {
				t.Fatalf("%d reads in %s, want %d", reads, took, want)
			}
		}
		if len(svc.adaptiveWarm.readAt) != 2 {
			t.Fatalf("tried %v", svc.adaptiveWarm.readAt)
		}
	})
}

// Hosts report while a slow history read runs. Their older records would look
// silent afterwards, and the target would drop to zero.
func TestSlowHistoryReadDoesNotMakeHostsLookSilent(t *testing.T) {
	for _, path := range []string{"/api/v1/pools/p/recommendation", "/api/v1/pools/recommendations"} {
		svc, db := setupScaleJITTestService(t, adaptivePool())
		addColdJobs(t, db, 12, time.Now().Add(-90*time.Second), 5*time.Minute)
		seen := func(at time.Time) error {
			hosts, err := db.ListHosts(t.Context())
			if err != nil || len(hosts) != 1 {
				return fmt.Errorf("%d hosts, %w", len(hosts), err)
			}
			hosts[0].LastSeenAt = at
			return db.UpsertHost(t.Context(), hosts[0])
		}
		if err := seen(time.Now().Add(-2 * time.Minute)); err != nil {
			t.Fatal(err)
		}
		svc.Store = historyStore{db, func(context.Context) error { return seen(time.Now()) }}
		w := httptest.NewRecorder()
		svc.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
		if got := svc.adaptiveWarm.states["p"].Target; w.Code != http.StatusOK || got != 1 {
			t.Errorf("%s: %d, target %d", path, w.Code, got)
		}
	}
}

func TestRetryingRunnerStartsDoesNotHideQueuedWorkFromIdleSleep(t *testing.T) {
	now, pool := time.Now(), adaptivePool()
	pool.Image = "runner:1"
	key := core.RunnerStartKey{PoolID: pool.ID, Image: pool.Image, Isolation: pool.Isolation}
	host := core.Host{ID: "h", State: core.HostOnline, LastSeenAt: now, Provider: "docker",
		Tags: map[string]string{"isolation.container-trusted": "true"}, Capacity: core.Resources{CPUMillis: 4000, MemoryBytes: 8 << 30},
		RunnerStartRetries: map[core.RunnerStartKey]time.Time{key: now.Add(time.Minute)}}
	hosts := []core.Host{host}
	if !hasAwakeHost(pool, hosts, now) {
		t.Fatal("a retry delay counted as a sleeping host")
	}
	s := &Service{scaleSetStatuses: map[string]scaleSetStatusResponse{
		pool.ID: {State: "ready", UpdatedAt: now, Jobs: &listenerJobs{Available: 1, ObservedAt: now}},
	}}
	view := sleepView{now: now, hosts: hosts, pools: []core.RunnerPool{pool}}
	if hold := s.demandHold(host, view); !strings.Contains(hold, "jobs are queued") {
		t.Fatalf("host could sleep while waiting to retry: %q", hold)
	}
}
