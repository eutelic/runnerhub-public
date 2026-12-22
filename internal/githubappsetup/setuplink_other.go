//go:build !unix

package githubappsetup

import (
	"io/fs"
	"os"
)

// Without O_NOFOLLOW or Unix ownership, the Lstat check and the directory's
// own access control protect the file. The control plane ships for Linux only.
func openSetupLink(path string) (*os.File, error) {
	return os.Open(path) // #nosec G304 -- configured credential directory.
}

func ownedByUs(fs.FileInfo) bool { return true }

func privateFile(fs.FileInfo) bool { return true }
