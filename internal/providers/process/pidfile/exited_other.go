//go:build !linux

package pidfile

import "os"

func Exited(proc *os.Process) (bool, error) {
	_, err := snapshot(proc)
	if err == os.ErrProcessDone {
		return true, nil
	}
	return false, err
}
