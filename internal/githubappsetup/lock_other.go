//go:build !unix

package githubappsetup

import "errors"

var errLocked = errors.New("locked")

// lockDir is a no-op where flock is unavailable; Manager.mu still
// serialises saves within one process.
func lockDir(string) (func(), error) { return func() {}, nil }
