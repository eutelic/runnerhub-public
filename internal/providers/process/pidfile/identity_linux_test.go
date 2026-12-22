package pidfile

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestStartTicks(t *testing.T) {
	const stat = "42 (name ) with spaces) R 4 5 6 7 8 9 10 11 12 13 14 15 16 17 18 19 20 21 907 23"
	if got, err := startTicks(stat); err != nil || got != "907" {
		t.Fatalf("start ticks = %q, %v", got, err)
	}
	if _, err := startTicks("42 (name) R"); err == nil {
		t.Fatal("accepted truncated stat")
	}
	if _, err := startTicks("42 (name) Z 4 5 6 7 8 9 10 11 12 13 14 15 16 17 18 19 20 21 907 23"); !errors.Is(err, os.ErrProcessDone) {
		t.Fatalf("zombie: %v", err)
	}
}

// startMarked starts a child whose command line carries marker and waits until
// exec has published it. The returned stop kills and reaps the child; it is
// safe to call more than once and also runs at cleanup.
func startMarked(t *testing.T, marker string) (*exec.Cmd, func()) {
	t.Helper()
	// The trailing ":" stops the shell from exec-ing sleep directly, so the
	// marker stays in the command line like a script path would.
	child := exec.Command("sh", "-c", "sleep 60; :", marker)
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { _ = child.Wait(); close(done) }()
	stop := func() { _ = child.Process.Kill(); <-done }
	t.Cleanup(stop)
	// Start can return before /proc/<pid>/cmdline shows the new image.
	cmdline := "/proc/" + strconv.Itoa(child.Process.Pid) + "/cmdline"
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		if data, err := os.ReadFile(cmdline); err == nil && strings.Contains(string(data), marker) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("child command line never showed the marker")
		}
	}
	return child, stop
}

func TestOpenLegacyDecimalPidfile(t *testing.T) {
	dir := t.TempDir()
	token := filepath.Join(dir, "runner") + "/"
	child, stop := startMarked(t, token+"run.sh")
	write := func(content string, age time.Duration) {
		path := filepath.Join(dir, "pid")
		if err := os.WriteFile(path, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
		when := time.Now().Add(-age)
		if err := os.Chtimes(path, when, when); err != nil {
			t.Fatal(err)
		}
	}
	pid := strconv.Itoa(child.Process.Pid)
	cases := []struct {
		name, content, token string
		age                  time.Duration
		owned                bool
	}{
		{"owned", pid, token, 0, true},
		{"owned with newline", pid + "\n", token, 0, true},
		{"token absent from command line", pid, token + "other/", 0, false},
		{"no token disables legacy", pid, "", 0, false},
		{"process started after pidfile", pid, token, time.Hour, false},
		{"garbage", "not-a-pid", token, 0, false},
		{"non-positive pid", "-5", token, 0, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			write(tc.content, tc.age)
			proc, err := Open(dir, tc.token)
			if err != nil {
				t.Fatal(err)
			}
			if (proc != nil) != tc.owned {
				t.Fatalf("owned = %v, want %v", proc != nil, tc.owned)
			}
			if proc != nil {
				_ = proc.Release()
			}
		})
	}
	// An exited legacy PID is not an error.
	stop()
	write(pid, 0)
	if proc, err := Open(dir, token); proc != nil || err != nil {
		t.Fatalf("exited legacy process: %v, %v", proc, err)
	}
}

// A reused PID may belong to a kernel thread, whose cmdline is always empty.
func TestOpenKernelThreadPIDIsMismatch(t *testing.T) {
	cmd, err := os.ReadFile("/proc/2/cmdline")
	if err != nil || len(cmd) != 0 {
		t.Skip("no kernel thread at PID 2")
	}
	proc, err := os.FindProcess(2)
	if err != nil {
		t.Skip(err)
	}
	defer proc.Release()
	if _, err := snapshot(proc); !errors.Is(err, errIdentityUnavailable) {
		t.Fatalf("snapshot of kernel thread: %v", err)
	}
	dir := t.TempDir()
	saved := `{"pid":2,"start":"boot:1","command":"deadbeef"}`
	if err := os.WriteFile(filepath.Join(dir, "pid"), []byte(saved), 0600); err != nil {
		t.Fatal(err)
	}
	if p, err := Open(dir, ""); p != nil || err != nil {
		t.Fatalf("kernel thread must be a plain mismatch: %v, %v", p, err)
	}
	if alive, err := Alive(dir, ""); alive || err != nil {
		t.Fatalf("alive = %v, %v", alive, err)
	}
	// Write stays strict: it must not authorize a signal for such a PID.
	if err := Write(dir, proc); err == nil {
		t.Fatal("Write accepted a process without a command line")
	}
}

func TestTicksToDurationDoesNotOverflowOnLongUptime(t *testing.T) {
	// ~10 years of uptime at USER_HZ=100; naive n*time.Second overflows int64.
	n := uint64(10 * 365 * 24 * 3600 * 100)
	got := ticksToDuration(n, 100)
	want := 10 * 365 * 24 * time.Hour
	if got != want {
		t.Fatalf("ticksToDuration = %v, want %v", got, want)
	}
	if got := ticksToDuration(250, 100); got != 2500*time.Millisecond {
		t.Fatalf("ticksToDuration(250) = %v, want 2.5s", got)
	}
}
