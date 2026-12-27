package scheduler

import (
	"context"
	"errors"
	"math"
	"math/rand"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/store"
)

const gib = int64(1) << 30

func busyAt(v int) *int { return &v }

func overcommitHost(id string, cores int64, percent int, busy *int) core.Host {
	return core.Host{ID: id, Name: id, Provider: "docker", State: core.HostOnline, LastSeenAt: time.Now(),
		Tags:     map[string]string{"isolation.container-trusted": "true"},
		Capacity: core.Resources{CPUMillis: cores * 1000, MemoryBytes: 64 * gib}, CPUOvercommitPercent: percent, CPUBusyPercent: busy}
}

func overcommitPool(cpu, memory int64) core.RunnerPool {
	return core.RunnerPool{ID: "p", Name: "p", Isolation: core.IsolationContainerTrusted, Resources: core.Resources{CPUMillis: cpu, MemoryBytes: memory}}
}

func workersOn(host string, n int, r core.Resources) []core.Worker {
	out := make([]core.Worker, n)
	for i := range out {
		out[i] = core.Worker{ID: host + string(rune('a'+i)), HostID: host, PoolID: "p", ProviderID: "docker", State: core.WorkerBusy, Isolation: core.IsolationContainerTrusted, Resources: r}
	}
	return out
}

func TestCPUOvercommitCapacityBoundaries(t *testing.T) {
	pool := overcommitPool(5000, 4*gib)
	bigMemory := overcommitPool(5000, 10*gib)
	huge := overcommitPool(33000, gib)
	for _, tt := range []struct {
		name      string
		host      core.Host
		pool      core.RunnerPool
		running   int
		slots     int
		effective int64
		state     CPUOvercommitState
	}{
		{"unset factor", overcommitHost("h", 32, 0, busyAt(10)), pool, 0, 6, 32000, CPUOvercommitOff},
		{"factor 1", overcommitHost("h", 32, 100, busyAt(10)), pool, 0, 6, 32000, CPUOvercommitOff},
		{"factor 1.24 is just short of a job", overcommitHost("h", 32, 124, busyAt(10)), pool, 7, 0, 39680, CPUOvercommitActive},
		{"factor 1.25 fits two more", overcommitHost("h", 32, 125, busyAt(10)), pool, 6, 2, 40000, CPUOvercommitActive},
		{"maximum", overcommitHost("h", 32, 200, busyAt(10)), pool, 0, 12, 64000, CPUOvercommitActive},
		{"corrupt factor", overcommitHost("h", 32, 900, busyAt(10)), pool, 0, 6, 32000, CPUOvercommitOff},
		{"negative factor", overcommitHost("h", 32, -5, busyAt(10)), pool, 0, 6, 32000, CPUOvercommitOff},
		{"just below saturation", overcommitHost("h", 32, 125, busyAt(84)), pool, 6, 2, 40000, CPUOvercommitActive},
		{"saturated keeps physical room", overcommitHost("h", 32, 125, busyAt(85)), pool, 5, 1, 32000, CPUOvercommitSaturated},
		{"saturated adds nothing beyond physical", overcommitHost("h", 32, 125, busyAt(100)), pool, 7, 0, 32000, CPUOvercommitSaturated},
		{"saturated until use drops well below the limit", func() core.Host { h := overcommitHost("h", 32, 125, busyAt(82)); h.CPUSaturated = true; return h }(), pool, 6, 0, 32000, CPUOvercommitSaturated},
		{"no telemetry keeps physical room", overcommitHost("h", 32, 125, nil), pool, 5, 1, 32000, CPUOvercommitNoTelemetry},
		{"invalid telemetry", overcommitHost("h", 32, 125, busyAt(101)), pool, 6, 0, 32000, CPUOvercommitNoTelemetry},
		{"memory still binds", overcommitHost("h", 32, 200, busyAt(10)), bigMemory, 0, 6, 64000, CPUOvercommitActive},
		{"job larger than the machine", overcommitHost("h", 32, 200, busyAt(10)), huge, 0, 0, 64000, CPUOvercommitActive},
	} {
		t.Run(tt.name, func(t *testing.T) {
			hosts, workers := []core.Host{tt.host}, workersOn("h", tt.running, tt.pool.Resources)
			got := SummarizeCapacity(tt.pool, hosts, workers)
			if got.AdditionalWorkers != tt.slots || got.EffectiveCPUMillis != tt.effective || got.Capacity.CPUMillis != 32000 {
				t.Fatalf("slots=%d effective=%d physical=%d", got.AdditionalWorkers, got.EffectiveCPUMillis, got.Capacity.CPUMillis)
			}
			account := SummarizeHosts(hosts, workers)["h"]
			if account.CPUOvercommitState != tt.state || account.Capacity.CPUMillis != 32000 || account.EffectiveCPUMillis != tt.effective {
				t.Fatalf("accounting=%+v", account)
			}
			// Every admission view must agree with the advertised slots.
			fits := tt.slots > 0
			if reason := account.RejectionReason(tt.host, tt.pool); (reason == "") != fits {
				t.Fatalf("rejection=%q", reason)
			}
			if d := EvaluateHosts(hosts, workers, tt.pool); (d[0].Reason == "") != fits {
				t.Fatalf("evaluate=%q", d[0].Reason)
			}
			snapshot := newPlacementSnapshot(hosts, workers)
			if _, err := snapshot.rank(tt.pool); (err == nil) != fits || (err != nil && !errors.Is(err, ErrNoCapacity)) {
				t.Fatalf("rank err=%v", err)
			}
			if snapshot.fits(tt.pool, tt.host) != fits {
				t.Fatal("fairness fit disagrees")
			}
		})
	}
}

func TestCPUOvercommitCountsLegacyDinDAtItsDoubledSize(t *testing.T) {
	h := overcommitHost("h", 8, 200, busyAt(0))
	h.Tags["isolation.container-dind"] = "true"
	pool := overcommitPool(5000, gib)
	pool.Isolation = core.IsolationContainerDinD
	if got := SummarizeCapacity(pool, []core.Host{h}, nil).AdditionalWorkers; got != 0 {
		t.Fatalf("a 10-core envelope got %d slots on 8 physical cores", got)
	}
}

func TestCPUOvercommitScalingCannotOverflow(t *testing.T) {
	h := overcommitHost("h", 1, 200, busyAt(0))
	h.Capacity.CPUMillis = math.MaxInt64 - 1
	if got := SummarizeHosts([]core.Host{h}, nil)["h"].EffectiveCPUMillis; got != math.MaxInt64-1 {
		t.Fatalf("effective=%d", got)
	}
}

func TestCPUOvercommitSharedDomainUsesTheMostConservativeAgent(t *testing.T) {
	member := func(id string, percent int, busy *int, edit ...func(*core.Host)) core.Host {
		h := overcommitHost(id, 32, percent, busy)
		h.PlacementDomainID = "machine"
		for _, f := range edit {
			f(&h)
		}
		return h
	}
	state := func(s core.HostState) func(*core.Host) { return func(h *core.Host) { h.State = s } }
	for _, tt := range []struct {
		name      string
		hosts     []core.Host
		effective int64
		state     CPUOvercommitState
	}{
		{"same factor is not multiplied", []core.Host{member("a", 150, busyAt(10)), member("b", 150, busyAt(10))}, 48000, CPUOvercommitActive},
		{"lowest factor wins", []core.Host{member("a", 200, busyAt(10)), member("b", 125, busyAt(10))}, 40000, CPUOvercommitActive},
		{"default member disables it", []core.Host{member("a", 200, busyAt(10)), member("b", 0, busyAt(10))}, 32000, CPUOvercommitOff},
		{"offline member still limits the factor", []core.Host{member("a", 200, busyAt(10)), member("b", 0, nil, state(core.HostOffline))}, 32000, CPUOvercommitOff},
		{"offline member's telemetry is not needed", []core.Host{member("a", 125, busyAt(10)), member("b", 125, nil, state(core.HostOffline))}, 40000, CPUOvercommitActive},
		{"archived member is ignored", []core.Host{member("a", 125, busyAt(10)), member("b", 0, nil, state(core.HostArchived))}, 40000, CPUOvercommitActive},
		{"busiest reading decides", []core.Host{member("a", 125, busyAt(10)), member("b", 125, busyAt(90))}, 32000, CPUOvercommitSaturated},
		{"old agent in the domain", []core.Host{member("a", 125, busyAt(10)), member("b", 125, nil)}, 32000, CPUOvercommitNoTelemetry},
		{"scales the smallest reported capacity", []core.Host{member("a", 125, busyAt(10)), member("b", 125, busyAt(10), func(h *core.Host) { h.Capacity.CPUMillis = 16000 })}, 20000, CPUOvercommitActive},
	} {
		t.Run(tt.name, func(t *testing.T) {
			for range 2 {
				got := SummarizeHosts(tt.hosts, nil)["a"]
				if got.EffectiveCPUMillis != tt.effective || got.CPUOvercommitState != tt.state {
					t.Fatalf("got %d %s", got.EffectiveCPUMillis, got.CPUOvercommitState)
				}
				tt.hosts[0], tt.hosts[1] = tt.hosts[1], tt.hosts[0]
			}
			sum := SummarizeCapacity(overcommitPool(1000, 1), tt.hosts, nil)
			if sum.PlacementDomains != 1 || sum.EffectiveCPUMillis != tt.effective {
				t.Fatalf("summary=%+v", sum)
			}
		})
	}
}

// At factor 1 nothing may depend on the new fields: any telemetry value gives
// the same decisions, order and text as a host that has neither field.
func TestCPUOvercommitDefaultFactorChangesNothing(t *testing.T) {
	rng := rand.New(rand.NewSource(1))
	now := time.Now()
	for range 500 {
		var plain, explicit []core.Host
		var workers []core.Worker
		for i := range 1 + rng.Intn(3) {
			h := overcommitHost(string(rune('A'+i)), int64(1+rng.Intn(16)), 0, nil)
			h.Capacity.MemoryBytes = int64(1+rng.Intn(16)) * gib
			h.Priority = rng.Intn(2)
			if rng.Intn(3) == 0 {
				h.PlacementDomainID = "shared"
			}
			plain = append(plain, h)
			h.CPUOvercommitPercent, h.CPUBusyPercent = 100, busyAt(rng.Intn(101))
			explicit = append(explicit, h)
			workers = append(workers, workersOn(h.ID, rng.Intn(4), core.Resources{CPUMillis: int64(rng.Intn(6)) * 1000, MemoryBytes: gib})...)
		}
		var pools []core.RunnerPool
		demand := map[string]AdmissionDemand{}
		for i := range 3 {
			p := overcommitPool(int64(1+rng.Intn(8))*1000, int64(1+rng.Intn(4))*gib)
			p.ID = string(rune('p' + i))
			pools = append(pools, p)
			demand[p.ID] = AdmissionDemand{Target: 10, WaitingSince: now.Add(-time.Duration(rng.Intn(90)) * time.Second)}
		}
		for _, p := range pools {
			a, b := SummarizeCapacity(p, plain, workers), SummarizeCapacity(p, explicit, workers)
			if !reflect.DeepEqual(a, b) || a.EffectiveCPUMillis != a.Capacity.CPUMillis {
				t.Fatalf("summary differs\n%+v\n%+v", a, b)
			}
			choose := func(hosts []core.Host) string {
				s := newPlacementSnapshot(hosts, workers).withFreshHosts(now)
				choices, err := s.rank(p)
				if err != nil {
					return err.Error()
				}
				d, err := s.selectFairHost(p, choices, pools, demand, demand[p.ID].WaitingSince, now)
				out := d.Host.ID + d.Reason
				for _, c := range choices {
					out += "|" + c.Host.ID + c.Reason
				}
				if err != nil {
					out += err.Error()
				}
				return out
			}
			if a, b := choose(plain), choose(explicit); a != b {
				t.Fatalf("placement differs\n%s\n%s", a, b)
			}
		}
	}
}

func TestCPUOvercommitIsUsedOnlyWhenNoHostHasPhysicalRoom(t *testing.T) {
	preferred := overcommitHost("preferred", 32, 125, busyAt(10))
	preferred.Priority = 100
	spare := overcommitHost("spare", 6, 0, nil)
	pool := overcommitPool(5000, gib)
	pick := func(onPreferred, onSpare int) string {
		t.Helper()
		workers := append(workersOn("preferred", onPreferred, pool.Resources), workersOn("spare", onSpare, pool.Resources)...)
		choices, err := newPlacementSnapshot([]core.Host{preferred, spare}, workers).rank(pool)
		if err != nil {
			return "none"
		}
		return choices[0].Host.ID
	}
	for _, tt := range []struct {
		preferred, spare int
		want             string
	}{{5, 0, "preferred"}, {6, 0, "spare"}, {6, 1, "preferred"}, {7, 1, "preferred"}, {8, 1, "none"}} {
		if got := pick(tt.preferred, tt.spare); got != tt.want {
			t.Errorf("%d+%d running: placed on %s, want %s", tt.preferred, tt.spare, got, tt.want)
		}
	}
}

func TestLoweringCPUOvercommitOnlyStopsNewAdmissions(t *testing.T) {
	ctx := context.Background()
	st, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	pool := overcommitPool(5000, gib)
	if err := st.UpsertPool(ctx, pool); err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertHost(ctx, overcommitHost("h", 32, 125, busyAt(10))); err != nil {
		t.Fatal(err)
	}
	workers := workersOn("h", 8, pool.Resources)
	for _, w := range workers {
		if err := st.UpsertWorker(ctx, w); err != nil {
			t.Fatal(err)
		}
	}
	setFactor := func(percent int) {
		t.Helper()
		if _, err := st.UpdateHost(ctx, "h", func(h *core.Host) error { h.CPUOvercommitPercent = percent; return nil }); err != nil {
			t.Fatal(err)
		}
	}
	admits := func() bool {
		t.Helper()
		_, err := Scheduler{Store: st}.SelectAdmissionHost(ctx, pool, nil, false, time.Now())
		if err != nil && !errors.Is(err, ErrNoCapacity) {
			t.Fatal(err)
		}
		return err == nil
	}
	setFactor(100)
	for running := 8; running > 0; running-- {
		current, err := st.ListWorkers(ctx)
		if err != nil {
			t.Fatal(err)
		}
		busy := 0
		for _, w := range current {
			if w.State == core.WorkerBusy {
				busy++
			}
		}
		if busy != running {
			t.Fatalf("lowering the factor changed running workers: %d, want %d", busy, running)
		}
		if got, want := admits(), running < 6; got != want {
			t.Fatalf("%d running: admits=%v want %v", running, got, want)
		}
		workers[running-1].State = core.WorkerDeleted
		if err := st.UpsertWorker(ctx, workers[running-1]); err != nil {
			t.Fatal(err)
		}
	}
}

// A stale host cannot be placed on at all, so its last reading cannot open
// overcommit, and a shared machine still needs its live agent's reading.
func TestStaleHeartbeatNeverAdmitsOvercommittedWork(t *testing.T) {
	now := time.Now()
	pool := overcommitPool(5000, gib)
	stale := overcommitHost("stale", 32, 125, busyAt(1))
	stale.LastSeenAt = now.Add(-time.Minute)
	stale.PlacementDomainID = "machine"
	live := overcommitHost("live", 32, 125, nil)
	live.PlacementDomainID = "machine"
	for running, want := range map[int]bool{5: true, 6: false} {
		s := newPlacementSnapshot([]core.Host{stale, live}, workersOn("live", running, pool.Resources)).withFreshHosts(now)
		choices, err := s.rank(pool)
		if (err == nil) != want || (want && choices[0].Host.ID != "live") {
			t.Errorf("%d running: err=%v", running, err)
		}
	}
	s := newPlacementSnapshot([]core.Host{stale}, nil).withFreshHosts(now)
	if _, err := s.rank(pool); err == nil {
		t.Error("placed on a stale host")
	}
}

func TestFairnessClaimsUseOvercommittedCapacityOnce(t *testing.T) {
	now := time.Now()
	h := overcommitHost("h", 32, 125, busyAt(10))
	newer, older := overcommitPool(5000, gib), overcommitPool(5000, gib)
	newer.ID, older.ID = "newer", "older"
	pools := []core.RunnerPool{newer, older}
	demand := map[string]AdmissionDemand{"newer": {Target: 9, WaitingSince: now}, "older": {Target: 9, WaitingSince: now.Add(-10 * time.Second)}}
	try := func(p core.RunnerPool, running int) error {
		s := newPlacementSnapshot([]core.Host{h}, workersOn("h", running, p.Resources)).withFreshHosts(now)
		choices, err := s.rank(p)
		if err != nil {
			return err
		}
		_, err = s.selectFairHost(p, choices, pools, demand, demand[p.ID].WaitingSince, now)
		return err
	}
	if err := try(newer, 6); err != nil {
		t.Errorf("two overcommitted slots should serve both pools: %v", err)
	}
	if err := try(newer, 7); err == nil || !strings.Contains(err.Error(), "older pool's admission turn") {
		t.Errorf("newer pool took the older pool's last slot: %v", err)
	}
	if err := try(older, 7); err != nil {
		t.Errorf("older pool refused its slot: %v", err)
	}

	// A job as large as the machine must still be able to accumulate room.
	older.Resources.CPUMillis = 32000
	pools[1] = older
	demand["older"] = AdmissionDemand{Target: 9, WaitingSince: now.Add(-admissionAge)}
	if err := try(newer, 2); err == nil || !strings.Contains(err.Error(), "accumulate capacity") {
		t.Errorf("whole-machine job would starve behind small jobs: %v", err)
	}
	// Its claim leaves 8 effective cores, which one more small job may use.
	if err := try(newer, 0); err != nil {
		t.Errorf("backfill beside the claim refused: %v", err)
	}
}

func TestAdmissionDiagnosticsReportEffectiveCPU(t *testing.T) {
	h := overcommitHost("h", 32, 125, busyAt(10))
	pool := overcommitPool(5000, gib)
	pool.Scope.Kind = core.ScopeRepository
	demand := map[string]AdmissionDemand{"p": {Target: 9, WaitingSince: time.Now()}}
	row := func(busy, running int) *PoolAdmission {
		h.CPUBusyPercent = busyAt(busy)
		return NewAdmissionDiagnostics([]core.RunnerPool{pool}, []core.Host{h}, workersOn("h", running, pool.Resources), demand, true, time.Now()).ForPool(pool, "ready")
	}
	got := row(10, 6)
	if d := got.EligibleDomains[0]; got.WaitReason != "none" || d.Capacity.CPUMillis != 32000 || d.EffectiveCPUMillis != 40000 || d.Residual.CPUMillis != 10000 {
		t.Fatalf("active: %+v", got)
	}
	got = row(95, 7)
	if d := got.EligibleDomains[0]; got.WaitReason != "eligible_compute_exhausted" || d.CPUOvercommitState != CPUOvercommitSaturated || d.Residual.CPUMillis != 0 {
		t.Fatalf("saturated: %+v", got)
	}
}

func TestCPUGrowthCeilingIgnoresOvercommit(t *testing.T) {
	pool := overcommitPool(4000, gib)
	pool.MaxConcurrency = 8
	for _, percent := range []int{0, 200} {
		if got, ok := AutoSizeCPUCeiling([]core.Host{overcommitHost("h", 32, percent, busyAt(10))}, pool); !ok || got != 4000 {
			t.Errorf("factor %d: ceiling=%d %v", percent, got, ok)
		}
	}
}

func TestWorkerCPUWeight(t *testing.T) {
	for _, tt := range []struct {
		percent int
		cpu     int64
		want    int
	}{{0, 5000, 0}, {100, 5000, 0}, {125, 0, 0}, {125, 50, 1}, {125, 1000, 10}, {125, 5000, 50}, {125, 10000, 100}, {125, 64000, 100}} {
		if got := WorkerCPUWeight(Decision{cpuOvercommitPercent: tt.percent}, overcommitPool(tt.cpu, 0)); got != tt.want {
			t.Errorf("factor %d, %dm: weight %d, want %d", tt.percent, tt.cpu, got, tt.want)
		}
	}
	untrusted := overcommitPool(5000, 0)
	untrusted.TrustClass = core.TrustUntrusted
	if got := WorkerCPUWeight(Decision{cpuOvercommitPercent: 125}, untrusted); got != 0 {
		t.Errorf("untrusted spec carries weight %d", got)
	}
}

func TestWorkerCPUWeightFollowsTheDomainFactor(t *testing.T) {
	a, b := overcommitHost("a", 32, 150, busyAt(10)), overcommitHost("b", 32, 0, busyAt(10))
	a.PlacementDomainID, b.PlacementDomainID, a.Priority = "machine", "machine", 1
	pool := overcommitPool(5000, gib)
	weight := func() int {
		t.Helper()
		choices, err := newPlacementSnapshot([]core.Host{a, b}, nil).rank(pool)
		if err != nil || choices[0].Host.ID != "a" {
			t.Fatalf("choices=%+v err=%v", choices, err)
		}
		return WorkerCPUWeight(choices[0], pool)
	}
	if got := weight(); got != 0 {
		t.Errorf("agent B holds the domain at 1, but the job got weight %d", got)
	}
	b.CPUOvercommitPercent = 125
	if got := weight(); got != 50 {
		t.Errorf("weight=%d, want 50", got)
	}
}

func TestCPUOvercommitConfiguredOnlyForHostsThePoolCanUse(t *testing.T) {
	pool := overcommitPool(5000, gib)
	host := func(edit func(*core.Host)) core.Host {
		h := overcommitHost("h", 32, 125, busyAt(10))
		edit(&h)
		return h
	}
	mate := overcommitHost("mate", 32, 0, nil)
	mate.PlacementDomainID = "machine"
	for _, tt := range []struct {
		name  string
		hosts []core.Host
		want  bool
	}{
		{"usable host", []core.Host{host(func(*core.Host) {})}, true},
		{"offline host may have run its jobs", []core.Host{host(func(h *core.Host) { h.State = core.HostOffline })}, true},
		{"default factor", []core.Host{host(func(h *core.Host) { h.CPUOvercommitPercent = 0 })}, false},
		{"archived", []core.Host{host(func(h *core.Host) { h.State = core.HostArchived })}, false},
		{"isolation unsupported", []core.Host{host(func(h *core.Host) { h.Tags = map[string]string{"isolation.container-trusted": "false"} })}, false},
		{"dedicated to Android jobs", []core.Host{host(func(h *core.Host) { h.SystemTags = map[string]string{"feature.android-emulator-only": "true"} })}, false},
		{"dedicated to untrusted jobs", []core.Host{host(func(h *core.Host) { h.UserTags = map[string]string{core.UntrustedDedicatedTag: "true"} })}, false},
		{"another agent holds the domain at 1", []core.Host{host(func(h *core.Host) { h.PlacementDomainID = "machine" }), mate}, false},
	} {
		if got := CPUOvercommitConfigured(tt.hosts, pool); got != tt.want {
			t.Errorf("%s: %v, want %v", tt.name, got, tt.want)
		}
	}
}
