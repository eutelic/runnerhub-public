package scheduler

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/store"
)

// The scheduler prefers the emptiest host. If GitHub refuses the runner there,
// only that host is skipped.
func TestHeldHostRunnerIsSkipped(t *testing.T) {
	now := time.Now()
	size := core.Resources{CPUMillis: 1000, MemoryBytes: 1 << 30}
	host := func(id string, slots int64) core.Host {
		return core.Host{ID: id, Name: id, State: core.HostOnline, LastSeenAt: now, Capacity: core.Resources{CPUMillis: 1000 * slots, MemoryBytes: slots << 30},
			Tags: map[string]string{"isolation.host-persistent": "true", "isolation.container-trusted": "true"}}
	}
	hosts := []core.Host{host("good", 2), host("old", 8)}
	hosts[1].HeldRunners = map[core.IsolationMode]string{core.IsolationHostPersistent: "GitHub refuses runner version 2.337.0"}
	native := core.RunnerPool{ID: "n", Isolation: core.IsolationHostPersistent, Resources: size, MaxConcurrency: 10}
	got, err := newPlacementSnapshot(hosts, nil).rank(native)
	if err != nil || len(got) != 1 || got[0].Host.ID != "good" {
		t.Fatalf("placement=%+v err=%v", got, err)
	}
	if capacity := SummarizeCapacity(native, hosts, nil); capacity.AdditionalWorkers != 2 || capacity.CompatibleHosts != 1 {
		t.Fatalf("capacity=%+v", capacity)
	}
	if _, err := newPlacementSnapshot(hosts[1:], nil).rank(native); err == nil || !strings.Contains(err.Error(), "old: GitHub refuses runner version") {
		t.Fatalf("err=%v, want the reason", err)
	}
	if got := NewAdmissionDiagnostics(nil, hosts[1:], nil, nil, false, now).closedHostReason(native); got != "host_unavailable" {
		t.Fatalf("a held host is reported as %s", got)
	}
	// A container pool brings its own runner.
	container := native
	container.Isolation, container.Image = core.IsolationContainerTrusted, "runner:1"
	if got, err := newPlacementSnapshot(hosts, nil).rank(container); err != nil || got[0].Host.ID != "old" {
		t.Fatalf("placement=%+v err=%v", got, err)
	}
}

// A host can keep exiting cleanly before registration while another host
// serves the same pool image. The failed workers have already been deleted.
func TestCleanExitsBeforeRegistrationBackOffOnOneHost(t *testing.T) {
	db, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	now := time.Now().UTC()
	db.Now = func() time.Time { return now }
	putHost(t, db, "a")
	pool := testPool()
	pool.Image = "runner:1"
	s := Scheduler{Store: db}
	want := func(p core.RunnerPool, host string) {
		t.Helper()
		got, err := s.SelectHost(t.Context(), p)
		if err != nil || got.Host.ID != host {
			t.Fatalf("host = %q, err = %v, want %q", got.Host.ID, err, host)
		}
	}
	crash := 1
	for i, id := range []string{"one", "two", "three"} {
		want(pool, "a")
		at := now.Add(time.Duration(i-3) * 15 * time.Second)
		w := core.Worker{ID: id, PoolID: pool.ID, Image: pool.Image, HostID: "a", Isolation: pool.Isolation,
			State: core.WorkerDeleted, GitHubRunnerID: int64(i + 1), CreatedAt: at.Add(-5 * time.Second),
			RegistrationStartedAt: at.Add(-3 * time.Second), FailedAt: at, UpdatedAt: at, ProviderExitCode: &crash}
		if err := db.UpsertWorker(t.Context(), w); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.SelectHost(t.Context(), pool); !errors.Is(err, ErrNoCapacity) || !strings.Contains(err.Error(), "failing to start") {
		t.Fatalf("want temporary wait with an explanation, got %v", err)
	}
	other := pool
	other.Image = "runner:2"
	want(other, "a")
	other = pool
	other.ID = "other"
	want(other, "a")
	putHost(t, db, "b")
	want(pool, "b")
	hosts, workers, err := db.PlacementSnapshot(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if capacity := SummarizeCapacity(pool, hosts, workers); capacity.CompatibleHosts != 1 {
		t.Fatalf("advertised a failing host: %+v", capacity)
	}
	// It reopens by itself, so nobody should look for a drain or a schedule.
	i := slices.IndexFunc(hosts, func(h core.Host) bool { return h.ID == "a" })
	hosts[i].LastSeenAt = now
	reason := func(h core.Host) string {
		return NewAdmissionDiagnostics(nil, []core.Host{h}, nil, nil, false, now).closedHostReason(pool)
	}
	if got := reason(hosts[i]); got != "runner_start_retry" {
		t.Fatalf("wait reason %q", got)
	}
	hosts[i].State = core.HostDraining
	if got := reason(hosts[i]); got != "host_unavailable" {
		t.Fatalf("wait reason of a draining host %q", got)
	}
	now = now.Add(45 * time.Second)
	want(pool, "a")
}
