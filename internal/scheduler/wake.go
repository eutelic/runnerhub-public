package scheduler

import (
	"maps"
	"slices"
	"time"

	"github.com/eutelic/runnerhub/internal/core"
)

// WakeOption is what automatic wake may do with an offline host.
type WakeOption int

const (
	WakeNever      WakeOption = iota
	WakeInProgress            // Someone already asked for it to be woken.
	WakeReady
	WakeBlocked // It opted in, but cannot be woken right now.
)

// WakeNeed is how many more workers a pool needs than awake hosts can take.
type WakeNeed struct {
	Pool    core.RunnerPool
	Workers int
}

// WakePlan lists, by ID, the hosts that matter to one need.
type WakePlan struct {
	PoolID string
	// Waking hosts are being woken already, for this or another need.
	Waking []string
	// Wake has at most one host per needed worker.
	Wake []string
	// Blocked hosts could have taken a worker that is still unplaced.
	Blocked []string
	// Dormant hosts will not be woken, but their runners without a job fill the
	// pool's limit, so that a worker is still unplaced.
	Dormant []string
}

// WakePlanner places workers on sleeping hosts as if they were awake, by the
// same rules as SelectHost. It is only used to decide which hosts to wake:
// nothing here counts as capacity for admission or for GitHub.
type WakePlanner struct {
	awake    placementSnapshot
	sleeping placementSnapshot
	options  map[string]WakeOption
	// dormant counts runners without a job, by offline host and pool.
	dormant map[dormantKey]int
}

type dormantKey struct{ host, pool string }

// dormantRunner reports whether a worker on an offline host never had a job. It
// takes none while the host sleeps, but admission still counts it. Once the
// host wakes, the runner either continues or makes room for a new one.
func dormantRunner(w core.Worker) bool {
	return CountsTowardPoolConcurrency(w.State) && w.State != core.WorkerBusy && !w.HasJobEvidence()
}

func offlineHosts(hosts []core.Host) map[string]bool {
	offline := map[string]bool{}
	for _, h := range hosts {
		offline[h.ID] = h.State == core.HostOffline
	}
	return offline
}

// WithoutDormant leaves out runners that wait for a job on offline hosts.
func WithoutDormant(hosts []core.Host, workers []core.Worker) []core.Worker {
	offline := offlineHosts(hosts)
	return slices.DeleteFunc(slices.Clone(workers), func(w core.Worker) bool { return offline[w.HostID] && dormantRunner(w) })
}

func NewWakePlanner(hosts []core.Host, workers []core.Worker, options map[string]WakeOption, now time.Time) WakePlanner {
	p := WakePlanner{awake: newPlacementSnapshot(hosts, workers).withFreshHosts(now), options: map[string]WakeOption{}, dormant: map[dormantKey]int{}}
	offline := offlineHosts(hosts)
	for _, w := range workers {
		if offline[w.HostID] && dormantRunner(w) {
			p.dormant[dormantKey{w.HostID, w.PoolID}]++
		}
	}
	// Another agent on the same machine shows that the machine is awake.
	running := map[string]bool{}
	for _, h := range hosts {
		if (h.State == core.HostOnline || h.State == core.HostDraining) && now.Sub(h.LastSeenAt) < time.Minute {
			running[PlacementDomainKey(h)] = true
		}
	}
	assumed := slices.Clone(hosts)
	for i := range assumed {
		h := &assumed[i]
		if h.State == core.HostOffline && options[h.ID] != WakeNever && !running[PlacementDomainKey(*h)] {
			h.State = core.HostOnline
			p.options[h.ID] = options[h.ID]
		}
	}
	p.sleeping = newPlacementSnapshot(assumed, workers)
	return p
}

// AwakeHostFits reports whether an awake host can take the pool's next worker.
func (p WakePlanner) AwakeHostFits(pool core.RunnerPool) bool {
	_, err := p.awake.rank(pool)
	return err == nil
}

// Plan fills hosts that are already waking first, then wakes one more host at a
// time in placement order. Needs share the hosts, in the order given. A pool's
// dormant runner serves one worker once its host wakes. Nothing else can use
// its room or its place in the pool's limit, because admission counts it too.
func (p WakePlanner) Plan(needs []WakeNeed) []WakePlan {
	s := p.sleeping
	s.domains = maps.Clone(p.sleeping.domains)
	run := &wakeRun{WakePlanner: p, left: s, dormant: maps.Clone(p.dormant), waking: map[string]bool{}}
	for _, h := range s.hosts {
		if p.options[h.ID] == WakeInProgress {
			run.waking[PlacementDomainKey(h)] = true
		}
	}
	plans := make([]WakePlan, 0, len(needs))
	for _, need := range needs {
		plans = append(plans, run.plan(need))
	}
	return plans
}

// wakeRun is what is left while one plan is made.
type wakeRun struct {
	WakePlanner
	left    placementSnapshot
	dormant map[dormantKey]int
	waking  map[string]bool // by placement domain: one packet wakes them all
}

func (r *wakeRun) isWaking(h core.Host) bool { return r.waking[PlacementDomainKey(h)] }

func (r *wakeRun) plan(need WakeNeed) WakePlan {
	plan := WakePlan{PoolID: need.Pool.ID}
	room := need.Workers
	if limit := need.Pool.MaxConcurrency; limit > 0 {
		room = limit - r.left.active[need.Pool.ID]
	}
	for range max(0, need.Workers) {
		if host, ok := r.take(need.Pool, &room, r.isWaking); ok {
			if !slices.Contains(plan.Waking, host.ID) && !slices.Contains(plan.Wake, host.ID) {
				plan.Waking = append(plan.Waking, host.ID)
			}
			continue
		}
		if host, ok := r.take(need.Pool, &room, func(h core.Host) bool { return r.options[h.ID] == WakeReady }); ok {
			r.waking[PlacementDomainKey(host)] = true
			plan.Wake = append(plan.Wake, host.ID)
			continue
		}
		hosts, _ := r.candidates(need.Pool, room, func(h core.Host) bool { return r.options[h.ID] == WakeBlocked })
		for _, host := range hosts {
			plan.Blocked = append(plan.Blocked, host.ID)
		}
		if room <= 0 {
			plan.Dormant = r.dormantHosts(need.Pool.ID, plan.Blocked)
		}
		break
	}
	return plan
}

// dormantHosts lists hosts that still have an unused dormant runner of the pool.
func (r *wakeRun) dormantHosts(pool string, except []string) []string {
	var out []string
	for key, n := range r.dormant {
		if n > 0 && key.pool == pool && !slices.Contains(except, key.host) {
			out = append(out, key.host)
		}
	}
	slices.Sort(out)
	return out
}

// take reserves one worker on the best of the hosts.
func (r *wakeRun) take(pool core.RunnerPool, room *int, use func(core.Host) bool) (core.Host, bool) {
	hosts, dormant := r.candidates(pool, *room, use)
	if len(hosts) == 0 {
		return core.Host{}, false
	}
	if dormant > 0 {
		r.dormant[dormantKey{hosts[0].ID, pool.ID}]--
	} else {
		r.left.hold(pool, hosts[0])
		*room--
	}
	return hosts[0], true
}

// candidates lists hosts that could serve one more worker, best first. The
// first ones, as many as dormant says, do so with a dormant runner.
func (r *wakeRun) candidates(pool core.RunnerPool, room int, use func(core.Host) bool) (hosts []core.Host, dormant int) {
	some := r.left
	some.hosts = nil
	for _, h := range r.left.hosts {
		if r.options[h.ID] == WakeNever || !use(h) {
			continue
		}
		some.hosts = append(some.hosts, h)
		if r.dormant[dormantKey{h.ID, pool.ID}] > 0 && schedulableHost(h) {
			hosts = append(hosts, h)
		}
	}
	dormant = len(hosts)
	if room <= 0 {
		return hosts, dormant
	}
	choices, _ := some.rank(pool)
	for _, choice := range choices {
		if !slices.ContainsFunc(hosts, func(h core.Host) bool { return h.ID == choice.Host.ID }) {
			hosts = append(hosts, choice.Host)
		}
	}
	return hosts, dormant
}
