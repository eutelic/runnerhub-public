//go:build !linux && !windows && !darwin

package pidfile

import (
	"os"
	"time"
)

func processGone(error) bool { return false }

// Without a stable start time, only the original local child can be managed.
func snapshot(proc *os.Process) (identity, error) { return identity{PID: proc.Pid}, nil }

// Legacy pidfiles cannot be verified without a command line and start time.
func legacyOwned(*os.Process, string, time.Time) (bool, error) { return false, nil }
