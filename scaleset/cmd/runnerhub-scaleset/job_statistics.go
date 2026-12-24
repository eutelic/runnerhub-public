package main

import (
	"sync/atomic"
	"time"

	"github.com/actions/scaleset"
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

// observe takes one poll result. GitHub sends statistics only with a message,
// so an empty poll is taken to mean that nothing has changed. GitHub does not
// document this. If it sends nothing when an available job is cancelled, the
// old count lives on, and only the limit on wakes without a job contains that.
func (c *jobStatsCell) observe(message *scaleset.RunnerScaleSetMessage, now time.Time) {
	switch {
	case c == nil:
	case message == nil:
		if last := c.latest.Load(); last != nil {
			c.latest.Store(&jobStatistics{available: last.available, observedAt: now})
		}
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
