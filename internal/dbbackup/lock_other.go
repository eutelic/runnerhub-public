//go:build !unix

package dbbackup

import (
	"errors"
	"os"
)

// Without these locks snapshots still work, but Restore always refuses, so
// the control plane has nothing to be protected from.
func lockFile(string, bool) (func(), error) { return func() {}, nil }

func lockDatabase(string) (*os.File, error) { return nil, errors.ErrUnsupported }

func private(os.FileInfo) bool { return true }

func checkRestoreUser(string) error { return errors.ErrUnsupported }
