package core

const (
	// DefaultCPUOvercommitPercent schedules exactly the physical CPU.
	DefaultCPUOvercommitPercent = 100
	// MaxCPUOvercommitPercent bounds the worst case: if every admitted job
	// uses its full CPU limit at once, each still gets half of it, so
	// CPU-bound steps take at most about twice as long. Above that, ordinary
	// workflow timeouts start to fail jobs that only needed to wait.
	MaxCPUOvercommitPercent = 200
	// CPUSaturationPercent is the trailing host CPU use at which RunnerHub
	// stops admitting work beyond physical CPU.
	CPUSaturationPercent = 85
	// CPUResumePercent is where it starts again. The gap stops a machine
	// hovering near the limit from flapping.
	CPUResumePercent = 80
)

// CPUOvercommit returns the configured factor as a percentage. Unset and
// out-of-range stored values mean no overcommit.
func (h Host) CPUOvercommit() int {
	if h.CPUOvercommitPercent < DefaultCPUOvercommitPercent || h.CPUOvercommitPercent > MaxCPUOvercommitPercent {
		return DefaultCPUOvercommitPercent
	}
	return h.CPUOvercommitPercent
}

// ObserveCPUBusy records one heartbeat's reading. A missing reading keeps
// CPUSaturated, so a gap cannot end saturation early.
func (h *Host) ObserveCPUBusy(reading *int) {
	h.CPUBusyPercent = ValidCPUBusyPercent(reading)
	if busy := h.CPUBusyPercent; busy != nil {
		h.CPUSaturated = *busy >= CPUSaturationPercent || (h.CPUSaturated && *busy >= CPUResumePercent)
	}
}

// ValidCPUBusyPercent drops readings an agent cannot have measured.
func ValidCPUBusyPercent(v *int) *int {
	if v == nil || *v < 0 || *v > 100 {
		return nil
	}
	return v
}
