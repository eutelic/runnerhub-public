package api

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/agent"
	"github.com/eutelic/runnerhub/internal/agenthub"
	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/fleet"
	"github.com/eutelic/runnerhub/internal/scheduler"
)

var wakeSize = core.Resources{CPUMillis: 1000, MemoryBytes: 1 << 30}

type autoWakeTest struct {
	wakeTest
	// jobs is GitHub's count of available jobs by pool, as the listeners report
	// it. A pool without an entry has a listener that does not say.
	jobs map[string]int
	// observedAgo is the age of those counts.
	observedAgo time.Duration
	now         time.Time
}

// newAutoWakeTest has one pool with queued jobs and one sleeping host, nas,
// that opted in and has room for two workers. pi, awake, has no capacity.
func newAutoWakeTest(t *testing.T) *autoWakeTest {
	a := &autoWakeTest{wakeTest: newWakeTest(t), jobs: map[string]int{"big": 1}, now: time.Now().UTC()}
	a.svc.WakeTimeout = 3 * time.Minute
	a.pool("big", "big", nil)
	a.edit("nas", func(h *core.Host) {
		h.Capacity = core.Resources{CPUMillis: 2000, MemoryBytes: 2 << 30}
		h.WakeSettings = &core.WakeSettings{MAC: "00:11:22:aa:bb:cc", ViaHostID: "pi", AutoWake: true}
	})
	return a
}

func (a *autoWakeTest) pool(id, label string, selector map[string]string) {
	a.Helper()
	if err := a.st.UpsertPool(a.Context(), core.RunnerPool{ID: id, Name: id, Scope: core.GitHubScope{Kind: core.ScopeRepository, Owner: "acme", Repository: "app"},
		Labels: []string{"self-hosted", label}, HostSelector: selector, Isolation: core.IsolationContainerTrusted, Resources: wakeSize, MaxConcurrency: 10}); err != nil {
		a.Fatal(err)
	}
}

func (a *autoWakeTest) addHost(id string, state core.HostState, auto bool, workers int64) {
	a.Helper()
	h := core.Host{ID: id, Name: id, Provider: "docker", State: state, LastSeenAt: a.now,
		Capacity: core.Resources{CPUMillis: 1000 * workers, MemoryBytes: workers << 30}}
	if auto {
		h.WakeSettings = &core.WakeSettings{MAC: "00:11:22:aa:bb:dd", ViaHostID: "pi", AutoWake: true}
	}
	if err := a.st.UpsertHost(a.Context(), h); err != nil {
		a.Fatal(err)
	}
}

// pass runs one pass after d, with pi, its listeners and any awake hosts fresh.
func (a *autoWakeTest) pass(d time.Duration) bool {
	a.Helper()
	a.now = a.now.Add(d)
	hosts, err := a.st.ListHosts(a.Context())
	if err != nil {
		a.Fatal(err)
	}
	for _, h := range hosts {
		if h.State == core.HostOnline && (h.ID != "pi" || !a.piSilent()) {
			a.edit(h.ID, func(h *core.Host) { h.LastSeenAt = a.now })
		}
	}
	pools, err := a.st.ListPools(a.Context())
	if err != nil {
		a.Fatal(err)
	}
	a.svc.scaleSetStatuses = map[string]scaleSetStatusResponse{}
	for _, p := range pools {
		a.svc.scaleSetStatuses[p.ID] = scaleSetStatusResponse{PoolID: p.ID, State: "ready", UpdatedAt: a.now}
		if n, ok := a.jobs[p.ID]; ok {
			status := a.svc.scaleSetStatuses[p.ID]
			status.Jobs = &listenerJobs{Available: n, ObservedAt: a.now.Add(-a.observedAgo)}
			a.svc.scaleSetStatuses[p.ID] = status
		}
	}
	waiting, err := a.svc.autoWakePass(a.Context(), a.now)
	if err != nil {
		a.Fatal(err)
	}
	return waiting
}

// settleUnready is settle with a listener that is reconnecting. Its last count
// is still on record.
func (a *autoWakeTest) settleUnready() {
	a.Helper()
	for range 3 {
		a.now = a.now.Add(time.Minute)
		a.svc.scaleSetStatuses = map[string]scaleSetStatusResponse{"big": {PoolID: "big", State: "backing_off", UpdatedAt: a.now, Jobs: &listenerJobs{Available: 1, ObservedAt: a.now}}}
		if _, err := a.svc.autoWakePass(a.Context(), a.now); err != nil {
			a.Fatal(err)
		}
	}
}

func (a *autoWakeTest) piSilent() bool { return a.host("pi").AgentVersion == "silent" }

// settle runs two passes, so that lasting demand is acted on.
func (a *autoWakeTest) settle() {
	a.Helper()
	a.pass(time.Minute)
	a.pass(autoWakeGrace)
}

// waking lists the hosts with a wake attempt in progress.
func (a *autoWakeTest) waking() string {
	a.Helper()
	hosts, err := a.st.ListHosts(a.Context())
	if err != nil {
		a.Fatal(err)
	}
	var ids []string
	for _, h := range hosts {
		if h.WakeState(a.now) == core.WakeWaking {
			ids = append(ids, h.ID)
		}
	}
	slices.Sort(ids)
	return strings.Join(ids, ",")
}

func (a *autoWakeTest) want(waking string) {
	a.Helper()
	if got := a.waking(); got != waking {
		a.Fatalf("waking %q, want %q", got, waking)
	}
}

func (a *autoWakeTest) admission(pool string) *scheduler.PoolAdmission {
	a.Helper()
	hosts, workers, err := a.st.PlacementSnapshot(a.Context())
	if err != nil {
		a.Fatal(err)
	}
	pools, err := a.st.ListPools(a.Context())
	if err != nil {
		a.Fatal(err)
	}
	for _, p := range pools {
		if p.ID == pool {
			row := scheduler.NewAdmissionDiagnostics(pools, hosts, workers, nil, false, a.now).ForPool(p, "ready")
			a.svc.autoWake.explain(row, pool, hosts, a.now)
			return row
		}
	}
	a.Fatalf("no pool %s", pool)
	return nil
}

func (a *autoWakeTest) wantReason(code, detail string) {
	a.Helper()
	if row := a.admission("big"); row.WaitReason != code || !strings.Contains(row.WaitDetail, detail) {
		a.Fatalf("reason %q %q, want %q %q", row.WaitReason, row.WaitDetail, code, detail)
	}
}

func TestAutoWakeForQueuedJobs(t *testing.T) {
	a := newAutoWakeTest(t)
	if !a.pass(0) {
		t.Fatal("new demand is not waiting for its grace period")
	}
	a.want("") // An awake host may be about to take the job.
	if a.pass(autoWakeGrace) {
		t.Fatal("still waiting after the grace period")
	}
	a.want("nas")
	h := a.host("nas")
	if h.WakeAttempt.RequestedBy != "system" || h.WakeAttempt.Reason != "for queued jobs in pool big" || h.WakeAttempt.AutoAttempts != 1 || !h.WakeAttempt.Deadline.Equal(a.now.Add(3*time.Minute)) {
		t.Fatalf("attempt %+v", h.WakeAttempt)
	}
	audits, err := a.st.ListAudit(t.Context(), 1)
	if err != nil || len(audits) != 1 || audits[0].Action != "wake_host" || audits[0].Actor != "system" || audits[0].SafeDetail != "via pi, automatically for queued jobs in pool big" {
		t.Fatalf("audit %+v %v", audits, err)
	}
	if cmds := a.hub.Next("pi"); len(cmds) != 1 || cmds[0].ID != h.WakeAttempt.CommandID {
		t.Fatalf("commands %+v", cmds)
	}
	a.wantReason("host_waking", "Waking nas.")
	a.pass(time.Minute)
	if again := a.host("nas").WakeAttempt; again.CommandID != h.WakeAttempt.CommandID {
		t.Fatal("a second attempt replaced the one in progress")
	}
	a.wantReason("host_waking", "Waking nas.")

	// The host is no capacity until it reports in.
	capacity := func() int {
		pool, _ := a.st.GetPool(t.Context(), "big")
		hosts, workers, _ := a.st.PlacementSnapshot(t.Context())
		return fleet.PoolHealth(pool, hosts, workers, a.now).CapacityLimit
	}
	if got := capacity(); got != 0 {
		t.Fatalf("a sleeping host is advertised as %d workers", got)
	}
	a.edit("nas", func(h *core.Host) { h.State, h.LastSeenAt, h.WakeAttempt = core.HostOnline, a.now, nil })
	if got := capacity(); got != 2 {
		t.Fatalf("capacity after the heartbeat: %d", got)
	}
	if row := a.admission("big"); row.WaitReason != "none" {
		t.Fatalf("still explained as waking: %+v", row)
	}
}

func TestAutoWakeNeedsNothingElse(t *testing.T) {
	for name, change := range map[string]func(*autoWakeTest){
		"not opted in":    func(a *autoWakeTest) { a.edit("nas", func(h *core.Host) { h.WakeSettings.AutoWake = false }) },
		"no settings":     func(a *autoWakeTest) { a.edit("nas", func(h *core.Host) { h.WakeSettings = nil }) },
		"disabled":        func(a *autoWakeTest) { a.edit("nas", func(h *core.Host) { h.SchedulingDisabled = true }) },
		"draining":        func(a *autoWakeTest) { a.edit("nas", func(h *core.Host) { h.State = core.HostDraining }) },
		"archived":        func(a *autoWakeTest) { a.call("adm", "POST", "/nas/archive", "{}", 200, "") },
		"too small":       func(a *autoWakeTest) { a.edit("nas", func(h *core.Host) { h.Capacity.MemoryBytes = 1 }) },
		"awake host fits": func(a *autoWakeTest) { a.addHost("awake", core.HostOnline, false, 1) },
		"same machine is awake": func(a *autoWakeTest) {
			a.addHost("alias", core.HostOnline, false, 0)
			if _, err := a.st.SetHostPlacementDomain(a.Context(), "nas", "box"); err != nil {
				a.Fatal(err)
			}
			if _, err := a.st.SetHostPlacementDomain(a.Context(), "alias", "box"); err != nil {
				a.Fatal(err)
			}
		},
		"selector mismatch": func(a *autoWakeTest) { a.pool("big", "big", map[string]string{"gpu": "yes"}) },
		"no jobs":           func(a *autoWakeTest) { a.jobs["big"] = 0 },
		"old listener":      func(a *autoWakeTest) { clear(a.jobs) },
		"old listener with a target": func(a *autoWakeTest) {
			clear(a.jobs)
			a.svc.recordAdmissionIntent("big", 1, a.now.Add(10*time.Minute))
		},
		"stale statistics": func(a *autoWakeTest) { a.observedAgo = autoWakeEvidenceTTL },
		"schedule closes soon": func(a *autoWakeTest) {
			end := a.now.Add(2 * time.Minute)
			a.edit("nas", func(h *core.Host) { h.AvailabilitySchedule = openUntil(end) })
		},
		"maintenance starts soon": func(a *autoWakeTest) {
			a.edit("nas", func(h *core.Host) {
				h.MaintenanceWindow = &core.MaintenanceWindow{Start: a.now.Add(3 * time.Minute), End: a.now.Add(time.Hour), Reason: "scrub"}
			})
		},
		"runner starting": func(a *autoWakeTest) {
			if err := a.st.UpsertWorker(a.Context(), core.Worker{ID: "w", PoolID: "big", HostID: "pi", State: core.WorkerStarting, Resources: wakeSize}); err != nil {
				a.Fatal(err)
			}
		},
		"maintenance window": func(a *autoWakeTest) {
			a.edit("nas", func(h *core.Host) {
				h.MaintenanceWindow = &core.MaintenanceWindow{Start: a.now.Add(-time.Hour), End: a.now.Add(time.Hour), Reason: "scrub"}
			})
		},
		"outside its schedule": func(a *autoWakeTest) {
			day := strings.ToLower(a.now.Add(72 * time.Hour).Format("Mon"))
			a.edit("nas", func(h *core.Host) {
				h.AvailabilitySchedule = &core.AvailabilitySchedule{TimeZone: "UTC", Windows: []core.ScheduleWindow{{Days: []string{day}, Start: "10:00", End: "11:00"}}}
			})
		},
	} {
		t.Run(name, func(t *testing.T) {
			a := newAutoWakeTest(t)
			change(a)
			a.settle()
			a.pass(time.Minute)
			a.want("")
			if cmds := a.hub.Next("pi"); len(cmds) != 0 {
				t.Fatalf("commands %+v", cmds)
			}
		})
	}
}

// openUntil is a schedule that is open for the 12 hours before end.
func openUntil(end time.Time) *core.AvailabilitySchedule {
	start := end.Add(-12 * time.Hour)
	return &core.AvailabilitySchedule{TimeZone: "UTC", Windows: []core.ScheduleWindow{{
		Days: []string{strings.ToLower(start.Format("Mon"))}, Start: start.Format("15:04"), End: end.Format("15:04"),
	}}}
}

func TestAutoWakeNeedsReadyListener(t *testing.T) {
	a := newAutoWakeTest(t)
	a.settleUnready()
	a.want("")
}

func TestAutoWakeExplainsClosingSchedule(t *testing.T) {
	a := newAutoWakeTest(t)
	a.edit("nas", func(h *core.Host) { h.AvailabilitySchedule = openUntil(a.now.Add(4 * time.Minute)) })
	a.settle()
	a.want("")
	a.wantReason("wake_blocked", "by the time it has started it would be outside its availability schedule")
	// It still has time to start and take the job.
	a.edit("nas", func(h *core.Host) { h.AvailabilitySchedule = openUntil(a.now.Add(10 * time.Minute)) })
	a.pass(time.Minute)
	a.want("nas")
}

// The runner cannot take a job while its host sleeps. It must neither count as
// supply nor fill the host it sleeps on.
func TestAutoWakeIgnoresRunnerOnSleepingHost(t *testing.T) {
	for name, limit := range map[string]int{"limit": 1, "no limit": 0} {
		t.Run(name, func(t *testing.T) {
			a := newAutoWakeTest(t)
			pool, err := a.st.GetPool(t.Context(), "big")
			if err != nil {
				t.Fatal(err)
			}
			pool.MaxConcurrency = limit
			if err := a.st.UpsertPool(t.Context(), pool); err != nil {
				t.Fatal(err)
			}
			a.edit("nas", func(h *core.Host) { h.Capacity = wakeSize })
			if err := a.st.UpsertWorker(t.Context(), core.Worker{ID: "idle", PoolID: "big", HostID: "nas", State: core.WorkerReady, Resources: wakeSize,
				GitHubRunnerID: 1, RegistrationObserved: true, RegisteredAt: a.now, CreatedAt: a.now}); err != nil {
				t.Fatal(err)
			}
			a.settle()
			a.want("nas")
		})
	}
}

func TestAutoWakeWakesNoMoreThanNeeded(t *testing.T) {
	a := newAutoWakeTest(t)
	a.addHost("second", core.HostOffline, true, 1)
	a.addHost("third", core.HostOffline, true, 1)
	a.jobs["big"] = 2
	a.settle()
	a.want("nas") // It has room for both jobs.
	a.jobs["big"] = 3
	a.pass(time.Minute)
	a.want("nas,second") // Ties go to the lower ID.
}

func TestAutoWakeUsesListenerTarget(t *testing.T) {
	a := newAutoWakeTest(t)
	a.jobs["big"] = 0
	a.svc.recordAdmissionIntent("big", 1, a.now.Add(time.Minute))
	a.settle()
	a.want("nas")
}

func TestAutoWakeSenderOffline(t *testing.T) {
	a := newAutoWakeTest(t)
	a.edit("pi", func(h *core.Host) { h.AgentVersion = "silent" })
	a.settle()
	a.pass(time.Minute)
	if h := a.host("nas"); h.WakeAttempt != nil {
		t.Fatalf("attempt without a sender: %+v", h.WakeAttempt)
	}
	a.wantReason("wake_blocked", "Not woken: nas: host pi, which sends the wake packet, is not online.")
}

func TestAutoWakeBacksOffAndGivesUp(t *testing.T) {
	a := newAutoWakeTest(t)
	a.settle()
	for attempt := 1; ; attempt++ {
		a.want("nas")
		if got := a.host("nas").WakeAttempt.AutoAttempts; got != attempt {
			t.Fatalf("attempt %d counted as %d", attempt, got)
		}
		a.pass(2 * time.Minute)
		a.want("nas")
		a.pass(time.Minute) // The timeout.
		a.want("")
		if attempt == core.MaxAutoWakeAttempts {
			break
		}
		a.wantReason("wake_blocked", "the next automatic attempt is possible from")
		for range 7 {
			a.pass(2 * time.Minute)
			a.want("")
		}
		a.pass(time.Minute) // The cooldown is over, and the demand never left.
	}
	for range 50 {
		a.pass(2 * time.Minute)
	}
	a.want("")
	a.wantReason("wake_blocked", "automatic wake is paused")

	// A manual wake is still possible and does not reset the count.
	a.now = time.Now().UTC()
	a.call("op", "POST", "/nas/wake", "", 409, "already being woken")
	a.edit("nas", func(h *core.Host) { h.WakeAttempt.Error = "no route" })
	a.call("op", "POST", "/nas/wake", "", 202, "")
	if h := a.host("nas").WakeAttempt; h.AutoAttempts != core.MaxAutoWakeAttempts || h.Reason != "" {
		t.Fatalf("manual attempt %+v", h)
	}
}

// answer lets nas report in, sit idle for a while and go back to sleep.
func (a *autoWakeTest) answer() {
	a.Helper()
	// The hub's clock is the real one, so the times are set afterwards.
	if err := a.hub.Heartbeat(a.Context(), agent.Heartbeat{HostID: "nas"}); err != nil {
		a.Fatal(err)
	}
}

func (a *autoWakeTest) sleep() {
	a.Helper()
	a.edit("nas", func(h *core.Host) {
		h.State, h.LastSeenAt = core.HostOffline, a.now
		h.Capacity = core.Resources{CPUMillis: 2000, MemoryBytes: 2 << 30}
	})
}

func (a *autoWakeTest) restart() {
	a.Helper()
	hub, err := agenthub.New(a.st, "0123456789abcdef", "0123456789abcdef0123456789abcdef")
	if err != nil {
		a.Fatal(err)
	}
	restarted := &Service{Store: a.st, Hub: hub, Auth: a.svc.Auth, WakeTimeout: a.svc.WakeTimeout}
	hub.SetResultHandler(restarted.HandleAgentResult)
	a.svc, a.hub = restarted, hub
}

// A host that wakes for nothing would otherwise be started over and over.
func TestAutoWakeWithoutWorkCountsAsFailed(t *testing.T) {
	a := newAutoWakeTest(t)
	a.settle()
	for attempt := 1; ; attempt++ {
		a.want("nas")
		if got := a.host("nas").WakeAttempt.AutoAttempts; got != attempt {
			t.Fatalf("attempt %d counted as %d", attempt, got)
		}
		a.answer()
		if got := a.host("nas").LastAutoWake; got == nil || got.Attempts != attempt {
			t.Fatalf("record %+v", got)
		}
		a.sleep()
		a.restart()
		a.settle()
		a.want("")
		if attempt == core.MaxAutoWakeAttempts {
			break
		}
		a.wantReason("wake_blocked", "no job started on it after the last automatic wake; the next automatic attempt")
		for range 6 {
			a.pass(2 * time.Minute)
			a.want("")
		}
		a.pass(2 * time.Minute) // 15.5 minutes since it was last seen.
	}
	for range 50 {
		a.pass(2 * time.Minute)
	}
	a.want("")
	a.wantReason("wake_blocked", "automatic wake is paused")

	a.call("adm", "PUT", "/nas/wake-settings", `{"mac":"00:11:22:aa:bb:cc","viaHostId":"pi","autoWake":true}`, 200, "")
	a.pass(time.Minute)
	a.want("nas")
}

// place starts a runner on nas, as the listener does.
func (a *autoWakeTest) place() core.Worker {
	a.Helper()
	a.edit("nas", func(h *core.Host) { h.Capacity = core.Resources{CPUMillis: 2000, MemoryBytes: 2 << 30} })
	pool, err := a.st.GetPool(a.Context(), "big")
	if err != nil {
		a.Fatal(err)
	}
	a.svc.Scheduler = scheduler.Scheduler{Store: a.st}
	worker, err := a.svc.enqueueWorker(a.Context(), pool, "runner", 1, "jit", "", "", false, false)
	if err != nil || worker.HostID != "nas" {
		a.Fatalf("worker %+v %v", worker, err)
	}
	return worker
}

func (a *autoWakeTest) saveWorker(w core.Worker) {
	a.Helper()
	if err := a.st.UpsertWorker(a.Context(), w); err != nil {
		a.Fatal(err)
	}
}

const (
	runnerStarted   = `{"poolId":"big","runnerName":"runner","state":"started","repository":"acme/app","workflowRunId":7,"jobId":"8"}`
	runnerCompleted = `{"poolId":"big","runnerName":"runner","state":"completed","result":"%s","repository":"acme/app","workflowRef":"ci","workflowRunId":7,"jobId":"8","jobName":"build"}`
)

// Only a job that started shows that a wake was worth it.
func TestAutoWakeCountsUntilJobStarts(t *testing.T) {
	for name, tc := range map[string]struct {
		between func(*autoWakeTest) // from the wake request until the host sleeps
		reset   bool
	}{
		"job started": {func(a *autoWakeTest) {
			a.answer()
			a.place()
			postScaleEvent(a.T, a.svc, runnerStarted)
		}, true},
		"only the result was reported": {func(a *autoWakeTest) {
			a.answer()
			a.place()
			postScaleEvent(a.T, a.svc, fmt.Sprintf(runnerCompleted, "succeeded"))
		}, true},
		"job cancelled before it started": {func(a *autoWakeTest) {
			a.answer()
			a.place()
			postScaleEvent(a.T, a.svc, fmt.Sprintf(runnerCompleted, "canceled"))
		}, false},
		"runner failed to start": {func(a *autoWakeTest) {
			a.answer()
			a.place()
			postScaleEvent(a.T, a.svc, `{"poolId":"big","runnerName":"runner","state":"failed","detail":"no such image"}`)
		}, false},
		"unused warm runner": {func(a *autoWakeTest) {
			a.answer()
			w := a.place()
			w.Warm, w.State, w.RegistrationObserved, w.RegisteredAt = true, core.WorkerReady, true, a.now
			a.saveWorker(w)
			postScaleEvent(a.T, a.svc, `{"poolId":"big","runnerName":"runner","githubRunnerId":1,"state":"idle-removed"}`)
		}, false},
		"resumed runner": {func(a *autoWakeTest) {
			a.saveWorker(resumedRunner(a.now))
			a.answer()
			postScaleEvent(a.T, a.svc, runnerStarted)
		}, true},
		"resumed runner before the heartbeat": {func(a *autoWakeTest) {
			a.saveWorker(resumedRunner(a.now))
			postScaleEvent(a.T, a.svc, runnerStarted)
			a.answer()
		}, true},
	} {
		t.Run(name, func(t *testing.T) {
			a := newAutoWakeTest(t)
			a.settle()
			a.want("nas")
			tc.between(a)
			want := 1
			if tc.reset {
				want = 0
			}
			if got := a.host("nas").LastAutoWake; got == nil || got.Attempts != want || got.Reason == "" {
				t.Fatalf("record %+v, want %d attempts", got, want)
			}
			workers, err := a.st.ListWorkers(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			for _, w := range workers {
				w.State = core.WorkerDeleted
				a.saveWorker(w)
			}
			a.sleep()
			a.restart()
			a.settle()
			if !tc.reset {
				a.want("")
				a.wantReason("wake_blocked", "no job started on it")
				return
			}
			a.want("nas") // Without waiting for the cooldown.
			if got := a.host("nas").WakeAttempt.AutoAttempts; got != 1 {
				t.Fatalf("counted as attempt %d", got)
			}
		})
	}
}

func resumedRunner(now time.Time) core.Worker {
	return core.Worker{ID: "w", RunnerName: "runner", PoolID: "big", HostID: "nas", State: core.WorkerReady, Resources: wakeSize, GitHubRunnerID: 1,
		RegistrationObserved: true, RegisteredAt: now, CreatedAt: now, Scope: core.GitHubScope{Kind: core.ScopeRepository, Owner: "acme", Repository: "app"}}
}

// Admission counts a runner on a sleeping host towards the pool's limit, so
// another host would get no job.
func TestAutoWakeWakesTheHostWithTheRunner(t *testing.T) {
	a := newAutoWakeTest(t)
	pool, err := a.st.GetPool(t.Context(), "big")
	if err != nil {
		t.Fatal(err)
	}
	pool.MaxConcurrency = 1
	if err := a.st.UpsertPool(t.Context(), pool); err != nil {
		t.Fatal(err)
	}
	a.addHost("other", core.HostOffline, false, 1)
	runner := resumedRunner(a.now)
	runner.HostID = "other"
	a.saveWorker(runner)
	a.settle()
	a.want("") // Waking nas would not help.
	// Without wake settings nobody can wake it, by hand or otherwise.
	a.wantReason("wake_blocked", "Not woken: other: its idle runner counts towards the pool's limit, so another host would not help (wait until RunnerHub removes the runner).")
	a.edit("other", func(h *core.Host) {
		h.WakeSettings = &core.WakeSettings{MAC: "00:11:22:aa:bb:dd", ViaHostID: "pi"}
	})
	a.pass(time.Minute)
	a.want("")
	a.wantReason("wake_blocked", "would not help (wake it by hand, or wait until RunnerHub removes the runner).")
	// The host's own reason comes with the note, also when it opted in.
	a.edit("other", func(h *core.Host) { h.WakeSettings.AutoWake, h.SchedulingDisabled = true, true })
	a.pass(time.Minute)
	a.want("")
	a.wantReason("wake_blocked", "would not help, and it is disabled for scheduling (wake it by hand, or wait until RunnerHub removes the runner).")
	// A wake by hand is in progress: that is no longer "not woken".
	a.edit("other", func(h *core.Host) {
		h.WakeAttempt = &core.WakeAttempt{RequestedAt: a.now, RequestedBy: "op", Deadline: a.now.Add(10 * time.Minute)}
	})
	a.pass(time.Minute)
	a.wantReason("host_waking", "Waking other.")
	if detail := a.admission("big").WaitDetail; strings.Contains(detail, "Not woken") {
		t.Fatalf("detail %q", detail)
	}
	a.edit("other", func(h *core.Host) { h.SchedulingDisabled, h.WakeAttempt = false, nil })
	a.pass(time.Minute)
	a.want("other")
	a.jobs["big"] = 2
	a.pass(time.Minute)
	a.want("other") // The limit is 1.
	a.wantReason("host_waking", "Waking other.")
	if detail := a.admission("big").WaitDetail; strings.Contains(detail, "Not woken") {
		t.Fatalf("detail %q", detail)
	}
}

func TestDormantRunnerNote(t *testing.T) {
	now := time.Now().UTC()
	settings := &core.WakeSettings{MAC: "00:11:22:aa:bb:dd", ViaHostID: "pi"}
	window := &core.MaintenanceWindow{Start: now.Add(-time.Hour), End: now.Add(time.Hour), Reason: "scrub"}
	closed := core.Host{WakeSettings: settings, MaintenanceWindow: window}
	const byHand, wait = " (wake it by hand, or wait until RunnerHub removes the runner)", " (wait until RunnerHub removes the runner)"
	const sender = "host pi, which sends the wake packet, is not online"
	for name, tc := range map[string]struct {
		host         core.Host
		held, sender string
		want         string
	}{
		"held by automatic wake":   {core.Host{WakeSettings: settings}, "automatic wake is paused", "", "would not help, and automatic wake is paused" + byHand},
		"in maintenance":           {closed, "", "", "would not help, and it is " + closed.UnavailableAt(now).Reason + byHand},
		"in maintenance, opted in": {closed, "it is " + closed.UnavailableAt(now).Reason, "", "would not help, and it is " + closed.UnavailableAt(now).Reason + byHand},
		// The cooldown must not hide that the host is disabled as well.
		"disabled and held": {core.Host{WakeSettings: settings, SchedulingDisabled: true}, "automatic wake is paused", "",
			"would not help, and it is disabled for scheduling and automatic wake is paused" + byHand},
		"quarantine full": {core.Host{PendingLostCleanup: make([]core.LostWorkerCleanup, core.MaxPendingLostCleanup)}, "", "",
			"would not help, and its lost-worker quarantine is full" + wait},
		// RunnerHub would refuse a wake by hand as well.
		"sender offline":           {core.Host{WakeSettings: settings}, "", sender, "would not help (" + sender + ", so it cannot be woken by hand either; wait until RunnerHub removes the runner)"},
		"sender offline, opted in": {core.Host{WakeSettings: settings}, sender, sender, "would not help (" + sender + ", so it cannot be woken by hand either; wait until RunnerHub removes the runner)"},
		"no wake settings":         {core.Host{}, "", "", "would not help" + wait},
	} {
		t.Run(name, func(t *testing.T) {
			if got := dormantRunnerNote(tc.host, tc.held, tc.sender, now); !strings.HasSuffix(got, tc.want) {
				t.Fatalf("note %q, want suffix %q", got, tc.want)
			}
		})
	}
}

// A wake by hand says nothing about whether waking the host leads to a job.
func TestManualWakeKeepsAutomaticAttempts(t *testing.T) {
	a := newAutoWakeTest(t)
	a.edit("nas", func(h *core.Host) {
		h.WakeAttempt = &core.WakeAttempt{Reason: "for queued jobs in pool big", RequestedAt: a.now.Add(-time.Hour), Deadline: a.now.Add(-time.Hour), AutoAttempts: core.MaxAutoWakeAttempts}
	})
	a.call("op", "POST", "/nas/wake", "", 202, "")
	a.answer()
	a.sleep()
	a.restart()
	a.settle()
	for range 10 {
		a.pass(2 * time.Minute)
	}
	a.want("")
	a.wantReason("wake_blocked", "automatic wake is paused")
}

// The service keeps nothing in memory that an attempt depends on.
func TestAutoWakeSurvivesRestart(t *testing.T) {
	a := newAutoWakeTest(t)
	a.settle()
	before := a.host("nas").WakeAttempt

	a.restart()
	a.settle()
	if got := a.host("nas").WakeAttempt; got == nil || got.CommandID != before.CommandID {
		t.Fatalf("attempt after the restart: %+v", got)
	}
	a.wantReason("host_waking", "Waking nas.")
	if cmds := a.hub.Next("pi"); len(cmds) != 1 || cmds[0].ID != before.CommandID {
		t.Fatalf("commands after the restart: %+v", cmds)
	}
	a.pass(time.Minute)
	a.pass(time.Minute)
	a.pass(time.Minute)
	a.want("") // It failed, and the cooldown applies after a restart too.
	a.wantReason("wake_blocked", "the next automatic attempt")
}

func TestAutoWakeSettingIsAdminOnlyAndAudited(t *testing.T) {
	w := newWakeTest(t)
	const body = `{"mac":"00:11:22:aa:bb:cc","viaHostId":"pi","autoWake":true}`
	w.call("op", "PUT", "/nas/wake-settings", body, 403, "admin")
	w.call("adm", "PUT", "/nas/wake-settings", wakeBody, 200, "")
	if w.host("nas").WakeSettings.AutoWake {
		t.Fatal("automatic wake is on by default")
	}
	w.call("adm", "PUT", "/nas/wake-settings", body, 200, `"autoWake":true`)
	audits, err := w.st.ListAudit(t.Context(), 1)
	if err != nil || !strings.HasSuffix(audits[0].SafeDetail, "automatic wake on") {
		t.Fatalf("audit %+v %v", audits, err)
	}
}

// The conditions are checked again when the attempt is stored.
func TestStartWakeRechecksAutomaticConditions(t *testing.T) {
	a := newAutoWakeTest(t)
	req := wakeRequest{actor: "system", reason: "for queued jobs in pool big"}
	for want, change := range map[string]func(*core.Host){
		"automatic wake is off":   func(h *core.Host) { h.WakeSettings.AutoWake = false },
		"disabled for scheduling": func(h *core.Host) { h.SchedulingDisabled = true },
		"maintenance window": func(h *core.Host) {
			h.MaintenanceWindow = &core.MaintenanceWindow{Start: a.now.Add(-time.Hour), End: a.now.Add(time.Hour), Reason: "scrub"}
		},
	} {
		before := a.host("nas")
		a.edit("nas", change)
		if _, err := a.svc.startWake(t.Context(), "nas", req, a.now); err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("%s: %v", want, err)
		}
		a.edit("nas", func(h *core.Host) { *h = before })
	}
	a.want("")
}

func TestListenerReportsAvailableJobs(t *testing.T) {
	a := newAutoWakeTest(t)
	report := func(body string) *listenerJobs {
		t.Helper()
		w := httptest.NewRecorder()
		a.svc.scaleSetStatus(w, httptest.NewRequest(http.MethodPost, "/api/v1/scalesets/status", strings.NewReader(body)))
		if w.Code != 200 {
			t.Fatalf("%s: %d %s", body, w.Code, w.Body)
		}
		return a.svc.scaleSetStatusSnapshot()["big"].Jobs
	}
	got := report(`{"poolId":"big","state":"ready","jobs":{"available":2,"ageSeconds":60}}`)
	if got == nil || got.Available != 2 || time.Since(got.ObservedAt) < time.Minute || time.Since(got.ObservedAt) > 2*time.Minute {
		t.Fatalf("jobs %+v", got)
	}
	for _, body := range []string{
		`{"poolId":"big","state":"ready"}`,
		`{"poolId":"big","state":"starting","jobs":{"available":2,"ageSeconds":0}}`,
		`{"poolId":"big","state":"ready","jobs":{"available":-1,"ageSeconds":0}}`,
		`{"poolId":"big","state":"ready","jobs":{"available":2,"ageSeconds":-5}}`,
	} {
		if got := report(body); got != nil {
			t.Fatalf("%s: jobs %+v", body, got)
		}
	}
}
