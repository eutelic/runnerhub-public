package hostinfo

import (
	"time"

	"golang.org/x/sys/unix"
)

// Suspended returns how long the machine has been suspended in total since it
// started. CLOCK_BOOTTIME counts that time and CLOCK_MONOTONIC does not.
func Suspended() (time.Duration, bool) {
	var boot, awake unix.Timespec
	if unix.ClockGettime(unix.CLOCK_MONOTONIC, &awake) != nil || unix.ClockGettime(unix.CLOCK_BOOTTIME, &boot) != nil {
		return 0, false
	}
	return max(0, time.Duration(boot.Nano()-awake.Nano())), true
}
