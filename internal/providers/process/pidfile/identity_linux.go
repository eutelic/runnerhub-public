package pidfile

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"math"
	"os"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

func processGone(err error) bool { return errors.Is(err, unix.ESRCH) }

func readProc(path string) ([]byte, error) {
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) || processGone(err) {
		return nil, os.ErrProcessDone
	}
	return data, err
}

func startTicks(stat string) (string, error) {
	// Field 2 (comm) may itself contain whitespace and closing parentheses.
	end := strings.LastIndexByte(stat, ')')
	fields := strings.Fields(stat[end+1:])
	if end < 0 || len(fields) < 20 {
		return "", errors.New("invalid process stat")
	}
	if fields[0] == "Z" || fields[0] == "X" {
		return "", os.ErrProcessDone
	}
	// fields starts at field 3 (state); starttime is field 22.
	_, err := strconv.ParseUint(fields[19], 10, 64)
	return fields[19], err
}

func snapshot(proc *os.Process) (identity, error) {
	dir := "/proc/" + strconv.Itoa(proc.Pid)
	// Start can return before exec has populated cmdline. An empty read is
	// also possible during exit; check stat again to distinguish a zombie.
	for attempt := 0; attempt < 20; attempt++ {
		stat, err := readProc(dir + "/stat")
		if err != nil {
			return identity{}, err
		}
		ticks, err := startTicks(string(stat))
		if err != nil {
			return identity{}, err
		}
		cmd, err := readProc(dir + "/cmdline")
		if err != nil {
			return identity{}, err
		}
		if len(cmd) == 0 {
			time.Sleep(time.Millisecond)
			continue
		}
		boot, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
		if err != nil {
			return identity{}, fmt.Errorf("read boot ID: %w", err)
		}
		if len(bytes.TrimSpace(boot)) == 0 {
			return identity{}, errors.New("missing Linux boot ID")
		}
		// The usual #!/usr/bin/env bash launcher replaces env with bash.
		cmd = bytes.TrimPrefix(cmd, []byte("/usr/bin/env\x00"))
		return identity{PID: proc.Pid, Start: strings.TrimSpace(string(boot)) + ":" + ticks, Command: fmt.Sprintf("%x", sha256.Sum256(cmd))}, nil
	}
	return identity{}, errIdentityUnavailable
}

// processStarted estimates a process's wall-clock start from /proc/uptime.
// Deriving it from /proc/stat btime is unreliable: btime is recomputed from
// the current wall clock minus uptime, so NTP slews and suspend shift it by
// seconds on long-running hosts. Measuring age against uptime keeps both
// values on the same monotonic clock.
func processStarted(startTicks uint64, now time.Time) (time.Time, error) {
	data, err := os.ReadFile("/proc/uptime")
	if err != nil {
		return time.Time{}, err
	}
	fields := strings.Fields(string(data))
	if len(fields) == 0 {
		return time.Time{}, errors.New("empty /proc/uptime")
	}
	uptime, err := strconv.ParseFloat(fields[0], 64)
	if err != nil {
		return time.Time{}, err
	}
	const clockTicksPerSecond = 100 // USER_HZ is fixed for the Linux userspace ABI
	up := time.Duration(uptime * float64(time.Second))
	age := up - ticksToDuration(startTicks, clockTicksPerSecond)
	if age < 0 {
		age = 0
	}
	return now.Add(-age), nil
}

// legacyOwned verifies an old decimal pidfile: the live process must carry the
// worker's private path in its command line and predate the pidfile write.
func legacyOwned(proc *os.Process, token string, written time.Time) (bool, error) {
	dir := "/proc/" + strconv.Itoa(proc.Pid)
	stat, err := readProc(dir + "/stat")
	if err != nil {
		return false, err
	}
	ticks, err := startTicks(string(stat))
	if err != nil {
		return false, err
	}
	cmd, err := readProc(dir + "/cmdline")
	if err != nil {
		return false, err
	}
	if !bytes.Contains(cmd, []byte(token)) {
		return false, nil
	}
	n, err := strconv.ParseUint(ticks, 10, 64)
	if err != nil {
		return false, err
	}
	started, err := processStarted(n, time.Now())
	if err != nil {
		return false, err
	}
	// Allow for tick resolution and the gap between spawning and writing.
	return !started.After(written.Add(2 * time.Second)), nil
}

// Exited checks the pinned pidfd, including for an unreaped zombie. Refuse
// to use a numeric PID if the kernel couldn't supply a stable handle.
func Exited(proc *os.Process) (bool, error) {
	var events int16
	var pollErr error
	err := proc.WithHandle(func(fd uintptr) {
		if fd > math.MaxInt32 {
			pollErr = errors.New("process handle out of range")
			return
		}
		fds := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}} // #nosec G115 -- bounded by the check above.
		// A zero-timeout poll can still be interrupted by the Go runtime's
		// preemption signal; retry instead of reporting a spurious failure.
		for {
			_, pollErr = unix.Poll(fds, 0)
			if !errors.Is(pollErr, unix.EINTR) {
				break
			}
		}
		events = fds[0].Revents
	})
	if errors.Is(err, os.ErrProcessDone) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	if events&(unix.POLLERR|unix.POLLNVAL) != 0 {
		return false, errors.New("invalid process handle")
	}
	return events&(unix.POLLIN|unix.POLLHUP) != 0, pollErr
}

// ticksToDuration converts clock ticks without overflowing int64 nanoseconds
// on hosts with long uptimes (n*1e9 overflows after ~2.9 years at 100 Hz).
func ticksToDuration(n, perSecond uint64) time.Duration {
	const maxSeconds = uint64(math.MaxInt64 / int64(time.Second))
	if perSecond == 0 || perSecond > uint64(time.Second) {
		return 0
	}
	secs, rem := n/perSecond, n%perSecond
	if secs >= maxSeconds {
		return time.Duration(math.MaxInt64)
	}
	// #nosec G115 -- secs < maxSeconds and rem < perSecond <= 1e9 fit in int64.
	return time.Duration(int64(secs))*time.Second + time.Duration(int64(rem))*(time.Second/time.Duration(int64(perSecond)))
}
