package scheduler

import (
	"math"
	"math/rand"
	"slices"
	"strconv"
	"testing"

	"github.com/eutelic/runnerhub/internal/core"
)

// The simulation drives the real placement code with a synthetic week of jobs
// to estimate queue delay under CPU overcommit. Known from production (7 days
// to 2026-12-22): 1431 jobs, 5-core requests, about 31% mean CPU use, peaks at
// the limit, a 32-core and a 6-core host, and queue delay p50 79s / p95 1035s.
// Arrival bursts, job length and startup time are not known. They were chosen
// so factor 1 lands near those two percentiles; the results are estimates.
const (
	simStep       = 5 // seconds
	simJobs       = 1431
	simWeek       = 7 * 24 * 3600
	simStartup    = 60 // seconds from placement to job start
	simJobCores   = 5.0
	simQuietCores = 0.5
	simPeakShare  = 0.233 // 0.233*5 + 0.767*0.5 = 31% of 5 cores
	simMeanPeak   = 60.0  // seconds
)

type simWorkload struct {
	meanBurst     float64 // jobs that arrive together
	medianSeconds float64 // uncontended job length
}

type simJob struct {
	arrival, started int
	length, left     float64
	finished         int
	peak             bool
	phaseLeft        float64
	worker           int
}

type simResult struct{ p50, p95, stretchP95, peakJobs float64 }

func simArrivals(rng *rand.Rand, w simWorkload) []*simJob {
	var jobs []*simJob
	for len(jobs) < simJobs {
		at := rng.Intn(simWeek)
		for n := 1 + int(rng.ExpFloat64()*w.meanBurst); n > 0 && len(jobs) < simJobs; n-- {
			length := w.medianSeconds * math.Exp(0.6*rng.NormFloat64())
			jobs = append(jobs, &simJob{arrival: at, length: length, left: length})
		}
	}
	slices.SortStableFunc(jobs, func(a, b *simJob) int { return a.arrival - b.arrival })
	return jobs
}

func simulateQueue(seed int64, w simWorkload, percent int, jobMemory int64) simResult {
	rng := rand.New(rand.NewSource(seed))
	queue := simArrivals(rng, w)
	all := slices.Clone(queue)
	pool := overcommitPool(simJobCores*1000, jobMemory)
	big, nas := overcommitHost("compute", 32, percent, busyAt(0)), overcommitHost("nas", 6, 0, busyAt(0))
	big.Capacity.MemoryBytes, nas.Capacity.MemoryBytes, big.Priority = 53*gib, 31*gib, 100
	hosts := []core.Host{big, nas}
	cores := map[string]float64{"compute": 32, "nas": 6}
	running := map[string][]*simJob{}
	var workers []core.Worker
	var recent []float64
	maxRunning, nextID, arrived := 0, 0, 0
	for now := 0; arrived < len(queue) || len(workers) > 0; now += simStep {
		for _, h := range hosts {
			demand := 0.0
			for _, j := range running[h.ID] {
				if now < j.started {
					continue
				}
				if j.phaseLeft <= 0 {
					j.peak = rng.Float64() < 0.5
					j.phaseLeft = rng.ExpFloat64() * simMeanPeak
					if !j.peak {
						j.phaseLeft *= (1 - simPeakShare) / simPeakShare
					}
				}
				demand += simQuietCores
				if j.peak {
					demand += simJobCores - simQuietCores
				}
			}
			rate := min(1, cores[h.ID]/max(demand, 1e-9))
			if h.ID == "compute" {
				recent = append(recent, min(1, demand/cores[h.ID]))
				recent = recent[max(0, len(recent)-60/simStep):]
				sum := 0.0
				for _, v := range recent {
					sum += v
				}
				hosts[0].CPUBusyPercent = busyAt(int(math.Ceil(100 * sum / float64(len(recent)))))
			}
			running[h.ID] = slices.DeleteFunc(running[h.ID], func(j *simJob) bool {
				if now < j.started {
					return false
				}
				j.left -= rate * simStep
				j.phaseLeft -= rate * simStep
				if j.left > 0 {
					return false
				}
				j.finished = now + simStep
				workers = slices.DeleteFunc(workers, func(w core.Worker) bool { return w.ID == strconv.Itoa(j.worker) })
				return true
			})
		}
		for arrived < len(queue) && queue[arrived].arrival <= now {
			choices, err := newPlacementSnapshot(hosts, workers).rank(pool)
			if err != nil {
				break
			}
			j := queue[arrived]
			arrived++
			nextID++
			j.worker, j.started = nextID, now+simStartup
			host := choices[0].Host.ID
			workers = append(workers, core.Worker{ID: strconv.Itoa(nextID), HostID: host, PoolID: pool.ID, ProviderID: "docker", State: core.WorkerBusy, Isolation: pool.Isolation, Resources: pool.Resources})
			running[host] = append(running[host], j)
		}
		maxRunning = max(maxRunning, len(workers))
	}
	var delay, stretch []float64
	for _, j := range all {
		delay = append(delay, float64(j.started-j.arrival))
		stretch = append(stretch, float64(j.finished-j.started)/j.length)
	}
	return simResult{p50: quantile(delay, 0.5), p95: quantile(delay, 0.95), stretchP95: quantile(stretch, 0.95), peakJobs: float64(maxRunning)}
}

func quantile(v []float64, q float64) float64 {
	slices.Sort(v)
	return v[int(q*float64(len(v)-1))]
}

func simulateSeeds(w simWorkload, percent int, jobMemory int64, seeds int) simResult {
	var p50, p95, stretch, peak []float64
	for seed := range seeds {
		r := simulateQueue(int64(seed), w, percent, jobMemory)
		p50, p95, stretch, peak = append(p50, r.p50), append(p95, r.p95), append(stretch, r.stretchP95), append(peak, r.peakJobs)
	}
	return simResult{quantile(p50, 0.5), quantile(p95, 0.5), quantile(stretch, 0.5), quantile(peak, 0.5)}
}

// Run with -v to print the table quoted in docs/CPU_OVERCOMMIT.md.
func TestCPUOvercommitQueueDelayEstimate(t *testing.T) {
	seeds := 9
	if testing.Short() {
		seeds = 3
	}
	for _, w := range []struct {
		name string
		simWorkload
	}{{"smaller bursts, longer jobs", simWorkload{6, 300}}, {"larger bursts, shorter jobs", simWorkload{7, 240}}} {
		base := simulateSeeds(w.simWorkload, 100, 4*gib, seeds)
		t.Logf("%s, 4 GiB jobs, factor 1.00: queue p50 %.0fs p95 %.0fs, at most %.0f jobs, p95 slowdown %.2fx", w.name, base.p50, base.p95, base.peakJobs, base.stretchP95)
		if base.p50 < 40 || base.p50 > 160 || base.p95 < 700 || base.p95 > 1400 {
			t.Errorf("%s no longer resembles production (p50 79s, p95 1035s): %+v", w.name, base)
		}
		for _, percent := range []int{125, 150, 200} {
			got := simulateSeeds(w.simWorkload, percent, 4*gib, seeds)
			t.Logf("%s, 4 GiB jobs, factor %.2f: queue p50 %.0fs p95 %.0fs, at most %.0f jobs, p95 slowdown %.2fx", w.name, float64(percent)/100, got.p50, got.p95, got.peakJobs, got.stretchP95)
			if got.p95 >= base.p95 {
				t.Errorf("factor %d did not shorten the estimated queue: %.0fs vs %.0fs", percent, got.p95, base.p95)
			}
		}
		// Six 8 GiB jobs fill the host's 53 GiB, so CPU overcommit adds nothing.
		if plain, over := simulateSeeds(w.simWorkload, 100, 8*gib, 1), simulateSeeds(w.simWorkload, 200, 8*gib, 1); plain != over {
			t.Errorf("memory-bound jobs changed with overcommit: %+v vs %+v", plain, over)
		}
	}
}
