//go:build !windows

package cache

import (
	"errors"
	"os"
	"syscall"
)

// syncDir makes a rename in dir durable across power loss.
func syncDir(dir string) error {
	d, err := os.Open(dir) // #nosec G304 -- configured cache root.
	if err != nil {
		return err
	}
	defer d.Close()
	if err := d.Sync(); err != nil && !errors.Is(err, os.ErrInvalid) && !errors.Is(err, syscall.EINVAL) {
		return err
	}
	return nil
}
