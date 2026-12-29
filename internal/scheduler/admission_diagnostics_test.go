package scheduler

import (
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/core"
)

func TestAdmissionWaitReasons(t *testing.T) {
	now := time.Unix(10000, 0)
	pool := testPool()
	pool.Scope = core.GitHubScope{Kind: core.ScopeRepository, Owner: "org", Repository: "repo"}
	org := pool
	org.ID, org.Scope = "a", core.GitHubScope{Kind: core.ScopeOrganization, Owner: "org"}
	host := core.Host{ID: "one", Provider: "docker", State: core.HostOnline, LastSeenAt: now, Capacity: pool.Resources}
	other := host
	other.ID = "two"
	stale := host
	stale.LastSeenAt = now.Add(-time.Minute)
	full := pool
	full.MaxConcurrency = 1
	active := core.Worker{PoolID: pool.ID, HostID: host.ID, State: core.WorkerRegistering, Resources: pool.Resources}
	cleanup := active
	cleanup.PoolID, cleanup.State, cleanup.ProviderHandle = org.ID, core.WorkerCleanupPending, "still-present"
	draining := host
	draining.State = core.HostDraining
	disabled := host
	disabled.SchedulingDisabled = true
	closed := host
	closed.Unavailable = &core.HostUnavailability{Kind: core.UnavailableSchedule, Reason: "outside its availability schedule"}
	staleDraining := draining
	staleDraining.LastSeenAt = now.Add(-time.Minute)
	mismatch := pool
	mismatch.HostSelector = map[string]string{"zone": "elsewhere"}
	invalid := pool
	invalid.Resources.DiskBytes = -1
	for _, tc := range []struct {
		name                string
		pool                core.RunnerPool
		hosts               []core.Host
		workers             []core.Worker
		target              int
		listener            string
		competing, fairness bool
		want                string
	}{
		{"no report", pool, nil, nil, 0, "unknown", false, false, "none"},
		{"met by starting worker", pool, nil, []core.Worker{active}, 1, "stale", false, false, "none"},
		{"missing before concurrency", full, nil, []core.Worker{active}, 2, "unknown", false, false, "missing_listener"},
		{"stale before capacity", pool, nil, nil, 1, "stale", false, true, "missing_listener"},
		{"backoff", pool, []core.Host{host}, nil, 1, "backing_off", false, false, "missing_listener"},
		{"limit before exhaustion", full, []core.Host{host}, []core.Worker{active}, 2, "ready", false, true, "pool_concurrency"},
		{"cleanup", pool, []core.Host{host}, []core.Worker{cleanup}, 1, "ready", false, true, "eligible_compute_exhausted"},
		{"selector", mismatch, []core.Host{host}, nil, 1, "ready", false, true, "host_incompatible"},
		{"invalid request", invalid, []core.Host{host}, nil, 1, "ready", false, false, "host_incompatible"},
		{"heartbeat boundary", pool, []core.Host{stale}, nil, 1, "ready", false, false, "host_incompatible"},
		{"draining host", pool, []core.Host{draining}, nil, 1, "ready", false, true, "host_unavailable"},
		{"scheduling disabled host", pool, []core.Host{disabled}, nil, 1, "ready", false, false, "host_unavailable"},
		{"host outside its schedule", pool, []core.Host{closed}, nil, 1, "ready", false, false, "host_unavailable"},
		{"stale draining host", pool, []core.Host{staleDraining}, nil, 1, "ready", false, false, "host_incompatible"},
		{"draining host selector mismatch", mismatch, []core.Host{draining}, nil, 1, "ready", false, false, "host_incompatible"},
		{"draining alias with online peer", pool, []core.Host{draining, other}, nil, 1, "ready", false, false, "none"},
		{"room for next worker", pool, []core.Host{host}, nil, 2, "ready", false, false, "none"},
		{"org wins timestamp tie", pool, []core.Host{host}, nil, 1, "ready", true, true, "higher_priority_reservation"},
		{"fairness off", pool, []core.Host{host}, nil, 1, "ready", true, false, "none"},
		{"backfill elsewhere", pool, []core.Host{host, other}, nil, 1, "ready", true, true, "none"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			demand := map[string]AdmissionDemand{}
			if tc.target > 0 {
				demand[pool.ID] = AdmissionDemand{Target: tc.target, WaitingSince: now}
			}
			if tc.competing {
				demand[org.ID] = AdmissionDemand{Target: 1, WaitingSince: now}
			}
			view := NewAdmissionDiagnostics([]core.RunnerPool{tc.pool, org}, tc.hosts, tc.workers, demand, tc.fairness, now)
			got := view.ForPool(tc.pool, tc.listener)
			if got.WaitReason != tc.want {
				t.Fatalf("reason %q, want %q", got.WaitReason, tc.want)
			}
			if tc.target == 0 && (got.Target != nil || got.Unmet != nil) {
				t.Fatal("missing report must remain unknown")
			}
			if tc.competing && view.ForPool(org, "ready").WaitReason != "none" {
				t.Fatal("diagnosing a later turn consumed the earlier turn")
			}
		})
	}
}

func TestAdmissionSharedDomainDinD(t *testing.T) {
	now := time.Unix(10000, 0)
	pool := testPool()
	pool.Scope = core.GitHubScope{Kind: core.ScopeOrganization, Owner: "org"}
	pool.Isolation = core.IsolationContainerDinD
	pool.Resources = core.Resources{CPUMillis: 1500, MemoryBytes: 2 << 30, DiskBytes: 2 << 30, GPUs: 1}
	host := core.Host{
		ID: "docker", Provider: "docker", State: core.HostOnline, LastSeenAt: now, PlacementDomainID: "shared",
		Tags:     map[string]string{"isolation." + string(pool.Isolation): "true"},
		Capacity: core.Resources{CPUMillis: 5000, MemoryBytes: 8 << 30, DiskBytes: 12 << 30, GPUs: 2},
	}
	alias := host
	alias.ID, alias.Capacity.CPUMillis = "alias", 4000
	worker := core.Worker{PoolID: pool.ID, State: core.WorkerDeleting, HostID: alias.ID, ProviderID: "docker",
		Isolation: pool.Isolation, Resources: core.Resources{CPUMillis: 1000, MemoryBytes: 1 << 30, DiskBytes: 1 << 30, GPUs: 1},
		ProviderHandle: "pending"}
	for _, tc := range []struct {
		name                           string
		aggregate, supportAlias, stale bool
		want                           string
	}{
		{"both aliases share capacity", false, true, false, "eligible_compute_exhausted"},
		{"unverified alias still charges cleanup", false, false, false, "eligible_compute_exhausted"},
		{"stale alias still charges cleanup", false, true, true, "none"},
		{"aggregate cgroup fits", true, true, false, "none"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, a, w := host, alias, worker
			h.Tags = map[string]string{"isolation." + string(pool.Isolation): "true"}
			if tc.aggregate {
				h.Tags["feature.aggregateResourceGroups"] = "true"
				w.AggregateResources = true
			}
			if !tc.supportAlias {
				a.Tags = nil
			}
			if tc.stale {
				a.LastSeenAt = now.Add(-time.Minute)
			}
			hosts := []core.Host{h, a}
			get := func() *PoolAdmission {
				view := NewAdmissionDiagnostics([]core.RunnerPool{pool}, hosts, []core.Worker{w},
					map[string]AdmissionDemand{pool.ID: {Target: 1, WaitingSince: now}}, true, now)
				return view.ForPool(pool, "ready")
			}
			got := get()
			slices.Reverse(hosts)
			if !reflect.DeepEqual(got, get()) || hosts[0].State != core.HostOnline {
				t.Fatal("result depends on alias order or mutated input")
			}
			if got.WaitReason != tc.want || got.Workers.CleanupReserved != 1 || *got.Unmet != 1 || len(got.EligibleDomains) != 1 {
				t.Fatalf("admission = %+v", got)
			}
			d := got.EligibleDomains[0]
			wantIDs := []string{"docker"}
			if tc.supportAlias && !tc.stale {
				wantIDs = []string{"alias", "docker"}
			}
			wantFree := core.Resources{CPUMillis: 2000, MemoryBytes: 6 << 30, DiskBytes: 11 << 30, GPUs: 1}
			wantCapacity := a.Capacity
			if tc.stale {
				// The live agent reports 5 CPUs. Cleanup on the silent agent
				// still costs 2 CPUs, leaving exactly 3 for this worker.
				wantCapacity, wantFree.CPUMillis = h.Capacity, 3000
			}
			if tc.aggregate {
				wantFree.CPUMillis, wantFree.MemoryBytes = 3000, 7<<30
			}
			if d.Domain != "domain:shared" || !slices.Equal(d.HostIDs, wantIDs) || d.Residual != wantFree || d.Capacity != wantCapacity {
				t.Fatalf("domain = %+v, want hosts %v and free %+v", d, wantIDs, wantFree)
			}
		})
	}
}

func TestAdmissionWorkerCounts(t *testing.T) {
	pool := testPool()
	pool.Scope.Kind = core.ScopeRepository
	var workers []core.Worker
	for _, state := range []core.WorkerState{
		core.WorkerBusy, core.WorkerReady, core.WorkerRequested, core.WorkerProvisioning,
		core.WorkerStarting, core.WorkerRegistering, core.WorkerCleanupPending, core.WorkerDeleting,
		core.WorkerCompleted, core.WorkerFailed, core.WorkerDeleted,
	} {
		workers = append(workers, core.Worker{PoolID: pool.ID, State: state, ProviderHandle: "present"})
	}
	workers = append(workers, core.Worker{PoolID: pool.ID, State: core.WorkerFailed}, core.Worker{PoolID: "other", State: core.WorkerBusy})
	view := NewAdmissionDiagnostics([]core.RunnerPool{pool}, nil, workers, map[string]AdmissionDemand{pool.ID: {Target: 7}}, false, time.Unix(10000, 0))
	got := view.ForPool(pool, "ready")
	if *got.Target != 7 || *got.Unmet != 1 || got.Workers != (AdmissionWorkers{Running: 1, Ready: 1, Starting: 4, CleanupReserved: 4}) {
		t.Fatalf("worker breakdown = %+v", got)
	}
}

func TestAdmissionAgeProtectionAcrossProviders(t *testing.T) {
	now := time.Unix(10000, 0)
	docker := core.Host{
		ID: "docker", Provider: "docker", PlacementDomainID: "shared", LastSeenAt: now,
		State: core.HostOnline, Capacity: core.Resources{CPUMillis: 4000},
		Tags: map[string]string{"isolation.container-dind": "true"},
	}
	process := docker
	process.ID, process.Provider = "process", "process"
	process.Tags = map[string]string{"isolation.host-persistent": "true"}
	publisher := core.RunnerPool{
		ID: "publisher", Scope: core.GitHubScope{Kind: core.ScopeRepository},
		Isolation: core.IsolationContainerDinD, Resources: core.Resources{CPUMillis: 2000},
	}
	build := core.RunnerPool{
		ID: "build", Scope: core.GitHubScope{Kind: core.ScopeOrganization},
		Isolation: core.IsolationHostPersistent, Resources: core.Resources{CPUMillis: 1000},
	}
	busy := core.Worker{PoolID: build.ID, HostID: process.ID, State: core.WorkerBusy, Resources: build.Resources}
	for _, tc := range []struct {
		age  time.Duration
		want string
	}{
		{admissionAge - time.Nanosecond, "none"},
		{admissionAge, "higher_priority_reservation"},
	} {
		demand := map[string]AdmissionDemand{
			publisher.ID: {Target: 1, WaitingSince: now.Add(-tc.age)},
			build.ID:     {Target: 2, WaitingSince: now},
		}
		view := NewAdmissionDiagnostics([]core.RunnerPool{publisher, build}, []core.Host{docker, process}, []core.Worker{busy}, demand, true, now)
		pub, next := view.ForPool(publisher, "ready"), view.ForPool(build, "ready")
		if pub.WaitReason != "eligible_compute_exhausted" || next.WaitReason != tc.want {
			t.Fatalf("age %s: publisher %s, build %s, want build %s", tc.age, pub.WaitReason, next.WaitReason, tc.want)
		}
		for id, row := range map[string]*PoolAdmission{"docker": pub, "process": next} {
			if len(row.EligibleDomains) != 1 || !slices.Equal(row.EligibleDomains[0].HostIDs, []string{id}) || row.EligibleDomains[0].Residual.CPUMillis != 3000 {
				t.Fatalf("expected shared residual but distinct %s capability: %+v", id, row)
			}
		}
	}
}
