package process

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"strconv"

	"golang.org/x/sys/windows"
)

func stopNativeProcess(ctx context.Context, proc *os.Process) error {
	// Keep the verified handle open through taskkill so the PID cannot be
	// reassigned while terminating the runner's listener and workflow tree.
	var stopErr error
	err := proc.WithHandle(func(handle uintptr) {
		h := windows.Handle(handle)
		if state, err := windows.WaitForSingleObject(h, 0); err != nil || state == windows.WAIT_OBJECT_0 {
			stopErr = err
			return
		}
		cmd := exec.CommandContext(ctx, "taskkill.exe", "/PID", strconv.Itoa(proc.Pid), "/T", "/F")
		if cmd.Run() != nil {
			if state, err := windows.WaitForSingleObject(h, 0); err != nil || state != windows.WAIT_OBJECT_0 {
				stopErr = errors.New("could not stop native runner process tree")
			}
		}
	})
	if errors.Is(err, os.ErrProcessDone) {
		return nil // already exited, as on unix
	}
	if err != nil {
		return err
	}
	return stopErr
}
