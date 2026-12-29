package main

import (
	"context"
	"errors"
	"sync/atomic"
	"time"

	"github.com/actions/scaleset"
)

const (
	jobStatisticsFresh = time.Minute
	// Empty polls are usually up to about 50 seconds apart, or longer when
	// rising capacity interrupts one. Retrying on the next one normally keeps the count younger than the control plane's 3-minute limit, so one
	// failed lookup cannot restart a host's idle time.
	jobStatisticsRetry = 30 * time.Second
)

type jobStatistics struct {
	available  int
	observedAt time.Time
}

// jobStatsCell passes a listener's latest job statistics to the manager, which
// reports them. The zero value and a nil cell hold none.
type jobStatsCell struct {
	latest atomic.Pointer[jobStatistics]
}

// Empty polls carry no evidence about the current queue. Let old counts
// age out of the controller's wake and sleep decisions if refresh fails.
func (c *jobStatsCell) observe(message *scaleset.RunnerScaleSetMessage, now time.Time) {
	switch {
	case c == nil || message == nil:
	case message.Statistics == nil:
		c.latest.Store(nil)
	default:
		c.latest.Store(&jobStatistics{available: message.Statistics.TotalAvailableJobs, observedAt: now})
	}
}

// report describes the listener for the control plane, which then knows how
// old the statistics are without comparing clocks.
func (l managedListener) report(poolID string, now time.Time) scaleSetStatusReport {
	state, detail := l.status()
	out := scaleSetStatusReport{PoolID: poolID, State: state, Detail: detail}
	if state != "ready" || l.jobStats == nil {
		return out
	}
	if stats := l.jobStats.latest.Load(); stats != nil {
		out.Jobs = &jobStatusReport{Available: stats.available, AgeSeconds: int(max(0, now.Sub(stats.observedAt)) / time.Second)}
	}
	return out
}

// The retry transport can spend the lookup's entire deadline waiting for
// GitHub, or give up with an error that does not name the cause. Keep that evidence local to this lookup, even across token refresh.
type jobCountLimitKey struct{}

func recordJobCountLimit(ctx context.Context, limited bool) {
	if flag, ok := ctx.Value(jobCountLimitKey{}).(*atomic.Bool); ok {
		flag.Store(limited)
	}
}

// Check the same scale set without replacing the session or acknowledging
// anything. An unavailable snapshot must not turn into a zero-runner target.
func (s *scaler) refreshJobStatistics(ctx context.Context) {
	if s.readScaleSet == nil || time.Since(s.lastStatistics) < jobStatisticsFresh || time.Since(s.lastStatsLookup) < jobStatisticsRetry {
		return
	}
	s.lastStatsLookup = time.Now()
	check, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	var limited atomic.Bool
	set, err := s.readScaleSet(context.WithValue(check, jobCountLimitKey{}, &limited), s.scaleSetID)
	if err == nil && (set == nil || set.ID != s.scaleSetID || set.Statistics == nil) {
		err = errors.New("missing scale set statistics")
	}
	if err != nil {
		if ctx.Err() == nil {
			failure := listenerFailureSummary(err)
			if limited.Load() {
				failure = "GitHub rate limited the job count lookup"
			}
			s.logger.Warn("Could not confirm the GitHub job count. The listener will check again automatically.", "pool", s.hub.poolID, "failure", failure)
		}
		return
	}
	s.lastStatistics = time.Now()
	s.hasAssignedStats = true
	s.lastAssignedJobs = set.Statistics.TotalAssignedJobs
	s.lastRunningJobs = set.Statistics.TotalRunningJobs
	s.jobStats.observe(&scaleset.RunnerScaleSetMessage{Statistics: set.Statistics}, s.lastStatistics)
}
