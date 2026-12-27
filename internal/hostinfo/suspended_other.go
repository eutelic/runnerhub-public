//go:build !linux

package hostinfo

import "time"

// Suspended is only supported on Linux.
func Suspended() (time.Duration, bool) { return 0, false }
