package pidfile

import (
	"errors"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

func processGone(err error) bool { return errors.Is(err, unix.ESRCH) }

func snapshot(proc *os.Process) (identity, error) {
	var id identity
	// #!/usr/bin/env launchers report "env" until they exec the interpreter.
	// Wait for the settled name so Write and a later Open agree.
	_, err := stableCommand(func() (string, error) {
		var err error
		id, err = rawSnapshot(proc)
		return id.Command, err
	}, time.Sleep)
	return id, err
}

func rawSnapshot(proc *os.Process) (identity, error) {
	info, err := unix.SysctlKinfoProcSlice("kern.proc.pid", proc.Pid)
	if processGone(err) || (err == nil && len(info) == 0) {
		return identity{}, os.ErrProcessDone
	}
	if err != nil {
		return identity{}, err
	}
	p := info[0].Proc
	const zombie = 5 // SZOMB
	if p.P_stat == zombie {
		return identity{}, os.ErrProcessDone
	}
	return identity{PID: int(p.P_pid), Start: strconv.FormatInt(p.P_starttime.Nano(), 10), Command: unix.ByteSliceToString(p.P_comm[:])}, nil
}

// legacyOwned verifies an old decimal pidfile by per-worker path in the live
// command line and a start time not later than the pidfile write.
func legacyOwned(proc *os.Process, token string, written time.Time) (bool, error) {
	info, err := unix.SysctlKinfoProcSlice("kern.proc.pid", proc.Pid)
	if processGone(err) || (err == nil && len(info) == 0) {
		return false, os.ErrProcessDone
	}
	if err != nil {
		return false, err
	}
	if info[0].Proc.P_stat == 5 { // SZOMB
		return false, os.ErrProcessDone
	}
	if time.Unix(0, info[0].Proc.P_starttime.Nano()).After(written.Add(2 * time.Second)) {
		return false, nil
	}
	out, err := exec.Command("ps", "-ww", "-o", "command=", "-p", strconv.Itoa(proc.Pid)).Output()
	if err != nil {
		return false, nil // exited between the checks, or not inspectable
	}
	return strings.Contains(string(out), token), nil
}
