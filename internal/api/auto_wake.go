package api

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/fleet"
	"github.com/eutelic/runnerhub/internal/publicerr"
	"github.com/eutelic/runnerhub/internal/scheduler"
)

const (
	autoWakeInterval = time.Minute
	// autoWakeGrace is how long jobs must have been waiting, so that a job an
	// awake host is about to take does not wake another machine. New demand is
	// checked again after this time instead of the whole interval.
	autoWakeGrace = 30 * time.Second
	// autoWakeEvidenceTTL is when unconfirmed demand, notes and a listener's job
	// count are forgotten. An idle listener asks GitHub for its count about every
	// two minutes, retries a failure within a minute, and reports it every 10
	// seconds.
	autoWakeEvidenceTTL = 3 * time.Minute

	waitHostWaking  = "host_waking"
	waitWakeBlocked = "wake_blocked"
)

// autoWaker is the memory of automatic wake between passes. Losing it in a
// restart only delays a wake: attempts and failures are stored on the host.
type autoWaker struct {
	mu     sync.Mutex
	demand map[string]wakeDemand // by pool ID
	notes  map[string]wakeNote   // by pool ID
}

type wakeDemand struct{ since, seen time.Time }

type wakeNote struct {
	code, detail string
	hosts        []string
	at           time.Time
}

func (s *Service) autoWakeCooldown() time.Duration {
	if s.AutoWakeCooldown <= 0 {
		return core.DefaultAutoWakeCooldown
	}
	return s.AutoWakeCooldown
}

// RunAutoWake wakes sleeping hosts for queued jobs that no awake host can take.
func (s *Service) RunAutoWake(ctx context.Context) {
	// After a restart, awake hosts and listeners first need time to report in.
	timer := time.NewTimer(autoWakeInterval)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		waiting, err := s.autoWakePass(ctx, time.Now().UTC())
		if err != nil && ctx.Err() == nil {
			log.Printf("automatic wake: %v", err)
		}
		if waiting {
			timer.Reset(autoWakeGrace)
		} else {
			timer.Reset(autoWakeInterval)
		}
	}
}

// autoWakePass reports whether new demand is waiting for its grace period.
func (s *Service) autoWakePass(ctx context.Context, now time.Time) (bool, error) {
	maintenance, err := s.maintenanceState(ctx)
	if err != nil {
		return false, err
	}
	hosts, workers, err := s.Store.PlacementSnapshot(ctx)
	if err != nil {
		return false, err
	}
	options, blocked := s.wakeOptions(hosts, now)
	if maintenance.Paused || len(options) == 0 {
		s.autoWake.forget()
		return false, nil
	}
	pools, err := s.Store.ListPools(ctx)
	if err != nil {
		return false, err
	}
	refusals, err := s.runnerRefusals(ctx, now)
	if err != nil {
		return false, err
	}
	// A host is not worth waking for a runner that GitHub refuses.
	pools = slices.DeleteFunc(s.wakePools(pools, now), func(p core.RunnerPool) bool {
		refusal, ok := fleet.PoolRunnerRefusal(refusals, p)
		return ok && refusal.Blocked(now) != ""
	})
	planner := scheduler.NewWakePlanner(hosts, workers, options, now)
	workersNeeded, checked := s.wakeDemand(planner, pools, scheduler.WithoutDormant(hosts, workers), now)
	needs, waiting := s.autoWake.settle(pools, workersNeeded, checked, now)

	names, byID := make(map[string]string, len(hosts)), make(map[string]core.Host, len(hosts))
	for _, h := range hosts {
		names[h.ID], byID[h.ID] = cmp.Or(h.Name, h.ID), h
	}
	notes := map[string]wakeNote{}
	for i, plan := range planner.Plan(needs) {
		waking, problems := plan.Waking, []string{}
		reason := "for queued jobs in pool " + cmp.Or(needs[i].Pool.Name, needs[i].Pool.ID)
		for _, id := range plan.Wake {
			if _, err := s.startWake(ctx, id, wakeRequest{actor: "system", reason: reason}, now); err != nil {
				problems = append(problems, names[id]+": "+publicerr.Reason("wake host "+id, err))
				continue
			}
			waking = append(waking, id)
		}
		for _, id := range plan.Blocked {
			problems = append(problems, names[id]+": "+blocked[id])
		}
		for _, id := range plan.Dormant {
			h := byID[id]
			if options[id] == scheduler.WakeInProgress {
				// Once it is up, its runner takes a job or makes room.
				if !slices.Contains(waking, id) {
					waking = append(waking, id)
				}
				continue
			}
			sender := ""
			if h.WakeSettings != nil {
				sender = wakeSenderOffline(*h.WakeSettings, byID[h.WakeSettings.ViaHostID], now)
			}
			problems = append(problems, names[id]+": "+dormantRunnerNote(h, blocked[id], sender, now))
		}
		if note, ok := newWakeNote(waking, problems, names, now); ok {
			notes[plan.PoolID] = note
		}
	}
	s.autoWake.setNotes(notes)
	return waiting, nil
}

// dormantRunnerNote explains a sleeping host that is not being woken, and
// whose runner without a job fills the pool's limit. held is why automatic wake
// leaves the host asleep, if it opted in. senderOffline is why its wake packet
// cannot be sent, if so. Waking it by hand is only suggested when RunnerHub
// would accept that.
func dormantRunnerNote(h core.Host, held, senderOffline string, now time.Time) string {
	var reasons []string
	if h.SchedulingDisabled {
		reasons = append(reasons, "it is disabled for scheduling")
	}
	if h.LostCleanupFull() {
		reasons = append(reasons, "its lost-worker quarantine is full")
	}
	switch u := h.UnavailableAt(now); {
	case held != "" && held != senderOffline:
		reasons = append(reasons, held)
	case held == "" && u != nil:
		reasons = append(reasons, "it is "+u.Reason)
	}
	note := "its idle runner counts towards the pool's limit, so another host would not help"
	if len(reasons) > 0 {
		note += ", and " + strings.Join(reasons, " and ")
	}
	switch {
	case h.WakeSettings == nil:
		return note + " (wait until RunnerHub removes the runner)"
	case senderOffline != "":
		return note + " (" + senderOffline + ", so it cannot be woken by hand either; wait until RunnerHub removes the runner)"
	}
	return note + " (wake it by hand, or wait until RunnerHub removes the runner)"
}

// wakeOptions leaves out hosts that automatic wake has nothing to do with. The
// planner applies the placement rules, including schedules and maintenance.
func (s *Service) wakeOptions(hosts []core.Host, now time.Time) (map[string]scheduler.WakeOption, map[string]string) {
	byID := make(map[string]core.Host, len(hosts))
	for _, h := range hosts {
		byID[h.ID] = h
	}
	options, blocked := map[string]scheduler.WakeOption{}, map[string]string{}
	for _, h := range hosts {
		if h.State != core.HostOffline || h.WakeSettings == nil {
			continue
		}
		if h.WakeState(now) == core.WakeWaking {
			options[h.ID] = scheduler.WakeInProgress // Also if woken by hand.
			continue
		}
		if !h.WakeSettings.AutoWake {
			continue
		}
		reason := cmp.Or(s.autoWakeHold(h, now), wakeSenderOffline(*h.WakeSettings, byID[h.WakeSettings.ViaHostID], now))
		if reason == "" {
			options[h.ID] = scheduler.WakeReady
			continue
		}
		options[h.ID], blocked[h.ID] = scheduler.WakeBlocked, reason
	}
	return options, blocked
}

// autoWakeHold explains why a host that opted in must stay asleep for now. A
// host that could take no work by the time it has started is not worth waking.
func (s *Service) autoWakeHold(h core.Host, now time.Time) string {
	if u := h.UnavailableAt(now); u != nil {
		return "it is " + u.Reason
	}
	if u := h.UnavailableDuring(now, now.Add(s.wakeTimeout())); u != nil {
		return "by the time it has started it would be " + u.Reason
	}
	return h.AutoWakeHold(now, s.autoWakeCooldown())
}

// autoWakeable repeats the host's own conditions when the attempt is stored.
func (s *Service) autoWakeable(h core.Host, now time.Time) error {
	reason := s.autoWakeHold(h, now)
	switch {
	case !h.WakeSettings.AutoWake:
		reason = "automatic wake is off"
	case h.SchedulingDisabled:
		reason = "it is disabled for scheduling"
	}
	if reason == "" {
		return nil
	}
	return hostStatusError{http.StatusConflict, errors.New(reason)}
}

// wakePools returns, by ID, the pools whose listener could start a runner once
// a host is awake.
func (s *Service) wakePools(pools []core.RunnerPool, now time.Time) []core.RunnerPool {
	statuses := s.scaleSetStatusSnapshot()
	var out []core.RunnerPool
	for _, pool := range pools {
		if queueListenerEvidence(pool, statuses[pool.ID], now).ListenerState == "ready" {
			out = append(out, pool)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// wakeDemand counts the workers that pools need beyond what awake hosts can
// take, for pools that a sleeping host could serve. checked has the pools whose
// count is known.
//
// GitHub assigns jobs only up to the capacity a pool advertises, which leaves
// out sleeping hosts. A listener's target counts assigned jobs, so GitHub's
// count of available jobs matters as well. Without a recent one nothing is
// known, and the pool wakes no host. workers leaves out dormant runners, which
// cannot take a job.
func (s *Service) wakeDemand(planner scheduler.WakePlanner, pools []core.RunnerPool, workers []core.Worker, now time.Time) (needed map[string]int, checked map[string]bool) {
	needed, checked = map[string]int{}, map[string]bool{}
	statuses, targets := s.scaleSetStatusSnapshot(), s.warmDemandSnapshot(now)
	for _, pool := range pools {
		jobs := statuses[pool.ID].Jobs
		if jobs == nil || now.Sub(jobs.ObservedAt) >= autoWakeEvidenceTTL {
			continue
		}
		checked[pool.ID] = true
		if planner.AwakeHostFits(pool) {
			continue
		}
		// GitHub does not say whether a job can be both available and assigned, so
		// the two are not added up. Runners without a job take available ones.
		counts := scheduler.CountPoolWorkers(pool.ID, workers)
		needed[pool.ID] = max(0, jobs.Available-(counts.ActiveWorkers-counts.BusyWorkers), targets[pool.ID].Target-counts.ActiveWorkers)
	}
	return needed, checked
}

// settle returns the demand that has lasted for the grace period, and whether
// newer demand is still waiting for it.
func (w *autoWaker) settle(pools []core.RunnerPool, needed map[string]int, checked map[string]bool, now time.Time) (needs []scheduler.WakeNeed, waiting bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	demand := map[string]wakeDemand{}
	for _, pool := range pools {
		d, known := w.demand[pool.ID]
		if known && now.Sub(d.seen) >= autoWakeEvidenceTTL {
			d, known = wakeDemand{}, false
		}
		if needed[pool.ID] == 0 {
			if known && !checked[pool.ID] {
				demand[pool.ID] = d
			}
			continue
		}
		if !known {
			d.since = now
		}
		d.seen = now
		demand[pool.ID] = d
		if now.Sub(d.since) < autoWakeGrace {
			waiting = true
			continue
		}
		needs = append(needs, scheduler.WakeNeed{Pool: pool, Workers: needed[pool.ID]})
	}
	w.demand = demand
	return needs, waiting
}

func newWakeNote(waking, problems []string, names map[string]string, now time.Time) (wakeNote, bool) {
	note := wakeNote{code: waitWakeBlocked, hosts: waking, at: now}
	var parts []string
	if len(waking) > 0 {
		note.code = waitHostWaking
		var labels []string
		for _, id := range waking {
			labels = append(labels, names[id])
		}
		parts = append(parts, "Waking "+strings.Join(labels, ", ")+".")
	}
	if len(problems) > 0 {
		parts = append(parts, fmt.Sprintf("Not woken: %s.", strings.Join(problems, "; ")))
	}
	note.detail = strings.Join(parts, " ")
	return note, len(parts) > 0
}

func (w *autoWaker) setNotes(notes map[string]wakeNote) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.notes = notes
}

func (w *autoWaker) forget() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.demand, w.notes = nil, nil
}

// explain adds the outcome of the last pass to a pool's placement reason. The
// listener's target can be missing: these jobs may not be assigned to it yet.
func (w *autoWaker) explain(row *scheduler.PoolAdmission, poolID string, hosts []core.Host, now time.Time) {
	if row == nil || row.ListenerState != "ready" || row.WaitReason == "pool_concurrency" {
		return
	}
	w.mu.Lock()
	note, ok := w.notes[poolID]
	w.mu.Unlock()
	if !ok || now.Sub(note.at) >= autoWakeEvidenceTTL {
		return
	}
	if note.code == waitHostWaking && !slices.ContainsFunc(hosts, func(h core.Host) bool {
		return slices.Contains(note.hosts, h.ID) && h.State == core.HostOffline && h.WakeState(now) == core.WakeWaking
	}) {
		return // It woke, or failed to, since then.
	}
	row.WaitReason, row.WaitDetail = note.code, note.detail
}
