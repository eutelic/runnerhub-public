package docker

import (
	"context"
	"errors"
	"os"
)

func lockSystemdRecovery(context.Context, *os.File, recoveryLockMode) error {
	return errors.New("systemd aggregate recovery requires a Unix filesystem lock")
}
