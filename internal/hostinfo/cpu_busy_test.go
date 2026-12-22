package hostinfo

import (
	"errors"
	"fmt"
	"testing"
	"time"
)

func TestCPUSamplerWindowAndGaps(t *testing.T) {
	var busy, idle, iowait uint64
	var readErr error
	s := CPUSampler{ReadStat: func() (string, error) {
		// The trailing guest value is already part of user time.
		return fmt.Sprintf("cpu  %d 0 0 %d %d 0 0 0 %d 0\ncpu0 1 2 3\n", busy, idle, iowait, busy), readErr
	}}
	now := time.Now()
	run := func(seconds int, b, i, w uint64) (int, bool) {
		t.Helper()
		var got int
		var ok bool
		for range seconds / 2 {
			now = now.Add(2 * time.Second)
			busy, idle, iowait = busy+2*b, idle+2*i, iowait+2*w
			got, ok = s.Sample(now)
		}
		return got, ok
	}
	if _, ok := run(28, 100, 0, 0); ok {
		t.Fatal("reported before 30s of history")
	}
	if got, ok := run(4, 100, 0, 0); !ok || got != 100 {
		t.Fatalf("saturated = %d %v", got, ok)
	}
	// Disk wait is not CPU use, and old load leaves the window after a minute.
	if got, ok := run(62, 25, 50, 25); !ok || got != 25 {
		t.Fatalf("after a quiet minute = %d %v", got, ok)
	}
	if got, ok := run(30, 95, 5, 0); !ok || got != 60 {
		t.Fatalf("half-window burst = %d %v", got, ok)
	}
	now = now.Add(2 * time.Minute)
	if _, ok := s.Sample(now); ok {
		t.Fatal("reported across a gap")
	}
	if _, ok := run(32, 50, 50, 0); !ok {
		t.Fatal("did not recover after the gap")
	}
	busy = 0
	if _, ok := s.Sample(now.Add(time.Second)); ok {
		t.Fatal("reported after counters went backwards")
	}
	if _, ok := run(32, 50, 50, 0); !ok {
		t.Fatal("did not recover after a counter reset")
	}
	readErr = errors.New("unreadable")
	if _, ok := s.Sample(now.Add(time.Second)); ok {
		t.Fatal("reported after a failed read")
	}
}

func TestCPUSamplerZeroDeltaSkipsOneReadingOnly(t *testing.T) {
	stat := "cpu 100 0 0 100 0 0 0 0"
	s := CPUSampler{ReadStat: func() (string, error) { return stat, nil }}
	start := time.Now()
	s.Sample(start)
	if got, ok := s.Sample(start.Add(40 * time.Second)); ok {
		t.Fatalf("unchanged counters reported %d%%", got)
	}
	// The history survives, so the next heartbeat reports again.
	stat = "cpu 125 0 0 175 0 0 0 0"
	if got, ok := s.Sample(start.Add(42 * time.Second)); !ok || got != 25 {
		t.Fatalf("after counters advanced: %d %v", got, ok)
	}
}

func TestParseCPUTimesRejectsMalformedInput(t *testing.T) {
	for _, in := range []string{"", "cpu 1 2 3", "cpu0 1 2 3 4 5 6 7 8", "cpu 1 2 3 x 5 6 7 8", "cpu 1 2 3 -4 5 6 7 8", "cpu 1 2 3 99999999999999999999 5 6 7 8"} {
		if _, ok := parseCPUTimes(in); ok {
			t.Errorf("accepted %q", in)
		}
	}
	if got, ok := parseCPUTimes("cpu 1 2 3 4 5 6 7 8 100 100\n"); !ok || got.total != 36 || got.idle != 9 {
		t.Errorf("got %+v %v", got, ok)
	}
}
