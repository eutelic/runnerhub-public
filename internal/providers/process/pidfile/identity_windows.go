package pidfile

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// ERROR_ACCESS_DENIED is what OpenProcess reports for an exited process whose
// PID now names a protected or other-user process: not ours either way.
func processGone(err error) bool {
	return errors.Is(err, windows.ERROR_INVALID_PARAMETER) || errors.Is(err, windows.ERROR_ACCESS_DENIED)
}

// exitedOrErr maps a failed query to ErrProcessDone when the handle's process
// has terminated, as queries on an exiting process fail spuriously.
func exitedOrErr(h windows.Handle, err error) error {
	if state, werr := windows.WaitForSingleObject(h, 0); werr == nil && state == windows.WAIT_OBJECT_0 {
		return os.ErrProcessDone
	}
	return err
}

func commandLine(h windows.Handle) (string, error) {
	// ProcessCommandLineInformation returns a UNICODE_STRING followed by
	// the command line in the same buffer.
	buf := make([]byte, int(unsafe.Sizeof(windows.NTUnicodeString{}))+65536)
	line := (*windows.NTUnicodeString)(unsafe.Pointer(&buf[0]))
	if err := windows.NtQueryInformationProcess(h, windows.ProcessCommandLineInformation, unsafe.Pointer(line), uint32(len(buf)), nil); err != nil {
		return "", exitedOrErr(h, err)
	}
	return line.String(), nil
}

// legacyOwned verifies an old decimal pidfile by per-worker path in the live
// command line and a start time not later than the pidfile write.
func legacyOwned(proc *os.Process, token string, written time.Time) (bool, error) {
	var owned bool
	var queryErr error
	err := proc.WithHandle(func(handle uintptr) {
		h := windows.Handle(handle)
		var created, exited, kernel, user windows.Filetime
		if err := windows.GetProcessTimes(h, &created, &exited, &kernel, &user); err != nil {
			queryErr = exitedOrErr(h, err)
			return
		}
		if exited != (windows.Filetime{}) {
			queryErr = os.ErrProcessDone
			return
		}
		if time.Unix(0, created.Nanoseconds()).After(written.Add(2 * time.Second)) {
			return
		}
		line, err := commandLine(h)
		if err != nil {
			queryErr = err
			return
		}
		owned = strings.Contains(strings.ToLower(line), strings.ToLower(token))
	})
	if err != nil {
		return false, err
	}
	return owned, queryErr
}

func snapshot(proc *os.Process) (identity, error) {
	var id identity
	var queryErr error
	err := proc.WithHandle(func(handle uintptr) {
		id, queryErr = windowsIdentity(windows.Handle(handle), proc.Pid)
	})
	if err != nil {
		return identity{}, err
	}
	return id, queryErr
}

func windowsIdentity(h windows.Handle, pid int) (identity, error) {
	var created, exited, kernel, user windows.Filetime
	if err := windows.GetProcessTimes(h, &created, &exited, &kernel, &user); err != nil {
		return identity{}, exitedOrErr(h, err)
	}
	if exited != (windows.Filetime{}) {
		return identity{}, os.ErrProcessDone
	}
	image := make([]uint16, 32768)
	size := uint32(len(image))
	if err := windows.QueryFullProcessImageName(h, 0, &image[0], &size); err != nil {
		return identity{}, exitedOrErr(h, err)
	}
	line, err := commandLine(h)
	if err != nil {
		return identity{}, err
	}
	return identity{PID: pid, Start: fmt.Sprint(created.Nanoseconds()), Command: fmt.Sprintf("%s:%x", windows.UTF16ToString(image[:size]), sha256.Sum256([]byte(line)))}, nil
}
