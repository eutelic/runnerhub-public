//go:build !windows

package docker

import (
	"context"
	"errors"
	"os"
	"syscall"
	"time"
)

// The open directory holds the lock until it is closed, including on process
// exit. This serializes preparation and recovery across agent replacements.
func lockSystemdRecovery(ctx context.Context, dir *os.File, mode recoveryLockMode) error {
	info, err := dir.Stat()
	if err != nil {
		return err
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	euid := os.Geteuid()
	if !ok || euid < 0 || uint64(euid) > uint64(^uint32(0)) ||
		st.Uid != uint32(euid) || !info.IsDir() || info.Mode().Perm() != 0o700 {
		return errors.New("systemd recovery directory is not owned by the agent")
	}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		err := syscall.Flock(int(dir.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if !errors.Is(err, syscall.EWOULDBLOCK) {
			return err
		}
		if mode == tryRecoveryLock {
			return errRecoveryBusy
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(25 * time.Millisecond):
		}
	}
}
