//go:build !unix

package ownerclaim

import "os"

// Without flock or O_NOFOLLOW, callers rely on the Lstat checks and on the
// in-process mutexes that already serialise ownership changes.
func openNoFollow(path string) (*os.File, error) {
	return os.Open(path) // #nosec G304 -- caller-controlled state directory.
}

func openLockFile(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600) // #nosec G304 -- caller-controlled state directory.
}

func tryFlock(*os.File) (bool, error) { return false, nil }

func funlock(*os.File) {}
