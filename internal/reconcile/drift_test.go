package reconcile

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/agent"
	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/githubrunner"
	"github.com/eutelic/runnerhub/internal/provider"
	"github.com/eutelic/runnerhub/internal/store"
)

type missingGH struct{}

func (missingGH) GenerateJITConfig(context.Context, githubrunner.JITConfigRequest) (githubrunner.JITConfig, error) {
	return githubrunner.JITConfig{}, nil
}

func (missingGH) GetRunner(context.Context, core.GitHubScope, int64) (githubrunner.Runner, error) {
	return githubrunner.Runner{}, githubrunner.ErrNotFound
}

func (missingGH) DeleteRunner(context.Context, core.GitHubScope, int64) error {
	return githubrunner.ErrNotFound
}

type busyGH struct {
	runner githubrunner.Runner
}

func (b busyGH) GenerateJITConfig(context.Context, githubrunner.JITConfigRequest) (githubrunner.JITConfig, error) {
	return githubrunner.JITConfig{}, nil
}

func (b busyGH) GetRunner(context.Context, core.GitHubScope, int64) (githubrunner.Runner, error) {
	return b.runner, nil
}

func (b busyGH) DeleteRunner(context.Context, core.GitHubScope, int64) error {
	return nil
}

type runnerPollHook struct {
	githubrunner.Backend
	getRunner func() (githubrunner.Runner, error)
}

func (h runnerPollHook) GetRunner(context.Context, core.GitHubScope, int64) (githubrunner.Runner, error) {
	return h.getRunner()
}

func TestRunnerPollPreservesTerminalCallbackRecordedWhilePolling(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"observed busy", nil},
		{"runner disappeared", githubrunner.ErrNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			st, err := store.OpenSQLite(":memory:")
			if err != nil {
				t.Fatal(err)
			}
			defer st.Close()
			now := time.Now().UTC()
			worker := core.Worker{
				ID: "worker", RunnerName: "runner", GitHubRunnerID: 5,
				State: core.WorkerRegistering, UpdatedAt: now.Add(-2 * time.Minute),
			}
			if err := st.UpsertWorker(ctx, worker); err != nil {
				t.Fatal(err)
			}
			terminal := worker
			terminal.State = core.WorkerCleanupPending
			terminal.JobID = "job-123"
			terminal.JobResult = "success"
			terminal.CompletedAt = now
			terminal.UpdatedAt = now
			r := &Reconciler{Store: st, Now: func() time.Time { return now }, GitHub: runnerPollHook{
				Backend: busyGH{},
				getRunner: func() (githubrunner.Runner, error) {
					if err := st.UpsertWorker(ctx, terminal); err != nil {
						t.Fatal(err)
					}
					return githubrunner.Runner{ID: 5, Name: "runner", Status: "online", Busy: true}, tc.err
				},
			}}
			if err := r.Once(ctx); err != nil {
				t.Fatal(err)
			}
			got, err := st.GetWorker(ctx, worker.ID)
			if err != nil {
				t.Fatal(err)
			}
			if got.State != terminal.State || got.JobID != terminal.JobID || got.JobResult != terminal.JobResult || !got.CompletedAt.Equal(terminal.CompletedAt) {
				t.Fatalf("stale runner observation overwrote terminal callback: %+v", got)
			}
		})
	}
}

func TestRegisteringRunnerObservedBusyAdvancesThroughReady(t *testing.T) {
	ctx := context.Background()
	st, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	now := time.Now().UTC()
	w := core.Worker{
		ID:                    "w-immediate",
		RunnerName:            "runner-immediate",
		GitHubRunnerID:        42,
		State:                 core.WorkerRegistering,
		RegistrationStartedAt: now.Add(-10 * time.Second),
		UpdatedAt:             now.Add(-time.Second),
	}
	if err := st.UpsertWorker(ctx, w); err != nil {
		t.Fatal(err)
	}

	r := &Reconciler{
		Store: st,
		GitHub: busyGH{runner: githubrunner.Runner{
			ID: 42, Name: "runner-immediate", Status: "online", Busy: true,
			Ephemeral: true, Version: "2.337.0",
		}},
		Now: func() time.Time { return now },
	}
	if err := r.Once(ctx); err != nil {
		t.Fatal(err)
	}
	got, err := st.GetWorker(ctx, w.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.State != core.WorkerBusy {
		t.Fatalf("state=%s, want busy", got.State)
	}
	if got.RegisteredAt.IsZero() || got.StartedAt.IsZero() {
		t.Fatalf("immediate assignment did not record registration/start timestamps: %+v", got)
	}
	if got.RegistrationObserved {
		t.Fatalf("registration inferred at job start must not be marked observed: %+v", got)
	}
	if got.GitHubRunnerVersion != "2.337.0" || !got.GitHubRunnerEphemeral {
		t.Fatalf("runner metadata not retained: %+v", got)
	}
}

// A runner that is gone may have run a job whose messages still wait, so its
// worker gets some time. It must end after that, whatever the listener does.
func TestWorkerOutlivesItsRunnerOnlyForAWhile(t *testing.T) {
	start := time.Now().UTC()
	for _, tc := range []struct {
		name         string
		worker       core.Worker
		waits, ended time.Duration
	}{
		{"ready", core.Worker{State: core.WorkerReady}, 4*time.Minute + 45*time.Second, 5 * time.Minute},
		{"registering", core.Worker{State: core.WorkerRegistering, RegistrationStartedAt: start.Add(-time.Hour)}, 4*time.Minute + 45*time.Second, 5 * time.Minute},
		{"busy without a start", core.Worker{State: core.WorkerBusy}, 4*time.Minute + 45*time.Second, 5 * time.Minute},
		{"removed by RunnerHub", core.Worker{State: core.WorkerReady, GitHubDeregistered: true}, -1, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st, hub, _ := newTestHub(t)
			w := tc.worker
			w.ID, w.RunnerName, w.GitHubRunnerID, w.CreatedAt, w.UpdatedAt = "w", "runner-w", 7, start.Add(-time.Hour), start
			if err := st.UpsertWorker(t.Context(), w); err != nil {
				t.Fatal(err)
			}
			now := start
			lookups := 0
			r := &Reconciler{Store: st, Hub: hub, Now: func() time.Time { return now }, GitHub: runnerPollHook{Backend: missingGH{}, getRunner: func() (githubrunner.Runner, error) {
				lookups++
				return githubrunner.Runner{}, githubrunner.ErrNotFound
			}}}
			for ; now.Sub(start) <= tc.ended; now = now.Add(15 * time.Second) {
				if err := r.Once(t.Context()); err != nil {
					t.Fatal(err)
				}
				got, err := st.GetWorker(t.Context(), "w")
				if err != nil {
					t.Fatal(err)
				}
				if now.Sub(start) <= tc.waits && (got.State != w.State || got.FailureReason != "") {
					t.Fatalf("ended after %s: %s %q", now.Sub(start), got.State, got.FailureReason)
				}
				if now.Sub(start) == tc.ended && (got.State != core.WorkerDeleted || got.FailureReason != core.RunnerGoneReason) {
					t.Fatalf("still %s after %s: %q", got.State, tc.ended, got.FailureReason)
				}
			}
			if lookups > 3 {
				t.Errorf("GitHub was asked %d times", lookups)
			}
			if len(r.goneRunners) != 0 {
				t.Errorf("ended workers are still remembered: %v", r.goneRunners)
			}
		})
	}
}

// The host's report of a stopped container ends the wait at once.
func TestStoppedContainerEndsTheWaitForItsRunner(t *testing.T) {
	st, hub, svc := newTestHub(t)
	start := time.Now().UTC()
	if err := st.UpsertHost(t.Context(), core.Host{ID: "h", Provider: "docker", State: core.HostOnline, LastSeenAt: start}); err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertWorker(t.Context(), core.Worker{ID: "w", HostID: "h", ProviderID: "docker", ProviderHandle: "c", RunnerName: "runner-w", GitHubRunnerID: 7,
		State: core.WorkerReady, RegisteredAt: start, CreatedAt: start, UpdatedAt: start}); err != nil {
		t.Fatal(err)
	}
	now := start
	r := &Reconciler{Store: st, Hub: hub, GitHub: missingGH{}, Now: func() time.Time { return now }}
	for range 2 {
		if err := r.Once(t.Context()); err != nil {
			t.Fatal(err)
		}
		now = now.Add(15 * time.Second)
	}
	if got, err := st.GetWorker(t.Context(), "w"); err != nil || got.State != core.WorkerReady {
		t.Fatalf("%+v (%v)", got, err)
	}
	inspect := hub.Next("h")
	if len(inspect) != 1 || inspect[0].Type != agent.CommandInspect {
		t.Fatalf("the host was not asked: %+v", inspect)
	}
	code := 0
	if err := svc.HandleAgentResult(t.Context(), "h", agent.CommandResult{WorkerID: "w", OK: true, State: &provider.WorkerState{State: core.WorkerCompleted, ExitCode: &code}}); err != nil {
		t.Fatal(err)
	}
	if got, err := st.GetWorker(t.Context(), "w"); err != nil || got.State != core.WorkerCompleted && got.State != core.WorkerCleanupPending {
		t.Errorf("still waiting: %s (%v)", got.State, err)
	}
}

// One wrong answer must not hide a runner for the whole wait.
func TestRunnerNotFoundOnceIsLookedUpAgainSoon(t *testing.T) {
	st, hub, _ := newTestHub(t)
	start := time.Now().UTC()
	now, lookups := start, 0
	if err := st.UpsertWorker(t.Context(), core.Worker{ID: "w", RunnerName: "runner-w", GitHubRunnerID: 7, State: core.WorkerReady, CreatedAt: start, UpdatedAt: start}); err != nil {
		t.Fatal(err)
	}
	r := &Reconciler{Store: st, Hub: hub, Now: func() time.Time { return now }, GitHub: runnerPollHook{getRunner: func() (githubrunner.Runner, error) {
		if lookups++; lookups == 1 {
			return githubrunner.Runner{}, githubrunner.ErrNotFound
		}
		return githubrunner.Runner{ID: 7, Name: "runner-w", Status: "online", Busy: true}, nil
	}}}
	for range 2 {
		if err := r.Once(t.Context()); err != nil {
			t.Fatal(err)
		}
		now = now.Add(15 * time.Second)
	}
	if got, err := st.GetWorker(t.Context(), "w"); err != nil || got.State != core.WorkerBusy || len(r.goneRunners) != 0 {
		t.Fatalf("%+v (%v), still gone: %v", got, err, r.goneRunners)
	}
}

// If GitHub stops answering, a worker whose runner is gone must not be looked up
// on every pass.
func TestLookupsOfAGoneRunnerBackOff(t *testing.T) {
	start := time.Now().UTC()
	for name, tc := range map[string]struct {
		err  error
		want []time.Duration // of the failed lookups, since the first answer
	}{
		"unreachable":  {errors.New("unreachable"), []time.Duration{5 * time.Minute, 5*time.Minute + 30*time.Second, 6*time.Minute + 30*time.Second, 8*time.Minute + 30*time.Second, 12*time.Minute + 30*time.Second, 17*time.Minute + 30*time.Second}},
		"rate limited": {&githubrunner.QueueFailure{Code: "github-rate-limited", RetryAt: start.Add(18 * time.Minute)}, []time.Duration{5 * time.Minute, 18 * time.Minute, 19 * time.Minute}},
	} {
		t.Run(name, func(t *testing.T) {
			st, hub, _ := newTestHub(t)
			now := start
			if err := st.UpsertWorker(t.Context(), core.Worker{ID: "w", RunnerName: "runner-w", GitHubRunnerID: 7, State: core.WorkerReady, CreatedAt: start, UpdatedAt: start}); err != nil {
				t.Fatal(err)
			}
			var failed []time.Duration
			answers := 0
			r := &Reconciler{Store: st, Hub: hub, Now: func() time.Time { return now }, GitHub: runnerPollHook{getRunner: func() (githubrunner.Runner, error) {
				if answers++; answers <= 2 {
					return githubrunner.Runner{}, githubrunner.ErrNotFound
				}
				failed = append(failed, now.Sub(start))
				return githubrunner.Runner{}, tc.err
			}}}
			for ; now.Sub(start) <= 20*time.Minute; now = now.Add(15 * time.Second) {
				if err := r.Once(t.Context()); err != nil {
					t.Fatal(err)
				}
			}
			if !slices.Equal(failed, tc.want) {
				t.Errorf("looked up after %v, want %v", failed, tc.want)
			}
		})
	}
}

// Only an unbroken absence counts.
func TestRunnerSeenAgainStartsTheWaitAgain(t *testing.T) {
	st, hub, _ := newTestHub(t)
	start := time.Now().UTC()
	now, gone := start, true
	if err := st.UpsertWorker(t.Context(), core.Worker{ID: "w", RunnerName: "runner-w", GitHubRunnerID: 7, State: core.WorkerReady, CreatedAt: start, UpdatedAt: start}); err != nil {
		t.Fatal(err)
	}
	r := &Reconciler{Store: st, Hub: hub, Now: func() time.Time { return now }, GitHub: runnerPollHook{getRunner: func() (githubrunner.Runner, error) {
		if gone {
			return githubrunner.Runner{}, githubrunner.ErrNotFound
		}
		return githubrunner.Runner{ID: 7, Name: "runner-w", Status: "online"}, nil
	}}}
	for _, step := range []struct {
		at   time.Duration
		gone bool
	}{{0, true}, {5 * time.Minute, false}, {7 * time.Minute, true}, {11 * time.Minute, true}} {
		now, gone = start.Add(step.at), step.gone
		if err := r.Once(t.Context()); err != nil {
			t.Fatal(err)
		}
		if got, err := st.GetWorker(t.Context(), "w"); err != nil || got.State != core.WorkerReady {
			t.Fatalf("%s: %+v (%v)", step.at, got, err)
		}
	}
}

func TestRegisteringRunnerGetsShortNotFoundGrace(t *testing.T) {
	ctx := context.Background()
	st, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	now := time.Now().UTC()
	w := core.Worker{
		ID:             "w",
		RunnerName:     "runner-w",
		GitHubRunnerID: 7,
		State:          core.WorkerRegistering,
		UpdatedAt:      now.Add(-30 * time.Second),
	}
	if err := st.UpsertWorker(ctx, w); err != nil {
		t.Fatal(err)
	}

	r := &Reconciler{Store: st, GitHub: missingGH{}, Now: func() time.Time { return now }}
	if err := r.Once(ctx); err != nil {
		t.Fatal(err)
	}
	got, err := st.GetWorker(ctx, "w")
	if err != nil {
		t.Fatal(err)
	}
	if got.State != core.WorkerRegistering {
		t.Fatalf("registration grace not honored, state=%s", got.State)
	}
}

func TestRegisteringRunnerGraceUsesStableRegistrationStart(t *testing.T) {
	ctx := context.Background()
	st, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	now := time.Now().UTC()
	w := core.Worker{
		ID:                    "w-stable-grace",
		RunnerName:            "runner-w",
		GitHubRunnerID:        8,
		State:                 core.WorkerRegistering,
		RegistrationStartedAt: now.Add(-2 * time.Minute),
		UpdatedAt:             now,
	}
	if err := st.UpsertWorker(ctx, w); err != nil {
		t.Fatal(err)
	}

	r := &Reconciler{Store: st, GitHub: missingGH{}, Now: func() time.Time { return now }}
	if err := r.Once(ctx); err != nil {
		t.Fatal(err)
	}
	now = now.Add(runnerGoneGrace)
	w.UpdatedAt = now
	if err := st.UpsertWorker(ctx, w); err != nil {
		t.Fatal(err)
	}
	if err := r.Once(ctx); err != nil {
		t.Fatal(err)
	}
	got, err := st.GetWorker(ctx, w.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.State != core.WorkerDeleted {
		t.Fatalf("fresh UpdatedAt incorrectly extended registration grace, state=%s", got.State)
	}
}

func TestBusyStartedRunnerMayDisappearFromGitHubBeforeProviderExit(t *testing.T) {
	ctx := context.Background()
	st, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	now := time.Now().UTC()
	w := core.Worker{
		ID:             "w-ephemeral-finished",
		RunnerName:     "runner-ephemeral",
		GitHubRunnerID: 99,
		State:          core.WorkerBusy,
		RegisteredAt:   now.Add(-time.Minute),
		StartedAt:      now.Add(-45 * time.Second),
		UpdatedAt:      now.Add(-time.Second),
	}
	if err := st.UpsertWorker(ctx, w); err != nil {
		t.Fatal(err)
	}

	r := &Reconciler{Store: st, GitHub: missingGH{}, Now: func() time.Time { return now }}
	if err := r.Once(ctx); err != nil {
		t.Fatal(err)
	}
	got, err := st.GetWorker(ctx, w.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.State != core.WorkerBusy {
		t.Fatalf("post-start ephemeral disappearance was treated as failure, state=%s reason=%q", got.State, got.FailureReason)
	}
	if !got.FailedAt.IsZero() || got.FailureReason != "" {
		t.Fatalf("post-start disappearance recorded failure metadata: %+v", got)
	}
}

func TestProviderBackedCleanupWaitsForAgentHub(t *testing.T) {
	ctx := context.Background()
	st, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	now := time.Now().UTC()
	w := core.Worker{
		ID:             "w",
		ProviderID:     "docker",
		ProviderHandle: "runnerhub-w",
		State:          core.WorkerFailed,
		UpdatedAt:      now.Add(-time.Minute),
	}
	if err := st.UpsertWorker(ctx, w); err != nil {
		t.Fatal(err)
	}

	r := &Reconciler{Store: st, Now: func() time.Time { return now }}
	if err := r.Once(ctx); err != nil {
		t.Fatal(err)
	}
	got, err := st.GetWorker(ctx, "w")
	if err != nil {
		t.Fatal(err)
	}
	if got.State != core.WorkerCleanupPending {
		t.Fatalf("provider-backed worker should remain cleanup-pending without an agent hub, state=%s", got.State)
	}
}

func TestIdleOnlineRunnerRecordsObservedRegistration(t *testing.T) {
	ctx := context.Background()
	st, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	now := time.Now().UTC()
	w := core.Worker{
		ID: "w-online", RunnerName: "runner-online", GitHubRunnerID: 43, State: core.WorkerRegistering,
		RegistrationStartedAt: now.Add(-10 * time.Second), UpdatedAt: now.Add(-time.Second),
	}
	if err := st.UpsertWorker(ctx, w); err != nil {
		t.Fatal(err)
	}
	r := &Reconciler{
		Store:  st,
		GitHub: busyGH{runner: githubrunner.Runner{ID: 43, Name: "runner-online", Status: "online"}},
		Now:    func() time.Time { return now },
	}
	if err := r.Once(ctx); err != nil {
		t.Fatal(err)
	}
	got, err := st.GetWorker(ctx, w.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.State != core.WorkerReady || got.RegisteredAt.IsZero() || !got.RegistrationObserved {
		t.Fatalf("idle online registration was not recorded as observed: %+v", got)
	}
}

func TestIdleReadinessTracksGitHubWithoutResettingAge(t *testing.T) {
	ctx := t.Context()
	db, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	now := time.Now().UTC()
	worker := core.Worker{ID: "w", RunnerName: "jit", GitHubRunnerID: 42, State: core.WorkerRegistering, RegistrationStartedAt: now, UpdatedAt: now}
	if err := db.UpsertWorker(ctx, worker); err != nil {
		t.Fatal(err)
	}
	r := Reconciler{Store: db, Now: func() time.Time { return now }}
	registered := now
	for _, status := range []string{"online", "offline", "online"} {
		r.GitHub = busyGH{runner: githubrunner.Runner{ID: 42, Name: "jit", Status: status, Ephemeral: true}}
		if err := r.Once(ctx); err != nil {
			t.Fatal(err)
		}
		got, err := db.GetWorker(ctx, worker.ID)
		if err != nil || got.ReadyIdle() != (status == "online") || !got.RegisteredAt.Equal(registered) {
			t.Fatalf("status=%s idle=%v registered=%v err=%v", status, got.ReadyIdle(), got.RegisteredAt, err)
		}
		now = now.Add(3 * time.Minute)
	}
}

// GitHub's view of the runner can be the first sign that a job started.
func TestBusyRunnerResetsAutomaticWakeCount(t *testing.T) {
	for _, busy := range []bool{true, false} {
		st, err := store.OpenSQLite(":memory:")
		if err != nil {
			t.Fatal(err)
		}
		defer st.Close()
		now := time.Now().UTC()
		if err := st.UpsertHost(t.Context(), core.Host{ID: "h", State: core.HostOnline, LastSeenAt: now, LastAutoWake: &core.AutoWakeRecord{Reason: "r", Attempts: 2}}); err != nil {
			t.Fatal(err)
		}
		if err := st.UpsertWorker(t.Context(), core.Worker{ID: "w", HostID: "h", RunnerName: "runner", GitHubRunnerID: 5, State: core.WorkerRegistering, UpdatedAt: now.Add(-time.Minute)}); err != nil {
			t.Fatal(err)
		}
		r := &Reconciler{Store: st, Now: func() time.Time { return now }, GitHub: busyGH{runner: githubrunner.Runner{ID: 5, Name: "runner", Status: "online", Busy: busy}}}
		if err := r.Once(t.Context()); err != nil {
			t.Fatal(err)
		}
		h, err := st.GetHost(t.Context(), "h")
		if err != nil || h.LastAutoWake == nil || (h.LastAutoWake.Attempts == 0) != busy || h.LastAutoWake.Reason != "r" {
			t.Fatalf("busy=%v: %+v %v", busy, h.LastAutoWake, err)
		}
	}
}
