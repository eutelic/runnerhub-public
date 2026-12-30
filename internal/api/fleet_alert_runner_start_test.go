package api

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/store"
)

func failingStarts(now time.Time) (core.Host, core.RunnerPool, []core.Worker) {
	host := core.Host{ID: "h", Name: "oak", Provider: "docker", State: core.HostOnline, LastSeenAt: now, Capacity: core.Resources{CPUMillis: 4000}}
	pool := core.RunnerPool{ID: "p", Name: "build", Isolation: core.IsolationContainerTrusted, Image: "image", Resources: core.Resources{CPUMillis: 500}}
	var workers []core.Worker
	for i := range 13 {
		at := now.Add(-time.Duration(i) * time.Minute)
		workers = append(workers, core.Worker{
			ID: fmt.Sprint(i), HostID: host.ID, PoolID: pool.ID, Image: pool.Image, Isolation: pool.Isolation,
			State: core.WorkerDeleted, CreateFailed: true, CreatedAt: at.Add(-time.Second), FailedAt: at, UpdatedAt: at,
		})
	}
	workers[0].FailureReason = "no space left on device, private provider output"
	return host, pool, workers
}

func TestRunnerStartLoopAlert(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	h, p, workers := failingStarts(now)
	other := h
	other.Name, other.ID = "elm", "h2"
	detect := func() fleetAlertCandidate {
		t.Helper()
		got := detectServerFleetAlerts([]core.Host{h, other}, []core.RunnerPool{p}, workers, nil, false, now)
		if len(got) != 1 || got[0].Cause != "runner_startup_failures" || !got[0].Sustained {
			t.Fatalf("expected one sustained startup alert, got %+v", got)
		}
		return got[0]
	}
	a := detect()
	if !strings.Contains(a.Title, "oak") || !strings.Contains(a.Title, "build") || !strings.Contains(a.Detail, "another host") ||
		!strings.Contains(a.Detail, "disk is full") || strings.Contains(a.Detail, "private") || !a.Since.Equal(now.Add(-10*time.Minute)) {
		t.Fatalf("alert = %+v", a)
	}
	other.LastSeenAt = now.Add(-2 * time.Minute)
	workers[0].FailureReason = ""
	b := detect()
	if a.ID != b.ID || !strings.Contains(b.Detail, "wait") || !strings.Contains(b.Detail, "Activity") {
		t.Fatalf("no alternate host = %+v", b)
	}
}

func TestRunnerStartLoopIgnoresTransientAndUnrelatedFailures(t *testing.T) {
	now := time.Now().UTC()
	h, p, workers := failingStarts(now)
	quiet := func(name string, host core.Host, pool core.RunnerPool, ws []core.Worker, maintenance bool) {
		t.Helper()
		for _, a := range detectServerFleetAlerts([]core.Host{host}, []core.RunnerPool{pool}, ws, nil, maintenance, now) {
			if a.Cause == "runner_startup_failures" {
				t.Errorf("%s raised %+v", name, a)
			}
		}
	}
	quiet("short pause", h, p, workers[:3], false)
	quiet("separate pauses", h, p, slices.Concat(workers[:3], workers[10:]), false)
	quiet("maintenance", h, p, workers, true)
	closed := h
	closed.MaintenanceWindow = &core.MaintenanceWindow{Start: now.Add(-time.Minute), End: now.Add(time.Minute)}
	quiet("host maintenance", closed, p, workers, false)
	changed := p
	changed.Image = "replacement"
	quiet("new image", h, changed, workers, false)
	split := slices.Clone(workers)
	for i := 5; i < len(split); i++ {
		split[i].HostID = "other"
	}
	quiet("other host", h, p, split, false)
	zero := 0
	for i := range workers {
		w := &workers[i]
		w.CreateFailed, w.ProviderExitCode, w.GitHubRunnerID = false, &zero, 1
		w.RegistrationStartedAt, w.JobID = w.CreatedAt, "short"
	}
	quiet("short jobs", h, p, workers, false)
	for i := range workers {
		workers[i].JobID = ""
	}
	if len(detectServerFleetAlerts([]core.Host{h}, []core.RunnerPool{p}, workers, nil, false, now)) != 1 {
		t.Fatal("repeated exits before registration were missed")
	}
	workers[0].RefusedRunnerVersion = "2.337.0"
	quiet("version refusal", h, p, workers, false)
}

func TestRunnerStartLoopRecoversAfterRegistration(t *testing.T) {
	st, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	svc := &Service{Store: st}
	now := time.Now().UTC().Truncate(time.Second)
	ctx := t.Context()
	h, p, workers := failingStarts(now)
	if err := st.UpsertHost(ctx, h); err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertPool(ctx, p); err != nil {
		t.Fatal(err)
	}
	for _, w := range workers {
		if err := st.UpsertWorker(ctx, w); err != nil {
			t.Fatal(err)
		}
	}
	if err := svc.reconcileFleetAlertsAt(ctx, now); err != nil {
		t.Fatal(err)
	}
	open, err := st.ListOpenFleetAlerts(ctx)
	if err != nil || len(open) != 1 || open[0].State != store.FleetAlertActive {
		t.Fatalf("initial alerts = %+v, err = %v", open, err)
	}
	w := workers[0]
	w.ID, w.CreateFailed, w.FailedAt, w.FailureReason = "ready", false, time.Time{}, ""
	w.RegisteredAt = now.Add(time.Second)
	if err := st.UpsertWorker(ctx, w); err != nil {
		t.Fatal(err)
	}
	for i, want := range []string{store.FleetAlertResolving, store.FleetAlertResolved} {
		if err := svc.reconcileFleetAlertsAt(ctx, w.RegisteredAt.Add(time.Duration(i)*fleetAlertSustainment)); err != nil {
			t.Fatal(err)
		}
		got, err := st.GetFleetAlert(ctx, open[0].ID)
		if err != nil || got.State != want {
			t.Fatalf("want %s after registration, got %+v, err = %v", want, got, err)
		}
	}
}
