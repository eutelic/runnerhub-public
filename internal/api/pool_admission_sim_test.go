package api

import (
	"cmp"
	"context"
	"flag"
	"fmt"
	"math"
	"math/rand"
	"slices"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/scheduler"
	"github.com/eutelic/runnerhub/internal/store"
)

// The admission simulation runs the controller's real demand ledger, turn
// order and placement code on a virtual clock. Everything else is a model:
// job arrivals, job lengths, startup, cleanup and the listeners. A listener
// follows cmd/runnerhub-scaleset: it tries on every GitHub delivery, admits
// one worker at a time, stops at the first refusal and retries after 10
// seconds. Nothing here was measured on GitHub or on real hosts.
const (
	admissionSimRetry   = 10 // seconds, assignedDemandRetryInterval in the listener
	admissionSimJIT     = 1  // seconds between preflight and worker create
	admissionSimStartup = 30 // seconds from create to job start
	admissionSimCleanup = 10 // seconds that a finished worker keeps its reservation

	admissionSimProtectAfter = 10 * time.Minute // admissionAge in the scheduler
)

// admissionSimStore serves only the reads that admission performs.
type admissionSimStore struct {
	store.Store
	hosts   []core.Host
	pools   []core.RunnerPool
	workers []core.Worker
}

func (s *admissionSimStore) PlacementSnapshot(context.Context) ([]core.Host, []core.Worker, error) {
	return s.hosts, s.workers, nil
}

func (s *admissionSimStore) ListPools(context.Context) ([]core.RunnerPool, error) {
	return s.pools, nil
}

type admissionSimPool struct {
	core.RunnerPool
	meanSeconds float64
	unfit       bool // larger than every machine, so it must never run
}

type admissionSimJob struct {
	pool                        int
	arrival, length             int
	started, finished, released int
	workerID                    string
	admitted, running, cleaning bool
}

// Two agents share the 32-core machine: a Docker agent and a native agent
// whose free-disk reading differs slightly. The NAS is a separate machine and
// has verified aggregate cgroups, so only it charges a DinD job once.
func admissionSimFleet() ([]core.Host, []admissionSimPool) {
	docker := core.Host{
		ID: "compute-docker", Name: "compute-docker", Provider: "docker", PlacementDomainID: "compute", State: core.HostOnline, Priority: 100,
		Tags:     map[string]string{"isolation.container-trusted": "true", "isolation.container-dind": "true", "gpu": "true"},
		Capacity: core.Resources{CPUMillis: 32000, MemoryBytes: 53 << 30, DiskBytes: 500 << 30, GPUs: 1},
	}
	native := docker
	native.ID, native.Name, native.Provider = "compute-native", "compute-native", "process"
	native.Tags = map[string]string{"isolation.host-persistent": "true"}
	native.Capacity.DiskBytes -= 150 << 10
	nas := core.Host{
		ID: "nas", Name: "nas", Provider: "docker", State: core.HostOnline,
		Tags:     map[string]string{"isolation.container-trusted": "true", "isolation.container-dind": "true", "feature.aggregateResourceGroups": "true"},
		Capacity: core.Resources{CPUMillis: 6000, MemoryBytes: 31 << 30, DiskBytes: 200 << 30},
	}
	pool := func(id string, isolation core.IsolationMode, r core.Resources, limit int, mean float64) admissionSimPool {
		return admissionSimPool{meanSeconds: mean, RunnerPool: core.RunnerPool{
			ID: id, Name: id, Scope: core.GitHubScope{Kind: core.ScopeRepository, Owner: "acme", Repository: id},
			Isolation: isolation, Resources: r, MaxConcurrency: limit,
		}}
	}
	trusted, dind, host := core.IsolationContainerTrusted, core.IsolationContainerDinD, core.IsolationHostPersistent
	pools := []admissionSimPool{
		pool("web", trusted, core.Resources{CPUMillis: 1000, MemoryBytes: 2 << 30, DiskBytes: 10 << 30}, 30, 240),
		pool("service", trusted, core.Resources{CPUMillis: 2500, MemoryBytes: 4 << 30, DiskBytes: 10 << 30}, 10, 360),
		pool("firmware", trusted, core.Resources{CPUMillis: 16000, MemoryBytes: 24 << 30, DiskBytes: 20 << 30}, 2, 600),
		pool("publisher", dind, core.Resources{CPUMillis: 2500, MemoryBytes: 4 << 30, DiskBytes: 40 << 30}, 4, 420),
		pool("mobile", host, core.Resources{CPUMillis: 2500, MemoryBytes: 6 << 30, DiskBytes: 20 << 30}, 4, 480),
		pool("vision", trusted, core.Resources{CPUMillis: 1000, MemoryBytes: 2 << 30, GPUs: 1}, 4, 300),
		pool("oversized", trusted, core.Resources{CPUMillis: 64000, MemoryBytes: 8 << 30}, 2, 300),
	}
	pools[5].HostSelector = map[string]string{"gpu": "true"}
	pools[6].unfit = true
	return []core.Host{docker, native, nas}, pools
}

// admissionSimCost restates what each worker must reserve, so the capacity
// check does not trust the scheduler's own ledger.
func admissionSimCost(hostID string, pool core.RunnerPool) core.Resources {
	r := pool.Resources
	switch {
	case pool.Isolation == core.IsolationContainerTrusted:
		r.DiskBytes = 0 // the work directory is a tmpfs
	case pool.Isolation == core.IsolationContainerDinD && hostID != "nas":
		r.CPUMillis, r.MemoryBytes = 2*r.CPUMillis, 2*r.MemoryBytes // runner and daemon
	}
	return r
}

// admissionSimViolation checks physical machines, not agents, against every
// worker that still exists, and each pool against its concurrency limit.
func admissionSimViolation(hosts []core.Host, pools map[string]core.RunnerPool, workers []core.Worker) error {
	limit := map[string]core.Resources{}
	machine := func(id string) string {
		if id == "nas" {
			return id
		}
		return "compute"
	}
	for _, h := range hosts {
		c, seen := limit[machine(h.ID)]
		if !seen || h.Capacity.DiskBytes < c.DiskBytes {
			limit[machine(h.ID)] = h.Capacity
		}
	}
	used, active := map[string]core.Resources{}, map[string]int{}
	for _, w := range workers {
		if w.State == core.WorkerDeleted {
			continue
		}
		u, c := used[machine(w.HostID)], admissionSimCost(w.HostID, pools[w.PoolID])
		u.CPUMillis, u.MemoryBytes, u.DiskBytes, u.GPUs = u.CPUMillis+c.CPUMillis, u.MemoryBytes+c.MemoryBytes, u.DiskBytes+c.DiskBytes, u.GPUs+c.GPUs
		used[machine(w.HostID)] = u
		if w.State != core.WorkerCleanupPending && w.State != core.WorkerDeleting {
			active[w.PoolID]++
		}
	}
	for name, u := range used {
		if c := limit[name]; u.CPUMillis > c.CPUMillis || u.MemoryBytes > c.MemoryBytes || u.DiskBytes > c.DiskBytes || u.GPUs > c.GPUs {
			return fmt.Errorf("machine %s is over capacity: reserved %+v of %+v", name, u, c)
		}
	}
	for id, n := range active {
		if n > pools[id].MaxConcurrency {
			return fmt.Errorf("pool %s runs %d workers, limit %d", id, n, pools[id].MaxConcurrency)
		}
	}
	return nil
}

type admissionSimStep struct {
	at         int
	pool, host string
}

type admissionSimOptions struct {
	fairness bool
	limit    int            // stop after this many seconds
	weights  map[string]int // admission weights by pool ID
	// advance replaces the controller's turn rule, for comparison.
	advance func(*Service, core.RunnerPool, time.Time)
}

type admissionSimResult struct {
	waits     [][]float64 // seconds from arrival to job start, per pool
	makespan  int
	discarded int   // GitHub registrations generated and then refused
	overdue   int   // longest time an admissible pool was left waiting, seconds
	held      int   // seconds in which free room was kept for an older, larger job
	finished  int   // jobs that ran to the end
	firstRun  []int // when each pool's first job started, or -1
	trace     []admissionSimStep
}

// simulateAdmission runs jobs until all feasible ones finish, or until the limit.
func simulateAdmission(t *testing.T, opts admissionSimOptions, jobs []admissionSimJob) admissionSimResult {
	t.Helper()
	fairness, limit := opts.fairness, opts.limit
	if opts.advance == nil {
		opts.advance = (*Service).advanceAdmissionTurn
	}
	ctx, epoch := context.Background(), time.Unix(1_800_000_000, 0)
	hosts, pools := admissionSimFleet()
	db := &admissionSimStore{hosts: hosts}
	byID := map[string]core.RunnerPool{}
	for i := range pools {
		pools[i].AdmissionWeight = opts.weights[pools[i].ID]
		p := pools[i]
		db.pools = append(db.pools, p.RunnerPool)
		byID[p.ID] = p.RunnerPool
	}
	svc := &Service{Store: db, Scheduler: scheduler.Scheduler{Store: db}, AdmissionFairness: fairness}
	type listener struct {
		nextTry, commitAt, admissibleSince int
	}
	listeners := make([]listener, len(pools))
	for i := range listeners {
		listeners[i] = listener{nextTry: math.MaxInt, commitAt: -1, admissibleSince: -1}
	}
	out := admissionSimResult{waits: make([][]float64, len(pools)), firstRun: make([]int, len(pools))}
	remaining := 0
	for i := range out.firstRun {
		out.firstRun[i] = -1
	}
	for _, j := range jobs {
		if !pools[j.pool].unfit {
			remaining++
		}
	}
	jobs = slices.Clone(jobs)
	// Jobs that arrived and did not finish, those with a worker, and the
	// indexes of all jobs whose worker still exists.
	outstanding, active, live := make([]int, len(pools)), make([]int, len(pools)), []int{}
	lastArrival := 0
	for _, j := range jobs {
		lastArrival = max(lastArrival, j.arrival)
	}
	worker := func(id string) *core.Worker {
		return &db.workers[slices.IndexFunc(db.workers, func(w core.Worker) bool { return w.ID == id })]
	}
	dirty, fits, protected, admissible := true, false, false, make([]bool, len(pools))
	for now := 0; remaining > 0 && now < limit; now++ {
		clock := epoch.Add(time.Duration(now) * time.Second)
		for i := range db.hosts {
			db.hosts[i].LastSeenAt = clock
		}
		for i := range jobs {
			if now > lastArrival {
				break
			}
			if pool := jobs[i].pool; jobs[i].arrival == now {
				listeners[pool].nextTry = now // GitHub delivers the assignment
				outstanding[pool]++
				dirty = true
			}
		}
		live = slices.DeleteFunc(live, func(i int) bool {
			j := &jobs[i]
			switch {
			case !j.running && now >= j.started:
				j.running, dirty = true, true
				worker(j.workerID).State = core.WorkerBusy
				out.waits[j.pool] = append(out.waits[j.pool], float64(j.started-j.arrival))
				if out.firstRun[j.pool] < 0 {
					out.firstRun[j.pool] = now
				}
			case j.running && !j.cleaning && now >= j.finished:
				j.cleaning, dirty = true, true
				w := worker(j.workerID)
				w.State, w.ProviderHandle = core.WorkerCleanupPending, "container"
				listeners[j.pool].nextTry = now // GitHub delivers the completion
				outstanding[j.pool]--
				active[j.pool]--
				remaining--
				out.finished++
				out.makespan = now
			case j.cleaning && now >= j.released:
				dirty = true
				db.workers = slices.DeleteFunc(db.workers, func(w core.Worker) bool { return w.ID == j.workerID })
				return true
			}
			return false
		})
		// Rotate the order so that no pool profits from its position.
		for n := range pools {
			i := (n + now) % len(pools)
			p, l := pools[i], &listeners[i]
			target := min(outstanding[i], p.MaxConcurrency)
			if l.commitAt == now {
				l.commitAt = -1
				decision, err := svc.selectAdmissionHost(ctx, p.RunnerPool, fairness, clock)
				if err != nil {
					out.discarded++
					l.nextTry = now + admissionSimRetry
					continue
				}
				j := slices.IndexFunc(jobs, func(j admissionSimJob) bool { return j.pool == i && !j.admitted && j.arrival <= now })
				if j < 0 {
					t.Fatalf("t=%ds: pool %s admitted a worker without demand", now, p.ID)
				}
				if p.unfit {
					t.Fatalf("t=%ds: pool %s was placed on %s", now, p.ID, decision.Host.ID)
				}
				job := &jobs[j]
				dirty = true
				job.admitted, job.workerID = true, fmt.Sprintf("w%d", j)
				job.started = now + admissionSimStartup
				job.finished = job.started + job.length
				job.released = job.finished + admissionSimCleanup
				db.workers = append(db.workers, core.Worker{
					ID: job.workerID, HostID: decision.Host.ID, PoolID: p.ID, ProviderID: decision.Host.Provider,
					State: core.WorkerProvisioning, Isolation: p.Isolation, Resources: p.Resources,
					AggregateResources: p.Isolation == core.IsolationContainerDinD && scheduler.HostSupportsAggregateResourceGroups(decision.Host),
				})
				opts.advance(svc, p.RunnerPool, clock)
				out.trace = append(out.trace, admissionSimStep{now, p.ID, decision.Host.ID})
				active[i]++
				live = append(live, j)
				l.nextTry = now
				if err := admissionSimViolation(db.hosts, byID, db.workers); err != nil {
					t.Fatalf("t=%ds: %v", now, err)
				}
			}
			if active[i] >= target {
				if _, waiting := svc.admissionIntents[p.ID]; waiting {
					delete(svc.admissionIntents, p.ID)
					dirty = true
				}
				l.nextTry = math.MaxInt
				continue
			}
			if l.commitAt < 0 && now >= l.nextTry {
				dirty = dirty || svc.admissionIntents[p.ID].Target != target
				svc.recordAdmissionIntent(p.ID, target, clock)
				if _, err := svc.selectAdmissionHost(ctx, p.RunnerPool, fairness, clock); err != nil {
					l.nextTry = now + admissionSimRetry
				} else {
					l.commitAt = now + admissionSimJIT
				}
			}
		}
		// The policy's answers change only with the ledger, the demand, or an
		// intent reaching the protected age, so evaluate them only then.
		for _, intent := range svc.admissionIntents {
			dirty = dirty || clock.Sub(intent.WaitingSince) == admissionSimProtectAfter
		}
		if dirty {
			fits, protected = false, false
			for i, p := range pools {
				intent, waiting := svc.admissionIntents[p.ID]
				if admissible[i] = false; !waiting {
					continue
				}
				_, err := svc.selectAdmissionHost(ctx, p.RunnerPool, fairness, clock)
				admissible[i] = err == nil
				if _, err := svc.Scheduler.SelectFreshHost(ctx, p.RunnerPool, clock); err == nil {
					fits = true
				} else if !p.unfit && clock.Sub(intent.WaitingSince) >= admissionSimProtectAfter {
					protected = true
				}
			}
			dirty = false
		}
		for i := range pools {
			l := &listeners[i]
			if !admissible[i] {
				l.admissibleSince = -1
			} else if l.admissibleSince < 0 {
				l.admissibleSince = now
			} else {
				out.overdue = max(out.overdue, now-l.admissibleSince)
			}
		}
		if fits && !slices.Contains(admissible, true) {
			out.held++
			if !protected {
				t.Fatalf("t=%ds: room is idle although no older job is waiting for it", now)
			}
		}
	}
	return out
}

// admissionSimBurst spreads jobs over two minutes. The web repository sends
// almost half of them. One job that fits no machine arrives first.
func admissionSimBurst(seed int64, total int) []admissionSimJob {
	mix := map[int][]int{20: {9, 4, 2, 2, 2, 1}, 50: {23, 10, 5, 5, 5, 2}, 100: {45, 20, 10, 10, 10, 5}}[total]
	rng, jobs := rand.New(rand.NewSource(seed)), []admissionSimJob{{pool: 6, length: 300}}
	_, pools := admissionSimFleet()
	for pool, count := range mix {
		for range count {
			length := pools[pool].meanSeconds * math.Exp(0.4*rng.NormFloat64())
			jobs = append(jobs, admissionSimJob{pool: pool, arrival: rng.Intn(120), length: int(length)})
		}
	}
	slices.SortStableFunc(jobs, func(a, b admissionSimJob) int { return cmp.Compare(a.arrival, b.arrival) })
	return jobs
}

func admissionSimQuantile(v []float64, q float64) float64 {
	v = slices.Sorted(slices.Values(v))
	return v[int(math.Ceil(q*float64(len(v))))-1]
}

func admissionSimMean(v []float64) float64 {
	sum := 0.0
	for _, x := range v {
		sum += x
	}
	return sum / float64(len(v))
}

// jainIndex is 1 when all values are equal and 1/n when one takes everything.
func jainIndex(v []float64) float64 {
	sum, squares := 0.0, 0.0
	for _, x := range v {
		sum, squares = sum+x, squares+x*x
	}
	return sum * sum / (float64(len(v)) * squares)
}

// Two seeds keep the race-detector run short; the documented table uses 20.
var admissionSimSeeds = flag.Int("admission-sim-seeds", 2, "random workloads per admission simulation")

// Prints the figures quoted in docs/ADMISSION_FAIRNESS.md, which also gives
// the command.
func TestAdmissionSimulationBursts(t *testing.T) {
	seeds := *admissionSimSeeds
	for _, total := range []int{20, 50, 100} {
		for _, fairness := range []bool{false, true} {
			t.Run(fmt.Sprintf("%d jobs fairness=%v", total, fairness), func(t *testing.T) {
				t.Parallel()
				_, pools := admissionSimFleet()
				var all, throughput, index, worst []float64
				byPool := make([][]float64, len(pools))
				discarded, overdue, held := 0, 0, 0
				for seed := range seeds {
					got := simulateAdmission(t, admissionSimOptions{fairness: fairness, limit: 24 * 3600}, admissionSimBurst(int64(seed), total))
					if got.finished != total {
						t.Fatalf("seed %d: %d of %d feasible jobs finished", seed, got.finished, total)
					}
					if len(got.waits[6]) != 0 {
						t.Fatalf("seed %d: the oversized job ran", seed)
					}
					var means []float64
					for i, w := range got.waits[:6] {
						all, byPool[i] = append(all, w...), append(byPool[i], w...)
						means = append(means, admissionSimMean(w))
					}
					throughput = append(throughput, float64(total)*3600/float64(got.makespan))
					index, worst = append(index, jainIndex(means)), append(worst, slices.Max(means))
					discarded, overdue, held = discarded+got.discarded, max(overdue, got.overdue), held+got.held
				}
				// One retry after the release, then the create. A listener that
				// loses the slot between the two waits for one more retry.
				bound := 2*admissionSimRetry + admissionSimJIT
				if overdue > bound {
					t.Errorf("an admissible pool waited %ds for its worker, want at most %ds", overdue, bound)
				}
				t.Logf("wait p50 %.0fs p95 %.0fs, %.1f jobs/h, Jain index %.2f, slowest repository's mean wait %.0fs, longest admissible wait %ds, discarded registrations %.1f per run, room held for %.0fs per run",
					admissionSimQuantile(all, .5), admissionSimQuantile(all, .95), admissionSimMean(throughput), admissionSimMean(index), admissionSimMean(worst), overdue, float64(discarded)/float64(seeds), float64(held)/float64(seeds))
				for i, w := range byPool[:6] {
					t.Logf("  %-9s wait p50 %.0fs p95 %.0fs", pools[i].ID, admissionSimQuantile(w, .5), admissionSimQuantile(w, .95))
				}
			})
		}
	}
}

func admissionSimOverload() []admissionSimJob {
	_, pools := admissionSimFleet()
	rng, jobs := rand.New(rand.NewSource(1)), []admissionSimJob{{pool: 6, length: 300}}
	for pool, count := range []int{2000, 600, 6, 12, 12, 6} {
		for range count {
			length := pools[pool].meanSeconds * math.Exp(0.4*rng.NormFloat64())
			jobs = append(jobs, admissionSimJob{pool: pool, arrival: rng.Intn(120), length: int(length)})
		}
	}
	return jobs
}

// Two repositories keep more small jobs queued than the fleet can run while
// the others each wait with a few jobs. Every feasible pool must get turns
// under fairness. Without it the 16-core job never sees 16 free cores.
func TestAdmissionSimulationSustainedOverload(t *testing.T) {
	const hours = 3
	for _, fairness := range []bool{false, true} {
		t.Run(fmt.Sprintf("fairness=%v", fairness), func(t *testing.T) {
			t.Parallel()
			_, pools := admissionSimFleet()
			got := simulateAdmission(t, admissionSimOptions{fairness: fairness, limit: hours * 3600}, admissionSimOverload())
			for i, w := range got.waits[:6] {
				t.Logf("%-9s %3d jobs started in %d h, first after %ds", pools[i].ID, len(w), hours, got.firstRun[i])
				if fairness && (len(w) < 6 || got.firstRun[i] > 1800) {
					t.Errorf("pool %s made too little progress: %d jobs, first after %ds", pools[i].ID, len(w), got.firstRun[i])
				}
			}
			t.Logf("%.1f jobs/h, room held for %ds", float64(got.finished)/hours, got.held)
			if len(got.waits[6]) != 0 {
				t.Error("the oversized job ran")
			}
			if !fairness && got.firstRun[2] >= 0 {
				t.Errorf("the 16-core pool started after %ds without fairness, so this load no longer shows starvation", got.firstRun[2])
			}
		})
	}
}

// Small jobs that never run out must not keep a 16-core job waiting forever.
// Once its room is protected, it waits at most for a worker admitted just
// before that to start, run and be cleaned up.
func TestAdmissionLargeJobStartsAfterHold(t *testing.T) {
	jobs, longest := []admissionSimJob{{pool: 2, arrival: 600, length: 600}}, 0
	for _, j := range admissionSimOverload() {
		if j.pool < 2 {
			jobs, longest = append(jobs, j), max(longest, j.length)
		}
	}
	limit := int(admissionSimProtectAfter.Seconds()) + admissionSimStartup + longest + admissionSimCleanup +
		2*admissionSimRetry + admissionSimJIT + admissionSimStartup
	for _, fairness := range []bool{false, true} {
		t.Run(fmt.Sprintf("fairness=%v", fairness), func(t *testing.T) {
			t.Parallel()
			got := simulateAdmission(t, admissionSimOptions{fairness: fairness, limit: 3 * 3600}, jobs)
			if len(got.waits[0]) < 100 || len(got.waits[1]) < 50 {
				t.Fatalf("too little competition: %d and %d small jobs", len(got.waits[0]), len(got.waits[1]))
			}
			switch wait := got.waits[2]; {
			case !fairness && len(wait) != 0:
				t.Errorf("the job started after %.0fs without fairness, so this load shows nothing", wait[0])
			case fairness && len(wait) == 0:
				t.Error("the job never started")
			case fairness:
				t.Logf("started after %.0fs, limit %ds", wait[0], limit)
				if wait[0] > float64(limit) {
					t.Errorf("started after %.0fs, want at most %ds", wait[0], limit)
				}
			}
		})
	}
}

var admissionSimHoldTable = flag.Bool("admission-sim-hold-table", false, "print the hold-time figures in docs/ADMISSION_FAIRNESS.md")

// Prints the row of the hold-time table for the current admissionAge, and the
// row for fairness off. It checks nothing that the tests above do not.
func TestAdmissionHoldTimeTable(t *testing.T) {
	if !*admissionSimHoldTable {
		t.Skip("prints documentation figures; needs -admission-sim-hold-table")
	}
	_, pools := admissionSimFleet()
	workload := func(seed int64, mix []int) []admissionSimJob {
		rng, jobs := rand.New(rand.NewSource(seed)), []admissionSimJob{{pool: 6, length: 300}}
		for pool, count := range mix {
			for range count {
				arrival := rng.Intn(120)
				length := pools[pool].meanSeconds * math.Exp(0.4*rng.NormFloat64())
				jobs = append(jobs, admissionSimJob{pool: pool, arrival: arrival, length: int(length)})
			}
		}
		slices.SortStableFunc(jobs, func(a, b admissionSimJob) int { return cmp.Compare(a.arrival, b.arrival) })
		return jobs
	}
	for _, fairness := range []bool{false, true} {
		t.Run(fmt.Sprintf("fairness=%v", fairness), func(t *testing.T) {
			t.Parallel()
			var all, worst, index []float64
			for seed := int64(1000); seed < 1012; seed++ {
				got := simulateAdmission(t, admissionSimOptions{fairness: fairness, limit: 24 * 3600}, workload(seed, []int{45, 20, 10, 10, 10, 5}))
				var means []float64
				for _, w := range got.waits[:6] {
					all, means = append(all, w...), append(means, admissionSimMean(w))
				}
				worst, index = append(worst, slices.Max(means)), append(index, jainIndex(means))
			}
			t.Logf("hold %v: 100 jobs wait p50 %.0fs p95 %.0fs, slowest repository's mean wait %.0fs, Jain index %.2f",
				admissionSimProtectAfter, admissionSimQuantile(all, .5), admissionSimQuantile(all, .95), admissionSimMean(worst), admissionSimMean(index))
			for _, large := range []int{6, 40} {
				var started, first []float64
				never := 0
				for seed := int64(1000); seed < 1008; seed++ {
					got := simulateAdmission(t, admissionSimOptions{fairness: fairness, limit: 3 * 3600}, workload(seed, []int{3000, 900, large, 12, 12, 6}))
					started = append(started, float64(len(got.waits[2])))
					if got.firstRun[2] < 0 {
						never++
					} else {
						first = append(first, float64(got.firstRun[2]))
					}
				}
				t.Logf("%d 16-CPU jobs queued: %.1f started in 3 h, first after %.0fs, none in %d of 8 runs", large, admissionSimMean(started), admissionSimMean(first), never)
			}
		})
	}
}

// Before weights, every committed worker moved its pool to the back. With all
// weights at 1, set or not, each worker must still go to the same pool and
// host in the same second.
func TestAdmissionWeightOneKeepsEveryDecision(t *testing.T) {
	everyWorkerEndsTheTurn := func(s *Service, pool core.RunnerPool, now time.Time) {
		if intent, ok := s.admissionIntents[pool.ID]; ok {
			intent.WaitingSince = now
			s.admissionIntents[pool.ID] = intent
		}
	}
	ones, heavy := map[string]int{}, map[string]int{"web": 10, "firmware": 3}
	_, pools := admissionSimFleet()
	for _, p := range pools {
		ones[p.ID] = 1
	}
	for name, jobs := range map[string][]admissionSimJob{"burst": admissionSimBurst(1, 50), "overload": admissionSimOverload()} {
		for _, fairness := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s fairness=%v", name, fairness), func(t *testing.T) {
				t.Parallel()
				run := func(weights map[string]int, advance func(*Service, core.RunnerPool, time.Time)) []admissionSimStep {
					return simulateAdmission(t, admissionSimOptions{fairness: fairness, limit: 3600, weights: weights, advance: advance}, jobs).trace
				}
				before := run(nil, everyWorkerEndsTheTurn)
				if len(before) < 30 {
					t.Fatalf("only %d admissions compared", len(before))
				}
				if !slices.Equal(before, run(nil, nil)) || !slices.Equal(before, run(ones, nil)) {
					t.Error("weight 1 changed an admission")
				}
				// Weights belong to fairness, and there they must do something.
				if slices.Equal(before, run(heavy, nil)) == fairness {
					t.Errorf("unexpected effect of other weights with fairness=%v", fairness)
				}
			})
		}
	}
}

// Even when the busiest pools have the highest weight and the others the
// lowest, every feasible pool must keep getting turns.
func TestAdmissionWeightsNeverStarve(t *testing.T) {
	for name, weights := range map[string]map[string]int{
		"busy pools favoured": {"web": 10, "service": 10},
		"large jobs favoured": {"firmware": 10},
		"all but one":         {"web": 10, "service": 10, "publisher": 10, "mobile": 10, "vision": 10},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			_, pools := admissionSimFleet()
			got := simulateAdmission(t, admissionSimOptions{fairness: true, limit: 3 * 3600, weights: weights}, admissionSimOverload())
			for i, w := range got.waits[:6] {
				t.Logf("%-9s %3d jobs started, first after %ds", pools[i].ID, len(w), got.firstRun[i])
				if len(w) < 3 || got.firstRun[i] > 3600 {
					t.Errorf("pool %s made too little progress: %d jobs, first after %ds", pools[i].ID, len(w), got.firstRun[i])
				}
			}
		})
	}
}
