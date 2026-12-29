package fleet

import (
	"time"

	"github.com/eutelic/runnerhub/internal/core"
)

// PoolRunnerRefusal returns the refusal of the runner in the pool's image. A
// runner that the host supplies is held per host, in core.Host.HeldRunners.
func PoolRunnerRefusal(refusals map[string]core.RunnerRefusal, pool core.RunnerPool) (core.RunnerRefusal, bool) {
	image := core.RunnerImage(pool.Isolation, pool.Image)
	if image == "" {
		return core.RunnerRefusal{}, false
	}
	r, ok := refusals[core.RunnerImageSource(image)]
	return r, ok
}

// ApplyRunnerRefusal keeps a listener from asking for workers that could not
// take a job. Without spare capacity GitHub keeps the pool's jobs queued. When
// a retry is due there is room for one worker.
func (h *Health) ApplyRunnerRefusal(r core.RunnerRefusal, now time.Time) {
	if !r.Repeated() {
		return
	}
	reason := r.Blocked(now)
	if reason == "" {
		h.CapacityLimit = min(h.CapacityLimit, h.ActiveWorkers+1)
		return
	}
	h.Healthy = false
	h.HostBlocker = "runner-refused"
	h.Reasons = append(h.Reasons, reason)
	h.CapacityLimit = min(h.CapacityLimit, h.ActiveWorkers)
}
