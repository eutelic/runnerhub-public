// Package pidfile identifies native workers and Firecracker processes across
// agent restarts. A PID alone is never evidence of ownership.
package pidfile

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"time"
)

// errIdentityUnavailable means a live PID cannot currently supply the command
// line Write requires, as for kernel threads. Open treats it as a mismatch.
var errIdentityUnavailable = errors.New("process command line unavailable")

// recordWait bounds how long Write waits for a new child's command line. On a
// busy host the kernel can take far longer than one snapshot allows to finish
// exec, and giving up kills a healthy runner.
const recordWait = 5 * time.Second

type identity struct {
	PID     int    `json:"pid"`
	Start   string `json:"start"`
	Command string `json:"command"`
}

// Write captures the child before Wait can reap it and allow PID reuse.
func Write(dir string, child *os.Process) error {
	id, err := awaitIdentity(func() (identity, error) { return snapshot(child) }, recordWait)
	if errors.Is(err, os.ErrProcessDone) {
		// A short-lived child can exit before we read its command line. The
		// waiter will persist its status; this record cannot authorize a signal.
		id = identity{PID: child.Pid}
	} else if err != nil {
		return err
	}
	data, err := json.Marshal(id)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".pid-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), filepath.Join(dir, "pid"))
}

// awaitIdentity repeats take while the child has no command line yet.
func awaitIdentity(take func() (identity, error), wait time.Duration) (identity, error) {
	for deadline := time.Now().Add(wait); ; time.Sleep(10 * time.Millisecond) {
		id, err := take()
		if !errors.Is(err, errIdentityUnavailable) || !time.Now().Before(deadline) {
			return id, err
		}
	}
}

// Open returns a process the caller must Release, or nil for an exited,
// mismatched or incomplete record. legacyToken authorizes pidfiles written by
// older versions (decimal PID only): such a PID is owned only if its live
// command line contains the per-worker token and it started no later than the
// pidfile was written. Empty disables legacy recovery. Propagate I/O errors so
// a transient failure cannot cause teardown of a live worker.
func Open(dir, legacyToken string) (*os.Process, error) {
	path := filepath.Join(dir, "pid")
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var saved identity
	if json.Unmarshal(data, &saved) != nil {
		return openLegacy(path, data, legacyToken)
	}
	if saved.PID <= 0 || saved.PID > 1<<31-1 || saved.Start == "" || saved.Command == "" {
		return nil, nil
	}
	// Open before verification and keep this same OS handle through signalling.
	proc, err := os.FindProcess(saved.PID)
	if err != nil {
		if processGone(err) {
			return nil, nil
		}
		return nil, err
	}
	current, err := snapshot(proc)
	if err == nil && current == saved {
		return pinned(proc)
	}
	_ = proc.Release()
	if errors.Is(err, os.ErrProcessDone) || errors.Is(err, errIdentityUnavailable) {
		return nil, nil
	}
	return nil, err
}

// pinned rejects a handle the kernel cannot keep stable or that already exited.
func pinned(proc *os.Process) (*os.Process, error) {
	if runtime.GOOS == "linux" {
		// os.FindProcess can silently fall back to numeric PID signalling.
		if exited, err := Exited(proc); err != nil || exited {
			_ = proc.Release()
			return nil, err
		}
	}
	return proc, nil
}

func openLegacy(path string, data []byte, token string) (*os.Process, error) {
	pid, err := strconv.Atoi(string(bytes.TrimSpace(data)))
	if token == "" || err != nil || pid <= 0 || pid > 1<<31-1 {
		return nil, nil
	}
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	proc, err := os.FindProcess(pid)
	if err != nil {
		if processGone(err) {
			return nil, nil
		}
		return nil, err
	}
	owned, err := legacyOwned(proc, token, info.ModTime())
	if err == nil && owned {
		return pinned(proc)
	}
	_ = proc.Release()
	if err == nil || errors.Is(err, os.ErrProcessDone) || errors.Is(err, errIdentityUnavailable) {
		return nil, nil
	}
	return nil, err
}

// stableCommand re-reads a command name that may still be a launcher: the
// kernel can report "env" until #!/usr/bin/env execs the real interpreter.
func stableCommand(read func() (string, error), sleep func(time.Duration)) (string, error) {
	var name string
	var err error
	for attempt := 0; attempt < 20; attempt++ {
		if name, err = read(); err != nil || name != "env" {
			return name, err
		}
		sleep(time.Millisecond)
	}
	return name, nil
}

func Alive(dir, legacyToken string) (bool, error) {
	proc, err := Open(dir, legacyToken)
	if proc == nil {
		return false, err
	}
	_ = proc.Release()
	return true, nil
}
