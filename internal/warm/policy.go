// Package warm decides how many idle runners an adaptive pool keeps ready.
// The policy has no clock, storage or randomness of its own: the same input
// and state always give the same decision.
package warm

import (
	"fmt"
	"slices"
	"time"
)

const (
	// Lookback bounds the job history that measures the cold start.
	Lookback = 7 * 24 * time.Hour
	// Window is the recent period that sets the arrival rate.
	Window = time.Hour
	// MinJobs and MinColdStarts are the least evidence the policy acts on.
	MinJobs       = 10
	MinColdStarts = 5

	// IdlePerSaved is the most idle time spent per unit of waiting saved. With
	// a 60 second cold start, jobs must come at least every 20 minutes.
	IdlePerSaved = 20
	// MaxGap bounds that interval for slow cold starts, so that a runner is
	// never kept for fewer than two bursts an hour.
	MaxGap = 30 * time.Minute

	// Hysteresis: a runner is kept until the interval between bursts exceeds
	// 1.5 times the limit for adding it, and this has lasted for LowerAfter.
	holdNumerator, holdDenominator = 3, 2
	LowerAfter                     = 5 * time.Minute
	// RaiseAfter is the least time between a change or suppression and a raise.
	RaiseAfter = 2 * time.Minute
)

const (
	ModeAdaptive   = "adaptive"
	ModeStatic     = "static"
	ModeSuppressed = "suppressed"
)

type Input struct {
	Now time.Time
	// Static is the configured reserve, used while there is too little data.
	Static int
	// Cap is the hard maximum.
	Cap int
	// Suppressed is why no runner may be kept warm now, or empty.
	Suppressed string
	// Arrivals are when jobs reached the pool, in any order.
	Arrivals []time.Time
	// ColdStarts are measured times from creating a runner until it was usable.
	ColdStarts []time.Duration
}

// State carries the hysteresis from one decision to the next.
type State struct {
	Target    int
	ChangedAt time.Time
	LowSince  time.Time
}

type Decision struct {
	Target int    `json:"target"`
	Cap    int    `json:"cap"`
	Mode   string `json:"mode"`
	Reason string `json:"reason"`
	// Jobs and ColdStartSamples are the evidence found in the lookback.
	Jobs             int      `json:"jobs"`
	ColdStartSamples int      `json:"coldStartSamples"`
	ColdStartSeconds *float64 `json:"coldStartSeconds,omitempty"`
	ArrivalsLastHour int      `json:"arrivalsLastHour"`
	// RaiseGapSeconds and HoldGapSeconds are the longest average intervals
	// between bursts of jobs at which a runner is added and kept.
	RaiseGapSeconds float64 `json:"raiseGapSeconds,omitempty"`
	HoldGapSeconds  float64 `json:"holdGapSeconds,omitempty"`
}

// Decide returns the number of runners to keep warm and the state to pass to
// the next call. It depends on elapsed time, not on how often it is called.
func Decide(in Input, prev State) (Decision, State) {
	// A clock that was set back must not hold the target until it catches up.
	for _, at := range []*time.Time{&prev.ChangedAt, &prev.LowSince} {
		if at.After(in.Now) {
			*at = in.Now
		}
	}
	limit := max(0, in.Cap)
	arrivals := make([]time.Time, 0, len(in.Arrivals))
	for _, at := range in.Arrivals {
		if !at.After(in.Now) && at.After(in.Now.Add(-Lookback)) {
			arrivals = append(arrivals, at)
		}
	}
	slices.SortFunc(arrivals, time.Time.Compare)
	recent := arrivals[len(arrivals):]
	for i, at := range arrivals {
		if at.After(in.Now.Add(-Window)) {
			recent = arrivals[i:]
			break
		}
	}
	d := Decision{Cap: limit, Jobs: len(arrivals), ColdStartSamples: len(in.ColdStarts), ArrivalsLastHour: len(recent)}
	coldStart := median(in.ColdStarts)
	if len(in.ColdStarts) > 0 {
		seconds := coldStart.Seconds()
		d.ColdStartSeconds = &seconds
	}

	if in.Suppressed != "" {
		// Moving ChangedAt along keeps a flapping suppression from thrashing.
		d.Mode, d.Reason = ModeSuppressed, in.Suppressed
		return d, State{ChangedAt: in.Now}
	}
	if len(arrivals) < MinJobs || len(in.ColdStarts) < MinColdStarts || coldStart <= 0 {
		d.Mode, d.Target = ModeStatic, max(0, min(in.Static, limit))
		d.Reason = fmt.Sprintf("Too little data to adapt (%d of %d jobs and %d of %d measured cold starts in 7 days), so the configured minimum idle applies",
			len(arrivals), MinJobs, len(in.ColdStarts), MinColdStarts)
		return d, prev.moveTo(d.Target, in.Now)
	}

	raiseGap := min(IdlePerSaved*coldStart, MaxGap)
	holdGap := raiseGap * holdNumerator / holdDenominator
	d.Mode, d.RaiseGapSeconds, d.HoldGapSeconds = ModeAdaptive, raiseGap.Seconds(), holdGap.Seconds()
	raise := worthKeeping(recent, coldStart, raiseGap, limit, in.Now)
	hold := worthKeeping(recent, coldStart, holdGap, limit, in.Now)

	next := prev
	if next.Target > limit {
		next = next.moveTo(limit, in.Now)
	}
	summary := fmt.Sprintf("%d job arrivals in the last hour and a %s cold start", len(recent), coldStart.Round(time.Second))
	switch {
	case raise > next.Target && in.Now.Sub(next.ChangedAt) < RaiseAfter:
		next.LowSince = time.Time{}
		d.Reason = fmt.Sprintf("%s justify %d warm; waiting %s after the last change", summary, raise, RaiseAfter)
	case raise > next.Target:
		next = next.moveTo(raise, in.Now)
		d.Reason = fmt.Sprintf("%s justify %d warm", summary, raise)
	case hold < next.Target:
		if next.LowSince.IsZero() {
			next.LowSince = in.Now
		}
		if in.Now.Sub(next.LowSince) >= LowerAfter {
			next = next.moveTo(hold, in.Now)
			d.Reason = fmt.Sprintf("%s justify only %d warm", summary, hold)
		} else {
			d.Reason = fmt.Sprintf("%s justify only %d warm; lowering once this has lasted %s", summary, hold, LowerAfter)
		}
	default:
		next.LowSince = time.Time{}
		d.Reason = fmt.Sprintf("%s justify %d warm", summary, next.Target)
	}
	d.Target = next.Target
	return d, next
}

func (s State) moveTo(target int, now time.Time) State {
	if s.Target == target {
		return State{Target: target, ChangedAt: s.ChangedAt}
	}
	return State{Target: target, ChangedAt: now}
}

// worthKeeping returns how many warm runners the arrivals justify. Jobs that
// come within one cold start of each other are a burst: a used runner cannot
// be replaced in time for them. So the second runner only helps bursts of two
// or more jobs. Each runner must be needed at least once per gap, on average
// over the window and since its last use.
func worthKeeping(arrivals []time.Time, coldStart, gap time.Duration, limit int, now time.Time) int {
	uses := make([]int, limit)
	last := make([]time.Time, limit)
	for i := 0; i < len(arrivals); {
		first := i
		for i < len(arrivals) && arrivals[i].Sub(arrivals[first]) < coldStart {
			if n := i - first; n < limit {
				uses[n]++
				last[n] = arrivals[i]
			}
			i++
		}
	}
	for n := range limit {
		if uses[n] == 0 || Window/time.Duration(uses[n]) > gap || now.Sub(last[n]) > gap {
			return n
		}
	}
	return limit
}

func median(values []time.Duration) time.Duration {
	if len(values) == 0 {
		return 0
	}
	sorted := slices.Clone(values)
	slices.Sort(sorted)
	return sorted[(len(sorted)-1)/2]
}
