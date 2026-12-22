package hostinfo

import (
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	cpuBusyWindow     = time.Minute
	cpuBusyMinHistory = 30 * time.Second
)

// CPUSampler measures whole-machine CPU use over about a minute. It uses
// /proc/stat, which a container also sees host-wide, rather than load average
// or PSI: both also count work that is only waiting for its own CPU quota or
// for disk, so one throttled job would make an idle machine look saturated.
// The zero value is ready to use.
type CPUSampler struct {
	// ReadStat returns /proc/stat content. Nil reads the real file.
	ReadStat func() (string, error)

	mu      sync.Mutex
	samples []cpuTimes
}

type cpuTimes struct {
	at          time.Time
	total, idle int64
}

// Sample records a reading and returns the busy percentage, rounded up. It
// returns false until 30 seconds of history exist and whenever a reading is
// missing, inconsistent or follows a long gap.
func (s *CPUSampler) Sample(now time.Time) (int, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	read := s.ReadStat
	if read == nil {
		read = func() (string, error) { b, err := os.ReadFile("/proc/stat"); return string(b), err }
	}
	data, err := read()
	current, ok := parseCPUTimes(data)
	if err != nil || !ok {
		s.samples = nil
		return 0, false
	}
	current.at = now
	if n := len(s.samples); n > 0 {
		last := s.samples[n-1]
		if gap := now.Sub(last.at); gap < 0 || gap > cpuBusyWindow || current.total < last.total {
			s.samples = nil
		}
	}
	s.samples = append(s.samples, current)
	// Keep one sample at or beyond the window as the baseline.
	for len(s.samples) > 1 && now.Sub(s.samples[1].at) >= cpuBusyWindow {
		s.samples = s.samples[1:]
	}
	first := s.samples[0]
	if now.Sub(first.at) < cpuBusyMinHistory || current.total <= first.total {
		return 0, false
	}
	total, idle := current.total-first.total, int64(0)
	// iowait may step backwards slightly; count that as busy.
	if current.idle > first.idle {
		idle = min(current.idle-first.idle, total)
	}
	return int(((total-idle)*100 + total - 1) / total), true
}

// parseCPUTimes reads the aggregate line. Fields after steal are guest time,
// which the kernel already includes in user and nice.
func parseCPUTimes(data string) (cpuTimes, bool) {
	line, _, _ := strings.Cut(data, "\n")
	fields := strings.Fields(line)
	if len(fields) < 9 || fields[0] != "cpu" {
		return cpuTimes{}, false
	}
	var t cpuTimes
	for i, field := range fields[1:9] {
		v, err := strconv.ParseInt(field, 10, 56)
		if err != nil || v < 0 {
			return cpuTimes{}, false
		}
		t.total += v
		if i == 3 || i == 4 { // idle, iowait
			t.idle += v
		}
	}
	return t, true
}
