package warm

import (
	"flag"
	"fmt"
	"math"
	"math/rand/v2"
	"os"
	"slices"
	"strings"
	"testing"
	"time"
)

// The simulation compares fixed reserves with the policy on made-up arrivals.
// It is a model, not a measurement: see docs/ADAPTIVE_WARM_RUNNERS.md for what
// it assumes. Update the table there with
// go test ./internal/warm -run TestSimulationMatchesDocs -update
var update = flag.Bool("update", false, "rewrite the simulated results in the docs")

const (
	simDays        = 8 // the first day only collects history and is not reported
	simMaxRunners  = 8
	simPollSeconds = 50
	simDecide      = 30
	simDispatch    = 2 // seconds from assignment to job start on a ready runner
	simMaxIdle     = 1800
	simDocs        = "../../docs/ADAPTIVE_WARM_RUNNERS.md"
	simBegin       = "<!-- simulated results: begin -->"
	simEnd         = "<!-- simulated results: end -->"
)

type simJob struct{ at, seconds int }

type simRunner struct {
	created, ready, ends int
	busy                 bool
}

type simResult struct {
	jobs, servedWarm int
	p50, p95         float64
	idleMinutesDay   float64
	maxWarm          int
}

func exponential(r *rand.Rand, mean float64) int {
	return max(1, int(-mean*math.Log(1-r.Float64())))
}

// simArrivals returns the jobs of one scenario in order of arrival.
func simArrivals(name string) []simJob {
	r := rand.New(rand.NewPCG(211, uint64(len(name))))
	var jobs []simJob
	add := func(at int) { jobs = append(jobs, simJob{at: at, seconds: 120 + r.IntN(240)}) }
	for at := 0; ; {
		switch name {
		case "steady":
			at += exponential(r, 300)
		case "bursty":
			at += exponential(r, 1200)
		case "quiet":
			at += exponential(r, 3*3600)
		}
		if at >= simDays*86400 {
			break
		}
		add(at)
		if name == "bursty" {
			for range 1 + r.IntN(4) {
				add(at + r.IntN(20))
			}
		}
	}
	slices.SortStableFunc(jobs, func(a, b simJob) int { return a.at - b.at })
	return jobs
}

// simulate steps one pool second by second. fixed is a constant reserve, or
// negative for the adaptive policy with a minimum idle of zero and a cap of 2.
func simulate(jobs []simJob, fixed int) simResult {
	r := rand.New(rand.NewPCG(7, 7))
	epoch := time.Date(2026, 1, 5, 0, 0, 0, 0, time.UTC)
	clock := func(second int) time.Time { return epoch.Add(time.Duration(second) * time.Second) }
	target := max(0, fixed)
	var (
		state      State
		runners    []*simRunner
		queue      []simJob
		arrivals   []time.Time
		coldStarts []time.Duration
		waits      []float64
		result     simResult
		idle       int
	)
	next := 0
	for now := range simDays * 86400 {
		changed := false
		runners = slices.DeleteFunc(runners, func(x *simRunner) bool {
			done := x.busy && x.ends <= now
			changed = changed || done
			return done
		})
		for next < len(jobs) && jobs[next].at == now {
			queue = append(queue, jobs[next])
			next++
			changed = true
		}
		for _, x := range runners {
			if !x.busy && x.ready <= now && len(queue) > 0 {
				job := queue[0]
				queue = queue[1:]
				begin := now + simDispatch
				x.busy, x.ends = true, begin+job.seconds
				changed = true
				// RunnerHub learns of a job only when it starts.
				arrivals = append(arrivals, clock(job.at))
				if x.created >= job.at {
					coldStarts = append(coldStarts, time.Duration(begin-x.created)*time.Second)
				} else {
					coldStarts = append(coldStarts, time.Duration(x.ready-x.created)*time.Second)
				}
				if job.at >= 86400 {
					result.jobs++
					waits = append(waits, float64(begin-job.at))
					if x.ready <= job.at {
						result.servedWarm++
					}
				}
			}
		}
		if fixed < 0 && now%simDecide == 0 {
			var d Decision
			d, state = Decide(Input{Now: clock(now), Cap: 2, Arrivals: arrivals, ColdStarts: coldStarts}, state)
			target = d.Target
		}
		if now >= 86400 {
			result.maxWarm = max(result.maxWarm, target)
		}
		poll := now%simPollSeconds == 0
		if poll || changed {
			assigned := len(queue)
			for _, x := range runners {
				if x.busy {
					assigned++
				}
			}
			assigned = min(assigned, simMaxRunners)
			want := min(simMaxRunners, assigned+target)
			if poll {
				runners = slices.DeleteFunc(runners, func(x *simRunner) bool { return !x.busy && now-x.ready > simMaxIdle })
			}
			for excess := len(runners) - want; excess > 0; excess-- {
				i := slices.IndexFunc(runners, func(x *simRunner) bool { return !x.busy && x.ready <= now })
				if i < 0 {
					break
				}
				runners = slices.Delete(runners, i, i+1)
			}
			for len(runners) < want {
				runners = append(runners, &simRunner{created: now, ready: now + 35 + r.IntN(26)})
			}
		}
		if now >= 86400 {
			for _, x := range runners {
				if !x.busy && x.ready <= now {
					idle++
				}
			}
		}
	}
	slices.Sort(waits)
	rank := func(q float64) float64 { return waits[int(math.Ceil(q*float64(len(waits))))-1] }
	result.p50, result.p95 = rank(0.50), rank(0.95)
	result.idleMinutesDay = float64(idle) / 60 / (simDays - 1)
	return result
}

func simTable() (string, map[string]map[int]simResult) {
	results := map[string]map[int]simResult{}
	var b strings.Builder
	b.WriteString("| Arrivals | Reserve | Jobs | p50 wait | p95 wait | Served warm | Idle runner-minutes per day |\n")
	b.WriteString("| --- | --- | ---: | ---: | ---: | ---: | ---: |\n")
	for _, scenario := range []string{"steady", "bursty", "quiet"} {
		jobs := simArrivals(scenario)
		results[scenario] = map[int]simResult{}
		for _, fixed := range []int{0, 1, 2, -1} {
			got := simulate(jobs, fixed)
			results[scenario][fixed] = got
			label := fmt.Sprint(fixed)
			if fixed < 0 {
				label = "adaptive (0 to 2)"
			}
			fmt.Fprintf(&b, "| %s | %s | %d | %.0f s | %.0f s | %.0f%% | %.0f |\n", scenario, label, got.jobs, got.p50, got.p95,
				100*float64(got.servedWarm)/float64(got.jobs), got.idleMinutesDay)
		}
	}
	return b.String(), results
}

func TestSimulationMatchesDocs(t *testing.T) {
	table, results := simTable()
	for scenario, byReserve := range results {
		adaptive, none, two := byReserve[-1], byReserve[0], byReserve[2]
		if adaptive.maxWarm > 2 || adaptive.idleMinutesDay > two.idleMinutesDay || adaptive.p95 > none.p95 {
			t.Errorf("%s: adaptive %+v is outside the bounds set by %+v and %+v", scenario, adaptive, none, two)
		}
	}
	if quiet := results["quiet"][-1]; quiet.idleMinutesDay > 60 {
		t.Errorf("a quiet pool spends %.0f idle minutes a day", quiet.idleMinutesDay)
	}
	raw, err := os.ReadFile(simDocs)
	if err != nil {
		t.Fatal(err)
	}
	before, rest, ok := strings.Cut(string(raw), simBegin)
	_, after, ok2 := strings.Cut(rest, simEnd)
	if !ok || !ok2 {
		t.Fatal("the docs have no place for the simulated results")
	}
	want := before + simBegin + "\n" + table + simEnd + after
	if *update {
		if err := os.WriteFile(simDocs, []byte(want), 0o600); err != nil {
			t.Fatal(err)
		}
	} else if string(raw) != want {
		t.Errorf("docs differ from the simulation; run with -update. Now:\n%s", table)
	}
}
