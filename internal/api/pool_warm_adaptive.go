package api

import (
	"cmp"
	"context"
	"log"
	"slices"
	"sync"
	"time"

	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/scheduler"
	"github.com/eutelic/runnerhub/internal/store"
	"github.com/eutelic/runnerhub/internal/warm"
)

// Every listener poll and dashboard refresh asks for a decision. They share one
// read of the job history for this long. A failed read is retried as rarely.
const (
	warmHistoryTTL     = 30 * time.Second
	warmHistoryTimeout = 30 * time.Second
)

// adaptiveWarm is the memory of the adaptive policy. It is not stored: after a
// restart each pool continues from the unused warm workers in the ledger.
type adaptiveWarm struct {
	// readMu is held while reading the history, mu only for memory access.
	readMu sync.Mutex

	mu     sync.Mutex
	states map[string]warm.State
	// readAt is the last try. A pool has no history until a read succeeds.
	readAt  map[string]time.Time
	history map[string]warmHistory
}

type warmHistory struct {
	readAt     time.Time
	arrivals   []time.Time
	coldStarts []time.Duration
}

// poolWarmStatus adds the adaptive decision to warmStatus. The history read can
// be slow, so callers must not hold workerScheduleMu.
func (s *Service) poolWarmStatus(ctx context.Context, pool core.RunnerPool, pools []core.RunnerPool, hosts []core.Host, workers []core.Worker, demand map[string]scheduler.AdmissionDemand, paused bool, now time.Time) poolWarmStatus {
	s.refreshWarmHistory(ctx, now, pool)
	return s.poolWarmStatusFromMemory(pool, pools, hosts, workers, demand, paused, now)
}

// poolWarmStatusFromMemory uses the history that was read last, and remembers
// the decision.
func (s *Service) poolWarmStatusFromMemory(pool core.RunnerPool, pools []core.RunnerPool, hosts []core.Host, workers []core.Worker, demand map[string]scheduler.AdmissionDemand, paused bool, now time.Time) poolWarmStatus {
	status, next := s.previewWarmStatus(pool, pools, hosts, workers, demand, paused, now)
	a := &s.adaptiveWarm
	a.mu.Lock()
	defer a.mu.Unlock()
	if pool.AdaptiveWarmMax == 0 {
		// Turning the policy on again starts afresh.
		delete(a.states, pool.ID)
		delete(a.readAt, pool.ID)
		delete(a.history, pool.ID)
	} else if next != nil {
		if a.states == nil {
			a.states = make(map[string]warm.State)
		}
		a.states[pool.ID] = *next
	}
	return status
}

// previewWarmStatus only looks. It returns the state to remember, or nil if
// there is nothing to remember.
func (s *Service) previewWarmStatus(pool core.RunnerPool, pools []core.RunnerPool, hosts []core.Host, workers []core.Worker, demand map[string]scheduler.AdmissionDemand, paused bool, now time.Time) (poolWarmStatus, *warm.State) {
	status := warmStatus(pool, pools, hosts, workers, demand, paused, now)
	if pool.AdaptiveWarmMax == 0 {
		return status, nil
	}
	suppressed := status.WarmBlockedReason
	if suppressed == "" && !hasAwakeHost(pool, hosts, now) {
		suppressed = "No compatible host is awake and taking work"
	}
	unused := unusedWarmWorkers(pool.ID, workers)
	decision, next := s.decideWarm(pool, suppressed, unused, now)
	status.Adaptive, status.WarmTarget = &decision, &decision.Target
	status.WarmSlots = max(0, decision.Target-unused)
	// Listeners that do not know WarmTarget still drop to zero this way.
	status.WarmAllowed = decision.Target > 0
	status.WarmBlockedReason = ""
	if !status.WarmAllowed {
		status.WarmBlockedReason = decision.Reason
	}
	return status, next
}

// hasAwakeHost ignores reservations: a full host is not asleep. It also ignores
// a runner that GitHub refuses, or the drop to zero would retire the idle runner
// that is testing it. Placement skips that host anyway.
func hasAwakeHost(pool core.RunnerPool, hosts []core.Host, now time.Time) bool {
	return slices.ContainsFunc(hosts, func(host core.Host) bool {
		host.HeldRunners, host.RunnerStartRetries = nil, nil
		return host.LastSeenAt.After(now.Add(-time.Minute)) && scheduler.HostRejectionReason(host, pool, core.Resources{}) == ""
	})
}

// refreshWarmHistory reads the job history of the adaptive pools among pools, in
// one time limit for all of them. The read is shared, so one caller going away
// must not end it.
func (s *Service) refreshWarmHistory(ctx context.Context, now time.Time, pools ...core.RunnerPool) {
	pools = slices.DeleteFunc(slices.Clone(pools), func(pool core.RunnerPool) bool { return pool.AdaptiveWarmMax == 0 })
	if len(pools) == 0 {
		return
	}
	a := &s.adaptiveWarm
	a.readMu.Lock()
	defer a.readMu.Unlock()
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), warmHistoryTimeout)
	defer cancel()
	for _, pool := range pools {
		if ctx.Err() != nil {
			return // The rest was not tried, so the next caller may.
		}
		if !a.startRead(pool.ID, now) {
			continue
		}
		history, err := s.readWarmHistory(ctx, pool.ID, now)
		if err != nil {
			// Older history is still history.
			log.Printf("adaptive warm policy could not read the job history: %v", err)
			continue
		}
		a.mu.Lock()
		a.history[pool.ID] = history
		a.mu.Unlock()
	}
}

// startRead reports whether the pool's history is due for a read, and notes the try.
func (a *adaptiveWarm) startRead(poolID string, now time.Time) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if last, tried := a.readAt[poolID]; tried && now.Sub(last).Abs() < warmHistoryTTL {
		return false
	}
	if a.readAt == nil {
		a.readAt, a.history = make(map[string]time.Time), make(map[string]warmHistory)
	}
	a.readAt[poolID] = now
	return true
}

// historyFresh reports whether the pool's job history was read within ttl. In an
// older one the jobs only get older, so the target drops without a reason.
func (a *adaptiveWarm) historyFresh(poolID string, now time.Time, ttl time.Duration) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return core.Fresh(a.history[poolID].readAt, now, ttl)
}

// readWarmHistory reads only the pool's own workers, one at a time.
func (s *Service) readWarmHistory(ctx context.Context, poolID string, now time.Time) (warmHistory, error) {
	history := warmHistory{readAt: now}
	cutoff := now.Add(-warm.Lookback - workerWindowSkewMargin)
	if reader, ok := s.Store.(store.PoolHistoryReader); ok {
		err := reader.ScanPoolWorkers(ctx, poolID, cutoff, func(worker core.Worker, _ time.Time) bool {
			history.add(worker, now)
			return true
		})
		return history, err
	}
	workers, err := s.listWorkersForWindow(ctx, cutoff)
	for _, worker := range workers {
		if worker.PoolID == poolID {
			history.add(worker, now)
		}
	}
	return history, err
}

func (s *Service) decideWarm(pool core.RunnerPool, suppressed string, unused int, now time.Time) (warm.Decision, *warm.State) {
	a := &s.adaptiveWarm
	a.mu.Lock()
	defer a.mu.Unlock()
	history, read := a.history[pool.ID]
	if !read && suppressed == "" {
		// An unread history is not an empty one. Keep the runners that exist,
		// and remember nothing.
		return warm.Decision{Cap: pool.WarmCeiling(), Mode: warm.ModeStatic, Target: max(pool.WarmLimit(), min(unused, pool.WarmCeiling())),
			Reason: "The job history has not been read yet, so existing warm runners stay and the configured minimum idle applies"}, nil
	}
	state, known := a.states[pool.ID]
	if !known {
		state.Target = min(unused, pool.WarmCeiling())
	}
	decision, next := warm.Decide(warm.Input{
		Now: now, Static: pool.WarmLimit(), Cap: pool.WarmCeiling(), Suppressed: suppressed,
		Arrivals: history.arrivals, ColdStarts: history.coldStarts,
	}, state)
	return decision, &next
}

func (h *warmHistory) add(worker core.Worker, now time.Time) {
	if arrival, _ := jobArrival(worker); !arrival.IsZero() {
		h.arrivals = append(h.arrivals, arrival)
	}
	if took, ok := measuredColdStart(worker); ok && worker.CreatedAt.After(now.Add(-warm.Lookback)) {
		h.coldStarts = append(h.coldStarts, took)
	}
}

// jobArrival is when a started job reached the pool. GitHub's assignment time
// comes first, because a job can be queued at GitHub before it is offered.
// Without either, the start stands in for it and recorded is false. An estimated
// start does not: it can be the time that an idle runner registered, so runners
// that registered together would look like a burst of jobs. The result is zero
// then, and for a worker without a started job.
func jobArrival(worker core.Worker) (at time.Time, recorded bool) {
	started := queueStart(worker)
	if started.IsZero() {
		return time.Time{}, false
	}
	for _, at := range []time.Time{worker.AcquiredAt, worker.QueuedAt} {
		if !at.IsZero() && !at.After(started) {
			return at, true
		}
	}
	if hasEstimatedQueueStart(worker) {
		return time.Time{}, false
	}
	return started, false
}

// measuredColdStart is the time from creating a worker until it was usable. A
// worker created for a waiting job was usable when that job started, unless that
// start is only an estimate, which is too early. Otherwise only an observed
// registration shows it; the time spent idle does not count.
func measuredColdStart(worker core.Worker) (time.Duration, bool) {
	if worker.CreatedAt.IsZero() {
		return 0, false
	}
	var usable time.Time
	if arrival, recorded := jobArrival(worker); recorded && !worker.CreatedAt.Before(arrival) && !hasEstimatedQueueStart(worker) {
		usable = queueStart(worker)
	} else if worker.RegistrationObserved {
		usable = worker.RegisteredAt
	}
	took := usable.Sub(worker.CreatedAt)
	return took, !usable.IsZero() && took > 0
}

const warmUsageWindow = 24 * time.Hour

// warmUsage is what the reserve did in the last day.
type warmUsage struct {
	WindowStart time.Time `json:"windowStart"`
	WindowEnd   time.Time `json:"windowEnd"`
	StartedJobs int       `json:"startedJobs"`
	// ServedWarm jobs found a registered runner on arrival. ServedCold jobs got
	// a runner that was not ready yet. The rest lack a timestamp.
	ServedWarm    int `json:"servedWarm"`
	ServedCold    int `json:"servedCold"`
	ServedUnknown int `json:"servedUnknown"`
	// IdleRunnerMinutes is the time runners were registered without a job. It
	// includes runners whose job was cancelled before they were ready.
	IdleRunnerMinutes float64 `json:"idleRunnerMinutes"`
	// EstimatedSecondsSaved is ServedWarm times the median cold start, and is
	// absent without a measured cold start.
	EstimatedSecondsSaved *float64 `json:"estimatedSecondsSaved,omitempty"`
}

func summarizeWarmUsage(poolID string, workers []core.Worker, now time.Time) warmUsage {
	out := warmUsage{WindowStart: now.Add(-warmUsageWindow), WindowEnd: now}
	var idle time.Duration
	var coldStarts []float64
	for _, worker := range workers {
		if worker.PoolID != poolID {
			continue
		}
		if took, ok := measuredColdStart(worker); ok && worker.CreatedAt.After(now.Add(-warm.Lookback)) {
			coldStarts = append(coldStarts, took.Seconds())
		}
		idle += warmIdleTime(worker, out.WindowStart, now)
		if started := queueStart(worker); started.IsZero() || started.Before(out.WindowStart) || started.After(now) {
			continue
		}
		out.StartedJobs++
		arrival, recorded := jobArrival(worker)
		switch {
		case !recorded || worker.CreatedAt.IsZero():
			out.ServedUnknown++
		case !worker.CreatedAt.Before(arrival):
			out.ServedCold++
		case !worker.RegistrationObserved:
			out.ServedUnknown++
		case worker.RegisteredAt.After(arrival):
			out.ServedCold++
		default:
			out.ServedWarm++
		}
	}
	out.IdleRunnerMinutes = idle.Minutes()
	if len(coldStarts) > 0 {
		saved := float64(out.ServedWarm) * *latencyStatFor(coldStarts, len(coldStarts)).P50Seconds
		out.EstimatedSecondsSaved = &saved
	}
	return out
}

// warmIdleTime is the part of the window that a worker was registered and had
// no job. A worker created for a waiting job has none: the job came first.
func warmIdleTime(worker core.Worker, from, to time.Time) time.Duration {
	if !worker.RegistrationObserved || worker.RegisteredAt.IsZero() {
		return 0
	}
	end := to
	if arrival, _ := jobArrival(worker); !arrival.IsZero() {
		end = arrival
	} else if at := cmp.Or(worker.AcquiredAt, worker.QueuedAt); !at.IsZero() {
		// The start of this job was never reported.
		end = at
	} else if worker.JobID != "" || worker.GitHubJobID != "" || worker.JobName != "" || worker.WorkflowRunID != 0 {
		// It had a job, but nothing says since when.
		return 0
	} else if !worker.ReadyIdle() {
		for _, at := range []time.Time{worker.CompletedAt, worker.FailedAt, worker.UpdatedAt} {
			if !at.IsZero() {
				end = at
				break
			}
		}
	}
	if end.After(to) {
		end = to
	}
	if worker.RegisteredAt.After(from) {
		from = worker.RegisteredAt
	}
	return max(0, end.Sub(from))
}
