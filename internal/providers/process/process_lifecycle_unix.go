//go:build !windows

package process

import (
	"context"
	"errors"
	"os"
)

func stopNativeProcess(_ context.Context, proc *os.Process) error {
	err := proc.Signal(os.Interrupt)
	if errors.Is(err, os.ErrProcessDone) {
		return nil
	}
	return err
}
